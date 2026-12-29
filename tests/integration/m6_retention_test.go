package integration

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shellghostt/eventrelay/internal/delivery"
	"github.com/shellghostt/eventrelay/internal/store"
	"github.com/shellghostt/eventrelay/internal/stream"
	"github.com/shellghostt/eventrelay/internal/worker"
	"github.com/shellghostt/eventrelay/migrations"
	"github.com/shellghostt/eventrelay/tests/testutil"
)

func m6OldDelivered(t *testing.T, h *testutil.Harness, ep store.Endpoint, key string) store.Event {
	t.Helper()
	ctx := context.Background()
	e, _, err := h.Store.AcceptEvent(ctx, ep.TenantID, ep.ID, "retention", []byte(`{"synthetic":true}`), key, nil)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := h.Store.Claim(ctx, ep.TenantID, e.ID, "retention-fixture", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err = h.Store.Finish(ctx, lease, store.AttemptResult{Outcome: "success", Status: 204}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = h.SQL.Exec(ctx, `UPDATE events SET delivered_at=clock_timestamp()-interval '40 days',cycle_finished_at=clock_timestamp()-interval '40 days' WHERE id=$1`, e.ID); err != nil {
		t.Fatal(err)
	}
	return e
}

func m6Count(t *testing.T, h *testutil.Harness, table string) int {
	t.Helper()
	var count int
	// The table name is a constant from each test, never user input.
	if err := h.SQL.QueryRow(context.Background(), "SELECT count(*) FROM "+table).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestM6RetentionProtectsLiveWorkReceiptsAndOtherTenants(t *testing.T) {
	h := testutil.New(t)
	ctx := context.Background()
	ep := h.Endpoint(t, "https://retention.example")
	remove := m6OldDelivered(t, h, ep, "expired")
	if _, err := h.SQL.Exec(ctx, `UPDATE idempotency_receipts SET created_at=clock_timestamp()-interval '2 days',expires_at=clock_timestamp()-interval '1 day' WHERE event_id=$1`, remove.ID); err != nil {
		t.Fatal(err)
	}
	protected := []store.Event{m6OldDelivered(t, h, ep, "live")}
	recent := m6OldDelivered(t, h, ep, "")
	if _, err := h.SQL.Exec(ctx, `UPDATE events SET delivered_at=clock_timestamp() WHERE id=$1`, recent.ID); err != nil {
		t.Fatal(err)
	}
	protected = append(protected, recent)
	// Malformed/unfinished dependencies are conservatively retained.
	leased := m6OldDelivered(t, h, ep, "")
	if _, err := h.SQL.Exec(ctx, `UPDATE events SET leased_by='stale' WHERE id=$1`, leased.ID); err != nil {
		t.Fatal(err)
	}
	protected = append(protected, leased)
	unfinished := m6OldDelivered(t, h, ep, "")
	if _, err := h.SQL.Exec(ctx, `UPDATE delivery_attempts SET finished_at=NULL WHERE event_id=$1`, unfinished.ID); err != nil {
		t.Fatal(err)
	}
	protected = append(protected, unfinished)
	cycle := m6OldDelivered(t, h, ep, "")
	if _, err := h.SQL.Exec(ctx, `INSERT INTO delivery_cycles(event_id,cycle_no,started_at,final_status,attempt_count,max_attempts) VALUES($1,0,now(),'delivered',0,8)`, cycle.ID); err != nil {
		t.Fatal(err)
	}
	protected = append(protected, cycle)
	dlq := m6OldDelivered(t, h, ep, "")
	if _, err := h.SQL.Exec(ctx, `INSERT INTO dead_letters(event_id,reason) VALUES($1,'attempts_exhausted')`, dlq.ID); err != nil {
		t.Fatal(err)
	}
	protected = append(protected, dlq)
	for _, status := range []string{"pending", "dead_lettered", "canceled"} {
		e := h.Event(t, ep)
		if _, err := h.SQL.Exec(ctx, `UPDATE events SET status=$2,received_at=clock_timestamp()-interval '80 days',delivered_at=clock_timestamp()-interval '40 days' WHERE id=$1`, e.ID, status); err != nil {
			t.Fatal(err)
		}
		protected = append(protected, e)
	}
	inflight := h.Event(t, ep)
	if _, err := h.Store.Claim(ctx, ep.TenantID, inflight.ID, "live", time.Minute); err != nil {
		t.Fatal(err)
	}
	protected = append(protected, inflight)
	// A second tenant's live receipt remains intact during privileged global purge.
	var other uuid.UUID
	if err := h.SQL.QueryRow(ctx, `INSERT INTO tenants(name) VALUES('other') RETURNING id::text`).Scan(&other); err != nil {
		t.Fatal(err)
	}
	ep2, err := h.Store.CreateEndpoint(ctx, store.CreateEndpointInput{TenantID: other, URL: "https://other.example", IngestSecret: []byte("secret"), DeliverySecret: []byte("secret"), MaxAttempts: 8})
	if err != nil {
		t.Fatal(err)
	}
	protected = append(protected, m6OldDelivered(t, h, ep2, "live"))
	before := m6Count(t, h, "events")
	preview, err := h.Store.PurgeDelivered(ctx, 30, 1000, true)
	if err != nil || preview.Candidates != 1 || preview.Deleted != 0 || !preview.DryRun {
		t.Fatalf("preview=%+v err=%v", preview, err)
	}
	if m6Count(t, h, "events") != before {
		t.Fatal("preview mutated events")
	}
	result, err := h.Store.PurgeDelivered(ctx, 30, 1000, false)
	if err != nil || result.Deleted != 1 {
		t.Fatalf("purge=%+v err=%v", result, err)
	}
	if _, err = h.Store.EventDetailByID(ctx, ep.TenantID, remove.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("purged detail err=%v", err)
	}
	if _, err = h.Store.Replay(ctx, ep.TenantID, remove.ID, 0); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("purged replay err=%v", err)
	}
	for _, e := range protected {
		var exists bool
		if err = h.SQL.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE tenant_id=$1 AND id=$2)`, e.TenantID, e.ID).Scan(&exists); err != nil || !exists {
			t.Fatalf("protected event removed: %s err=%v", e.ID, err)
		}
	}
	var dependents int
	if err = h.SQL.QueryRow(ctx, `SELECT (SELECT count(*) FROM delivery_attempts WHERE event_id=$1)+(SELECT count(*) FROM idempotency_receipts WHERE event_id=$1)`, remove.ID).Scan(&dependents); err != nil || dependents != 0 {
		t.Fatalf("cascade count=%d err=%v", dependents, err)
	}
}

func TestM6RetentionSkipsReplayLockAndResetsAge(t *testing.T) {
	h := testutil.New(t)
	ctx := context.Background()
	ep := h.Endpoint(t, "https://retention.example")
	e := m6OldDelivered(t, h, ep, "")
	tx, err := h.SQL.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, `SELECT id FROM events WHERE id=$1 FOR UPDATE`, e.ID); err != nil {
		t.Fatal(err)
	}
	preview, err := h.Store.PurgeDelivered(ctx, 30, 1000, true)
	if err != nil || preview.Candidates != 1 {
		t.Fatalf("preview must not wait for event locks: result=%+v err=%v", preview, err)
	}
	result, err := h.Store.PurgeDelivered(ctx, 30, 1000, false)
	if err != nil || result.Deleted != 0 {
		t.Fatalf("locked purge=%+v err=%v", result, err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = h.Store.Replay(ctx, ep.TenantID, e.ID, 0); err != nil {
		t.Fatal(err)
	}
	result, err = h.Store.PurgeDelivered(ctx, 30, 1000, false)
	if err != nil || result.Deleted != 0 {
		t.Fatalf("replayed purge=%+v err=%v", result, err)
	}
	lease, err := h.Store.Claim(ctx, ep.TenantID, e.ID, "replayed", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err = h.Store.Finish(ctx, lease, store.AttemptResult{Outcome: "success", Status: 204}, nil); err != nil {
		t.Fatal(err)
	}
	result, err = h.Store.PurgeDelivered(ctx, 30, 1000, false)
	if err != nil || result.Deleted != 0 {
		t.Fatalf("fresh cycle purge=%+v err=%v", result, err)
	}
	if _, err = h.SQL.Exec(ctx, `UPDATE events SET delivered_at=clock_timestamp()-interval '40 days' WHERE id=$1`, e.ID); err != nil {
		t.Fatal(err)
	}
	result, err = h.Store.PurgeDelivered(ctx, 30, 1000, false)
	if err != nil || result.Deleted != 1 || m6Count(t, h, "delivery_cycles") != 0 || m6Count(t, h, "delivery_attempts") != 0 {
		t.Fatalf("archived history purge=%+v err=%v", result, err)
	}
}

func TestM6RetentionConcurrentPagesAreBoundedAndRestartable(t *testing.T) {
	h := testutil.New(t)
	ctx := context.Background()
	ep := h.Endpoint(t, "https://retention.example")
	tx, err := h.SQL.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, `SELECT set_config('eventrelay.api_schema_version','5',true)`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO events(tenant_id,endpoint_id,event_type,payload,status,delivered_at) SELECT $1,$2,'bulk','{}','delivered',clock_timestamp()-interval '40 days' FROM generate_series(1,1003)`, ep.TenantID, ep.ID); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	preview, err := h.Store.PurgeDelivered(ctx, 30, 1000, true)
	if err != nil || preview.Candidates != 1000 {
		t.Fatalf("bounded preview=%+v err=%v", preview, err)
	}
	var wg sync.WaitGroup
	results := make(chan store.RetentionResult, 2)
	errorsCh := make(chan error, 2)
	for range 2 {
		wg.Go(func() {
			r, err := h.Store.PurgeDelivered(ctx, 30, 400, false)
			results <- r
			errorsCh <- err
		})
	}
	wg.Wait()
	close(results)
	close(errorsCh)
	for err := range errorsCh {
		if err != nil {
			t.Fatal(err)
		}
	}
	for r := range results {
		if r.Deleted != 400 {
			t.Fatalf("concurrent page=%+v", r)
		}
	}
	// A new Store models process restart; no in-memory cursor is needed.
	restarted, err := store.Open(ctx, h.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	r, err := restarted.PurgeDelivered(ctx, 30, 1000, false)
	if err != nil || r.Deleted != 203 || m6Count(t, h, "events") != 0 {
		t.Fatalf("restart page=%+v err=%v", r, err)
	}
}

func TestM6RetentionCascadeFailureRollsBackEntirePage(t *testing.T) {
	h := testutil.New(t)
	ctx := context.Background()
	ep := h.Endpoint(t, "https://retention.example")
	for range 2 {
		m6OldDelivered(t, h, ep, "")
	}
	if _, err := h.SQL.Exec(ctx, `CREATE FUNCTION block_purge() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic cascade failure'; END $$; CREATE TRIGGER block_purge BEFORE DELETE ON delivery_attempts FOR EACH ROW EXECUTE FUNCTION block_purge()`); err != nil {
		t.Fatal(err)
	}
	r, err := h.Store.PurgeDelivered(ctx, 30, 1000, false)
	if err == nil || r.Deleted != 0 || m6Count(t, h, "events") != 2 || m6Count(t, h, "delivery_attempts") != 2 {
		t.Fatalf("failed page=%+v err=%v", r, err)
	}
	if _, err = h.SQL.Exec(ctx, `DROP TRIGGER block_purge ON delivery_attempts`); err != nil {
		t.Fatal(err)
	}
	r, err = h.Store.PurgeDelivered(ctx, 30, 1000, false)
	if err != nil || r.Deleted != 2 {
		t.Fatalf("retry page=%+v err=%v", r, err)
	}
}

func TestM6RetentionBoundsCascadeLockWaitAndCancellation(t *testing.T) {
	h := testutil.New(t)
	ctx := context.Background()
	ep := h.Endpoint(t, "https://retention.example")
	e := m6OldDelivered(t, h, ep, "")
	tx, err := h.SQL.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, `SELECT id FROM delivery_attempts WHERE event_id=$1 FOR UPDATE`, e.ID); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err = h.Store.PurgeDelivered(ctx, 30, 1000, false); err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("unbounded/accepted locked cascade: elapsed=%s err=%v", time.Since(start), err)
	}
	if m6Count(t, h, "events") != 1 {
		t.Fatal("lock timeout did not roll back")
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = h.Store.PurgeDelivered(canceled, 30, 1000, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled page err=%v", err)
	}
	if r, err := h.Store.PurgeDelivered(ctx, 30, 1000, false); err != nil || r.Deleted != 1 {
		t.Fatalf("post-timeout retry=%+v err=%v", r, err)
	}
}

func TestM6RetentionWorksWithoutRedisAndStopsOnShutdown(t *testing.T) {
	h := testutil.New(t)
	ep := h.Endpoint(t, "https://retention.example")
	m6OldDelivered(t, h, ep, "")
	broken, err := stream.Open("redis://127.0.0.1:1/0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = broken.Close() }()
	client := delivery.New(time.Second, true)
	defer client.Close()
	w := worker.Worker{Store: h.Store, Stream: broken, Client: client, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Concurrency: 1, LeaseDuration: time.Minute, SweepInterval: time.Second, RetentionDays: 30}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for m6Count(t, h, "events") != 0 {
		if time.Now().After(deadline) {
			t.Fatal("retention was blocked by Redis outage")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err = <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("worker maintenance did not stop")
	}
}

func TestM6RetentionUpgradeIsAdditiveAndRejectsUnpreparedSchema(t *testing.T) {
	ctx := context.Background()
	base := testutil.DatabaseURL(t)
	admin, err := pgxpool.New(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := testutil.NewSchema(t, admin)
	dsn := testutil.WithSearchPath(t, base, schema)
	s, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.Migrate(ctx, subsetMigrations(t, "0001_init.sql", "0002_dispatch.sql", "0003_m3_retry_policy.sql", "0004_m4_inspection_and_replay.sql", "0005_m5_tenancy_keys_limits.sql")); err != nil {
		t.Fatal(err)
	}
	if err = s.RequireCurrentSchema(ctx); err == nil {
		t.Fatal("M5 schema accepted before preparing M6 indexes")
	}
	tenant := uuid.MustParse(store.DefaultTenantID)
	ep, err := s.CreateEndpoint(ctx, store.CreateEndpointInput{TenantID: tenant, URL: "https://upgrade.example", IngestSecret: []byte("kept"), DeliverySecret: []byte("kept"), MaxAttempts: 8})
	if err != nil {
		t.Fatal(err)
	}
	e, _, err := s.AcceptEvent(ctx, tenant, ep.ID, "kept", []byte(`{"kept":true}`), "receipt", nil)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = s.Migrate(ctx, migrations.FS); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.RequireCurrentSchema(ctx); err != nil {
		t.Fatal(err)
	}
	duplicate, fresh, err := s.AcceptEvent(ctx, tenant, ep.ID, "kept", []byte(`{"kept":true}`), "receipt", nil)
	if err != nil || fresh || duplicate.ID != e.ID {
		t.Fatalf("upgrade changed receipt: fresh=%t duplicate=%s err=%v", fresh, duplicate.ID, err)
	}
	lease, err := s.Claim(ctx, tenant, e.ID, "after-upgrade", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Finish(ctx, lease, store.AttemptResult{Outcome: "success", Status: 204}, nil); err != nil {
		t.Fatal(err)
	}
}
