# ADR 0013 — Enforce the tracing resource allowlist at export

- Status: **accepted for local implementation**, 2026-12-29
- Supersedes ADR 0012's assumption that explicit SDK configuration prevents all
  constructor reads of ambient OTel settings; preserves its output/privacy bounds

A hostile-environment test found that OTel SDK v1.48.0 merges
`resource.Environment()` even with `WithResource` explicitly set. Its exporter also
reads environment defaults before applying explicit options. Do not mutate global
environment variables, patch upstream internals or assume explicit options remove
unknown resource keys.

Keep the audited SDK pin and explicit exporter/header/client/sampling/limit options.
Wrap SDK read-only spans at the processor's enqueue boundary, replacing the resource
with the fixed one-attribute API/worker service resource. The backend receives only
that resource, regardless of the SDK's internal constructor metadata. Queue/export
bounds remain unchanged. This wrapper introduces no caller-provided attribute or
new exporter goroutine. Do not enable verbose SDK-global logging in the application.

The supported contract is that ambient settings do not control outgoing endpoint,
headers, proxy, sampling, span limits or resource contents. The SDK can consult its
own environment during construction; the application does not promise otherwise.
Validate the actual protobuf export with hostile ambient values, not only the
TracerProvider options. Continue discarding backend error text.
