package usage

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

var (
	ErrLimitReached = errors.New("usage limit reached")
	ErrInvalidKind  = errors.New("invalid usage kind")
)

// Store tracks per-account UTC-day usage counters.
type Store interface {
	// Consume increments kind by 1 if under limit. limit < 0 means unlimited.
	// limit == 0 means never allowed.
	Consume(ctx context.Context, accountID, kind string, limit int) error
	Snapshot(ctx context.Context, accountID string) (mcpReads, mcpActions, assistant int, day string, err error)
}

type MemoryStore struct {
	mu   sync.Mutex
	byID map[string]*dayCounters
	now  func() time.Time
}

type dayCounters struct {
	day       string
	mcpRead   int
	mcpAction int
	assistant int
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{byID: make(map[string]*dayCounters), now: time.Now}
}

func (s *MemoryStore) Consume(_ context.Context, accountID, kind string, limit int) error {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return errors.New("account required")
	}
	if limit == 0 {
		return ErrLimitReached
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.ensureLocked(accountID)
	switch kind {
	case domain.UsageKindMCPRead:
		if limit >= 0 && rec.mcpRead >= limit {
			return ErrLimitReached
		}
		rec.mcpRead++
	case domain.UsageKindMCPAction:
		if limit >= 0 && rec.mcpAction >= limit {
			return ErrLimitReached
		}
		rec.mcpAction++
	case domain.UsageKindAssistant:
		if limit >= 0 && rec.assistant >= limit {
			return ErrLimitReached
		}
		rec.assistant++
	default:
		return ErrInvalidKind
	}
	return nil
}

func (s *MemoryStore) Snapshot(_ context.Context, accountID string) (int, int, int, string, error) {
	accountID = strings.TrimSpace(accountID)
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.ensureLocked(accountID)
	return rec.mcpRead, rec.mcpAction, rec.assistant, rec.day, nil
}

func (s *MemoryStore) ensureLocked(accountID string) *dayCounters {
	day := s.now().UTC().Format("2006-01-02")
	rec, ok := s.byID[accountID]
	if !ok || rec.day != day {
		rec = &dayCounters{day: day}
		s.byID[accountID] = rec
	}
	return rec
}

var _ Store = (*MemoryStore)(nil)
