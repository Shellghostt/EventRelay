package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shellghostt/eventrelay/internal/retry"
	"github.com/shellghostt/eventrelay/internal/store"
	"github.com/shellghostt/eventrelay/migrations"
	"github.com/shellghostt/eventrelay/tests/testutil"
)

func m6OrderedEndpoint(t *testing.T, h *testutil.Harness, target string, attempts int16) store.Endpoint {
	t.Helper()
	ep, err := h.Store.CreateEndpoint(t.Context(), store.CreateEndpointInput{TenantID: uuid.MustParse(store.DefaultTenantID), URL: target, IngestSecret: []byte("ingest-secret"), DeliverySecret: []byte("delivery-secret"), MaxAttempts: attempts, Ordered: true})
	if err != nil || !ep.Ordered {
		t.Fatalf("create ordered endpoint err=%v ordered=%t", err, ep.Ordered)
	}
	return ep
}

func m6OrderingFinish(t *testing.T, h *testutil.Harness, ep store.Endpoint, id uuid.UUID) {
	t.Helper()
	lease, err := h.Store.Claim(t.Context(), ep.TenantID, id, "ordered-fixture", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err = h.Store.Finish(t.Context(), lease, store.AttemptResult{Outcome: "success", Status: 204}, nil); err != nil {
		t.Fatal(err)
	}
}

func m6OrderingCounter(t *testing.T, h *testutil.Harness, ep store.Endpoint) int64 {
	t.Helper()
	var counter int64
	if err := h.SQL.QueryRow(t.Context(), `SELECT last_sequence FROM endpoints WHERE id=$1`, ep.ID).Scan(&counter); err != nil {
		t.Fatal(err)
	}
	return counter
}

func TestM6OrderingReplicaAdmissionsAndClaimsIgnoreTimestampTies(t *testing.T) {
	h := testutil.New(t)
	ep := m6OrderedEndpoint(t, h, "https://ordered.example", 3)
	second, err := store.Open(t.Context(), h.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	stores := []*store.Store{h.Store, second}
	var wg sync.WaitGroup
	errorsCh := make(chan error, 16)
	for i := range 16 {
		wg.Go(func() {
			_, _, err := stores[i%2].AcceptEvent(t.Context(), ep.TenantID, ep.ID, "ordered", []byte(`{}`), fmt.Sprintf("ordered-%d", i), nil)
			errorsCh <- err
		})
	}
	wg.Wait()
	close(errorsCh)
	for err := range errorsCh {
		if err != nil {
			t.Fatal(err)
		}
	}
	if m6OrderingCounter(t, h, ep) != 16 {
		t.Fatal("concurrent admissions lost a sequence")
	}
	if _, err = h.SQL.Exec(t.Context(), `UPDATE events SET received_at='2020-01-01T00:00:00Z' WHERE endpoint_id=$1`, ep.ID); err != nil {
		t.Fatal(err)
	}
	rows, err := h.SQL.Query(t.Context(), `SELECT id::text,endpoint_sequence FROM events WHERE endpoint_id=$1 ORDER BY endpoint_sequence`, ep.ID)
	if err != nil {
		t.Fatal(err)
	}
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		var sequence int64
		if err = rows.Scan(&id, &sequence); err != nil || sequence != int64(len(ids)+1) {
			t.Fatalf("sequence=%d err=%v", sequence, err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	leases := make(chan store.Lease, 16)
	errorsCh = make(chan error, 16)
	for i := range ids {
		wg.Go(func() {
			lease, err := stores[i%2].Claim(t.Context(), ep.TenantID, ids[len(ids)-1-i], "replica", time.Minute)
			if err == nil {
				leases <- lease
			} else if !errors.Is(err, store.ErrNotFound) {
				errorsCh <- err
			}
		})
	}
	wg.Wait()
	close(leases)
	close(errorsCh)
	for err := range errorsCh {
		t.Fatal(err)
	}
	if len(leases) != 1 {
		t.Fatalf("ordered endpoint acquired %d leases", len(leases))
	}
	head := <-leases
	if head.Event.ID != ids[0] || !head.Endpoint.Ordered {
		t.Fatal("the sequenced head did not win")
	}
	if err = h.Store.Finish(t.Context(), head, store.AttemptResult{Outcome: "success", Status: 204}, nil); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids[1:] {
		m6OrderingFinish(t, h, ep, id)
	}
	m6CapacityUsage(t, h, 0)
	if m6Count(t, h, "delivery_attempts") != 16 {
		t.Fatal("blocked claims created attempts")
	}
}

func TestM6OrderingHeadBackoffRecoveryStaleFinishAnd410(t *testing.T) {
	h := testutil.New(t)
	ctx := t.Context()
	ep := m6OrderedEndpoint(t, h, "https://ordered.example", 2)
	events := []store.Event{h.Event(t, ep), h.Event(t, ep), h.Event(t, ep)}
	due, err := h.Store.DueAll(ctx, 256, time.Second)
	if err != nil || len(due) != 1 || due[0].EventID != events[0].ID {
		t.Fatalf("initial ordered due=%+v err=%v", due, err)
	}
	lease, err := h.Store.Claim(ctx, ep.TenantID, events[0].ID, "first", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.Store.Claim(ctx, ep.TenantID, events[1].ID, "too-early", time.Minute); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("second claimed during first: %v", err)
	}
	if err = h.Store.Finish(ctx, lease, store.AttemptResult{Outcome: "retryable", Status: 503}, func() (retry.Decision, error) { return retry.Decision{NextAttempt: time.Now().Add(time.Hour)}, nil }); err != nil {
		t.Fatal(err)
	}
	due, err = h.Store.DueAll(ctx, 256, time.Second)
	if err != nil || len(due) != 0 {
		t.Fatalf("backoff published a later event: %+v %v", due, err)
	}
	if _, err = h.Store.Claim(ctx, ep.TenantID, events[1].ID, "backoff", time.Minute); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("head backoff did not block later claim", err)
	}
	if _, err = h.SQL.Exec(ctx, `UPDATE events SET next_attempt_at=clock_timestamp()-interval '1 second' WHERE id=$1`, events[0].ID); err != nil {
		t.Fatal(err)
	}
	lease, err = h.Store.Claim(ctx, ep.TenantID, events[0].ID, "expired", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.SQL.Exec(ctx, `UPDATE events SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, events[0].ID); err != nil {
		t.Fatal(err)
	}
	if count, err := h.Store.RecoverExpiredAll(ctx, func(int) time.Time { return time.Now() }); err != nil || count != 1 || h.Status(t, events[0].ID) != store.StatusDeadLettered {
		t.Fatalf("expired head count=%d err=%v", count, err)
	}
	if err = h.Store.Finish(ctx, lease, store.AttemptResult{Outcome: "success", Status: 204}, nil); !errors.Is(err, store.ErrLeaseLost) {
		t.Fatal("stale finish changed ordered progression", err)
	}
	lease, err = h.Store.Claim(ctx, ep.TenantID, events[1].ID, "gone", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err = h.Store.Finish(ctx, lease, store.AttemptResult{Outcome: "non_retryable", Status: 410}, func() (retry.Decision, error) {
		return retry.Decision{Terminal: true, Reason: retry.ReasonNonRetryableResponse}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = h.Store.Claim(ctx, ep.TenantID, events[2].ID, "disabled", time.Minute); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("410 allowed later delivery on disabled endpoint", err)
	}
	enabled := true
	if _, err = h.Store.UpdateEndpoint(ctx, ep.TenantID, ep.ID, store.EndpointPatch{ExpectedRevision: 1, Enabled: &enabled}); err != nil {
		t.Fatal(err)
	}
	m6OrderingFinish(t, h, ep, events[2].ID)
	m6CapacityUsage(t, h, 0)
}

func TestM6OrderingTailReplayCapacityRollbackAndDeletedTail(t *testing.T) {
	h := testutil.New(t)
	ctx := t.Context()
	ep := m6OrderedEndpoint(t, h, "https://ordered.example", 3)
	a, tail := h.Event(t, ep), h.Event(t, ep)
	m6OrderingFinish(t, h, ep, a.ID)
	m6OrderingFinish(t, h, ep, tail.ID)
	if _, err := h.Store.Replay(ctx, ep.TenantID, a.ID, 0); !errors.Is(err, store.ErrOrderedReplay) {
		t.Fatal("older replay did not conflict", err)
	}
	other := h.Endpoint(t, "https://unordered.example")
	m6CapacityLimits(t, h, 1, 1<<20)
	active := h.Event(t, other)
	if _, err := h.Store.Replay(ctx, ep.TenantID, tail.ID, 0); !errors.Is(err, store.ErrCapacityExceeded) || m6Count(t, h, "delivery_cycles") != 0 {
		t.Fatal("denied tail replay modified history", err)
	}
	m6OrderingFinish(t, h, other, active.ID)
	if _, err := h.Store.Replay(ctx, ep.TenantID, tail.ID, 0); err != nil {
		t.Fatal(err)
	}
	m6OrderingFinish(t, h, ep, tail.ID)
	latest := h.Event(t, ep)
	if _, err := h.Store.Replay(ctx, ep.TenantID, tail.ID, 1); !errors.Is(err, store.ErrOrderedReplay) {
		t.Fatal("new admission did not advance replay tail", err)
	}
	m6OrderingFinish(t, h, ep, latest.ID)
	if _, err := h.SQL.Exec(ctx, `UPDATE events SET delivered_at=clock_timestamp()-interval '40 days' WHERE id=$1`, latest.ID); err != nil {
		t.Fatal(err)
	}
	if r, err := h.Store.PurgeDelivered(ctx, 30, 1000, false); err != nil || r.Deleted != 1 {
		t.Fatalf("retention=%+v err=%v", r, err)
	}
	if _, err := h.Store.Replay(ctx, ep.TenantID, tail.ID, 1); !errors.Is(err, store.ErrOrderedReplay) || m6OrderingCounter(t, h, ep) != 3 {
		t.Fatal("deleted tail made older history replayable", err)
	}
	ordered := false
	if _, err := h.Store.UpdateEndpoint(ctx, ep.TenantID, ep.ID, store.EndpointPatch{ExpectedRevision: 1, Ordered: &ordered}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Store.Replay(ctx, ep.TenantID, a.ID, 0); err != nil {
		t.Fatal("unordered replay compatibility was lost", err)
	}
}

func TestM6OrderingModeChangeWaitsForAdmissionAndRequiresDrain(t *testing.T) {
	h := testutil.New(t)
	ep := h.Endpoint(t, "https://mode.example")
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	admitted := make(chan error, 1)
	go func() {
		_, _, err := h.Store.AcceptEvent(ctx, ep.TenantID, ep.ID, "mode", []byte(`{}`), "", func(context.Context) error { close(entered); <-release; return nil })
		admitted <- err
	}()
	<-entered
	patched := make(chan error, 1)
	ordered := true
	go func() {
		_, err := h.Store.UpdateEndpoint(ctx, ep.TenantID, ep.ID, store.EndpointPatch{ExpectedRevision: 1, Ordered: &ordered})
		patched <- err
	}()
	once.Do(func() { close(release) })
	if err := <-admitted; err != nil {
		t.Fatal(err)
	}
	if err := <-patched; !errors.Is(err, store.ErrOrderingBusy) {
		t.Fatal("mode change crossed an accepted pending admission", err)
	}
	var eventID uuid.UUID
	if err := h.SQL.QueryRow(ctx, `SELECT id::text FROM events WHERE endpoint_id=$1`, ep.ID).Scan(&eventID); err != nil {
		t.Fatal(err)
	}
	m6OrderingFinish(t, h, ep, eventID)
	changed, err := h.Store.UpdateEndpoint(ctx, ep.TenantID, ep.ID, store.EndpointPatch{ExpectedRevision: 1, Ordered: &ordered})
	if err != nil || !changed.Ordered || changed.Revision != 2 {
		t.Fatalf("drained mode change=%+v err=%v", changed, err)
	}
	if _, err = h.Store.Replay(ctx, ep.TenantID, eventID, 0); !errors.Is(err, store.ErrOrderedReplay) {
		t.Fatal("activation invented sequence for legacy event", err)
	}
}

func TestM6OrderingDuplicatesRollbackIdentityAndExhaustion(t *testing.T) {
	h := testutil.New(t)
	ctx := t.Context()
	ep := m6OrderedEndpoint(t, h, "https://ordered.example", 3)
	e, _, err := h.Store.AcceptEvent(ctx, ep.TenantID, ep.ID, "event", []byte(`{}`), "original", nil)
	if err != nil {
		t.Fatal(err)
	}
	m6CapacityLimits(t, h, 1, 1<<20)
	if _, _, err = h.Store.AcceptEvent(ctx, ep.TenantID, ep.ID, "event", []byte(`{}`), "denied", nil); !errors.Is(err, store.ErrCapacityExceeded) {
		t.Fatal(err)
	}
	if duplicate, fresh, err := h.Store.AcceptEvent(ctx, ep.TenantID, ep.ID, "event", []byte(`{}`), "original", nil); err != nil || fresh || duplicate.ID != e.ID || m6OrderingCounter(t, h, ep) != 1 {
		t.Fatal("duplicate or rollback advanced sequence", err)
	}
	if _, err = h.SQL.Exec(ctx, `UPDATE events SET endpoint_sequence=2 WHERE id=$1`, e.ID); err == nil {
		t.Fatal("event sequence was mutable")
	}
	if _, err = h.SQL.Exec(ctx, `UPDATE endpoints SET last_sequence=0 WHERE id=$1`, ep.ID); err == nil {
		t.Fatal("counter could rewind")
	}
	m6OrderingFinish(t, h, ep, e.ID)
	if _, err = h.SQL.Exec(ctx, `UPDATE endpoints SET last_sequence=$2 WHERE id=$1`, ep.ID, int64(math.MaxInt64)); err != nil {
		t.Fatal(err)
	}
	if _, _, err = h.Store.AcceptEvent(ctx, ep.TenantID, ep.ID, "event", []byte(`{}`), "new", nil); !errors.Is(err, store.ErrSequenceExhausted) {
		t.Fatal("sequence wrapped or hid exhaustion", err)
	}
	response := m6CapacityRequest(m5Router(t, h), ep, `{}`, "new")
	if response.Code != 409 {
		t.Fatalf("HTTP exhaustion=%d %s", response.Code, response.Body)
	}
	m6CapacityUsage(t, h, 0)
}

func TestM6OrderingOldRuntimeAndDirectYoungerClaimAreFenced(t *testing.T) {
	h := testutil.New(t)
	ctx := t.Context()
	ep := m6OrderedEndpoint(t, h, "https://ordered.example", 3)
	head, later := h.Event(t, ep), h.Event(t, ep)
	for _, tc := range []struct{ marker, query, code string }{
		{"SELECT set_config('eventrelay.api_schema_version','5',true)", `INSERT INTO events(tenant_id,endpoint_id,event_type,payload) VALUES($1,$2,'old','{}')`, "55000"},
		{"SELECT set_config('eventrelay.worker_schema_version','5',true)", `UPDATE events SET status='in_flight',attempt_count=1,cycle_attempt_count=1 WHERE tenant_id=$1 AND endpoint_id=$2`, "55000"},
		{"SELECT set_config('eventrelay.worker_schema_version','5',true),set_config('eventrelay.ordering_schema_version','9',true)", `UPDATE events SET status='in_flight',attempt_count=1,cycle_attempt_count=1 WHERE tenant_id=$1 AND endpoint_id=$2 AND endpoint_sequence=2`, "P6005"},
	} {
		tx, err := h.SQL.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, tc.marker); err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(ctx, tc.query, ep.TenantID, ep.ID)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != tc.code {
			t.Fatalf("old/direct runtime err=%v want=%s", err, tc.code)
		}
		_ = tx.Rollback(ctx)
	}
	if h.Status(t, head.ID) != store.StatusPending || h.Status(t, later.ID) != store.StatusPending || m6OrderingCounter(t, h, ep) != 2 {
		t.Fatal("fenced operations changed ordered state")
	}
}

func TestM6OrderingRecoveryLocksAllEndpointsBeforeCapacity(t *testing.T) {
	h := testutil.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	eps := []store.Endpoint{m6OrderedEndpoint(t, h, "https://a.example", 1), m6OrderedEndpoint(t, h, "https://b.example", 1)}
	sort.Slice(eps, func(i, j int) bool { return eps[i].ID.String() < eps[j].ID.String() })
	for _, ep := range eps {
		e := h.Event(t, ep)
		if _, err := h.Store.Claim(ctx, ep.TenantID, e.ID, "expired", time.Minute); err != nil {
			t.Fatal(err)
		}
		if _, err := h.SQL.Exec(ctx, `UPDATE events SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, e.ID); err != nil {
			t.Fatal(err)
		}
	}
	blocker, err := h.SQL.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(context.Background()) }()
	if _, err = blocker.Exec(ctx, `SELECT id FROM endpoints WHERE id=$1 FOR UPDATE`, eps[1].ID); err != nil {
		t.Fatal(err)
	}
	app := "m6-recovery-" + uuid.NewString()
	recoverer, err := store.Open(ctx, h.DSN+"&application_name="+app)
	if err != nil {
		t.Fatal(err)
	}
	defer recoverer.Close()
	done := make(chan error, 1)
	go func() {
		_, err := recoverer.RecoverExpiredAll(ctx, func(int) time.Time { return time.Now() })
		done <- err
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
			t.Fatal("recovery did not reach endpoint locks")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err = blocker.Exec(ctx, `SELECT set_config('lock_timeout','100ms',true)`); err != nil {
		t.Fatal(err)
	}
	if _, err = blocker.Exec(ctx, `UPDATE admission_capacity SET max_count=max_count`); err != nil {
		t.Fatal("recovery held capacity before all endpoint locks", err)
	}
	if err = blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	m6CapacityUsage(t, h, 0)
}

func TestM6OrderingRealWorkersRespectHeadAndReportLatencyCost(t *testing.T) {
	for _, ordered := range []bool{false, true} {
		t.Run(fmt.Sprint(ordered), func(t *testing.T) {
			h := testutil.New(t)
			var mu sync.Mutex
			var seen []int
			var active, peak atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					N int `json:"n"`
				}
				if json.NewDecoder(r.Body).Decode(&body) != nil {
					w.WriteHeader(400)
					return
				}
				now := active.Add(1)
				for old := peak.Load(); now > old && !peak.CompareAndSwap(old, now); old = peak.Load() {
				}
				mu.Lock()
				seen = append(seen, body.N)
				mu.Unlock()
				time.Sleep(20 * time.Millisecond)
				active.Add(-1)
				w.WriteHeader(204)
			}))
			defer target.Close()
			var ep store.Endpoint
			if ordered {
				ep = m6OrderedEndpoint(t, h, target.URL, 3)
			} else {
				ep = h.Endpoint(t, target.URL)
			}
			for i := range 8 {
				if _, err := h.Store.InsertEvent(t.Context(), ep.TenantID, ep.ID, "ordered-load", []byte(fmt.Sprintf(`{"n":%d}`, i)), ""); err != nil {
					t.Fatal(err)
				}
			}
			start := time.Now()
			h.Start(t, 4)
			deadline := time.Now().Add(8 * time.Second)
			for {
				var count int
				if err := h.SQL.QueryRow(t.Context(), `SELECT count(*) FROM events WHERE status='delivered'`).Scan(&count); err != nil {
					t.Fatal(err)
				}
				if count == 8 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("workers did not deliver bounded fixture")
				}
				time.Sleep(10 * time.Millisecond)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(seen) != 8 || (ordered && peak.Load() != 1) {
				t.Fatalf("ordered=%t peak=%d observations=%v", ordered, peak.Load(), seen)
			}
			if ordered {
				for i, n := range seen {
					if n != i {
						t.Fatalf("HTTP sequence=%v", seen)
					}
				}
			}
			t.Logf("ordered=%t deliveries=8 attempts=%d receiver_delay=20ms elapsed=%s peak_receiver_requests=%d", ordered, m6Count(t, h, "delivery_attempts"), time.Since(start), peak.Load())
		})
	}
}

func TestM6OrderingLegacyFlagAbortsMigrationWithoutInventingHistory(t *testing.T) {
	ctx := t.Context()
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
	if err = s.Migrate(ctx, subsetMigrations(t, "0001_init.sql", "0002_dispatch.sql", "0003_m3_retry_policy.sql", "0004_m4_inspection_and_replay.sql", "0005_m5_tenancy_keys_limits.sql", "0006_m6_delivered_retention.sql", "0007_m6_admission_capacity.sql", "0008_m6_trace_correlation.sql")); err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ep, err := s.CreateEndpoint(ctx, store.CreateEndpointInput{TenantID: uuid.MustParse(store.DefaultTenantID), URL: "https://legacy.example", IngestSecret: []byte("kept"), DeliverySecret: []byte("kept"), MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	e, err := s.InsertEvent(ctx, ep.TenantID, ep.ID, "legacy", []byte(`{}`), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE endpoints SET ordered=true WHERE id=$1`, ep.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.Migrate(ctx, migrations.FS); err == nil {
		t.Fatal("migration accepted an unimplemented legacy ordered flag")
	}
	var version string
	if err = pool.QueryRow(ctx, `SELECT max(version) FROM schema_migrations`).Scan(&version); err != nil || version != "0008_m6_trace_correlation.sql" {
		t.Fatal("failed migration advanced schema", err)
	}
	if _, err = pool.Exec(ctx, `UPDATE endpoints SET ordered=false WHERE id=$1`, ep.ID); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = s.Migrate(ctx, migrations.FS); err != nil {
			t.Fatal(err)
		}
	}
	var sequence *int64
	if err = pool.QueryRow(ctx, `SELECT endpoint_sequence FROM events WHERE id=$1`, e.ID).Scan(&sequence); err != nil || sequence != nil {
		t.Fatal("migration invented sequence", err)
	}
	if err = s.RequireCurrentSchema(ctx); err != nil {
		t.Fatal(err)
	}
}
