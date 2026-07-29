package trustshares

import (
	"context"
	"encoding/json"
	"errors"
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

func (s *PostgresStore) Create(ctx context.Context, accountID string, metrics domain.DecisionTrustMetrics, label string, includeFinancials bool, ttl time.Duration) (domain.TrustShareLink, error) {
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
	blob, err := json.Marshal(Redact(metrics, includeFinancials, link.ExpiresAt, label))
	if err != nil {
		return domain.TrustShareLink{}, err
	}
	_, err = s.pool.Exec(ctx,
		`insert into trust_shares (token, account_id, label, include_financials, report, generated_at, expires_at, created_at)
		 values ($1, $2, $3, $4, $5, $6, $7, $8)`,
		token, accountID, label, includeFinancials, blob, link.GeneratedAt, link.ExpiresAt, link.CreatedAt)
	if err != nil {
		return domain.TrustShareLink{}, err
	}
	return link, nil
}

func (s *PostgresStore) GetByToken(ctx context.Context, token string) (domain.PublicTrustReport, error) {
	var blob []byte
	err := s.pool.QueryRow(ctx,
		`select report from trust_shares where token = $1 and expires_at > now()`, token).Scan(&blob)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.PublicTrustReport{}, ErrNotFound
	}
	if err != nil {
		return domain.PublicTrustReport{}, err
	}
	var report domain.PublicTrustReport
	if err := json.Unmarshal(blob, &report); err != nil {
		return domain.PublicTrustReport{}, err
	}
	return report, nil
}

func (s *PostgresStore) ListByAccount(ctx context.Context, accountID string) ([]domain.TrustShareLink, error) {
	rows, err := s.pool.Query(ctx,
		`select token, label, include_financials, generated_at, expires_at, created_at
		 from trust_shares where account_id = $1 and expires_at > now() order by created_at desc`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	links := make([]domain.TrustShareLink, 0)
	for rows.Next() {
		var link domain.TrustShareLink
		if err := rows.Scan(&link.Token, &link.Label, &link.IncludeFinancials, &link.GeneratedAt, &link.ExpiresAt, &link.CreatedAt); err != nil {
			return nil, err
		}
		link.URLPath = "/trust/" + link.Token
		links = append(links, link)
	}
	return links, rows.Err()
}

func (s *PostgresStore) Revoke(ctx context.Context, accountID, token string) error {
	tag, err := s.pool.Exec(ctx, `delete from trust_shares where token = $1 and account_id = $2`, token, accountID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

var _ Store = (*PostgresStore)(nil)
