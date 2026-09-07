//go:build integration

package pats

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/testsupport"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := testsupport.Database(t, "pats")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := pool.Exec(ctx, `truncate table personal_access_tokens, oauth_clients, accounts cascade`); err != nil {
		t.Fatalf("clean test database: %v", err)
	}
	return pool
}

func seedAccount(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	id := uuid.NewString()
	if _, err := pool.Exec(context.Background(), `insert into accounts (id) values ($1)`, id); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	return id
}

func seedClient(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	id := "svc_" + uuid.NewString()[:16]
	if _, err := pool.Exec(context.Background(), `
		insert into oauth_clients (client_id, client_name, redirect_uris)
		values ($1, 'Integration Agent', array['http://127.0.0.1:9231/callback'])
	`, id); err != nil {
		t.Fatalf("seed client: %v", err)
	}
	return id
}

// TestPostgresPATRoundTrip covers the user-minted path against real Postgres.
// The SQL grew columns when OAuth tokens moved into this table, and a mismatch
// between the column list and the scan targets is invisible to the unit suite.
func TestPostgresPATRoundTrip(t *testing.T) {
	pool := testPool(t)
	store := NewPostgresStore(pool)
	ctx := context.Background()
	accountID := seedAccount(t, pool)

	created, err := store.Create(ctx, CreateInput{
		AccountID: accountID,
		Issuer:    "https://issuer.test",
		Subject:   "oidc|alice",
		Name:      "laptop",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if created.Token.Kind != KindPAT {
		t.Fatalf("kind = %q, want %q", created.Token.Kind, KindPAT)
	}
	if !IsPAT(created.Plaintext) {
		t.Fatalf("plaintext not recognised: %q", created.Plaintext)
	}

	identity, err := store.Authenticate(ctx, created.Plaintext)
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	if identity.AccountID != accountID || identity.Kind != KindPAT {
		t.Fatalf("unexpected identity: %+v", identity)
	}
	if identity.Scope != "" || identity.ClientID != "" {
		t.Fatalf("user-minted PAT must carry no scope or client: %+v", identity)
	}
	if identity.TokenID != created.Token.ID {
		t.Fatalf("token id = %q, want %q", identity.TokenID, created.Token.ID)
	}

	listed, err := store.List(ctx, accountID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(listed) != 1 || listed[0].Kind != KindPAT {
		t.Fatalf("unexpected list: %+v", listed)
	}

	if err := store.Revoke(ctx, accountID, created.Token.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, err := store.Authenticate(ctx, created.Plaintext); !errors.Is(err, ErrInvalid) {
		t.Fatalf("revoked token error = %v, want ErrInvalid", err)
	}
}

// TestPostgresOAuthTokenRoundTrip covers the delegated path, including the
// scope and client that authorization depends on downstream.
func TestPostgresOAuthTokenRoundTrip(t *testing.T) {
	pool := testPool(t)
	store := NewPostgresStore(pool)
	ctx := context.Background()
	accountID := seedAccount(t, pool)
	clientID := seedClient(t, pool)

	access, err := store.Create(ctx, CreateInput{
		AccountID: accountID,
		Issuer:    "https://issuer.test",
		Subject:   "oidc|alice",
		Name:      "OAuth access token",
		TTL:       time.Hour,
		Kind:      KindOAuthAccess,
		ClientID:  clientID,
		Scope:     "skyvisor:read skyvisor:act",
	})
	if err != nil {
		t.Fatalf("create access: %v", err)
	}
	if kind, _ := KindFromToken(access.Plaintext); kind != KindOAuthAccess {
		t.Fatalf("access token prefix wrong: %q", access.Plaintext)
	}

	identity, err := store.Authenticate(ctx, access.Plaintext)
	if err != nil {
		t.Fatalf("authenticate access: %v", err)
	}
	if identity.Kind != KindOAuthAccess || identity.ClientID != clientID {
		t.Fatalf("unexpected identity: %+v", identity)
	}
	if identity.Scope != "skyvisor:read skyvisor:act" {
		t.Fatalf("scope = %q", identity.Scope)
	}

	// Refresh rotation: the replacement records what it superseded.
	refresh, err := store.Create(ctx, CreateInput{
		AccountID: accountID,
		Issuer:    "https://issuer.test",
		Subject:   "oidc|alice",
		Name:      "OAuth refresh token",
		TTL:       24 * time.Hour,
		Kind:      KindOAuthRefresh,
		ClientID:  clientID,
		Scope:     "skyvisor:read",
	})
	if err != nil {
		t.Fatalf("create refresh: %v", err)
	}
	rotated, err := store.Create(ctx, CreateInput{
		AccountID:   accountID,
		Issuer:      "https://issuer.test",
		Subject:     "oidc|alice",
		Name:        "OAuth refresh token",
		TTL:         24 * time.Hour,
		Kind:        KindOAuthRefresh,
		ClientID:    clientID,
		Scope:       "skyvisor:read",
		RotatedFrom: refresh.Token.ID,
	})
	if err != nil {
		t.Fatalf("create rotated refresh: %v", err)
	}

	if err := store.RevokeByID(ctx, refresh.Token.ID); err != nil {
		t.Fatalf("revoke by id: %v", err)
	}
	if _, err := store.Authenticate(ctx, refresh.Plaintext); !errors.Is(err, ErrInvalid) {
		t.Fatalf("rotated-away token still valid: %v", err)
	}
	if _, err := store.Authenticate(ctx, rotated.Plaintext); err != nil {
		t.Fatalf("replacement token rejected: %v", err)
	}

	if err := store.RevokeByID(ctx, uuid.NewString()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoke unknown id error = %v, want ErrNotFound", err)
	}
}

// TestPostgresRejectsInvalidKindClientPairing checks the database constraint
// rather than only the Go guard, so an OAuth token can never exist without an
// owning client to revoke it with.
func TestPostgresRejectsInvalidKindClientPairing(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	accountID := seedAccount(t, pool)

	// OAuth kind with no client.
	_, err := pool.Exec(ctx, `
		insert into personal_access_tokens (account_id, issuer, subject, name, token_hash, expires_at, kind)
		values ($1, 'https://issuer.test', 'oidc|alice', 'x', '\x00', now() + interval '1 hour', 'oauth_access')
	`, accountID)
	if err == nil {
		t.Fatal("database accepted an OAuth token with no client_id")
	}

	// Unknown kind.
	_, err = pool.Exec(ctx, `
		insert into personal_access_tokens (account_id, issuer, subject, name, token_hash, kind)
		values ($1, 'https://issuer.test', 'oidc|alice', 'x', '\x01', 'nonsense')
	`, accountID)
	if err == nil {
		t.Fatal("database accepted an unknown token kind")
	}
}

func TestPostgresExpiredTokenIsRejected(t *testing.T) {
	pool := testPool(t)
	store := NewPostgresStore(pool)
	ctx := context.Background()
	accountID := seedAccount(t, pool)

	created, err := store.Create(ctx, CreateInput{
		AccountID: accountID,
		Issuer:    "https://issuer.test",
		Subject:   "oidc|alice",
		Name:      "short-lived",
		TTL:       time.Hour,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	store.now = func() time.Time { return time.Now().UTC().Add(2 * time.Hour) }
	if _, err := store.Authenticate(ctx, created.Plaintext); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expired token error = %v, want ErrInvalid", err)
	}
}
