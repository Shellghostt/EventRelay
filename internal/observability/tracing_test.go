package observability

import (
	"context"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/shellghostt/eventrelay/internal/config"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	coltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type heldExporter struct {
	started chan struct{}
	allow   chan struct{}
	once    sync.Once
	stops   atomic.Int32
}

func (e *heldExporter) ExportSpans(ctx context.Context, _ []sdktrace.ReadOnlySpan) error {
	e.once.Do(func() { close(e.started) })
	select {
	case <-e.allow:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (e *heldExporter) Shutdown(context.Context) error { e.stops.Add(1); return nil }

func testSampledSpan() sdktrace.ReadOnlySpan {
	return tracetest.SpanStub{SpanContext: parseCorrelation("00-11111111111111111111111111111111-2222222222222222-01")}.Snapshot()
}

func TestTraceQueueDropsWithoutBlockingAndShutdownDrainsReferences(t *testing.T) {
	e := &heldExporter{started: make(chan struct{}), allow: make(chan struct{})}
	p := newTraceProcessor(e, resource.Empty())
	defer p.cancel()
	span := testSampledSpan()
	for range traceBatchSize {
		p.OnEnd(span)
	}
	select {
	case <-e.started:
	case <-time.After(2 * time.Second):
		t.Fatal("export batch did not start")
	}
	start := time.Now()
	var before, after dto.Metric
	if err := TraceDropped.WithLabelValues("queue").Write(&before); err != nil {
		t.Fatal(err)
	}
	for range 10000 {
		p.OnEnd(span)
	}
	if time.Since(start) > time.Second || len(p.queue) != traceQueueSize {
		t.Fatalf("OnEnd blocked or queue escaped its bound: elapsed=%s queued=%d", time.Since(start), len(p.queue))
	}
	if err := TraceDropped.WithLabelValues("queue").Write(&after); err != nil || after.GetCounter().GetValue()-before.GetCounter().GetValue() < 9000 {
		t.Fatal("full-queue drops were not counted", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start = time.Now()
	_ = p.Shutdown(ctx)
	if time.Since(start) > time.Second {
		t.Fatal("shutdown ignored the flush deadline")
	}
	select {
	case <-p.done:
	case <-time.After(time.Second):
		t.Fatal("exporter goroutine leaked after cancellation")
	}
	if len(p.queue) != 0 || e.stops.Load() != 1 {
		t.Fatalf("shutdown retained spans or repeated exporter close: queued=%d stops=%d", len(p.queue), e.stops.Load())
	}
}

func TestTraceForceFlushHasFiniteDeadlineAndCanShutDown(t *testing.T) {
	e := &heldExporter{started: make(chan struct{}), allow: make(chan struct{})}
	p := newTraceProcessor(e, resource.Empty())
	p.OnEnd(testSampledSpan())
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := p.ForceFlush(ctx); err == nil || time.Since(start) > time.Second {
		t.Fatalf("blocked force flush err=%v elapsed=%s", err, time.Since(start))
	}
	close(e.allow)
	ctx2, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	if err := p.Shutdown(ctx2); err != nil {
		t.Fatal(err)
	}
	if err := p.Shutdown(ctx2); err != nil || e.stops.Load() != 1 {
		t.Fatalf("repeated shutdown err=%v stops=%d", err, e.stops.Load())
	}
}

func TestTraceExportUsesOnlyExplicitEndpointHeadersAndResource(t *testing.T) {
	requests := make(chan *coltrace.ExportTraceServiceRequest, 8)
	var bad atomic.Bool
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/traces" || r.Header.Get("Authorization") != "" || r.Header.Get("X-Secret") != "" || r.Header.Get("Content-Encoding") != "" {
			bad.Store(true)
		}
		data, err := io.ReadAll(io.LimitReader(r.Body, 128<<10+1))
		var req coltrace.ExportTraceServiceRequest
		if err != nil || proto.Unmarshal(data, &req) != nil {
			bad.Store(true)
		}
		requests <- &req
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(200)
	}))
	defer collector.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "Authorization=secret-token,X-Secret=secret-token")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", "Authorization=secret-token")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "private=secret-token")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://127.0.0.1:1/wrong")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_COMPRESSION", "gzip")
	cfg := config.Config{OTELExporter: "otlp-http", OTELEndpoint: collector.URL + "/v1/traces", OTELSampleRatio: 1}
	tracing, err := NewTracing(context.Background(), cfg, "eventrelay-api")
	if err != nil {
		t.Fatal(err)
	}
	ctx := trace.ContextWithRemoteSpanContext(context.Background(), parseCorrelation("00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbb-01"))
	ctx, ingest := tracing.StartIngest(ctx)
	parent := Correlation(ctx)
	ingest.SetEvent("11111111-2222-3333-4444-555555555555")
	ingest.End("accepted", 202, true)
	_, published := tracing.StartPublish(ctx, parent, "11111111-2222-3333-4444-555555555555")
	published.End("published", 0, true)
	if err = tracing.Close(); err != nil {
		t.Fatal(err)
	}
	if bad.Load() || strings.Contains(parent, "aaaaaaaaaaaaaaaa") {
		t.Fatal("ambient metadata or untrusted parent affected tracing")
	}
	count := 0
	for len(requests) > 0 {
		req := <-requests
		encoded, err := protojson.Marshal(req)
		if err != nil || strings.Contains(string(encoded), "secret-token") {
			t.Fatalf("ambient secret exported: %s err=%v", encoded, err)
		}
		for _, rs := range req.ResourceSpans {
			if len(rs.Resource.Attributes) != 1 || rs.Resource.Attributes[0].Key != "service.name" {
				t.Fatal("unbounded ambient resource attributes exported")
			}
			for _, scope := range rs.ScopeSpans {
				for _, span := range scope.Spans {
					count++
					if hex.EncodeToString(span.TraceId) != parent[3:35] || span.TraceState != "" || len(span.Events) != 0 || len(span.Links) != 0 || len(span.Attributes) > 8 {
						t.Fatal("trace correlation/privacy bounds failed")
					}
				}
			}
		}
	}
	if count != 2 {
		t.Fatalf("exported %d spans, want 2", count)
	}
}

func TestTraceExporterRejectsRedirectAndOversizedResponse(t *testing.T) {
	for _, mode := range []string{"redirect", "oversized", "unavailable", "blocked"} {
		t.Run(mode, func(t *testing.T) {
			var forwarded atomic.Int32
			release := make(chan struct{})
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { forwarded.Add(1); w.WriteHeader(200) }))
			defer target.Close()
			collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch mode {
				case "redirect":
					http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
				case "oversized":
					_, _ = io.WriteString(w, strings.Repeat("x", 128<<10))
				case "unavailable":
					w.WriteHeader(503)
				case "blocked":
					select {
					case <-r.Context().Done():
					case <-release:
					}
				}
			}))
			defer collector.Close()
			defer close(release)
			tracing, err := NewTracing(context.Background(), config.Config{OTELExporter: "otlp-http", OTELEndpoint: collector.URL + "/v1/traces", OTELSampleRatio: 1}, "eventrelay-worker")
			if err != nil {
				t.Fatal(err)
			}
			_, span := tracing.StartIngest(context.Background())
			span.End("accepted", 202, true)
			start := time.Now()
			if err = tracing.Close(); err == nil || time.Since(start) > 3*time.Second || forwarded.Load() != 0 {
				t.Fatalf("unbounded/accepted export mode=%s err=%v elapsed=%s forwarded=%d", mode, err, time.Since(start), forwarded.Load())
			}
		})
	}
}

func TestTraceSamplingAndDisabledCorrelation(t *testing.T) {
	e := &heldExporter{started: make(chan struct{}), allow: make(chan struct{})}
	close(e.allow)
	tracing := newTracing(e, 0, "eventrelay-api", nil)
	ctx, span := tracing.StartIngest(context.Background())
	parent := Correlation(ctx)
	span.End("accepted", 202, true)
	if len(parent) != 55 || parent[53:] != "00" {
		t.Fatalf("unsampled correlation=%q", parent)
	}
	if err := tracing.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-e.started:
		t.Fatal("unsampled span was exported")
	default:
	}
	workerExporter := &heldExporter{started: make(chan struct{}), allow: make(chan struct{})}
	close(workerExporter.allow)
	worker := newTracing(workerExporter, 1, "eventrelay-worker", nil)
	_, attempt := worker.StartAttempt(context.Background(), parent, "11111111-2222-3333-4444-555555555555", 1, 0)
	attempt.End("success", 204, true)
	if err := worker.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-workerExporter.started:
		t.Fatal("worker root sampling overrode an unsampled durable parent")
	default:
	}
	var disabled *Tracing
	ctx, span = disabled.StartIngest(context.Background())
	span.End("accepted", 202, true)
	if Correlation(ctx) != "" || disabled.Close() != nil {
		t.Fatal("disabled tracing created correlation")
	}
}
