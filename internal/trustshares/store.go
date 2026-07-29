// Package trustshares stores point-in-time, redacted trust reports behind
// public tokens. Redaction happens once, when the share is created, so a field
// the publisher withheld is never written to storage and therefore cannot leak
// through a later bug in the public handler.
package trustshares

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"sync"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

// ErrNotFound is returned for unknown, revoked, and expired tokens alike so no
// caller can distinguish them.
var ErrNotFound = errors.New("trust share not found")

type Store interface {
	Create(ctx context.Context, accountID string, metrics domain.DecisionTrustMetrics, label string, includeFinancials bool, ttl time.Duration) (domain.TrustShareLink, error)
	GetByToken(ctx context.Context, token string) (domain.PublicTrustReport, error)
	ListByAccount(ctx context.Context, accountID string) ([]domain.TrustShareLink, error)
	Revoke(ctx context.Context, accountID, token string) error
}

// Record is the full server-side row.
type Record struct {
	domain.TrustShareLink
	AccountID string
	Report    domain.PublicTrustReport
}

// Redact builds the publishable report. Money and breakdowns are carried only
// when the publisher opted in and a single currency was aggregatable.
func Redact(metrics domain.DecisionTrustMetrics, includeFinancials bool, expiresAt time.Time, label string) domain.PublicTrustReport {
	report := domain.PublicTrustReport{
		Label:                 label,
		EvaluatedPredictions:  metrics.EvaluatedPredictions,
		ExecutedActions:       metrics.ExecutedActions,
		Precision:             metrics.Precision,
		FalsePositiveRate:     metrics.FalsePositiveRate,
		MedianLeadTimeMinutes: metrics.MedianLeadTimeMinutes,
		ActionSuccessRate:     metrics.ActionSuccessRate,
		GeneratedAt:           metrics.GeneratedAt,
		ExpiresAt:             expiresAt,
	}
	if !includeFinancials || metrics.Currency == "" {
		return report
	}
	avoided := metrics.AvoidedCostMinor
	report.AvoidedCostMinor = &avoided
	report.Currency = metrics.Currency
	if len(metrics.Breakdowns) > 0 {
		report.Breakdowns = append([]domain.TrustBreakdown(nil), metrics.Breakdowns...)
	}
	return report
}

type MemoryStore struct {
	mu      sync.RWMutex
	byToken map[string]Record
	now     func() time.Time
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{byToken: make(map[string]Record), now: time.Now}
}

func (s *MemoryStore) Create(_ context.Context, accountID string, metrics domain.DecisionTrustMetrics, label string, includeFinancials bool, ttl time.Duration) (domain.TrustShareLink, error) {
	if ttl <= 0 {
		ttl = domain.TrustShareDefaultTTLHours * time.Hour
	}
	token, err := newToken()
	if err != nil {
		return domain.TrustShareLink{}, err
	}
	now := s.now().UTC()
	link := domain.TrustShareLink{
		Token:             token,
		Label:             label,
		IncludeFinancials: includeFinancials,
		URLPath:           "/trust/" + token,
		GeneratedAt:       metrics.GeneratedAt,
		ExpiresAt:         now.Add(ttl),
		CreatedAt:         now,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byToken[token] = Record{
		TrustShareLink: link,
		AccountID:      accountID,
		Report:         Redact(metrics, includeFinancials, link.ExpiresAt, label),
	}
	return link, nil
}

func (s *MemoryStore) GetByToken(_ context.Context, token string) (domain.PublicTrustReport, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	record, ok := s.byToken[token]
	if !ok || !s.now().UTC().Before(record.ExpiresAt) {
		return domain.PublicTrustReport{}, ErrNotFound
	}
	return record.Report, nil
}

func (s *MemoryStore) ListByAccount(_ context.Context, accountID string) ([]domain.TrustShareLink, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := s.now().UTC()
	links := make([]domain.TrustShareLink, 0)
	for _, record := range s.byToken {
		if record.AccountID == accountID && now.Before(record.ExpiresAt) {
			links = append(links, record.TrustShareLink)
		}
	}
	return links, nil
}

func (s *MemoryStore) Revoke(_ context.Context, accountID, token string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.byToken[token]
	if !ok || record.AccountID != accountID {
		return ErrNotFound
	}
	delete(s.byToken, token)
	return nil
}

func newToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

var _ Store = (*MemoryStore)(nil)
