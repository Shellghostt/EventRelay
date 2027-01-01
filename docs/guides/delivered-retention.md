# Delivered-history retention (M6 ER-035)

This local M6 implementation removes only delivered history under
[ADR 0010](../adr/0010-m6-delivered-retention.md). Other M6 features are unfinished.
The production worker uses `EVENTRELAY_RETENTION_DAYS` (default 30, range 1–3650).
A day is 24 hours; the current cycle's delivery time and database wall time determine
age. Old ingestion time alone never makes an event eligible.

## What is preserved

Pending/retrying, in-flight, dead-lettered and canceled events are retained.
Lease fields, live admission receipts, dead-letter membership, unfinished attempts
or unfinished archived cycles also protect an event. Tenant/endpoint/key configuration
is untouched. Redis entries and capacity/rate-limit counters are not reset.

Deletion removes the event plus its completed attempts, archived cycles and expired
receipts through existing foreign keys. After deletion, detail/replay return not
found. Retention ends delivered-event replay availability; make a backup/export
before its deadline if you need longer audit history. This job never deletes DLQ.

## Preview and operation

With the usual worker environment pointing to an already migrated database:

```sh
worker retention-preview
```

The JSON fields are `cutoff` (UTC), `candidates`, `deleted`, `limit` and `dry_run`.
Preview is a read-only transaction: it does not apply migrations, connect to Redis
or acquire row locks. It returns at most 1,000 candidates, not an exact total.
Concurrent replay/admission changes can make the next actual page differ.
The normal validated worker environment, including a Redis URL, is still required;
that Redis server need not be reachable for preview.

Production workers process one page immediately and after each one-minute wait.
Each page locks/deletes at most 1,000 events, with a 3-second invocation deadline,
2-second statement timeout and 100-millisecond lock timeout. Foreign-key cascades
may touch more history rows; a timeout rolls the entire page back. There is no
catch-up loop. Multiple worker replicas skip each other's locked events, and an
interrupted page is retried without a durable cursor. Redis outages do not stop it.
Embedding `worker.Worker` directly with `RetentionDays: 0` leaves maintenance off;
the shipped worker always passes the validated positive configuration.

Monitor `eventrelay_retention_runs_total{result="success"|"error"}` and
`eventrelay_retention_deleted_total`. The current metrics endpoint belongs to the API
process; these counters are process-local, so worker counters are available to an
embedded worker's registry but are not aggregated into the API's endpoint. The
shipped worker emits sanitized deletion/failure logs; use those for its operation.
Repeated failures can indicate blocking history rows or cascades exceeding the
deadline. Investigate rather than extending a timeout without measurement.

## M5 to M6 retention cutover

The current branch also includes capacity migration 0007. When installing it,
apply all pending migrations and follow the additional
[capacity cutover requirements](admission-capacity.md#upgrade-and-rollback).
The sequence below describes the retention portion; 0006 alone is no longer the
exact startup schema for the current runtime.

1. Stop/drain every API and worker; back up PostgreSQL and verify restore separately.
2. Apply migration `0006_m6_delivered_retention.sql` with the existing migration
   mechanism. It creates indexes without rewriting event values or M5 runtime
   markers. Index creation is intentionally blocking, so do this during downtime.
   In development, starting an M6 API with `EVENTRELAY_MIGRATE_ON_START=true` uses
   the same serialized migration runner; production should apply migrations with
   its controlled database tooling before restarting services.
3. Run `worker retention-preview` before starting the new workers. Review the
   policy and preview against the backup. A preview does not authorize a release.
4. Restart M6 API/workers with the exact schema prepared. M5 binaries reject the
   newer schema on startup. Already running M5 processes are not forcibly fenced
   by these indexes, which is why the coordinated stop remains required.
5. Confirm maintenance logs and normal ingest/delivery. To roll back, stop M6 and
   restore the pre-upgrade backup into a separate database before starting M5.
   Removing indexes or rolling back binaries cannot restore deleted history.

Fresh-schema, additive upgrade, replay contention, timeout rollback and Redis-down
fixtures are in `tests/integration/m6_retention_test.go`. These synthetic local
checks do not establish a clean-VM deployment/backup rehearsal or M6 completion.
