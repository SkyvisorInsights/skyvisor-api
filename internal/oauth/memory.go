package oauth

import (
	"context"
	"sync"
	"time"
)

// MemoryStore backs tests and local development without PostgreSQL, mirroring
// the semantics PostgresStore gets from the database: single-use codes and
// exact client lookup.
type MemoryStore struct {
	mu      sync.Mutex
	now     func() time.Time
	clients map[string]Client
	codes   map[string]*memoryCode // key: string(hashCode(plaintext))
}

type memoryCode struct {
	AuthorizationCode
	expiresAt  time.Time
	consumedAt *time.Time
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		now:     time.Now,
		clients: map[string]Client{},
		codes:   map[string]*memoryCode{},
	}
}

func (s *MemoryStore) RegisterClient(_ context.Context, in RegisterInput) (Client, error) {
	if err := in.Validate(); err != nil {
		return Client{}, err
	}
	clientID, err := newClientID()
	if err != nil {
		return Client{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := Client{
		ClientID:                clientID,
		ClientName:              in.ClientName,
		RedirectURIs:            in.RedirectURIs,
		GrantTypes:              in.GrantTypes,
		ResponseTypes:           in.ResponseTypes,
		TokenEndpointAuthMethod: in.TokenEndpointAuthMethod,
		Scope:                   in.Scope,
		SoftwareID:              in.SoftwareID,
		SoftwareVersion:         in.SoftwareVersion,
		CreatedAt:               s.now().UTC(),
	}
	s.clients[clientID] = c
	return c, nil
}

func (s *MemoryStore) GetClient(_ context.Context, clientID string) (Client, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.clients[clientID]
	if !ok {
		return Client{}, ErrClientNotFound
	}
	return c, nil
}

func (s *MemoryStore) CreateCode(_ context.Context, in CodeInput) (string, error) {
	code, err := newCode()
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.codes[string(hashCode(code))] = &memoryCode{
		AuthorizationCode: AuthorizationCode{
			ClientID:      in.ClientID,
			AccountID:     in.AccountID,
			Issuer:        in.Issuer,
			Subject:       in.Subject,
			RedirectURI:   in.RedirectURI,
			CodeChallenge: in.CodeChallenge,
			Scope:         in.Scope,
			Resource:      in.Resource,
		},
		expiresAt: s.now().UTC().Add(CodeTTL),
	}
	return code, nil
}

func (s *MemoryStore) ConsumeCode(_ context.Context, code string) (AuthorizationCode, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.codes[string(hashCode(code))]
	if !ok {
		return AuthorizationCode{}, ErrInvalidCode
	}
	if entry.consumedAt != nil {
		// Report who the replayed grant belonged to so the caller can revoke
		// it, matching PostgresStore.
		return AuthorizationCode{ClientID: entry.ClientID, AccountID: entry.AccountID}, ErrCodeReplayed
	}
	now := s.now().UTC()
	if now.After(entry.expiresAt) {
		return AuthorizationCode{}, ErrInvalidCode
	}
	entry.consumedAt = &now
	return entry.AuthorizationCode, nil
}

func (s *MemoryStore) DeleteExpiredCodes(_ context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	var n int64
	for key, entry := range s.codes {
		if now.After(entry.expiresAt) {
			delete(s.codes, key)
			n++
		}
	}
	return n, nil
}

var _ Store = (*MemoryStore)(nil)
