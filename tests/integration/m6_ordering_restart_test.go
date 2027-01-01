package integration

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/shellghostt/eventrelay/internal/stream"
	"github.com/shellghostt/eventrelay/tests/testutil"
)

// Opt-in like the M4/M5 cases: only the explicitly selected disposable service
// is stopped/restarted, with its published address verified before use.
func TestM6OrderingAcrossRedisContainerRestart(t *testing.T) {
	id := os.Getenv("EVENTRELAY_TEST_REDIS_CONTAINER")
	if id == "" {
		t.Skip("set EVENTRELAY_TEST_REDIS_CONTAINER to an owned disposable Redis container")
	}
	if _, err := hex.DecodeString(id); err != nil || len(id) != 64 {
		t.Fatal("restart requires a full hexadecimal container ID")
	}
	if os.Getenv("EVENTRELAY_TEST_DATABASE_URL") == "" || os.Getenv("EVENTRELAY_TEST_REDIS_URL") == "" {
		t.Fatal("restart requires disposable database and Redis URLs")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Fatal(err)
	}
	before := m4InspectRedisContainer(t, id)
	url := m4RedisURLAfterRestart(t, before, os.Getenv("EVENTRELAY_TEST_REDIS_URL"))
	m4CheckRedisContainer(t, before, id, url)
	t.Setenv("EVENTRELAY_TEST_REDIS_URL", url)
	h := testutil.New(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if output, err := exec.CommandContext(ctx, "docker", "start", id).CombinedOutput(); err != nil {
			t.Errorf("restore disposable Redis: %v %s", err, output)
		}
	})
	var mu sync.Mutex
	var seen []int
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
		w.WriteHeader(204)
	}))
	defer target.Close()
	ep := m6OrderedEndpoint(t, h, target.URL, 3)
	router := m5Router(t, h)
	m4RedisDocker(t, id, "stop", "--timeout", "1")
	if m4InspectRedisContainer(t, id).State.Running {
		t.Fatal("Redis did not stop")
	}
	for n := range 2 {
		response := m6CapacityRequest(router, ep, fmt.Sprintf(`{"n":%d}`, n), fmt.Sprintf("outage-%d", n))
		if response.Code != 202 {
			t.Fatalf("ordered outage admission=%d %s", response.Code, response.Body)
		}
	}
	if m6OrderingCounter(t, h, ep) != 2 || m6Count(t, h, "delivery_attempts") != 0 {
		t.Fatal("outage lost admission order or invented attempts")
	}
	m4RedisDocker(t, id, "start")
	after := m4InspectRedisContainer(t, id)
	if !after.State.Running || after.State.StartedAt == before.State.StartedAt {
		t.Fatal("Redis did not restart")
	}
	recovered, err := stream.Open(m4RedisURLAfterRestart(t, after, url))
	if err != nil {
		t.Fatal(err)
	}
	recovered.Key = h.Stream.Key
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = recovered.Client.Del(ctx, recovered.Key).Err()
		_ = recovered.Close()
	})
	h.Stream = recovered
	h.Start(t, 4)
	deadline := time.Now().Add(8 * time.Second)
	for {
		var delivered int
		if err = h.SQL.QueryRow(t.Context(), `SELECT count(*) FROM events WHERE status='delivered'`).Scan(&delivered); err != nil {
			t.Fatal(err)
		}
		if delivered == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("ordered outage backlog did not recover")
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0] != 0 || seen[1] != 1 || m6Count(t, h, "delivery_attempts") != 2 {
		t.Fatalf("recovered ordered effects=%v", seen)
	}
	m6CapacityUsage(t, h, 0)
	t.Logf("outage_admissions=2 recovered_deliveries=2 attempts=2 sequence=%v Redis_started=%s -> %s", seen, before.State.StartedAt, after.State.StartedAt)
}
