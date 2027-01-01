package integration

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shellghostt/eventrelay/internal/store"
	"github.com/shellghostt/eventrelay/tests/testutil"
)

func TestM6OrderingLostResponseRetriesHeadWithoutExactlyOnceClaim(t *testing.T) {
	h := testutil.New(t)
	var mu sync.Mutex
	var seen []int
	var calls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			N int `json:"n"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		seen = append(seen, body.N)
		mu.Unlock()
		if calls.Add(1) == 1 {
			panic(http.ErrAbortHandler)
		} // Side effect happened, response was lost.
		w.WriteHeader(204)
	}))
	defer target.Close()
	ep := m6OrderedEndpoint(t, h, target.URL, 3)
	for _, body := range []string{`{"n":0}`, `{"n":1}`} {
		if _, err := h.Store.InsertEvent(t.Context(), ep.TenantID, ep.ID, "lost-response", []byte(body), ""); err != nil {
			t.Fatal(err)
		}
	}
	h.Start(t, 4)
	deadline := time.Now().Add(8 * time.Second)
	for {
		var count int
		if err := h.SQL.QueryRow(t.Context(), `SELECT count(*) FROM events WHERE status='delivered'`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("lost response prevented recovery")
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 3 || seen[0] != 0 || seen[1] != 0 || seen[2] != 1 || m6Count(t, h, "delivery_attempts") != 3 {
		t.Fatalf("observed effects=%v", seen)
	}
}

func TestM6OrderingExpiredRetryBudgetKeepsHeadAndCharge(t *testing.T) {
	h := testutil.New(t)
	ctx := t.Context()
	ep := m6OrderedEndpoint(t, h, "https://retry.example", 3)
	head, next := h.Event(t, ep), h.Event(t, ep)
	lease, err := h.Store.Claim(ctx, ep.TenantID, head.ID, "lost-worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.SQL.Exec(ctx, `UPDATE events SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, head.ID); err != nil {
		t.Fatal(err)
	}
	if count, err := h.Store.RecoverExpiredAll(ctx, func(int) time.Time { return time.Now().Add(time.Hour) }); err != nil || count != 1 {
		t.Fatalf("recovery=%d err=%v", count, err)
	}
	m6CapacityUsage(t, h, 2)
	if _, err = h.Store.Claim(ctx, ep.TenantID, next.ID, "too-early", time.Minute); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("expiry released unfinished head", err)
	}
	if err = h.Store.Finish(ctx, lease, store.AttemptResult{Outcome: "success", Status: 204}, nil); !errors.Is(err, store.ErrLeaseLost) {
		t.Fatal(err)
	}
	if _, err = h.SQL.Exec(ctx, `UPDATE events SET next_attempt_at=clock_timestamp()-interval '1 second' WHERE id=$1`, head.ID); err != nil {
		t.Fatal(err)
	}
	m6OrderingFinish(t, h, ep, head.ID)
	m6OrderingFinish(t, h, ep, next.ID)
	m6CapacityUsage(t, h, 0)
}

func TestM6OrderingTenantQuotaDoesNotBecomeGlobalOrder(t *testing.T) {
	h := testutil.New(t)
	router := m5Router(t, h)
	a, b := m5Tenant(t, router, "ordered-A", 500, 1000, 1), m5Tenant(t, router, "ordered-B", 500, 1000, 1)
	epA, _, _ := m5Endpoint(t, router, a.Value, "https://a.example")
	epA2, _, _ := m5Endpoint(t, router, a.Value, "https://a2.example")
	epB, _, _ := m5Endpoint(t, router, b.Value, "https://b.example")
	epA.TenantID, epA2.TenantID, epB.TenantID = a.Tenant.ID, a.Tenant.ID, b.Tenant.ID
	ordered := true
	for _, ep := range []store.Endpoint{epA, epA2, epB} {
		if _, err := h.Store.UpdateEndpoint(t.Context(), ep.TenantID, ep.ID, store.EndpointPatch{ExpectedRevision: 1, Ordered: &ordered}); err != nil {
			t.Fatal(err)
		}
	}
	first, otherA, otherB := h.Event(t, epA), h.Event(t, epA2), h.Event(t, epB)
	leaseA, err := h.Store.Claim(t.Context(), epA.TenantID, first.ID, "a", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.Store.Claim(t.Context(), epA2.TenantID, otherA.ID, "a2", time.Minute); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("tenant quota was bypassed", err)
	}
	leaseB, err := h.Store.Claim(t.Context(), epB.TenantID, otherB.ID, "b", time.Minute)
	if err != nil {
		t.Fatal("one tenant blocked another", err)
	}
	for _, lease := range []store.Lease{leaseA, leaseB} {
		if err = h.Store.Finish(t.Context(), lease, store.AttemptResult{Outcome: "success", Status: 204}, nil); err != nil {
			t.Fatal(err)
		}
	}
	m6OrderingFinish(t, h, epA2, otherA.ID)
}
