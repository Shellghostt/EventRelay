# M5 tenancy, admission and rotation validation

Branch: `feat/m5-implementation`, based on accepted ADR commit `5d68631` and merged M4 `3d6bd75`.
Original measurements: 2026-11-23. Handoff resumed: 2026-12-21.
Status: **implemented and verified locally, including repeated native throughput passes; branch published; final CI pending**.
No M5 merge or release readiness is claimed. Original logs remain in the ignored local `.tmp/` directory.

Contracts: [requirements](../phases/M5.md), [ADR 0007](../adr/0007-m5-tenancy-keys-limits-and-rotation.md),
[usage and coordinated upgrade](../guides/tenants-keys-admission-and-rotation.md),
[bearer API](../../api/openapi.yaml), [M5 API](../../api/m5.openapi.yaml) and
[browser API](../../api/dashboard.openapi.yaml).

## Environment and reproduction

Windows amd64, AMD Ryzen 5 5600H; original Go 1.26.11, patched Go 1.26.12,
GNU Make 4.4.1 and native x64 GCC.
The load scenario uses four logical processors. Task-owned Compose project `m5-eventrelay` provides
PostgreSQL 16 and Redis 7.2 at ports 55442 and 56384 with persistent, project-owned volumes.
Each integration fixture uses a unique PostgreSQL schema and Redis stream namespace and cleans its
own fixture. Existing deployment data/volumes are preserved.

```powershell
$env:GOTOOLCHAIN='go1.26.12'
$env:EVENTRELAY_TEST_DATABASE_URL='postgres://eventrelay:eventrelay@127.0.0.1:55442/eventrelay?sslmode=disable'
$env:EVENTRELAY_TEST_REDIS_URL='redis://127.0.0.1:56384/0'
$env:CC='C:\Users\Aditya\AppData\Local\Programs\MSYS2-Go-x64\msys64\ucrt64\bin\gcc.exe'
$env:PATH=(Split-Path $env:CC)+';'+$env:PATH
$env:CGO_ENABLED='1'
make VERSION=m5-local test race lint build
make VERSION=m5-local frontend-check frontend-browser
$env:EVENTRELAY_TEST_REDIS_CONTAINER=(docker inspect --format '{{.Id}}' m5-eventrelay-redis-1)
go test -race -count=1 -timeout 90s -run '^TestM[45].*AcrossRedisContainerRestart$' -v ./tests/integration
$env:EVENTRELAY_LOAD='1'
go test -count=1 -timeout 120s -run '^TestSustainedDelivery$' -v ./tests/load
```

Run physical restart cases serially against only the task-owned container. Ordinary test/race gates
skip opt-in restart/load cases without their variables. Service tests skip without both service URLs;
such skips do not establish integration acceptance.

## Original local results

| Gate | Observed result |
|---|---|
| Canonical Go test with real services | All packages passed; integration 64.258 s |
| Canonical native Windows race with real services | All packages passed; integration 71.113 s |
| Canonical lint/build, final rerun | 0 lint issues; both native binaries built |
| Frontend type/lint/unit/build/license/audit | Passed; 8 unit tests, 155 declared-license checks, no npm vulnerabilities |
| Real Chromium browser suite | 8 tests passed in 21.8 s, including tenant session revocation |
| Docker build from final embedded assets | Passed, image `eventrelay:m5-local` |
| Module verification | All modules verified |
| Go vulnerability check | Saved result: no vulnerabilities found; see recheck for current result |
| Seeded M4-to-M5 migration | Passed, with repeat migration, ownership and old-runtime rejection |

The first final lint invocation found three unchecked test cleanup errors. Those were corrected;
`.tmp/m5-final-lint-build.log` records the successful rerun. The production implementation did not
change for that lint correction. The earlier load failure and subsequent optimization are recorded below.

## Acceptance mapping

Rows follow the phase checklist. Test names below refer to committed source rather than inferred behavior.

| Criterion | Evidence | Local status |
|---|---|---|
| 1. Key material, exact bounded Argon2id parameters, wrong/revoked keys, metadata | `TestAPIKeysAuthenticateWholeValueAndBoundPHCParameters`, `TestM5KeyCreationMetadataHashFailureAndRetainedRecordCapacity`, tenant bearer/session test | Passed |
| 2. All tenant inspection/mutation/cursor paths | `TestM5TenantBearerCookieRevocationAndEveryInspectionScope` | Passed |
| 3. Revoke/disable and separate bootstrap authority | Same tenant bearer/cookie test; `TestM5CancelledTenantAuthenticationReturnsUnavailable` | Passed |
| 4. Concurrent duplicates, 200/202/409 and expiry | `TestM5ConcurrentIdempotencyBeforeQuotaConflictExpiryAndPublication` | Passed |
| 5. Validation, scope, atomic receipts and no duplicate quota/publication | Above plus `TestM5IdempotencyValidationScopeRawDigestAndAtomicRollback` | Passed |
| 6. Buckets, finite outage/degraded behavior and physical restart | `TestM5RedisTenantBucketsEnforceAtomicBurstAndPolicyChanges`, `TestRedisAdmissionTimeoutIsBoundedAndCallerCancellationDoesNotFailOpen`, `TestM5AdmissionAndTenantDeliveryAcrossRedisContainerRestart` | Passed |
| 7. Cross-worker tenant capacity, expiry and unchanged fences | `TestM5TenantDeliveryCapacityAndAllTenantRecovery`, `TestM5CompetingClaimsRespectOneTenantCapacity`, existing M2–M4 fence/retry suites | Passed |
| 8. Rotation, expiry, original vectors and stale 410 | `TestM5SecretRotationTwoDirectionsExpiryAndOld410`, `TestM5ClaimChecksPreviousSecretExpiryAfterEndpointLock`, `TestRotationPreservesSingleHeaderAndAuthenticatesBothGenerations` | Passed |
| 9. Secret-free output and bounded resource work | `TestM5SecretBearingDatabaseFailureDoesNotEnterResponsesOrLogs`, key capacity/PHC/cancellation tests, `TestM5ExpiredSigningMaterialCleanupIsBoundedAndPreservesRevisions`, browser storage/revocation checks | Passed |
| 10. Seeded upgrade, ownership and old-runtime fences | `TestM5UpgradePreservesHistoryAndRejectsOldAdmissionAndOwnership` | Passed |
| 11. Canonical Go/service/load/audit gates | Gate tables and final throughput fix below | Passed locally; initial failures retained as history |
| 12. Locked frontend/assets/browser/API contract | Frontend and browser gates; three OpenAPI documents | Passed locally |
| 13. Evidence, resource measurements, docs and explicit skips | This record, phase checklist, README/PLAN/CHANGELOG and usage/upgrade guide | Recorded |
| 14. Published final Windows/Ubuntu/macOS/integration/frontend/lint/security CI | Not published under local implementation authorization | **Pending** |

## Resource and recovery measurements

The unchanged 60-second bounded delivery scenario initially delivered 8,917/10,000. Claim processing
held the shared tenant lock across multiple database round trips. The final implementation retains
event → tenant → endpoint lock ordering and the authoritative tenant lease count, while combining
the endpoint/quota/update/attempt work into one SQL statement after acquiring the tenant lock.
Previous-secret expiry is evaluated after endpoint lock acquisition, including a wait across expiry.

Final run: **10,000 delivered, exactly 10,000 attempts in 58.8410124 s**, or **10,196.97/min**.
Ingest p50/p99: **7.6013/13.1635 ms**. Post-GC heap samples (bytes):
`2371968, 2506464, 2448376, 2520848, 2514728`. This is the bounded in-process load scenario;
the four-process Compose load scenario was not rerun for M5.

Twelve key hash/verification lifecycles retained **3,912 bytes** after GC
(`184296 → 188208`) with **zero goroutine delta**. Ten benchmark verifications at four processors
measured **81.848060 ms/op**, **33,557,592 B/op**, **40 allocations/op**. This supports the fixed
32 MiB KDF allocation and two-operation process bound; it is not a production capacity guarantee.

The optimized admission measurement used two bucket clients with 20 contending checks: four accepted,
16 denied, with another tenant retaining four independent tokens; total elapsed **19.1967 ms**.
Sixteen competing claims through two independent stores admitted exactly two leases and denied 14
without extra attempts in **164.5997 ms**.

Physical M5 Redis stop/start admitted two durable events during outage, returned 200 for a duplicate
and incremented the degraded counter by two. Outage admission elapsed **38.2559 ms**; two deliveries
recovered in **114.3532 ms** after restart. The M4 physical restart regression also passed, retaining
one completed cycle, replay count one and two lifetime attempts with one destination call.

## Dependencies and packaging

The [Go inventory](m5-go-dependencies.json) records exact module versions, checksums, license-file
digests and source manifest hashes. Those manifest hashes still match at handoff. Runtime notices are
included in [THIRD-PARTY-GO-LICENSES.txt](../../THIRD-PARTY-GO-LICENSES.txt) and copied into the image.
Frontend dependencies remain locked and their generated notices are embedded with the dashboard.
The inventory records declared licensing.

## 2026-12-21 resumed validation

The pinned toolchain and stopped task-owned services were restored. The first browser attempt could
not launch because the locked Chromium executable was absent; installing that browser resolved it.
Frontend type/lint/unit/build/license/audit checks passed again (8 unit tests, 155 declared-license
checks, zero npm findings). The rebuilt asset filenames and bytes match the saved M5 assets.

The original Go 1.26.11 test recheck passed (integration 68.512 s). Its race run exposed a test timing
assumption: concurrent receipt/database assertions could exceed the one-second token refill interval,
so the later new-key request correctly returned 202 rather than the expected 429. The test now seeds
only its isolated Redis bucket as empty with a future Redis-clock timestamp before the denial check.
The production limiter and independent real-contention/policy-change tests are unchanged.

The fresh `govulncheck -test ./...` found GO-2026-7052, GO-2026-7051, GO-2026-7049,
GO-2026-7039 and GO-2026-7037 in Go 1.26.11. All report Go 1.26.12 as fixed. The toolchain and Docker
builder were patched under [ADR 0008](../adr/0008-m5-go-security-patch.md), preserving ADR 0007 and
the dependency graph. See [release history](https://go.dev/doc/devel/release#go1.26) and
[the advisory](https://pkg.go.dev/vuln/GO-2026-7039). The patched runtime/test scan reports
**No vulnerabilities found**. Module verification passes and the inventory's updated manifest digest
matches the new toolchain directive; the dependency sums are unchanged.

The patched real Chromium suite passes **8/8 tests** in 1.1 minutes including startup/teardown.
Sixty measured navigations after five warmup rounds retain **352,716 bytes** after GC
(`3556876 → 3909592`, below the 4 MiB budget). The Go 1.26.12 Docker image builds successfully.
All three OpenAPI documents parse and resolve **254 local references**; actionlint passes.
Documentation checks resolve all local file targets with no missing targets.

Patched KDF resource check: 12 lifecycles retain **17,712 bytes**, zero goroutine delta.
Ten verifications at twelve processors: **71.673060 ms/op**, **33,557,484 B/op**, **39 allocations/op**.
These differ in processor count from the original four-processor measurements above.

The patched canonical `make VERSION=m5-local test race lint build` passes in full with real services:
integration **92.413 s** without race and **78.852 s** with native x64 race; lint reports **0 issues**.
Both native binaries and both binaries in the Docker image report `m5-local`. The canonical
`frontend-assets-check` passes against staged M5 assets with no drift.

Both physical container restart cases pass under race (10.786 s total). M5 again commits two events
during outage, returns 200 for the duplicate, and records degraded delta two. Outage admissions take
**40.8458 ms**; recovery delivers both events in **118.6712 ms**. The restart fixture requires a full
container ID; a first invocation using the container name failed fixture validation before stopping
anything. The reproduction command above now resolves the name to its full ID.

### Initial native throughput limitation at `9792ec8`

The fresh Go 1.26.12 native load run **fails** the unchanged budget: **7,228 deliveries**, 7,232
started attempts in **69.7969124 s**, ingest p50/p99 **11.262/50.1139 ms**. Post-GC heap samples are
`2602200, 2540800, 2673160, 2687624, 2765776`; the memory bound holds. This failure is not replaced
by the historical November passing run.

A diagnostic Go 1.26.11 run with CPU/block profiling also fails: 4,834 deliveries, 4,838 started
attempts in 95.6741134 s. Profiling adds overhead, so these timings are not a controlled toolchain
comparison. The CPU profile has no dominant application function (40.22% flat time in Windows
`runtime.cgocall`); database samples include WAL sync and transaction-lock waits. Neither observation
alone identifies a root cause. A short host sample also showed unrelated desktop CPU activity; no
unrelated process was changed or stopped.

The merged M4 baseline `3d6bd75` was checked out into a temporary detached worktree and run against
the same task-owned services with Go 1.26.11, without profiling. Its original unchanged load test also
**fails**, delivering only **3,269/10,000** before its deadline (71.14 s test duration). That worktree
was removed cleanly after the check. This establishes that the current host cannot reproduce the
previously accepted baseline either; it does not establish that M5 throughput is acceptable. The
native performance gate remained open at that handoff. No timeout, delivery count, worker count, fsync setting or
durability assertion was relaxed.

The unchanged M5 test also ran with Go 1.26.12 in `golang:1.26.12-alpine`, `CGO_ENABLED=0`,
four CPUs and a 2 GiB container memory limit, using the task-owned Docker network and the actual
workspace mounted read-only. It **fails** too: **8,872 deliveries**, 8,874 started attempts in
**68.834534398 s**, ingest p50/p99 **8.504936/36.895878 ms**. Post-GC heap samples:
`2548936, 2593024, 2389696, 2571064, 2595872`. The container removed itself on exit; no deployment
or volume was removed. This comparison is additional failed evidence, not a substitute acceptance.

The `9792ec8` handoff therefore had functional/race/security/build/browser/upgrade/restart checks
passing and throughput **unmet**. The profiles and comparison logs remain local in `.tmp/`.
The subsequent measured fix below resolves the blocker on the same native host.

## 2026-12-21 delivery throughput fix

The workload, four workers, four producers, `GOMAXPROCS(4)`, 10,000-delivery/60-second assertion,
exact attempt count and 32 MiB heap-growth bound are unchanged. `tests/load/load_test.go` has no
diff from `9792ec8`. PostgreSQL `fsync` and `synchronous_commit` remain on.

The main cost was network waiting while holding the shared tenant claim lock. An early batching
attempt also queued that lock for stale dispatches, creating extra contention; the final query
preserves early rejection while combining the lock queries. The fix makes the following changes:

- A materialized event-lock query feeds a correlated tenant-lock query in one network exchange.
  Nonclaimable/stale messages acquire no tenant lock. The quota/endpoint/attempt statement still
  starts after acquiring the tenant lock, preserving its fresh READ COMMITTED snapshot and capacity cap.
- Completion row locking and the lease-expiry check use separate, ordered statements in one batch.
  The wall-clock check executes after the row lock wait; retry callbacks still run only after fencing.
- Transaction startup, the local M5 runtime marker and initial locking statements also travel together.
  Claim and completion each use two database network exchanges on their steady successful path. The quota
  check still executes in the second exchange, after the first has acquired the tenant lock.
- Final claim/completion writes and `COMMIT` travel in one exchange. The store holds its connection
  until it has consumed the commit result and checks the commit command tag. SQL errors roll back;
  deferred constraint failures at commit are propagated. No HTTP begins before a successful claim commit.
- Workers create the Redis consumer group at startup and again after read errors, rather than issuing
  `XGROUP CREATE` before every healthy delivery. PostgreSQL republication and Redis-loss recovery remain.

The intermediate batching-only run reached 8,970 deliveries; eliminating stale tenant locks reached
9,598. Both failed the original budget and were retained as failed evidence. Sending COMMIT with the
final writes then passed natively: **10,000 delivered, exactly 10,000 attempts, 58.846147 s**
(**10,196.08/min**), ingest p50/p99 **8.7927/47.4432 ms**. Post-GC heap samples:
`2122608, 2575240, 2654568, 2477080, 2494304`.

That first pass alone was insufficient: a normal-configuration confirmation run still failed at
9,030 deliveries in 68.9612457 s. Transaction startup was then included with the initial reads to
remove another network exchange from both claim and completion. The final verification below uses
that complete implementation and the ordinary database configuration.

Temporary `pg_stat_statements` and I/O timing diagnostics were enabled only on the task-owned
PostgreSQL service. The materialized claim query's cumulative execution time (including lock waits)
fell from 62,802.7 ms over 16,883 calls/9,607 returned rows in the preceding failed run to
6,984.2 ms over 10,619 calls/10,000 returned rows in the passing run. These are workload observations,
not a separate microbenchmark. The extension and all three diagnostic settings were removed/reset
after capture, PostgreSQL was restarted, and normal durability settings were verified again.

`TestM5ClaimLocksEventBeforeTenantAndStaleDispatchDoesNotWait` holds a tenant lock and proves a stale
dispatch returns without waiting; a NOWAIT row-lock probe observes the event lock before the valid
claim can acquire the tenant. `TestM5PipelinedDeliveryRejectsDeferredCommitFailures` injects deferred
constraint failures at both claim and completion COMMIT. It verifies no failed claim is persisted,
failed completion preserves the in-flight attempt/lease, and the same lease can subsequently finish.
Existing competing-capacity, stale-completion, lock-wait expiry, rollback, retry and rotation tests pass.

### Consecutive native confirmation with normal database settings

```powershell
$env:GOTOOLCHAIN='go1.26.12'
$env:EVENTRELAY_TEST_DATABASE_URL='postgres://eventrelay:eventrelay@127.0.0.1:55442/eventrelay?sslmode=disable'
$env:EVENTRELAY_TEST_REDIS_URL='redis://127.0.0.1:56384/0'
$env:EVENTRELAY_LOAD='1'
go test -count=2 -timeout 180s -run '^TestSustainedDelivery$' -v ./tests/load
```

The outer timeout accommodates two complete fixtures; each original 60-second delivery assertion
still executes independently. Both cases pass; package duration including setup/cleanup is 125.977 s.

| Native run | Delivered / attempts | Delivery elapsed | Rate/min | Ingest p50 / p99 | Post-GC heap bytes |
|---|---|---|---|---|---|
| 1 | 10,000 / 10,000 | 58.8455041 s | 10,196.19 | 7.9623 / 51.5754 ms | 2555872, 2633352, 2639024, 2500144, 2722520 |
| 2 | 10,000 / 10,000 | 58.8539129 s | 10,194.73 | 7.1536 / 10.5495 ms | 2407680, 2452840, 2381728, 2453192, 2470904 |

Both retain the original memory bound, with no extra attempts or quota bypass. Temporary database
diagnostics are disabled/removed for these runs; normal `fsync=on` and `synchronous_commit=on` apply.

Final checks on the complete implementation:

| Gate | Result |
|---|---|
| `make VERSION=m5-throughput test`, real PostgreSQL/Redis | All packages pass; integration 60.493 s |
| `make VERSION=m5-throughput race`, native x64 GCC | All packages pass; integration 66.501 s |
| `make VERSION=m5-throughput lint build` | 0 lint issues; both native binaries build and report `m5-throughput` |
| `govulncheck -test ./...` | No vulnerabilities found |
| `make VERSION=m5-throughput docker`, both executable/version checks | Image builds; API and worker report `m5-throughput` |
| Both physical Redis restart cases, under native race | Pass, 15.381 s total; M5 outage admissions 2, duplicate 200, degraded delta 2, recovered deliveries 2 |

The final restart check measured 188.099 ms for outage admissions and 242.7898 ms for two recovered
deliveries while the independent Docker build also ran. The offered-rate load confirmations above
ran serially, without the build or other Go gates competing for resources. Frontend/API contracts and
embedded assets are unchanged by this delivery-only fix; their prior validation remains recorded above.
The branch was subsequently published with the user's authorization; see publication below.

## GitHub branch publication — 2026-12-21

The implementation was split into 15 focused commits plus a separate throughput fix before its first
push. The final Git tree was verified identical to tested local commit `c493cc4`; source and embedded
assets were unchanged. The original local history is retained on backup branch
`backup/m5-before-small-commits-20261221` (not pushed). Historical `9792ec8` references above describe
the original local validation snapshot, not the rewritten published history.

Published branch: [feat/m5-implementation](https://github.com/Shellghostt/EventRelay/tree/feat/m5-implementation).
The initial push at `c58914a` triggered [GitHub CI](https://github.com/Shellghostt/EventRelay/actions/runs/50779197430).
CI was queued when publication was recorded; this documentation follow-up triggers the final-head run.
No passing final M5 CI or merge readiness is claimed yet. No PR, merge, release or main push was performed.

## Publication handoff

Branch publication is authorized and complete. Final cross-platform CI, PR publication and review
remain pending; no merge, release, protection change or Docker prune is authorized.
The prepared [PR description](../reviews/m5-pr-description.md) states the coordinated upgrade and gates.
Apply migration 0005 only after stopping/draining M4 API/workers; mixed runtimes are unsupported.
Task-owned PostgreSQL/Redis services remain running at ports 55442/56384. They can be stopped with
`docker stop m5-eventrelay-postgres-1 m5-eventrelay-redis-1` without deleting their volumes.
