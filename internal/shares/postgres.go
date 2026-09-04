package shares

import (
	"context"
	"encoding/json"
	"errors"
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

func (s *PostgresStore) Create(ctx context.Context, accountID, watchID, flightNumber, label string, ttl time.Duration) (domain.ShareLink, error) {
	_ = flightNumber // flight number is resolved via join on watches at read time
	if ttl <= 0 {
		ttl = defaultTTL
	}
	token, err := newToken()
	if err != nil {
		return domain.ShareLink{}, err
	}
	now := s.now().UTC()
	expires := now.Add(ttl)
	// Drop previous shares for this watch so each watch has one active link.
	_, _ = s.pool.Exec(ctx, `delete from share_links where watch_id = $1 and account_id = $2`, watchID, accountID)
	_, err = s.pool.Exec(ctx, `
		insert into share_links (token, watch_id, account_id, label, expires_at, created_at)
		values ($1, $2, $3, $4, $5, $6)
	`, token, watchID, accountID, nullIfEmpty(label), expires, now)
	if err != nil {
		return domain.ShareLink{}, err
	}
	return domain.ShareLink{
		Token:     token,
		WatchID:   watchID,
		URLPath:   "/share/" + token,
		ExpiresAt: expires,
		CreatedAt: now,
	}, nil
}

func (s *PostgresStore) GetByToken(ctx context.Context, token string) (ShareRecord, error) {
	var record ShareRecord
	var label *string
	var raw []byte
	err := s.pool.QueryRow(ctx, `
		select s.token, s.watch_id::text, s.account_id::text, s.label, s.expires_at, s.created_at,
		       w.flight_number, w.last_snapshot
		from share_links s
		join watches w on w.id = s.watch_id
		where s.token = $1
	`, token).Scan(
		&record.Token, &record.WatchID, &record.AccountID, &label, &record.ExpiresAt, &record.CreatedAt,
		&record.FlightNumber, &raw,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return ShareRecord{}, ErrNotFound
	}
	if err != nil {
		return ShareRecord{}, err
	}
	if label != nil {
		record.Label = *label
	}
	record.URLPath = "/share/" + record.Token
	if s.now().UTC().After(record.ExpiresAt) {
		return ShareRecord{}, ErrExpired
	}
	if len(raw) > 0 {
		var flight domain.Flight
		if err := json.Unmarshal(raw, &flight); err == nil {
			record.Snapshot = &flight
		}
	}
	return record, nil
}

// GetByWatches resolves share links for many watches in one query. The watch
// list endpoint previously issued one GetByWatch per row, so a page of watches
// cost a round trip each.
//
// DISTINCT ON keeps the newest live share per watch, matching the
// order-by-created-at-desc-limit-1 semantics of the single-row lookup.
func (s *PostgresStore) GetByWatches(ctx context.Context, accountID string, watchIDs []string) (map[string]domain.ShareLink, error) {
	links := make(map[string]domain.ShareLink, len(watchIDs))
	if len(watchIDs) == 0 {
		return links, nil
	}
	rows, err := s.pool.Query(ctx, `
		select distinct on (watch_id) token, watch_id::text, expires_at, created_at
		from share_links
		where account_id = $1 and watch_id = any($2) and expires_at > now()
		order by watch_id, created_at desc
	`, accountID, watchIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var link domain.ShareLink
		if err := rows.Scan(&link.Token, &link.WatchID, &link.ExpiresAt, &link.CreatedAt); err != nil {
			return nil, err
		}
		link.URLPath = "/share/" + link.Token
		links[link.WatchID] = link
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return links, nil
}

func (s *PostgresStore) GetByWatch(ctx context.Context, accountID, watchID string) (domain.ShareLink, error) {
	var link domain.ShareLink
	err := s.pool.QueryRow(ctx, `
		select token, watch_id::text, expires_at, created_at
		from share_links
		where account_id = $1 and watch_id = $2 and expires_at > now()
		order by created_at desc
		limit 1
	`, accountID, watchID).Scan(&link.Token, &link.WatchID, &link.ExpiresAt, &link.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ShareLink{}, ErrNotFound
	}
	if err != nil {
		return domain.ShareLink{}, err
	}
	link.URLPath = "/share/" + link.Token
	return link, nil
}

func (s *PostgresStore) Revoke(ctx context.Context, accountID, token string) error {
	tag, err := s.pool.Exec(ctx, `
		delete from share_links where token = $1 and account_id = $2
	`, token, accountID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func nullIfEmpty(value string) any {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return value
}

var _ Store = (*PostgresStore)(nil)
