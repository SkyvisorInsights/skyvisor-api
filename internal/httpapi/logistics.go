package httpapi

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/aviation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/services"
	"github.com/SkyvisorInsights/skyvisor-api/internal/teams"
)

func logisticsOverviewHandler(flights aviation.Source) http.HandlerFunc {
	engine := services.NewLogistics(flights)
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		ents := account.Entitlements(0)
		if !ents.CanAccessLogistics {
			writeJSON(w, http.StatusPaymentRequired, map[string]any{
				"error": map[string]string{
					"code":    "logistics_requires_business",
					"message": "Logistics and cargo workspace requires a Business plan.",
				},
				"entitlements": ents,
			})
			return
		}
		q := domain.LogisticsQuery{
			Airline: r.URL.Query().Get("airline"),
			Airport: r.URL.Query().Get("airport"),
		}
		if raw := r.URL.Query().Get("limit"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil {
				q.Limit = n
			}
		}
		overview, err := engine.Overview(r.Context(), q)
		if err != nil {
			slog.ErrorContext(r.Context(), "logistics overview", "error", err)
			writeError(w, http.StatusBadGateway, "provider_error", "Unable to load logistics overview")
			return
		}
		writeJSON(w, http.StatusOK, overview)
	}
}

func createTeamHandler(store teams.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if store == nil {
			writeError(w, http.StatusServiceUnavailable, "teams_unavailable", "Teams are not configured")
			return
		}
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		if !account.Entitlements(0).CanTeamShare {
			writeJSON(w, http.StatusPaymentRequired, map[string]any{
				"error": map[string]string{
					"code":    "team_requires_business",
					"message": "Team workspaces require a Business plan.",
				},
				"entitlements": account.Entitlements(0),
			})
			return
		}
		var input domain.CreateTeam
		if r.Body != nil && r.ContentLength != 0 {
			if err := decodeJSON(w, r, &input); err != nil {
				return
			}
		}
		team, err := store.Create(r.Context(), account.ID, strings.TrimSpace(input.Name))
		switch {
		case errors.Is(err, teams.ErrAlreadyOwnsTeam), errors.Is(err, teams.ErrAlreadyMember):
			writeError(w, http.StatusConflict, "team_exists", "This account already belongs to a team")
		case err != nil:
			slog.ErrorContext(r.Context(), "create team", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to create team")
		default:
			writeJSON(w, http.StatusCreated, team)
		}
	}
}

func getTeamHandler(store teams.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if store == nil {
			writeError(w, http.StatusServiceUnavailable, "teams_unavailable", "Teams are not configured")
			return
		}
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		team, err := store.GetByAccount(r.Context(), account.ID)
		if errors.Is(err, teams.ErrNotFound) {
			writeError(w, http.StatusNotFound, "team_not_found", "No team for this account")
			return
		}
		if err != nil {
			slog.ErrorContext(r.Context(), "get team", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to load team")
			return
		}
		writeJSON(w, http.StatusOK, team)
	}
}

func joinTeamHandler(store teams.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if store == nil {
			writeError(w, http.StatusServiceUnavailable, "teams_unavailable", "Teams are not configured")
			return
		}
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		var input domain.JoinTeam
		if err := decodeJSON(w, r, &input); err != nil {
			return
		}
		team, err := store.Join(r.Context(), account.ID, input.InviteCode)
		switch {
		case errors.Is(err, teams.ErrInvalidInvite):
			writeError(w, http.StatusUnprocessableEntity, "invalid_invite", "Invite code is invalid")
		case errors.Is(err, teams.ErrAlreadyMember):
			writeError(w, http.StatusConflict, "already_member", "Already a member of a team")
		case errors.Is(err, teams.ErrSeatLimit):
			writeError(w, http.StatusConflict, "seat_limit", "Team has reached its seat limit")
		case err != nil:
			slog.ErrorContext(r.Context(), "join team", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to join team")
		default:
			writeJSON(w, http.StatusOK, team)
		}
	}
}
