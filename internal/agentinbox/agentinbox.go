// Package agentinbox holds a durable per-account queue of watch notifications
// for agents to drain.
//
// It exists because the SSE hub is deliberately lossy: it drops frames for
// consumers that are not reading so a slow browser tab cannot stall the watch
// poller. An agent is not a browser tab — it is disconnected between turns and
// would miss nearly every event. Email and push already persist delivery in
// their own way; this is the same guarantee for an agent.
package agentinbox

import (
	"context"
	"errors"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

// DefaultLimit and MaxLimit bound one drain. A page has to fit in an agent's
// context, so the ceiling is low by design.
const (
	DefaultLimit = 20
	MaxLimit     = 100
)

// MaxAckIDs bounds one acknowledgement request.
const MaxAckIDs = MaxLimit

// PerAccountCap is the most unacknowledged events one account retains. Past
// it the oldest are dropped: an account nobody drains must not grow without
// bound, and the newest events are the ones still worth acting on.
const PerAccountCap = 500

// Retention is how long an acknowledged event is kept. They are not deleted on
// acknowledgement so that the record survives an agent draining the queue —
// only the agent's view of it advances.
const Retention = 30 * 24 * time.Hour

var ErrTooManyIDs = errors.New("too many event ids")

// AppendInput is one notification to enqueue.
type AppendInput struct {
	AccountID string
	WatchID   string
	EventType string
	Message   string
	Flight    *domain.Flight
	At        time.Time
}

type Store interface {
	// Append enqueues one notification. Failure to enqueue must not stop the
	// other alert channels, so callers log rather than abort.
	Append(ctx context.Context, in AppendInput) error
	// Pending returns unacknowledged events oldest first, plus the total
	// pending count so a caller can tell whether more remain.
	Pending(ctx context.Context, accountID string, limit int) ([]domain.AgentInboxEvent, int, error)
	// Acknowledge marks the given events acknowledged for this account and
	// returns how many changed, then the remaining pending count. Unknown or
	// already-acknowledged IDs are ignored rather than erroring: draining is
	// idempotent, and an agent retrying after a timeout must not fail.
	Acknowledge(ctx context.Context, accountID string, eventIDs []string) (int, int, error)
	// Prune drops acknowledged events past Retention and trims any account
	// over PerAccountCap.
	Prune(ctx context.Context) (int64, error)
}

// NormalizeLimit clamps a requested page size.
func NormalizeLimit(requested int) int {
	if requested <= 0 {
		return DefaultLimit
	}
	if requested > MaxLimit {
		return MaxLimit
	}
	return requested
}
