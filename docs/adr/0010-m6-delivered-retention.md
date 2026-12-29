# ADR 0010 — Bounded delivered-event retention

- Status: **accepted for local implementation**, 2026-12-28
- Scope: ER-035 only; implements the retention portion of proposed ADR 0009
- The user's M6 implementation request authorizes this local engineering decision.
  Tracing, capacity and ordering decisions in ADR 0009 remain proposed.

## Decision

1. The worker removes delivered history older than `EVENTRELAY_RETENTION_DAYS`
   (existing default 30, range 1–3650). Age uses the current cycle's `delivered_at`
   and one database-time cutoff per invocation, with a day defined as 24 hours.
   Retention ends replay availability for a removed delivered event; detail and
   replay return the existing not-found response. It does not fabricate tombstones.
   Archived completed cycles/attempts are removed by the existing foreign keys.
2. Never select pending, in-flight, dead-lettered or canceled events, any event
   with lease fields, a dead-letter row, an unfinished attempt/archived cycle,
   or an unexpired idempotency receipt. A replay holding the event lock wins;
   purge skips it. If purge commits first, replay observes not found. A completed
   replay starts a new retention age. Receipt expiry uses database wall time.
3. One transaction locks at most 1,000 eligible events with `FOR UPDATE SKIP LOCKED`
   in delivered-time/ID order. It deletes the locked page atomically, never
   endpoint/tenant configuration or Redis state. Each statement has a 2-second
   timeout, lock waits have a 100-millisecond timeout, and the invocation has a
   3-second context deadline. Failure rolls back the page. Cascades may touch more
   than 1,000 history rows; timeouts bound their duration, not an invented row cap.
4. Each production worker runs one page immediately and once per minute in an
   independent maintenance goroutine. Redis failure cannot disable retention;
   multiple workers divide work through row locks. No unbounded catch-up loop or
   database-wide advisory lock. A timeout records failure and retries next minute.
5. `worker retention-preview` reports at most one eligible page without mutation,
   migration or row locks. It is a bounded observation, not an exact global count
   or promise that the next purge removes the same events. It requires the usual
   worker environment and an already migrated exact schema.
6. Add partial delivered-history and unfinished-dependency indexes plus an event-ID
   receipt index; preserve all M5 runtime markers and delivery hot-path SQL.
   Stop API/workers, back up, apply 0006 and restart M6 binaries. M5 startup rejects
   the newer schema. Roll back binaries only after restoring the pre-upgrade
   backup into a separate database: deleted history has no SQL down migration.

## Consequences and evidence

This is privileged global worker maintenance. API queries remain tenant-scoped.
Counters contain no tenant/event IDs. A stuck cascade fails safely but can require
operator investigation. No backup, clean-VM rehearsal or throughput success is
claimed by this decision. Runtime tests and measurements are recorded separately.

PostgreSQL documents [SKIP LOCKED](https://www.postgresql.org/docs/16/sql-select.html#SQL-FOR-UPDATE-SHARE)
for queue-like concurrent consumers and [transaction-local timeout settings](https://www.postgresql.org/docs/16/runtime-config-client.html).
