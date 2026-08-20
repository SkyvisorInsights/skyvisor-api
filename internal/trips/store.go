package trips

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/google/uuid"
)

var (
	ErrNotFound       = errors.New("trip not found")
	ErrInvalidAccount = errors.New("trip account is required")
)

type Store interface {
	List(context.Context, string) ([]domain.Trip, error)
	Get(context.Context, string, string) (domain.Trip, error)
	Create(context.Context, string, domain.CreateTrip) (domain.Trip, error)
	Delete(context.Context, string, string) error
}

type MemoryStore struct {
	mu    sync.RWMutex
	trips map[string]map[string]domain.Trip
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{trips: make(map[string]map[string]domain.Trip)}
}

func (s *MemoryStore) List(_ context.Context, accountID string) ([]domain.Trip, error) {
	if strings.TrimSpace(accountID) == "" {
		return nil, ErrInvalidAccount
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	accountTrips := s.trips[accountID]
	result := make([]domain.Trip, 0, len(accountTrips))
	for _, trip := range accountTrips {
		result = append(result, trip)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].CreatedAt.Equal(result[j].CreatedAt) {
			return result[i].ID > result[j].ID
		}
		return result[i].CreatedAt.After(result[j].CreatedAt)
	})
	return result, nil
}

func (s *MemoryStore) Get(_ context.Context, accountID, id string) (domain.Trip, error) {
	if strings.TrimSpace(accountID) == "" {
		return domain.Trip{}, ErrInvalidAccount
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	trip, ok := s.trips[accountID][id]
	if !ok {
		return domain.Trip{}, ErrNotFound
	}
	return trip, nil
}

func (s *MemoryStore) Create(_ context.Context, accountID string, input domain.CreateTrip) (domain.Trip, error) {
	if strings.TrimSpace(accountID) == "" {
		return domain.Trip{}, ErrInvalidAccount
	}
	trip := newTrip(input, time.Now().UTC())
	s.mu.Lock()
	if s.trips[accountID] == nil {
		s.trips[accountID] = make(map[string]domain.Trip)
	}
	s.trips[accountID][trip.ID] = trip
	s.mu.Unlock()
	return trip, nil
}

func (s *MemoryStore) Delete(_ context.Context, accountID, id string) error {
	if strings.TrimSpace(accountID) == "" {
		return ErrInvalidAccount
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	accountTrips := s.trips[accountID]
	if _, ok := accountTrips[id]; !ok {
		return ErrNotFound
	}
	delete(accountTrips, id)
	return nil
}

func newTrip(input domain.CreateTrip, now time.Time) domain.Trip {
	segments := make([]domain.TripSegment, len(input.Segments))
	copy(segments, input.Segments)
	return domain.Trip{
		ID:        uuid.NewString(),
		Name:      input.Name,
		Segments:  segments,
		StartsAt:  input.StartsAt,
		CreatedAt: now.UTC(),
	}
}
