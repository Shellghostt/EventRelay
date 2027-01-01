# M6 ER-031 tracing validation

Date: 2026-12-29. Runtime source: `2f1024865bffae0eec06e1744d8d2da1d7d21852`.
Branch: `feat/m6-implementation`, based on published capacity `f5ab460` whose
[seven CI jobs passed](https://github.com/Shellghostt/EventRelay/actions/runs/52529322903).
That earlier run does not validate tracing; later hosted results belong to their
own exact source head. M6 ordering and overall production qualification remain open.

## Environment and executed checks

Windows amd64, Go **1.26.12** selected explicitly through `GOTOOLCHAIN`, AMD Ryzen
5 5600H (6 cores/12 logical processors), 16,471,834,624 bytes physical RAM. Docker
Engine 29.9.2 with fresh owned PostgreSQL **16.16** and Redis **7.2.17** fixtures.
Only generated synthetic schemas/streams were used; existing project data was untouched.

| Check | Result |
|---|---|
| Final `go test -race -count=1 -timeout 180s ./...` with real services | Passed natively; integration package 119.407s |
| Final targeted tracing unit/race checks plus vet/lint | Passed; 0 lint issues |
| Four `TestM6Tracing*` real-service tests under race | Passed, 9.440s; also included in the full suite |
| Physical M4 Redis stop/start replay regression, original 90s timeout | Passed, test 3.18s; preserved one replay, two lifetime attempts and one archive |
| Physical M5 Redis stop/start admission/delivery regression, original 90s timeout | Passed, test 3.59s; 2 outage admissions, duplicate 200, 2 recovered deliveries |
| Native API and worker executable builds | Passed with `-trimpath` |
| Two separate native executable processes with a real local OTLP collector | Passed; 1 durably delivered event, 3 correlated spans, 1 trace ID, both fixed service identities |
| `go mod verify` | All modules verified |
| Final `govulncheck ./...` | No vulnerabilities found |
| Go license/notice inventory | 37 pinned direct/indirect requirements, hashes in [dependency evidence](m6-go-dependencies.json) |
| Formatting, `git diff --check`, original load/harness comparison | Passed; original `tests/load` and `tests/testutil` unchanged |

Redis restart changed its random published port, and the existing restart fixture
resolved the new mapping. Tests never stopped a pre-existing project container.

## What the tracing fixtures establish

- An actual signed admission, PostgreSQL commit, Redis publication, retry, successful
  delivery and replay export real OTLP protobuf. Independently initialized API and
  worker providers/Store pools preserve one event/trace identity. Three attempt
  spans include the retry and replay; publication/attempt parents remain the stored
  admission. A worker root ratio of zero still respects the stored sampled flag.
- Forged incoming HTTP trace/baggage/state and forged Redis trace fields cannot
  replace durable correlation. Payloads, signing keys, destination URL/query strings
  and caller secrets are absent from actual protobuf exports. Destination requests
  receive no tracing/baggage headers; inspection exposes no private correlation.
- Duplicates/replay do not overwrite the initial context. Legacy upgrade leaves
  context absent while preserving receipt/event identity and working delivery.
  Arbitrary SDK context without the private local-ingest marker is not persisted.
  Invalid/oversized context is rejected by the database; retention cascades it away.
- An unavailable collector does not prevent initialization or ten real accepted
  deliveries. Shutdown/export failure affects telemetry only. Root ratio zero stays
  unsampled across a worker configured with root ratio one.
- A blocked exporter holds one batch while 10,000 additional OnEnd calls remain
  nonblocking and the queue stays at 512. More than 9,000 drops are counted. A short
  shutdown deadline cancels export, drains queued references and ends the exporter
  goroutine. ForceFlush also honors a finite deadline and shutdown is idempotent.
- Redirects are not followed; oversized response, HTTP 503 and a stalled collector
  fail within bounded client/shutdown deadlines. Ambient exporter/header/compression
  and resource settings do not control the emitted request. Exports have one fixed
  service resource, at most eight attributes and no events/links/tracestate.

Queue/span/request limits are logical bounds. They do not establish a process RSS
ceiling or the combined M6 sustained-load resource gate.

## Separate shipped-process evidence

The local runner `D:/Dev Repo/.codex-temp/m6-tracing-process-check.py` started the
built `bin/eventrelay.exe` and `bin/worker.exe` as hidden, separate OS processes
against one fresh generated schema and the explicitly verified disposable Redis
container. It submitted a correctly signed synthetic event, observed a real
receiver call and read the persisted `delivered` status through management HTTP.
A local bounded HTTP collector recorded protobuf from both processes. Offline
decoding verified ingest/publication/attempt, the same event ID and one trace ID.

Sanitized local result (`.codex-temp/m6-tracing-process/result.json`):

```json
{"processes":2,"delivered":1,"exported_spans":3,"trace_ids":1,"services":["eventrelay-api","eventrelay-worker"],"collector_requests":2,"schema_removed":true}
```

Raw sanitized protobuf and logs remain beside that result, outside Git. This runner
terminated only its own processes after observing delivery/export and then removed
its own schema. It is not a graceful OS-signal shutdown rehearsal; cancellation and
SDK flush bounds have separate runtime tests. No VM/deployment rehearsal is claimed.

## Preserved throughput gate

With the owned test service URLs configured:

```sh
GOTOOLCHAIN=go1.26.12 EVENTRELAY_LOAD=1 go test -count=1 -timeout 90s -run '^TestSustainedDelivery$' -v ./tests/load
```

Original source, four producers/four single-delivery workers, GOMAXPROCS 4,
original pacing and **10,000 durable deliveries within 60 seconds** are unchanged:

```text
delivered=10000 attempts=10000 elapsed=58.8562755s rate_per_min=10194.32
ingest_p50=8.0373ms ingest_p99=14.4841ms
heap_after_gc=[2550440 2638200 2660024 2640688 2671720]
--- PASS: TestSustainedDelivery (62.67s)
```

The measured interval excludes fixture setup/teardown. This original harness leaves
tracing/background retention disabled. Enabled tracing, loss and receiver/retry
behavior have separate fixtures; no enabled-tracing 10k rate or combined M6 RSS
qualification is inferred from the default-off result.

## Corrections found during validation

A hostile-environment test exposed the SDK's resource merge despite explicit
configuration. [ADR 0013](../adr/0013-m6-sdk-resource-export-boundary.md) records the
export-side allowlist fix; the final actual-protobuf test passes. The new dependency
graph initially selected vulnerable `x/net` 0.63.0 (GO-2026-7052). Pinning 0.64.0
also selected compatible `x/crypto` 0.60.0; final scanning finds no vulnerabilities,
and the Go toolchain remains 1.26.12. Full license/notice texts were refreshed.

An early stalled-collector test needed explicit fixture-server cleanup, and an
initial standalone CLI fixture used the wrong HMAC payload prefix and received
401. Those test fixtures were corrected; production signing and export deadlines
were not relaxed. Final tests and both separate-process checks pass.

No production migration, release/tag or PR merge was performed. Local browser and
container-image rebuilds were not rerun for this backend slice; earlier browser CI
belongs to the earlier capacity commit. A later hosted run must validate its own
head. Longer overload/RSS qualification, ordering and clean-VM operations are open.
