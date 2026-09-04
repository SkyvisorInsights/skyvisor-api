package shares

import (
	"context"
	"testing"
	"time"
)

func TestGetByWatchesReturnsOnlyRequestedWatches(t *testing.T) {
	t.Parallel()
	store := NewMemoryStore()
	ctx := context.Background()

	for _, watchID := range []string{"w1", "w2", "w3"} {
		if _, err := store.Create(ctx, "account-1", watchID, "TP1363", "", time.Hour); err != nil {
			t.Fatalf("create %s: %v", watchID, err)
		}
	}

	links, err := store.GetByWatches(ctx, "account-1", []string{"w1", "w3"})
	if err != nil {
		t.Fatalf("GetByWatches: %v", err)
	}
	if len(links) != 2 {
		t.Fatalf("links = %d, want 2", len(links))
	}
	for _, watchID := range []string{"w1", "w3"} {
		if _, ok := links[watchID]; !ok {
			t.Fatalf("missing link for %s", watchID)
		}
	}
	if _, ok := links["w2"]; ok {
		t.Fatal("w2 was not requested but was returned")
	}
}

func TestGetByWatchesIgnoresOtherAccounts(t *testing.T) {
	t.Parallel()
	store := NewMemoryStore()
	ctx := context.Background()

	if _, err := store.Create(ctx, "account-1", "w1", "TP1363", "", time.Hour); err != nil {
		t.Fatalf("create: %v", err)
	}

	links, err := store.GetByWatches(ctx, "account-2", []string{"w1"})
	if err != nil {
		t.Fatalf("GetByWatches: %v", err)
	}
	if len(links) != 0 {
		t.Fatalf("links = %d, want 0: another account's share leaked", len(links))
	}
}

func TestGetByWatchesOmitsExpiredShares(t *testing.T) {
	t.Parallel()
	store := NewMemoryStore()
	ctx := context.Background()

	if _, err := store.Create(ctx, "account-1", "w1", "TP1363", "", time.Nanosecond); err != nil {
		t.Fatalf("create: %v", err)
	}
	// Advance past the share's expiry without sleeping.
	store.now = func() time.Time { return time.Now().UTC().Add(time.Hour) }

	links, err := store.GetByWatches(ctx, "account-1", []string{"w1"})
	if err != nil {
		t.Fatalf("GetByWatches: %v", err)
	}
	if len(links) != 0 {
		t.Fatalf("links = %d, want 0: expired share was returned", len(links))
	}
}

func TestGetByWatchesWithNoIDs(t *testing.T) {
	t.Parallel()
	store := NewMemoryStore()

	links, err := store.GetByWatches(context.Background(), "account-1", nil)
	if err != nil {
		t.Fatalf("GetByWatches: %v", err)
	}
	if len(links) != 0 {
		t.Fatalf("links = %d, want 0", len(links))
	}
}
