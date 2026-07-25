package devices

import (
	"context"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

type PostgresStore struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

func NewPostgresStore(pool *pgxpool.Pool) *PostgresStore {
	return &PostgresStore{pool: pool, now: time.Now}
}

func (s *PostgresStore) Register(ctx context.Context, accountID string, input domain.RegisterDevice) (domain.PushDevice, error) {
	platform := strings.ToLower(strings.TrimSpace(input.Platform))
	token := strings.TrimSpace(input.Token)
	if platform == "" || token == "" || (platform != "ios" && platform != "android" && platform != "web") {
		return domain.PushDevice{}, ErrInvalidDevice
	}
	now := s.now().UTC()
	// Upsert: if token exists for account, refresh platform/updated_at.
	var device domain.PushDevice
	err := s.pool.QueryRow(ctx, `
		insert into push_devices (id, account_id, platform, token, created_at, updated_at)
		values ($1, $2, $3, $4, $5, $5)
		on conflict (account_id, token) do update
		set platform = excluded.platform, updated_at = excluded.updated_at
		returning id::text, platform, token, created_at
	`, uuid.NewString(), accountID, platform, token, now).Scan(
		&device.ID, &device.Platform, &device.Token, &device.CreatedAt,
	)
	return device, err
}

func (s *PostgresStore) ListByAccount(ctx context.Context, accountID string) ([]domain.PushDevice, error) {
	rows, err := s.pool.Query(ctx, `
		select id::text, platform, token, created_at
		from push_devices
		where account_id = $1
		order by updated_at desc
	`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []domain.PushDevice
	for rows.Next() {
		var device domain.PushDevice
		if err := rows.Scan(&device.ID, &device.Platform, &device.Token, &device.CreatedAt); err != nil {
			return nil, err
		}
		items = append(items, device)
	}
	return items, rows.Err()
}

var _ Store = (*PostgresStore)(nil)
