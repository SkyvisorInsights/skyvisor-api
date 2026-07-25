package aviation

import (
	"context"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

func TestCachedSourceHitsTTL(t *testing.T) {
	t.Parallel()
	inner := &countingSource{flight: domain.Flight{Number: "TP1363", Status: "active"}}
	cached := NewCachedSource(inner, time.Minute, time.Millisecond)
	ctx := context.Background()
	if _, err := cached.Flight(ctx, "TP1363"); err != nil {
		t.Fatalf("first: %v", err)
	}
	if _, err := cached.Flight(ctx, "TP1363"); err != nil {
		t.Fatalf("second: %v", err)
	}
	if inner.calls != 1 {
		t.Fatalf("inner calls = %d, want 1", inner.calls)
	}
}

type countingSource struct {
	flight domain.Flight
	calls  int
}

func (c *countingSource) Flight(context.Context, string) (domain.Flight, error) {
	c.calls++
	return c.flight, nil
}
