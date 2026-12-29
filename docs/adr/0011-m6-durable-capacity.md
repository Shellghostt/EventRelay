# ADR 0011 — Durable pending capacity and bounded ingest buffering

- Status: **accepted for local implementation**, 2026-12-29
- Scope: ER-032; implements the capacity portion of proposed ADR 0009

## Decision

Use one PostgreSQL admission-capacity row shared by all tenants and API/worker
replicas in a deployment. The initial limits are **100,000 active events** and
**1,073,741,824 charged bytes**. These are backlog bounds, not a delivery-rate
promise or a whole-database disk quota. The unchanged 10,000-event workload fits
under both defaults even if all of its small payloads are pending at once.
The byte unit is the UTF-8 PostgreSQL JSONB text plus event-type text; it excludes
row/index overhead, compression, completed history, receipts and dead letters.
Count and bytes must both fit; per-tenant M5 quotas remain independent.

Migration 0007 backfills active usage and fails atomically if it exceeds the
defaults. Drain the existing backlog before cutover rather than silently raising
the limits. Operators may change the database limits in one transaction while
preserving `usage <= limit`; the database, not divergent replica environment
variables, is authoritative. There is no new unauthenticated settings endpoint.

Database triggers account for successful inserts, status changes, replays,
cancellation, endpoint/tenant cascades and active-payload changes in the same
transaction. `pending` and `in_flight` consume capacity. Claims, retries and expired
lease recovery keep their charge; delivered/dead-lettered/canceled transitions
release it once. Replay reacquires it atomically or rolls back its archived cycle.
Terminal retention does not acquire the capacity lock. Transaction rollback/crash
cannot leave a reserved charge. After-insert accounting avoids charging ignored
`ON CONFLICT DO NOTHING` inserts. Database failures remain errors, never healthy
saturation. The existing runtime-marker and receipt contracts are unchanged.

Matching live receipts still return the original event before quota or durable
capacity checks, including when the deployment is full; conflicting bodies still
return 409. Fresh requests evaluate the M5 Redis quota before insertion. A later
capacity denial may therefore consume a rate-limit token, but never commits an
event/receipt. Healthy durable denial returns `429 capacity-exceeded` and
`Retry-After: 1`, including management/browser replay; one second is a retry hint,
not a capacity reservation or predicted drain time. Redis loss does not disable
the PostgreSQL cap or alter the existing fail-open rate-limit behavior.

Acquire the endpoint lock for a 410 completion before changing active capacity;
the event → endpoint → capacity order matches replay and avoids a new inversion
with admission's endpoint → capacity order. Claim/retry hot paths do not touch
the ledger when count/bytes are unchanged. The single ledger serializes actual
admissions and releases; preserve the original throughput budget and measure it.

Before reading an ingest body, a process-shared nonblocking guard admits at most
64 requests and at most 64 MiB of configured maximum body reservations. It holds
no payloads itself. It prevents an unbounded population of buffered requests
waiting for a database connection. This is a logical reservation bound, not an
RSS bound; decoding/allocator overhead remains and must be measured separately.
Local buffer saturation returns `429 ingest-busy` with `Retry-After: 1` before
authentication/body parsing. Even a duplicate may need to retry at this local
stage; the duplicate guarantee above concerns durable backlog saturation after
the body is available. Buffers are released on every handler exit.

Stop/drain old API/workers and back up before the blocking 0007 migration. New
startup requires exactly 0007; runtime SQL remains compatible with the previous
markers, so an old running binary is not forcibly stopped. Mixed-version service
is unsupported. Restore the pre-cutover backup to roll back binaries/schema;
never reset the ledger counters independently of their active event rows.

## Required evidence

Count/byte boundaries, replica races, dedup/conflict under saturation, replay
rollback, cancellation, expiry recovery, stale completion, delete cascades,
transaction rollback, missing-ledger errors, Redis-down admission, body-guard
release and the unchanged 10,000/60s gate. This decision does not claim completion
of sustained overload/resource qualification, tracing or ordered endpoints.
