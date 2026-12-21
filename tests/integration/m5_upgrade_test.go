package integration

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shellghostt/eventrelay/internal/store"
	"github.com/shellghostt/eventrelay/migrations"
	"github.com/shellghostt/eventrelay/tests/testutil"
)

func TestM5UpgradePreservesHistoryAndRejectsOldAdmissionAndOwnership(t *testing.T) {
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
	t.Cleanup(s.Close)
	if err = s.Migrate(ctx, subsetMigrations(t, "0001_init.sql", "0002_dispatch.sql", "0003_m3_retry_policy.sql", "0004_m4_inspection_and_replay.sql")); err != nil {
		t.Fatal(err)
	}
	if err = s.RequireCurrentSchema(ctx); err == nil {
		t.Fatal("unprepared schema was accepted")
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	tenant := uuid.MustParse(store.DefaultTenantID)
	ep, err := s.CreateEndpoint(ctx, store.CreateEndpointInput{TenantID: tenant, URL: "https://destination.example", IngestSecret: []byte("prior-ingest"), DeliverySecret: []byte("prior-delivery"), MaxAttempts: 8})
	if err != nil {
		t.Fatal(err)
	}
	event, err := s.InsertEvent(ctx, tenant, ep.ID, "prior", []byte(`{"kept":true}`), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO delivery_attempts(event_id,attempt_no,cycle_no,cycle_attempt_no,started_at,finished_at,outcome) VALUES($1,1,0,1,now(),now(),'success')`, event.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE events SET status='delivered',attempt_count=1,cycle_attempt_count=1,delivered_at=now(),cycle_finished_at=now() WHERE id=$1`, event.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO delivery_cycles(event_id,cycle_no,started_at,finished_at,final_status,attempt_count,max_attempts,first_attempt_no,last_attempt_no) SELECT id,0,cycle_started_at,cycle_finished_at,'delivered',1,cycle_max_attempts,1,1 FROM events WHERE id=$1`, event.ID); err != nil {
		t.Fatal(err)
	}
	seed, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = seed.Rollback(ctx) }()
	if _, err = seed.Exec(ctx, `SELECT set_config('eventrelay.worker_schema_version','4',true)`); err != nil {
		t.Fatal(err)
	}
	if _, err = seed.Exec(ctx, `UPDATE events SET replay_count=1,attempt_count=2,cycle_attempt_count=1,cycle_started_at=now(),cycle_finished_at=now() WHERE id=$1`, event.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = seed.Exec(ctx, `INSERT INTO delivery_attempts(event_id,attempt_no,cycle_no,cycle_attempt_no,started_at,finished_at,outcome) VALUES($1,2,1,1,now(),now(),'success')`, event.ID); err != nil {
		t.Fatal(err)
	}
	if err = seed.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	prior, err := s.EventDetailByID(ctx, tenant, event.ID)
	if err != nil {
		t.Fatal(err)
	}
	priorAttempts, _, err := s.ListAttempts(ctx, tenant, event.ID, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	priorCycles, _, err := s.ListCycles(ctx, tenant, event.ID, -1, 50)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Migrate(ctx, migrations.FS); err != nil {
		t.Fatal(err)
	}
	if err = s.Migrate(ctx, migrations.FS); err != nil {
		t.Fatal("repeated migration changed data", err)
	}
	if err = s.RequireCurrentSchema(ctx); err != nil {
		t.Fatal(err)
	}
	var events, attempts, cycles int
	if err = pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM events),(SELECT count(*) FROM delivery_attempts),(SELECT count(*) FROM delivery_cycles)`).Scan(&events, &attempts, &cycles); err != nil || events != 1 || attempts != 2 || cycles != 1 {
		t.Fatal("upgrade changed counts", events, attempts, cycles, err)
	}
	after, err := s.EventDetailByID(ctx, tenant, event.ID)
	if err != nil || !reflect.DeepEqual(prior, after) {
		t.Fatal("upgrade changed event identity or cycle state", err)
	}
	afterAttempts, _, err := s.ListAttempts(ctx, tenant, event.ID, 0, 50)
	if err != nil || !reflect.DeepEqual(priorAttempts, afterAttempts) {
		t.Fatal("upgrade changed persisted attempt history", err)
	}
	afterCycles, _, err := s.ListCycles(ctx, tenant, event.ID, -1, 50)
	if err != nil || !reflect.DeepEqual(priorCycles, afterCycles) {
		t.Fatal("upgrade changed prior cycle history", err)
	}
	var payload string
	if err = pool.QueryRow(ctx, `SELECT payload::text FROM events WHERE id=$1`, event.ID).Scan(&payload); err != nil || payload != `{"kept": true}` {
		t.Fatal("upgrade changed payload", err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO events(tenant_id,endpoint_id,event_type,payload) VALUES($1,$2,'old','{}')`, tenant, ep.ID); err == nil {
		t.Fatal("old API admission crossed M5 fence")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, `SELECT set_config('eventrelay.worker_schema_version','4',true)`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE events SET status='in_flight' WHERE id=$1`, event.ID); err == nil {
		t.Fatal("old worker crossed M5 fence")
	}
	_ = tx.Rollback(ctx)
	other := uuid.New()
	if _, err = pool.Exec(ctx, `INSERT INTO tenants(id,name) VALUES($1,'other')`, other); err != nil {
		t.Fatal(err)
	}
	if _, err = s.InsertEvent(ctx, other, ep.ID, "wrong", []byte(`{}`), ""); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal("cross-owner trusted insertion did not preserve its no-row rejection", err)
	}
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, `SELECT set_config('eventrelay.api_schema_version','5',true)`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO events(tenant_id,endpoint_id,event_type,payload) VALUES($1,$2,'wrong','{}')`, other, ep.ID); err == nil {
		t.Fatal("composite ownership was not enforced")
	}
	_ = tx.Rollback(ctx)
	if _, err = s.Replay(ctx, tenant, event.ID, 1); err != nil {
		t.Fatal(err)
	}
	lease, err := s.Claim(ctx, tenant, event.ID, "m5-upgraded", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Finish(ctx, lease, store.AttemptResult{Outcome: "success", Status: 204}, nil); err != nil {
		t.Fatal(err)
	}
}
