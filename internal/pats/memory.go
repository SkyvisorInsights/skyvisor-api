package pats

import (
	"context"
	"crypto/sha256"
	"fmt"
	"sync"
	"time"
)

// MemoryStore backs tests and local development without PostgreSQL.
type MemoryStore struct {
	mu     sync.Mutex
	seq    int
	now    func() time.Time
	tokens map[string]*memoryToken // key: hex-free string of hash
}

type memoryToken struct {
	Token
	accountID string
	identity  Identity
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{now: time.Now, tokens: map[string]*memoryToken{}}
}

func (s *MemoryStore) Create(_ context.Context, input CreateInput) (CreateResult, error) {
	input, err := normalizeKind(input)
	if err != nil {
		return CreateResult{}, err
	}
	plaintext, err := newPlaintext(input.Kind)
	if err != nil {
		return CreateResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	now := s.now().UTC()
	var expires *time.Time
	if input.TTL > 0 {
		e := now.Add(input.TTL)
		expires = &e
	}
	token := Token{
		ID:        fmt.Sprintf("pat-%d", s.seq),
		Name:      input.Name,
		Kind:      input.Kind,
		ClientID:  input.ClientID,
		Scope:     input.Scope,
		CreatedAt: now,
		ExpiresAt: expires,
	}
	s.tokens[string(hash(plaintext))] = &memoryToken{
		Token:     token,
		accountID: input.AccountID,
		identity: Identity{
			Issuer:    input.Issuer,
			Subject:   input.Subject,
			AccountID: input.AccountID,
			Kind:      input.Kind,
			Scope:     input.Scope,
			ClientID:  input.ClientID,
			TokenID:   token.ID,
		},
	}
	return CreateResult{Token: token, Plaintext: plaintext}, nil
}

func (s *MemoryStore) List(_ context.Context, accountID string) ([]Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var items []Token
	for _, t := range s.tokens {
		if t.accountID == accountID {
			items = append(items, t.Token)
		}
	}
	return items, nil
}

func (s *MemoryStore) Revoke(_ context.Context, accountID, tokenID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.tokens {
		if t.accountID == accountID && t.ID == tokenID && t.RevokedAt == nil {
			now := s.now().UTC()
			t.RevokedAt = &now
			return nil
		}
	}
	return ErrNotFound
}

func (s *MemoryStore) RevokeByID(_ context.Context, tokenID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.tokens {
		if t.ID == tokenID && t.RevokedAt == nil {
			now := s.now().UTC()
			t.RevokedAt = &now
			return nil
		}
	}
	return ErrNotFound
}

func (s *MemoryStore) Authenticate(_ context.Context, plaintext string) (Identity, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sum := sha256.Sum256([]byte(plaintext))
	t, ok := s.tokens[string(sum[:])]
	if !ok {
		return Identity{}, ErrInvalid
	}
	now := s.now().UTC()
	if t.RevokedAt != nil || (t.ExpiresAt != nil && now.After(*t.ExpiresAt)) {
		return Identity{}, ErrInvalid
	}
	t.LastUsedAt = &now
	return t.identity, nil
}
