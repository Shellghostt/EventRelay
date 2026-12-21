package integration

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	dto "github.com/prometheus/client_model/go"
	"github.com/shellghostt/eventrelay/internal/observability"
	"github.com/shellghostt/eventrelay/internal/store"
	"github.com/shellghostt/eventrelay/internal/stream"
	"github.com/shellghostt/eventrelay/pkg/hmacsign"
	"github.com/shellghostt/eventrelay/tests/testutil"
)

func m5DegradedCount(t *testing.T) float64 {
	t.Helper()
	var metric dto.Metric
	if err := observability.RateLimitDegraded.Write(&metric); err != nil {
		t.Fatal(err)
	}
	if len(metric.Label) != 0 {
		t.Fatal("degraded metric must not expose tenant or credential labels")
	}
	return metric.GetCounter().GetValue()
}

// Like the M4 fixture, this opt-in case operates only on the explicitly selected
// disposable Redis container and restores it even when an assertion fails.
func TestM5AdmissionAndTenantDeliveryAcrossRedisContainerRestart(t *testing.T) {
	id := os.Getenv("EVENTRELAY_TEST_REDIS_CONTAINER")
	if id == "" {
		t.Skip("set EVENTRELAY_TEST_REDIS_CONTAINER to a disposable Redis container's full ID")
	}
	if _, err := hex.DecodeString(id); err != nil || len(id) != 64 {
		t.Fatal("the restart fixture requires a full hexadecimal container ID")
	}
	if os.Getenv("EVENTRELAY_TEST_DATABASE_URL") == "" || os.Getenv("EVENTRELAY_TEST_REDIS_URL") == "" {
		t.Fatal("the restart fixture requires both disposable service URLs")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Fatal("the restart fixture requires the Docker CLI")
	}
	before := m4InspectRedisContainer(t, id)
	// A preceding M4 restart can rebind a randomly published CI port. Resolve
	// only mappings on this explicitly selected container, then verify them.
	redisURL := m4RedisURLAfterRestart(t, before, os.Getenv("EVENTRELAY_TEST_REDIS_URL"))
	m4CheckRedisContainer(t, before, id, redisURL)
	t.Setenv("EVENTRELAY_TEST_REDIS_URL", redisURL)
	h := testutil.New(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if output, err := exec.CommandContext(ctx, "docker", "start", id).CombinedOutput(); err != nil {
			t.Errorf("restore disposable Redis container: %v: %s", err, output)
		}
	})
	var calls atomic.Int32
	type observedDelivery struct {
		id        string
		body      []byte
		signature string
	}
	deliveries := make(chan observedDelivery, 2)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1024))
		if err != nil {
			w.WriteHeader(400)
			return
		}
		calls.Add(1)
		select {
		case deliveries <- observedDelivery{r.Header.Get("X-EventRelay-Event-Id"), body, r.Header.Get(hmacsign.HeaderName)}:
		default:
		}
		w.WriteHeader(204)
	}))
	defer target.Close()
	router := m5Router(t, h)
	owner := m5Tenant(t, router, "Restart tenant", 1, 1, 1)
	ep, ingestSecret, deliverySecret := m5Endpoint(t, router, owner.Value, target.URL)
	path := "/v1/endpoints/" + ep.ID.String() + "/events"
	const body = `{"durable":true}`
	signature := hmacsign.Header(ingestSecret, time.Now().Unix(), []byte(body))
	m4RedisDocker(t, id, "stop", "--timeout", "1")
	if m4InspectRedisContainer(t, id).State.Running {
		t.Fatal("Redis did not stop")
	}
	degradedBefore := m5DegradedCount(t)
	ids := make([]uuid.UUID, 0, 2)
	start := time.Now()
	for _, key := range []string{"outage-one", "outage-two"} {
		w := m5Request(t, router, "POST", path, body, "", map[string]string{hmacsign.HeaderName: signature, "Idempotency-Key": key}, 202)
		var accepted struct {
			ID uuid.UUID `json:"event_id"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &accepted); err != nil || accepted.ID == uuid.Nil {
			t.Fatal("outage admission did not return a durable event", err)
		}
		ids = append(ids, accepted.ID)
	}
	outageElapsed := time.Since(start)
	m5Request(t, router, "POST", path, body, "", map[string]string{hmacsign.HeaderName: signature, "Idempotency-Key": "outage-one"}, 200)
	if delta := m5DegradedCount(t) - degradedBefore; delta != 2 || outageElapsed > 2*time.Second {
		t.Fatalf("bounded outage admission: degraded_delta=%v elapsed=%s", delta, outageElapsed)
	}
	var events, receipts, attempts int
	if err := h.SQL.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM events),(SELECT count(*) FROM idempotency_receipts),(SELECT count(*) FROM delivery_attempts)`).Scan(&events, &receipts, &attempts); err != nil || events != 2 || receipts != 2 || attempts != 0 || calls.Load() != 0 {
		t.Fatalf("outage durable state: events=%d receipts=%d attempts=%d calls=%d err=%v", events, receipts, attempts, calls.Load(), err)
	}
	m4RedisDocker(t, id, "start")
	after := m4InspectRedisContainer(t, id)
	if !after.State.Running || after.State.StartedAt == before.State.StartedAt {
		t.Fatal("Redis did not acquire a new start time")
	}
	restoredURL := m4RedisURLAfterRestart(t, after, h.RedisURL)
	m4CheckRedisContainer(t, after, id, restoredURL)
	if restoredURL != h.RedisURL {
		if err := h.Stream.Close(); err != nil {
			t.Fatal(err)
		}
		restored, err := stream.Open(restoredURL)
		if err != nil {
			t.Fatal(err)
		}
		restored.Key = h.Stream.Key
		h.Stream, h.RedisURL = restored, restoredURL
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = restored.Client.Del(ctx, restored.Key).Err()
			_ = restored.Close()
		})
	}
	m4WaitForRedis(t, h)
	if err := h.Stream.Client.Del(t.Context(), h.Stream.Key).Err(); err != nil {
		t.Fatal(err)
	}
	recoveryStart := time.Now()
	h.Start(t, 2)
	seen := make(map[string]bool)
	for _, id := range ids {
		h.Wait(t, id, store.StatusDelivered, 5*time.Second)
		detail, err := h.Store.EventDetailByID(t.Context(), owner.Tenant.ID, id)
		if err != nil || detail.AttemptCount != 1 || detail.CycleAttemptCount != 1 || detail.ReplayCount != 0 {
			t.Fatal("restart recovery changed counters or ownership", err)
		}
		select {
		case delivered := <-deliveries:
			if !bytes.Equal(delivered.body, detail.Payload) || seen[delivered.id] || (delivered.id != ids[0].String() && delivered.id != ids[1].String()) {
				t.Fatal("restart recovery changed the delivered identity or bytes")
			}
			seen[delivered.id] = true
			if err := hmacsign.Verify(deliverySecret, delivered.signature, delivered.body, time.Now(), 0); err != nil {
				t.Fatal("recovered delivery had an invalid signature", err)
			}
		default:
			t.Fatal("a durable completion had no observed destination request")
		}
	}
	if calls.Load() != 2 {
		t.Fatal("restart recovery duplicated or lost a destination request")
	}
	restoredRouter := m5Router(t, h)
	duplicate := m5Request(t, restoredRouter, "POST", path, body, "", map[string]string{hmacsign.HeaderName: signature, "Idempotency-Key": "outage-one"}, 200)
	var original struct {
		ID uuid.UUID `json:"event_id"`
	}
	if err := json.Unmarshal(duplicate.Body.Bytes(), &original); err != nil || original.ID != ids[0] {
		t.Fatal("restart changed the persisted receipt identity", err)
	}
	if m5DegradedCount(t)-degradedBefore != 2 {
		t.Fatal("an outage receipt was charged again after restart")
	}
	t.Logf("Redis start=%s -> %s outage_admissions=2 duplicate=200 degraded_delta=2 outage_elapsed=%s recovered_deliveries=2 recovery_elapsed=%s", before.State.StartedAt, after.State.StartedAt, outageElapsed, time.Since(recoveryStart))
}
