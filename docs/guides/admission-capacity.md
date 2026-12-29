# Durable pending capacity (M6 ER-032)

EventRelay now bounds accepted active backlog independently of Redis rate limiting.
The database is authoritative across API/worker replicas; see
[ADR 0011](../adr/0011-m6-durable-capacity.md). These are capacity guards, not
whole-database storage quotas, per-tenant fairness guarantees or promised rates.

## Bounds and API behavior

The default deployment cap is **100,000 pending/in-flight events** and
**1,073,741,824 charged bytes**. Charged bytes are the UTF-8 PostgreSQL JSONB text
plus event-type text. JSON normalization can change the byte count relative to
the signed raw request; receipt comparison still uses the exact raw body.
Row/index overhead, compressed size, receipts, completed history and DLQ storage
are outside this logical byte bound. Monitor database disk independently.

Fresh admission requires both bounds to fit in the committing transaction.
Healthy saturation returns `429` with `capacity-exceeded` and `Retry-After: 1`.
No event/receipt commits. A matching live receipt returns its original `200`
without quota/capacity consumption; conflicting reuse remains `409`.
One second is a retry hint, not a predicted drain time or reserved capacity.
Retry with the same idempotency key and signed body after the delay.

Per-tenant Redis token buckets still apply first to fresh admissions. A request
can consume a bucket token and then fail durable capacity. Redis loss retains
M5's bounded fail-open limiter semantics but cannot bypass the PostgreSQL cap.
Database/ledger failures remain unavailable/internal errors, never fabricated 429s.

A process-wide guard also limits pre-body ingest to 64 simultaneous requests and
64 MiB of configured maximum-body reservations across all routers in that process.
This bounds logical buffering, not total RSS/JSON parsing overhead or open sockets.
The shipped HTTP server retains its read timeouts. When full, the guard returns
`429 ingest-busy` before body reading/authentication; a duplicate can also need to
retry at this earlier stage. Other routes remain available.

Replay reacquires one active charge. Saturation returns the same durable 429 on
both bearer and browser replay routes and leaves the archived history, current
terminal state and replay count unchanged. The dashboard uses its existing generic
problem response; the operator can retry the same expected replay count after
checking current state. It never silently raises that version and resubmits.

## Accounting and operation

Database triggers reserve/release count and bytes in the event transaction:

| Transition | Charge |
|---|---|
| New active event | Reserve once |
| Claim, retry, lease expiry/recovery | Keep existing reservation |
| Delivered, dead-lettered, canceled | Release once |
| Terminal replay | Reserve again or roll back the entire replay |
| Active event deletion/endpoint or tenant cascade | Release deleted active reservations |
| Delivered-history retention | No active reservation to release |

Successful row inserts are accounted after insertion, so ignored conflict inserts
do not leak charges. Active-payload changes recompute their byte charge and must
still fit. Direct edits to `admission_bytes` cannot forge a smaller charge.
Rollbacks, failed requests and stale fenced completions do not consume extra slots.

Use trusted database administration to inspect deployment-wide usage:

```sql
SELECT pending_count, pending_bytes, max_count, max_bytes
FROM admission_capacity WHERE singleton;
```

Operators can change both maximums in one transaction; constraints reject lowering
them below current usage. Defaults are bounds, not preallocated space. For example,
to restore defaults after a deliberate test/configuration change:

```sql
BEGIN;
UPDATE admission_capacity
SET max_count = 100000, max_bytes = 1073741824
WHERE singleton;
COMMIT;
```

Use values reviewed against measured capacity. Do not edit usage, delete the singleton,
disable triggers, or truncate event tables in a live deployment. Those administrative
operations bypass the supported runtime and require a stopped-service reconciliation.
There is no public settings endpoint or divergent per-replica environment setting.
Capacity is not released merely because an endpoint is disabled: its accepted
pending events still need recovery. Resolve that backlog or re-enable delivery.

The API exposes `eventrelay_capacity_rejections_total{scope="buffer"|"durable"}`.
These counters are process-local; aggregate API replicas in monitoring. Database
usage remains global. Count and byte caps protect active backlog; delivered-history
retention and DLQ monitoring remain separate operational responsibilities.

## Upgrade and rollback

The current branch additionally includes tracing migration 0008. Apply all pending
migrations and follow [tracing cutover](event-tracing.md#upgrade-and-rollback);
0007 alone is not the exact startup schema for the current runtime.

Stop/drain API and worker processes and back up the M6-retention/0006 database
before migration 0007. It backfills every event's charge and the singleton's active
totals, retaining IDs, receipts and histories. It intentionally blocks while adding
the column/backfill/triggers, so plan downtime. If the existing active backlog
exceeds either default, the migration fails atomically: keep the prior runtime,
drain backlog and retry. It never silently raises the caps or deletes work.

After applying `0007_m6_admission_capacity.sql`, start only the matching M6 API and
workers and confirm usage plus delivery. Startup requires the exact current schema.
This migration does not forcibly fence already-running old binaries; coordinated
cutover is required. To roll back binaries/schema, restore the pre-cutover backup
to a separate database. Never reset usage independently of its active rows.

The single row serializes actual admissions/releases. Claims and ordinary retry
state changes do not lock it when their charges stay unchanged. The 410 completion
path locks the endpoint before capacity to match admission/replay ordering. The
original throughput gate remains mandatory; see [local validation](../testing/m6-capacity.md).
