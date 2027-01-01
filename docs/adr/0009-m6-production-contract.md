# ADR 0009 — M6 tracing, capacity, ordering and retention

- Status: **proposed**, 2026-12-25
- Scope: ER-031–ER-036 and final release qualification
- Does not amend accepted ADRs until reviewed and accepted before implementation

## Context

M5 is merged at `6302d1a` with successful main CI. Durable leases, replay-cycle
history, tenant receipt admission and two-secret rotation already exist. M6 must
add operational features without weakening those contracts or the 10,000/60s gate.
The [phase plan](../phases/M6.md) lists dependencies and unchecked acceptance gates.

## Recommended decisions

1. Use a maintained Go OpenTelemetry SDK/exporter with audited compatible pins.
   Keep finite asynchronous queues, deadlines, sampling and shutdown. Telemetry
   is optional and can drop with explicit counters while business work continues.
   Persist bounded trace correlation, not arbitrary caller baggage or credentials.
2. Add an independently defined durable admission-capacity guard with count/byte
   bounds across replicas. Preserve M5 duplicate-before-quota behavior and Redis
   rate-limit failure policy. Accept defaults and full transition accounting before
   adding schema/configuration; never reuse a delivery lease count as pending capacity.
3. Define ordered mode as PLAN 9.6's sender claim progression per endpoint, off by
   default. Use durable endpoint sequence identity plus existing completion fences.
   Reject unsupported replay/activation combinations visibly; keep unordered behavior.
4. Restrict initial purge to delivered history older than the database-time cutoff,
   with no live receipt/replay/lease dependency. Bound each transaction and coordinate
   lock ordering with admission, replay, rotation and completion. Do not purge DLQ.
5. Require unchanged regression gates plus measured overload/crash/retention and
   clean-VM operational evidence before a separately authorized v1 release.

## Decisions still requiring agreement

| Question | Recommendation / blocker |
|---|---|
| Is ordering required for M6 or deferred stretch? | Treat section 12 as a release gate until an accepted scope change says otherwise |
| Does “in sequence” mean receiver processing order? | Only sender claim progression is defined today; stronger receiver guarantees require a new cooperating protocol |
| What happens to old cycles and out-of-order replay? | Drain before activation; initially refuse incompatible ordered replay, with explicit reason |
| What are the admission count/byte defaults and scope? | Calibrate against the unchanged workload and storage envelope, then accept numeric bounds before code |
| What survives purge for audit/detail queries? | Preserve receipt identity and truthful absence/retention semantics; no fabricated history |
| Which runtime versions/upgrade pair are supported? | Audit/pin at implementation; test the exact cutover rather than assume rolling compatibility |

No runtime implementation, new protocol, dependency pin or release approval is
created by this proposal. Preserve exactly-once prohibitions and existing security
and privacy boundaries.

## Reference

Finite telemetry queues can fill and drop during exporter failure; deployment must
make that visible. See [OpenTelemetry resilience](https://opentelemetry.io/docs/collector/resiliency/).
This proposal does not add a mandatory OTel Collector dependency to the product.
