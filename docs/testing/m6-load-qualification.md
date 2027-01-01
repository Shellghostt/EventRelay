# M6 ER-034 load and resource qualification

Status: **in progress; performance gates are failing**, 2027-01-01.
This is measurement evidence, not M6 completion or a release claim. Runtime
source is the published ordering head `f5fc63f`; the measured test binary includes
qualification harness commit `5a876e329acf9a0f3aa389b9ac4efe7a230e5280`.
[ADR 0015](../adr/0015-m6-load-qualification-method.md) defines the method without
changing PLAN section 14 or the original `tests/load` gate.

## Reproduce

From PowerShell 7 with Docker and Go installed:

```powershell
./tests/qualification/run.ps1 -Mode smoke
./tests/qualification/run.ps1 -Mode full
```

Use a new output directory for each invocation. The runner compiles Linux test
binaries with Go 1.26.12, creates exclusively labeled disposable containers and
an isolated network, records exact source/dirty state, versions, container details,
JSONL samples and logs, then removes only ownership-verified fixture IDs and their
anonymous volumes. It runs the unchanged original load gate independently even
if the new qualification fails. A nonzero qualification result remains a failure.
The default evidence location, `tests/load/results/<run ID>`, is ignored by Git.
The initial manual execution's raw evidence is outside the repository at
`D:/Dev Repo/.codex-temp/m6-qualification/results`.

Smoke exercises short scenarios and reconciliation only. It cannot qualify a
five-minute target. Full execution runs two 150-second delivery-envelope phases,
30 seconds of overload, a short admission recovery check, and a separate 300-second
ingest target. Each phase has a separately measured, at most 120-second drain.
The two delivery-envelope phases are separated by that drain; they are not a
continuous five-minute healthy performance result.

## Workload and environment

- Linux amd64 Go **1.26.12** test executable; four independent API Store/Redis
  instances, four independent single-delivery workers, 64 bounded producers and
  a 128-job driver queue. Real loopback HTTP ingress and receiver.
- Sixteen endpoints in the synthetic bootstrap tenant; one ordered, fifteen
  unordered. Tenant ingest rate/burst explicitly set to 10,000 for this schema
  so the shipping 500/s tenant quota does not replace the service-capacity test.
- Tracing sampled at 100%; an owned OTLP HTTP receiver returns success, then 503.
  Retention runs in all four workers, removes 32 real claimed/finished aged seed
  events at startup, and continues its one-minute maintenance schedule. This is
  not a sustained stream of newly eligible purge candidates.
- PostgreSQL **16.16**, Redis **7.2.17**. Default 100,000-event / 1-GiB charged-byte
  durable capacity except the explicit overload phase's **128-event** fixture cap.
  That phase adds a 50-ms receiver delay, then removes it for the bounded drain.
- All three containers share CPU affinity **0–3**. Memory limits: combined Go
  process **4 GiB**, PostgreSQL **2 GiB**, Redis **512 MiB**. Docker Engine 29.9.2
  has 7.429 GiB available on the Windows/Ryzen 5 5600H host; data resides on D:.
  This constrained shared Docker Desktop host is not the clean dedicated
  4-vCPU/8-GB VM requested by PLAN; no qualification on that VM is inferred.
- Five-second samples include aggregate Go heap/goroutines, Linux process RSS/CPU,
  trace and retention counters, durable backlog and Docker usage for all fixtures.
  The Go process also contains producers, receivers and all eight service objects.
  These samples do not establish each production process's idle-memory target.

Payloads are small synthetic JSON objects with an integer. No production data,
keys, bodies, endpoints or external telemetry backend is used. Original
`tests/load` and `tests/testutil` are unchanged.

## Full combined workload

| Phase | Offered | HTTP 202 / durable / delivered / attempts / receiver calls | HTTP 429 | Driver drops | Accepted p99 | First-attempt p99 | Extra drain |
|---|---:|---:|---:|---:|---:|---:|---:|
| Healthy exporter, 150s | 25,500 | 25,500 each | 0 | 0 | 109 ms | 45.246 s | 21.063 s |
| Exporter 503, 150s | 25,500 | 25,354 each | 0 | 146 | 550 ms | 171.453 s | 73.486 s |
| Overload, 30s | 60,000 | 1,416 each | 40,665 | 17,919 | 347 ms | 22.011 s | 2.005 s |
| Admission restored, 5s | 850 | 850 each | 0 | 0 | 113 ms | 2.519 s | 3.004 s |

All 429s in the overload phase are `capacity-exceeded`, with positive integer
Retry-After. HTTP/transport errors and invalid retry hints are zero. Driver drops
are offers never sent, not service rejections or admissions. All accepted events
in these phases are durably completed after their stated drains; attempts and
receiver calls reconcile exactly. No ordered first-attempt progression violation
or capacity-ledger drift was found. All phases end with zero active work.
First-attempt latency is calculated from persisted `a.started_at-e.received_at`;
it includes time inside the admission transaction, not just time after commit.

These are **failed latency/performance results**, despite eventual delivery. At
the end of the healthy offer interval only 22,276 events were delivered; the
exporter-down interval completed 16,607 before its drain. The p99 targets remain
ingest <50 ms and first attempt <250 ms. The recovery phase establishes restored
admission and eventual completion, not recovered latency performance.

## Five-minute ingest target

The independent test offers 2,040 events/s for 300 seconds, with headroom for
final response time, and requires at least **2,000 measured accepted events/s**,
zero driver drops/rejections/errors and accepted p99 <50 ms. Default durable
capacity is unchanged. It **failed**:

| Measurement | Result |
|---|---:|
| Offered | 612,000 |
| Driver drops, never sent | 542,566 |
| HTTP 202 / durably committed | 69,434 each |
| HTTP 429 / other HTTP or transport errors | 0 / 0 |
| Offer and final-response interval | 301.148 s |
| Measured accepted rate | **230.565/s** |
| Accepted-ingest p99 | **1,530 ms** |
| Driver scheduling p99 | 845 ms |
| Delivered / attempts / receiver calls after bounded drain | 39,280 each |
| Additional drain interval | 120.392 s |
| Active work at final drain poll | 30,161 |

Only 14,729 events were delivered at offer end. The active-work poll and subsequent
completion query in this first harness revision are separate snapshots; seven
more events finished between them. No inconsistent raw value is silently rewritten.
The harness now captures active/delivered/durable counts in one statement snapshot
(`31f5633`). It also reports first-attempt observation coverage (`63beddc`): the
baseline's 374.076-second first-attempt p99 covers observed first attempts only,
excluding never-attempted active work. It cannot qualify latency for all admissions.

The driver is deliberately bounded at 64 producers/128 queued jobs. Its drops and
scheduling delay mean the desired offered load was not all transmitted. Accepted
latency/rate under this configuration fails, but this is not proof of a universal
service ceiling across concurrency/hardware/deployment choices. Unfinished rows
are durably active work, not completed deliveries or evidence of missing commits.
Disposable schemas are removed during test cleanup after the failed measurement.

## Resource observations

The first full run exits **1**: combined fixture 440.72s and ingest-target fixture
423.43s. Its raw JSONL contains 176 application samples; external Docker sampling
contains 119 sets for the three owned containers.

| Aggregate Go process | Combined fixture | Ingest-target fixture |
|---|---:|---:|
| Maximum observed Linux process RSS | 53.83 MiB | 56.51 MiB |
| Maximum observed allocated Go heap | 20.69 MiB | 21.47 MiB |
| Maximum observed goroutines | 541 | 589 |
| Maximum sampled active events | 8,612 | 54,578 |
| CPU seconds between first/last samples | 234.86 | 282.88 |

Across the full Docker sample set, mean CPU usage is approximately 0.62 cores
for the combined application/driver, 1.03 for PostgreSQL and 0.13 for Redis.
Maximum observed cgroup working sets are 40.19 MiB, 386.8 MiB and 5.234 MiB
respectively. Working-set and process-RSS definitions differ; they are not
interchangeable. These observations do not establish a general memory bound,
each production process's <150-MB idle target, or a dedicated-VM performance pass.

## Investigation and remaining gates

PostgreSQL snapshots during the run show transaction-ID waits in event admission
and completion while blocking transactions commit with WALSync/WALWrite waits.
The shared capacity row and tenant lease accounting are candidates for further
profiling; these snapshots do not prove a sole cause or justify changing durability.
Preserve the failed baseline and measure any fix against the same workload.

The independent unchanged original gate also **failed** when run immediately
after stress against the same constrained PostgreSQL/Redis fixtures, in a fresh
schema and fresh test process:

```text
delivered=10000 attempts=10000 elapsed=1m11.013604806s rate_per_min=8449.09
ingest_p50=17.466704ms ingest_p99=101.733705ms
heap_after_gc=[2562176 2554224 2648536 2683488 2743480]
--- FAIL: TestSustainedDelivery (71.70s)
```

The 60-second budget, four producers/four workers, GOMAXPROCS 4 and original
pacing/assertions are unchanged. All deliveries finish, but too late. The prior
native Windows 58.852-second pass in the ordering record remains historical
evidence for that environment, not an override for this failure. PostgreSQL logs
also record repeated WAL-triggered checkpoints during the long run; further
profiling must distinguish contention, storage/checkpoint effects and deployment
configuration. No durability or resource limit was weakened to obtain a pass.

## Runner validation and fresh repetitions

The PowerShell runner was executed end to end on fresh owned fixtures. An initial
fresh repetition at `1bbbf59` also failed the unchanged original gate: 9,963
delivered / 9,971 attempts at 68.866s, before its existing drain deadline expired.
The latest repetition at `dda9ff4b421561263b7164d25ed70b89d82d7941` succeeds:

```text
mode=smoke qualification_exit=0 original_load_exit=0
delivered=10000 attempts=10000 elapsed=58.848017891s rate_per_min=10195.76
ingest_p50=3.175037ms ingest_p99=80.134314ms
heap_after_gc=[2372184 2439936 2480424 2698952 2581528]
--- PASS: TestSustainedDelivery (62.25s)
```

All attempts/deliveries and the 60-second budget remain exact. This slice changes
test tooling and documentation; it introduces no application runtime optimization.
Keep both failures and this pass: a fresh successful repetition does not establish
long-run stability or erase the full qualification's failures.

Smoke mode now consistently checks functional reconciliation/expected admission
and saturation behavior; full mode alone enforces the five-minute latency/rate
targets. The initial harness accidentally enforced the combined full latency
thresholds in smoke too; `dda9ff4` corrects that mode distinction, preserving every
full-mode threshold and the original gate in both modes. For example, the final
smoke's short healthy phase records 161-ms ingest / 669.913-ms first-attempt p99;
its functional pass is explicitly **not** a latency qualification. The initial
failed full baseline remains the full-mode evidence, not the smoke result.

The latest smoke verifies explicit first-attempt coverage and coherent active/
delivered snapshots; all accepted events finish in every short phase. The runner
retains raw logs, returns nonzero for performance failures, and cleans up its exact
owned containers/anonymous volumes/network on both success and failure. Final
label inventories show no remaining task fixtures. Existing project data is unused.
The runner also records container ownership before starting it. An injected missing
entrypoint verifies that a created-but-unstartable container remains tracked for
cleanup; a normal start/exit and both ownership-verified removals pass separately.

Local default native `go test -race -count=1 ./...`, vet and full-repository lint
pass (0 lint issues); real-service/opt-in tests skip in that default invocation.
The independent real-service full and smoke executions above are their actual
evidence. Documentation links and unchanged original fixture comparisons pass.
Hosted CI must be associated with its exact head and does not execute these opt-in
full-performance scenarios by default.

ER-034 remains open until the unchanged budgets pass with the
required hardware evidence, including the 10,000-event periodic process-kill
scenario and per-process idle measurements. Clean-VM operational exercises remain
ER-036; release approval remains separate.
