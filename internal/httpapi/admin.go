package httpapi

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/go-chi/chi/v5"
)

// minAdminTokenLength is the shortest admin token the router will mount a route
// for. The endpoint grants paid plans, so a token short enough to guess is worse
// than no endpoint: refusing to mount turns a weak configuration into an obvious
// 404 on first use rather than a quiet weakness.
const minAdminTokenLength = 32

// adminTokenUsable reports whether an admin token is configured and long enough
// to protect the routes it guards.
func adminTokenUsable(token string) bool {
	return len(strings.TrimSpace(token)) >= minAdminTokenLength
}

// authorizeAdmin compares the request's bearer token against the configured
// admin token in constant time.
//
// This sits outside the OIDC-authenticated group deliberately. A user identity
// token must never be accepted here, or any signed-in account could grant itself
// a paid plan.
func authorizeAdmin(request *http.Request, token string) bool {
	header := strings.TrimSpace(request.Header.Get("Authorization"))
	presented, found := strings.CutPrefix(header, "Bearer ")
	if !found {
		return false
	}
	presented = strings.TrimSpace(presented)
	return subtle.ConstantTimeCompare([]byte(presented), []byte(token)) == 1
}

// parseAdminPlan maps a request body to a known plan. Anything unrecognised is
// rejected rather than defaulted: defaulting here would silently grant or revoke.
func parseAdminPlan(body []byte) (domain.Plan, error) {
	var payload struct {
		Plan string `json:"plan"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", errors.New("body is not valid JSON")
	}
	switch domain.Plan(strings.ToLower(strings.TrimSpace(payload.Plan))) {
	case domain.PlanFree:
		return domain.PlanFree, nil
	case domain.PlanPro:
		return domain.PlanPro, nil
	case domain.PlanBusiness:
		return domain.PlanBusiness, nil
	default:
		return "", errors.New("plan must be one of free, pro, business")
	}
}

// setAccountPlan grants or revokes a plan by hand.
//
// Business has no Stripe price of its own: checkout carries a single price and
// it is Pro's. Until that changes, Business is sales-led and this is how a
// closed deal is applied. Free and Pro are accepted too so a mistaken grant can
// be undone without a database session.
func setAccountPlan(accountsStore accounts.Store, adminToken string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !authorizeAdmin(r, adminToken) {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid admin token is required")
			return
		}

		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<16))
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_body", "Unable to read request body")
			return
		}
		plan, err := parseAdminPlan(body)
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, "invalid_plan", err.Error())
			return
		}

		accountID := chi.URLParam(r, "id")
		existing, err := accountsStore.Get(r.Context(), accountID)
		if err != nil {
			writeError(w, http.StatusNotFound, "not_found", "No such account")
			return
		}

		// Preserve the Stripe identifiers. Clearing them would strand a live
		// subscription: a later portal or webhook event could no longer be
		// matched back to this account.
		updated, err := accountsStore.SetPlan(r.Context(), accountID, plan, existing.StripeCustomerID, existing.StripeSubscriptionID)
		if err != nil {
			slog.ErrorContext(r.Context(), "admin set plan", "error", err, "account_id", accountID)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to update the plan")
			return
		}

		// Nothing else in the system records who changed a plan, and a plan
		// granted by hand is exactly the one someone will need to account for
		// later. The token itself is never logged.
		slog.InfoContext(r.Context(), "admin set plan",
			"account_id", accountID, "previous_plan", existing.Plan, "new_plan", plan)

		writeJSON(w, http.StatusOK, map[string]any{
			"account":      updated,
			"entitlements": updated.Entitlements(0),
		})
	}
}
