package integration

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/shellghostt/eventrelay/internal/store"
	"github.com/shellghostt/eventrelay/tests/testutil"
)

func TestM6OrderingAPIVisibilityDrainAndTenantIsolation(t *testing.T) {
	h := testutil.New(t)
	router := m5Router(t, h)
	a := m5Tenant(t, router, "ordered-owner", 500, 1000, 1)
	b := m5Tenant(t, router, "other-owner", 500, 1000, 1)
	created := m5Request(t, router, "POST", "/v1/endpoints", `{"url":"https://ordered.example","ordered":true}`, a.Value, nil, 201)
	var ep struct {
		ID       uuid.UUID `json:"id"`
		Ordered  bool      `json:"ordered"`
		Revision int32     `json:"revision"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &ep); err != nil || !ep.Ordered {
		t.Fatalf("ordered create=%s err=%v", created.Body, err)
	}
	path := "/v1/endpoints/" + ep.ID.String()
	page := m5Request(t, router, "GET", path, "", a.Value, nil, 200)
	if !strings.Contains(page.Body.String(), `"ordered":true`) {
		t.Fatal("owned inspection omitted ordering mode")
	}
	m5Request(t, router, "PATCH", path, `{"expected_revision":1,"ordered":false}`, b.Value, nil, 404)
	owned, err := h.Store.EndpointByID(t.Context(), ep.ID)
	if err != nil {
		t.Fatal(err)
	}
	e := h.Event(t, owned)
	busy := m5Request(t, router, "PATCH", path, `{"expected_revision":1,"ordered":false}`, a.Value, nil, 409)
	if !strings.Contains(busy.Body.String(), "ordering-active") {
		t.Fatalf("busy mode contract=%s", busy.Body)
	}
	m6OrderingFinish(t, h, owned, e.ID)
	older := e
	e = h.Event(t, owned)
	m6OrderingFinish(t, h, owned, e.ID)
	replayed := m5Request(t, router, "POST", "/v1/events/"+older.ID.String()+"/replay", `{"expected_replay_count":0}`, a.Value, nil, 409)
	if !strings.Contains(replayed.Body.String(), "ordered-replay-conflict") {
		t.Fatal("ordered replay error was not explicit")
	}
	m5Request(t, router, "POST", "/v1/events/"+e.ID.String()+"/replay", `{"expected_replay_count":0}`, b.Value, nil, 404)
	updated := m5Request(t, router, "PATCH", path, `{"expected_revision":1,"ordered":false}`, a.Value, nil, 200)
	if err = json.Unmarshal(updated.Body.Bytes(), &ep); err != nil || ep.Ordered || ep.Revision != 2 {
		t.Fatalf("drained patch=%s err=%v", updated.Body, err)
	}
	m5Request(t, router, "PATCH", path, `{"expected_revision":1,"ordered":true}`, a.Value, nil, 409)
	// The prior cycles still exist; mode changes do not cancel/rewrite history.
	if m6Count(t, h, "events") != 2 {
		t.Fatal("mode change altered event history")
	}
	var counter int64
	if err = h.SQL.QueryRow(t.Context(), `SELECT last_sequence FROM endpoints WHERE id=$1`, ep.ID).Scan(&counter); err != nil || counter != 2 {
		t.Fatal("mode change reset identity", err)
	}
	if _, err = h.Store.Replay(t.Context(), a.Tenant.ID, older.ID, 0); err != nil {
		t.Fatal("unordered replay was not restored", err)
	}
	current, err := h.Store.EndpointByID(t.Context(), ep.ID)
	if err != nil || current.Ordered || current.TenantID == uuid.MustParse(store.DefaultTenantID) {
		t.Fatal("tenant/mode isolation changed", err)
	}
}
