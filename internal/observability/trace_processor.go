package observability

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

const (
	traceQueueSize = 512
	traceBatchSize = 64
	traceBatchWait = 200 * time.Millisecond
)

type flushRequest struct {
	ctx  context.Context
	done chan error
}

// traceProcessor has one exporter goroutine and never blocks OnEnd. Shutdown
// closes admission under the same lock used by OnEnd, then drains a finite page.
type traceProcessor struct {
	exporter     sdktrace.SpanExporter
	resource     *resource.Resource
	queue        chan sdktrace.ReadOnlySpan
	flush        chan flushRequest
	stop         chan struct{}
	done         chan struct{}
	ctx          context.Context
	cancel       context.CancelFunc
	once         sync.Once
	mu           sync.RWMutex
	closed       bool
	closeErr     error // written before closing done, read only after done
	dropped      atomic.Uint64
	failures     uint64 // exporter goroutine only, including report state below
	warnAt       time.Time
	lastDropped  uint64
	lastFailures uint64
}

func newTraceProcessor(exporter sdktrace.SpanExporter, res *resource.Resource) *traceProcessor {
	ctx, cancel := context.WithCancel(context.Background())
	p := &traceProcessor{exporter: exporter, resource: res, queue: make(chan sdktrace.ReadOnlySpan, traceQueueSize), flush: make(chan flushRequest), stop: make(chan struct{}), done: make(chan struct{}), ctx: ctx, cancel: cancel}
	go p.run()
	return p
}

func (*traceProcessor) OnStart(context.Context, sdktrace.ReadWriteSpan) {}

func (p *traceProcessor) OnEnd(span sdktrace.ReadOnlySpan) {
	if span == nil || !span.SpanContext().IsSampled() {
		return
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.closed {
		p.dropped.Add(1)
		TraceDropped.WithLabelValues("shutdown").Inc()
		return
	}
	// WithResource merges ambient SDK keys in v1.48. Replace the exported
	// resource at this boundary instead of assuming provider options remove them.
	span = privateResourceSpan{ReadOnlySpan: span, resource: p.resource}
	select {
	case p.queue <- span:
	default:
		p.dropped.Add(1)
		TraceDropped.WithLabelValues("queue").Inc()
	}
}

type privateResourceSpan struct {
	sdktrace.ReadOnlySpan
	resource *resource.Resource
}

func (s privateResourceSpan) Resource() *resource.Resource { return s.resource }

func (p *traceProcessor) Shutdown(ctx context.Context) error {
	p.once.Do(func() {
		p.mu.Lock()
		p.closed = true
		close(p.stop)
		p.mu.Unlock()
	})
	// Cancel an in-progress HTTP export as soon as the caller's flush budget
	// expires; no separate goroutine is created per span or per export.
	stopCancel := context.AfterFunc(ctx, p.cancel)
	defer stopCancel()
	select {
	case <-p.done:
		return p.closeErr
	case <-ctx.Done():
		p.cancel()
		return ctx.Err()
	}
}

func (p *traceProcessor) ForceFlush(ctx context.Context) error {
	req := flushRequest{ctx: ctx, done: make(chan error, 1)}
	select {
	case p.flush <- req:
	case <-p.stop:
		select {
		case <-p.done:
			return p.closeErr
		case <-ctx.Done():
			return ctx.Err()
		}
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-req.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *traceProcessor) run() {
	defer close(p.done)
	defer p.cancel()
	timer := time.NewTicker(traceBatchWait)
	defer timer.Stop()
	batch := make([]sdktrace.ReadOnlySpan, 0, traceBatchSize)
	for {
		select {
		case span := <-p.queue:
			batch = append(batch, span)
			if len(batch) == traceBatchSize {
				_ = p.export(p.ctx, batch)
				clear(batch)
				batch = batch[:0]
			}
		case <-timer.C:
			_ = p.export(p.ctx, batch)
			clear(batch)
			batch = batch[:0]
			p.report(false)
		case req := <-p.flush:
			req.done <- p.drain(req.ctx, &batch)
		case <-p.stop:
			p.closeErr = p.drain(p.ctx, &batch)
			ctx, cancel := context.WithTimeout(p.ctx, time.Second)
			if err := p.exporter.Shutdown(ctx); err != nil {
				p.closeErr = errors.New("tracing exporter shutdown incomplete")
			}
			cancel()
			p.report(true)
			return
		}
	}
}

// drain snapshots queue length, so ForceFlush cannot chase continuous producers.
func (p *traceProcessor) drain(ctx context.Context, batch *[]sdktrace.ReadOnlySpan) error {
	remaining := len(p.queue)
	var result error
	for remaining > 0 {
		*batch = append(*batch, <-p.queue)
		remaining--
		if len(*batch) == traceBatchSize {
			if err := p.export(ctx, *batch); err != nil {
				result = err
			}
			clear(*batch)
			*batch = (*batch)[:0]
		}
	}
	if err := p.export(ctx, *batch); err != nil {
		result = err
	}
	clear(*batch)
	*batch = (*batch)[:0]
	return result
}

func (p *traceProcessor) export(ctx context.Context, batch []sdktrace.ReadOnlySpan) error {
	if len(batch) == 0 {
		return nil
	}
	if ctx.Err() != nil || p.ctx.Err() != nil {
		p.dropped.Add(uint64(len(batch)))
		TraceDropped.WithLabelValues("shutdown").Add(float64(len(batch)))
		return context.Canceled
	}
	exportCtx, cancel := context.WithTimeout(ctx, time.Second)
	stopCancel := context.AfterFunc(p.ctx, cancel)
	err := p.exporter.ExportSpans(exportCtx, batch)
	stopCancel()
	cancel()
	if err != nil {
		p.failures++
		p.dropped.Add(uint64(len(batch)))
		TraceExportFailures.Inc()
		TraceDropped.WithLabelValues("export").Add(float64(len(batch)))
		p.report(false)
		return errors.New("tracing export failed")
	}
	TraceExported.Add(float64(len(batch)))
	return nil
}

// Shipped workers have no metrics listener. Report aggregate loss at most once
// per minute (plus a final changed summary), without any collector error text.
func (p *traceProcessor) report(final bool) {
	dropped := p.dropped.Load()
	if dropped == p.lastDropped && p.failures == p.lastFailures {
		return
	}
	now := time.Now()
	if !final && !p.warnAt.IsZero() && now.Sub(p.warnAt) < time.Minute {
		return
	}
	slog.Warn("tracing telemetry dropped", "dropped", dropped, "failed_batches", p.failures)
	p.warnAt, p.lastDropped, p.lastFailures = now, dropped, p.failures
}
