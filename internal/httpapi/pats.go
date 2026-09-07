package httpapi

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/auth"
	"github.com/SkyvisorInsights/skyvisor-api/internal/pats"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// requireOIDC restricts a route to callers who signed in interactively.
//
// Both delegated credential types are refused: a stolen PAT must not be able
// to mint or revoke tokens, and a delegated OAuth token must not be able to
// approve further grants, which would let a connector widen its own access or
// authorize another one. The check is an allowlist rather than a list of
// blocked methods so a credential type added later is refused by default.
func requireOIDC(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		principal, ok := auth.PrincipalFromContext(r.Context())
		if !ok || principal.Method != auth.MethodOIDC {
			writeError(w, http.StatusForbidden, "oidc_required", "Sign in on the web to manage access tokens")
			return
		}
		next(w, r)
	}
}

func listPATs(store pats.Store) http.HandlerFunc {
	return requireOIDC(func(w http.ResponseWriter, r *http.Request) {
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		items, err := store.List(r.Context(), account.ID)
		if err != nil {
			slog.ErrorContext(r.Context(), "list pats", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to list access tokens")
			return
		}
		if items == nil {
			items = []pats.Token{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": items})
	})
}

func createPAT(store pats.Store) http.HandlerFunc {
	return requireOIDC(func(w http.ResponseWriter, r *http.Request) {
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		principal, _ := auth.PrincipalFromContext(r.Context())
		var input struct {
			Name      string `json:"name"`
			ExpiresIn string `json:"expires_in,omitempty"`
		}
		if err := decodeJSON(w, r, &input); err != nil {
			return
		}
		input.Name = strings.TrimSpace(input.Name)
		if input.Name == "" || len(input.Name) > 80 {
			writeError(w, http.StatusUnprocessableEntity, "invalid_name", "Provide a name of 1 to 80 characters")
			return
		}
		var ttl time.Duration
		if input.ExpiresIn != "" {
			parsed, err := time.ParseDuration(input.ExpiresIn)
			if err != nil || parsed < time.Hour || parsed > 2*365*24*time.Hour {
				writeError(w, http.StatusUnprocessableEntity, "invalid_expiry", "expires_in must be a duration between 1h and 17520h")
				return
			}
			ttl = parsed
		}
		result, err := store.Create(r.Context(), pats.CreateInput{
			AccountID: account.ID,
			Issuer:    principal.Issuer,
			Subject:   principal.Subject,
			Name:      input.Name,
			TTL:       ttl,
		})
		if err != nil {
			slog.ErrorContext(r.Context(), "create pat", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to create the access token")
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{
			"token":     result.Token,
			"plaintext": result.Plaintext,
		})
	})
}

func revokePAT(store pats.Store) http.HandlerFunc {
	return requireOIDC(func(w http.ResponseWriter, r *http.Request) {
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		id := chi.URLParam(r, "id")
		if _, err := uuid.Parse(id); err != nil && !strings.HasPrefix(id, "pat-") {
			writeError(w, http.StatusUnprocessableEntity, "invalid_token_id", "Token ID must be a UUID")
			return
		}
		err := store.Revoke(r.Context(), account.ID, id)
		if errors.Is(err, pats.ErrNotFound) {
			writeError(w, http.StatusNotFound, "token_not_found", "Access token not found")
			return
		}
		if err != nil {
			slog.ErrorContext(r.Context(), "revoke pat", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to revoke the access token")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}
