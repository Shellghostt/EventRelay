// Package api wires the HTTP surface of EventRelay.
package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/google/uuid"
	"github.com/shellghostt/eventrelay/internal/auth"
	"github.com/shellghostt/eventrelay/internal/config"
	"github.com/shellghostt/eventrelay/internal/ingest"
	"github.com/shellghostt/eventrelay/internal/observability"
	"github.com/shellghostt/eventrelay/internal/ratelimit"
	"github.com/shellghostt/eventrelay/internal/store"
)

// Deps is everything the router needs.
type Deps struct {
	Store     *store.Store
	Config    config.Config
	Log       *slog.Logger
	Publisher ingest.Publisher
	RedisPing func(context.Context) error
	Limiter   ratelimit.Limiter
	Tracing   *observability.Tracing
}

type server struct {
	store     *store.Store
	cfg       config.Config
	log       *slog.Logger
	redisPing func(context.Context) error
	cursorKey [32]byte
	sessions  *dashboardSessions
}

// NewRouter builds the complete handler tree.
//
// Route groups:
//   - /healthz, /readyz, /metrics: unauthenticated operational endpoints.
//   - /v1/endpoints (management): bearer token.
//   - /v1/endpoints/{id}/events (ingest): HMAC signature, no bearer token.
func NewRouter(d Deps) http.Handler {
	s := &server{store: d.Store, cfg: d.Config, log: d.Log, redisPing: d.RedisPing}
	s.cursorKey = sha256.Sum256([]byte("eventrelay-m4-cursor\x00" + d.Config.AdminToken))

	r := chi.NewRouter()
	// Keep the socket peer intact. Only explicitly trusted proxies may provide
	// X-Forwarded-For attribution in the separate client_ip log field.
	r.Use(middleware.RequestID)
	r.Use(s.observe)
	r.Use(middleware.Recoverer)
	r.Use(middleware.Timeout(30 * time.Second))

	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok\n"))
	})
	r.Get("/readyz", s.ready)
	r.Method(http.MethodGet, "/metrics", observability.MetricsHandler())

	ingestHandler := &ingest.Handler{
		Endpoints:       d.Store,
		Events:          d.Store,
		MaxPayloadBytes: d.Config.MaxPayloadBytes,
		Tolerance:       d.Config.SignatureTolerance,
		Now:             time.Now,
		Publisher:       d.Publisher,
		Limiter:         d.Limiter,
		Tracing:         d.Tracing,
	}
	r.Method(http.MethodPost, "/v1/endpoints/{id}/events", ingestHandler)

	r.Group(func(r chi.Router) {
		r.Use(s.requireManagement)
		r.Post("/v1/endpoints", s.createEndpoint)
		r.Get("/v1/endpoints", s.listEndpoints)
		r.Get("/v1/events", s.listEvents)
		r.Get("/v1/events/{id}", s.eventDetail)
		r.Get("/v1/events/{id}/attempts", s.attempts)
		r.Get("/v1/events/{id}/cycles", s.cycles)
		r.Post("/v1/events/{id}/replay", s.replay)
		r.Get("/v1/endpoints/{id}", s.endpointDetail)
		r.Get("/v1/endpoints/{id}/stats", s.endpointStats)
		r.Patch("/v1/endpoints/{id}", s.patchEndpoint)
		r.Post("/v1/endpoints/{id}/rotate-secrets", s.rotateSecrets)
		r.Post("/v1/api-keys", s.createAPIKey)
		r.Get("/v1/api-keys", s.listAPIKeys)
		r.Delete("/v1/api-keys/{id}", s.revokeAPIKey)
	})
	r.Group(func(r chi.Router) {
		r.Use(requireAdminToken(d.Config.AdminToken))
		r.Post("/v1/tenants", s.createTenant)
		r.Get("/v1/tenants", s.listTenants)
		r.Get("/v1/tenants/{id}", s.getTenant)
		r.Patch("/v1/tenants/{id}", s.patchTenant)
		r.Post("/v1/tenants/{id}/api-keys", s.createTenantKey)
	})

	s.mountDashboard(r)
	return r
}

func (s *server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := contextWithTimeout(r, 2*time.Second)
	defer cancel()

	if err := s.store.Ping(ctx); err != nil {
		s.log.Warn("readiness check failed", "error", err)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("not ready\n"))
		return
	}
	if s.redisPing != nil && s.redisPing(ctx) != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("redis unavailable; events remain durable\n"))
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ready\n"))
}

// requireAdminToken permits only bootstrap tenant lifecycle and recovery routes.
func requireAdminToken(token string) func(http.Handler) http.Handler {
	expected := []byte(token)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			header := r.Header.Get("Authorization")
			raw, ok := strings.CutPrefix(header, "Bearer ")
			if token == "" || strings.HasPrefix(token, "er_") || len(r.Header.Values("Authorization")) != 1 || !ok || subtle.ConstantTimeCompare([]byte(strings.TrimSpace(raw)), expected) != 1 {
				w.Header().Set("WWW-Authenticate", "Bearer")
				writeProblem(w, http.StatusUnauthorized, "unauthorized", "Unauthorized",
					"A valid bearer token is required.")
				return
			}
			p := auth.Principal{TenantID: uuid.MustParse(store.DefaultTenantID), TenantName: "Bootstrap tenant", Bootstrap: true}
			next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), p)))
		})
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (s *server) observe(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}

		next.ServeHTTP(rec, r)

		route := chi.RouteContext(r.Context()).RoutePattern()
		if route == "" {
			route = "unmatched"
		}
		elapsed := time.Since(start)

		observability.HTTPRequestsTotal.WithLabelValues(route, r.Method, statusClass(rec.status)).Inc()
		observability.HTTPRequestDuration.WithLabelValues(route).Observe(elapsed.Seconds())

		s.log.Info("http request",
			"method", r.Method,
			"route", route,
			"status", rec.status,
			"duration_ms", elapsed.Milliseconds(),
			"request_id", middleware.GetReqID(r.Context()),
			"remote_addr", r.RemoteAddr,
			"client_ip", clientIP(r, s.cfg.TrustedProxies),
		)
	})
}

func statusClass(code int) string {
	switch {
	case code >= 500:
		return "5xx"
	case code >= 400:
		return "4xx"
	case code >= 300:
		return "3xx"
	default:
		return "2xx"
	}
}
