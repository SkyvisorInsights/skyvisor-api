package watches

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/google/uuid"
)

var (
	ErrNotFound        = errors.New("watch not found")
	ErrInvalidAccount  = errors.New("watch account is required")
	ErrAlreadyWatching = errors.New("flight is already being watched")
	ErrLimitReached    = errors.New("watch limit reached")
)

const (
	StatusActive  = "active"
	StatusStopped = "stopped"
)

type Store interface {
	List(context.Context, string) ([]domain.Watch, error)
	ListByTeam(context.Context, string) ([]domain.Watch, error)
	Create(context.Context, string, domain.CreateWatch, *domain.Flight) (domain.Watch, error)
	Delete(context.Context, string, string) error
	CountActive(context.Context, string) (int, error)
	ListActive(context.Context) ([]ActiveWatch, error)
	UpdateSnapshot(context.Context, string, *domain.Flight, string, time.Time) error
}

// ActiveWatch is the worker-facing view of a monitored flight.
type ActiveWatch struct {
	ID           string
	AccountID    string
	FlightNumber string
	Snapshot     *domain.Flight
}

type MemoryStore struct {
	mu      sync.RWMutex
	watches map[string]map[string]memoryWatch
}

type memoryWatch struct {
	domain.Watch
	AccountID string
	Snapshot  *domain.Flight
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{watches: make(map[string]map[string]memoryWatch)}
}

func (s *MemoryStore) List(_ context.Context, accountID string) ([]domain.Watch, error) {
	if strings.TrimSpace(accountID) == "" {
		return nil, ErrInvalidAccount
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	items := make([]domain.Watch, 0, len(s.watches[accountID]))
	for _, item := range s.watches[accountID] {
		watch := item.Watch
		if item.Snapshot != nil {
			copyFlight := *item.Snapshot
			watch.Flight = &copyFlight
		}
		items = append(items, watch)
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].CreatedAt.After(items[j].CreatedAt)
	})
	return items, nil
}

func (s *MemoryStore) ListByTeam(_ context.Context, teamID string) ([]domain.Watch, error) {
	teamID = strings.TrimSpace(teamID)
	if teamID == "" {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	items := make([]domain.Watch, 0)
	for _, accountWatches := range s.watches {
		for _, item := range accountWatches {
			if item.Status != StatusActive || item.TeamID != teamID {
				continue
			}
			watch := item.Watch
			if item.Snapshot != nil {
				copyFlight := *item.Snapshot
				watch.Flight = &copyFlight
			}
			items = append(items, watch)
		}
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].CreatedAt.After(items[j].CreatedAt)
	})
	return items, nil
}

func (s *MemoryStore) Create(_ context.Context, accountID string, input domain.CreateWatch, flight *domain.Flight) (domain.Watch, error) {
	if strings.TrimSpace(accountID) == "" {
		return domain.Watch{}, ErrInvalidAccount
	}
	now := time.Now().UTC()
	watch := domain.Watch{
		ID:           uuid.NewString(),
		FlightNumber: input.FlightNumber,
		TripID:       input.TripID,
		TeamID:       strings.TrimSpace(input.TeamID),
		Status:       StatusActive,
		Flight:       flight,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.watches[accountID] == nil {
		s.watches[accountID] = make(map[string]memoryWatch)
	}
	for _, existing := range s.watches[accountID] {
		if existing.Status == StatusActive && existing.FlightNumber == input.FlightNumber {
			return domain.Watch{}, ErrAlreadyWatching
		}
	}
	s.watches[accountID][watch.ID] = memoryWatch{Watch: watch, AccountID: accountID, Snapshot: flight}
	return watch, nil
}

func (s *MemoryStore) Delete(_ context.Context, accountID, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	accountWatches := s.watches[accountID]
	item, ok := accountWatches[id]
	if !ok {
		return ErrNotFound
	}
	item.Status = StatusStopped
	item.UpdatedAt = time.Now().UTC()
	item.Flight = nil
	item.Snapshot = nil
	accountWatches[id] = item
	return nil
}

func (s *MemoryStore) CountActive(_ context.Context, accountID string) (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	count := 0
	for _, item := range s.watches[accountID] {
		if item.Status == StatusActive {
			count++
		}
	}
	return count, nil
}

func (s *MemoryStore) ListActive(_ context.Context) ([]ActiveWatch, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var result []ActiveWatch
	for accountID, accountWatches := range s.watches {
		for _, item := range accountWatches {
			if item.Status != StatusActive {
				continue
			}
			result = append(result, ActiveWatch{
				ID:           item.ID,
				AccountID:    accountID,
				FlightNumber: item.FlightNumber,
				Snapshot:     item.Snapshot,
			})
		}
	}
	return result, nil
}

func (s *MemoryStore) UpdateSnapshot(_ context.Context, id string, flight *domain.Flight, eventType string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for accountID, accountWatches := range s.watches {
		item, ok := accountWatches[id]
		if !ok {
			continue
		}
		item.Snapshot = flight
		item.Flight = flight
		item.UpdatedAt = at
		if eventType != "" {
			item.LastEventType = eventType
			item.LastEventAt = at
		}
		accountWatches[id] = item
		s.watches[accountID] = accountWatches
		return nil
	}
	return ErrNotFound
}

// SnapshotEqual compares the alert-relevant fields of two flight records.
func SnapshotEqual(a, b *domain.Flight) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	left, _ := json.Marshal(alertFingerprint(a))
	right, _ := json.Marshal(alertFingerprint(b))
	return string(left) == string(right)
}

func alertFingerprint(flight *domain.Flight) map[string]any {
	return map[string]any{
		"status":                flight.Status,
		"departure_gate":        flight.DepartureGate,
		"departure_terminal":    flight.DepartureTerminal,
		"departure_delay":       flight.DepartureDelayMinutes,
		"arrival_gate":          flight.ArrivalGate,
		"arrival_terminal":      flight.ArrivalTerminal,
		"arrival_baggage":       flight.ArrivalBaggage,
		"arrival_delay":         flight.ArrivalDelayMinutes,
		"estimated_departure":   flight.EstimatedDeparture.UTC().Format(time.RFC3339),
		"estimated_arrival":     flight.EstimatedArrival.UTC().Format(time.RFC3339),
		"aircraft_registration": flight.AircraftRegistration,
	}
}

// DiffEventType returns the most specific SSE event type for a change.
func DiffEventType(previous, current *domain.Flight) string {
	if previous == nil {
		return "flight.updated"
	}
	if strings.EqualFold(current.Status, "cancelled") && !strings.EqualFold(previous.Status, "cancelled") {
		return "flight.cancelled"
	}
	if delayIncreased(previous.DepartureDelayMinutes, current.DepartureDelayMinutes) ||
		delayIncreased(previous.ArrivalDelayMinutes, current.ArrivalDelayMinutes) {
		return "flight.delayed"
	}
	if current.DepartureGate != previous.DepartureGate || current.ArrivalGate != previous.ArrivalGate {
		return "gate.changed"
	}
	if current.Status != previous.Status {
		return "flight.updated"
	}
	return "flight.updated"
}

func delayIncreased(previous, current *int) bool {
	if current == nil {
		return false
	}
	if previous == nil {
		return *current > 0
	}
	return *current > *previous
}

func EventMessage(eventType string, flight domain.Flight) string {
	switch eventType {
	case "flight.cancelled":
		return flight.Number + " was cancelled"
	case "gate.changed":
		gate := flight.DepartureGate
		if gate == "" {
			gate = flight.ArrivalGate
		}
		if gate == "" {
			return flight.Number + " gate changed"
		}
		return flight.Number + " gate is now " + gate
	case "flight.delayed":
		if flight.DepartureDelayMinutes != nil {
			return flight.Number + " is delayed by " + itoa(*flight.DepartureDelayMinutes) + " minutes"
		}
		return flight.Number + " is delayed"
	default:
		return flight.Number + " status is " + flight.Status
	}
}

func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	negative := value < 0
	if negative {
		value = -value
	}
	var buf [12]byte
	i := len(buf)
	for value > 0 {
		i--
		buf[i] = byte('0' + value%10)
		value /= 10
	}
	if negative {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

var _ Store = (*MemoryStore)(nil)
