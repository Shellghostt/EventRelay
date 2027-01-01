# Optional event tracing (M6 ER-031)

Tracing is off by default. To export OTLP protobuf over HTTP, configure **both**
the API and worker processes, for example with a trusted local collector:

```sh
EVENTRELAY_OTEL_EXPORTER=otlp-http
EVENTRELAY_OTEL_ENDPOINT=http://127.0.0.1:4318/v1/traces
EVENTRELAY_OTEL_SAMPLE_RATIO=0.1
```

The exporter accepts `none` (default) or `otlp-http`. The endpoint must be a full
HTTP(S) URL whose path is exactly `/v1/traces`, without credentials, query or fragment.
Use HTTPS/system-trusted certificates for a remote collector. Custom collector
authentication headers, client certificates and environment-proxy routing are not
supported by this implementation; place a collector on a trusted network boundary.
Sampling is a finite number from 0 to 1 (default 0.1). To disable tracing, set the
exporter to `none` and unset the endpoint. Invalid configuration fails early with
sanitized errors; an unavailable correctly configured collector does not block startup.

## Correlation and privacy

A signed/validated ingestion creates a fresh local root. Caller `traceparent`,
`tracestate` and `baggage` headers are ignored. A fresh admission stores just the
55-byte normalized trace/span IDs and sampled flag in private PostgreSQL
`event_trace_context`, in the same transaction as the event. No caller header can
force sampling. Existing/untraced events have no context row; no historical ingest
span is invented. A duplicate has its own observation but never replaces the
original event's correlation or creates another publication.

`eventrelay.ingest`, `eventrelay.publish` and `eventrelay.attempt` spans carry the
same `event_id`. Publications and attempts are siblings under the persisted ingest
span. Retry/replay attempts keep that parent; attempt/replay counters distinguish
cycles. Workers read correlation from their claimed PostgreSQL event. Redis still
carries only tenant/event IDs, and injected Redis trace fields are ignored.
The stored sampled flag controls downstream sampling even if worker/API root ratios
differ. A legacy event starts an independent local span when traced; it cannot
be connected to an ingestion that was never recorded.

Exports contain only fixed operation/service names, event UUID, attempt/replay
counters, bounded outcome, response status and completion-commit observation.
There are no bodies, keys, signatures, authorization, raw errors, endpoint URLs,
query strings, tenant names, baggage, span events or links. Tracing does not inject
headers into webhook requests or instrument the destination HTTP transport.
`eventrelay.committed=false` means a publication/completion failed to commit, not
that PostgreSQL accepted/delivered the event. Delivery truth remains in the database.
An HTTP result and a durable completion are separate observations.

Resources contain only `service.name=eventrelay-api` or `eventrelay-worker`.
The SDK consults environment defaults internally; explicit options override the
exporter settings, and an export-boundary allowlist strips ambient resource keys
that the SDK would otherwise merge. Ambient OTel endpoints/headers/resources and
HTTP proxies do not control the emitted request. See
[ADR 0012](../adr/0012-m6-bounded-tracing.md) and its
[SDK resource clarification](../adr/0013-m6-sdk-resource-export-boundary.md).

## Bounds and collector failure

Each enabled process owns one provider/exporter goroutine with:

| Bound | Value |
|---|---:|
| Queue | 512 sampled ended spans |
| Export batch | At most 64 spans |
| Batch timer | 200 ms |
| Export deadline | 1 second |
| HTTP timeout | 500 ms |
| Export retries | None |
| Best-effort shutdown flush | 2 seconds, fresh context |
| Span attributes | At most 8, string values at most 128 characters |
| Span events/links | None |
| Serialized export request / response read | 128 KiB / 64 KiB |

The HTTP client also bounds connections, disables redirects/compression/proxies
and does not attach ambient authentication headers. A full queue drops telemetry
without blocking event handlers or delivery. These are logical queue/span/body
bounds, not a measured process RSS ceiling. A collector failure does not enter
readiness or change retries, durable capacity, receipts or accepted-work recovery.
Shutdown flush is best effort: telemetry loss is preferable to unbounded shutdown.

Monitor process-local `eventrelay_trace_dropped_total{reason="queue"|"export"|"shutdown"}`,
`eventrelay_trace_export_failures_total` and `eventrelay_trace_exported_total`.
The shutdown reason includes canceled flush work. Failed export batches are dropped
and counted, not retried. The API exposes its own counters on `/metrics`; it does
not aggregate worker counters. Shipped workers have no metrics listener, so loss
also produces aggregate sanitized warning logs at most once per minute plus a
final changed summary at shutdown. No backend error/body/URL is logged.

## Upgrade and rollback

The current branch also includes ordering migration 0009; apply all pending
migrations and follow [ordering cutover](ordered-delivery.md#upgrade-and-rollback).
0008 alone is no longer the exact startup schema for this branch.

Stop/drain all API/workers, back up and apply pending migrations through
`0008_m6_trace_correlation.sql` before starting matching binaries. Earlier
[capacity migration requirements](admission-capacity.md#upgrade-and-rollback)
still apply. Migration 0008 adds only the private FK-owned context table; existing
events, receipts and histories are preserved. Trace metadata disappears through
the existing event-retention/delete cascade and is not exposed by inspection APIs.

New startup requires the exact prepared schema. These additive migrations do not
forcibly stop an already-running old binary; mixed-version service is unsupported.
To roll back binaries/schema, restore the pre-cutover backup to a separate database.
Disabling tracing does not erase previously persisted context or delete business data.

See [local validation](../testing/m6-tracing.md) for actual OTLP, separate executable
processes, failure/privacy fixtures and the unchanged throughput gate. M6 ordering,
combined sustained overload/resource and clean-VM qualification remain open.
