package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shellghostt/eventrelay/internal/ratelimit"
	"github.com/shellghostt/eventrelay/internal/store"
	"github.com/shellghostt/eventrelay/pkg/hmacsign"
	"github.com/shellghostt/eventrelay/tests/testutil"
)

func TestM5RedisTenantBucketsEnforceAtomicBurstAndPolicyChanges(t *testing.T) {
	h := testutil.New(t)
	buckets := make([]*ratelimit.Bucket, 2)
	for i := range buckets {
		bucket, err := ratelimit.Open(h.RedisURL, h.Stream.Key)
		if err != nil {
			t.Fatal(err)
		}
		buckets[i] = bucket
		t.Cleanup(func() { _ = bucket.Close() })
	}
	a, b := uuid.New(), uuid.New()
	var wg sync.WaitGroup
	type outcome struct {
		decision ratelimit.Decision
		err      error
	}
	results := make(chan outcome, 20)
	start := time.Now()
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d, err := buckets[i%2].Allow(t.Context(), a, 1, 4)
			results <- outcome{d, err}
		}()
	}
	wg.Wait()
	close(results)
	allowed := 0
	for result := range results {
		if result.err != nil || result.decision.Degraded {
			t.Fatalf("healthy Redis bucket: %+v err=%v", result.decision, result.err)
		}
		if result.decision.Allowed {
			allowed++
		} else if result.decision.RetryAfter <= 0 || result.decision.RetryAfter > time.Second {
			t.Fatal("a denial did not report a bounded positive wait")
		}
	}
	if allowed != 4 {
		t.Fatalf("competing bucket admissions=%d want=4 elapsed=%s", allowed, time.Since(start))
	}
	for i := 0; i < 4; i++ {
		d, err := buckets[i%2].Allow(t.Context(), b, 1, 4)
		if err != nil || !d.Allowed || d.Degraded {
			t.Fatal("another tenant lost its own burst", err)
		}
	}
	key := h.Stream.Key + ":ratelimit:" + a.String()
	// A policy reduction must clamp an existing larger balance, not reset it
	// on every request. Seeding only this isolated fixture avoids a refill wait.
	if err := h.Stream.Client.HSet(t.Context(), key, "balance", "100").Err(); err != nil {
		t.Fatal(err)
	}
	d, err := buckets[0].Allow(t.Context(), a, 1, 1)
	if err != nil || !d.Allowed || d.Degraded {
		t.Fatal("the clamped first token was not available", err)
	}
	d, err = buckets[1].Allow(t.Context(), a, 1, 1)
	if err != nil || d.Allowed || d.Degraded || d.RetryAfter <= 0 {
		t.Fatal("an ordinary request reset the clamped bucket", err)
	}
	ttl, err := h.Stream.Client.PTTL(t.Context(), key).Result()
	if err != nil || ttl <= 0 || ttl > 2*time.Second {
		t.Fatal("bucket state lifetime was not bounded", ttl, err)
	}
	t.Logf("contending_checks=20 accepted=4 denied=16 independent_tenant_accepted=4 elapsed=%s clamped_ttl=%s", time.Since(start), ttl)
}

func TestM5IdempotencyValidationScopeRawDigestAndAtomicRollback(t *testing.T) {
	h := testutil.New(t)
	bucket, err := ratelimit.Open(h.RedisURL, h.Stream.Key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bucket.Close() })
	limiter := &m5ObservedLimiter{Limiter: bucket}
	router := m5RouterWithLimiter(h, limiter)
	a := m5Tenant(t, router, "Scoped receipts A", 500, 1000, 50)
	b := m5Tenant(t, router, "Scoped receipts B", 500, 1000, 50)
	aOne, aSecret, _ := m5Endpoint(t, router, a.Value, "https://destination.example/a-one")
	aTwo, aOtherSecret, _ := m5Endpoint(t, router, a.Value, "https://destination.example/a-two")
	bOne, bSecret, _ := m5Endpoint(t, router, b.Value, "https://destination.example/b")
	path := "/v1/endpoints/" + aOne.ID.String() + "/events"
	const raw = `{"a":1}`
	for _, keys := range [][]string{{""}, {strings.Repeat("k", 129)}, {"one", "two"}, {"control\x01"}, {"non-ascii-\u00e9"}} {
		r := httptest.NewRequest("POST", "http://127.0.0.1"+path, strings.NewReader(raw))
		r.Header.Set(hmacsign.HeaderName, hmacsign.Header(aSecret, time.Now().Unix(), []byte(raw)))
		for _, key := range keys {
			r.Header.Add("Idempotency-Key", key)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != 400 {
			t.Fatalf("malformed idempotency header returned %d", w.Code)
		}
	}
	for _, invalid := range []string{`[]`, `null`, `{"broken":`, strings.Repeat("x", (256<<10)+1)} {
		want := 422
		if len(invalid) > 256<<10 {
			want = 413
		}
		m5Request(t, router, "POST", path, invalid, "", map[string]string{hmacsign.HeaderName: hmacsign.Header(aSecret, time.Now().Unix(), []byte(invalid)), "Idempotency-Key": "unused"}, want)
	}
	if limiter.calls.Load() != 0 {
		t.Fatal("invalid payloads or headers consumed quota")
	}
	post := func(endpoint uuid.UUID, secret []byte, body, key, eventType string, want int) uuid.UUID {
		t.Helper()
		headers := map[string]string{hmacsign.HeaderName: hmacsign.Header(secret, time.Now().Unix(), []byte(body)), "Idempotency-Key": key}
		if eventType != "" {
			headers["X-Event-Type"] = eventType
		}
		w := m5Request(t, router, "POST", "/v1/endpoints/"+endpoint.String()+"/events", body, b.Value, headers, want)
		var result struct {
			ID uuid.UUID `json:"event_id"`
		}
		if want == 200 || want == 202 {
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.ID == uuid.Nil {
				t.Fatal("admission did not return an event ID", err)
			}
		}
		return result.ID
	}
	key := "one printable key"
	original := post(aOne.ID, aSecret, raw, key, "", 202)
	if duplicate := post(aOne.ID, aSecret, raw, key, "event", 200); duplicate != original {
		t.Fatal("the effective default event type changed the receipt")
	}
	post(aOne.ID, aSecret, `{ "a": 1 }`, key, "", 409)
	post(aOne.ID, aSecret, raw, key, "different", 409)
	if limiter.calls.Load() != 1 {
		t.Fatal("duplicate/conflicting raw digests consumed quota")
	}
	if other := post(aTwo.ID, aOtherSecret, raw, key, "", 202); other == original {
		t.Fatal("another endpoint reused the first receipt")
	}
	if other := post(bOne.ID, bSecret, raw, key, "", 202); other == original {
		t.Fatal("another tenant reused the first receipt")
	}
	post(aOne.ID, aSecret, raw, "k", "", 202)
	post(aOne.ID, aSecret, raw, strings.Repeat("k", 128), "", 202)
	var hours float64
	if err := h.SQL.QueryRow(t.Context(), `SELECT extract(epoch FROM expires_at-created_at)/3600 FROM idempotency_receipts WHERE event_id=$1`, original).Scan(&hours); err != nil || hours != 24 {
		t.Fatal("receipt lifetime was not exactly 24 hours", hours, err)
	}
	if _, err := h.SQL.Exec(t.Context(), `CREATE FUNCTION fail_receipt_fixture() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'receipt-fixture-failure'; END $$; CREATE TRIGGER fail_receipt_fixture BEFORE INSERT ON idempotency_receipts FOR EACH ROW EXECUTE FUNCTION fail_receipt_fixture()`); err != nil {
		t.Fatal(err)
	}
	post(aOne.ID, aSecret, raw, "rollback", "", 500)
	var events, receipts, attempts int
	if err := h.SQL.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM events),(SELECT count(*) FROM idempotency_receipts),(SELECT count(*) FROM delivery_attempts)`).Scan(&events, &receipts, &attempts); err != nil || events != 5 || receipts != 5 || attempts != 0 {
		t.Fatalf("receipt failure left partial writes: events=%d receipts=%d attempts=%d err=%v", events, receipts, attempts, err)
	}
	if publications, err := h.Stream.Client.XLen(t.Context(), h.Stream.Key).Result(); err != nil || publications != 5 {
		t.Fatal("invalid/duplicate/failed admission published a notification", publications, err)
	}
	if limiter.calls.Load() != 6 {
		t.Fatal("quota checks did not match new requests including the rolled-back one")
	}
	if _, err := h.SQL.Exec(t.Context(), `UPDATE idempotency_receipts SET created_at=clock_timestamp()-interval '25 hours',expires_at=clock_timestamp()-interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	if err := h.Store.CleanupExpiredAdmission(t.Context(), 2); err != nil {
		t.Fatal(err)
	}
	if err := h.SQL.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM events),(SELECT count(*) FROM idempotency_receipts)`).Scan(&events, &receipts); err != nil || events != 5 || receipts != 3 {
		t.Fatal("bounded receipt cleanup changed event history or removed too many receipts", events, receipts, err)
	}
	t.Log("five scoped admissions; one duplicate; raw/type conflicts; 1/128-byte boundaries; invalid requests spend no token; receipt failure rolls back event and publication")
}

func TestM5ExpiredSigningMaterialCleanupIsBoundedAndPreservesRevisions(t *testing.T) {
	h := testutil.New(t)
	ids := make([]uuid.UUID, 0, 3)
	for i := 0; i < 3; i++ {
		ep := h.Endpoint(t, "https://destination.example")
		if _, err := h.Store.RotateSecrets(t.Context(), ep.TenantID, ep.ID, 1, 300*time.Second, []byte(strings.Repeat("i", 32)), []byte(strings.Repeat("d", 32))); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, ep.ID)
	}
	if _, err := h.SQL.Exec(t.Context(), `UPDATE endpoints SET secrets_previous_expires_at=clock_timestamp()-interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	if err := h.Store.CleanupExpiredAdmission(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	var active, revisions int
	if err := h.SQL.QueryRow(t.Context(), `SELECT count(*) FILTER (WHERE secrets_previous_expires_at IS NOT NULL),count(*) FILTER (WHERE revision=2) FROM endpoints`).Scan(&active, &revisions); err != nil || active != 2 || revisions != 3 {
		t.Fatal("signing-material cleanup exceeded its bound or rewrote revisions", active, revisions, err)
	}
	for _, id := range ids {
		ep, err := h.Store.EndpointByID(t.Context(), id)
		if err != nil || len(ep.IngestSecretPrevious) != 0 || len(ep.DeliverySecretPrevious) != 0 {
			t.Fatal("lookup kept expired signing material active", err)
		}
		e, err := h.Store.InsertEvent(t.Context(), ep.TenantID, id, "after-cleanup", []byte(`{}`), "")
		if err != nil || e.Status != store.StatusPending {
			t.Fatal("cleanup removed a usable endpoint", err)
		}
	}
}

func TestM5CancelledTenantAuthenticationReturnsUnavailable(t *testing.T) {
	h := testutil.New(t)
	router := m5Router(t, h)
	owner := m5Tenant(t, router, "Canceled auth", 500, 1000, 50)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/v1/api-keys", nil).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer "+owner.Value)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	if w.Code != 503 || w.Header().Get("Retry-After") != "1" {
		t.Fatalf("canceled authentication returned status=%d retry=%q", w.Code, w.Header().Get("Retry-After"))
	}
	if ctx.Err() == nil {
		t.Fatal("the real request deadline was not reached")
	}
}
