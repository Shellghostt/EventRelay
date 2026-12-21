# Tenants, API keys, admission and rotation

M5 implements ER-026–ER-030 under accepted
[ADR 0007](../adr/0007-m5-tenancy-keys-limits-and-rotation.md). The
[validation record](../testing/m5-tenancy-admission-rotation.md) records actual checks and publication status.
The bearer contract is [openapi.yaml](../../api/openapi.yaml), extended by
[m5.openapi.yaml](../../api/m5.openapi.yaml); browser routes use
[dashboard.openapi.yaml](../../api/dashboard.openapi.yaml).

## Bootstrap and tenant management

The configured `EVENTRELAY_ADMIN_TOKEN` controls tenant lifecycle and recovery. It must have at least
16 characters and cannot start with the reserved `er_` namespace. Its ordinary endpoint/event management
scope remains the implicit tenant `00000000-0000-0000-0000-000000000001`; request bodies and queries cannot
switch that scope. The bootstrap tenant stays enabled.

Create a tenant using the bootstrap token:

```bash
curl -s -X POST http://localhost:8080/v1/tenants \
  -H "Authorization: Bearer $EVENTRELAY_ADMIN_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"name":"Billing","ingest_rate":500,"ingest_burst":1000,"delivery_concurrency":50}'
```

The response contains `tenant`, public `api_key` metadata, and `value`. Save that value at creation;
later lists contain only metadata. Names and labels are public, control-free UTF-8 metadata bounded to
128 bytes after trimming. Defaults are 500 accepted events/s, burst 1,000, and 50 live delivery leases.
Bootstrap-only `GET /v1/tenants`, `GET /v1/tenants/{id}` and revision-guarded `PATCH /v1/tenants/{id}`
inspect/change enablement and limits. Rates/bursts are 1–100,000; delivery capacity is 1–1,000.

```bash
curl -s -X PATCH "http://localhost:8080/v1/tenants/$TENANT_ID" \
  -H "Authorization: Bearer $EVENTRELAY_ADMIN_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"expected_revision":1,"enabled":false}'
```

Disablement blocks subsequent key/session authentication, ingest and new worker claims. Already
authorized requests and leased attempts can finish. Re-enable at the returned revision. The bootstrap
token can issue a recovery key through `POST /v1/tenants/{id}/api-keys`, including while a tenant is
disabled; that key becomes usable after re-enablement.

## Scoped management keys and browser access

Set `TENANT_API_KEY` to the creation response's value. It grants ordinary management of that tenant's
endpoints, events, attempts, cycles, statistics, replay, rotation and API keys.

```bash
curl -s http://localhost:8080/v1/api-keys \
  -H "Authorization: Bearer $TENANT_API_KEY"

curl -s -X POST http://localhost:8080/v1/api-keys \
  -H "Authorization: Bearer $TENANT_API_KEY" \
  -H 'Content-Type: application/json' -d '{"label":"operations"}'

curl -i -X DELETE "http://localhost:8080/v1/api-keys/$KEY_ID" \
  -H "Authorization: Bearer $TENANT_API_KEY"
```

A key can revoke itself. Subsequent bearer and browser requests fail immediately. Foreign IDs have the
same 404 response as missing IDs. Tenant/key metadata pages default to 50, cap at 200 and return
`next_cursor`; signed cursors bind route and tenant. At most 1,000 key records are retained per tenant,
including revoked records. Another creation at capacity returns 409. A lost creation response cannot
recover the key value; identify/revoke the unused record and create a replacement while capacity remains.

Keys have the form `er_<12 base64url characters>.<43 base64url characters>` with independent random
prefix and 256-bit secret. Storage uses fixed Argon2id parameters: 32 MiB, three iterations, one lane,
16-byte random salt and 32-byte digest. Each process permits two simultaneous hashes. Busy or interrupted
authentication returns 503 with `Retry-After: 1`; malformed/wrong/revoked credentials return 401.
No positive-authentication cache extends revocation.

Enter a tenant key at `/dashboard/`. The console displays its tenant and keeps the management value out
of local/session storage. Its server-side session retains tenant/key identity, checks active state on
every request and expires after 30 minutes, logout or process restart. Preserve exact Origin and
`X-EventRelay-CSRF` for mutations. Cookies authorize the restricted `/dashboard/api/*` routes, including
key metadata/create/revoke and rotation; tenant lifecycle/recovery uses the bootstrap bearer routes.

## Signed admission and 24-hour receipts

Ingest derives the tenant from the signed endpoint. An unrelated bearer header cannot change the owner.
Send the raw-body signature and optionally one nonempty printable ASCII `Idempotency-Key`, 1–128 bytes.
Repeated header values, control/non-ASCII bytes and invalid lengths return 400.

```bash
curl -i -X POST "http://localhost:8080/v1/endpoints/$ENDPOINT_ID/events" \
  -H "X-EventRelay-Signature: t=$TS,v1=$SIG" \
  -H 'Idempotency-Key: order_8891' -H 'X-Event-Type: order.created' \
  -H 'Content-Type: application/json' -d "$BODY"
```

Use the [README signing example](../../README.md#quickstart) to compute `$SIG` over the exact `$BODY`.
Within a tenant/endpoint's 24-hour receipt window:

| Request | Response | Durable effect |
|---|---|---|
| New key, or no key | 202, new event ID and `status: pending` | One event; optional receipt; publish after commit |
| Same key, exact raw body and effective event type | 200, original acceptance body/ID | No extra event, quota check, notification, replay or attempt |
| Same key, different raw body or effective type | 409 `idempotency-conflict` | No admission |
| New request above tenant bucket | 429 with positive integer `Retry-After` | No event or receipt |

Whitespace/key-order changes in JSON change the raw digest even though PostgreSQL stores normalized
`jsonb`. An absent/blank trimmed event type is `event`. Receipts use database-clock expiry, independent
of cleanup. Reusing an expired key can admit a new event while retaining the original event/history.
Event and receipt writes share one transaction. Invalid HMAC/payload/headers and matching/conflicting
live receipts spend no token; a token spent before a later database failure is not refunded.

Redis buckets use Redis time and the current tenant rate/burst. Limiting has a 100 ms deadline and
fails open on Redis failure, incrementing unlabeled `eventrelay_ratelimit_degraded_total`. Publication
also has a finite deadline. A 202 still requires a PostgreSQL commit; durable sweeps republish after
Redis returns. `/readyz` reports 503 during a Redis outage.

Live delivery capacity comes from PostgreSQL leases across worker processes. A quota-denied claim
does not create an attempt or consume cycle budget. Completion/expiry releases capacity; another
tenant keeps its own quota. Workers sweep all tenants and clean at most 1,000 expired receipts and
1,000 expired previous-secret records per maintenance call. Event retention remains M6.

## Signing-secret rotation

```bash
curl -s -X POST "http://localhost:8080/v1/endpoints/$ENDPOINT_ID/rotate-secrets" \
  -H "Authorization: Bearer $TENANT_API_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"expected_revision":1,"grace_seconds":3600}'
```

Rotation atomically replaces both 32-byte secrets, advances the endpoint revision and returns the new
values plus `previous_expires_at` once. Grace defaults to 3,600 seconds, with a 300–86,400 range.
An active previous generation, stale revision or revision-counter exhaustion returns 409. After grace,
another guarded rotation can replace the keys again. Inspection/list/statistics return no signing values.

During grace, ingest verifies current or previous keys. Outbound claims emit at most two `v1=` values
over the same timestamp/stored bytes, current first. After expiry, a new claim uses one value; expiry
is checked after an endpoint lock wait. Existing claim snapshots can finish with their captured keys.
An old-revision 410 cannot disable the rotated endpoint. Update senders/receivers within grace. A lost
rotation response cannot recover the values; another rotation is possible after grace.

Signing keys remain usable bytes in PostgreSQL because workers sign requests. Protect database access
and backups. Key hashes/salts and generated values are absent from noncreation responses, request logs,
metrics and browser persistence; Go does not guarantee complete heap zeroization.

## M4-to-M5 upgrade

This is a coordinated cutover. Keep PostgreSQL/Redis volumes and existing events/history.

1. Stop/drain M4 API and workers before applying migration 0005. With Compose, stop `api worker`
   in the deployment's existing project; leave its data services/volumes intact.
2. Build the M5 API and worker images from the M5 source. Verify the bootstrap token's namespace rule.
3. Start only the M5 API with migrations enabled, or apply the included forward migrations through the
   same store migration runner. Migration 0005 adds limits, receipts, previous keys, composite ownership
   constraints and admission/delivery runtime fences. Inspect startup/migration success before workers.
4. Start M5 workers and use tenant bootstrap/recovery/key routes as needed. Retain event-ID deduplication
   at destinations; replay/at-least-once delivery can still repeat effects.

Both binaries require the exact prepared M5 schema. M4 admission and worker transitions fail after
cutover; mixed-version rolling operation is unsupported. Seeded upgrade checks retain IDs, payloads,
attempts, completed cycles and counts, repeat migrations, reject cross-owner writes and exercise M5
replay/claim/completion on the upgraded records. No upgrade test resets existing deployment data.
