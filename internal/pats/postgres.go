package pats

import (
	"context"
	"errors"
	"log/slog"
	"time"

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

func (s *PostgresStore) Create(ctx context.Context, input CreateInput) (CreateResult, error) {
	input, err := normalizeKind(input)
	if err != nil {
		return CreateResult{}, err
	}
	plaintext, err := newPlaintext(input.Kind)
	if err != nil {
		return CreateResult{}, err
	}
	now := s.now().UTC()
	var expires *time.Time
	if input.TTL > 0 {
		e := now.Add(input.TTL)
		expires = &e
	}
	var (
		id          string
		clientID    = nullableText(input.ClientID)
		scope       = nullableText(input.Scope)
		rotatedFrom = nullableText(input.RotatedFrom)
	)
	err = s.pool.QueryRow(ctx, `
		insert into personal_access_tokens
			(account_id, issuer, subject, name, token_hash, created_at, expires_at, kind, client_id, scope, rotated_from)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		returning id
	`, input.AccountID, input.Issuer, input.Subject, input.Name, hash(plaintext), now, expires,
		input.Kind, clientID, scope, rotatedFrom).Scan(&id)
	if err != nil {
		return CreateResult{}, err
	}
	return CreateResult{
		Token: Token{
			ID:        id,
			Name:      input.Name,
			Kind:      input.Kind,
			ClientID:  input.ClientID,
			Scope:     input.Scope,
			CreatedAt: now,
			ExpiresAt: expires,
		},
		Plaintext: plaintext,
	}, nil
}

// nullableText keeps empty strings out of columns whose constraints and
// foreign keys expect null for "not applicable".
func nullableText(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

func (s *PostgresStore) List(ctx context.Context, accountID string) ([]Token, error) {
	rows, err := s.pool.Query(ctx, `
		select id, name, kind, coalesce(client_id, ''), coalesce(scope, ''),
		       created_at, expires_at, last_used_at, revoked_at
		from personal_access_tokens
		where account_id = $1
		order by created_at desc
	`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []Token
	for rows.Next() {
		var t Token
		if err := rows.Scan(&t.ID, &t.Name, &t.Kind, &t.ClientID, &t.Scope,
			&t.CreatedAt, &t.ExpiresAt, &t.LastUsedAt, &t.RevokedAt); err != nil {
			return nil, err
		}
		items = append(items, t)
	}
	return items, rows.Err()
}

func (s *PostgresStore) Revoke(ctx context.Context, accountID, tokenID string) error {
	tag, err := s.pool.Exec(ctx, `
		update personal_access_tokens
		set revoked_at = $3
		where id = $1 and account_id = $2 and revoked_at is null
	`, tokenID, accountID, s.now().UTC())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) RevokeByID(ctx context.Context, tokenID string) error {
	tag, err := s.pool.Exec(ctx, `
		update personal_access_tokens
		set revoked_at = $2
		where id = $1 and revoked_at is null
	`, tokenID, s.now().UTC())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) Authenticate(ctx context.Context, plaintext string) (Identity, error) {
	var (
		id       string
		identity Identity
		expires  *time.Time
		revoked  *time.Time
	)
	err := s.pool.QueryRow(ctx, `
		select id, issuer, subject, account_id, kind,
		       coalesce(scope, ''), coalesce(client_id, ''), expires_at, revoked_at
		from personal_access_tokens
		where token_hash = $1
	`, hash(plaintext)).Scan(&id, &identity.Issuer, &identity.Subject, &identity.AccountID,
		&identity.Kind, &identity.Scope, &identity.ClientID, &expires, &revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return Identity{}, ErrInvalid
	}
	if err != nil {
		return Identity{}, err
	}
	now := s.now().UTC()
	if revoked != nil || (expires != nil && now.After(*expires)) {
		return Identity{}, ErrInvalid
	}
	identity.TokenID = id
	if _, err := s.pool.Exec(ctx, `
		update personal_access_tokens set last_used_at = $2 where id = $1
	`, id, now); err != nil {
		slog.WarnContext(ctx, "update pat last_used_at", "error", err)
	}
	return identity, nil
}
