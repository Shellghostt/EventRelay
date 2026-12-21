package api

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shellghostt/eventrelay/internal/auth"
	"github.com/shellghostt/eventrelay/internal/store"
)

func bootstrapMatches(value, expected string) bool {
	return expected != "" && !strings.HasPrefix(expected, "er_") && subtle.ConstantTimeCompare([]byte(value), []byte(expected)) == 1
}

func (s *server) credential(ctx context.Context, value string) (auth.Principal, error) {
	if err := ctx.Err(); err != nil {
		return auth.Principal{}, auth.ErrUnavailable
	}
	if bootstrapMatches(value, s.cfg.AdminToken) {
		return auth.Principal{TenantID: uuid.MustParse(store.DefaultTenantID), TenantName: "Bootstrap tenant", Bootstrap: true}, nil
	}
	prefix, ok := auth.Prefix(value)
	if !ok {
		return auth.Principal{}, auth.ErrInvalid
	}
	if s.store == nil {
		return auth.Principal{}, auth.ErrUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	k, err := s.store.APIKeyByPrefix(ctx, prefix)
	if errors.Is(err, store.ErrNotFound) {
		return auth.Principal{}, auth.ErrInvalid
	}
	if err != nil {
		return auth.Principal{}, auth.ErrUnavailable
	}
	defer clear(k.Hash)
	valid, err := auth.Verify(ctx, value, k.Hash)
	if errors.Is(err, auth.ErrBusy) {
		return auth.Principal{}, auth.ErrBusy
	}
	if errors.Is(err, auth.ErrInvalid) || (err == nil && !valid) {
		return auth.Principal{}, auth.ErrInvalid
	}
	if err != nil {
		return auth.Principal{}, auth.ErrUnavailable
	}
	// A revoke/disable committed during the KDF must still reject this request.
	err = s.store.ActiveAPIKey(ctx, k.TenantID, k.ID, true)
	if errors.Is(err, store.ErrNotFound) {
		return auth.Principal{}, auth.ErrInvalid
	}
	if err != nil {
		return auth.Principal{}, auth.ErrUnavailable
	}
	return auth.Principal{TenantID: k.TenantID, KeyID: k.ID, TenantName: k.TenantName, Prefix: k.Prefix}, nil
}

func credentialProblem(w http.ResponseWriter, err error) {
	if errors.Is(err, auth.ErrInvalid) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeProblem(w, 401, "unauthorized", "Unauthorized", "A valid management credential is required.")
		return
	}
	w.Header().Set("Retry-After", "1")
	writeProblem(w, 503, "authentication-unavailable", "Authentication unavailable", "Try the request again.")
}

func (s *server) requireManagement(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		values := r.Header.Values("Authorization")
		if len(values) != 1 {
			credentialProblem(w, auth.ErrInvalid)
			return
		}
		value, ok := strings.CutPrefix(values[0], "Bearer ")
		if !ok {
			credentialProblem(w, auth.ErrInvalid)
			return
		}
		p, err := s.credential(r.Context(), strings.TrimSpace(value))
		if err != nil {
			credentialProblem(w, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), p)))
	})
}

func (s *server) keyFailure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeProblem(w, 404, "not-found", "Not found", "No owned object exists with that id.")
	case errors.Is(err, store.ErrConflict):
		writeProblem(w, 409, "conflict", "Action rejected", "The revision, state or key capacity changed.")
	case errors.Is(err, auth.ErrBusy), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		credentialProblem(w, auth.ErrBusy)
	default:
		// Database diagnostics can contain secret-bearing tuples; never log them.
		if s.log != nil {
			s.log.Error("credential or tenant operation failed")
		}
		writeProblem(w, 500, "internal", "Internal error", "")
	}
}
