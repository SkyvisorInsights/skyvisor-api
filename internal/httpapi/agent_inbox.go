package httpapi

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/agentinbox"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/google/uuid"
)

// agentInboxAckPath mutates only the caller's own view of its queue, which is
// why it is treated as a read for quota and scope. See isDeliveryBookkeeping.
const agentInboxAckPath = "/v1/agent/inbox/ack"

// isDeliveryBookkeeping reports whether a write changes nothing but the
// caller's own notification delivery state.
//
// Acknowledging an inbox event is a POST, so both the MCP action quota and the
// OAuth act scope would otherwise apply to it. Both would be wrong. Draining a
// queue is not an operational action: charging it against Free's small action
// budget would spend the budget on bookkeeping instead of on the writes it
// exists for, and requiring skyvisor:act would stop a read-only agent from
// ever clearing its own backlog.
//
// The permission this opens is deliberately narrow. Acknowledgement does not
// delete: rows persist until retention sweeps them, so the record of what
// happened survives and only the agent's cursor over it moves. A read-only
// token can therefore hide events from its own future drains, and nothing more.
func isDeliveryBookkeeping(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == agentInboxAckPath
}

// listAgentInbox drains pending watch notifications, oldest first.
func listAgentInbox(store agentinbox.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		limit := 0
		if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil || parsed < 1 {
				writeError(w, http.StatusUnprocessableEntity, "invalid_limit", "limit must be a positive integer")
				return
			}
			limit = parsed
		}
		events, pending, err := store.Pending(r.Context(), account.ID, limit)
		if err != nil {
			slog.ErrorContext(r.Context(), "list agent inbox", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to load the agent inbox")
			return
		}
		if events == nil {
			events = []domain.AgentInboxEvent{}
		}
		writeJSON(w, http.StatusOK, domain.AgentInboxPage{
			Events:    events,
			Pending:   pending,
			Truncated: pending > len(events),
		})
	}
}

// ackAgentInbox marks events acknowledged so a later drain skips them.
func ackAgentInbox(store agentinbox.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		var input domain.AckAgentInbox
		if err := decodeJSON(w, r, &input); err != nil {
			return
		}
		if len(input.EventIDs) == 0 {
			writeError(w, http.StatusUnprocessableEntity, "invalid_event_ids", "Provide at least one event_id")
			return
		}
		if len(input.EventIDs) > agentinbox.MaxAckIDs {
			writeError(w, http.StatusUnprocessableEntity, "invalid_event_ids",
				"Acknowledge at most "+strconv.Itoa(agentinbox.MaxAckIDs)+" events per request")
			return
		}
		// Reject malformed IDs before the query: the column is uuid, so a
		// non-UUID would fail as a type error rather than as bad input.
		for _, id := range input.EventIDs {
			if _, err := uuid.Parse(id); err != nil {
				writeError(w, http.StatusUnprocessableEntity, "invalid_event_ids", "Each event_id must be a UUID")
				return
			}
		}
		acknowledged, pending, err := store.Acknowledge(r.Context(), account.ID, input.EventIDs)
		if errors.Is(err, agentinbox.ErrTooManyIDs) {
			writeError(w, http.StatusUnprocessableEntity, "invalid_event_ids", "Too many event ids")
			return
		}
		if err != nil {
			slog.ErrorContext(r.Context(), "acknowledge agent inbox", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to acknowledge the events")
			return
		}
		writeJSON(w, http.StatusOK, domain.AgentInboxAck{Acknowledged: acknowledged, Pending: pending})
	}
}
