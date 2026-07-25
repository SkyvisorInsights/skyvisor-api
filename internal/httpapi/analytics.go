package httpapi

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/aviation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/services"
)

func analyticsHandler(source aviation.Source) http.HandlerFunc {
	analytics := services.NewAnalytics(source)
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		q := parseAnalyticsQuery(r)
		report, err := analytics.BuildReport(r.Context(), account.Plan, q)
		if writeAnalyticsErr(w, r, err) {
			return
		}
		writeJSON(w, http.StatusOK, report)
	}
}

func analyticsExportHandler(source aviation.Source) http.HandlerFunc {
	analytics := services.NewAnalytics(source)
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		ents := account.Entitlements(0)
		if !ents.CanExportAnalytics {
			writeJSON(w, http.StatusPaymentRequired, map[string]any{
				"error": map[string]string{
					"code":    "export_requires_pro",
					"message": "CSV analytics export is available on Pro. Upgrade to unlock exports.",
				},
				"entitlements": ents,
			})
			return
		}
		q := parseAnalyticsQuery(r)
		report, err := analytics.BuildReport(r.Context(), account.Plan, q)
		if writeAnalyticsErr(w, r, err) {
			return
		}
		filename := fmt.Sprintf("skyvisor-analytics-%s.csv", time.Now().UTC().Format("20060102"))
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
		if err := analytics.WriteCSV(w, report); err != nil {
			slog.ErrorContext(r.Context(), "analytics csv", "error", err)
		}
	}
}

func parseAnalyticsQuery(r *http.Request) domain.AnalyticsQuery {
	q := domain.AnalyticsQuery{
		Airline: r.URL.Query().Get("airline"),
		Airport: r.URL.Query().Get("airport"),
	}
	if raw := r.URL.Query().Get("window_days"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			q.WindowDays = n
		}
	}
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			q.Limit = n
		}
	}
	return q
}

func writeAnalyticsErr(w http.ResponseWriter, r *http.Request, err error) bool {
	if err == nil {
		return false
	}
	switch {
	case errors.Is(err, services.ErrAnalyticsFilterRequired):
		writeError(w, http.StatusUnprocessableEntity, "filter_required", "Provide airline and/or airport")
	case errors.Is(err, aviation.ErrUnavailable):
		writeError(w, http.StatusServiceUnavailable, "provider_unavailable", "Flight provider is not configured")
	default:
		slog.ErrorContext(r.Context(), "analytics", "error", err, "path", r.URL.Path)
		writeError(w, http.StatusBadGateway, "provider_error", "Unable to build analytics report")
	}
	return true
}
