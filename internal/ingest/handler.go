// Package ingest implements the signed event ingestion endpoint.
//
// The handler is deliberately independent of the router and the database so
// that it can be tested with a fake store: signature verification is the part
// that must never regress, and it is easiest to prove with a unit test.
package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/shellghostt/eventrelay/internal/httpx"
	"github.com/shellghostt/eventrelay/internal/observability"
	"github.com/shellghostt/eventrelay/internal/ratelimit"
	"github.com/shellghostt/eventrelay/internal/store"
	"github.com/shellghostt/eventrelay/pkg/hmacsign"
)

// EndpointLookup resolves an endpoint, including its secrets.
type EndpointLookup interface {
	EndpointByID(ctx context.Context, id uuid.UUID) (store.Endpoint, error)
}

// EventWriter persists a pending event.
type EventWriter interface {
	InsertEvent(ctx context.Context, tenantID, endpointID uuid.UUID, eventType string, payload []byte, idempotencyKey string) (store.Event, error)
}

type AtomicEventWriter interface {
	AcceptEvent(context.Context, uuid.UUID, uuid.UUID, string, []byte, string, func(context.Context) error) (store.Event, bool, error)
}

type rateLimited struct{ wait time.Duration }

func (e *rateLimited) Error() string { return "tenant ingestion rate exceeded" }

type Publisher interface {
	Publish(context.Context, store.Dispatch) error
}

// Handler serves POST /v1/endpoints/{id}/events.
type Handler struct {
	Endpoints       EndpointLookup
	Events          EventWriter
	MaxPayloadBytes int64
	Tolerance       time.Duration
	Now             func() time.Time
	Publisher       Publisher
	Limiter         ratelimit.Limiter
	Tracing         *observability.Tracing
}

const maxEventTypeLength = 200

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	defer func() {
		observability.IngestDuration.Observe(time.Since(start).Seconds())
	}()

	rawID := chi.URLParam(r, "id")
	endpointID, err := uuid.Parse(rawID)
	if err != nil {
		h.reject(w, http.StatusNotFound, "endpoint-not-found", "Endpoint not found",
			"No endpoint exists with that id.")
		return
	}

	maxPayload := h.MaxPayloadBytes
	if maxPayload <= 0 {
		maxPayload = 256 << 10
	}
	if !ingestBuffers.acquire(maxPayload) {
		observability.CapacityRejected.WithLabelValues("buffer").Inc()
		w.Header().Set("Retry-After", "1")
		h.reject(w, http.StatusTooManyRequests, "ingest-busy", "Ingest busy", "Retry after the indicated delay.")
		return
	}
	defer ingestBuffers.release(maxPayload)

	// Read the raw body first: the signature covers the exact bytes, so the
	// body must not be decoded or re-encoded before verification.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPayload+1))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			h.reject(w, http.StatusRequestEntityTooLarge, "payload-too-large", "Payload too large",
				"The event payload exceeds the configured limit.")
			return
		}
		h.reject(w, http.StatusBadRequest, "invalid-body", "Invalid body",
			"The request body could not be read.")
		return
	}
	if int64(len(body)) > maxPayload {
		h.reject(w, http.StatusRequestEntityTooLarge, "payload-too-large", "Payload too large",
			"The event payload exceeds the configured limit.")
		return
	}

	endpoint, err := h.Endpoints.EndpointByID(r.Context(), endpointID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			h.reject(w, http.StatusNotFound, "endpoint-not-found", "Endpoint not found",
				"No endpoint exists with that id.")
			return
		}
		h.reject(w, http.StatusInternalServerError, "internal", "Internal error", "")
		return
	}

	if !endpoint.Enabled {
		h.reject(w, http.StatusConflict, "endpoint-disabled", "Endpoint disabled",
			"This endpoint is disabled and does not accept events.")
		return
	}
	if endpoint.TenantDisabled {
		h.reject(w, 404, "endpoint-not-found", "Endpoint not found", "No endpoint exists with that id.")
		return
	}

	now := time.Now
	if h.Now != nil {
		now = h.Now
	}

	signatureHeader := r.Header.Get(hmacsign.HeaderName)
	if signatureHeader == "" {
		h.reject(w, http.StatusUnauthorized, "missing-signature", "Missing signature",
			"The "+hmacsign.HeaderName+" header is required.")
		return
	}

	if err := hmacsign.VerifyWithPrevious(endpoint.IngestSecret, endpoint.IngestSecretPrevious, signatureHeader, body, now(), h.Tolerance); err != nil {
		switch {
		case errors.Is(err, hmacsign.ErrExpired):
			h.reject(w, http.StatusUnauthorized, "expired-signature", "Expired signature",
				"The signature timestamp is outside the accepted tolerance.")
		case errors.Is(err, hmacsign.ErrMalformed):
			h.reject(w, http.StatusUnauthorized, "invalid-signature", "Invalid signature",
				"The signature header is malformed.")
		default:
			h.reject(w, http.StatusUnauthorized, "invalid-signature", "Invalid signature",
				"The signature does not match the request body.")
		}
		return
	}

	// Only after the signature is valid do we parse the payload.
	var probe map[string]json.RawMessage
	if len(body) == 0 {
		h.reject(w, http.StatusUnprocessableEntity, "invalid-payload", "Invalid payload",
			"The payload must be a JSON object.")
		return
	}
	if err := json.Unmarshal(body, &probe); err != nil || probe == nil {
		h.reject(w, http.StatusUnprocessableEntity, "invalid-payload", "Invalid payload",
			"The payload must be a JSON object.")
		return
	}

	eventType := strings.TrimSpace(r.Header.Get("X-Event-Type"))
	if eventType == "" {
		eventType = "event"
	}
	if len(eventType) > maxEventTypeLength {
		h.reject(w, http.StatusUnprocessableEntity, "invalid-event-type", "Invalid event type",
			"X-Event-Type must be at most 200 characters.")
		return
	}

	key := ""
	if values, exists := r.Header["Idempotency-Key"]; exists {
		if len(values) != 1 || len(values[0]) < 1 || len(values[0]) > 128 {
			h.reject(w, 400, "invalid-idempotency-key", "Invalid idempotency key", "Provide one nonempty printable key of at most 128 bytes.")
			return
		}
		key = values[0]
		for _, b := range []byte(key) {
			if b < 32 || b > 126 {
				h.reject(w, 400, "invalid-idempotency-key", "Invalid idempotency key", "Use printable ASCII.")
				return
			}
		}
	}
	traceCtx, span := h.Tracing.StartIngest(r.Context())
	r = r.WithContext(traceCtx)
	traceResult, traceCommitted := "rejected", false
	defer func() { span.End(traceResult, 0, traceCommitted) }()
	admit := func(ctx context.Context) error {
		if h.Limiter == nil {
			observability.RateLimitDegraded.Inc()
			return nil
		}
		rate, burst := endpoint.IngestRate, endpoint.IngestBurst
		if rate < 1 {
			rate = 500
		}
		if burst < 1 {
			burst = 1000
		}
		decision, err := h.Limiter.Allow(ctx, endpoint.TenantID, rate, burst)
		if err != nil {
			return err
		}
		if decision.Degraded {
			observability.RateLimitDegraded.Inc()
		}
		if !decision.Allowed {
			return &rateLimited{wait: decision.RetryAfter}
		}
		return nil
	}
	var event store.Event
	created := true
	if atomic, ok := h.Events.(AtomicEventWriter); ok {
		event, created, err = atomic.AcceptEvent(r.Context(), endpoint.TenantID, endpoint.ID, eventType, body, key, admit)
	} else {
		if key != "" {
			h.reject(w, 503, "admission-unavailable", "Admission unavailable", "The durable idempotency backend is required.")
			return
		}
		if err = admit(r.Context()); err == nil {
			event, err = h.Events.InsertEvent(r.Context(), endpoint.TenantID, endpoint.ID, eventType, body, "")
		}
	}
	if err != nil {
		var limited *rateLimited
		switch {
		case errors.Is(err, store.ErrSequenceExhausted):
			h.reject(w, 409, "ordering-exhausted", "Sequence exhausted", "The endpoint sequence has no remaining capacity.")
			return
		case errors.Is(err, store.ErrOrderingBusy):
			h.reject(w, 409, "ordering-active", "Ordering mode conflict", "The endpoint ordering mode changed. Retry the same admission key.")
			return
		case errors.Is(err, store.ErrCapacityExceeded):
			observability.CapacityRejected.WithLabelValues("durable").Inc()
			w.Header().Set("Retry-After", "1")
			h.reject(w, 429, "capacity-exceeded", "Pending capacity exceeded", "Retry after the indicated delay.")
			return
		case errors.As(err, &limited):
			seconds := int((limited.wait + time.Second - 1) / time.Second)
			if seconds < 1 {
				seconds = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(seconds))
			h.reject(w, 429, "rate-limited", "Rate limited", "Retry after the indicated delay.")
			return
		case errors.Is(err, store.ErrIdempotencyConflict):
			h.reject(w, 409, "idempotency-conflict", "Idempotency conflict", "This key was used for a different event request.")
			return
		case errors.Is(err, store.ErrNotFound):
			h.reject(w, 409, "endpoint-disabled", "Endpoint unavailable", "The endpoint no longer accepts events.")
			return
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			h.reject(w, 503, "admission-unavailable", "Admission unavailable", "Retry the request.")
			return
		}
		h.reject(w, http.StatusInternalServerError, "internal", "Internal error", "")
		return
	}

	result := "accepted"
	status := http.StatusAccepted
	if !created {
		result = "duplicate"
		status = http.StatusOK
	}
	span.SetEvent(event.ID.String())
	traceResult, traceCommitted = result, true
	observability.IngestTotal.WithLabelValues(result).Inc()
	if created && h.Publisher != nil {
		publishCtx, cancel := context.WithTimeout(r.Context(), 100*time.Millisecond)
		if err := h.Publisher.Publish(publishCtx, store.Dispatch{TenantID: event.TenantID, EventID: event.ID, TraceParent: event.TraceParent}); err != nil {
			observability.PublishFailures.Inc()
		}
		cancel()
	}
	httpx.JSON(w, status, map[string]any{
		"event_id": event.ID.String(),
		"status":   event.Status,
	})
}

func (h *Handler) reject(w http.ResponseWriter, status int, slug, title, detail string) {
	observability.IngestTotal.WithLabelValues("rejected").Inc()
	httpx.Writer(w, status, slug, title, detail)
}
