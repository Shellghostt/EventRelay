// Package worker coordinates Redis dispatch, PostgreSQL leases and HTTP attempts.
package worker

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"math/rand/v2"

	"github.com/google/uuid"
	"github.com/shellghostt/eventrelay/internal/delivery"
	"github.com/shellghostt/eventrelay/internal/observability"
	"github.com/shellghostt/eventrelay/internal/retry"
	"github.com/shellghostt/eventrelay/internal/store"
	"github.com/shellghostt/eventrelay/internal/stream"
)

type Worker struct {
	Store         *store.Store
	Stream        *stream.Stream
	Client        *delivery.Client
	Log           *slog.Logger
	Concurrency   int
	LeaseDuration time.Duration
	SweepInterval time.Duration
	// RetentionDays enables independent delivered-history maintenance when positive.
	// Production passes the validated configuration; zero disables it in embedders.
	RetentionDays int
	Tracing       *observability.Tracing
	// Policy schedules retries and recovery waits. retry.Default applies when
	// its schedule is unset; a shorter injected schedule is for tests only
	// (ADR 0005).
	Policy retry.Policy
	// RandFloat64 returns uniform [0,1) samples and must be safe for
	// concurrent use. The math/rand/v2 global source applies when nil.
	RandFloat64 func() float64
}

func (w *Worker) Run(ctx context.Context) error {
	if w.Concurrency < 1 || w.LeaseDuration <= 0 || w.SweepInterval <= 0 || w.RetentionDays < 0 || w.RetentionDays > 3650 {
		return errors.New("invalid worker configuration")
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); w.sweepLoop(ctx) }()
	if w.RetentionDays > 0 {
		wg.Add(1)
		go func() { defer wg.Done(); w.retentionLoop(ctx) }()
	}
	for i := 0; i < w.Concurrency; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); w.consume(ctx, uuid.NewString()) }()
	}
	wg.Wait()
	return nil
}

func (w *Worker) retentionLoop(ctx context.Context) {
	for ctx.Err() == nil {
		result, err := w.Store.PurgeDelivered(ctx, w.RetentionDays, store.RetentionBatchLimit, false)
		if err != nil {
			if ctx.Err() == nil {
				observability.RetentionRuns.WithLabelValues("error").Inc()
				w.logger().Warn("retention page failed; will retry")
			}
		} else {
			observability.RetentionRuns.WithLabelValues("success").Inc()
			observability.RetentionDeleted.Add(float64(result.Deleted))
			if result.Deleted > 0 {
				w.logger().Info("delivered history purged", "deleted", result.Deleted)
			}
		}
		if !wait(ctx, time.Minute) {
			return
		}
	}
}

func (w *Worker) logger() *slog.Logger {
	if w.Log != nil {
		return w.Log
	}
	return slog.Default()
}

// Resolve defaults locally so Run and direct or concurrent sweeps do not
// mutate shared worker configuration.
func (w *Worker) retryConfig() (retry.Policy, func() float64) {
	policy := w.Policy
	if policy.Waits == nil {
		policy = retry.Default
	}
	randFloat64 := w.RandFloat64
	if randFloat64 == nil {
		randFloat64 = rand.Float64
	}
	return policy, randFloat64
}

func wait(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (w *Worker) consume(ctx context.Context, id string) {
	log := w.logger()
	policy, randFloat64 := w.retryConfig()
	ensureGroup := true
	for ctx.Err() == nil {
		if ensureGroup {
			if err := w.Stream.Ensure(ctx); err != nil {
				if !wait(ctx, time.Second) {
					return
				}
				continue
			}
			ensureGroup = false
		}
		// A shared consumer avoids leaking a Redis consumer record for each crashed
		// process. PostgreSQL provides exclusivity, not the Redis consumer identity.
		messages, err := w.Stream.Read(ctx, "workers")
		if err != nil {
			// Recreate a group lost to a stream deletion/restart, but avoid a
			// redundant XGROUP CREATE round trip before every healthy delivery.
			ensureGroup = true
			if !wait(ctx, time.Second) {
				return
			}
			continue
		}
		for _, m := range messages {
			tenant, err1 := uuid.Parse(value(m.Values, "tenant_id"))
			event, err2 := uuid.Parse(value(m.Values, "event_id"))
			if err1 != nil || err2 != nil {
				_ = w.Stream.Ack(ctx, m.ID)
				continue
			}
			claimCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			lease, err := w.Store.Claim(claimCtx, tenant, event, id, w.LeaseDuration)
			cancel()
			if err != nil {
				if !errors.Is(err, store.ErrNotFound) {
					log.Warn("claim failed", "event_id", event)
				}
				_ = w.Stream.Ack(ctx, m.ID)
				continue
			}
			// Once leased, crash recovery is durable; no Redis pending entry is needed.
			_ = w.Stream.Ack(ctx, m.ID)
			attemptCtx, attemptSpan := w.Tracing.StartAttempt(ctx, lease.Event.TraceParent, event.String(), lease.Event.AttemptCount, lease.Event.ReplayCount)
			result := w.Client.Deliver(attemptCtx, lease)
			// Capture completion before any row-lock wait. Finish invokes this
			// calculation only after accepting the lease fences.
			completedAt := time.Now().UTC()
			decide := func() (retry.Decision, error) {
				return policy.Decide(retry.Input{
					Outcome:        result.Outcome,
					StatusCode:     result.Status,
					PolicyRejected: result.PolicyRejected,
					RetryAfter:     result.RetryAfter,
					FailedAttempt:  int(lease.Event.CycleAttemptCount),
					MaxAttempts:    int(lease.Event.CycleMaxAttempts),
					CompletedAt:    completedAt,
				}, randFloat64)
			}
			finishCtx, finishCancel := context.WithTimeout(context.Background(), 5*time.Second)
			err = w.Store.Finish(finishCtx, lease, result, decide)
			finishCancel()
			attemptSpan.End(result.Outcome, result.Status, err == nil)
			if err != nil {
				log.Warn("attempt completion not committed; lease recovery will retry", "event_id", event)
				continue
			}
			if lease.Endpoint.Ordered {
				w.wakeOrderedHead(ctx, lease.Event.TenantID, lease.Event.EndpointID)
			}
			log.Info("delivery attempt", "event_id", event, "attempt", lease.Event.AttemptCount, "outcome", result.Outcome, "status_code", result.Status, "duration_ms", result.Duration.Milliseconds())
		}
	}
}

func (w *Worker) wakeOrderedHead(ctx context.Context, tenant, endpoint uuid.UUID) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	due, err := w.Store.DueEndpoint(ctx, tenant, endpoint, w.SweepInterval)
	if err != nil {
		w.logger().Warn("ordered head wake deferred to sweep")
		return
	}
	for _, d := range due {
		if err := w.Stream.Publish(ctx, d); err != nil {
			w.logger().Warn("ordered head publication deferred to sweep")
		}
	}
}
func value(values map[string]any, key string) string { s, _ := values[key].(string); return s }

func (w *Worker) sweepLoop(ctx context.Context) {
	log := w.logger()
	for ctx.Err() == nil {
		if err := w.Sweep(ctx); err != nil && ctx.Err() == nil {
			log.Warn("sweep failed; will retry")
		}
		if !wait(ctx, w.SweepInterval) {
			return
		}
	}
}

// recoveryNext schedules the attempt after an interrupted one under the worker
// policy. No Retry-After exists: the attempt never produced a response.
func (w *Worker) recoveryNext(failedAttempt int) time.Time {
	policy, randFloat64 := w.retryConfig()
	completedAt := time.Now().UTC()
	wait, ok := policy.Wait(failedAttempt, randFloat64)
	if !ok {
		w.logger().Warn("no schedule entry for interrupted attempt; retrying immediately", "attempt", failedAttempt)
		return completedAt
	}
	return completedAt.Add(wait)
}

func (w *Worker) Sweep(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := w.Store.CleanupExpiredAdmission(ctx, 1000); err != nil {
		return err
	}
	if _, err := w.Store.RecoverExpiredAll(ctx, w.recoveryNext); err != nil {
		return err
	}
	if err := w.Stream.Ensure(ctx); err != nil {
		return err
	}
	// Remove abandoned Redis pending entries. Their event rows are republished below.
	if err := w.Stream.CleanPending(ctx, w.LeaseDuration); err != nil {
		return err
	}
	for {
		due, err := w.Store.DueAll(ctx, 256, w.SweepInterval)
		if err != nil {
			return err
		}
		for _, d := range due {
			if err := w.Stream.Publish(ctx, d); err != nil {
				return err
			}
		}
		if len(due) < 256 {
			return nil
		}
	}
}
