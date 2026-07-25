package teams

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type PostgresStore struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

func NewPostgresStore(pool *pgxpool.Pool) *PostgresStore {
	return &PostgresStore{pool: pool, now: time.Now}
}

func (s *PostgresStore) Create(ctx context.Context, ownerAccountID, name string) (domain.Team, error) {
	ownerAccountID = strings.TrimSpace(ownerAccountID)
	name = strings.TrimSpace(name)
	if ownerAccountID == "" {
		return domain.Team{}, errors.New("owner required")
	}
	if name == "" {
		name = "Operations team"
	}
	if existing, err := s.GetByAccount(ctx, ownerAccountID); err == nil && existing.ID != "" {
		if existing.OwnerAccountID == ownerAccountID {
			return domain.Team{}, ErrAlreadyOwnsTeam
		}
		return domain.Team{}, ErrAlreadyMember
	} else if err != nil && !errors.Is(err, ErrNotFound) {
		return domain.Team{}, err
	}
	code, err := randomCode(8)
	if err != nil {
		return domain.Team{}, err
	}
	now := s.now().UTC()
	team := domain.Team{
		ID:             uuid.NewString(),
		Name:           name,
		OwnerAccountID: ownerAccountID,
		InviteCode:     code,
		MemberCount:    1,
		SeatLimit:      domain.BusinessTeamSeatLimit,
		CreatedAt:      now,
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Team{}, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	if _, err := tx.Exec(ctx, `
		insert into teams (id, name, owner_account_id, invite_code, created_at)
		values ($1, $2, $3, $4, $5)
	`, team.ID, team.Name, team.OwnerAccountID, team.InviteCode, team.CreatedAt); err != nil {
		if strings.Contains(err.Error(), "teams_owner_unique") {
			return domain.Team{}, ErrAlreadyOwnsTeam
		}
		return domain.Team{}, err
	}
	if _, err := tx.Exec(ctx, `
		insert into team_members (team_id, account_id, joined_at) values ($1, $2, $3)
	`, team.ID, ownerAccountID, now); err != nil {
		return domain.Team{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Team{}, err
	}
	return team, nil
}

func (s *PostgresStore) GetByAccount(ctx context.Context, accountID string) (domain.Team, error) {
	accountID = strings.TrimSpace(accountID)
	var team domain.Team
	var count int
	err := s.pool.QueryRow(ctx, `
		select t.id::text, t.name, t.owner_account_id::text, t.invite_code, t.created_at,
		       (select count(*) from team_members m where m.team_id = t.id)
		from team_members tm
		join teams t on t.id = tm.team_id
		where tm.account_id = $1
	`, accountID).Scan(&team.ID, &team.Name, &team.OwnerAccountID, &team.InviteCode, &team.CreatedAt, &count)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Team{}, ErrNotFound
	}
	if err != nil {
		return domain.Team{}, err
	}
	team.MemberCount = count
	team.SeatLimit = domain.BusinessTeamSeatLimit
	return team, nil
}

func (s *PostgresStore) Join(ctx context.Context, accountID, inviteCode string) (domain.Team, error) {
	accountID = strings.TrimSpace(accountID)
	inviteCode = strings.ToUpper(strings.TrimSpace(inviteCode))
	if accountID == "" || inviteCode == "" {
		return domain.Team{}, ErrInvalidInvite
	}
	if _, err := s.GetByAccount(ctx, accountID); err == nil {
		return domain.Team{}, ErrAlreadyMember
	} else if err != nil && !errors.Is(err, ErrNotFound) {
		return domain.Team{}, err
	}

	var teamID string
	err := s.pool.QueryRow(ctx, `select id::text from teams where invite_code = $1`, inviteCode).Scan(&teamID)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Team{}, ErrInvalidInvite
	}
	if err != nil {
		return domain.Team{}, err
	}

	var count int
	if err := s.pool.QueryRow(ctx, `select count(*) from team_members where team_id = $1`, teamID).Scan(&count); err != nil {
		return domain.Team{}, err
	}
	if count >= domain.BusinessTeamSeatLimit {
		return domain.Team{}, ErrSeatLimit
	}
	if _, err := s.pool.Exec(ctx, `
		insert into team_members (team_id, account_id, joined_at) values ($1, $2, $3)
	`, teamID, accountID, s.now().UTC()); err != nil {
		if strings.Contains(err.Error(), "team_members_account_unique") {
			return domain.Team{}, ErrAlreadyMember
		}
		return domain.Team{}, fmt.Errorf("join team: %w", err)
	}
	return s.GetByAccount(ctx, accountID)
}

func (s *PostgresStore) MemberIDs(ctx context.Context, teamID string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `select account_id::text from team_members where team_id = $1`, teamID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

var _ Store = (*PostgresStore)(nil)
