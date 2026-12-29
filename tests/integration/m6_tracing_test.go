package integration

import (
	"context"
	"encoding/hex"
	"encoding/json"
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
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/shellghostt/eventrelay/internal/api"
	"github.com/shellghostt/eventrelay/internal/config"
	"github.com/shellghostt/eventrelay/internal/delivery"
	"github.com/shellghostt/eventrelay/internal/observability"
	"github.com/shellghostt/eventrelay/internal/retry"
	"github.com/shellghostt/eventrelay/internal/store"
	"github.com/shellghostt/eventrelay/internal/stream"
	"github.com/shellghostt/eventrelay/internal/worker"
	"github.com/shellghostt/eventrelay/migrations"
	"github.com/shellghostt/eventrelay/pkg/hmacsign"
	"github.com/shellghostt/eventrelay/tests/testutil"
	"go.opentelemetry.io/otel/trace"
	coltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func TestM6TracingCorrelatesRealAdmissionPublicationRetriesAndReplay(t *testing.T) {
	h := testutil.New(t)
	var mu sync.Mutex
	var exported []*coltrace.ExportTraceServiceRequest
	var badExport atomic.Bool
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(io.LimitReader(r.Body, 128<<10+1))
		var req coltrace.ExportTraceServiceRequest
		if err != nil || proto.Unmarshal(data, &req) != nil {
			badExport.Store(true)
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		exported = append(exported, &req)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(200)
	}))
	t.Cleanup(collector.Close)
	cfg := config.Config{OTELExporter: "otlp-http", OTELEndpoint: collector.URL + "/v1/traces", OTELSampleRatio: 1}
	apiTracing, err := observability.NewTracing(t.Context(), cfg, "eventrelay-api")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = apiTracing.Close() })
	cfg.OTELSampleRatio = 0 // Persisted sampled parent must override the worker's root ratio.
	workerTracing, err := observability.NewTracing(t.Context(), cfg, "eventrelay-worker")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = workerTracing.Close() })
	h.Stream.Tracing = apiTracing
	var calls atomic.Int32
	var propagated atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Traceparent") != "" || r.Header.Get("Baggage") != "" || r.Header.Get("Tracestate") != "" {
			propagated.Store(true)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		if calls.Add(1) == 1 {
			w.WriteHeader(503)
		} else {
			w.WriteHeader(204)
		}
	}))
	t.Cleanup(target.Close)
	ep := h.Endpoint(t, target.URL+"?private=destination-secret")
	router := api.NewRouter(api.Deps{Store: h.Store, Publisher: h.Stream, Tracing: apiTracing, Config: config.Config{AdminToken: m5Root, SignatureTolerance: time.Minute}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	const body = `{"private":"payload-secret"}`
	const untrusted = "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbb-01"
	headers := map[string]string{hmacsign.HeaderName: hmacsign.Header(ep.IngestSecret, time.Now().Unix(), []byte(body)), "Idempotency-Key": "traced", "Traceparent": untrusted, "Tracestate": "private=caller-secret", "Baggage": "private=caller-secret"}
	accepted := m5Request(t, router, "POST", "/v1/endpoints/"+ep.ID.String()+"/events", body, "", headers, 202)
	var response struct {
		ID uuid.UUID `json:"event_id"`
	}
	if err = json.Unmarshal(accepted.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	var parent string
	if err = h.SQL.QueryRow(t.Context(), `SELECT trace_parent FROM event_trace_context WHERE event_id=$1`, response.ID).Scan(&parent); err != nil || len(parent) != 55 || parent == untrusted {
		t.Fatalf("durable correlation=%q err=%v", parent, err)
	}
	// Replace the transport message with one containing forged trace metadata.
	// The worker must use its claimed PostgreSQL event, not these extra fields.
	entries, err := h.Stream.Client.XRange(t.Context(), h.Stream.Key, "-", "+").Result()
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if err = h.Stream.Client.XDel(t.Context(), h.Stream.Key, entry.ID).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if err = h.Stream.Client.XAdd(t.Context(), &redis.XAddArgs{Stream: h.Stream.Key, Values: map[string]any{"tenant_id": ep.TenantID.String(), "event_id": response.ID.String(), "trace_parent": untrusted, "baggage": "caller-secret"}}).Err(); err != nil {
		t.Fatal(err)
	}
	workerStore, err := store.Open(t.Context(), h.DSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(workerStore.Close)
	workerStream, err := stream.Open(h.RedisURL)
	if err != nil {
		t.Fatal(err)
	}
	workerStream.Key, workerStream.Tracing = h.Stream.Key, workerTracing
	t.Cleanup(func() { _ = workerStream.Close() })
	client := delivery.New(time.Second, true)
	t.Cleanup(client.Close)
	w := worker.Worker{Store: workerStore, Stream: workerStream, Tracing: workerTracing, Client: client, Concurrency: 1, LeaseDuration: 2 * time.Second, SweepInterval: 50 * time.Millisecond, Policy: retry.Policy{Waits: func(int) (time.Duration, bool) { return 50 * time.Millisecond, true }}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	var stopOnce sync.Once
	stopWorker := func() {
		stopOnce.Do(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(5 * time.Second):
				t.Error("traced worker did not stop")
			}
		})
	}
	t.Cleanup(stopWorker)
	waitDelivered := func(want int32) {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for h.Status(t, response.ID) != store.StatusDelivered || calls.Load() != want {
			if time.Now().After(deadline) {
				t.Fatalf("delivery did not finish: calls=%d want=%d", calls.Load(), want)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitDelivered(2)
	if _, err = h.Store.Replay(t.Context(), ep.TenantID, response.ID, 0); err != nil {
		t.Fatal(err)
	}
	waitDelivered(3)
	m5Request(t, router, "POST", "/v1/endpoints/"+ep.ID.String()+"/events", body, "", headers, 200)
	var after string
	if err = h.SQL.QueryRow(t.Context(), `SELECT trace_parent FROM event_trace_context WHERE event_id=$1`, response.ID).Scan(&after); err != nil || after != parent || m6Count(t, h, "event_trace_context") != 1 {
		t.Fatal("duplicate/replay replaced the original correlation", err)
	}
	detail := m5Request(t, router, "GET", "/v1/events/"+response.ID.String(), "", m5Root, nil, 200)
	if strings.Contains(detail.Body.String(), parent) || strings.Contains(detail.Body.String(), "trace_parent") {
		t.Fatal("private trace context escaped through inspection")
	}
	stopWorker()
	if err = apiTracing.Close(); err != nil {
		t.Fatal(err)
	}
	if err = workerTracing.Close(); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	ingest, published, attempts := 0, 0, 0
	for _, req := range exported {
		encoded, err := protojson.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{"payload-secret", "caller-secret", "destination-secret", "ingest-secret", "delivery-secret", target.URL} {
			if strings.Contains(string(encoded), secret) {
				t.Fatalf("private value exported: %s", secret)
			}
		}
		for _, rs := range req.ResourceSpans {
			if len(rs.Resource.Attributes) != 1 || rs.Resource.Attributes[0].Key != "service.name" {
				t.Fatal("ambient resource metadata exported")
			}
			for _, scope := range rs.ScopeSpans {
				for _, span := range scope.Spans {
					if hex.EncodeToString(span.TraceId) != parent[3:35] {
						// A duplicate admission has its own observation/root and never
						// overwrites the original event's durable correlation.
						if span.Name != "eventrelay.ingest" {
							t.Fatalf("publication/attempt lost original trace: %s", span.Name)
						}
						continue
					}
					if traceEventID(span) != response.ID.String() || span.TraceState != "" || len(span.Events) != 0 || len(span.Links) != 0 {
						t.Fatal("event correlation/privacy invariant failed")
					}
					switch span.Name {
					case "eventrelay.ingest":
						ingest++
					case "eventrelay.publish":
						published++
					case "eventrelay.attempt":
						attempts++
						if hex.EncodeToString(span.ParentSpanId) != parent[36:52] {
							t.Fatal("attempt did not use the durable admission parent")
						}
					}
				}
			}
		}
	}
	if ingest != 1 || published < 2 || attempts != 3 || propagated.Load() || badExport.Load() {
		t.Fatalf("correlated spans ingest=%d publish=%d attempts=%d propagated=%t badExport=%t", ingest, published, attempts, propagated.Load(), badExport.Load())
	}
}

func traceEventID(span *tracepb.Span) string {
	for _, attr := range span.Attributes {
		if attr.Key == "event_id" {
			return attr.Value.GetStringValue()
		}
	}
	return ""
}

func TestM6TracingCollectorOutageLeavesAcceptedWorkDeliverable(t *testing.T) {
	h := testutil.New(t)
	cfg := config.Config{OTELExporter: "otlp-http", OTELEndpoint: "http://127.0.0.1:1/v1/traces", OTELSampleRatio: 1}
	apiTracing, err := observability.NewTracing(t.Context(), cfg, "eventrelay-api")
	if err != nil {
		t.Fatal("unreachable collector prevented startup", err)
	}
	t.Cleanup(func() { _ = apiTracing.Close() })
	workerTracing, err := observability.NewTracing(t.Context(), cfg, "eventrelay-worker")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = workerTracing.Close() })
	h.Stream.Tracing = apiTracing
	var calls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		calls.Add(1)
		w.WriteHeader(204)
	}))
	t.Cleanup(target.Close)
	ep := h.Endpoint(t, target.URL)
	router := api.NewRouter(api.Deps{Store: h.Store, Publisher: h.Stream, Tracing: apiTracing, Config: config.Config{AdminToken: m5Root, SignatureTolerance: time.Minute}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	client := delivery.New(time.Second, true)
	t.Cleanup(client.Close)
	w := worker.Worker{Store: h.Store, Stream: h.Stream, Tracing: workerTracing, Client: client, Concurrency: 2, LeaseDuration: 2 * time.Second, SweepInterval: 50 * time.Millisecond, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	var once sync.Once
	stopWorker := func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(5 * time.Second):
				t.Error("exporter outage blocked business shutdown")
			}
		})
	}
	t.Cleanup(stopWorker)
	for range 10 {
		if response := m6CapacityRequest(router, ep, `{"outage":true}`, ""); response.Code != 202 {
			t.Fatalf("collector outage affected acceptance: %d %s", response.Code, response.Body)
		}
	}
	deadline := time.Now().Add(8 * time.Second)
	for {
		var delivered int
		if err = h.SQL.QueryRow(t.Context(), `SELECT count(*) FROM events WHERE status='delivered'`).Scan(&delivered); err != nil {
			t.Fatal(err)
		}
		if delivered == 10 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("outage left accepted work undelivered: %d", delivered)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if calls.Load() != 10 || m6Count(t, h, "event_trace_context") != 10 {
		t.Fatal("outage changed durable business/trace identity")
	}
	stopWorker()
	start := time.Now()
	_ = apiTracing.Close() // Expected exporter failure is telemetry-only.
	_ = workerTracing.Close()
	if time.Since(start) > 5*time.Second {
		t.Fatal("telemetry shutdown exceeded its independent flush bounds")
	}
}

func TestM6TracingOnlyPersistsLocalCorrelationAndRetentionCascades(t *testing.T) {
	h := testutil.New(t)
	ep := h.Endpoint(t, "https://private.example")
	// A caller-supplied SDK context does not possess the private ingest marker.
	tid, err := trace.TraceIDFromHex("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	sid, err := trace.SpanIDFromHex("bbbbbbbbbbbbbbbb")
	if err != nil {
		t.Fatal(err)
	}
	untrusted := trace.ContextWithRemoteSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled, Remote: true}))
	if _, _, err = h.Store.AcceptEvent(untrusted, ep.TenantID, ep.ID, "untraced", []byte(`{}`), "", nil); err != nil || m6Count(t, h, "event_trace_context") != 0 {
		t.Fatal("arbitrary SDK context was persisted", err)
	}
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) }))
	t.Cleanup(collector.Close)
	tracing, err := observability.NewTracing(t.Context(), config.Config{OTELExporter: "otlp-http", OTELEndpoint: collector.URL + "/v1/traces", OTELSampleRatio: 1}, "eventrelay-api")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tracing.Close() })
	ctx, span := tracing.StartIngest(t.Context())
	e, _, err := h.Store.AcceptEvent(ctx, ep.TenantID, ep.ID, "traced", []byte(`{}`), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	span.SetEvent(e.ID.String())
	span.End("accepted", 202, true)
	for _, invalid := range []string{"", "00-00000000000000000000000000000000-bbbbbbbbbbbbbbbb-01", e.TraceParent + " private=secret", strings.Repeat("x", 1000)} {
		if _, err = h.SQL.Exec(t.Context(), `UPDATE event_trace_context SET trace_parent=$2 WHERE event_id=$1`, e.ID, invalid); err == nil {
			t.Fatal("trace context accepted unbounded/invalid metadata")
		}
	}
	lease, err := h.Store.Claim(t.Context(), ep.TenantID, e.ID, "retained", time.Minute)
	if err != nil || lease.Event.TraceParent != e.TraceParent {
		t.Fatal("claim lost canonical context", err)
	}
	if err = h.Store.Finish(t.Context(), lease, store.AttemptResult{Outcome: "success", Status: 204}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = h.SQL.Exec(t.Context(), `UPDATE events SET delivered_at=clock_timestamp()-interval '40 days' WHERE id=$1`, e.ID); err != nil {
		t.Fatal(err)
	}
	result, err := h.Store.PurgeDelivered(t.Context(), 30, 1000, false)
	if err != nil || result.Deleted != 1 || m6Count(t, h, "event_trace_context") != 0 {
		t.Fatalf("private context survived retained event: result=%+v err=%v", result, err)
	}
}

func TestM6TracingUpgradeKeepsLegacyEventsUntraced(t *testing.T) {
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
	if err = s.Migrate(ctx, subsetMigrations(t, "0001_init.sql", "0002_dispatch.sql", "0003_m3_retry_policy.sql", "0004_m4_inspection_and_replay.sql", "0005_m5_tenancy_keys_limits.sql", "0006_m6_delivered_retention.sql", "0007_m6_admission_capacity.sql")); err != nil {
		t.Fatal(err)
	}
	ep, err := s.CreateEndpoint(ctx, store.CreateEndpointInput{TenantID: uuid.MustParse(store.DefaultTenantID), URL: "https://legacy.example", IngestSecret: []byte("kept"), DeliverySecret: []byte("kept"), MaxAttempts: 8})
	if err != nil {
		t.Fatal(err)
	}
	e, _, err := s.AcceptEvent(ctx, ep.TenantID, ep.ID, "legacy", []byte(`{"kept":true}`), "legacy", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.RequireCurrentSchema(ctx); err == nil {
		t.Fatal("unprepared tracing schema accepted")
	}
	for range 2 {
		if err = s.Migrate(ctx, migrations.FS); err != nil {
			t.Fatal(err)
		}
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	var count int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM event_trace_context`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("upgrade invented correlation: count=%d err=%v", count, err)
	}
	duplicate, fresh, err := s.AcceptEvent(ctx, ep.TenantID, ep.ID, "legacy", []byte(`{"kept":true}`), "legacy", nil)
	if err != nil || fresh || duplicate.ID != e.ID {
		t.Fatal("upgrade changed legacy receipt", err)
	}
	lease, err := s.Claim(ctx, ep.TenantID, e.ID, "legacy-after-upgrade", time.Minute)
	if err != nil || lease.Event.TraceParent != "" {
		t.Fatalf("legacy claim correlation=%q err=%v", lease.Event.TraceParent, err)
	}
	if err = s.Finish(ctx, lease, store.AttemptResult{Outcome: "success", Status: 204}, nil); err != nil {
		t.Fatal(err)
	}
}
