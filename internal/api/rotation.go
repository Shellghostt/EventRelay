package api

import (
	"net/http"
	"time"

	"github.com/shellghostt/eventrelay/internal/auth"
)

func (s *server) rotateSecrets(w http.ResponseWriter, r *http.Request) {
	id, ok := inspectionID(w, r)
	if !ok {
		return
	}
	var req struct {
		Revision *int32 `json:"expected_revision"`
		Grace    *int   `json:"grace_seconds"`
	}
	if !decodeMutation(w, r, &req) {
		return
	}
	grace := 3600
	if req.Grace != nil {
		grace = *req.Grace
	}
	if req.Revision == nil || *req.Revision < 1 || grace < 300 || grace > 86400 {
		writeProblem(w, 422, "invalid-rotation", "Invalid rotation", "Provide an expected revision and a grace between 300 and 86400 seconds.")
		return
	}
	ingest, err := randomSecret()
	if err != nil {
		s.keyFailure(w, err)
		return
	}
	delivery, err := randomSecret()
	if err != nil {
		s.keyFailure(w, err)
		return
	}
	defer clear(ingest)
	defer clear(delivery)
	e, err := s.store.RotateSecrets(r.Context(), auth.TenantID(r.Context()), id, *req.Revision, time.Duration(grace)*time.Second, ingest, delivery)
	if err != nil {
		s.keyFailure(w, err)
		return
	}
	response := struct {
		endpointResponse
		PreviousExpiresAt *time.Time `json:"previous_expires_at"`
	}{toEndpointResponse(e, true), e.PreviousExpiresAt}
	inspectionJSON(w, 200, response)
}
