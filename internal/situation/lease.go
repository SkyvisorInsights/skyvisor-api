package situation

import (
	"context"
	"fmt"
	"hash/fnv"
	"log/slog"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Lease is single-writer election for the scheduler.
//
// Every API replica runs the polling loop, which without election multiplies
// every upstream's request rate by the replica count against a single cluster
// egress IP. CoinGecko and OpenSky both ban by IP, so this is what keeps the
// deployment from being cut off rather than an optimisation.
type Lease interface {
	// Acquire reports whether this process may poll. It is called on every
	// cycle, so an implementation must be cheap and must be safe to call when
	// the lease is already held.
	Acquire(ctx context.Context) (bool, error)

	// Release gives the lease up so another replica can take over promptly.
	Release(ctx context.Context)
}

// PostgresLease elects one writer using a Postgres advisory lock.
//
// The lock is session-scoped, so it is held on a dedicated connection taken out
// of the pool for the lifetime of the process. It is released when the
// connection returns to the pool, which means a crashed replica hands over
// automatically without a lease table, a heartbeat, or a clock to agree on.
type PostgresLease struct {
	pool *pgxpool.Pool
	key  int64

	mu   sync.Mutex
	conn *pgxpool.Conn
}

// SchedulerLockName is hashed into the advisory lock key. Named rather than a
// bare integer so a second advisory lock elsewhere in the estate cannot collide
// with this one by accident.
const SchedulerLockName = "skyvisor.situation.scheduler"

func NewPostgresLease(pool *pgxpool.Pool) *PostgresLease {
	return &PostgresLease{pool: pool, key: advisoryKey(SchedulerLockName)}
}

// advisoryKey hashes a name into the signed 64-bit space pg_try_advisory_lock
// takes.
func advisoryKey(name string) int64 {
	digest := fnv.New64a()
	_, _ = digest.Write([]byte(name))
	return int64(digest.Sum64())
}

func (l *PostgresLease) Acquire(ctx context.Context) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	// Already holding it. Re-checking the connection is what notices a
	// connection that died under us, so the lease is not assumed forever.
	if l.conn != nil {
		if err := l.conn.Ping(ctx); err == nil {
			return true, nil
		}
		l.conn.Release()
		l.conn = nil
	}

	conn, err := l.pool.Acquire(ctx)
	if err != nil {
		return false, fmt.Errorf("acquire lease connection: %w", err)
	}

	var granted bool
	if err := conn.QueryRow(ctx, `select pg_try_advisory_lock($1)`, l.key).Scan(&granted); err != nil {
		conn.Release()
		return false, fmt.Errorf("try advisory lock: %w", err)
	}
	if !granted {
		// Someone else is polling. Give the connection straight back rather
		// than holding one idle per replica.
		conn.Release()
		return false, nil
	}

	l.conn = conn
	return true, nil
}

func (l *PostgresLease) Release(ctx context.Context) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.conn == nil {
		return
	}
	if _, err := l.conn.Exec(ctx, `select pg_advisory_unlock($1)`, l.key); err != nil {
		// Releasing the connection drops the session and with it the lock, so
		// a failed unlock is untidy rather than dangerous.
		slog.WarnContext(ctx, "situation lease unlock failed", "error", err)
	}
	l.conn.Release()
	l.conn = nil
}

var _ Lease = (*PostgresLease)(nil)
