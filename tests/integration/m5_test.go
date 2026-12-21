package integration

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shellghostt/eventrelay/internal/api"
	"github.com/shellghostt/eventrelay/internal/config"
	"github.com/shellghostt/eventrelay/internal/delivery"
	"github.com/shellghostt/eventrelay/internal/ratelimit"
	"github.com/shellghostt/eventrelay/internal/retry"
	"github.com/shellghostt/eventrelay/internal/store"
	"github.com/shellghostt/eventrelay/internal/worker"
	"github.com/shellghostt/eventrelay/pkg/hmacsign"
	"github.com/shellghostt/eventrelay/tests/testutil"
)

const m5Root = "m5-synthetic-bootstrap-token"

func m5Router(t *testing.T, h *testutil.Harness) http.Handler {
	t.Helper()
	limiter, err := ratelimit.Open(h.RedisURL, h.Stream.Key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = limiter.Close() })
	return m5RouterWithLimiter(h, limiter)
}

func m5RouterWithLimiter(h *testutil.Harness, limiter ratelimit.Limiter) http.Handler {
	return api.NewRouter(api.Deps{Store: h.Store, Config: config.Config{AdminToken: m5Root}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Publisher: h.Stream, Limiter: limiter})
}

type m5ObservedLimiter struct {
	ratelimit.Limiter
	calls atomic.Int64
}

func (l *m5ObservedLimiter) Allow(ctx context.Context, tenant uuid.UUID, rate, burst int) (ratelimit.Decision, error) {
	l.calls.Add(1)
	return l.Limiter.Allow(ctx, tenant, rate, burst)
}

func m5Request(t *testing.T, router http.Handler, method, path, body, token string, headers map[string]string, want int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	if w.Code != want {
		var problem struct {
			Title string `json:"title"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &problem)
		t.Fatalf("%s %s: status=%d want=%d problem=%s", method, path, w.Code, want, problem.Title)
	}
	return w
}

type m5Identity struct {
	Tenant store.Tenant `json:"tenant"`
	Key    store.APIKey `json:"api_key"`
	Value  string       `json:"value"`
}

func m5Tenant(t *testing.T, router http.Handler, name string, rate, burst, concurrency int) m5Identity {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"name": name, "ingest_rate": rate, "ingest_burst": burst, "delivery_concurrency": concurrency})
	w := m5Request(t, router, "POST", "/v1/tenants", string(body), m5Root, nil, 201)
	var identity m5Identity
	if err := json.Unmarshal(w.Body.Bytes(), &identity); err != nil {
		t.Fatal(err)
	}
	if identity.Value == "" || identity.Tenant.ID == uuid.Nil {
		t.Fatal("tenant bootstrap did not create its credential")
	}
	return identity
}

func m5Endpoint(t *testing.T, router http.Handler, token, url string) (store.Endpoint, []byte, []byte) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"url": url})
	w := m5Request(t, router, "POST", "/v1/endpoints", string(body), token, nil, 201)
	var got struct {
		ID       uuid.UUID `json:"id"`
		Revision int32     `json:"revision"`
		Ingest   string    `json:"ingest_secret"`
		Delivery string    `json:"delivery_secret"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	ingest, err := base64.StdEncoding.DecodeString(got.Ingest)
	if err != nil {
		t.Fatal(err)
	}
	delivery, err := base64.StdEncoding.DecodeString(got.Delivery)
	if err != nil {
		t.Fatal(err)
	}
	return store.Endpoint{ID: got.ID, Revision: got.Revision}, ingest, delivery
}

func TestM5TenantBearerCookieRevocationAndEveryInspectionScope(t *testing.T) {
	h := testutil.New(t)
	router := m5Router(t, h)
	a := m5Tenant(t, router, "Tenant A", 500, 1000, 50)
	b := m5Tenant(t, router, "Tenant B", 500, 1000, 50)
	aEP, _, _ := m5Endpoint(t, router, a.Value, "https://destination.example/a")
	bEP, _, _ := m5Endpoint(t, router, b.Value, "https://destination.example/b")
	aEvent, err := h.Store.InsertEvent(t.Context(), a.Tenant.ID, aEP.ID, "a", []byte(`{"owned":"A"}`), "")
	if err != nil {
		t.Fatal(err)
	}
	bEvent, err := h.Store.InsertEvent(t.Context(), b.Tenant.ID, bEP.ID, "b", []byte(`{"owned":"B"}`), "")
	if err != nil {
		t.Fatal(err)
	}
	m4Finish(t, h, bEvent, "success", 204)
	paths := []string{"/v1/events/" + bEvent.ID.String(), "/v1/events/" + bEvent.ID.String() + "/attempts", "/v1/events/" + bEvent.ID.String() + "/cycles", "/v1/endpoints/" + bEP.ID.String(), "/v1/endpoints/" + bEP.ID.String() + "/stats"}
	for _, path := range paths {
		m5Request(t, router, "GET", path, "", a.Value, nil, 404)
	}
	m5Request(t, router, "POST", "/v1/events/"+bEvent.ID.String()+"/replay", `{"expected_replay_count":0}`, a.Value, nil, 404)
	m5Request(t, router, "PATCH", "/v1/endpoints/"+bEP.ID.String(), `{"expected_revision":1,"enabled":false}`, a.Value, nil, 404)
	m5Request(t, router, "POST", "/v1/endpoints/"+bEP.ID.String()+"/rotate-secrets", `{"expected_revision":1}`, a.Value, nil, 404)
	m5Request(t, router, "DELETE", "/v1/api-keys/"+b.Key.ID.String(), "", a.Value, nil, 404)
	m5Request(t, router, "GET", "/v1/tenants", "", a.Value, nil, 401)
	list := m5Request(t, router, "GET", "/v1/events?view=summary", "", a.Value, nil, 200)
	if !strings.Contains(list.Body.String(), aEvent.ID.String()) || strings.Contains(list.Body.String(), bEvent.ID.String()) {
		t.Fatal("event list crossed ownership")
	}
	endpoints := m5Request(t, router, "GET", "/v1/endpoints?limit=50", "", a.Value, nil, 200)
	if strings.Contains(endpoints.Body.String(), bEP.ID.String()) {
		t.Fatal("endpoint list crossed ownership")
	}
	if _, err = h.Store.InsertEvent(t.Context(), a.Tenant.ID, aEP.ID, "a", []byte(`{}`), ""); err != nil {
		t.Fatal(err)
	}
	page := m5Request(t, router, "GET", "/v1/events?view=summary&limit=1", "", a.Value, nil, 200)
	var paged struct {
		Next string `json:"next_cursor"`
	}
	if err = json.Unmarshal(page.Body.Bytes(), &paged); err != nil || paged.Next == "" {
		t.Fatal("missing bound cursor", err)
	}
	m5Request(t, router, "GET", "/v1/events?view=summary&limit=1&cursor="+paged.Next, "", b.Value, nil, 422)
	keys := m5Request(t, router, "GET", "/v1/api-keys", "", a.Value, nil, 200)
	if strings.Contains(keys.Body.String(), a.Value) || strings.Contains(keys.Body.String(), `"hash"`) || strings.Contains(keys.Body.String(), `"value"`) {
		t.Fatal("credential material leaked from list")
	}
	loginBody, _ := json.Marshal(map[string]string{"token": a.Value})
	login := m5Request(t, router, "POST", "/dashboard/api/login", string(loginBody), "", map[string]string{"Origin": "http://127.0.0.1"}, 200)
	var session struct {
		Nonce  string    `json:"csrf_nonce"`
		Tenant uuid.UUID `json:"tenant_id"`
	}
	if err = json.Unmarshal(login.Body.Bytes(), &session); err != nil || session.Tenant != a.Tenant.ID {
		t.Fatal("session did not bind its authenticated tenant", err)
	}
	if strings.Contains(login.Body.String(), a.Value) {
		t.Fatal("session stored its raw credential")
	}
	cookie := login.Result().Cookies()[0].String()
	cookies := map[string]string{"Cookie": cookie}
	for _, path := range paths {
		m5Request(t, router, "GET", strings.Replace(path, "/v1/", "/dashboard/api/", 1), "", "", cookies, 404)
	}
	mutations := map[string]string{"Cookie": cookie, "Origin": "http://127.0.0.1", "X-EventRelay-CSRF": session.Nonce}
	createdKey := m5Request(t, router, "POST", "/dashboard/api/api-keys", `{"label":"browser-created"}`, "", mutations, 201)
	var browserKey struct {
		Key   store.APIKey `json:"api_key"`
		Value string       `json:"value"`
	}
	if err = json.Unmarshal(createdKey.Body.Bytes(), &browserKey); err != nil || browserKey.Key.TenantID != a.Tenant.ID || browserKey.Value == "" {
		t.Fatal("cookie key creation did not retain tenant scope", err)
	}
	m5Request(t, router, "GET", "/v1/events", "", browserKey.Value, nil, 200)
	m5Request(t, router, "DELETE", "/dashboard/api/api-keys/"+browserKey.Key.ID.String(), "", "", cookies, 403)
	m5Request(t, router, "DELETE", "/dashboard/api/api-keys/"+browserKey.Key.ID.String(), "", "", mutations, 204)
	m5Request(t, router, "GET", "/v1/events", "", browserKey.Value, nil, 401)
	m5Request(t, router, "POST", "/dashboard/api/events/"+bEvent.ID.String()+"/replay", `{"expected_replay_count":0}`, "", mutations, 404)
	m5Request(t, router, "PATCH", "/dashboard/api/endpoints/"+bEP.ID.String(), `{"expected_revision":1,"enabled":false}`, "", mutations, 404)
	m5Request(t, router, "POST", "/dashboard/api/endpoints/"+bEP.ID.String()+"/rotate-secrets", `{"expected_revision":1}`, "", mutations, 404)
	m5Request(t, router, "DELETE", "/dashboard/api/api-keys/"+b.Key.ID.String(), "", "", mutations, 404)
	for _, listPath := range []string{"/dashboard/api/events", "/dashboard/api/endpoints", "/dashboard/api/api-keys"} {
		list := m5Request(t, router, "GET", listPath, "", "", cookies, 200)
		for _, foreign := range []string{bEvent.ID.String(), bEP.ID.String(), b.Key.ID.String(), b.Value} {
			if strings.Contains(list.Body.String(), foreign) {
				t.Fatal("cookie list crossed tenant ownership", listPath)
			}
		}
		if strings.Contains(list.Body.String(), browserKey.Value) {
			t.Fatal("the created key value appeared in a cookie list")
		}
	}
	m5Request(t, router, "GET", "/v1/tenants", "", "", cookies, 401)
	m5Request(t, router, "POST", "/v1/endpoints", `{"url":"https://destination.example","tenant_id":"`+b.Tenant.ID.String()+`"}`, a.Value, nil, 422)
	bLoginBody, _ := json.Marshal(map[string]string{"token": b.Value})
	bLogin := m5Request(t, router, "POST", "/dashboard/api/login", string(bLoginBody), "", map[string]string{"Origin": "http://127.0.0.1"}, 200)
	bCookies := map[string]string{"Cookie": bLogin.Result().Cookies()[0].String()}
	dashboardPage := m5Request(t, router, "GET", "/dashboard/api/events?limit=1", "", "", cookies, 200)
	if err = json.Unmarshal(dashboardPage.Body.Bytes(), &paged); err != nil || paged.Next == "" {
		t.Fatal("missing cookie cursor", err)
	}
	m5Request(t, router, "GET", "/dashboard/api/events?limit=1&cursor="+paged.Next, "", "", bCookies, 422)
	var used bool
	if err = h.SQL.QueryRow(t.Context(), `SELECT last_used_at IS NOT NULL FROM api_keys WHERE id=$1`, a.Key.ID).Scan(&used); err != nil || !used {
		t.Fatal("last-used evidence absent", err)
	}
	m5Request(t, router, "DELETE", "/v1/api-keys/"+a.Key.ID.String(), "", a.Value, nil, 204)
	m5Request(t, router, "GET", "/v1/events", "", a.Value, nil, 401)
	m5Request(t, router, "GET", "/dashboard/api/session", "", "", cookies, 401)
	patch, _ := json.Marshal(map[string]any{"expected_revision": b.Tenant.Revision, "enabled": false})
	m5Request(t, router, "PATCH", "/v1/tenants/"+b.Tenant.ID.String(), string(patch), m5Root, nil, 200)
	m5Request(t, router, "GET", "/v1/events", "", b.Value, nil, 401)
	m5Request(t, router, "GET", "/dashboard/api/session", "", "", bCookies, 401)
}

func TestM5ConcurrentIdempotencyBeforeQuotaConflictExpiryAndPublication(t *testing.T) {
	h := testutil.New(t)
	bucket, err := ratelimit.Open(h.RedisURL, h.Stream.Key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bucket.Close() })
	limiter := &m5ObservedLimiter{Limiter: bucket}
	routers := []http.Handler{m5RouterWithLimiter(h, limiter), m5RouterWithLimiter(h, limiter)}
	router := routers[0]
	owner := m5Tenant(t, router, "Receipts", 1, 1, 50)
	ep, secret, _ := m5Endpoint(t, router, owner.Value, "https://destination.example")
	const body = `{"unchanged":true}`
	path := "/v1/endpoints/" + ep.ID.String() + "/events"
	signature := hmacsign.Header(secret, time.Now().Unix(), []byte(body))
	var wg sync.WaitGroup
	results := make(chan *httptest.ResponseRecorder, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := httptest.NewRequest("POST", "http://127.0.0.1"+path, strings.NewReader(body))
			r.Header.Set(hmacsign.HeaderName, signature)
			r.Header.Set("Idempotency-Key", "one-receipt")
			w := httptest.NewRecorder()
			routers[i%len(routers)].ServeHTTP(w, r)
			results <- w
		}()
	}
	wg.Wait()
	close(results)
	var original uuid.UUID
	newCount := 0
	for w := range results {
		if w.Code == 202 {
			newCount++
		} else if w.Code != 200 {
			t.Fatalf("concurrent duplicate returned %d", w.Code)
		}
		var got struct {
			ID uuid.UUID `json:"event_id"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if original == uuid.Nil {
			original = got.ID
		} else if original != got.ID {
			t.Fatal("duplicate changed event identity")
		}
	}
	if newCount != 1 {
		t.Fatalf("new admissions=%d", newCount)
	}
	if limiter.calls.Load() != 1 {
		t.Fatal("duplicates consumed quota checks", limiter.calls.Load())
	}
	if length, err := h.Stream.Client.XLen(t.Context(), h.Stream.Key).Result(); err != nil || length != 1 {
		t.Fatal("duplicates were published", length, err)
	}
	var counts int
	if err := h.SQL.QueryRow(t.Context(), `SELECT count(*) FROM events WHERE tenant_id=$1`, owner.Tenant.ID).Scan(&counts); err != nil || counts != 1 {
		t.Fatal("duplicates persisted", err)
	}
	m5Request(t, router, "POST", path, body, "", map[string]string{hmacsign.HeaderName: "t=1,v1=bad", "Idempotency-Key": "fresh"}, 401)
	changed := `{"unchanged":false}`
	m5Request(t, router, "POST", path, changed, "", map[string]string{hmacsign.HeaderName: hmacsign.Header(secret, time.Now().Unix(), []byte(changed)), "Idempotency-Key": "one-receipt"}, 409)
	if limiter.calls.Load() != 1 {
		t.Fatal("invalid signature or conflicting reuse consumed quota")
	}
	// The concurrent database checks above can take longer than a refill interval
	// under -race or a slow disk. Seed only this fixture's empty bucket using
	// Redis time so the denial assertion does not depend on elapsed wall time.
	// A future timestamp exercises the bucket's no-negative-refill behavior;
	// dedicated bucket tests cover real contention and policy changes.
	if err := h.Stream.Client.Eval(t.Context(), `
		local clock=redis.call('TIME')
		local at=tonumber(clock[1])*1000000+tonumber(clock[2])+60000000
		redis.call('HSET',KEYS[1],'balance','0','at',string.format('%.0f',at))
		return redis.call('PEXPIRE',KEYS[1],60000)
	`, []string{h.Stream.Key + ":ratelimit:" + owner.Tenant.ID.String()}).Err(); err != nil {
		t.Fatal(err)
	}
	limited := m5Request(t, router, "POST", path, body, "", map[string]string{hmacsign.HeaderName: signature, "Idempotency-Key": "fresh"}, 429)
	if limited.Header().Get("Retry-After") == "" {
		t.Fatal("missing retry header")
	}
	if _, err := h.SQL.Exec(t.Context(), `UPDATE idempotency_receipts SET created_at=clock_timestamp()-interval '25 hours',expires_at=clock_timestamp()-interval '1 hour' WHERE tenant_id=$1`, owner.Tenant.ID); err != nil {
		t.Fatal(err)
	}
	patch, _ := json.Marshal(map[string]any{"expected_revision": 1, "ingest_rate": 500, "ingest_burst": 1000})
	m5Request(t, router, "PATCH", "/v1/tenants/"+owner.Tenant.ID.String(), string(patch), m5Root, nil, 200)
	next := m5Request(t, router, "POST", path, body, "", map[string]string{hmacsign.HeaderName: signature, "Idempotency-Key": "one-receipt"}, 202)
	var newer struct {
		ID uuid.UUID `json:"event_id"`
	}
	_ = json.Unmarshal(next.Body.Bytes(), &newer)
	if newer.ID == original {
		t.Fatal("expiry did not create a new admission")
	}
	if err := h.SQL.QueryRow(t.Context(), `SELECT count(*) FROM events WHERE tenant_id=$1`, owner.Tenant.ID).Scan(&counts); err != nil || counts != 2 {
		t.Fatal("expiry removed original event history", err)
	}
}

func TestM5TenantDeliveryCapacityAndAllTenantRecovery(t *testing.T) {
	h := testutil.New(t)
	router := m5Router(t, h)
	a := m5Tenant(t, router, "A", 500, 1000, 1)
	b := m5Tenant(t, router, "B", 500, 1000, 1)
	aEP, _, _ := m5Endpoint(t, router, a.Value, "https://destination.example/a")
	bEP, _, _ := m5Endpoint(t, router, b.Value, "https://destination.example/b")
	insert := func(tenant, ep uuid.UUID) store.Event {
		e, err := h.Store.InsertEvent(t.Context(), tenant, ep, "capacity", []byte(`{}`), "")
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	aOne := insert(a.Tenant.ID, aEP.ID)
	aTwo := insert(a.Tenant.ID, aEP.ID)
	bOne := insert(b.Tenant.ID, bEP.ID)
	first, err := h.Store.Claim(t.Context(), a.Tenant.ID, aOne.ID, "first", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.Store.Claim(t.Context(), a.Tenant.ID, aTwo.ID, "second", time.Minute); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("tenant cap was exceeded", err)
	}
	var blockedAttempts int
	if err := h.SQL.QueryRow(t.Context(), `SELECT count(*) FROM delivery_attempts WHERE event_id=$1`, aTwo.ID).Scan(&blockedAttempts); err != nil {
		t.Fatal(err)
	}
	if blockedAttempts != 0 {
		t.Fatal("blocked claim consumed an attempt")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = h.Store.Claim(ctx, a.Tenant.ID, aTwo.ID, "canceled", time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled claim did not fail before consuming capacity", err)
	}
	m5Request(t, router, "PATCH", "/v1/tenants/"+a.Tenant.ID.String(), `{"expected_revision":1,"enabled":false}`, m5Root, nil, 200)
	if _, err = h.Store.Claim(t.Context(), a.Tenant.ID, aTwo.ID, "disabled", time.Minute); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("a disabled tenant acquired a new lease", err)
	}
	other, err := h.Store.Claim(t.Context(), b.Tenant.ID, bOne.ID, "other", time.Minute)
	if err != nil {
		t.Fatal("other tenant lost its capacity", err)
	}
	if err = h.Store.Finish(t.Context(), first, store.AttemptResult{Outcome: "success", Status: 204}, nil); err != nil {
		t.Fatal(err)
	}
	m5Request(t, router, "PATCH", "/v1/tenants/"+a.Tenant.ID.String(), `{"expected_revision":2,"enabled":true}`, m5Root, nil, 200)
	next, err := h.Store.Claim(t.Context(), a.Tenant.ID, aTwo.ID, "after-finish", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.SQL.Exec(t.Context(), `UPDATE events SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, next.Event.ID); err != nil {
		t.Fatal(err)
	}
	if recovered, err := h.Store.RecoverExpiredAll(t.Context(), func(int) time.Time { return time.Now().Add(-time.Second) }); err != nil || recovered != 1 {
		t.Fatal("nondefault tenant expiry was not recovered", recovered, err)
	}
	if err = h.Store.Finish(t.Context(), next, store.AttemptResult{Outcome: "success", Status: 204}, nil); !errors.Is(err, store.ErrLeaseLost) {
		t.Fatal("expired owner committed", err)
	}
	aThree := insert(a.Tenant.ID, aEP.ID)
	released, err := h.Store.Claim(t.Context(), a.Tenant.ID, aThree.ID, "after-expiry", time.Minute)
	if err != nil {
		t.Fatal("expiry did not release the tenant slot", err)
	}
	if err = h.Store.Finish(t.Context(), released, store.AttemptResult{Outcome: "success", Status: 204}, nil); err != nil {
		t.Fatal(err)
	}
	if err = h.Store.Finish(t.Context(), other, store.AttemptResult{Outcome: "success", Status: 204}, nil); err != nil {
		t.Fatal(err)
	}
	w := worker.Worker{Store: h.Store, Stream: h.Stream, SweepInterval: time.Second}
	if err = w.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if length, err := h.Stream.Client.XLen(t.Context(), h.Stream.Key).Result(); err != nil || length == 0 {
		t.Fatal("nondefault pending tenant was not republished", err)
	}
}

func TestM5SecretRotationTwoDirectionsExpiryAndOld410(t *testing.T) {
	h := testutil.New(t)
	router := m5Router(t, h)
	received := make(chan string, 1)
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		received <- r.Header.Get(hmacsign.HeaderName) + "\n" + string(raw)
		w.WriteHeader(204)
	}))
	defer destination.Close()
	ep := h.Endpoint(t, destination.URL)
	before := h.Event(t, ep)
	oldLease, err := h.Store.Claim(t.Context(), ep.TenantID, before.ID, "before-rotation", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	rotation := m5Request(t, router, "POST", "/v1/endpoints/"+ep.ID.String()+"/rotate-secrets", `{"expected_revision":1,"grace_seconds":300}`, m5Root, nil, 200)
	var result struct {
		Revision int32  `json:"revision"`
		Ingest   string `json:"ingest_secret"`
		Delivery string `json:"delivery_secret"`
	}
	if err = json.Unmarshal(rotation.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	newIngest, _ := base64.StdEncoding.DecodeString(result.Ingest)
	newDelivery, _ := base64.StdEncoding.DecodeString(result.Delivery)
	if result.Revision != 2 || len(newIngest) != 32 || len(newDelivery) != 32 || bytes.Equal(newDelivery, ep.DeliverySecret) {
		t.Fatal("rotation did not replace both secrets")
	}
	if !bytes.Equal(oldLease.Endpoint.DeliverySecret, ep.DeliverySecret) || len(oldLease.Endpoint.DeliverySecretPrevious) != 0 || oldLease.Endpoint.Revision != 1 {
		t.Fatal("rotation changed an in-flight claim snapshot")
	}
	m5Request(t, router, "POST", "/v1/endpoints/"+ep.ID.String()+"/rotate-secrets", `{"expected_revision":1}`, m5Root, nil, 409)
	m5Request(t, router, "POST", "/v1/endpoints/"+ep.ID.String()+"/rotate-secrets", `{"expected_revision":2}`, m5Root, nil, 409)
	decision := func() (retry.Decision, error) {
		return retry.Default.Decide(retry.Input{Outcome: "non_retryable", StatusCode: 410, FailedAttempt: 1, MaxAttempts: 8, CompletedAt: time.Now()}, func() float64 { return 0.5 })
	}
	if err = h.Store.Finish(t.Context(), oldLease, store.AttemptResult{Outcome: "non_retryable", Status: 410}, decision); err != nil {
		t.Fatal(err)
	}
	current, err := h.Store.EndpointByID(t.Context(), ep.ID)
	if err != nil || !current.Enabled {
		t.Fatal("old 410 disabled rotated endpoint", err)
	}
	for _, secret := range [][]byte{ep.IngestSecret, newIngest} {
		body := `{"grace":true}`
		m5Request(t, router, "POST", "/v1/endpoints/"+ep.ID.String()+"/events", body, "", map[string]string{hmacsign.HeaderName: hmacsign.Header(secret, time.Now().Unix(), []byte(body))}, 202)
	}
	e := h.Event(t, ep)
	lease, err := h.Store.Claim(t.Context(), ep.TenantID, e.ID, "new-generation", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	client := delivery.New(time.Second, true)
	defer client.Close()
	outcome := client.Deliver(t.Context(), lease)
	if outcome.Status != 204 {
		t.Fatal("rotated delivery failed")
	}
	parts := strings.SplitN(<-received, "\n", 2)
	if err = hmacsign.Verify(newDelivery, parts[0], []byte(parts[1]), time.Now(), 0); err != nil {
		t.Fatal("new delivery key did not authenticate", err)
	}
	if err = hmacsign.Verify(ep.DeliverySecret, parts[0], []byte(parts[1]), time.Now(), 0); err != nil {
		t.Fatal("previous delivery key did not authenticate", err)
	}
	if strings.Count(parts[0], "v1=") != 2 {
		t.Fatal("wrong signature count")
	}
	if err = h.Store.Finish(t.Context(), lease, outcome, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = h.SQL.Exec(t.Context(), `UPDATE endpoints SET secrets_previous_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, ep.ID); err != nil {
		t.Fatal(err)
	}
	body := `{}`
	m5Request(t, router, "POST", "/v1/endpoints/"+ep.ID.String()+"/events", body, "", map[string]string{hmacsign.HeaderName: hmacsign.Header(ep.IngestSecret, time.Now().Unix(), []byte(body))}, 401)
	m5Request(t, router, "POST", "/v1/endpoints/"+ep.ID.String()+"/events", body, "", map[string]string{hmacsign.HeaderName: hmacsign.Header(newIngest, time.Now().Unix(), []byte(body))}, 202)
	afterExpiry := h.Event(t, ep)
	expiredLease, err := h.Store.Claim(t.Context(), ep.TenantID, afterExpiry.ID, "after-grace", time.Minute)
	if err != nil || len(expiredLease.Endpoint.DeliverySecretPrevious) != 0 {
		t.Fatal("an expired delivery generation remained active", err)
	}
	expiredOutcome := client.Deliver(t.Context(), expiredLease)
	if expiredOutcome.Status != 204 {
		t.Fatal("post-grace delivery failed before its signature could be observed")
	}
	expiredParts := strings.SplitN(<-received, "\n", 2)
	if expiredOutcome.Status != 204 || strings.Count(expiredParts[0], "v1=") != 1 || !bytes.Equal([]byte(expiredParts[1]), afterExpiry.Payload) {
		t.Fatal("post-grace delivery did not preserve the one-key wire contract")
	}
	if err = hmacsign.Verify(newDelivery, expiredParts[0], []byte(expiredParts[1]), time.Now(), 0); err != nil {
		t.Fatal("current key failed after grace", err)
	}
	if err = hmacsign.Verify(ep.DeliverySecret, expiredParts[0], []byte(expiredParts[1]), time.Now(), 0); err == nil {
		t.Fatal("expired key authenticated a post-grace delivery")
	}
	if err = h.Store.Finish(t.Context(), expiredLease, expiredOutcome, nil); err != nil {
		t.Fatal(err)
	}
	if err = h.Store.CleanupExpiredAdmission(t.Context(), 1000); err != nil {
		t.Fatal(err)
	}
	var erased bool
	if err = h.SQL.QueryRow(t.Context(), `SELECT ingest_secret_previous IS NULL AND delivery_secret_previous IS NULL FROM endpoints WHERE id=$1`, ep.ID).Scan(&erased); err != nil || !erased {
		t.Fatal("expired secret material remained", err)
	}
	detail := m5Request(t, router, "GET", "/v1/endpoints/"+ep.ID.String(), "", m5Root, nil, 200)
	if strings.Contains(detail.Body.String(), result.Ingest) || strings.Contains(detail.Body.String(), result.Delivery) || strings.Contains(detail.Body.String(), "secret") {
		t.Fatal("detail leaked signing secrets")
	}
	m5Request(t, router, "POST", "/v1/endpoints/"+ep.ID.String()+"/rotate-secrets", `{"expected_revision":2}`, m5Root, nil, 200)
	current, err = h.Store.EndpointByID(t.Context(), ep.ID)
	if err != nil || current.Revision != 3 || !bytes.Equal(current.DeliverySecretPrevious, newDelivery) || bytes.Equal(current.DeliverySecretPrevious, ep.DeliverySecret) {
		t.Fatal("rotation after expiry retained the wrong previous generation", err)
	}
}

func TestM5CompetingClaimsRespectOneTenantCapacity(t *testing.T) {
	h := testutil.New(t)
	router := m5Router(t, h)
	owner := m5Tenant(t, router, "Concurrent", 500, 1000, 2)
	ep, _, _ := m5Endpoint(t, router, owner.Value, "https://destination.example")
	secondStore, err := store.Open(t.Context(), h.DSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(secondStore.Close)
	stores := []*store.Store{h.Store, secondStore}
	var events []store.Event
	for i := 0; i < 16; i++ {
		e, err := h.Store.InsertEvent(t.Context(), owner.Tenant.ID, ep.ID, "compete", []byte(`{}`), "")
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, e)
	}
	var wg sync.WaitGroup
	claimed := make(chan store.Lease, 16)
	failures := make(chan error, 16)
	start := time.Now()
	for i, e := range events {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l, err := stores[i%len(stores)].Claim(t.Context(), owner.Tenant.ID, e.ID, "competing", time.Minute)
			if err == nil {
				claimed <- l
			} else if !errors.Is(err, store.ErrNotFound) {
				failures <- err
			}
		}()
	}
	wg.Wait()
	close(claimed)
	close(failures)
	for err := range failures {
		t.Fatal(err)
	}
	if len(claimed) != 2 {
		t.Fatalf("concurrent live leases=%d want=2", len(claimed))
	}
	t.Logf("competing_claims=16 independent_stores=2 admitted=2 denied=14 elapsed=%s", time.Since(start))
	var attempts int
	if err := h.SQL.QueryRow(t.Context(), `SELECT count(*) FROM delivery_attempts`).Scan(&attempts); err != nil || attempts != 2 {
		t.Fatal("denied claims consumed budget", attempts, err)
	}
	for l := range claimed {
		if err := h.Store.Finish(t.Context(), l, store.AttemptResult{Outcome: "success", Status: 204}, nil); err != nil {
			t.Fatal(err)
		}
	}
}

func TestM5SecretBearingDatabaseFailureDoesNotEnterResponsesOrLogs(t *testing.T) {
	h := testutil.New(t)
	var logged bytes.Buffer
	router := api.NewRouter(api.Deps{Store: h.Store, Config: config.Config{AdminToken: m5Root}, Log: slog.New(slog.NewTextHandler(&logged, nil))})
	if _, err := h.SQL.Exec(t.Context(), `CREATE FUNCTION fail_secret_fixture() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'fixture-private-material %',encode(NEW.ingest_secret,'hex'); END $$;CREATE TRIGGER fail_secret_fixture BEFORE INSERT ON endpoints FOR EACH ROW EXECUTE FUNCTION fail_secret_fixture()`); err != nil {
		t.Fatal(err)
	}
	w := m5Request(t, router, "POST", "/v1/endpoints", `{"url":"https://destination.example"}`, m5Root, nil, 500)
	if strings.Contains(w.Body.String(), "fixture-private-material") || strings.Contains(logged.String(), "fixture-private-material") {
		t.Fatal("secret-bearing database diagnostics leaked")
	}
}
