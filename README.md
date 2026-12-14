# hookrelay

A webhook relay in Go. It receives signed events, stores each one once, and delivers it to every registered destination until the destination accepts it or the attempts run out.

**Live demo:** https://hookrelay-go.vercel.app

This is a personal portfolio project. It is built like a production service, but it has not carried production traffic.

![A drawn pneumatic post office: pigeons at three desks, glass tubes with capsules, and a drawer for dead letters](docs/office.png)

## The problem

Sending a webhook looks like one HTTP request. In practice the receiver is down for ten minutes, the sender retries and the order is created twice, someone posts a forged event, or a customer registers `http://169.254.169.254/` as a destination. Each service that sends webhooks has to solve the same problems again.

hookrelay puts those solutions in one place:

- It checks a signature and a timestamp on everything that comes in.
- It stores an event and its deliveries in one transaction, and recognises duplicates.
- It retries with growing, randomised delays, then keeps failed deliveries in a dead-letter state until someone replays them.
- It signs what it sends, and refuses to connect to internal addresses.

## Quick start

With Docker:

```bash
cp .env.example .env     # fill in ADMIN_API_KEY and ENCRYPTION_KEY, the file says how
docker compose up --build
```

With Go 1.27 and your own PostgreSQL (DATABASE_URL in `.env`):

```bash
set -a; . ./.env; set +a
go run ./cmd/server
```

Open http://localhost:8080. The page is a pneumatic post office run by pigeons, and the capsules are real deliveries. The demo has a healthy receiver, one that fails twice before it recovers, and one that is always down. Open a pigeonhole to see every try with its time and result, and to watch that delivery again.

## Send your own event

```bash
export RELAY=http://localhost:8080
export AUTH="Authorization: Bearer $ADMIN_API_KEY"

# 1. A source is whoever sends events. The secret is shown once.
curl -H "$AUTH" $RELAY/v1/admin/sources -d '{"name":"shop"}'

# 2. A destination receives every event of its source. Its secret is for verifying our signature.
curl -H "$AUTH" $RELAY/v1/admin/destinations \
  -d '{"source":"shop","name":"crm","url":"https://example.com/hooks"}'

# 3. Sign and send an event.
SOURCE_SECRET=whsec_... scripts/send-event.sh $RELAY shop evt_1 '{"type":"order.paid"}'

# 4. See what happened, and replay what died.
curl -H "$AUTH" "$RELAY/v1/admin/deliveries?source=shop&status=dead"
curl -X POST -H "$AUTH" $RELAY/v1/admin/deliveries/<delivery id>/replay
```

## Architecture

```mermaid
flowchart LR
    sender[Sender] -- signed event --> ingest

    subgraph relay [hookrelay]
        ingest[Ingest<br>verify, store once]
        core[Dispatcher core<br>claim, send, record]
        worker([Worker pool<br>containers])
        drain([Bounded drain<br>serverless])
        worker --> core
        drain --> core
        guard[Address guard<br>at dial time]
        core --> guard
    end

    ingest -- event and deliveries<br>in one transaction --> db[(PostgreSQL)]
    core <-- lease and result --> db
    ingest -. first attempt .-> drain
    cron[Scheduler] -- /v1/dispatch --> drain
    guard -- signed request --> receiver[Receivers]
```

A delivery has three states:

```mermaid
stateDiagram-v2
    [*] --> pending: event accepted
    pending --> delivered: 2xx
    pending --> pending: failure, wait and retry
    pending --> dead: attempts used up, 410 or blocked address
    dead --> pending: replay
    delivered --> [*]
```

| Package | Job |
| --- | --- |
| `cmd/server` | Wires everything, runs the HTTP server, shuts down in order |
| `internal/config` | Reads the environment and refuses incomplete setups |
| `internal/signature` | Signs and verifies, following [Standard Webhooks](https://www.standardwebhooks.com) |
| `internal/store` | All SQL: idempotent insert, claim with a lease, replay |
| `internal/dispatch` | Delivery attempts, backoff, and the two drivers |
| `internal/netguard` | HTTP client that cannot reach internal networks |
| `internal/secretbox` | AES-256-GCM for signing secrets at rest |
| `internal/httpapi` | Routes, authentication, metrics and the page, with its drawing in `web/` |
| `internal/demo` | The demo source and its three receivers |

## Design decisions

The three that matter most have their own records:

1. [PostgreSQL is the queue](docs/adr/0001-postgres-as-the-queue.md). `FOR UPDATE SKIP LOCKED` with a lease, and the attempt number as a fencing token.
2. [One dispatcher, two drivers](docs/adr/0002-one-dispatcher-two-drivers.md). A worker pool for containers, a bounded pass for serverless.
3. [The address check runs at dial time](docs/adr/0003-ssrf-check-at-dial-time.md), so DNS rebinding has nothing to exploit.

Smaller ones:

- **Delivery is at least once.** Exactly once is not possible over HTTP. `Webhook-Id` is the same on every attempt, so receivers can drop repeats.
- **Standard Webhooks instead of a home-made scheme.** Existing libraries can verify our requests, and a test checks the published example. The event id is part of the signed text, so an attacker cannot change it to get past the duplicate check. Ids with a dot are rejected, because the dot is the separator.
- **Same id, other body gives 409.** Silently ignoring the second body would hide a bug in the sender.
- **Half of each retry delay is random.** Deliveries that failed together in an outage do not come back together. The defaults (10 attempts from 10 seconds up) keep trying for between 43 and 85 minutes.
- **The database clock decides.** Leases and retry times use `now()` in SQL, so instances with different clocks agree.
- **Metrics come from the database where possible.** Counters in memory would be wrong with several instances. The endpoint counts rows, which is fine at this size and would need a summary table at a larger one.
- **Every attempt is recorded** with its time, result and duration, in the same statement that updates the delivery. The page replays these records and invents nothing, only the waits are shortened.
- **The page is server-rendered and drawn in SVG.** There is no framework and no build step. The deliveries are a table that works without JavaScript, and the script only adds motion. With reduced motion the same steps appear as still pictures.
- **pgx is the only runtime dependency.** Routing, logging, UUIDs, HMAC and encryption come from the standard library. The metrics format is simple enough to print.

## Security

| Risk | What the service does |
| --- | --- |
| Forged event | HMAC-SHA256 over id, timestamp and body, compared in constant time |
| Replayed event | 5 minute tolerance on the timestamp, and a signed id that is stored for good |
| Finding out which sources exist | An unknown source gets the same 401 as a wrong signature |
| SSRF | Address check at dial time, https only, no redirects, no proxy from the environment |
| Leaked database | Signing secrets are encrypted with a key that only the process has |
| Secrets in logs | Headers, query strings, bodies and destination URLs are not logged, and a test checks it |
| Stolen scheduler key | `CRON_SECRET` only opens `/v1/dispatch`, and the admin key does not open it |
| Missing configuration | The process refuses to start. There are no default secrets |
| Slow or huge requests | Timeouts on every phase, 256 KiB per event, 64 KiB read from receivers |
| Script injection on the page | Escaped templates, and a policy that only allows scripts, styles and fonts from this service, nothing inline |

## API

| Method and path | Access | Purpose |
| --- | --- | --- |
| `POST /v1/sources/{source}/events` | signature | Receive an event: 202 when new, 200 when it is a duplicate |
| `POST /v1/admin/sources` | admin key | Create a source, returns its secret once |
| `POST /v1/admin/destinations` | admin key | Create a destination, returns its secret once |
| `GET /v1/admin/destinations` | admin key | List destinations |
| `DELETE /v1/admin/destinations/{id}` | admin key | Delete a destination and its history |
| `GET /v1/admin/deliveries` | admin key | List deliveries, filter with `source`, `status`, `limit` |
| `POST /v1/admin/deliveries/{id}/replay` | admin key | Give a dead delivery a new set of attempts |
| `GET` or `POST /v1/dispatch` | cron secret | Deliver what is due, for up to 45 seconds |
| `GET /metrics` | admin key | Prometheus text format |
| `GET /healthz`, `GET /readyz` | open | Process is up, database answers |
| `GET /` | open | The post office, with the demo source only |

Keys travel as `Authorization: Bearer <key>`.

## Configuration

| Variable | Required | Meaning |
| --- | --- | --- |
| `DATABASE_URL` | yes | PostgreSQL connection string, a pooled one works |
| `ADMIN_API_KEY` | yes | At least 32 characters |
| `ENCRYPTION_KEY` | yes | 32 random bytes in base64. Losing it means losing the stored secrets |
| `CRON_SECRET` | in serverless mode | At least 32 characters. Vercel Cron sends it by itself |
| `DEMO_ENABLED` | no | `true` adds the demo source and its receivers |
| `PUBLIC_URL` | with the demo, outside Vercel | Where the demo receivers can be reached |
| `APP_ENV` | no | `development` allows http and loopback destinations. Default `production` |
| `DISPATCH_MODE` | no | `worker` or `serverless`. Default `serverless` on Vercel, `worker` elsewhere |
| `DISPATCH_WORKERS` | no | Deliveries at the same time, default 4 |
| `DELIVERY_MAX_ATTEMPTS` | no | Default 10 |
| `DELIVERY_BASE_DELAY` | no | First retry delay, default `10s`. It doubles up to one hour |
| `DELIVERY_TIMEOUT` | no | Per attempt, default `5s` |
| `PORT` | no | Default 8080 |

## Deploy

**Vercel.** `vercel.json` selects the Go preset and a daily cron job. Set `DATABASE_URL`, `ADMIN_API_KEY`, `ENCRYPTION_KEY`, `CRON_SECRET` and `DEMO_ENABLED=true`. For the demo, `DELIVERY_BASE_DELAY=3s` and `DELIVERY_MAX_ATTEMPTS=5` let one dispatch call show the whole story. Then send the first events:

```bash
curl -H "Authorization: Bearer $CRON_SECRET" https://<your domain>/v1/dispatch
```

The Hobby plan allows one cron run per day. Any scheduler that can send that request can run it more often.

**Anywhere else.** The Dockerfile builds a static binary on a distroless image that runs as a non-root user. It starts in worker mode.

## Tests

```bash
go test ./...
```

Tests run against a real PostgreSQL. With `TEST_DATABASE_URL` they use that server; without it they download a PostgreSQL binary and start it on a free port, so Docker is not needed. They cover duplicates and claims under concurrency, expired leases, dead letters and replay, graceful shutdown, every rejection on the ingest path, access to each protected route, and the address policy.

CI also runs `gofmt`, `go vet`, `staticcheck`, the race detector, `govulncheck` and the image build.

## Limitations

- In serverless mode retries only happen when something calls `/v1/dispatch`.
- There is no rate limit. Unsigned requests are rejected before any query, but a flood should be stopped in front of the service.
- Order is not guaranteed. A retried event can arrive after a newer one.
- Secrets cannot be rotated through the API yet, although verification already accepts several signatures per request.
- Stored events are never deleted. A real installation needs a retention job.
- One admin key for everything: there are no users, roles or audit log.

## License

[MIT](LICENSE). The typefaces [Shrikhand](internal/httpapi/web/assets/shrikhand-OFL.txt) and [Signika](internal/httpapi/web/assets/signika-OFL.txt) are under the SIL Open Font License.
