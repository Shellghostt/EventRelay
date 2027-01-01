# ADR 0015 — Measured combined-load qualification

- Status: **accepted for local implementation**, 2027-01-01
- Scope: ER-034 measurement; does not relax PLAN section 14 or release gates

Keep the existing `tests/load` fixtures unchanged. Add an independently opt-in
qualification package with bounded producers, real HTTP ingress/receivers, four
independent API/store/transport instances and four single-delivery workers.
Enable tracing, durable capacity, mixed ordered/unordered endpoints and retention
together. Measure healthy operation, exporter outage and healthy durable overload.
Synthetic overload may lower its isolated database capacity to reach saturation;
report that fixture limit explicitly and restore defaults only after draining.

Run the combined healthy workload for five minutes at 170 offered events/second;
this tests the existing delivery-rate envelope with additional features enabled.
Separately run the PLAN ingest target at 2,040 offered events/second for five
minutes, retaining the default durable limits. Neither offered requests nor 429s
count as accepted throughput. Require at least 2,000 measured accepted events/s;
offer headroom includes final response time without rounding up. A short smoke
mode validates the harness only.
Report driver queue drops, HTTP statuses/errors, successful-admission latency,
durable status/attempt reconciliation, first-attempt latency and remaining backlog.
Use bounded histograms instead of retaining every response or telemetry span.

Record five-second Go heap/goroutine and Linux process RSS/CPU samples alongside
trace drop/export and retention counters. The measured process includes the load
driver, receiver and embedded API/workers; these are aggregate resource samples,
not separate production-process idle-memory evidence. Use independent database
pools and record the container CPU/memory envelope, host versions and source hash.
Do not describe this as a dedicated clean 4-vCPU/8-GB VM measurement.

Raw JSONL samples and command output stay in ignored local evidence storage.
Commit sanitized reports, including failed targets and unfinished gates. Preserve
the original 10,000/60-second fixture, budget and exact attempt assertion. Physical
process kill/Redis-loss and separate-process idle limits still require independent
evidence; cooperative cancellation cannot stand in for SIGKILL.
