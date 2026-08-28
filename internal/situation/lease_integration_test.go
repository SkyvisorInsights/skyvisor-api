//go:build integration

package situation

import (
	"context"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/testsupport"
	"github.com/jackc/pgx/v5/pgxpool"
)

func leasePool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return testsupport.DedicatedPool(t, "situation")
}

func TestPostgresLeaseElectsExactlyOneWriter(t *testing.T) {
	ctx := context.Background()

	// Two pools stand in for two replicas: an advisory lock is session-scoped,
	// so sharing a pool would not prove anything about separate processes.
	first := NewPostgresLease(leasePool(t))
	second := NewPostgresLease(leasePool(t))

	granted, err := first.Acquire(ctx)
	if err != nil {
		t.Fatalf("first Acquire: %v", err)
	}
	if !granted {
		t.Fatal("the first caller did not get the lease")
	}
	t.Cleanup(func() { first.Release(context.Background()) })

	// This is the whole point: without it, N replicas make N times the requests
	// against one egress IP, and CoinGecko and OpenSky ban by IP.
	granted, err = second.Acquire(ctx)
	if err != nil {
		t.Fatalf("second Acquire: %v", err)
	}
	if granted {
		t.Fatal("two callers hold the lease at once")
	}
}

func TestPostgresLeaseIsReacquirableByTheHolder(t *testing.T) {
	ctx := context.Background()
	lease := NewPostgresLease(leasePool(t))
	t.Cleanup(func() { lease.Release(context.Background()) })

	for cycle := range 3 {
		granted, err := lease.Acquire(ctx)
		if err != nil {
			t.Fatalf("Acquire on cycle %d: %v", cycle, err)
		}
		// Acquire runs on every scheduler cycle, so the holder re-asking must
		// be free and must not deadlock against its own lock.
		if !granted {
			t.Fatalf("the holder lost its own lease on cycle %d", cycle)
		}
	}
}

func TestPostgresLeaseHandsOverAfterRelease(t *testing.T) {
	ctx := context.Background()
	first := NewPostgresLease(leasePool(t))
	second := NewPostgresLease(leasePool(t))

	if granted, err := first.Acquire(ctx); err != nil || !granted {
		t.Fatalf("first Acquire: granted=%v err=%v", granted, err)
	}
	first.Release(ctx)

	// A rolling deploy depends on this: the replica going away must let the new
	// one start polling immediately rather than after a connection timeout.
	granted, err := second.Acquire(ctx)
	if err != nil {
		t.Fatalf("second Acquire: %v", err)
	}
	if !granted {
		t.Fatal("the lease was not handed over after release")
	}
	t.Cleanup(func() { second.Release(context.Background()) })
}

func TestPostgresLeaseReleaseIsSafeWhenNotHeld(t *testing.T) {
	// Shutdown runs this unconditionally, including on a replica that never won
	// the election.
	NewPostgresLease(leasePool(t)).Release(context.Background())
}

func TestPostgresLeaseReleaseUnblocksPoolClose(t *testing.T) {
	// A held lease keeps one connection checked out of the pool, and
	// pgxpool.Close waits for every connection to come back. A process that
	// shuts down without releasing therefore hangs on Close forever rather
	// than exiting — observed as a deadlock, with no error to explain it.
	pool := testsupport.DedicatedPool(t, "situation")

	lease := NewPostgresLease(pool)
	granted, err := lease.Acquire(context.Background())
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if !granted {
		t.Skip("another test holds the scheduler lease")
	}
	lease.Release(context.Background())

	closed := make(chan struct{})
	go func() {
		pool.Close()
		close(closed)
	}()

	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("pool.Close blocked after the lease was released")
	}
}
