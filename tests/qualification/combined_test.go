// Package qualification measures opt-in M6 workloads without changing the
// original tests/load gate. It intentionally includes failed performance targets.
package qualification

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shellghostt/eventrelay/internal/api"
	"github.com/shellghostt/eventrelay/internal/config"
	"github.com/shellghostt/eventrelay/internal/delivery"
	"github.com/shellghostt/eventrelay/internal/observability"
	"github.com/shellghostt/eventrelay/internal/ratelimit"
	"github.com/shellghostt/eventrelay/internal/store"
	"github.com/shellghostt/eventrelay/internal/stream"
	"github.com/shellghostt/eventrelay/internal/worker"
	"github.com/shellghostt/eventrelay/pkg/hmacsign"
	"github.com/shellghostt/eventrelay/tests/testutil"
)

type histogram struct {
	mu    sync.Mutex
	bins  [10002]int64
	count int64
}

func (h *histogram) add(d time.Duration) {
	n := min(max(int(d/time.Millisecond), 0), len(h.bins)-1)
	h.mu.Lock()
	h.bins[n]++
	h.count++
	h.mu.Unlock()
}
func (h *histogram) p99() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.count == 0 {
		return -1
	}
	var sum int64
	for i, n := range h.bins {
		sum += n
		if sum*100 >= h.count*99 {
			return i
		}
	}
	return len(h.bins) - 1
}

type evidence struct {
	mu   sync.Mutex
	file *os.File
	t    *testing.T
}

func (e *evidence) write(v any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	b, err := json.Marshal(v)
	if err != nil {
		e.t.Error(err)
		return
	}
	e.t.Log(string(b))
	if e.file != nil {
		if _, err = e.file.Write(append(b, '\n')); err != nil {
			e.t.Error(err)
		}
	}
}

func mode(t *testing.T) bool {
	t.Helper()
	m := os.Getenv("EVENTRELAY_M6_QUALIFICATION")
	if m != "full" && m != "smoke" {
		t.Skip("set EVENTRELAY_M6_QUALIFICATION=full or smoke")
	}
	return m == "full"
}

type fixture struct {
	h             *testutil.Harness
	urls          []string
	endpoints     []store.Endpoint
	exporterDown  atomic.Bool
	receiverDelay atomic.Int64
	calls         atomic.Int64
	evidence      *evidence
}

func setup(t *testing.T) *fixture {
	t.Helper()
	old := runtime.GOMAXPROCS(4)
	t.Cleanup(func() { runtime.GOMAXPROCS(old) })
	f := &fixture{h: testutil.New(t), evidence: &evidence{t: t}}
	if path := os.Getenv("EVENTRELAY_M6_EVIDENCE"); path != "" {
		out, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		f.evidence.file = out
		t.Cleanup(func() { _ = out.Close() })
	}
	f.evidence.write(map[string]any{"kind": "environment", "test": t.Name(), "source": os.Getenv("EVENTRELAY_QUALIFICATION_SOURCE"), "go": runtime.Version(), "os": runtime.GOOS, "arch": runtime.GOARCH, "gomaxprocs": runtime.GOMAXPROCS(0), "scope": "combined process includes driver and receiver"})
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 128<<10+1))
		if f.exporterDown.Load() {
			w.WriteHeader(503)
			return
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(200)
	}))
	t.Cleanup(collector.Close)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		f.calls.Add(1)
		if d := f.receiverDelay.Load(); d > 0 {
			time.Sleep(time.Duration(d))
		}
		w.WriteHeader(204)
	}))
	t.Cleanup(target.Close)
	for i := 0; i < 16; i++ {
		ep, err := f.h.Store.CreateEndpoint(t.Context(), store.CreateEndpointInput{TenantID: uuid.MustParse(store.DefaultTenantID), URL: target.URL, IngestSecret: []byte("qualification-ingest"), DeliverySecret: []byte("qualification-delivery"), MaxAttempts: 8, Ordered: i == 0})
		if err != nil {
			t.Fatal(err)
		}
		f.endpoints = append(f.endpoints, ep)
	}
	// Explicit synthetic tenant policy permits the offered ingest target; the
	// shipping default 500/s quota would otherwise benchmark intentional limiting.
	if _, err := f.h.SQL.Exec(t.Context(), `UPDATE tenants SET ingest_rate=10000,ingest_burst=10000 WHERE id=$1`, store.DefaultTenantID); err != nil {
		t.Fatal(err)
	}
	// Real claimed/finished history is aged only for the disposable retention seed.
	for i := 0; i < 32; i++ {
		ep := f.endpoints[1]
		event := f.h.Event(t, ep)
		lease, err := f.h.Store.Claim(t.Context(), ep.TenantID, event.ID, "retention-seed", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if err = f.h.Store.Finish(t.Context(), lease, store.AttemptResult{Outcome: "success", Status: 204}, nil); err != nil {
			t.Fatal(err)
		}
		if _, err = f.h.SQL.Exec(t.Context(), `UPDATE events SET delivered_at=clock_timestamp()-interval '40 days',cycle_finished_at=clock_timestamp()-interval '40 days' WHERE id=$1`, event.ID); err != nil {
			t.Fatal(err)
		}
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	tracing := func(service string) *observability.Tracing {
		tr, err := observability.NewTracing(t.Context(), config.Config{OTELExporter: "otlp-http", OTELEndpoint: collector.URL + "/v1/traces", OTELSampleRatio: 1}, service)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tr.Close() })
		return tr
	}
	for i := 0; i < 4; i++ {
		apiStore, err := store.Open(t.Context(), f.h.DSN)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(apiStore.Close)
		transport, err := stream.Open(f.h.RedisURL)
		if err != nil {
			t.Fatal(err)
		}
		transport.Key = f.h.Stream.Key
		transport.Tracing = tracing("eventrelay-api")
		t.Cleanup(func() { _ = transport.Close() })
		limiter, err := ratelimit.Open(f.h.RedisURL, f.h.Stream.Key)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = limiter.Close() })
		srv := httptest.NewServer(api.NewRouter(api.Deps{Store: apiStore, Publisher: transport, Limiter: limiter, Tracing: transport.Tracing, Config: config.Config{AdminToken: "qualification", SignatureTolerance: time.Minute}, Log: log}))
		t.Cleanup(srv.Close)
		f.urls = append(f.urls, srv.URL)
		workerStore, err := store.Open(t.Context(), f.h.DSN)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(workerStore.Close)
		ws, err := stream.Open(f.h.RedisURL)
		if err != nil {
			t.Fatal(err)
		}
		ws.Key = f.h.Stream.Key
		ws.Tracing = tracing("eventrelay-worker")
		t.Cleanup(func() { _ = ws.Close() })
		client := delivery.New(time.Second, true)
		t.Cleanup(client.Close)
		w := worker.Worker{Store: workerStore, Stream: ws, Client: client, Tracing: ws.Tracing, Log: log, Concurrency: 1, LeaseDuration: 60 * time.Second, SweepInterval: 5 * time.Second, RetentionDays: 30}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- w.Run(ctx) }()
		t.Cleanup(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(10 * time.Second):
				t.Error("worker shutdown exceeded 10s")
			}
		})
	}
	// Sampling owns no unbounded per-request history and must stop before files,
	// pools and transports close. Resource metrics are for the entire test process.
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				f.sample(t)
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-done })
	return f
}

func (f *fixture) sample(t *testing.T) {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	sample := map[string]any{"kind": "sample", "at": time.Now().UTC(), "heap_alloc": mem.HeapAlloc, "heap_inuse": mem.HeapInuse, "goroutines": runtime.NumGoroutine(), "receiver_calls": f.calls.Load(), "exporter_down": f.exporterDown.Load()}
	metrics, err := observability.Registry.Gather()
	if err != nil {
		t.Error(err)
	}
	for _, family := range metrics {
		name := family.GetName()
		if name == "process_resident_memory_bytes" || name == "process_cpu_seconds_total" || name == "eventrelay_trace_dropped_total" || name == "eventrelay_trace_export_failures_total" || name == "eventrelay_trace_exported_total" || name == "eventrelay_retention_deleted_total" {
			var total float64
			for _, metric := range family.Metric {
				if metric.Counter != nil {
					total += metric.Counter.GetValue()
				}
				if metric.Gauge != nil {
					total += metric.Gauge.GetValue()
				}
			}
			sample[name] = total
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var count, bytes int64
	if err = f.h.SQL.QueryRow(ctx, `SELECT pending_count,pending_bytes FROM admission_capacity`).Scan(&count, &bytes); err != nil {
		sample["ledger_error"] = true
	} else {
		sample["pending_count"] = count
		sample["pending_bytes"] = bytes
	}
	f.evidence.write(sample)
}

type result struct {
	Kind                 string        `json:"kind"`
	Phase                string        `json:"phase"`
	DurationSeconds      float64       `json:"duration_seconds"`
	Offered              int           `json:"offered"`
	DriverDropped        int64         `json:"driver_dropped"`
	Accepted             int64         `json:"accepted_202"`
	Rejected             int64         `json:"rejected_429"`
	DurableRejected      int64         `json:"durable_capacity_rejected"`
	HTTPStatuses         map[int]int64 `json:"http_statuses"`
	Errors               int64         `json:"http_errors"`
	InvalidRetryAfter    int64         `json:"invalid_retry_after"`
	Durable              int64         `json:"durable"`
	Delivered            int64         `json:"delivered"`
	Attempts             int64         `json:"attempts"`
	ReceiverCalls        int64         `json:"receiver_calls"`
	DeliveredAtOfferEnd  int64         `json:"delivered_at_offer_end"`
	DrainSeconds         float64       `json:"drain_seconds"`
	Pending              int64         `json:"pending"`
	AcceptedPerSecond    float64       `json:"accepted_per_second"`
	IngestP99MS          int           `json:"accepted_ingest_p99_ms_bucket"`
	SchedulerP99MS       int           `json:"scheduler_p99_ms_bucket"`
	FirstAttemptP99MS    float64       `json:"first_attempt_p99_ms"`
	FirstAttemptObserved int64         `json:"first_attempt_observed_events"`
}

func (f *fixture) run(t *testing.T, name string, rate int, duration time.Duration) result {
	t.Helper()
	var accepted, rejected, durableRejected, errs, dropped, badRetry atomic.Int64
	var statuses [600]atomic.Int64
	var latency, scheduling histogram
	jobs := make(chan int, 128)
	var producers sync.WaitGroup
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.MaxIdleConnsPerHost = 64
	transport.MaxIdleConns = 256
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	start := time.Now()
	callsBefore := f.calls.Load()
	total := int(duration.Seconds()) * rate
	for p := 0; p < 64; p++ {
		producers.Add(1)
		go func() {
			defer producers.Done()
			for n := range jobs {
				ep := f.endpoints[n%len(f.endpoints)]
				body := fmt.Sprintf(`{"qualification":true,"n":%d}`, n)
				req, err := http.NewRequestWithContext(t.Context(), "POST", f.urls[n%len(f.urls)]+"/v1/endpoints/"+ep.ID.String()+"/events", strings.NewReader(body))
				if err != nil {
					errs.Add(1)
					continue
				}
				req.Header.Set(hmacsign.HeaderName, hmacsign.Header(ep.IngestSecret, time.Now().Unix(), []byte(body)))
				req.Header.Set("X-Event-Type", name)
				began := time.Now()
				scheduling.add(began.Sub(start.Add(time.Duration(n) * time.Second / time.Duration(rate))))
				resp, err := client.Do(req)
				if err != nil {
					errs.Add(1)
					continue
				}
				data, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
				_ = resp.Body.Close()
				if readErr != nil {
					errs.Add(1)
				}
				if resp.StatusCode < len(statuses) {
					statuses[resp.StatusCode].Add(1)
				}
				switch resp.StatusCode {
				case 202:
					accepted.Add(1)
					latency.add(time.Since(began))
				case 429:
					rejected.Add(1)
					if strings.Contains(string(data), "capacity-exceeded") {
						durableRejected.Add(1)
					}
					retry, err := strconv.Atoi(resp.Header.Get("Retry-After"))
					if err != nil || retry < 1 {
						badRetry.Add(1)
					}
				default:
					errs.Add(1)
				}
			}
		}()
	}
	for n := 0; n < total; n++ {
		if delay := time.Until(start.Add(time.Duration(n) * time.Second / time.Duration(rate))); delay > 0 {
			time.Sleep(delay)
		}
		select {
		case jobs <- n:
		default:
			dropped.Add(1)
		}
	}
	close(jobs)
	producers.Wait()
	elapsed := time.Since(start)
	var deliveredAtOfferEnd int64
	if err := f.h.SQL.QueryRow(t.Context(), `SELECT count(*) FROM events WHERE event_type=$1 AND status='delivered'`, name).Scan(&deliveredAtOfferEnd); err != nil {
		t.Fatal(err)
	}
	// A bounded drain is measured separately from the offer interval. Never count
	// acceptance as delivery, and retain the backlog if the deadline is missed.
	f.receiverDelay.Store(0)
	drainStart := time.Now()
	deadline := time.Now().Add(120 * time.Second)
	var pending int64
	for {
		if err := f.h.SQL.QueryRow(t.Context(), `SELECT count(*) FROM events WHERE event_type=$1 AND status IN ('pending','in_flight')`, name).Scan(&pending); err != nil {
			t.Fatal(err)
		}
		if pending == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Second)
	}
	r := result{Kind: "result", Phase: name, DurationSeconds: elapsed.Seconds(), Offered: total, DriverDropped: dropped.Load(), Accepted: accepted.Load(), Rejected: rejected.Load(), Errors: errs.Load(), InvalidRetryAfter: badRetry.Load(), Pending: pending, AcceptedPerSecond: float64(accepted.Load()) / elapsed.Seconds(), IngestP99MS: latency.p99(), SchedulerP99MS: scheduling.p99()}
	r.DurableRejected = durableRejected.Load()
	r.HTTPStatuses = map[int]int64{}
	for code := range statuses {
		if n := statuses[code].Load(); n > 0 {
			r.HTTPStatuses[code] = n
		}
	}
	r.ReceiverCalls = f.calls.Load() - callsBefore
	r.DeliveredAtOfferEnd = deliveredAtOfferEnd
	r.DrainSeconds = time.Since(drainStart).Seconds()
	// Refresh active work in the same statement snapshot as durable/completed
	// counts. The final drain poll can otherwise differ while workers finish.
	if err := f.h.SQL.QueryRow(t.Context(), `SELECT count(*),count(*) FILTER(WHERE status='delivered'),(SELECT count(*) FROM delivery_attempts a JOIN events ae ON ae.id=a.event_id WHERE ae.event_type=$1),count(*) FILTER(WHERE status IN ('pending','in_flight')) FROM events WHERE event_type=$1`, name).Scan(&r.Durable, &r.Delivered, &r.Attempts, &r.Pending); err != nil {
		t.Fatal(err)
	}
	// The percentile covers observed first attempts only. Explicit coverage
	// prevents a partial drain from hiding never-attempted accepted work.
	if err := f.h.SQL.QueryRow(t.Context(), `SELECT count(*),COALESCE(percentile_cont(0.99) WITHIN GROUP(ORDER BY extract(epoch FROM (a.started_at-e.received_at))*1000),0) FROM events e JOIN delivery_attempts a ON a.event_id=e.id AND a.attempt_no=1 WHERE e.event_type=$1`, name).Scan(&r.FirstAttemptObserved, &r.FirstAttemptP99MS); err != nil {
		t.Fatal(err)
	}
	f.evidence.write(r)
	f.sample(t)
	if r.Errors != 0 || r.InvalidRetryAfter != 0 || r.Durable != r.Accepted || r.Delivered != r.Accepted || r.Attempts != r.Accepted || r.ReceiverCalls != r.Accepted {
		t.Errorf("admission/delivery reconciliation failed: %+v", r)
	}
	var count, bytes, actualCount, actualBytes int64
	if err := f.h.SQL.QueryRow(t.Context(), `SELECT c.pending_count,c.pending_bytes,x.n,x.b FROM admission_capacity c CROSS JOIN (SELECT count(*) n,COALESCE(sum(admission_bytes),0) b FROM events WHERE status IN ('pending','in_flight')) x`).Scan(&count, &bytes, &actualCount, &actualBytes); err != nil {
		t.Fatal(err)
	}
	if count != actualCount || bytes != actualBytes {
		t.Errorf("ledger drift: recorded=%d/%d actual=%d/%d", count, bytes, actualCount, actualBytes)
	}
	var violations int
	if err := f.h.SQL.QueryRow(t.Context(), `SELECT count(*) FROM (SELECT a.started_at,lag(a.finished_at) OVER (PARTITION BY e.endpoint_id ORDER BY e.endpoint_sequence) previous_finish FROM events e JOIN delivery_attempts a ON a.event_id=e.id AND a.attempt_no=1 WHERE e.endpoint_sequence IS NOT NULL AND e.event_type=$1) progression WHERE previous_finish>started_at`, name).Scan(&violations); err != nil {
		t.Fatal(err)
	}
	if violations != 0 {
		t.Errorf("ordered first-attempt progression violations: %d", violations)
	}
	return r
}

func TestM6CombinedSustained(t *testing.T) {
	full := mode(t)
	f := setup(t)
	duration := 150 * time.Second
	if !full {
		duration = 5 * time.Second
	}
	healthy := f.run(t, "combined-healthy", 170, duration)
	f.exporterDown.Store(true)
	outage := f.run(t, "combined-exporter-down", 170, duration)
	f.exporterDown.Store(false)
	for _, r := range []result{healthy, outage} {
		if r.Rejected != 0 || r.DriverDropped != 0 {
			t.Errorf("healthy admission dropped/rejected requests: %+v", r)
		}
		if full && (r.IngestP99MS >= 50 || r.FirstAttemptP99MS >= 250) {
			t.Errorf("healthy delivery-envelope target missed: %+v", r)
		}
	}
	// Lower only this synthetic schema's capacity after both healthy phases drain.
	if _, err := f.h.SQL.Exec(t.Context(), `UPDATE admission_capacity SET max_count=128`); err != nil {
		t.Fatal(err)
	}
	f.receiverDelay.Store(int64(50 * time.Millisecond))
	f.exporterDown.Store(true)
	overloadDuration := 30 * time.Second
	if !full {
		overloadDuration = 5 * time.Second
	}
	overloaded := f.run(t, "combined-overload", 2000, overloadDuration)
	if overloaded.DurableRejected == 0 {
		t.Error("overload did not reach durable saturation")
	}
	if _, err := f.h.SQL.Exec(t.Context(), `UPDATE admission_capacity SET max_count=100000`); err != nil {
		t.Fatal(err)
	}
	f.exporterDown.Store(false)
	recovery := f.run(t, "combined-recovered", 170, 5*time.Second)
	if recovery.Rejected != 0 || recovery.DriverDropped != 0 {
		t.Error("healthy admission did not recover")
	}
	var old int
	if err := f.h.SQL.QueryRow(t.Context(), `SELECT count(*) FROM events WHERE delivered_at<clock_timestamp()-interval '30 days'`).Scan(&old); err != nil || old != 0 {
		t.Errorf("retention seed remains: %d, err=%v", old, err)
	}
}

func TestM6PlanIngestTarget(t *testing.T) {
	full := mode(t)
	f := setup(t)
	duration := 300 * time.Second
	if !full {
		duration = 5 * time.Second
	}
	// Small offer headroom lets measured accepted/s account for final HTTP
	// response time, rather than rounding 1999.x up to the 2000/s target.
	r := f.run(t, "plan-ingest-target", 2040, duration)
	// Smoke deliberately validates measurement/reconciliation, not release speed.
	if full && (r.AcceptedPerSecond < 2000 || r.Accepted != int64(r.Offered) || r.DriverDropped != 0 || r.Rejected != 0 || r.IngestP99MS >= 50 || r.SchedulerP99MS >= 50) {
		t.Errorf("PLAN 14 ingest target failed: 2000 accepted/s for 300s, p99 <50ms required: %+v", r)
	}
}
