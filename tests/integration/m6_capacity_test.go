package integration

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shellghostt/eventrelay/internal/ratelimit"
	"github.com/shellghostt/eventrelay/internal/retry"
	"github.com/shellghostt/eventrelay/internal/store"
	"github.com/shellghostt/eventrelay/migrations"
	"github.com/shellghostt/eventrelay/pkg/hmacsign"
	"github.com/shellghostt/eventrelay/tests/testutil"
)

func m6CapacityLimits(t *testing.T, h *testutil.Harness, count, bytes int64) {
	t.Helper()
	if _, err := h.SQL.Exec(t.Context(), `UPDATE admission_capacity SET max_count=$1,max_bytes=$2 WHERE singleton`, count, bytes); err != nil {
		t.Fatal(err)
	}
}

func m6CapacityUsage(t *testing.T, h *testutil.Harness, wantCount int64) int64 {
	t.Helper()
	var count, bytes, actualCount, actualBytes int64
	err := h.SQL.QueryRow(t.Context(), `SELECT pending_count,pending_bytes,
		(SELECT count(*) FROM events WHERE status IN ('pending','in_flight')),
		(SELECT COALESCE(sum(admission_bytes),0) FROM events WHERE status IN ('pending','in_flight'))
		FROM admission_capacity WHERE singleton`).Scan(&count, &bytes, &actualCount, &actualBytes)
	if err != nil || count != wantCount || count != actualCount || bytes != actualBytes {
		t.Fatalf("capacity count=%d bytes=%d actual=(%d,%d) want=%d err=%v", count, bytes, actualCount, actualBytes, wantCount, err)
	}
	return bytes
}

func m6CapacityRequest(router http.Handler, ep store.Endpoint, body, key string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/v1/endpoints/"+ep.ID.String()+"/events", strings.NewReader(body))
	r.Header.Set(hmacsign.HeaderName, hmacsign.Header(ep.IngestSecret, time.Now().Unix(), []byte(body)))
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	return w
}

func TestM6CapacityHTTPDedupAndConflictBeforeDurableDenial(t *testing.T) {
	h := testutil.New(t)
	router := m5Router(t, h)
	ep := h.Endpoint(t, "https://capacity.example")
	m6CapacityLimits(t, h, 1, 1<<20)
	const body = `{"same":true}`
	for _, tc := range []struct {
		body string
		key  string
		code int
	}{
		{body, "original", 202}, {body, "fresh", 429}, {body, "original", 200}, {`{"same":false}`, "original", 409},
	} {
		w := m6CapacityRequest(router, ep, tc.body, tc.key)
		if w.Code != tc.code {
			t.Fatalf("key=%s code=%d want=%d body=%s", tc.key, w.Code, tc.code, w.Body)
		}
		if tc.code == 429 && (w.Header().Get("Retry-After") != "1" || !strings.Contains(w.Body.String(), "capacity-exceeded")) {
			t.Fatalf("capacity denial lacks contract: %s", w.Body)
		}
	}
	m6CapacityUsage(t, h, 1)
	if m6Count(t, h, "events") != 1 || m6Count(t, h, "idempotency_receipts") != 1 {
		t.Fatal("denied admission/duplicate committed extra state")
	}
}

func TestM6CapacityReplicaRacesDoNotExceedCount(t *testing.T) {
	h := testutil.New(t)
	second, err := store.Open(t.Context(), h.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	h2 := *h
	h2.Store = second
	routers := []http.Handler{m5Router(t, h), m5Router(t, &h2)}
	ep := h.Endpoint(t, "https://capacity.example")
	m6CapacityLimits(t, h, 7, 1<<20)
	var wg sync.WaitGroup
	results := make(chan *httptest.ResponseRecorder, 32)
	for i := range 32 {
		wg.Go(func() { results <- m6CapacityRequest(routers[i%2], ep, `{"replica":true}`, fmt.Sprintf("race-%d", i)) })
	}
	wg.Wait()
	close(results)
	accepted, rejected := 0, 0
	for w := range results {
		switch w.Code {
		case 202:
			accepted++
		case 429:
			rejected++
		default:
			t.Fatalf("replica returned %d: %s", w.Code, w.Body)
		}
	}
	if accepted != 7 || rejected != 25 {
		t.Fatalf("accepted=%d rejected=%d", accepted, rejected)
	}
	m6CapacityUsage(t, h, 7)
	if m6Count(t, h, "idempotency_receipts") != 7 {
		t.Fatal("capacity-denied receipts were committed")
	}
}

func TestM6CapacityByteBoundaryAndImmutableCharge(t *testing.T) {
	h := testutil.New(t)
	ep := h.Endpoint(t, "https://capacity.example")
	ctx := t.Context()
	const payload = `{"escaped":"\u0061","unicode":"é"}`
	const kind = "byte-boundary"
	var charged int64
	if err := h.SQL.QueryRow(ctx, `SELECT octet_length($1::jsonb::text)::bigint+octet_length($2::text)::bigint`, payload, kind).Scan(&charged); err != nil {
		t.Fatal(err)
	}
	m6CapacityLimits(t, h, 10, charged)
	e, _, err := h.Store.AcceptEvent(ctx, ep.TenantID, ep.ID, kind, []byte(payload), "", nil)
	if err != nil || m6CapacityUsage(t, h, 1) != charged {
		t.Fatalf("exact byte boundary err=%v", err)
	}
	if _, _, err = h.Store.AcceptEvent(ctx, ep.TenantID, ep.ID, "event", []byte(`{}`), "denied", nil); !errors.Is(err, store.ErrCapacityExceeded) {
		t.Fatalf("byte saturation err=%v", err)
	}
	if _, err = h.SQL.Exec(ctx, `UPDATE events SET admission_bytes=0 WHERE id=$1`, e.ID); err != nil || m6CapacityUsage(t, h, 1) != charged {
		t.Fatalf("forged reservation err=%v", err)
	}
	if _, err = h.SQL.Exec(ctx, `UPDATE events SET payload=jsonb_build_object('larger',repeat('x',1000)) WHERE id=$1`, e.ID); err == nil {
		t.Fatal("active payload update bypassed byte cap")
	}
	m6CapacityUsage(t, h, 1)
}

func TestM6CapacityReplayDenialRollsBackCycleAndHTTPContracts(t *testing.T) {
	h := testutil.New(t)
	ctx := t.Context()
	ep := h.Endpoint(t, "https://capacity.example")
	original := m6OldDelivered(t, h, ep, "")
	m6CapacityLimits(t, h, 1, 1<<20)
	active := h.Event(t, ep)
	router := m5Router(t, h)
	denied := m5Request(t, router, "POST", "/v1/events/"+original.ID.String()+"/replay", `{"expected_replay_count":0}`, m5Root, nil, 429)
	if denied.Header().Get("Retry-After") != "1" || !strings.Contains(denied.Body.String(), "capacity-exceeded") {
		t.Fatal("replay saturation contract missing")
	}
	if h.Status(t, original.ID) != store.StatusDelivered || m6Count(t, h, "delivery_cycles") != 0 {
		t.Fatal("capacity-denied replay changed terminal history")
	}
	m6CapacityUsage(t, h, 1)
	if _, err := h.SQL.Exec(ctx, `UPDATE events SET status='canceled' WHERE id=$1`, active.ID); err != nil {
		t.Fatal(err)
	}
	m6CapacityUsage(t, h, 0)
	m5Request(t, router, "POST", "/v1/events/"+original.ID.String()+"/replay", `{"expected_replay_count":0}`, m5Root, nil, 202)
	m6CapacityUsage(t, h, 1)
	if m6Count(t, h, "delivery_cycles") != 1 {
		t.Fatal("accepted replay did not archive exactly one cycle")
	}
}

func TestM6CapacityRetriesRecoveryAndStaleCompletionAccountOnce(t *testing.T) {
	h := testutil.New(t)
	ctx := t.Context()
	ep := h.Endpoint(t, "https://capacity.example")
	e := h.Event(t, ep)
	bytes := m6CapacityUsage(t, h, 1)
	lease, err := h.Store.Claim(ctx, ep.TenantID, e.ID, "first", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if m6CapacityUsage(t, h, 1) != bytes {
		t.Fatal("claim changed reservation")
	}
	if err = h.Store.Finish(ctx, lease, store.AttemptResult{Outcome: "retryable", Status: 503}, func() (retry.Decision, error) {
		return retry.Decision{NextAttempt: time.Now()}, nil
	}); err != nil {
		t.Fatal(err)
	}
	lease, err = h.Store.Claim(ctx, ep.TenantID, e.ID, "expired", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.SQL.Exec(ctx, `UPDATE events SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, e.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = h.Store.RecoverExpiredAll(ctx, func(int) time.Time { return time.Now() }); err != nil {
		t.Fatal(err)
	}
	if m6CapacityUsage(t, h, 1) != bytes {
		t.Fatal("retry/recovery changed reservation")
	}
	if err = h.Store.Finish(ctx, lease, store.AttemptResult{Outcome: "success", Status: 204}, nil); !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("stale completion err=%v", err)
	}
	lease, err = h.Store.Claim(ctx, ep.TenantID, e.ID, "terminal", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err = h.Store.Finish(ctx, lease, store.AttemptResult{Outcome: "non_retryable", Status: 400}, func() (retry.Decision, error) {
		return retry.Decision{Terminal: true, Reason: retry.ReasonNonRetryableResponse}, nil
	}); err != nil {
		t.Fatal(err)
	}
	m6CapacityUsage(t, h, 0)
	if err = h.Store.Finish(ctx, lease, store.AttemptResult{Outcome: "success", Status: 204}, nil); !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("duplicate completion err=%v", err)
	}
	if _, err = h.Store.Replay(ctx, ep.TenantID, e.ID, 0); err != nil {
		t.Fatal(err)
	}
	m6CapacityUsage(t, h, 1)
	if _, err = h.SQL.Exec(ctx, `DELETE FROM endpoints WHERE tenant_id=$1 AND id=$2`, ep.TenantID, ep.ID); err != nil {
		t.Fatal(err)
	}
	m6CapacityUsage(t, h, 0)
}

func TestM6CapacityRollbackConflictAndTenantCascade(t *testing.T) {
	h := testutil.New(t)
	ctx := t.Context()
	ep := h.Endpoint(t, "https://capacity.example")
	if _, err := h.Store.InsertEvent(ctx, ep.TenantID, ep.ID, "test", []byte(`{}`), "legacy-key"); err != nil {
		t.Fatal(err)
	}
	tx, err := h.SQL.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, `SELECT set_config('eventrelay.api_schema_version','5',true)`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO events(tenant_id,endpoint_id,event_type,payload,idempotency_key) VALUES($1,$2,'ignored','{}','legacy-key') ON CONFLICT DO NOTHING`, ep.TenantID, ep.ID); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	m6CapacityUsage(t, h, 1)
	tx, err = h.SQL.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, `SELECT set_config('eventrelay.api_schema_version','5',true)`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO events(tenant_id,endpoint_id,event_type,payload) VALUES($1,$2,'rolled-back','{}')`, ep.TenantID, ep.ID); err != nil {
		t.Fatal(err)
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	m6CapacityUsage(t, h, 1)
	var tenant uuid.UUID
	if err = h.SQL.QueryRow(ctx, `INSERT INTO tenants(name) VALUES('cascade') RETURNING id::text`).Scan(&tenant); err != nil {
		t.Fatal(err)
	}
	other, err := h.Store.CreateEndpoint(ctx, store.CreateEndpointInput{TenantID: tenant, URL: "https://other.example", IngestSecret: []byte("secret"), DeliverySecret: []byte("secret"), MaxAttempts: 8})
	if err != nil {
		t.Fatal(err)
	}
	h.Event(t, other)
	m6CapacityUsage(t, h, 2)
	if _, err = h.SQL.Exec(ctx, `DELETE FROM tenants WHERE id=$1`, tenant); err != nil {
		t.Fatal(err)
	}
	m6CapacityUsage(t, h, 1)
}

func TestM6CapacityMissingLedgerIsNotHealthySaturation(t *testing.T) {
	h := testutil.New(t)
	ep := h.Endpoint(t, "https://capacity.example")
	if _, err := h.SQL.Exec(t.Context(), `DELETE FROM admission_capacity`); err != nil {
		t.Fatal(err)
	}
	w := m6CapacityRequest(m5Router(t, h), ep, `{}`, "")
	if w.Code != 500 || w.Header().Get("Retry-After") != "" {
		t.Fatalf("missing ledger returned %d: %s", w.Code, w.Body)
	}
	if m6Count(t, h, "events") != 0 {
		t.Fatal("missing ledger accepted an uncharged event")
	}
}

func TestM6CapacityRemainsEnforcedWhenRedisLimiterFailsOpen(t *testing.T) {
	h := testutil.New(t)
	ep := h.Endpoint(t, "https://capacity.example")
	m6CapacityLimits(t, h, 1, 1<<20)
	limiter, err := ratelimit.Open("redis://127.0.0.1:1/0", h.Stream.Key)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = limiter.Close() }()
	router := m5RouterWithLimiter(h, limiter)
	for _, tc := range []struct {
		key  string
		code int
	}{{"original", 202}, {"fresh", 429}, {"original", 200}} {
		w := m6CapacityRequest(router, ep, `{}`, tc.key)
		if w.Code != tc.code {
			t.Fatalf("Redis-down admission=%d want=%d body=%s", w.Code, tc.code, w.Body)
		}
	}
	m6CapacityUsage(t, h, 1)
}

func TestM6Capacity410LocksEndpointBeforeCapacity(t *testing.T) {
	h := testutil.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	ep := h.Endpoint(t, "https://capacity.example")
	e := h.Event(t, ep)
	lease, err := h.Store.Claim(ctx, ep.TenantID, e.ID, "410-lock-order", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	app := "m6-410-" + uuid.NewString()
	finisher, err := store.Open(ctx, h.DSN+"&application_name="+app)
	if err != nil {
		t.Fatal(err)
	}
	defer finisher.Close()
	admission, err := h.SQL.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admission.Rollback(context.Background()) }()
	if _, err = admission.Exec(ctx, `SELECT id FROM endpoints WHERE id=$1 FOR SHARE`, ep.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- finisher.Finish(ctx, lease, store.AttemptResult{Outcome: "non_retryable", Status: 410}, func() (retry.Decision, error) {
			return retry.Decision{Terminal: true, Reason: retry.ReasonNonRetryableResponse}, nil
		})
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		var waiting bool
		if err = h.SQL.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE application_name=$1 AND wait_event_type='Lock')`, app).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("410 completion did not reach the endpoint lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// An admission holding the endpoint lock must still be able to acquire the
	// capacity row while 410 waits. The old capacity -> endpoint order deadlocks.
	if _, err = admission.Exec(ctx, `SELECT set_config('lock_timeout','100ms',true)`); err != nil {
		t.Fatal(err)
	}
	if _, err = admission.Exec(ctx, `UPDATE admission_capacity SET max_count=max_count WHERE singleton`); err != nil {
		t.Fatalf("410 held capacity while waiting for the endpoint: %v", err)
	}
	if err = admission.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	m6CapacityUsage(t, h, 0)
}

func m6CapacityPriorSchema(t *testing.T) (*store.Store, *pgxpool.Pool) {
	t.Helper()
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
	if err = s.Migrate(ctx, subsetMigrations(t, "0001_init.sql", "0002_dispatch.sql", "0003_m3_retry_policy.sql", "0004_m4_inspection_and_replay.sql", "0005_m5_tenancy_keys_limits.sql", "0006_m6_delivered_retention.sql")); err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return s, pool
}

func TestM6CapacityUpgradeBackfillsOnlyActiveRows(t *testing.T) {
	s, pool := m6CapacityPriorSchema(t)
	ctx := t.Context()
	ep, err := s.CreateEndpoint(ctx, store.CreateEndpointInput{TenantID: uuid.MustParse(store.DefaultTenantID), URL: "https://upgrade.example", IngestSecret: []byte("kept"), DeliverySecret: []byte("kept"), MaxAttempts: 8})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err = s.InsertEvent(ctx, ep.TenantID, ep.ID, "pending", []byte(`{"backfill":true}`), ""); err != nil {
			t.Fatal(err)
		}
	}
	terminal, err := s.InsertEvent(ctx, ep.TenantID, ep.ID, "done", []byte(`{}`), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE events SET status='delivered',delivered_at=now() WHERE id=$1`, terminal.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.RequireCurrentSchema(ctx); err == nil {
		t.Fatal("pre-capacity schema accepted")
	}
	for range 2 {
		if err = s.Migrate(ctx, migrations.FS); err != nil {
			t.Fatal(err)
		}
	}
	h := &testutil.Harness{Store: s, SQL: pool}
	m6CapacityUsage(t, h, 2)
	if err = s.RequireCurrentSchema(ctx); err != nil || m6Count(t, h, "events") != 3 {
		t.Fatalf("upgrade lost rows/schema err=%v", err)
	}
}

func TestM6CapacityOversizedUpgradeRollsBackAtomically(t *testing.T) {
	s, pool := m6CapacityPriorSchema(t)
	ctx := t.Context()
	ep, err := s.CreateEndpoint(ctx, store.CreateEndpointInput{TenantID: uuid.MustParse(store.DefaultTenantID), URL: "https://upgrade.example", IngestSecret: []byte("kept"), DeliverySecret: []byte("kept"), MaxAttempts: 8})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, `SELECT set_config('eventrelay.api_schema_version','5',true)`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO events(tenant_id,endpoint_id,event_type,payload) SELECT $1,$2,'overfull','{}' FROM generate_series(1,100001)`, ep.TenantID, ep.ID); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = s.Migrate(ctx, migrations.FS); err == nil {
		t.Fatal("overfull backlog silently raised capacity")
	}
	var ledgerExists, columnExists bool
	var version string
	if err = pool.QueryRow(ctx, `SELECT to_regclass('admission_capacity') IS NOT NULL,
		EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='events' AND column_name='admission_bytes'),
		(SELECT max(version) FROM schema_migrations)`).Scan(&ledgerExists, &columnExists, &version); err != nil || ledgerExists || columnExists || version != "0006_m6_delivered_retention.sql" {
		t.Fatalf("partial upgrade ledger=%t column=%t version=%s err=%v", ledgerExists, columnExists, version, err)
	}
}
