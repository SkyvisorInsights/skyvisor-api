package shares

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

var (
	ErrNotFound = errors.New("share link not found")
	ErrExpired  = errors.New("share link expired")
)

const defaultTTL = 48 * time.Hour

type Store interface {
	Create(ctx context.Context, accountID, watchID, flightNumber, label string, ttl time.Duration) (domain.ShareLink, error)
	GetByToken(ctx context.Context, token string) (ShareRecord, error)
	GetByWatch(ctx context.Context, accountID, watchID string) (domain.ShareLink, error)
	// GetByWatches resolves many watches in one round trip, keyed by watch ID.
	// Watches without a live share are absent from the map rather than an error.
	GetByWatches(ctx context.Context, accountID string, watchIDs []string) (map[string]domain.ShareLink, error)
	Revoke(ctx context.Context, accountID, token string) error
}

// ShareRecord is the full server-side share row.
type ShareRecord struct {
	domain.ShareLink
	AccountID    string
	WatchID      string
	FlightNumber string
	Label        string
	Snapshot     *domain.Flight
}

type MemoryStore struct {
	mu      sync.RWMutex
	byToken map[string]memoryShare
	// watch key: accountID|watchID
	byWatch map[string]string
	now     func() time.Time
}

type memoryShare struct {
	ShareRecord
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		byToken: make(map[string]memoryShare),
		byWatch: make(map[string]string),
		now:     time.Now,
	}
}

func (s *MemoryStore) Create(_ context.Context, accountID, watchID, flightNumber, label string, ttl time.Duration) (domain.ShareLink, error) {
	if ttl <= 0 {
		ttl = defaultTTL
	}
	token, err := newToken()
	if err != nil {
		return domain.ShareLink{}, err
	}
	now := s.now().UTC()
	link := domain.ShareLink{
		Token:     token,
		WatchID:   watchID,
		URLPath:   "/share/" + token,
		ExpiresAt: now.Add(ttl),
		CreatedAt: now,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Replace any existing share for this watch.
	if old, ok := s.byWatch[accountID+"|"+watchID]; ok {
		delete(s.byToken, old)
	}
	s.byToken[token] = memoryShare{ShareRecord: ShareRecord{
		ShareLink:    link,
		AccountID:    accountID,
		WatchID:      watchID,
		FlightNumber: strings.ToUpper(strings.TrimSpace(flightNumber)),
		Label:        strings.TrimSpace(label),
	}}
	s.byWatch[accountID+"|"+watchID] = token
	return link, nil
}

func (s *MemoryStore) GetByToken(_ context.Context, token string) (ShareRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	item, ok := s.byToken[token]
	if !ok {
		return ShareRecord{}, ErrNotFound
	}
	if s.now().UTC().After(item.ExpiresAt) {
		return ShareRecord{}, ErrExpired
	}
	return item.ShareRecord, nil
}

func (s *MemoryStore) GetByWatch(_ context.Context, accountID, watchID string) (domain.ShareLink, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	token, ok := s.byWatch[accountID+"|"+watchID]
	if !ok {
		return domain.ShareLink{}, ErrNotFound
	}
	item := s.byToken[token]
	if s.now().UTC().After(item.ExpiresAt) {
		return domain.ShareLink{}, ErrExpired
	}
	return item.ShareLink, nil
}

func (s *MemoryStore) GetByWatches(_ context.Context, accountID string, watchIDs []string) (map[string]domain.ShareLink, error) {
	if len(watchIDs) == 0 {
		return map[string]domain.ShareLink{}, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := s.now().UTC()
	links := make(map[string]domain.ShareLink, len(watchIDs))
	for _, watchID := range watchIDs {
		token, ok := s.byWatch[accountID+"|"+watchID]
		if !ok {
			continue
		}
		item := s.byToken[token]
		if now.After(item.ExpiresAt) {
			continue
		}
		links[watchID] = item.ShareLink
	}
	return links, nil
}

func (s *MemoryStore) Revoke(_ context.Context, accountID, token string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.byToken[token]
	if !ok || item.AccountID != accountID {
		return ErrNotFound
	}
	delete(s.byToken, token)
	delete(s.byWatch, accountID+"|"+item.WatchID)
	return nil
}

// AttachWatchMeta fills flight number/snapshot for memory shares (tests).
func (s *MemoryStore) AttachWatchMeta(token, flightNumber string, snapshot *domain.Flight) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.byToken[token]
	if !ok {
		return
	}
	item.FlightNumber = flightNumber
	item.Snapshot = snapshot
	s.byToken[token] = item
}

func newToken() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

var _ Store = (*MemoryStore)(nil)
