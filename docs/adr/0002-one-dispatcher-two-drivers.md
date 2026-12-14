# 2. One dispatcher core with two drivers

Status: accepted

## Context

In a container the process lives on, so background goroutines can deliver events. On Vercel an instance may be frozen as soon as the response is sent, so a goroutine that is still running may never finish. The public demo runs there, and the same code should run in a container.

## Decision

`Dispatcher.next` claims one delivery, sends it and records the result. It does not know who called it. Two drivers call it:

- `Run` is a pool of goroutines that loops until shutdown. Containers use it.
- `Drain` makes a bounded pass while a request is open. Serverless mode uses it twice: right after ingest for the new event only (about 2 seconds plus one delivery timeout at most), and from `/v1/dispatch` for everything that is due (45 seconds plus one delivery timeout at most).

`Drain` also waits for retries that become due inside its window, so one call can carry a delivery through a short outage.

## Consequences

| | Worker | Serverless |
| --- | --- | --- |
| Response time of ingest | storage only | storage plus the first attempt |
| Retries happen | when they are due | when something calls `/v1/dispatch` |
| Cost when idle | one process and one query per second and worker | none |

- On Vercel's Hobby plan a cron job runs at most once per day, at any minute of the chosen hour. A retry can therefore wait almost a day unless another scheduler calls the endpoint. The worker mode is the right one for real traffic.
- Overlapping calls are harmless, because claims never overlap (see ADR 1).
- An instance killed in the middle of an attempt loses nothing. The lease ends and the next call picks the delivery up.
