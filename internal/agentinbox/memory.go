package agentinbox

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/google/uuid"
)

// MemoryStore backs tests and local development without PostgreSQL, mirroring
// the ordering, tenant scoping and cap behaviour of PostgresStore.
type MemoryStore struct {
	mu     sync.Mutex
	now    func() time.Time
	events map[string][]*memoryEvent // key: account ID
}

type memoryEvent struct {
	domain.AgentInboxEvent
	acknowledgedAt *time.Time
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{now: time.Now, events: map[string][]*memoryEvent{}}
}

func (s *MemoryStore) Append(_ context.Context, in AppendInput) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	at := in.At
	if at.IsZero() {
		at = s.now().UTC()
	}
	event := &memoryEvent{AgentInboxEvent: domain.AgentInboxEvent{
		ID:      uuid.NewString(),
		Type:    in.EventType,
		WatchID: in.WatchID,
		Message: in.Message,
		At:      at,
	}}
	if in.Flight != nil {
		snapshot := *in.Flight
		event.Flight = &snapshot
	}
	s.events[in.AccountID] = append(s.events[in.AccountID], event)
	return nil
}

func (s *MemoryStore) Pending(_ context.Context, accountID string, limit int) ([]domain.AgentInboxEvent, int, error) {
	limit = NormalizeLimit(limit)
	s.mu.Lock()
	defer s.mu.Unlock()
	pending := s.pendingLocked(accountID)
	sort.SliceStable(pending, func(i, j int) bool { return pending[i].At.Before(pending[j].At) })
	total := len(pending)
	if len(pending) > limit {
		pending = pending[:limit]
	}
	out := make([]domain.AgentInboxEvent, 0, len(pending))
	for _, event := range pending {
		out = append(out, event.AgentInboxEvent)
	}
	return out, total, nil
}

func (s *MemoryStore) Acknowledge(_ context.Context, accountID string, eventIDs []string) (int, int, error) {
	if len(eventIDs) > MaxAckIDs {
		return 0, 0, ErrTooManyIDs
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	wanted := make(map[string]struct{}, len(eventIDs))
	for _, id := range eventIDs {
		wanted[id] = struct{}{}
	}
	now := s.now().UTC()
	var acknowledged int
	// Scoped to this account's events only, matching the account_id predicate
	// PostgresStore relies on as its tenant boundary.
	for _, event := range s.events[accountID] {
		if event.acknowledgedAt != nil {
			continue
		}
		if _, ok := wanted[event.ID]; ok {
			stamp := now
			event.acknowledgedAt = &stamp
			acknowledged++
		}
	}
	return acknowledged, len(s.pendingLocked(accountID)), nil
}

func (s *MemoryStore) Prune(_ context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	var removed int64
	for accountID, events := range s.events {
		kept := make([]*memoryEvent, 0, len(events))
		for _, event := range events {
			if event.acknowledgedAt != nil && event.acknowledgedAt.Before(now.Add(-Retention)) {
				removed++
				continue
			}
			kept = append(kept, event)
		}
		// Trim over the cap, newest kept, matching PostgresStore.
		pending := make([]*memoryEvent, 0, len(kept))
		for _, event := range kept {
			if event.acknowledgedAt == nil {
				pending = append(pending, event)
			}
		}
		if len(pending) > PerAccountCap {
			sort.SliceStable(pending, func(i, j int) bool { return pending[i].At.After(pending[j].At) })
			doomed := make(map[string]struct{}, len(pending)-PerAccountCap)
			for _, event := range pending[PerAccountCap:] {
				doomed[event.ID] = struct{}{}
			}
			trimmed := make([]*memoryEvent, 0, len(kept))
			for _, event := range kept {
				if _, ok := doomed[event.ID]; ok {
					removed++
					continue
				}
				trimmed = append(trimmed, event)
			}
			kept = trimmed
		}
		s.events[accountID] = kept
	}
	return removed, nil
}

func (s *MemoryStore) pendingLocked(accountID string) []*memoryEvent {
	var pending []*memoryEvent
	for _, event := range s.events[accountID] {
		if event.acknowledgedAt == nil {
			pending = append(pending, event)
		}
	}
	return pending
}

var _ Store = (*MemoryStore)(nil)
