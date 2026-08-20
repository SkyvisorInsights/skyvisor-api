package teams

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/google/uuid"
)

var (
	ErrNotFound        = errors.New("team not found")
	ErrAlreadyMember   = errors.New("already a team member")
	ErrAlreadyOwnsTeam = errors.New("account already owns a team")
	ErrSeatLimit       = errors.New("team seat limit reached")
	ErrNotBusiness     = errors.New("business plan required")
	ErrInvalidInvite   = errors.New("invalid invite code")
	ErrNotMember       = errors.New("not a team member")
)

type Store interface {
	Create(ctx context.Context, ownerAccountID string, name string) (domain.Team, error)
	GetByAccount(ctx context.Context, accountID string) (domain.Team, error)
	Join(ctx context.Context, accountID, inviteCode string) (domain.Team, error)
	MemberIDs(ctx context.Context, teamID string) ([]string, error)
}

type MemoryStore struct {
	mu      sync.RWMutex
	byID    map[string]*teamRec
	byOwner map[string]string
	byCode  map[string]string
	member  map[string]string // accountID -> teamID
}

type teamRec struct {
	team    domain.Team
	members map[string]struct{}
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		byID:    make(map[string]*teamRec),
		byOwner: make(map[string]string),
		byCode:  make(map[string]string),
		member:  make(map[string]string),
	}
}

func (s *MemoryStore) Create(_ context.Context, ownerAccountID, name string) (domain.Team, error) {
	ownerAccountID = strings.TrimSpace(ownerAccountID)
	name = strings.TrimSpace(name)
	if ownerAccountID == "" {
		return domain.Team{}, errors.New("owner required")
	}
	if name == "" {
		name = "Operations team"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.byOwner[ownerAccountID]; ok {
		return domain.Team{}, ErrAlreadyOwnsTeam
	}
	if tid, ok := s.member[ownerAccountID]; ok && tid != "" {
		return domain.Team{}, ErrAlreadyMember
	}
	code, err := randomCode(8)
	if err != nil {
		return domain.Team{}, err
	}
	now := time.Now().UTC()
	team := domain.Team{
		ID:             uuid.NewString(),
		Name:           name,
		OwnerAccountID: ownerAccountID,
		InviteCode:     code,
		MemberCount:    1,
		SeatLimit:      domain.BusinessTeamSeatLimit,
		CreatedAt:      now,
	}
	rec := &teamRec{team: team, members: map[string]struct{}{ownerAccountID: {}}}
	s.byID[team.ID] = rec
	s.byOwner[ownerAccountID] = team.ID
	s.byCode[code] = team.ID
	s.member[ownerAccountID] = team.ID
	return team, nil
}

func (s *MemoryStore) GetByAccount(_ context.Context, accountID string) (domain.Team, error) {
	accountID = strings.TrimSpace(accountID)
	s.mu.RLock()
	defer s.mu.RUnlock()
	teamID, ok := s.member[accountID]
	if !ok {
		return domain.Team{}, ErrNotFound
	}
	rec, ok := s.byID[teamID]
	if !ok {
		return domain.Team{}, ErrNotFound
	}
	out := rec.team
	out.MemberCount = len(rec.members)
	return out, nil
}

func (s *MemoryStore) Join(_ context.Context, accountID, inviteCode string) (domain.Team, error) {
	accountID = strings.TrimSpace(accountID)
	inviteCode = strings.ToUpper(strings.TrimSpace(inviteCode))
	if accountID == "" || inviteCode == "" {
		return domain.Team{}, ErrInvalidInvite
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.member[accountID]; ok {
		return domain.Team{}, ErrAlreadyMember
	}
	teamID, ok := s.byCode[inviteCode]
	if !ok {
		return domain.Team{}, ErrInvalidInvite
	}
	rec := s.byID[teamID]
	if len(rec.members) >= domain.BusinessTeamSeatLimit {
		return domain.Team{}, ErrSeatLimit
	}
	rec.members[accountID] = struct{}{}
	s.member[accountID] = teamID
	out := rec.team
	out.MemberCount = len(rec.members)
	return out, nil
}

func (s *MemoryStore) MemberIDs(_ context.Context, teamID string) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.byID[teamID]
	if !ok {
		return nil, ErrNotFound
	}
	ids := make([]string, 0, len(rec.members))
	for id := range rec.members {
		ids = append(ids, id)
	}
	return ids, nil
}

func randomCode(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return strings.ToUpper(hex.EncodeToString(buf)[:n]), nil
}

var _ Store = (*MemoryStore)(nil)
