package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shellghostt/eventrelay/internal/retry"
)

// Lease fences completion by an unguessable token and attempt number.
type Lease struct {
	Event    Event
	Endpoint Endpoint
	Token    string
}

var ErrLeaseLost = errors.New("delivery lease expired or replaced")

// beginDelivery marks every transition with the post-cutover runtime version.
// The marker is transaction-local; it never leaks into pooled connections.
func (s *Store) beginDelivery(ctx context.Context) (pgx.Tx, error) {
	return s.pool.BeginTx(ctx, pgx.TxOptions{BeginQuery: `BEGIN; SELECT set_config('eventrelay.worker_schema_version','5',true),set_config('eventrelay.ordering_schema_version','9',true)`})
}

// beginPipelinedDelivery queues transaction startup with the initial reads.
// The caller owns the connection until COMMIT is acknowledged or rollback runs.
func (s *Store) beginPipelinedDelivery(ctx context.Context) (*pgxpool.Conn, *pgx.Batch, error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return nil, nil, err
	}
	batch := &pgx.Batch{}
	batch.Queue("BEGIN")
	batch.Queue(`SELECT set_config('eventrelay.worker_schema_version','5',true),set_config('eventrelay.ordering_schema_version','9',true)`)
	return conn, batch, nil
}

// startDeliveryBatch consumes the startup acknowledgements before reading locks.
func startDeliveryBatch(batch pgx.BatchResults) error {
	if _, err := batch.Exec(); err != nil {
		return err
	}
	_, err := batch.Exec()
	return err
}

func releasePipelinedDelivery(conn *pgxpool.Conn) {
	if conn.Conn().PgConn().TxStatus() != 'I' {
		_, _ = conn.Exec(context.Background(), "ROLLBACK")
	}
	conn.Release()
}

// Claim atomically leases one due event and records the start before any HTTP I/O.
func (s *Store) Claim(ctx context.Context, tenant, id uuid.UUID, worker string, duration time.Duration) (Lease, error) {
	tx, locks, err := s.beginPipelinedDelivery(ctx)
	if err != nil {
		return Lease{}, err
	}
	defer releasePipelinedDelivery(tx)
	token := worker + ":" + uuid.NewString()
	// Materialize the locked event before the correlated tenant locking query.
	// This preserves event -> tenant order in one round trip and prevents stale
	// dispatches from taking the shared tenant lock when no event is claimable.
	var enabled bool
	var concurrency int
	locks.Queue(`WITH claim_event AS MATERIALIZED (
		SELECT `+eventColumns+` FROM events
		WHERE tenant_id=$1::uuid AND id=$2::uuid AND status='pending' AND next_attempt_at<=now()
		AND cycle_attempt_count<cycle_max_attempts AND attempt_count<2147483647
		FOR UPDATE SKIP LOCKED
	)
	SELECT e.*,t.enabled,t.delivery_concurrency FROM claim_event e
	CROSS JOIN LATERAL (
		SELECT enabled,delivery_concurrency FROM tenants WHERE id=e.tenant_id::uuid FOR NO KEY UPDATE
	) t`, tenant.String(), id.String())
	locked := tx.SendBatch(ctx, locks)
	defer func() { _ = locked.Close() }()
	if err = startDeliveryBatch(locked); err != nil {
		return Lease{}, err
	}
	e, err := scanEvent(locked.QueryRow(), &enabled, &concurrency)
	closeErr := locked.Close()
	if errors.Is(err, pgx.ErrNoRows) {
		return Lease{}, ErrNotFound
	}
	if err != nil {
		return Lease{}, err
	}
	if closeErr != nil {
		return Lease{}, closeErr
	}
	if !enabled {
		return Lease{}, ErrNotFound
	}
	// This statement starts after the tenant lock, so its live-lease snapshot
	// includes the previous claimant's commit. Keep the endpoint share lock,
	// quota gate, lease update and attempt insert in one round trip while holding
	// that tenant lock. The attempt depends on the claimed row; no quota-denied
	// claim can create an attempt. Project previous-secret expiry after acquiring
	// the endpoint lock, including when that lock wait crosses the grace boundary.
	var ep Endpoint
	ep.ID = e.EndpointID
	ep.TenantID = tenant
	ep.Enabled = true
	writes := &pgx.Batch{}
	writes.Queue(`WITH claim_endpoint AS MATERIALIZED (
		SELECT url,delivery_secret,max_attempts,revision,delivery_secret_previous,secrets_previous_expires_at,ordered
		FROM endpoints WHERE tenant_id=$1::uuid AND id=$5::uuid AND enabled FOR SHARE
	), claimed AS (
		UPDATE events SET status='in_flight',leased_by=$3,
		lease_expires_at=clock_timestamp()+$4::interval,attempt_count=attempt_count+1,
		cycle_attempt_count=cycle_attempt_count+1 FROM claim_endpoint
		WHERE tenant_id=$1::uuid AND id=$2::uuid
		AND (NOT claim_endpoint.ordered OR (events.endpoint_sequence IS NOT NULL AND NOT EXISTS (
			SELECT 1 FROM events older WHERE older.tenant_id=$1::uuid AND older.endpoint_id=$5::uuid
			AND older.status IN ('pending','in_flight') AND older.endpoint_sequence<events.endpoint_sequence
		))) AND
		(SELECT count(*) FROM (SELECT 1 FROM events WHERE tenant_id=$1::uuid
		AND status='in_flight' AND lease_expires_at>clock_timestamp() LIMIT $6) live)<$6
		RETURNING `+eventColumns+`
	), started AS (
		INSERT INTO delivery_attempts(event_id,attempt_no,started_at,outcome,cycle_no,cycle_attempt_no,endpoint_revision)
		SELECT c.id::uuid,c.attempt_count,now(),'in_flight',c.replay_count,c.cycle_attempt_count,p.revision
		FROM claimed c CROSS JOIN claim_endpoint p RETURNING event_id
	)
	SELECT c.*,p.url,p.delivery_secret,p.max_attempts,p.revision,
	CASE WHEN p.secrets_previous_expires_at>clock_timestamp() THEN p.delivery_secret_previous END,p.secrets_previous_expires_at,p.ordered,
	COALESCE((SELECT trace_parent FROM event_trace_context WHERE event_id=$2::uuid),'')
	FROM claimed c CROSS JOIN claim_endpoint p WHERE EXISTS(SELECT 1 FROM started)`,
		tenant.String(), id.String(), token, fmt.Sprintf("%f seconds", duration.Seconds()), ep.ID.String(), concurrency)
	// Commit in the same network exchange as the claim writes. The tenant lock
	// is released by PostgreSQL without waiting for a separate client round trip.
	writes.Queue("COMMIT")
	completed := tx.SendBatch(ctx, writes)
	var parent string
	e, err = scanEvent(completed.QueryRow(), &ep.URL, &ep.DeliverySecret, &ep.MaxAttempts, &ep.Revision, &ep.DeliverySecretPrevious, &ep.PreviousExpiresAt, &ep.Ordered, &parent)
	e.TraceParent = parent
	tag, commitErr := completed.Exec()
	closeErr = completed.Close()
	if errors.Is(err, pgx.ErrNoRows) {
		return Lease{}, ErrNotFound
	}
	if err != nil {
		return Lease{}, orderingError(err)
	}
	if commitErr != nil {
		return Lease{}, commitErr
	}
	if closeErr != nil {
		return Lease{}, closeErr
	}
	if tag.String() != "COMMIT" {
		return Lease{}, pgx.ErrTxCommitRollback
	}
	return Lease{Event: e, Endpoint: ep, Token: token}, nil
}

type AttemptResult struct {
	Outcome  string
	Status   int
	Error    string
	Duration time.Duration
	// RetryAfter is the raw Retry-After header of a retryable response. The
	// caller parses it and never persists or logs the raw value.
	RetryAfter string
	// PolicyRejected marks a destination address refused before dialing. It
	// preserves the M2 network outcome while selecting the policy terminal reason.
	PolicyRejected bool
}

// Finish commits the attempt and event transition together. Stale workers
// cannot write. For failures, decide runs once after the row lock and all lease
// fences succeed. The caller captures completion time before calling Finish
// and supplies a calculation under its own policy; stale completions never
// redraw jitter. Successful attempts do not call decide and may pass nil.
// The callback must be a bounded calculation without I/O while the row is locked.
func (s *Store) Finish(ctx context.Context, lease Lease, result AttemptResult, decide func() (retry.Decision, error)) error {
	tx, locks, err := s.beginPipelinedDelivery(ctx)
	if err != nil {
		return err
	}
	defer releasePipelinedDelivery(tx)
	e := lease.Event
	var found string
	locks.Queue(`SELECT id::text FROM events WHERE tenant_id=$1::uuid AND id=$2::uuid
		AND status='in_flight' AND leased_by=$3 AND attempt_count=$4 FOR UPDATE`, e.TenantID.String(), e.ID.String(), lease.Token, e.AttemptCount)
	// This is a separate statement after the locking statement, even when both
	// are sent together. Its wall-clock check cannot run before that lock wait.
	locks.Queue(`SELECT lease_expires_at>clock_timestamp() FROM events WHERE tenant_id=$1::uuid AND id=$2::uuid`, e.TenantID.String(), e.ID.String())
	locked := tx.SendBatch(ctx, locks)
	defer func() { _ = locked.Close() }()
	if err = startDeliveryBatch(locked); err != nil {
		return err
	}
	err = locked.QueryRow().Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrLeaseLost
	}
	if err != nil {
		return err
	}
	// Check database wall time after acquiring the row lock. now() is the
	// transaction's start time, and even a SELECT target may be evaluated before
	// its FOR UPDATE lock wait. A blocked completion must not accept an old lease.
	var live bool
	if err = locked.QueryRow().Scan(&live); err != nil {
		return err
	}
	if err = locked.Close(); err != nil {
		return err
	}
	if !live {
		return ErrLeaseLost
	}
	var decision retry.Decision
	if result.Outcome != "success" {
		if decide == nil {
			return errors.New("store: retry decision is required")
		}
		decision, err = decide()
		if err != nil {
			return fmt.Errorf("store: retry scheduling failed: %w", err)
		}
		if !decision.Terminal && decision.NextAttempt.IsZero() {
			return errors.New("store: retry decision without a next attempt time")
		}
		if decision.Terminal && decision.Reason == "" {
			return errors.New("store: terminal decision without a reason")
		}
	}
	errorText := result.Error
	if decision.Diagnostic != "" {
		if errorText == "" {
			errorText = decision.Diagnostic
		} else {
			errorText = errorText + "; " + decision.Diagnostic
		}
	}
	status := StatusPending
	if result.Outcome == "success" {
		status = StatusDelivered
	} else if decision.Terminal {
		status = StatusDeadLettered
	}
	// All completion writes retain their order in this transaction. Read every
	// result, including COMMIT, before reporting success; a failed write aborts it.
	writes := &pgx.Batch{}
	// A terminal transition releases the shared capacity row. For HTTP 410,
	// acquire the endpoint lock first so admission's endpoint -> capacity order
	// cannot deadlock against capacity -> endpoint. Other completions do not
	// mutate endpoint configuration and need no additional lock/round trip.
	if result.Status == 410 {
		writes.Queue(`SELECT id FROM endpoints WHERE tenant_id=$1::uuid AND id=$2::uuid FOR UPDATE`, e.TenantID.String(), e.EndpointID.String())
	}
	writes.Queue(`UPDATE delivery_attempts SET finished_at=now(),outcome=$3,response_status=NULLIF($4,0),error=NULLIF($5,''),duration_ms=$6 WHERE event_id=$1::uuid AND attempt_no=$2`, e.ID.String(), e.AttemptCount, result.Outcome, result.Status, errorText, result.Duration.Milliseconds())
	writes.Queue(`UPDATE events SET status=$3,leased_by=NULL,lease_expires_at=NULL,last_error=NULLIF($4,''),
		next_attempt_at=CASE WHEN $3='pending' THEN $5::timestamptz ELSE now() END,
		dispatch_after=now(),delivered_at=CASE WHEN $3='delivered' THEN now() ELSE NULL END,
		cycle_finished_at=CASE WHEN $3 IN ('delivered','dead_lettered') THEN now() ELSE NULL END
		WHERE tenant_id=$1::uuid AND id=$2::uuid`, e.TenantID.String(), e.ID.String(), status, errorText, decision.NextAttempt)
	if status == StatusDeadLettered {
		writes.Queue(`INSERT INTO dead_letters(event_id,reason,last_error) VALUES($1::uuid,$2,NULLIF($3,'')) ON CONFLICT(event_id) DO UPDATE SET reason=excluded.reason,last_error=excluded.last_error,moved_at=now()`, e.ID.String(), decision.Reason, errorText)
	}
	if result.Status == 410 {
		writes.Queue(`UPDATE endpoints SET enabled=false,updated_at=now()
			WHERE tenant_id=$1::uuid AND id=$2::uuid AND revision=$3`, e.TenantID.String(), e.EndpointID.String(), lease.Endpoint.Revision)
	}
	writes.Queue("COMMIT")
	completed := tx.SendBatch(ctx, writes)
	defer func() { _ = completed.Close() }()
	for i := 0; i < writes.Len(); i++ {
		tag, writeErr := completed.Exec()
		if writeErr != nil {
			return writeErr
		}
		if i == writes.Len()-1 && tag.String() != "COMMIT" {
			return pgx.ErrTxCommitRollback
		}
	}
	return completed.Close()
}

type Dispatch struct {
	TenantID    uuid.UUID
	EventID     uuid.UUID
	TraceParent string
}

// Due claims a bounded page for publication. Redis loss is recovered from these rows.
func (s *Store) Due(ctx context.Context, tenant uuid.UUID, limit int, interval time.Duration) ([]Dispatch, error) {
	return s.due(ctx, tenant.String(), nil, limit, interval)
}

// DueEndpoint wakes at most one ready ordered head after a committed attempt.
// Periodic DueAll remains the durable recovery path if publication fails.
func (s *Store) DueEndpoint(ctx context.Context, tenant, endpoint uuid.UUID, interval time.Duration) ([]Dispatch, error) {
	return s.due(ctx, tenant.String(), endpoint.String(), 1, interval)
}

// DueAll is privileged worker dispatch; public management never calls it.
func (s *Store) DueAll(ctx context.Context, limit int, interval time.Duration) ([]Dispatch, error) {
	return s.due(ctx, nil, nil, limit, interval)
}

func (s *Store) due(ctx context.Context, tenant, endpoint any, limit int, interval time.Duration) ([]Dispatch, error) {
	if limit < 1 || limit > 256 {
		limit = 256
	}
	rows, err := s.pool.Query(ctx, `UPDATE events SET dispatch_after=now()+$3::interval
		WHERE id IN (SELECT e.id FROM events e JOIN endpoints p ON p.id=e.endpoint_id AND p.tenant_id=e.tenant_id
		JOIN tenants t ON t.id=e.tenant_id
		WHERE ($1::uuid IS NULL OR e.tenant_id=$1::uuid) AND ($4::uuid IS NULL OR e.endpoint_id=$4::uuid)
		AND e.status='pending' AND e.next_attempt_at<=now() AND e.dispatch_after<=now()
		AND p.enabled AND t.enabled
		AND (NOT p.ordered OR (e.endpoint_sequence IS NOT NULL AND NOT EXISTS (
			SELECT 1 FROM events older WHERE older.tenant_id=e.tenant_id AND older.endpoint_id=e.endpoint_id
			AND older.status IN ('pending','in_flight') AND older.endpoint_sequence<e.endpoint_sequence
		))) ORDER BY e.dispatch_after,e.id LIMIT $2 FOR UPDATE OF e SKIP LOCKED)
		RETURNING tenant_id::text,id::text,COALESCE((SELECT trace_parent FROM event_trace_context WHERE event_id=events.id),'')`, tenant, limit, fmt.Sprintf("%f seconds", interval.Seconds()), endpoint)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Dispatch, 0, limit)
	for rows.Next() {
		var d Dispatch
		if err := rows.Scan(&d.TenantID, &d.EventID, &d.TraceParent); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// RecoverExpired closes incomplete attempts and makes their events eligible
// again. An expired lease consumes its already claimed attempt: the attempt
// closes once as lease_expired, the same attempt budget applies, and no extra
// uncounted HTTP attempt is created. The caller supplies the schedule for the
// next attempt; it is consulted at most once per recovered row inside the same
// transaction, so concurrent sweepers cannot redraw it (ADR 0005).
func (s *Store) RecoverExpired(ctx context.Context, tenant uuid.UUID, next func(failedAttempt int) time.Time) (int64, error) {
	return s.recoverExpired(ctx, tenant.String(), next)
}

// RecoverExpiredAll retains each row's actual owner, including disabled tenants.
func (s *Store) RecoverExpiredAll(ctx context.Context, next func(int) time.Time) (int64, error) {
	return s.recoverExpired(ctx, nil, next)
}

func (s *Store) recoverExpired(ctx context.Context, tenant any, next func(failedAttempt int) time.Time) (int64, error) {
	if next == nil {
		return 0, errors.New("store: recovery schedule is required")
	}
	tx, err := s.beginDelivery(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	rows, err := tx.Query(ctx, `SELECT e.id::text,e.tenant_id::text,e.endpoint_id::text,e.attempt_count,e.cycle_attempt_count,e.cycle_max_attempts FROM events e
		WHERE ($1::uuid IS NULL OR e.tenant_id=$1::uuid) AND e.status='in_flight' AND e.lease_expires_at<=now() ORDER BY e.lease_expires_at LIMIT 256 FOR UPDATE OF e SKIP LOCKED`, tenant)
	if err != nil {
		return 0, err
	}
	type expired struct {
		id, endpoint               string
		tenant                     string
		attempt, cycleAttempt, max int
	}
	var expiredRows []expired
	for rows.Next() {
		var x expired
		if err := rows.Scan(&x.id, &x.tenant, &x.endpoint, &x.attempt, &x.cycleAttempt, &x.max); err != nil {
			rows.Close()
			return 0, err
		}
		expiredRows = append(expiredRows, x)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	if len(expiredRows) > 0 {
		endpoints := make([]string, 0, len(expiredRows))
		for _, x := range expiredRows {
			endpoints = append(endpoints, x.endpoint)
		}
		// Acquire every endpoint before any terminal transition takes capacity.
		// The row guards can then reuse these locks without an inversion against
		// a concurrent ordered admission holding endpoint -> capacity.
		if _, err = tx.Exec(ctx, `SELECT id FROM endpoints WHERE id IN (SELECT unnest($1::text[])::uuid) ORDER BY id FOR SHARE`, endpoints); err != nil {
			return 0, err
		}
	}
	for _, x := range expiredRows {
		_, err = tx.Exec(ctx, `UPDATE delivery_attempts SET outcome='lease_expired',finished_at=now(),error='worker lease expired',duration_ms=LEAST(2147483647,EXTRACT(EPOCH FROM(now()-started_at))*1000)::integer WHERE event_id=$1::uuid AND attempt_no=$2 AND outcome='in_flight'`, x.id, x.attempt)
		if err != nil {
			return 0, err
		}
		status := StatusPending
		nextAttempt := time.Time{}
		if x.cycleAttempt >= x.max {
			status = StatusDeadLettered
		} else {
			nextAttempt = next(x.cycleAttempt)
			if nextAttempt.IsZero() {
				return 0, fmt.Errorf("store: recovery schedule returned no time for attempt %d", x.attempt)
			}
		}
		_, err = tx.Exec(ctx, `UPDATE events SET status=$3,leased_by=NULL,lease_expires_at=NULL,
			next_attempt_at=CASE WHEN $3='pending' THEN $4::timestamptz ELSE now() END,
			dispatch_after=now(),last_error='worker lease expired',
			cycle_finished_at=CASE WHEN $3='dead_lettered' THEN now() ELSE NULL END
			WHERE tenant_id=$1::uuid AND id=$2::uuid`, x.tenant, x.id, status, nextAttempt)
		if err != nil {
			return 0, err
		}
		if status == StatusDeadLettered {
			_, err = tx.Exec(ctx, `INSERT INTO dead_letters(event_id,reason) VALUES($1::uuid,$2) ON CONFLICT(event_id) DO NOTHING`, x.id, retry.ReasonAttemptsExhausted)
			if err != nil {
				return 0, err
			}
		}
	}
	return int64(len(expiredRows)), tx.Commit(ctx)
}
