package integration

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/shellghostt/eventrelay/internal/store"
	"github.com/shellghostt/eventrelay/tests/testutil"
)

func TestM5ClaimLocksEventBeforeTenantAndStaleDispatchDoesNotWait(t *testing.T) {
	h := testutil.New(t)
	ep := h.Endpoint(t, "https://destination.example")
	stale := h.Event(t, ep)
	lease, err := h.Store.Claim(t.Context(), ep.TenantID, stale.ID, "complete", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err = h.Store.Finish(t.Context(), lease, store.AttemptResult{Outcome: "success", Status: 204}, nil); err != nil {
		t.Fatal(err)
	}
	pending := h.Event(t, ep)
	blocker, err := h.SQL.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(context.Background()) }()
	if _, err = blocker.Exec(t.Context(), `SELECT 1 FROM tenants WHERE id=$1::uuid FOR NO KEY UPDATE`, ep.TenantID); err != nil {
		t.Fatal(err)
	}

	// A stale publication must not join the tenant's serialized claim queue.
	staleCtx, cancelStale := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancelStale()
	_, err = h.Store.Claim(staleCtx, ep.TenantID, stale.ID, "stale", time.Minute)
	if !errors.Is(err, store.ErrNotFound) || staleCtx.Err() != nil {
		t.Fatal("stale dispatch waited for the tenant lock", err, staleCtx.Err())
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	type result struct {
		lease store.Lease
		err   error
	}
	done := make(chan result, 1)
	go func() {
		l, claimErr := h.Store.Claim(ctx, ep.TenantID, pending.ID, "blocked", time.Minute)
		done <- result{l, claimErr}
	}()
	// Observe the event lock while the claimant is blocked on the tenant.
	// This checks the SQL execution order, rather than relying on EXPLAIN text.
	deadline := time.Now().Add(3 * time.Second)
	locked := false
	for time.Now().Before(deadline) {
		probe, probeErr := h.SQL.Begin(ctx)
		if probeErr != nil {
			t.Fatal(probeErr)
		}
		_, probeErr = probe.Exec(ctx, `SELECT 1 FROM events WHERE id=$1::uuid FOR UPDATE NOWAIT`, pending.ID)
		_ = probe.Rollback(context.Background())
		var pgErr *pgconn.PgError
		if errors.As(probeErr, &pgErr) && pgErr.Code == "55P03" {
			locked = true
			break
		}
		if probeErr != nil {
			t.Fatal(probeErr)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !locked {
		t.Fatal("claim did not lock the event before waiting for the tenant")
	}
	if err = blocker.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		if err = h.Store.Finish(ctx, got.lease, store.AttemptResult{Outcome: "success", Status: 204}, nil); err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestM5PipelinedDeliveryRejectsDeferredCommitFailures(t *testing.T) {
	h := testutil.New(t)
	ep := h.Endpoint(t, "https://destination.example")
	e := h.Event(t, ep)
	_, err := h.SQL.Exec(t.Context(), `
		CREATE FUNCTION reject_delivery_commit() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'synthetic deferred commit rejection' USING ERRCODE='23514'; END $$;
		CREATE CONSTRAINT TRIGGER reject_claim_commit AFTER INSERT ON delivery_attempts
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION reject_delivery_commit();`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.Store.Claim(t.Context(), ep.TenantID, e.ID, "rejected", time.Minute)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatal("claim did not propagate its COMMIT failure", err)
	}
	var status, outcome string
	var attempts, rows int
	if err = h.SQL.QueryRow(t.Context(), `SELECT status,attempt_count,(SELECT count(*) FROM delivery_attempts) FROM events WHERE id=$1::uuid`, e.ID).Scan(&status, &attempts, &rows); err != nil || status != "pending" || attempts != 0 || rows != 0 {
		t.Fatal("rejected claim changed durable state", status, attempts, rows, err)
	}
	if _, err = h.SQL.Exec(t.Context(), `DROP TRIGGER reject_claim_commit ON delivery_attempts`); err != nil {
		t.Fatal(err)
	}
	lease, err := h.Store.Claim(t.Context(), ep.TenantID, e.ID, "accepted", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.SQL.Exec(t.Context(), `CREATE CONSTRAINT TRIGGER reject_finish_commit AFTER UPDATE ON delivery_attempts
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.outcome='success') EXECUTE FUNCTION reject_delivery_commit()`)
	if err != nil {
		t.Fatal(err)
	}
	err = h.Store.Finish(t.Context(), lease, store.AttemptResult{Outcome: "success", Status: 204}, nil)
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatal("completion did not propagate its COMMIT failure", err)
	}
	if err = h.SQL.QueryRow(t.Context(), `SELECT e.status,e.attempt_count,a.outcome FROM events e JOIN delivery_attempts a ON a.event_id=e.id WHERE e.id=$1::uuid`, e.ID).Scan(&status, &attempts, &outcome); err != nil || status != "in_flight" || attempts != 1 || outcome != "in_flight" {
		t.Fatal("rejected completion changed durable state", status, attempts, outcome, err)
	}
	if _, err = h.SQL.Exec(t.Context(), `DROP TRIGGER reject_finish_commit ON delivery_attempts`); err != nil {
		t.Fatal(err)
	}
	if err = h.Store.Finish(t.Context(), lease, store.AttemptResult{Outcome: "success", Status: 204}, nil); err != nil {
		t.Fatal("could not reuse the preserved lease after failed commit", err)
	}
}
