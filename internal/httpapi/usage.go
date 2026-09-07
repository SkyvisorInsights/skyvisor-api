package httpapi

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/usage"
	"github.com/SkyvisorInsights/skyvisor-api/internal/watches"
)

// mcpMetering increments MCP read/action counters when X-SkyVisor-Client: mcp.
// GET /v1/usage and /v1/me are exempt (introspection).
func mcpMetering(store usage.Store) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if store == nil || !strings.EqualFold(r.Header.Get(domain.ClientHeaderName), domain.ClientHeaderMCP) {
				next.ServeHTTP(w, r)
				return
			}
			if isUsageExempt(r) {
				next.ServeHTTP(w, r)
				return
			}
			account, ok := accounts.FromContext(r.Context())
			if !ok {
				next.ServeHTTP(w, r)
				return
			}
			ents := account.Entitlements(0)
			kind, limit := classifyMCPRequest(r, ents)
			if err := store.Consume(r.Context(), account.ID, kind, limit); errors.Is(err, usage.ErrLimitReached) {
				writeJSON(w, http.StatusPaymentRequired, map[string]any{
					"error": map[string]string{
						"code":    "usage_limit_reached",
						"message": usageLimitMessage(kind, ents),
					},
					"entitlements": ents,
				})
				return
			} else if err != nil {
				slog.ErrorContext(r.Context(), "mcp metering", "error", err)
				writeError(w, http.StatusInternalServerError, "internal_error", "Unable to record usage")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func isUsageExempt(r *http.Request) bool {
	path := r.URL.Path
	if path == "/v1/usage" || path == "/v1/me" || path == "/v1/me/preferences" {
		return true
	}
	// Acknowledging inbox events is bookkeeping over the caller's own queue.
	// Charging it to the action budget would spend Free's small allowance on
	// draining notifications instead of on the writes it exists for.
	return isDeliveryBookkeeping(r)
}

// isActionRequest reports whether a request does something rather than merely
// reads. Both the MCP quota and OAuth scope enforcement key off this, so they
// share one definition: a request that costs an action must also be the one
// that requires permission to act.
func isActionRequest(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
		return true
	}
	// These read no state but consume provider or model budget, so they count
	// as actions even when issued as GET.
	path := r.URL.Path
	return path == "/v1/assistant" || strings.HasSuffix(path, "/what-if")
}

func classifyMCPRequest(r *http.Request, ents domain.Entitlements) (kind string, limit int) {
	if isActionRequest(r) {
		return domain.UsageKindMCPAction, ents.MCPDailyActionLimit
	}
	return domain.UsageKindMCPRead, ents.MCPDailyReadLimit
}

func usageLimitMessage(kind string, ents domain.Entitlements) string {
	switch kind {
	case domain.UsageKindMCPAction:
		if ents.MCPDailyActionLimit == 0 {
			// Keyed on the limit, not on the plan, so it must not name one:
			// Free carries an action budget now, and hardcoding "Free" here
			// would misreport whichever plan actually had a zero limit.
			return "This plan has no MCP action budget. Upgrade for action tools."
		}
		return "Daily MCP action quota reached for your plan."
	case domain.UsageKindAssistant:
		return "Daily assistant quota reached for your plan."
	default:
		return "Daily MCP read quota reached for your plan."
	}
}

func getUsageHandler(store usage.Store, watchStore watches.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		active := 0
		if watchStore != nil {
			if n, err := watchStore.CountActive(r.Context(), account.ID); err == nil {
				active = n
			}
		}
		ents := account.Entitlements(active)
		snap := domain.UsageSnapshot{
			Entitlements:        ents,
			MCPDailyReadLimit:   ents.MCPDailyReadLimit,
			MCPDailyActionLimit: ents.MCPDailyActionLimit,
			AssistantDailyLimit: ents.AssistantDailyLimit,
		}
		if store != nil {
			reads, actions, assistant, day, err := store.Snapshot(r.Context(), account.ID)
			if err != nil {
				slog.ErrorContext(r.Context(), "usage snapshot", "error", err)
				writeError(w, http.StatusInternalServerError, "internal_error", "Unable to load usage")
				return
			}
			snap.MCPReads = reads
			snap.MCPActions = actions
			snap.AssistantCalls = assistant
			snap.Day = day
		} else {
			snap.Day = ""
		}
		writeJSON(w, http.StatusOK, snap)
	}
}

func consumeAssistantUsage(store usage.Store, account accounts.Account, w http.ResponseWriter, r *http.Request) bool {
	if store == nil {
		return true
	}
	ents := account.Entitlements(0)
	if err := store.Consume(r.Context(), account.ID, domain.UsageKindAssistant, ents.AssistantDailyLimit); errors.Is(err, usage.ErrLimitReached) {
		writeJSON(w, http.StatusPaymentRequired, map[string]any{
			"error": map[string]string{
				"code":    "usage_limit_reached",
				"message": usageLimitMessage(domain.UsageKindAssistant, ents),
			},
			"entitlements": ents,
		})
		return false
	} else if err != nil {
		slog.ErrorContext(r.Context(), "assistant metering", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Unable to record usage")
		return false
	}
	return true
}
