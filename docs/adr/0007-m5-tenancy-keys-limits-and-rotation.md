# ADR 0007 — M5 tenancy, API keys, admission and secret rotation

- Status: accepted before implementation
- Date: 2026-11-22
- Required by: [M5 requirements](../phases/M5.md), ER-026–ER-030
- Supersedes: ADR 0002 decisions 2, 3 and 7 for management authentication and ingestion
- Extends: ADR 0006's browser principal and runtime cutover; preserves M2 delivery fences and M3/M4 retry/cycle policy

## Context

M4 is merged at `3d6bd756dae6ca49a3446f99b00e22e177b6b849` with successful main CI.
Management handlers and cursors currently use the implicit tenant; browser sessions contain no tenant
or credential identity. API-key rows and the unused event idempotency index already exist. M5 needs
real tenant isolation, immediate credential revocation, atomic duplicate admission and bounded quotas.
Signing secrets cannot be hashed because workers must sign outbound requests.

## Tenants and authority

1. Keep the implicit tenant UUID `00000000-0000-0000-0000-000000000001`. The configured admin token
   remains a bootstrap credential and preserves its existing management access to that tenant.
   Only this credential may create/list/inspect/update tenants or issue a recovery key for a chosen
   tenant. It does not select another tenant for ordinary management routes using query/body input.
2. Add root-only `/v1/tenants` GET/POST and `/v1/tenants/{id}` GET/PATCH, plus
   `/v1/tenants/{id}/api-keys` POST for bootstrap/recovery. New tenant creation returns an initial
   management key once. PATCH requires the expected tenant revision. Tenant names/labels are public
   bounded metadata. The bootstrap tenant cannot be disabled, preserving the recovery path.
3. Tenant keys are management credentials. `/v1/api-keys` GET/POST and `/v1/api-keys/{id}` DELETE
   operate only on the authenticated tenant; a key can revoke itself. List only public prefix and
   metadata, never the value, encoded hash or salt. Lists use bounded cursor pages (default 50, cap 200).
4. Install one explicit principal containing tenant and credential identity before each management
   handler. Every endpoint/event/attempt/cycle/replay/statistics query uses that principal; missing
   identity must never fall back to a privileged tenant. Bind M4 signed cursors to this tenant.
   Foreign objects return the same 404 as absent ones. Ingestion retains independent endpoint-HMAC
   authority and charges the endpoint's owner, regardless of an unrelated bearer header.
5. Tenant disablement blocks new key authentication, ingestion and worker claims. Already authorized
   requests/attempts may finish. API-key revocation is checked on every request, including a final
   active-key check after expensive verification; there is no credential-validation TTL cache.
   Browser sessions store tenant/key IDs, never the full key, and recheck active key/tenant state on
   each request. Preserve 30-minute expiry, 256-session bound and M4 origin/CSRF/cookie restrictions.

## Key format, hashing and resource bounds

- Generate a 9-byte random public prefix and an independent 32-byte random secret using crypto/rand.
  The value is `er_<12 base64url characters>.<43 base64url characters>`; the prefix includes `er_`.
  Lookup by the unique prefix, then authenticate the complete value. The bootstrap token cannot use
  the reserved `er_` namespace. Retain its existing minimum of 16 characters.
- Use Argon2id version 19, memory 32 MiB, three iterations, one lane, 16-byte random salt and 32-byte
  output. Store a bounded PHC encoding in the existing bytea hash column. Accept only these exact
  bounded parameters; malformed database hashes fail closed. Compare digests in constant time.
  Permit at most two simultaneous hashing/verification operations per process; busy/cancelled work
  fails visibly rather than spawning unbounded memory work. Keep at most 1,000 keys per tenant.
- Pin `golang.org/x/crypto v0.59.0` (BSD-3-Clause, Go 1.26.0), module checksum
  `h1:xS2jhqYbzNrpvkWP2YTDf4TJwBy3ykR03i8vFDxEc7c=`, go.mod checksum
  `h1:veDyUwATGs3c+vN3VfTbzViMGXeTBk3WyhBOkn+F/4U=`. Keep Go 1.26.0/toolchain 1.26.11.
  Commit the resolved compatible graph, sums and license inventory; audit runtime/test dependencies.
- Generated values are returned only by successful creation/bootstrap responses. Exclude keys, salts,
  hashes and signing secrets from list/detail/errors/logs, URLs, metrics and browser persistence.
  Log fixed operation descriptions/SQL codes on secret-bearing failures. Go cannot promise complete
  heap zeroization. A lost creation response cannot recover a value; revoke/create a replacement key.

## Durable 24-hour ingestion idempotency

1. Verify the raw-body HMAC, endpoint/tenant availability, size and JSON object before admission.
   An optional Idempotency-Key is one nonempty printable ASCII value, 1–128 bytes; reject ambiguous
   multiple values. Absence preserves ordinary new-event admission.
2. Scope the key to tenant and endpoint. Store its SHA-256 and an independently domain-separated
   digest of the effective event type and exact raw body. The same key with different type/body is
   409, with no new event or publication. Formatting differences in raw JSON are therefore different
   requests even though PostgreSQL stores normalized jsonb.
3. Use a separate PostgreSQL receipt table with event reference, request digest and database-clock
   expiry 24 hours after admission. This replaces the PLAN's unused event-column/index sketch for
   expiry: old event payload/identity/history remain immutable and their keys need not be cleared.
4. Serialize identical keys with a transaction-scoped advisory lock. Resolve an unexpired receipt
   before quota admission. Insert the event and receipt in the same transaction. One concurrent
   request creates a new event/202; matches return its original event ID and acceptance body/200.
   No duplicate creates an attempt, replay cycle, publication or consumes another token.
5. Expiry is enforced independently of cleanup. An expired receipt may be replaced atomically;
   its old event remains queryable. Workers remove expired receipts in bounded batches. Cleanup is
   metadata maintenance, not the deferred M6 event-retention policy. Publish only after commit;
   existing PostgreSQL republication recovers Redis publication loss.

## Quotas and Redis failures

- Add per-tenant ingest rate/burst and delivery-concurrency settings, defaults **500/s, 1,000, 50**.
  Rates/bursts are positive bounded integers (at most 100,000); delivery concurrency is 1–1,000.
  Only bootstrap authority changes them with an expected tenant revision.
- An atomic Redis Lua bucket uses Redis time, one namespace derived from the configured stream key,
  and tenant UUID. Bound response/operation time and state lifetime. Apply current rate/burst values
  on each check and clamp old balances; do not reset a bucket on ordinary requests.
  Denial returns 429 with a positive integer Retry-After and no durable admission. Invalid signatures
  and duplicate receipts never spend tokens. A token spent before a later database failure is not refunded.
- Redis absence/timeouts/errors fail open after a short finite deadline and increment the global
  `eventrelay_ratelimit_degraded_total` counter. It has no key/tenant/endpoint labels. Database failures
  still fail admission; fail-open limiting never reports durability without a committed event.
- Enforce delivery concurrency in PostgreSQL's existing claim transaction, rather than a separate
  Redis semaphore. Lock the tenant, count live in-flight leases and admit at most its quota across
  processes. A denied claim consumes no attempt; completion/expiry releases capacity through existing
  state transitions. This supersedes only the PLAN 9.7 delivery-cap storage sketch and keeps the
  authoritative lease correct through Redis loss. Preserve endpoint locks and M2/M4 fence ordering.

## Two active secrets and revision guards

- Add tenant-owned `POST /v1/endpoints/{id}/rotate-secrets`, requiring expected endpoint revision and
  grace_seconds (default 3,600, range 300–86,400). Generate both new 32-byte signing secrets server-side.
  Lock/check ownership, revision and integer capacity. Preserve each previous secret until its
  database-clock expiry, and publish both replacements/expiry/new revision in one transaction.
  Reject another rotation while previous secrets remain active; never create a third active generation.
- Creation/rotation returns only the new secrets once. Detail/list/statistics return no secret bytes.
  Expiry is enforced on lookup/claim and expired values are cleared in bounded maintenance.
  A lost rotation response cannot recover values; after grace, another guarded rotation can replace them.
- Ingest accepts the current or unexpired previous ingest secret. Outbound claim snapshots current
  and unexpired previous delivery secrets and emits at most two standard `v1=` signatures over the
  same unchanged timestamp/bytes. The original one-secret Sign/Verify vectors and header remain valid.
  Key changes do not alter payloads, event identity, leases, attempt counts or M3 scheduling.
- Increment the existing endpoint revision for rotation; an old-revision 410 response cannot disable
  the updated endpoint. Keep disk/access protection for PostgreSQL's usable HMAC key bytes in v1;
  no KMS dependency or application encryption service is introduced.

## Migration, validation and handoff

Migration 0005 extends tenants/endpoints, adds scoped receipt/claim indexes and composite ownership
constraints, preserving existing rows, cycle budgets/history and counters. Extend the runtime fence
to M5 admission and delivery/replay markers. Stop/drain M4 API and workers, apply 0005, then start M5;
this is a coordinated upgrade, not mixed-version rolling support. Startup verifies the required schema.
The marker is runtime compatibility, not authorization of an arbitrary database user.

Acceptance requires real PostgreSQL/Redis tenant and cookie leak tests, revoke/disable tests,
concurrent duplicate/expiry/conflict tests, bucket boundary and physical restart tests, cross-worker
quota/expiry tests, secret rotation/410/history tests, migration repeatability and old-runtime rejection,
secret-output tests, native race, lint/build, unchanged delivery/load budgets and frontend/browser gates.
Record actual evidence before updating completion status. M5 publication/CI, merging and releases
require their applicable user authorization; the current request authorizes implementation/local gates.
