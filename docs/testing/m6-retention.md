# M6 ER-035 local retention validation

Date: 2026-12-29. Runtime source: `5aacacc2b7aea66fb97918cc62fdb1e8a8950658`.
Branch: local `feat/m6-implementation`, based on merged M5 `6302d1a` plus the
M6 plan and [accepted retention ADR 0010](../adr/0010-m6-delivered-retention.md).
This validates the retention slice, not completion of M6 or a release.

## Environment

- Windows amd64; Go **1.26.12**, explicitly selected with `GOTOOLCHAIN` (the host
  default is 1.27.4 and was not used as the validation toolchain).
- AMD Ryzen 5 5600H, 6 cores/12 logical processors, 16,471,834,624 bytes system RAM.
- Docker Engine 29.9.2; fresh owned PostgreSQL **16.16** and Redis **7.2.17** containers.
  Docker reported a 7.429-GiB engine memory limit. No existing database was reused.
- PostgreSQL on localhost port 55446, Redis initially dynamically mapped to 22922.
  Tests use generated isolated schemas/stream keys and remove them afterward.
  The containers/anonymous volumes are disposable synthetic fixtures, not project data.

## Executed checks

| Check | Result |
|---|---|
| `go test -count=1 -timeout 180s ./...` with real PostgreSQL/Redis | Passed; integration package 86.772s |
| `go test -race -count=1 -timeout 180s ./...` with those services | Passed natively on Windows; integration package 86.370s |
| Final `go test -race -count=1 -run '^TestM6Retention' -timeout 60s ./tests/integration` | All seven tests passed, 8.226s |
| `go vet ./...` and `golangci-lint run ./...` | Passed; 0 lint issues |
| Built `worker retention-preview`, Redis URL pointing to unavailable localhost port 1 | Passed; UTC cutoff, 0 candidates/deletions, limit 1000, dry-run true |
| Preview against a newly created unprepared database with default migrate-on-start | Rejected; public-table count remained zero, proving no automatic migration |
| `git diff --check` | Passed |

Meaningful failure fixtures cover:

- Live receipts in two tenants; expired-receipt cascade; recent current-cycle delivery
  despite old ingestion/history; pending, in-flight, canceled and DLQ protection.
- Lease metadata, unfinished attempt/cycle and contradictory DLQ membership protection.
- Read-only preview under an event lock; purge skips that lock; replay survives,
  resets delivery age and retains history until its current cycle ages out.
- A 1,003-event backlog: preview caps at 1,000; two concurrent 400-event pages
  remove distinct rows; a newly opened Store resumes with exactly 203 remaining.
- A failing child-delete trigger rolls the entire page back; removing the injected
  fault allows the same page to complete without an in-memory cursor.
- An attempt-row lock aborts the cascade within the deadline, preserving the event;
  canceled contexts fail, and a subsequent invocation succeeds.
- A worker with an unreachable Redis server still purges its old delivered fixture
  and shuts down after cancellation.
- Fresh migration and additive M5→M6 upgrade; repeated migrations; old-schema startup
  rejection; unchanged idempotency identity and subsequent claim/completion.

## Unchanged throughput gate

Command, with the same service URLs and `GOTOOLCHAIN=go1.26.12`:

```sh
EVENTRELAY_LOAD=1 go test -count=1 -timeout 90s -run '^TestSustainedDelivery$' -v ./tests/load
```

The gate source and test harness are unchanged from M5: four producers, four
single-delivery workers, GOMAXPROCS 4, 10,200/min pacing, **10,000 durable deliveries
within 60 seconds**. Completed with:

```text
delivered=10000 attempts=10000 elapsed=58.8568799s rate_per_min=10194.22
ingest_p50=7.619ms ingest_p99=14.0575ms
heap_after_gc=[2289416 2413616 2367096 2434688 2379928]
--- PASS: TestSustainedDelivery (60.62s)
```

The measured interval is 58.8568799s; fixture setup/teardown is outside that interval.
The unchanged embedding harness does not enable background retention; the separate
worker integration case exercises enabled maintenance. This result preserves the
existing gate; it is not a sustained-load qualification with maintenance backlog,
tracing, overload or ordered mode enabled. Those M6 gates remain open.

## Limits and remaining work

No source push, PR, hosted M6 CI, tag or release. No frontend/browser requalification
or dependency audit was rerun for this backend-only, dependency-neutral slice.
Physical Redis-container restart fixtures remain opt-in and were not selected in
these suite runs; the new maintenance-outage test used an unreachable Redis URL.
No clean-VM backup/restore, production purge or deployment rehearsal was performed.
Retention does not establish tracing, durable capacity accounting, endpoint ordering,
or M6 overload/resource budgets. See the [phase checklist](../phases/M6.md).
