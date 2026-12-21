package api

import (
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/shellghostt/eventrelay/internal/auth"
	"github.com/shellghostt/eventrelay/internal/store"
)

func publicLabel(value string, required bool) bool {
	if len(value) > 128 || !utf8.ValidString(value) || (required && value == "") {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func validTenantLimits(rate, burst, concurrency int) bool {
	return rate >= 1 && rate <= 100000 && burst >= 1 && burst <= 100000 && concurrency >= 1 && concurrency <= 1000
}

func (s *server) createTenant(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name                string `json:"name"`
		IngestRate          *int   `json:"ingest_rate"`
		IngestBurst         *int   `json:"ingest_burst"`
		DeliveryConcurrency *int   `json:"delivery_concurrency"`
	}
	if !decodeMutation(w, r, &req) {
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	rate, burst, concurrency := 500, 1000, 50
	if req.IngestRate != nil {
		rate = *req.IngestRate
	}
	if req.IngestBurst != nil {
		burst = *req.IngestBurst
	}
	if req.DeliveryConcurrency != nil {
		concurrency = *req.DeliveryConcurrency
	}
	if !publicLabel(req.Name, true) || !validTenantLimits(rate, burst, concurrency) {
		writeProblem(w, 422, "invalid-tenant", "Invalid tenant", "Provide a bounded public name and valid tenant limits.")
		return
	}
	key, err := auth.Generate(r.Context())
	if err != nil {
		s.keyFailure(w, err)
		return
	}
	defer clear(key.Hash)
	t, k, err := s.store.CreateTenant(r.Context(), req.Name, rate, burst, concurrency, store.NewAPIKey{Prefix: key.Prefix, Hash: key.Hash, Label: "bootstrap"})
	if err != nil {
		s.keyFailure(w, err)
		return
	}
	inspectionJSON(w, 201, map[string]any{"tenant": t, "api_key": k, "value": key.Value})
}

func (s *server) getTenant(w http.ResponseWriter, r *http.Request) {
	id, ok := inspectionID(w, r)
	if !ok {
		return
	}
	t, err := s.store.TenantByID(r.Context(), id)
	if err != nil {
		s.keyFailure(w, err)
		return
	}
	inspectionJSON(w, 200, t)
}

func (s *server) patchTenant(w http.ResponseWriter, r *http.Request) {
	id, ok := inspectionID(w, r)
	if !ok {
		return
	}
	var req struct {
		Revision            *int32 `json:"expected_revision"`
		Enabled             *bool  `json:"enabled"`
		IngestRate          *int   `json:"ingest_rate"`
		IngestBurst         *int   `json:"ingest_burst"`
		DeliveryConcurrency *int   `json:"delivery_concurrency"`
	}
	if !decodeMutation(w, r, &req) {
		return
	}
	if req.Revision == nil || *req.Revision <= 0 || (req.Enabled == nil && req.IngestRate == nil && req.IngestBurst == nil && req.DeliveryConcurrency == nil) {
		writeProblem(w, 422, "invalid-patch", "Invalid update", "Provide an expected revision and at least one setting.")
		return
	}
	rate, burst, concurrency := 500, 1000, 50
	if req.IngestRate != nil {
		rate = *req.IngestRate
	}
	if req.IngestBurst != nil {
		burst = *req.IngestBurst
	}
	if req.DeliveryConcurrency != nil {
		concurrency = *req.DeliveryConcurrency
	}
	if !validTenantLimits(rate, burst, concurrency) {
		writeProblem(w, 422, "invalid-limits", "Invalid limits", "Provide positive bounded tenant limits.")
		return
	}
	t, err := s.store.UpdateTenant(r.Context(), id, store.TenantPatch{Revision: *req.Revision, Enabled: req.Enabled, IngestRate: req.IngestRate, IngestBurst: req.IngestBurst, DeliveryConcurrency: req.DeliveryConcurrency})
	if err != nil {
		s.keyFailure(w, err)
		return
	}
	inspectionJSON(w, 200, t)
}

func (s *server) createAPIKey(w http.ResponseWriter, r *http.Request) {
	s.createKeyForTenant(w, r, auth.TenantID(r.Context()))
}
func (s *server) createTenantKey(w http.ResponseWriter, r *http.Request) {
	id, ok := inspectionID(w, r)
	if ok {
		s.createKeyForTenant(w, r, id)
	}
}

func (s *server) createKeyForTenant(w http.ResponseWriter, r *http.Request, tenant uuid.UUID) {
	var req struct {
		Label string `json:"label"`
	}
	if !decodeMutation(w, r, &req) {
		return
	}
	req.Label = strings.TrimSpace(req.Label)
	if !publicLabel(req.Label, false) {
		writeProblem(w, 422, "invalid-label", "Invalid label", "Use bounded public label metadata.")
		return
	}
	generated, err := auth.Generate(r.Context())
	if err != nil {
		s.keyFailure(w, err)
		return
	}
	defer clear(generated.Hash)
	k, err := s.store.CreateAPIKey(r.Context(), tenant, store.NewAPIKey{Prefix: generated.Prefix, Hash: generated.Hash, Label: req.Label})
	if err != nil {
		s.keyFailure(w, err)
		return
	}
	inspectionJSON(w, 201, map[string]any{"api_key": k, "value": generated.Value})
}

func (s *server) revokeAPIKey(w http.ResponseWriter, r *http.Request) {
	id, ok := inspectionID(w, r)
	if !ok {
		return
	}
	if err := s.store.RevokeAPIKey(r.Context(), auth.TenantID(r.Context()), id); err != nil {
		s.keyFailure(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) metadataPage(w http.ResponseWriter, r *http.Request) (int, *store.Cursor, string, bool) {
	for name, values := range r.URL.Query() {
		if (name != "limit" && name != "cursor") || len(values) != 1 {
			writeProblem(w, 422, "invalid-query", "Invalid query", "Use only one limit and cursor value.")
			return 0, nil, "", false
		}
	}
	limit, ok := requestedLimit(w, r)
	if !ok {
		return 0, nil, "", false
	}
	scope := cursorScope(r.URL.Path, auth.TenantID(r.Context()), nil)
	encoded, err := s.decodeBoundCursor(r.URL.Query().Get("cursor"), scope)
	var before *store.Cursor
	if err == nil {
		before, err = decodeCursor(encoded)
	}
	if err != nil {
		writeProblem(w, 422, "invalid-cursor", "Invalid cursor", "Use this route's returned cursor.")
		return 0, nil, "", false
	}
	return limit, before, scope, true
}

func (s *server) nextMetadataCursor(scope string, next *store.Cursor) *string {
	if next == nil {
		return nil
	}
	encoded := s.encodeBoundCursor(scope, encodeCursor(*next))
	return &encoded
}

func (s *server) listTenants(w http.ResponseWriter, r *http.Request) {
	limit, before, scope, ok := s.metadataPage(w, r)
	if !ok {
		return
	}
	items, next, err := s.store.ListTenants(r.Context(), limit, before)
	if err != nil {
		s.keyFailure(w, err)
		return
	}
	inspectionJSON(w, 200, map[string]any{"tenants": items, "next_cursor": s.nextMetadataCursor(scope, next)})
}

func (s *server) listAPIKeys(w http.ResponseWriter, r *http.Request) {
	limit, before, scope, ok := s.metadataPage(w, r)
	if !ok {
		return
	}
	items, next, err := s.store.ListAPIKeys(r.Context(), auth.TenantID(r.Context()), limit, before)
	if err != nil {
		s.keyFailure(w, err)
		return
	}
	inspectionJSON(w, 200, map[string]any{"api_keys": items, "next_cursor": s.nextMetadataCursor(scope, next)})
}
