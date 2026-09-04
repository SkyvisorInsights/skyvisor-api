package watches

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

func TestPollRefreshesWatchesConcurrently(t *testing.T) {
	t.Parallel()
	const (
		watchCount = 12
		limit      = 4
	)

	store := &stubActiveStore{items: activeWatches(watchCount)}
	flights := newBlockingSource()
	worker := &Worker{Store: store, Flights: flights, MaxConcurrent: limit}

	done := make(chan struct{})
	go func() {
		worker.poll(context.Background())
		close(done)
	}()

	// The first batch must reach the ceiling: a serial loop only ever has one
	// lookup in flight, so this blocks until the test times out.
	flights.waitForInFlight(t, limit)
	if got := flights.peakInFlight(); got > limit {
		t.Fatalf("peak concurrent lookups = %d, want at most %d", got, limit)
	}
	flights.release()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("poll did not finish")
	}
	if got := flights.total(); got != watchCount {
		t.Fatalf("lookups = %d, want %d", got, watchCount)
	}
	if got := flights.peakInFlight(); got > limit {
		t.Fatalf("peak concurrent lookups = %d, want at most %d", got, limit)
	}
}

func TestPollStopsWhenContextCancelled(t *testing.T) {
	t.Parallel()
	store := &stubActiveStore{items: activeWatches(50)}
	flights := newBlockingSource()
	flights.release()
	worker := &Worker{Store: store, Flights: flights, MaxConcurrent: 2}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan struct{})
	go func() {
		worker.poll(ctx)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("poll ignored a cancelled context")
	}
}

func activeWatches(n int) []ActiveWatch {
	items := make([]ActiveWatch, 0, n)
	for i := range n {
		items = append(items, ActiveWatch{
			ID:           "watch-" + string(rune('a'+i%26)) + string(rune('0'+i/26)),
			AccountID:    "account-1",
			FlightNumber: "TP" + string(rune('0'+i%10)),
		})
	}
	return items
}

type stubActiveStore struct {
	Store
	items []ActiveWatch
}

func (s *stubActiveStore) ListActive(context.Context) ([]ActiveWatch, error) {
	return s.items, nil
}

func (s *stubActiveStore) UpdateSnapshot(context.Context, string, *domain.Flight, string, time.Time) error {
	return nil
}

// blockingSource holds every lookup open until released, so the test can
// observe how many run at once.
type blockingSource struct {
	gate     chan struct{}
	once     sync.Once
	inFlight atomic.Int64
	peak     atomic.Int64
	calls    atomic.Int64
}

func newBlockingSource() *blockingSource {
	return &blockingSource{gate: make(chan struct{})}
}

func (b *blockingSource) Flight(ctx context.Context, _ string) (domain.Flight, error) {
	current := b.inFlight.Add(1)
	for {
		peak := b.peak.Load()
		if current <= peak || b.peak.CompareAndSwap(peak, current) {
			break
		}
	}
	defer b.inFlight.Add(-1)
	b.calls.Add(1)
	select {
	case <-b.gate:
	case <-ctx.Done():
		return domain.Flight{}, ctx.Err()
	}
	return domain.Flight{Number: "TP1", Status: "active"}, nil
}

func (b *blockingSource) release()            { b.once.Do(func() { close(b.gate) }) }
func (b *blockingSource) peakInFlight() int64 { return b.peak.Load() }
func (b *blockingSource) total() int64        { return b.calls.Load() }

func (b *blockingSource) waitForInFlight(t *testing.T, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b.inFlight.Load() >= want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("only %d lookups in flight, want %d: refreshes are running serially", b.inFlight.Load(), want)
}
