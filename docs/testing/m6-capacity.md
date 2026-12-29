# M6 ER-032 local capacity validation

Date: 2026-12-29. Runtime source: `24266e34da224d7fb2586fb5131c2e7ac018c15e`.
Built on the published retention slice `370e2d0`, whose seven
[GitHub CI jobs passed](https://github.com/Shellghostt/EventRelay/actions/runs/52526934921).
This record validates capacity locally; that earlier CI run does not cover this code.

## Environment and method

Windows amd64, explicitly selected Go **1.26.12**, AMD Ryzen 5 5600H (6 cores/12
logical processors), 16,471,834,624 bytes physical RAM. Docker Engine 29.9.2 with
fresh owned PostgreSQL **16.16** and Redis **7.2.17** containers. Their image IDs:

- PostgreSQL: `sha256:e7642ac3e515e24afb33f63eb6a21f3326e4c0ae6110129f5ef206ee48502c93`
- Redis: `sha256:2f66de68111e64c3927859f158f8e666066dae2b97d9f82770a6f37a5aa1c335`

Only synthetic test schemas/stream keys were used; service endpoints were localhost
ports 42659/42661. All normal project databases/volumes were untouched. Original
`tests/load` and `tests/testutil` are unchanged from published retention/M5.

## Executed evidence

| Check | Result |
|---|---|
| First nine `TestM6Capacity*` integration tests, real services | Passed, 25.022s; includes 100,001-row failed-upgrade fixture |
| `go test -race -count=1 -timeout 240s ./...`, real services | Passed natively; integration package 107.401s |
| Two subsequently added Redis-down/410 lock-order tests under native race | Both passed, 4.750s |
| `go test -race -count=1 ./internal/ingest` including both buffer-bound subtests | Passed, 2.672s |
| `go vet ./...`, `golangci-lint run ./...` | Passed; 0 issues |
| Local OpenAPI validation | 3 YAML documents, 257 resolved references, 26 JSON Schema definitions; both replay routes declare 429 |
| `git diff --check`; load/harness comparison against `370e2d0` | Passed, unchanged load/harness |

Fixtures demonstrate:

- At count=1, fresh admission returns `429 capacity-exceeded` and positive
  Retry-After, a live receipt still returns 200, changed-body reuse returns 409,
  and neither rejected request commits an event/receipt.
- Two independent Store pools/routers race 32 unique admissions against count=7:
  exactly seven commit, 25 reject, and the ledger matches actual active rows/bytes.
- Canonical JSONB UTF-8/event-type bytes fit exactly at the byte boundary; another
  event or payload expansion is rejected. Forging `admission_bytes=0` cannot shrink
  the charge. Count and bytes are independently enforced.
- A full deployment rejects replay without changing archived cycles, terminal state
  or replay count. Cancellation releases a slot; the same replay then commits once.
- Claim/retry/expired-lease recovery retain one charge; stale/duplicate completion
  is fenced; terminal completion releases once; replay reacquires; endpoint and
  tenant cascades release their active rows. Ledger totals reconcile throughout.
- Rolled-back inserts and ignored `ON CONFLICT DO NOTHING` inserts do not leak
  charges. A missing ledger causes 500 without a retry hint, not healthy 429.
- An unreachable Redis limiter still fails open as before; durable PostgreSQL
  capacity denies the second new event while admitting the original duplicate.
- A blocked 410 completion must wait for an endpoint share lock before acquiring
  capacity. While it waits, the admission fixture acquires capacity within a
  100-ms lock timeout; after release the 410 completion succeeds. This exercises
  the endpoint/capacity lock inversion rather than relying on a lucky race.
- Upgrade backfills active rows only and preserves histories. An oversized existing
  100,001-event backlog fails migration atomically, leaving schema 0006 and no new
  column/ledger; no work is deleted and caps are not raised silently.
- Across two routers, 64 blocked body readers hit the request-count bound; two
  32-MiB reservations independently hit the byte bound. The excess request returns
  429 without reading its body. Read errors release all reservations for reuse.

## Original throughput gate

```sh
GOTOOLCHAIN=go1.26.12 EVENTRELAY_LOAD=1 go test -count=1 -timeout 90s -run '^TestSustainedDelivery$' -v ./tests/load
```

With the owned real-service URLs set, the original four producers/four single-worker
instances, GOMAXPROCS 4, original pacing and **10,000 deliveries within 60s** passed:

```text
delivered=10000 attempts=10000 elapsed=58.8580677s rate_per_min=10194.01
ingest_p50=8.0939ms ingest_p99=16.5894ms
heap_after_gc=[2282680 2337464 2363592 2425800 2468864]
--- PASS: TestSustainedDelivery (63.82s)
```

The gate's measured interval excludes fixture setup/teardown. All admissions and
completions exercise the new durable ledger and ingest guard. The unchanged test
harness does not enable background retention; its enabled-maintenance behavior
has separate [retention fixtures](m6-retention.md).

## Remaining qualification

The 32-request race is functional saturation evidence, not a sustained offered-load
or RSS qualification. The logical body reservation bound is not an RSS measurement.
M6 still needs prolonged overload/error accounting, combined maintenance backlog,
tracing, ordering and clean-VM operations. No frontend source/assets changed; local
browser tests, physical Redis-container restart fixtures and a new dependency audit
were not rerun in this slice. Existing default-suite skips remain skips. Publication
and any new hosted CI outcome must be checked independently after this local record.
No PR merge, tag, v1 release or production migration has been performed.
