package usage

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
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

func (s *PostgresStore) Consume(ctx context.Context, accountID, kind string, limit int) error {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return errors.New("account required")
	}
	if limit == 0 {
		return ErrLimitReached
	}
	day := s.now().UTC().Format("2006-01-02")
	col, err := columnForKind(kind)
	if err != nil {
		return err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	if _, err := tx.Exec(ctx, `
		insert into usage_daily (account_id, day, mcp_reads, mcp_actions, assistant_calls)
		values ($1, $2::date, 0, 0, 0)
		on conflict (account_id, day) do nothing
	`, accountID, day); err != nil {
		return fmt.Errorf("ensure usage row: %w", err)
	}

	var current int
	if err := tx.QueryRow(ctx, `
		select `+col+` from usage_daily where account_id = $1 and day = $2::date for update
	`, accountID, day).Scan(&current); err != nil {
		return err
	}
	if limit >= 0 && current >= limit {
		return ErrLimitReached
	}
	if _, err := tx.Exec(ctx, `
		update usage_daily set `+col+` = `+col+` + 1 where account_id = $1 and day = $2::date
	`, accountID, day); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *PostgresStore) Snapshot(ctx context.Context, accountID string) (int, int, int, string, error) {
	day := s.now().UTC().Format("2006-01-02")
	var reads, actions, assistant int
	err := s.pool.QueryRow(ctx, `
		select mcp_reads, mcp_actions, assistant_calls
		from usage_daily where account_id = $1 and day = $2::date
	`, accountID, day).Scan(&reads, &actions, &assistant)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, 0, day, nil
	}
	if err != nil {
		return 0, 0, 0, day, err
	}
	return reads, actions, assistant, day, nil
}

func columnForKind(kind string) (string, error) {
	switch kind {
	case domain.UsageKindMCPRead:
		return "mcp_reads", nil
	case domain.UsageKindMCPAction:
		return "mcp_actions", nil
	case domain.UsageKindAssistant:
		return "assistant_calls", nil
	default:
		return "", ErrInvalidKind
	}
}

var _ Store = (*PostgresStore)(nil)
