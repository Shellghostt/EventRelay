# ADR 0012 — Optional bounded event tracing

- Status: **accepted for local implementation**, 2026-12-29
- Scope: ER-031; tracing portion of proposed ADR 0009

## Decision

Pin the maintained Go OpenTelemetry SDK and OTLP/HTTP exporter to **v1.48.0**,
verified compatible with the existing Go 1.26.12 toolchain. Keep tracing off unless
`EVENTRELAY_OTEL_EXPORTER=otlp-http` and an explicit full HTTP(S) `/v1/traces`
endpoint are configured. `none`/unset disables it. Default sample ratio is 0.1;
an explicit finite ratio in [0,1] overrides it. Dependency/security/license checks
must pass before publication; the pin itself is not a security claim.

Create a fresh local ingest root after signature/body validation. Ignore incoming
traceparent, tracestate and baggage; no caller can force sampling or inject trace
metadata. Persist only the normalized 55-byte W3C version-00 trace ID, span ID and
sampled flag in migration 0008, atomically with a fresh admission. An untraced
event stores an empty value. Duplicates never overwrite the original correlation.
Existing events retain empty correlation; do not invent a historical ingest span.

Redis messages continue carrying only tenant/event IDs. Publication spans use the
PostgreSQL-backed dispatch correlation; a worker reads correlation from its
successfully claimed event, never Redis-provided trace fields. Ingest, each actual
publication and every delivery attempt carry the same event_id. Publication and
attempt spans are siblings under the original ingest span, including retries and
replay. Replay/attempt numbers distinguish cycles without extending span names or
creating a chain of stale publication parents. Sampling follows the persisted
flag across processes. An empty legacy context starts an independent local span
when tracing is enabled; it does not claim correlation to a nonexistent ingest.

Do not instrument the destination HTTP transport or inject trace headers into
webhook requests. Export only fixed operation names, event UUID, bounded outcome,
HTTP status, attempt/replay counters and whether completion committed. Never
export payloads, error strings, keys, signatures, authorization, endpoint URLs,
query strings, baggage or tenant names. Resources contain only a fixed API/worker
service name. Do not read ambient OTel resource/header/proxy settings.

Use the official SDK with a small custom nonblocking SpanProcessor so queue drops
are counted explicitly. At most **512 queued spans**, **64 per batch**, a **200-ms
batch timer**, **1-second export deadline**, **500-ms HTTP timeout**, no exporter
retry and **2-second shutdown flush**. One exporter goroutine per enabled runtime;
no goroutine per span. Queue overflow drops telemetry, not business work. Bound
each SDK span to eight attributes of at most 128 characters and no events/links.
Count queued/shutdown drops, successful exports and failed exports without logging
backend error text. The finite queue is a logical bound, not an RSS claim.

The explicit HTTP client disables environment proxies, redirects, compression and
ambient authentication headers, bounds connections/timeouts and caps backend
response reads at 64 KiB. A collector cannot return an unbounded body. Backend
outage does not change readiness, commit semantics, retries or business shutdown.
Configuration errors fail early with sanitized messages; an unreachable correctly
configured backend does not prevent startup. Shutdown flushing uses a fresh
bounded context after the business runtime has stopped.

Stop/drain API/workers, back up and apply all pending migrations through 0008.
Existing M5 runtime markers are preserved; old running binaries are not forcibly
fenced, so mixed-version service remains unsupported. Restoring the prior backup
is the supported schema/binary rollback. Preserve the unchanged 10,000/60s gate.

## Evidence required

Actual OTLP export with a local owned collector; real admission, publication,
retry and replay correlation through PostgreSQL/Redis and independently initialized
providers; hostile incoming headers; duplicate/upgrade preservation; invalid config;
bounded queue drops and blocked/failed/oversized-response exporter behavior; finite
shutdown; race, dependency audit and original throughput gate. Longer combined
M6 overload/resource and clean-VM qualification remain separate release gates.

References: [Go instrumentation](https://opentelemetry.io/docs/languages/go/instrumentation/),
[SDK SpanProcessor API](https://pkg.go.dev/go.opentelemetry.io/otel/sdk/trace),
[OTLP/HTTP exporter](https://pkg.go.dev/go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp).
