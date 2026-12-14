# 1. Use PostgreSQL as the queue

Status: accepted

## Context

An accepted webhook must survive a crash, must not be stored twice, and needs a retry schedule. The service also has to run on serverless instances that share nothing except a database, often behind a connection pooler in transaction mode.

## Decision

Deliveries are rows in PostgreSQL. A worker claims one with `SELECT ... FOR UPDATE SKIP LOCKED` inside an `UPDATE`, which also moves `next_attempt_at` to the end of a lease. No lock or transaction stays open while the HTTP request to the receiver runs.

Three details make this safe:

- **The event and its deliveries are written in one transaction.** With a separate broker, a crash between the two writes would lose a delivery or invent one.
- **The attempt counter is a fencing token.** Results are stored with `WHERE attempts = <the claimed attempt>`. A worker that stalls past its lease cannot overwrite the result of the worker that replaced it. Replay raises `max_attempts` and leaves the counter alone, so the number never goes back.
- **Nothing depends on the session.** Queries use unnamed prepared statements, and the migration takes a transaction-level advisory lock. A test inspects the session from inside the database to keep it that way.

## Consequences

- There is one system to run, back up and reason about.
- Delivery is at least once. If a process dies after the receiver answered and before the result was stored, the event is sent again with the same `Webhook-Id`, and the receiver has to drop it.
- Idle workers poll once per second. `LISTEN/NOTIFY` would react faster, but it needs a session that a transaction-mode pooler does not provide.
- Throughput is limited by row updates in one database. The limit has not been measured here. A much busier relay would move to a log such as Kafka.
