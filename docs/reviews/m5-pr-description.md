# M5: tenant credentials, durable admission limits and secret rotation

## What changed

Implements ER-026–ER-030 under ADR 0007: tenant bootstrap/recovery, bounded Argon2id API keys,
tenant-scoped bearer/browser management and immediate revocation, 24-hour atomic idempotency receipts,
Redis admission buckets, PostgreSQL delivery concurrency caps and guarded two-generation signing-key
rotation. Matching live receipts return 200 with the original ID; conflicts return 409; new admission
returns 202 only after PostgreSQL commit. Redis outages fail open for limiting and durable sweeps
recover publication. Inspection remains secret-free and preserves retry, lease and replay history.

Migration 0005 requires stopping/draining M4 API and workers before cutover. It preserves existing
records and rejects old runtime writes; mixed-version rolling operation is unsupported. ADR 0008
updates the Go toolchain/Docker builder to 1.26.12 for the December standard-library advisories.

## Why

M4 used one implicit management tenant and ignored idempotency headers. Explicit tenant principals,
durable scoped receipts and database-owned delivery capacity allow independent tenants to manage
and ingest events without sharing authority or duplicate admission effects.

## Validation

See [M5 validation](../testing/m5-tenancy-admission-rotation.md) for named tests, commands, original
measurements and the resumed validation. The original load scenario delivered 10,000/10,000 with
exactly 10,000 attempts in 58.84 seconds; native Windows race, seeded upgrade, physical Redis restart
and eight Chromium cases passed. The December recheck and patched-toolchain results are recorded
separately. The four-process Compose load scenario was not rerun for M5.

The December throughput blocker is fixed: two consecutive native runs deliver exactly 10,000 events
with exactly 10,000 attempts in 58.846/58.854 seconds under the unchanged budget. Transaction startup,
ordered locks and commit acknowledgement are pipelined, and healthy reads skip redundant Redis group
creation. New real-service tests protect event-before-tenant locking and deferred COMMIT failures.
Final published Windows/Ubuntu/macOS, integration, frontend, lint and security CI is required before
merge readiness. The feature branch is published. This file remains a PR draft; no M5 PR has been opened.

## Checklist

- [x] Tests added/updated for tenant isolation, receipt admission, quotas, rotation and upgrade
- [x] Local lint and documentation checks recorded in the validation record
- [x] README, PLAN, phase checklist, usage guide and API contracts updated
- [x] Decisions recorded in accepted ADR 0007 and superseding toolchain ADR 0008
- [x] Historical evidence distinguished from current checks and pending publication
- [x] Fixtures use synthetic credentials and generated local data
- [x] Current bounded delivery/load gate passes
- [ ] Final published M5 CI passes before merge readiness
