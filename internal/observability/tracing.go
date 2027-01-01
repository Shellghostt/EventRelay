package observability

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"time"

	"github.com/shellghostt/eventrelay/internal/config"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// Tracing owns one provider/exporter and does not modify global OTel state.
// A nil *Tracing is disabled and safe for all methods.
type Tracing struct {
	provider *sdktrace.TracerProvider
	tracer   trace.Tracer
	client   *http.Client
}

func NewTracing(ctx context.Context, cfg config.Config, service string) (*Tracing, error) {
	if cfg.OTELExporter == "" || cfg.OTELExporter == "none" {
		return nil, nil
	}
	if cfg.OTELExporter != "otlp-http" || math.IsNaN(cfg.OTELSampleRatio) || math.IsInf(cfg.OTELSampleRatio, 0) || cfg.OTELSampleRatio < 0 || cfg.OTELSampleRatio > 1 {
		return nil, errors.New("invalid tracing configuration")
	}
	if service != "eventrelay-api" && service != "eventrelay-worker" {
		return nil, errors.New("invalid tracing service identity")
	}
	if err := config.ValidateTraceEndpoint(cfg.OTELEndpoint); err != nil {
		return nil, err
	}
	client := &http.Client{
		Timeout:       500 * time.Millisecond,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			Proxy: nil, DisableCompression: true,
			DialContext:         (&net.Dialer{Timeout: 500 * time.Millisecond, KeepAlive: 30 * time.Second}).DialContext,
			TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout: 500 * time.Millisecond, ResponseHeaderTimeout: 500 * time.Millisecond,
			MaxIdleConns: 2, MaxIdleConnsPerHost: 2, MaxConnsPerHost: 2, IdleConnTimeout: 30 * time.Second,
		},
	}
	exporter, err := otlptracehttp.New(ctx,
		otlptracehttp.WithEndpointURL(cfg.OTELEndpoint),
		otlptracehttp.WithHeaders(map[string]string{}),
		otlptracehttp.WithCompression(otlptracehttp.NoCompression),
		otlptracehttp.WithEncoding(otlptracehttp.EncodingProtobuf),
		otlptracehttp.WithTimeout(500*time.Millisecond),
		otlptracehttp.WithRetry(otlptracehttp.RetryConfig{Enabled: false}),
		otlptracehttp.WithMaxRequestSize(128<<10),
		otlptracehttp.WithMaxResponseSize(64<<10),
		otlptracehttp.WithHTTPClient(client),
	)
	if err != nil {
		client.CloseIdleConnections()
		return nil, errors.New("initialize tracing exporter")
	}
	return newTracing(exporter, cfg.OTELSampleRatio, service, client), nil
}

func newTracing(exporter sdktrace.SpanExporter, ratio float64, service string, client *http.Client) *Tracing {
	res := resource.NewSchemaless(attribute.String("service.name", service))
	p := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))),
		sdktrace.WithResource(res),
		sdktrace.WithRawSpanLimits(sdktrace.SpanLimits{AttributeValueLengthLimit: 128, AttributeValueDepthLimit: 1, AttributeCountLimit: 8}),
		sdktrace.WithSpanProcessor(newTraceProcessor(exporter, res)),
	)
	return &Tracing{provider: p, tracer: p.Tracer("eventrelay"), client: client}
}

// Close flushes best-effort without depending on the canceled business context.
func (t *Tracing) Close() error {
	if t == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := t.provider.Shutdown(ctx)
	if t.client != nil {
		t.client.CloseIdleConnections()
	}
	return err
}

type correlationKey struct{}

// Correlation returns only the private local-ingest value, not arbitrary caller
// span context, HTTP headers, baggage or a process-global propagator.
func Correlation(ctx context.Context) string {
	value, _ := ctx.Value(correlationKey{}).(string)
	return value
}

type TraceSpan struct{ span trace.Span }

func (t *Tracing) StartIngest(ctx context.Context) (context.Context, TraceSpan) {
	if t == nil {
		return ctx, TraceSpan{}
	}
	ctx, span := t.tracer.Start(ctx, "eventrelay.ingest", trace.WithNewRoot(), trace.WithSpanKind(trace.SpanKindServer))
	sc := span.SpanContext()
	parent := ""
	if sc.IsValid() {
		parent = fmt.Sprintf("00-%s-%s-%02x", sc.TraceID(), sc.SpanID(), byte(sc.TraceFlags()&trace.FlagsSampled))
	}
	return context.WithValue(ctx, correlationKey{}, parent), TraceSpan{span: span}
}

func (t *Tracing) StartPublish(ctx context.Context, parent, event string) (context.Context, TraceSpan) {
	return t.startEvent(ctx, parent, event, "eventrelay.publish", trace.SpanKindProducer)
}

func (t *Tracing) StartAttempt(ctx context.Context, parent, event string, attempt, replay int32) (context.Context, TraceSpan) {
	ctx, span := t.startEvent(ctx, parent, event, "eventrelay.attempt", trace.SpanKindConsumer)
	if span.span != nil {
		span.span.SetAttributes(attribute.Int64("eventrelay.attempt", int64(attempt)), attribute.Int64("eventrelay.replay", int64(replay)))
	}
	return ctx, span
}

func (t *Tracing) startEvent(ctx context.Context, parent, event, name string, kind trace.SpanKind) (context.Context, TraceSpan) {
	if t == nil {
		return ctx, TraceSpan{}
	}
	options := []trace.SpanStartOption{trace.WithSpanKind(kind)}
	if sc := parseCorrelation(parent); sc.IsValid() {
		ctx = trace.ContextWithRemoteSpanContext(ctx, sc)
	} else {
		options = append(options, trace.WithNewRoot())
	}
	ctx, span := t.tracer.Start(ctx, name, options...)
	out := TraceSpan{span: span}
	out.SetEvent(event)
	return ctx, out
}

func parseCorrelation(parent string) trace.SpanContext {
	if len(parent) != 55 || parent[:3] != "00-" || parent[35] != '-' || parent[52] != '-' || (parent[53:] != "00" && parent[53:] != "01") {
		return trace.SpanContext{}
	}
	tid, err := trace.TraceIDFromHex(parent[3:35])
	if err != nil {
		return trace.SpanContext{}
	}
	sid, err := trace.SpanIDFromHex(parent[36:52])
	if err != nil {
		return trace.SpanContext{}
	}
	flags := trace.TraceFlags(0)
	if parent[54] == '1' {
		flags = trace.FlagsSampled
	}
	return trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: flags, Remote: true})
}

func (s TraceSpan) SetEvent(event string) {
	if s.span != nil {
		s.span.SetAttributes(attribute.String("event_id", event))
	}
}

// End accepts only fixed outcome values and numeric observations. Never attach
// backend errors, response bodies, credentials, headers or destination strings.
func (s TraceSpan) End(outcome string, status int, committed bool) {
	if s.span == nil {
		return
	}
	switch outcome {
	case "accepted", "duplicate", "rejected", "published", "publish_failed", "success", "retryable", "non_retryable", "network", "timeout":
	default:
		outcome = "unknown"
	}
	s.span.SetAttributes(attribute.String("eventrelay.outcome", outcome), attribute.Bool("eventrelay.committed", committed), attribute.Int("http.response.status_code", status))
	if !committed || (outcome != "accepted" && outcome != "duplicate" && outcome != "published" && outcome != "success") {
		s.span.SetStatus(codes.Error, "operation_failed")
	}
	s.span.End()
}
