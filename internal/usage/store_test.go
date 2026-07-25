package usage

import (
	"testing"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

func TestMemoryStoreLimits(t *testing.T) {
	t.Parallel()
	store := NewMemoryStore()
	if err := store.Consume(t.Context(), "a1", domain.UsageKindMCPAction, 0); err != ErrLimitReached {
		t.Fatalf("action limit 0: %v", err)
	}
	if err := store.Consume(t.Context(), "a1", domain.UsageKindMCPRead, 2); err != nil {
		t.Fatal(err)
	}
	if err := store.Consume(t.Context(), "a1", domain.UsageKindMCPRead, 2); err != nil {
		t.Fatal(err)
	}
	if err := store.Consume(t.Context(), "a1", domain.UsageKindMCPRead, 2); err != ErrLimitReached {
		t.Fatalf("third read: %v", err)
	}
	reads, actions, assistant, day, err := store.Snapshot(t.Context(), "a1")
	if err != nil || reads != 2 || actions != 0 || assistant != 0 || day == "" {
		t.Fatalf("snapshot = %d %d %d %s err=%v", reads, actions, assistant, day, err)
	}
}
