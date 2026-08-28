package situation

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

// fakeLease lets a test decide who wins the election without a database.
type fakeLease struct {
	granted  bool
	attempts atomic.Int32
	released atomic.Bool
}

func (f *fakeLease) Acquire(context.Context) (bool, error) {
	f.attempts.Add(1)
	return f.granted, nil
}

func (f *fakeLease) Release(context.Context) { f.released.Store(true) }

func TestSchedulerWithoutALeaseDoesNotPoll(t *testing.T) {
	collector := scripted("sigmet.intl", time.Minute)

	scheduler := NewScheduler(NewRegistry(collector), NewMemoryStore())
	scheduler.now = func() time.Time { return time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC) }
	lease := &fakeLease{granted: false}
	scheduler.Lease = lease

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	// Every replica runs this loop. Without single-writer election, N replicas
	// multiply every upstream's request rate by N against one egress IP, and
	// CoinGecko and OpenSky both ban by IP.
	if got := collector.calls.Load(); got != 0 {
		t.Errorf("collected %d times without the lease, want 0", got)
	}
	if lease.attempts.Load() == 0 {
		t.Error("the scheduler never tried to acquire the lease")
	}
}

func TestSchedulerWithTheLeasePolls(t *testing.T) {
	collector := scripted("sigmet.intl", time.Minute)

	scheduler := NewScheduler(NewRegistry(collector), NewMemoryStore())
	scheduler.now = func() time.Time { return time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC) }
	scheduler.Lease = &fakeLease{granted: true}

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got := collector.calls.Load(); got != 1 {
		t.Errorf("collected %d times, want 1", got)
	}
}

func TestSchedulerWithNoLeaseConfiguredStillPolls(t *testing.T) {
	// Single-process development and the unit tests have no database to elect
	// against. An absent lease means "I am the only writer", not "do nothing".
	collector := scripted("sigmet.intl", time.Minute)

	scheduler := NewScheduler(NewRegistry(collector), NewMemoryStore())
	scheduler.now = func() time.Time { return time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC) }

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got := collector.calls.Load(); got != 1 {
		t.Errorf("collected %d times, want 1", got)
	}
}

func TestSchedulerReleasesTheLeaseWhenItStops(t *testing.T) {
	scheduler := NewScheduler(NewRegistry(scripted("sigmet.intl", time.Hour)), NewMemoryStore())
	scheduler.Tick = time.Millisecond
	lease := &fakeLease{granted: true}
	scheduler.Lease = lease

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { scheduler.Run(ctx); close(done) }()

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return")
	}

	// A shutdown that keeps the lock would leave the next replica idle until
	// the connection is reaped, stalling ingestion across a rolling deploy.
	if !lease.released.Load() {
		t.Error("the lease was not released on shutdown")
	}
}

// Referenced so the domain import stays meaningful if the fixtures move.
var _ = domain.PlanFree
