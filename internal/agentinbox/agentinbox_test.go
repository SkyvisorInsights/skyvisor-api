package agentinbox

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

func appendN(t *testing.T, store Store, accountID string, n int, base time.Time) {
	t.Helper()
	for i := range n {
		if err := store.Append(context.Background(), AppendInput{
			AccountID: accountID,
			WatchID:   "11111111-1111-1111-1111-111111111111",
			EventType: "flight.delayed",
			Message:   "delayed",
			At:        base.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
}

func TestNormalizeLimit(t *testing.T) {
	t.Parallel()
	for in, want := range map[int]int{0: DefaultLimit, -5: DefaultLimit, 1: 1, 50: 50, MaxLimit: MaxLimit, MaxLimit + 1: MaxLimit, 10000: MaxLimit} {
		if got := NormalizeLimit(in); got != want {
			t.Fatalf("NormalizeLimit(%d) = %d, want %d", in, got, want)
		}
	}
}

func TestPendingIsOldestFirstAndReportsTotal(t *testing.T) {
	t.Parallel()
	store := NewMemoryStore()
	base := time.Now().UTC().Add(-time.Hour)
	appendN(t, store, "acct-1", 5, base)

	events, pending, err := store.Pending(context.Background(), "acct-1", 3)
	if err != nil {
		t.Fatalf("pending: %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("returned %d events, want 3", len(events))
	}
	// The total must count everything unacknowledged, not just this page, or an
	// agent cannot tell that draining again is worthwhile.
	if pending != 5 {
		t.Fatalf("pending = %d, want 5", pending)
	}
	for i := 1; i < len(events); i++ {
		if events[i].At.Before(events[i-1].At) {
			t.Fatalf("events out of order at %d", i)
		}
	}
}

func TestAcknowledgeIsScopedToAccount(t *testing.T) {
	t.Parallel()
	store := NewMemoryStore()
	base := time.Now().UTC()
	appendN(t, store, "acct-1", 2, base)
	appendN(t, store, "acct-2", 2, base)

	mine, _, err := store.Pending(context.Background(), "acct-1", 0)
	if err != nil {
		t.Fatalf("pending: %v", err)
	}

	// Another account must not be able to acknowledge these by ID.
	acknowledged, pending, err := store.Acknowledge(context.Background(), "acct-2", []string{mine[0].ID})
	if err != nil {
		t.Fatalf("cross-account acknowledge: %v", err)
	}
	if acknowledged != 0 {
		t.Fatalf("acknowledged %d across accounts, want 0", acknowledged)
	}
	if pending != 2 {
		t.Fatalf("other account pending = %d, want 2", pending)
	}
	if _, stillPending, _ := store.Pending(context.Background(), "acct-1", 0); stillPending != 2 {
		t.Fatalf("owner pending = %d, want 2 (untouched)", stillPending)
	}
}

func TestAcknowledgeIsIdempotent(t *testing.T) {
	t.Parallel()
	store := NewMemoryStore()
	appendN(t, store, "acct-1", 2, time.Now().UTC())
	events, _, _ := store.Pending(context.Background(), "acct-1", 0)

	first, pending, err := store.Acknowledge(context.Background(), "acct-1", []string{events[0].ID})
	if err != nil || first != 1 || pending != 1 {
		t.Fatalf("first ack: n=%d pending=%d err=%v", first, pending, err)
	}
	// A retry after a timeout must not error, and must not double-count.
	second, pending, err := store.Acknowledge(context.Background(), "acct-1", []string{events[0].ID})
	if err != nil {
		t.Fatalf("repeat ack: %v", err)
	}
	if second != 0 {
		t.Fatalf("repeat ack counted %d, want 0", second)
	}
	if pending != 1 {
		t.Fatalf("pending = %d, want 1", pending)
	}
	// Unknown IDs are ignored rather than rejected.
	if _, _, err := store.Acknowledge(context.Background(), "acct-1", []string{"99999999-9999-9999-9999-999999999999"}); err != nil {
		t.Fatalf("unknown id ack: %v", err)
	}
}

func TestAcknowledgeRejectsOversizedBatch(t *testing.T) {
	t.Parallel()
	store := NewMemoryStore()
	ids := make([]string, MaxAckIDs+1)
	for i := range ids {
		ids[i] = "99999999-9999-9999-9999-999999999999"
	}
	if _, _, err := store.Acknowledge(context.Background(), "acct-1", ids); !errors.Is(err, ErrTooManyIDs) {
		t.Fatalf("error = %v, want ErrTooManyIDs", err)
	}
}

func TestAcknowledgedEventsLeaveTheQueueButNotTheRecord(t *testing.T) {
	t.Parallel()
	store := NewMemoryStore()
	appendN(t, store, "acct-1", 1, time.Now().UTC())
	events, _, _ := store.Pending(context.Background(), "acct-1", 0)
	if _, _, err := store.Acknowledge(context.Background(), "acct-1", []string{events[0].ID}); err != nil {
		t.Fatalf("ack: %v", err)
	}

	if _, pending, _ := store.Pending(context.Background(), "acct-1", 0); pending != 0 {
		t.Fatalf("pending = %d, want 0", pending)
	}
	// Acknowledgement is not deletion: retention has not elapsed, so the row
	// is still there. This is what bounds the damage of letting a read-only
	// grant acknowledge.
	removed, err := store.Prune(context.Background())
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if removed != 0 {
		t.Fatalf("prune removed %d before retention elapsed, want 0", removed)
	}
}

func TestPruneDropsAcknowledgedPastRetention(t *testing.T) {
	t.Parallel()
	store := NewMemoryStore()
	appendN(t, store, "acct-1", 1, time.Now().UTC())
	events, _, _ := store.Pending(context.Background(), "acct-1", 0)
	if _, _, err := store.Acknowledge(context.Background(), "acct-1", []string{events[0].ID}); err != nil {
		t.Fatalf("ack: %v", err)
	}

	store.now = func() time.Time { return time.Now().UTC().Add(Retention + time.Hour) }
	removed, err := store.Prune(context.Background())
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed %d, want 1", removed)
	}
}

func TestPruneTrimsAccountsOverTheCap(t *testing.T) {
	t.Parallel()
	store := NewMemoryStore()
	base := time.Now().UTC().Add(-24 * time.Hour)
	appendN(t, store, "acct-1", PerAccountCap+10, base)

	removed, err := store.Prune(context.Background())
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if removed != 10 {
		t.Fatalf("removed %d, want 10", removed)
	}
	_, pending, _ := store.Pending(context.Background(), "acct-1", 1)
	if pending != PerAccountCap {
		t.Fatalf("pending = %d, want %d", pending, PerAccountCap)
	}
	// The newest survive: they are the ones still worth acting on.
	events, _, _ := store.Pending(context.Background(), "acct-1", MaxLimit)
	if events[0].At.Before(base.Add(10 * time.Second)) {
		t.Fatalf("oldest surviving event is too old: %s", events[0].At)
	}
}

func TestAppendCopiesTheFlightSnapshot(t *testing.T) {
	t.Parallel()
	store := NewMemoryStore()
	flight := domain.Flight{Number: "TP1363", Status: "delayed"}
	if err := store.Append(context.Background(), AppendInput{
		AccountID: "acct-1",
		EventType: "flight.delayed",
		Flight:    &flight,
		At:        time.Now().UTC(),
	}); err != nil {
		t.Fatalf("append: %v", err)
	}
	// Mutating the caller's struct afterwards must not change the queued
	// event: a drain describes what changed, not the state now.
	flight.Status = "landed"

	events, _, _ := store.Pending(context.Background(), "acct-1", 0)
	if events[0].Flight == nil {
		t.Fatal("flight snapshot missing")
	}
	if events[0].Flight.Status != "delayed" {
		t.Fatalf("snapshot status = %q, want delayed", events[0].Flight.Status)
	}
}

func TestIDsAreUUIDShaped(t *testing.T) {
	t.Parallel()
	store := NewMemoryStore()
	appendN(t, store, "acct-1", 1, time.Now().UTC())
	events, _, _ := store.Pending(context.Background(), "acct-1", 0)
	// The column is uuid and the handler validates the shape, so the memory
	// store must not invent an ID format production would reject.
	if len(events[0].ID) != 36 || strings.Count(events[0].ID, "-") != 4 {
		t.Fatalf("id %q is not UUID-shaped", events[0].ID)
	}
}
