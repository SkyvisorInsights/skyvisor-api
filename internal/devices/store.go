package devices

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/google/uuid"
)

var ErrInvalidDevice = errors.New("platform and token are required")

type Store interface {
	Register(context.Context, string, domain.RegisterDevice) (domain.PushDevice, error)
	ListByAccount(context.Context, string) ([]domain.PushDevice, error)
}

type MemoryStore struct {
	mu     sync.Mutex
	byAcct map[string]map[string]domain.PushDevice
	now    func() time.Time
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{byAcct: make(map[string]map[string]domain.PushDevice), now: time.Now}
}

func (s *MemoryStore) Register(_ context.Context, accountID string, input domain.RegisterDevice) (domain.PushDevice, error) {
	platform := strings.ToLower(strings.TrimSpace(input.Platform))
	token := strings.TrimSpace(input.Token)
	if platform == "" || token == "" {
		return domain.PushDevice{}, ErrInvalidDevice
	}
	if platform != "ios" && platform != "android" && platform != "web" {
		return domain.PushDevice{}, ErrInvalidDevice
	}
	now := s.now().UTC()
	device := domain.PushDevice{ID: uuid.NewString(), Platform: platform, Token: token, CreatedAt: now}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byAcct[accountID] == nil {
		s.byAcct[accountID] = make(map[string]domain.PushDevice)
	}
	// Upsert by token.
	for id, existing := range s.byAcct[accountID] {
		if existing.Token == token {
			existing.Platform = platform
			existing.CreatedAt = now
			s.byAcct[accountID][id] = existing
			return existing, nil
		}
	}
	s.byAcct[accountID][device.ID] = device
	return device, nil
}

func (s *MemoryStore) ListByAccount(_ context.Context, accountID string) ([]domain.PushDevice, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	items := make([]domain.PushDevice, 0, len(s.byAcct[accountID]))
	for _, device := range s.byAcct[accountID] {
		items = append(items, device)
	}
	return items, nil
}

var _ Store = (*MemoryStore)(nil)
