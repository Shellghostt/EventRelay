# M6 ER-033 ordering validation

Validated 2027-01-01 after resuming the user-requested pause. Source/test head:
`14e253af2b6fba284559ce5aa9a25893e615ef31` (runtime/API `83b32a1`, dashboard `4a24a6e`).
The last previously published tracing head was `50da0bd`, with seven passing
[CI jobs](https://github.com/Shellghostt/EventRelay/actions/runs/52538124468).
Those results do not validate this later ordering implementation. M6 production
qualification remains incomplete; no PR merge/tag/release or production migration
is claimed by this record.

## Environment and checks

Windows amd64, explicitly selected Go **1.26.12**, Node **22.22.3**, Docker Engine
29.9.2, PostgreSQL **16.16**, Redis **7.2.17**. AMD Ryzen 5 5600H (6 cores/12 logical
processors), approximately 16 GiB installed RAM, Docker memory limit 7.429 GiB.
Fresh owned containers used localhost ports 1807/1810 initially; physical Redis
restarts changed its random port and the existing verified mapping helpers resolved it.
All schemas, data, stream keys and browser identities were synthetic. Existing
project data and the primary EventRelay checkout were untouched.

| Check | Result |
|---|---|
| Final full native `go test -race -count=1 -timeout 180s ./...` with real services | Passed; integration package 113.817s |
| Ordered admission/claim/recovery/replay/identity/API/failure fixtures | Passed; 14 default ordering tests, including deterministic race subcases |
| Physical M4 Redis restart regression, original 90s timeout | Passed; test 2.95s |
| Physical M5 Redis restart regression, original 90s timeout | Passed; test 2.88s; 2 outage admissions and 2 recovered deliveries |
| New physical ordered Redis restart fixture, 90s timeout | Passed; test 2.65s; 2 outage admissions, 2 durable deliveries, exactly 2 attempts and receiver sequence `[0,1]` |
| TypeScript, frontend lint, 8 Vitest tests | Passed |
| Real Playwright browser suite | All 9 passed in 27.2s, including ordering enable/disable and active-backlog rejection |
| Embedded frontend build/reproducibility | Passed; clean generated-asset comparison after rebuild |
| Frontend license review / audit | 155 locked packages reviewed; no vulnerabilities |
| Go vet / golangci-lint / formatting | Passed; 0 issues |
| `go mod verify`; `govulncheck ./...` | All modules verified; no vulnerabilities found |
| Original `tests/load` and `tests/testutil` against `50da0bd` | Unchanged |

The physical ordering fixture is opt-in during normal suites and was executed
separately against the exact disposable container ID. It is also added after the
existing M4/M5 physical restart steps in CI. No existing timeout or delivery budget
was enlarged. The browser runner now uses the project's Go 1.26.12 pin rather
than its stale 1.26.11 override.

## Behavioral evidence

- Sixteen admissions race across independent Store pools, receive sequences 1–16
  and are then assigned tied timestamps. Reversed concurrent claim requests yield
  only sequence 1; blocked claims create no attempts. Subsequent completions retain
  strict head progression and reconcile active capacity to zero.
- A head's one-hour future retry blocks both later publication and claim. Lease
  recovery with budget remaining keeps that head and charge; exhaustion dead-letters
  it and advances. Stale completion is fenced. A 410 blocks the remaining backlog
  until the existing guarded re-enable path succeeds.
- Tail replay respects durable capacity; a denial rolls back its archive and state.
  Older/unsequenced replay conflicts. A new admission advances the tail. Retention
  of the latest event cannot make an older retained event replayable. Drained mode
  disable restores compatible unordered replay without resetting the counter.
- Deterministic locks force both replay/admission race outcomes: replay establishes
  its position first and a new event follows, or a committed new admission makes
  the earlier replay conflict without rewriting history.
- A mode change waiting behind an accepted admission observes pending work and
  conflicts. Once drained it succeeds at the current revision. API tests verify
  explicit error types, revision preservation and cross-tenant 404 isolation.
- Duplicate receipts and capacity-denied rollback do not advance sequence identity.
  Identity/counter rewinds are rejected. Exhaustion does not wrap and returns an
  explicit HTTP 409. Old ordered runtime operations and direct younger-head claims
  fail at the database compatibility guards without changing work.
- Recovery blocked on its final endpoint lock still allows an admission fixture
  to acquire capacity within a 100-ms lock timeout. This verifies that recovery
  pre-locks all endpoints before taking shared capacity, rather than relying on
  timing to avoid an inversion.
- An actual receiver applies a side effect and aborts the first response. The worker
  retries that head before the next event; observations `[0,0,1]` demonstrate that
  sender ordering does not make effects exactly once. Tenant lease quotas remain
  independent, and one tenant's active lease does not globally order another tenant.
- Migration refuses legacy unimplemented ordered flags atomically, preserves the
  prior schema on failure, is repeatable after explicit fixture resolution and
  leaves old event identities unsequenced. No historical order is invented.
- Browser tests use a fresh disabled synthetic backlog for the rejection case,
  avoiding dependence on whether an earlier re-enable has already drained work.
  Existing session, tenant revocation, CSRF, XSS/rendering, mobile and accessibility
  checks pass. [M6 screenshot](../images/dashboard-m6.png) uses synthetic fixtures;
  the historical M5 screenshot is preserved.

## Controlled head-of-line cost

One worker instance with four delivery goroutines, eight pre-admitted events and
a controlled 20-ms receiver delay, measured separately from the original load gate:

```text
ordered=false deliveries=8 attempts=8 elapsed=167.6877ms peak_receiver_requests=3
ordered=true  deliveries=8 attempts=8 elapsed=369.6554ms peak_receiver_requests=1
```

The ordered case observes IDs in admission sequence and never overlaps receiver
requests in this controlled healthy fixture. It costs about 2.2× elapsed time here.
This small local comparison is not a general throughput promise, strict receiver
ordering guarantee, RSS measurement or a substitute for the M6 release workload.

## Unchanged original throughput gate

With the owned service URLs and `GOTOOLCHAIN=go1.26.12` configured:

```sh
EVENTRELAY_LOAD=1 go test -count=1 -timeout 90s -run '^TestSustainedDelivery$' -v ./tests/load
```

Original four producers, four single-delivery worker instances, GOMAXPROCS 4,
original pacing and **10,000 durable deliveries within 60 seconds**, unordered:

```text
delivered=10000 attempts=10000 elapsed=58.8523935s rate_per_min=10195.00
ingest_p50=6.8288ms ingest_p99=14.0696ms
heap_after_gc=[2470216 2522064 2554904 2510384 2596264]
--- PASS: TestSustainedDelivery (63.31s)
```

The measured interval excludes fixture setup/teardown. The original harness leaves
tracing/background retention disabled. Their enabled behavior has separate fixtures;
no combined M6 sustained overload/RSS or ordered 10k throughput result is inferred.

## Corrections and limits

An initial exhaustion test exposed its HTTP error mapping in the wrong branch;
the mapping was moved into admission error handling and the 409 assertion passes.
A tenant-quota test initially omitted owner IDs from the minimal API helper result;
the fixture was corrected, without relaxing tenant filtering. Receiver lost-response
and browser active-backlog fixtures use real runtime behavior, not changed budgets.

No new application dependency was introduced. Local container-image rebuilds and
clean-VM install/backup/restore were not performed. Sustained combined overload,
resource qualification and operational deployment evidence remain M6 gates.
Hosted CI results must be associated with their exact published head.
