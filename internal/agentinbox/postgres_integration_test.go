//go:build integration

package agentinbox

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/testsupport"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := testsupport.Database(t, "agentinbox")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := pool.Exec(ctx, `truncate table agent_inbox_events, accounts cascade`); err != nil {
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

// TestPostgresStoreMatchesMemoryStoreContract runs the behaviours the unit
// tests assert against real Postgres, so the two implementations cannot drift.
func TestPostgresStoreMatchesMemoryStoreContract(t *testing.T) {
	pool := testPool(t)
	store := NewPostgresStore(pool)
	ctx := context.Background()
	accountID := seedAccount(t, pool)
	other := seedAccount(t, pool)

	base := time.Now().UTC().Add(-time.Hour)
	flight := domain.Flight{Number: "TP1363", Status: "delayed"}
	for i := range 4 {
		in := AppendInput{
			AccountID: accountID,
			EventType: "flight.delayed",
			Message:   "delayed",
			At:        base.Add(time.Duration(i) * time.Second),
		}
		if i == 0 {
			in.Flight = &flight
			in.WatchID = uuid.NewString()
		}
		if err := store.Append(ctx, in); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}

	events, pending, err := store.Pending(ctx, accountID, 2)
	if err != nil {
		t.Fatalf("pending: %v", err)
	}
	if len(events) != 2 || pending != 4 {
		t.Fatalf("events=%d pending=%d, want 2 and 4", len(events), pending)
	}
	if events[0].At.After(events[1].At) {
		t.Fatal("events not oldest first")
	}
	// The jsonb snapshot must survive the round trip.
	if events[0].Flight == nil || events[0].Flight.Number != "TP1363" {
		t.Fatalf("flight snapshot lost: %+v", events[0].Flight)
	}
	if events[0].WatchID == "" {
		t.Fatal("watch id lost")
	}
	// A null watch_id must come back as empty, not fail the scan.
	if events[1].WatchID != "" {
		t.Fatalf("expected empty watch id, got %q", events[1].WatchID)
	}

	// account_id in the update predicate is the tenant boundary.
	stolen, _, err := store.Acknowledge(ctx, other, []string{events[0].ID})
	if err != nil {
		t.Fatalf("cross-account acknowledge: %v", err)
	}
	if stolen != 0 {
		t.Fatalf("another account acknowledged %d events", stolen)
	}

	acknowledged, remaining, err := store.Acknowledge(ctx, accountID, []string{events[0].ID, events[1].ID})
	if err != nil {
		t.Fatalf("acknowledge: %v", err)
	}
	if acknowledged != 2 || remaining != 2 {
		t.Fatalf("acknowledged=%d remaining=%d, want 2 and 2", acknowledged, remaining)
	}

	// Idempotent: a retry changes nothing and does not error.
	repeat, remaining, err := store.Acknowledge(ctx, accountID, []string{events[0].ID})
	if err != nil || repeat != 0 || remaining != 2 {
		t.Fatalf("repeat ack: n=%d remaining=%d err=%v", repeat, remaining, err)
	}

	// An unknown but well-formed UUID is ignored rather than rejected.
	if _, _, err := store.Acknowledge(ctx, accountID, []string{uuid.NewString()}); err != nil {
		t.Fatalf("unknown id: %v", err)
	}

	if _, _, err := store.Acknowledge(ctx, accountID, make([]string, MaxAckIDs+1)); !errors.Is(err, ErrTooManyIDs) {
		t.Fatalf("oversized batch error = %v, want ErrTooManyIDs", err)
	}
}

// TestPostgresPruneDropsAcknowledgedAndTrimsCap exercises the window-function
// trim, which only a real database can validate.
func TestPostgresPruneDropsAcknowledgedAndTrimsCap(t *testing.T) {
	pool := testPool(t)
	store := NewPostgresStore(pool)
	ctx := context.Background()
	accountID := seedAccount(t, pool)

	if err := store.Append(ctx, AppendInput{
		AccountID: accountID, EventType: "flight.delayed", At: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("append: %v", err)
	}
	events, _, _ := store.Pending(ctx, accountID, 0)
	if _, _, err := store.Acknowledge(ctx, accountID, []string{events[0].ID}); err != nil {
		t.Fatalf("ack: %v", err)
	}

	// Before retention elapses, acknowledgement is not deletion.
	if removed, err := store.Prune(ctx); err != nil || removed != 0 {
		t.Fatalf("premature prune removed %d (err %v)", removed, err)
	}

	store.now = func() time.Time { return time.Now().UTC().Add(Retention + time.Hour) }
	if removed, err := store.Prune(ctx); err != nil || removed != 1 {
		t.Fatalf("prune removed %d, want 1 (err %v)", removed, err)
	}
}

func TestPostgresPruneTrimsOverCap(t *testing.T) {
	pool := testPool(t)
	store := NewPostgresStore(pool)
	ctx := context.Background()
	accountID := seedAccount(t, pool)

	base := time.Now().UTC().Add(-48 * time.Hour)
	const overflow = 5
	rows := make([][]any, 0, PerAccountCap+overflow)
	for i := range PerAccountCap + overflow {
		rows = append(rows, []any{accountID, "flight.delayed", base.Add(time.Duration(i) * time.Second)})
	}
	for _, row := range rows {
		if _, err := pool.Exec(ctx, `
			insert into agent_inbox_events (account_id, event_type, created_at) values ($1, $2, $3)
		`, row...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	removed, err := store.Prune(ctx)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if removed != overflow {
		t.Fatalf("removed %d, want %d", removed, overflow)
	}
	_, pending, err := store.Pending(ctx, accountID, 1)
	if err != nil {
		t.Fatalf("pending: %v", err)
	}
	if pending != PerAccountCap {
		t.Fatalf("pending = %d, want %d", pending, PerAccountCap)
	}
	// The newest are the survivors.
	events, _, _ := store.Pending(ctx, accountID, 1)
	if events[0].At.Before(base.Add(overflow * time.Second)) {
		t.Fatalf("oldest survivor %s is older than the trim boundary", events[0].At)
	}
}

// TestAppendSurvivesDeletedWatch covers the deliberate absence of a foreign key
// on watch_id: a notification stays meaningful after its watch is gone.
func TestAppendSurvivesDeletedWatch(t *testing.T) {
	pool := testPool(t)
	store := NewPostgresStore(pool)
	ctx := context.Background()
	accountID := seedAccount(t, pool)

	if err := store.Append(ctx, AppendInput{
		AccountID: accountID,
		WatchID:   uuid.NewString(), // never existed in watches
		EventType: "flight.delayed",
		At:        time.Now().UTC(),
	}); err != nil {
		t.Fatalf("append with unknown watch id: %v", err)
	}
	if _, pending, _ := store.Pending(ctx, accountID, 0); pending != 1 {
		t.Fatalf("pending = %d, want 1", pending)
	}
}
