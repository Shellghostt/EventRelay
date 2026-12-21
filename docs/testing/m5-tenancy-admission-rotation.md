# M5 tenancy, admission and rotation validation

Branch: `feat/m5-implementation`, based on accepted ADR commit `5d68631` and merged M4 `3d6bd75`.
Original measurements: 2026-11-23. Handoff resumed: 2026-12-21.
Status: **implemented; functional gates pass, current throughput gate fails; publication/final CI pending**.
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
| 11. Canonical Go/service/load/audit gates | Gate table and measurements below | Original pass; December throughput recheck fails |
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

### Current native throughput limitation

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
native performance gate remains open. No timeout, delivery count, worker count, fsync setting or
durability assertion was relaxed.

The unchanged M5 test also ran with Go 1.26.12 in `golang:1.26.12-alpine`, `CGO_ENABLED=0`,
four CPUs and a 2 GiB container memory limit, using the task-owned Docker network and the actual
workspace mounted read-only. It **fails** too: **8,872 deliveries**, 8,874 started attempts in
**68.834534398 s**, ingest p50/p99 **8.504936/36.895878 ms**. Post-GC heap samples:
`2548936, 2593024, 2389696, 2571064, 2595872`. The container removed itself on exit; no deployment
or volume was removed. This comparison is additional failed evidence, not a substitute acceptance.

The December work therefore ends with functional/race/security/build/browser/upgrade/restart checks
passing and the current throughput requirement **unmet**. Resolve performance on a host that can
reproduce the M4 baseline, then rerun the unchanged load scenario before declaring local acceptance.
The profiles and comparison logs remain local in `.tmp/`. No speculative production optimization
or weaker acceptance assertion was introduced to obtain a passing result.

## Publication handoff

The accepted local implementation scope excludes publication. Final cross-platform CI, branch/PR
publication and review remain pending; no merge, release, protection change or Docker prune is authorized.
The prepared [PR description](../reviews/m5-pr-description.md) states the coordinated upgrade and gates.
Apply migration 0005 only after stopping/draining M4 API/workers; mixed runtimes are unsupported.
Task-owned PostgreSQL/Redis services remain running at ports 55442/56384. They can be stopped with
`docker stop m5-eventrelay-postgres-1 m5-eventrelay-redis-1` without deleting their volumes.
