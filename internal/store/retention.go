package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

const RetentionBatchLimit = 1000

// RetentionResult describes a single bounded page, never a global backlog count.
type RetentionResult struct {
	Cutoff     time.Time `json:"cutoff"`
	Candidates int64     `json:"candidates"`
	Deleted    int64     `json:"deleted"`
	Limit      int       `json:"limit"`
	DryRun     bool      `json:"dry_run"`
}

// PurgeDelivered is privileged worker maintenance. Event locks serialize it with
// replay; no live receipt or unfinished dependency may be cascaded away.
func (s *Store) PurgeDelivered(ctx context.Context, days, limit int, dryRun bool) (RetentionResult, error) {
	var out RetentionResult
	if days < 1 || days > 3650 || limit < 1 || limit > RetentionBatchLimit {
		return out, errors.New("retention requires 1–3650 days and a batch of 1–1000")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	opts := pgx.TxOptions{}
	if dryRun {
		opts.AccessMode = pgx.ReadOnly
	}
	tx, err := s.pool.BeginTx(ctx, opts)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err = tx.Exec(ctx, `SELECT set_config('statement_timeout','2s',true),set_config('lock_timeout','100ms',true)`); err != nil {
		return out, err
	}
	var now time.Time
	if err = tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return out, err
	}
	now = now.UTC()
	out = RetentionResult{Cutoff: now.Add(-time.Duration(days) * 24 * time.Hour), Limit: limit, DryRun: dryRun}
	const eligible = `SELECT e.id FROM events e
		WHERE e.status='delivered' AND e.delivered_at<$1
		AND e.leased_by IS NULL AND e.lease_expires_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM idempotency_receipts r WHERE r.event_id=e.id AND r.expires_at>$3)
		AND NOT EXISTS (SELECT 1 FROM dead_letters d WHERE d.event_id=e.id)
		AND NOT EXISTS (SELECT 1 FROM delivery_attempts a WHERE a.event_id=e.id AND a.finished_at IS NULL)
		AND NOT EXISTS (SELECT 1 FROM delivery_cycles c WHERE c.event_id=e.id AND c.finished_at IS NULL)
		ORDER BY e.delivered_at,e.id LIMIT $2`
	if dryRun {
		err = tx.QueryRow(ctx, `SELECT count(*) FROM (`+eligible+`) page`, out.Cutoff, limit, now).Scan(&out.Candidates)
	} else {
		// Materialized row locks are held through all FK cascades and COMMIT.
		err = tx.QueryRow(ctx, `WITH page AS MATERIALIZED (`+eligible+` FOR UPDATE OF e SKIP LOCKED),
			removed AS (DELETE FROM events e USING page p WHERE e.id=p.id RETURNING e.id)
			SELECT count(*) FROM removed`, out.Cutoff, limit, now).Scan(&out.Deleted)
		out.Candidates = out.Deleted
	}
	if err != nil {
		return RetentionResult{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return RetentionResult{}, err
	}
	return out, nil
}
