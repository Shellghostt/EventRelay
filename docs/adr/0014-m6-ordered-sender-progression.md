# ADR 0014 — Opt-in ordered sender progression

- Status: **accepted for implementation**, 2026-12-31
- Scope: ER-033; resolves the ordering portion of proposed ADR 0009
- Supersedes PLAN section 4's stretch wording and section 20's unresolved ordering
  question. Optional endpoint ordering is a required M6 capability, as in section 12.

## Contract

Ordering means PLAN 9.6's **sender claim progression**, off by default. For an
ordered endpoint, only its oldest active admission can be claimed, and a later
event waits until that head is delivered or dead-lettered. Retries, future retry
times and expired leases continue blocking the head until normal fenced recovery
finishes its cycle. No second active claim for that endpoint. Other endpoints and
tenants keep their existing concurrency semantics.

This is not receiver processing order or exactly-once delivery. Delayed HTTP
duplicates/side effects can outlive a lease and arrive after a later event. A
cooperating receiver protocol would require a separate wire contract. Do not add
an unsigned sequence header or change the signed raw payload to imply that guarantee.

## Identity, activation and replay

Expose `ordered` at endpoint creation, inspection and revision-guarded PATCH.
Changing mode in either direction requires no pending/in-flight event or residual
lease for that endpoint. Admission holds a shared endpoint lock in unordered mode
and an exclusive lock in ordered mode, before inserting. Select the modes in
separate locking CTEs; do not upgrade concurrently held admission share locks.
A concurrent mode change may conservatively conflict with an admission, which can
retry the same key. No retroactive order is invented for earlier unordered history.

Allocate a positive bigint `events.endpoint_sequence` under the endpoint lock only
for admissions made while ordered. Persist the endpoint's monotonic `last_sequence`
counter; it never decreases or resets on mode changes, retention or deletion of
history. Equal timestamps do not determine order. A duplicate receipt does not
insert/allocate; failed/capacity-denied transactions roll allocation back. Ordinary
counter allocation does not change endpoint revision or configuration timestamps.
The sequence is private operational metadata, not a new webhook/management field.

An ordered replay is permitted only for the **latest-ever admitted sequence**,
with no other active event/lease and the existing terminal/version/budget guards.
It keeps that event's sequence, archives its old cycle and reacquires durable
capacity atomically. Older/unsequenced replay returns explicit 409
`ordered-replay-conflict`; retention cannot make an older event become the tail.
Switching off ordering after drain restores compatible unordered replay. A tail
replay and a fresh admission serialize at the endpoint lock: either replay commits
before the next sequence, or the newly advanced tail makes that replay conflict.

There is no new cancellation API. Ordered active events cannot be changed directly
to canceled while claiming this contract; finish/recover their cycle normally.
Disabling/410 retains pending work and blocks later claims until the endpoint is
corrected/re-enabled. Endpoint deletion is an offline destructive administrative
operation, not an ordering/cancellation shortcut supported by these APIs.

## Database and lock rules

Migration 0009 adds the counter, nullable immutable event sequence, a unique
endpoint/sequence index and a partial active/lease index. It refuses an existing
`ordered=true` flag from the previously unimplemented field, rather than pretending
to recover its historical order. Stop/drain, inspect legacy flags, back up and
resolve them before migration. New startup requires exactly 0009.

Keep M5 API/worker markers and add a transaction-local
`eventrelay.ordering_schema_version=9` marker. Database guards reject old admissions,
claims, completion/recovery and replay for ordered endpoints, enforce active-head
claims and tail replay, and refuse active mode changes, identity edits and counter
rewinds. Markers are compatibility fences, not authentication of a database user.
Unordered operation remains compatible with prior marker semantics; mixed-version
deployment is nevertheless unsupported and all processes must be coordinated.

Claim keeps event → tenant → endpoint → capacity ordering. Replay uses event →
endpoint → capacity; admission uses endpoint → new event → capacity. Guarded mode
changes lock the endpoint and read active state without acquiring event locks.
Recovery pre-locks all involved endpoints in UUID order **before** any terminal
transition can take the shared capacity row; it cannot acquire a new endpoint lock
after taking capacity. Retention of delivered history does not take endpoint/capacity
locks. Due publication skips later ordered admissions even during head backoff.

Sequence exhaustion returns an explicit conflict, never wraps. Existing tenant
isolation, receipt/rotation semantics, lifetime/cycle fences, tracing, count/byte
capacity and the original 10,000-delivery/60-second unordered gate remain required.
Ordered head-of-line latency/cost is reported separately and never substituted for
the unchanged gate. Restore the pre-cutover backup for a schema/binary rollback.

## Evidence

Replica admission/claim races; tied timestamps; head backoff and lost response;
expiry/recovery and stale completion; tail replay versus new admission; mode change
versus admission/replay; 410/re-enable; tenant quotas; capacity denial/rollback;
retained/deleted tail identity; old-runtime fences; migration rollback; UI/API
contracts and unchanged regressions. No v1 release is implied by this decision.

Reference: [PostgreSQL row locks](https://www.postgresql.org/docs/16/explicit-locking.html#LOCKING-ROWS).
