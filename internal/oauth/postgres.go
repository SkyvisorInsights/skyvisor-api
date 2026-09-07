package oauth

import (
	"context"
	"errors"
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

func (s *PostgresStore) RegisterClient(ctx context.Context, in RegisterInput) (Client, error) {
	if err := in.Validate(); err != nil {
		return Client{}, err
	}
	clientID, err := newClientID()
	if err != nil {
		return Client{}, err
	}
	now := s.now().UTC()
	_, err = s.pool.Exec(ctx, `
		insert into oauth_clients
			(client_id, client_name, redirect_uris, grant_types, response_types,
			 token_endpoint_auth_method, scope, software_id, software_version, created_at)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
	`, clientID, in.ClientName, in.RedirectURIs, in.GrantTypes, in.ResponseTypes,
		in.TokenEndpointAuthMethod, in.Scope, nullable(in.SoftwareID), nullable(in.SoftwareVersion), now)
	if err != nil {
		return Client{}, err
	}
	return Client{
		ClientID:                clientID,
		ClientName:              in.ClientName,
		RedirectURIs:            in.RedirectURIs,
		GrantTypes:              in.GrantTypes,
		ResponseTypes:           in.ResponseTypes,
		TokenEndpointAuthMethod: in.TokenEndpointAuthMethod,
		Scope:                   in.Scope,
		SoftwareID:              in.SoftwareID,
		SoftwareVersion:         in.SoftwareVersion,
		CreatedAt:               now,
	}, nil
}

func (s *PostgresStore) GetClient(ctx context.Context, clientID string) (Client, error) {
	var (
		c        Client
		software *string
		version  *string
	)
	err := s.pool.QueryRow(ctx, `
		select client_id, client_name, redirect_uris, grant_types, response_types,
		       token_endpoint_auth_method, scope, software_id, software_version, created_at
		from oauth_clients
		where client_id = $1
	`, clientID).Scan(&c.ClientID, &c.ClientName, &c.RedirectURIs, &c.GrantTypes, &c.ResponseTypes,
		&c.TokenEndpointAuthMethod, &c.Scope, &software, &version, &c.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Client{}, ErrClientNotFound
	}
	if err != nil {
		return Client{}, err
	}
	if software != nil {
		c.SoftwareID = *software
	}
	if version != nil {
		c.SoftwareVersion = *version
	}
	return c, nil
}

func (s *PostgresStore) CreateCode(ctx context.Context, in CodeInput) (string, error) {
	code, err := newCode()
	if err != nil {
		return "", err
	}
	now := s.now().UTC()
	_, err = s.pool.Exec(ctx, `
		insert into oauth_authorization_codes
			(code_hash, client_id, account_id, issuer, subject, redirect_uri,
			 code_challenge, code_challenge_method, scope, resource, created_at, expires_at)
		values ($1, $2, $3, $4, $5, $6, $7, 'S256', $8, $9, $10, $11)
	`, hashCode(code), in.ClientID, in.AccountID, in.Issuer, in.Subject, in.RedirectURI,
		in.CodeChallenge, in.Scope, nullable(in.Resource), now, now.Add(CodeTTL))
	if err != nil {
		return "", err
	}
	return code, nil
}

// ConsumeCode redeems a code in one statement. The `consumed_at is null`
// predicate in the UPDATE is what makes redemption single-use under
// concurrency: two simultaneous redemptions of the same code cannot both
// match, so exactly one wins and the loser is reported as a replay.
func (s *PostgresStore) ConsumeCode(ctx context.Context, code string) (AuthorizationCode, error) {
	var (
		out      AuthorizationCode
		resource *string
	)
	now := s.now().UTC()
	err := s.pool.QueryRow(ctx, `
		update oauth_authorization_codes
		set consumed_at = $2
		where code_hash = $1 and consumed_at is null and expires_at > $2
		returning client_id, account_id, issuer, subject, redirect_uri, code_challenge, scope, resource
	`, hashCode(code), now).Scan(&out.ClientID, &out.AccountID, &out.Issuer, &out.Subject,
		&out.RedirectURI, &out.CodeChallenge, &out.Scope, &resource)
	if errors.Is(err, pgx.ErrNoRows) {
		// The update matched nothing. Distinguish a code that was already
		// redeemed from one that never existed or has expired: a replay means
		// the code may have been intercepted, and the caller revokes the
		// grant rather than just returning an error.
		var consumed *time.Time
		lookupErr := s.pool.QueryRow(ctx, `
			select consumed_at from oauth_authorization_codes where code_hash = $1
		`, hashCode(code)).Scan(&consumed)
		if lookupErr == nil && consumed != nil {
			var replayed AuthorizationCode
			if idErr := s.pool.QueryRow(ctx, `
				select client_id, account_id from oauth_authorization_codes where code_hash = $1
			`, hashCode(code)).Scan(&replayed.ClientID, &replayed.AccountID); idErr == nil {
				return replayed, ErrCodeReplayed
			}
			return AuthorizationCode{}, ErrCodeReplayed
		}
		return AuthorizationCode{}, ErrInvalidCode
	}
	if err != nil {
		return AuthorizationCode{}, err
	}
	if resource != nil {
		out.Resource = *resource
	}
	return out, nil
}

func (s *PostgresStore) DeleteExpiredCodes(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `
		delete from oauth_authorization_codes where expires_at < $1
	`, s.now().UTC())
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func nullable(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

var _ Store = (*PostgresStore)(nil)
