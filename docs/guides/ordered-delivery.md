# Ordered sender progression (M6 ER-033)

Ordering is off by default. An ordered endpoint claims only its oldest active
sequenced event. A retrying or interrupted head holds up later events until its
cycle is delivered or dead-lettered. This is per endpoint, not global or per tenant.
Tenant concurrency and durable count/byte capacity still apply independently.

The guarantee concerns sender claims, not receiver processing order or exactly-once
effects. A receiver can process a request and lose its response; retries can repeat
that effect. Delayed duplicates can outlive leases. Receivers still need idempotent
event-ID handling. No new sequence header or signed-payload format is introduced.
See [ADR 0014](../adr/0014-m6-ordered-sender-progression.md).

## Enable and inspect

At management endpoint creation, include the optional flag:

```json
{"url":"https://receiver.example/hooks","ordered":true}
```

Endpoint lists/detail/creation responses include `ordered`. The dashboard shows
the mode on cards and endpoint detail. On an existing endpoint, use **Edit
destination → Ordered sender progression**, or PATCH its current revision:

```json
{"expected_revision":3,"ordered":true}
```

Changing mode in either direction requires no pending/in-flight event or residual
lease, including expired leases awaiting recovery. A busy change returns 409
`ordering-active` and preserves the configuration/revision. Disabling an endpoint
does not drain its accepted backlog. Finish/recover existing work and retry the
current revision. URL/enabled changes remain available while work is active if
the ordering flag is unchanged. Ordering changes never rewrite earlier history.

Fresh accepted ordered events receive monotonic endpoint sequence identities,
serialized with their commits; equal request timestamps do not determine order.
Duplicates do not allocate again, and a rejected transaction rolls allocation back.
Private sequence metadata is not exposed in webhook requests or management event
responses. A stopped-service diagnostic can inspect the authoritative queue:

```sql
SELECT id, endpoint_sequence, status, next_attempt_at, lease_expires_at
FROM events
WHERE tenant_id = '<tenant UUID>' AND endpoint_id = '<endpoint UUID>'
ORDER BY endpoint_sequence NULLS LAST, received_at, id;
```

Do not edit event identities or reset `endpoints.last_sequence`. The counter survives
mode changes and retained-history deletion. Earlier unsequenced events have no
invented order. Counter exhaustion returns 409 `ordering-exhausted`, never wraps.

## Retry, recovery and replay

Only the head is eligible for dispatch/claim, including while it is waiting for
Retry-After/backoff or expired-lease recovery. A committed attempt can publish at
most one ready next head without waiting for a sweep tick. Failed wake/publication
is recovered by the normal durable sweep. A future retry stays blocked until due.
This does not bypass tenant quotas, capacity, endpoint enablement or lease fences.

A 410 disables the endpoint under its existing revision guard; later accepted work
waits. Correct/re-enable the endpoint to resume. There is no new cancellation API
or supported direct SQL cancellation of an active ordered cycle.

While ordered, replay requires the latest-ever **sequenced** admission, no other
active event/lease, and the existing terminal/version/budget checks. An accepted
tail replay keeps its sequence and reacquires capacity atomically. A later fresh
admission waits for that replay's cycle to finish. If fresh admission advances the
tail first, the earlier replay returns 409 `ordered-replay-conflict`. Failed replay
preserves history, DLQ state, replay count and capacity.

Older/unsequenced events cannot rewind progression while the flag is enabled.
Deleting the latest retained event does not make an older one the tail. Drain and
switch ordering off if an older event needs compatible unordered replay. Periods
with ordering off carry no ordering guarantee; their new events remain unsequenced.
The latest sequenced identity remains monotonic across such mode changes.

## Cost and operation

Head-of-line blocking is intentional: one slow/failing destination delays all later
events for that endpoint. New admissions can still fill its bounded backlog. Use
separate endpoints for independent flows when that matches the receiver contract.
Ordered admission serialization also trades concurrency for an unambiguous order.
The [local controlled comparison](../testing/m6-ordering.md) records that cost;
it is not a promise of receiver throughput or the full release load qualification.

Delivery remains at least once. Inspect persisted attempts/cycles to distinguish
HTTP observations from committed completion; a stale response cannot move the
database head. Existing tracing correlation and tenant isolation stay intact.

## Upgrade and rollback

Stop/drain all API and worker processes, back up, and apply all pending migrations
through `0009_m6_endpoint_ordering.sql`. The earlier
[capacity](admission-capacity.md#upgrade-and-rollback) and
[tracing](event-tracing.md#upgrade-and-rollback) requirements still apply.

Migration 0009 refuses an existing `ordered=true` flag from the previously reserved,
unimplemented column. Inspect those flags while stopped, retain a backup, and
explicitly resolve the legacy configuration before retrying. It does not infer a
historical sequence or silently clear flags. Legacy events remain unsequenced;
existing endpoints get a zero counter without rewriting identities or receipts.
Indexes/DDL are intentionally blocking and require planned downtime.

New startup requires exactly 0009. Additional transaction-local ordering markers
fence old ordered admissions/transitions; they are compatibility checks, not database
user authentication. They do not replace coordinated cutover: an already-running
old process can still perform some unordered operations. Do not mix runtimes.

Recovery acquires involved endpoint locks before taking shared capacity, avoiding
an inversion with ordered admission. Normal management mode changes read active
state without locking events. Arbitrary live SQL edits/parent deletion are outside
the supported runtime. To roll back schema/binaries, restore the pre-cutover backup
to a separate database. No production migration is performed by local validation.
