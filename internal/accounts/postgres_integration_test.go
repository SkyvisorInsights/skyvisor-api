//go:build integration

package accounts

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/database"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPostgresStoreResolve(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	if err := database.Migrate(databaseURL); err != nil {
		t.Fatalf("migrate test database: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatalf("create pool: %v", err)
	}
	if _, err := pool.Exec(ctx, `truncate table accounts cascade`); err != nil {
		t.Fatalf("clean test database: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_, _ = pool.Exec(cleanupCtx, `truncate table accounts cascade`)
		pool.Close()
	})

	store := NewPostgresStore(pool)
	identity := Identity{Issuer: "https://issuer.test", Subject: "oidc|alice"}

	first, err := store.Resolve(ctx, identity)
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	second, err := store.Resolve(ctx, identity)
	if err != nil {
		t.Fatalf("Resolve(existing) error = %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("Resolve(existing) ID = %q, want %q", second.ID, first.ID)
	}

	// Concurrent first-sight resolution must converge on a single account.
	concurrent := Identity{Issuer: "https://issuer.test", Subject: "oidc|carol"}
	const racers = 8
	results := make([]string, racers)
	var wg sync.WaitGroup
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(slot int) {
			defer wg.Done()
			account, resolveErr := store.Resolve(ctx, concurrent)
			if resolveErr != nil {
				t.Errorf("concurrent Resolve() error = %v", resolveErr)
				return
			}
			results[slot] = account.ID
		}(i)
	}
	wg.Wait()
	for _, id := range results {
		if id != results[0] {
			t.Fatalf("concurrent Resolve() diverged: %v", results)
		}
	}

	var accountCount int
	if err := pool.QueryRow(ctx, `select count(*) from accounts`).Scan(&accountCount); err != nil {
		t.Fatalf("count accounts: %v", err)
	}
	if accountCount != 2 {
		t.Fatalf("account count = %d, want 2 (orphan accounts leaked)", accountCount)
	}
}
