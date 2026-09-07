//go:build integration

package oauth

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/testsupport"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := testsupport.Database(t, "oauth")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := pool.Exec(ctx, `truncate table oauth_authorization_codes, oauth_clients, personal_access_tokens, accounts cascade`); err != nil {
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

func seedClient(t *testing.T, store *PostgresStore) Client {
	t.Helper()
	client, err := store.RegisterClient(context.Background(), RegisterInput{
		ClientName:   "Integration Agent",
		RedirectURIs: []string{"http://127.0.0.1:9231/callback"},
	})
	if err != nil {
		t.Fatalf("register client: %v", err)
	}
	return client
}

// TestPostgresStoreMatchesMemoryStoreContract asserts the behaviours the unit
// tests check against MemoryStore also hold against real Postgres. The unit
// suite is only trustworthy if the two implementations do not drift.
func TestPostgresStoreMatchesMemoryStoreContract(t *testing.T) {
	pool := testPool(t)
	store := NewPostgresStore(pool)
	ctx := context.Background()

	client := seedClient(t, store)
	if client.TokenEndpointAuthMethod != "none" {
		t.Fatalf("auth method = %q, want none", client.TokenEndpointAuthMethod)
	}

	fetched, err := store.GetClient(ctx, client.ClientID)
	if err != nil {
		t.Fatalf("get client: %v", err)
	}
	if !fetched.AllowsRedirect("http://127.0.0.1:9231/callback") {
		t.Fatal("registered redirect not allowed after round trip")
	}
	if fetched.AllowsRedirect("http://127.0.0.1:9231/callback/evil") {
		t.Fatal("prefix match accepted after round trip")
	}

	if _, err := store.GetClient(ctx, "svc_missing"); !errors.Is(err, ErrClientNotFound) {
		t.Fatalf("missing client error = %v", err)
	}

	accountID := seedAccount(t, pool)
	code, err := store.CreateCode(ctx, CodeInput{
		ClientID:      client.ClientID,
		AccountID:     accountID,
		Issuer:        "https://issuer.test",
		Subject:       "oidc|alice",
		RedirectURI:   "http://127.0.0.1:9231/callback",
		CodeChallenge: challengeFor(testVerifier),
		Scope:         ScopeRead + " " + ScopeAct,
		Resource:      "https://mcp.skyvisor.test",
	})
	if err != nil {
		t.Fatalf("create code: %v", err)
	}

	granted, err := store.ConsumeCode(ctx, code)
	if err != nil {
		t.Fatalf("consume code: %v", err)
	}
	if granted.AccountID != accountID || granted.Scope != ScopeRead+" "+ScopeAct {
		t.Fatalf("unexpected grant: %+v", granted)
	}
	if granted.Resource != "https://mcp.skyvisor.test" {
		t.Fatalf("resource not round-tripped: %q", granted.Resource)
	}

	replayed, err := store.ConsumeCode(ctx, code)
	if !errors.Is(err, ErrCodeReplayed) {
		t.Fatalf("replay error = %v, want ErrCodeReplayed", err)
	}
	if replayed.AccountID != accountID || replayed.ClientID != client.ClientID {
		t.Fatalf("replay must identify the grant to revoke: %+v", replayed)
	}

	if _, err := store.ConsumeCode(ctx, "svr_code_unknown"); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("unknown code error = %v", err)
	}
}

// TestConsumeCodeIsSingleUseUnderConcurrency is the reason the redemption is a
// single UPDATE with a `consumed_at is null` predicate. Only a real database
// can demonstrate that two simultaneous redemptions cannot both succeed, which
// is what stops an intercepted code being used alongside the legitimate one.
func TestConsumeCodeIsSingleUseUnderConcurrency(t *testing.T) {
	pool := testPool(t)
	store := NewPostgresStore(pool)
	ctx := context.Background()

	client := seedClient(t, store)
	accountID := seedAccount(t, pool)
	code, err := store.CreateCode(ctx, CodeInput{
		ClientID:      client.ClientID,
		AccountID:     accountID,
		Issuer:        "https://issuer.test",
		Subject:       "oidc|alice",
		RedirectURI:   "http://127.0.0.1:9231/callback",
		CodeChallenge: challengeFor(testVerifier),
		Scope:         ScopeRead,
	})
	if err != nil {
		t.Fatalf("create code: %v", err)
	}

	const attempts = 8
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		successes int
		replays   int
	)
	wg.Add(attempts)
	for range attempts {
		go func() {
			defer wg.Done()
			_, err := store.ConsumeCode(ctx, code)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				successes++
			case errors.Is(err, ErrCodeReplayed):
				replays++
			}
		}()
	}
	wg.Wait()

	if successes != 1 {
		t.Fatalf("successes = %d, want exactly 1", successes)
	}
	if successes+replays != attempts {
		t.Fatalf("unexpected outcomes: %d successes, %d replays, %d attempts", successes, replays, attempts)
	}
}

func TestPostgresExpiredCodeIsRejectedAndPruned(t *testing.T) {
	pool := testPool(t)
	store := NewPostgresStore(pool)
	ctx := context.Background()

	client := seedClient(t, store)
	accountID := seedAccount(t, pool)
	code, err := store.CreateCode(ctx, CodeInput{
		ClientID:      client.ClientID,
		AccountID:     accountID,
		Issuer:        "https://issuer.test",
		Subject:       "oidc|alice",
		RedirectURI:   "http://127.0.0.1:9231/callback",
		CodeChallenge: challengeFor(testVerifier),
		Scope:         ScopeRead,
	})
	if err != nil {
		t.Fatalf("create code: %v", err)
	}

	// Advance the store's clock past the code's lifetime rather than sleeping.
	store.now = func() time.Time { return time.Now().UTC().Add(CodeTTL + time.Second) }

	if _, err := store.ConsumeCode(ctx, code); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("expired code error = %v, want ErrInvalidCode", err)
	}
	n, err := store.DeleteExpiredCodes(ctx)
	if err != nil {
		t.Fatalf("delete expired: %v", err)
	}
	if n != 1 {
		t.Fatalf("pruned %d, want 1", n)
	}
}

// TestRegisterClientRejectsConfidentialAtTheDatabase confirms the check
// constraint backs up the application-level rule, so a future code path cannot
// quietly create a client with a secret.
func TestRegisterClientRejectsConfidentialAtTheDatabase(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	_, err := pool.Exec(ctx, `
		insert into oauth_clients (client_id, client_name, redirect_uris, token_endpoint_auth_method)
		values ('svc_bad', 'Bad', array['https://example.com/cb'], 'client_secret_basic')
	`)
	if err == nil {
		t.Fatal("database accepted a confidential client")
	}
}
