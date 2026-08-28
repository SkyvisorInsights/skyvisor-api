// Package testsupport holds helpers shared by integration tests across
// packages. It is deliberately a normal package rather than a _test file: Go
// cannot share test helpers between packages any other way.
package testsupport

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/database"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	sharedMu    sync.Mutex
	sharedPools = map[string]*pgxpool.Pool{}
	prepared    = map[string]bool{}
)

// Database returns a migrated connection to a database of its own, named for
// the caller.
//
// Every integration package gets its own database because `go test ./...` runs
// packages in parallel and these tests truncate the tables they exercise. Two
// packages sharing one database means one wipes the other's rows mid-test, and
// the symptom is an assertion failure in whichever lost the race rather than
// anything pointing at the real cause.
//
// The pool is shared across every caller in a package and deliberately not
// closed per test. Tests within a package run sequentially, so sharing is safe,
// and opening a pool per test exhausts Postgres connections — which surfaces as
// connection timeouts in unrelated tests rather than as anything legible.
//
// Skips when TEST_DATABASE_URL is unset, so the unit suite runs with no
// database at all.
func Database(t *testing.T, suffix string) *pgxpool.Pool {
	t.Helper()

	adminURL := databaseURL(t)
	name := databaseName(t, adminURL) + "_" + suffix

	sharedMu.Lock()
	defer sharedMu.Unlock()

	if pool, ok := sharedPools[name]; ok {
		return pool
	}

	prepare(t, adminURL, name)
	pool := openPool(t, replaceDatabase(t, adminURL, name), 8)
	sharedPools[name] = pool
	return pool
}

// DedicatedPool returns a pool nobody else shares.
//
// Only for tests that must hold their own session, such as advisory-lock
// election, where two callers sharing a pool would prove nothing about two
// separate processes.
func DedicatedPool(t *testing.T, suffix string) *pgxpool.Pool {
	t.Helper()

	adminURL := databaseURL(t)
	name := databaseName(t, adminURL) + "_" + suffix

	sharedMu.Lock()
	prepare(t, adminURL, name)
	sharedMu.Unlock()

	pool := openPool(t, replaceDatabase(t, adminURL, name), 2)
	t.Cleanup(pool.Close)
	return pool
}

// prepare creates and migrates the database once per process. Callers hold
// sharedMu.
func prepare(t *testing.T, adminURL, name string) {
	t.Helper()

	if prepared[name] {
		return
	}
	createDatabase(t, adminURL, name)
	if err := database.Migrate(replaceDatabase(t, adminURL, name)); err != nil {
		t.Fatalf("migrate %s: %v", name, err)
	}
	prepared[name] = true
}

func openPool(t *testing.T, dsn string, maxConns int32) *pgxpool.Pool {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse pool config: %v", err)
	}
	// Capped on purpose: a lease holds one connection for its whole life, and
	// default-sized pools exhaust Postgres between them.
	config.MaxConns = maxConns

	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatalf("create pool: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}
	return pool
}

func databaseURL(t *testing.T) string {
	t.Helper()

	raw := strings.TrimSpace(envDatabaseURL())
	if raw == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	return raw
}

func databaseName(t *testing.T, raw string) string {
	t.Helper()

	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	return strings.Trim(parsed.Path, "/")
}

func replaceDatabase(t *testing.T, raw, name string) string {
	t.Helper()

	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	parsed.Path = "/" + name
	return parsed.String()
}

// createDatabase creates the per-package database when it is missing.
//
// Postgres has no CREATE DATABASE IF NOT EXISTS, and it cannot run inside a
// transaction, so this checks first and tolerates losing a race with another
// package doing the same thing.
func createDatabase(t *testing.T, adminURL, name string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	conn, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		t.Fatalf("connect to create %s: %v", name, err)
	}
	defer func() { _ = conn.Close(context.Background()) }()

	var exists bool
	if err := conn.QueryRow(ctx,
		`select exists (select 1 from pg_database where datname = $1)`, name).Scan(&exists); err != nil {
		t.Fatalf("check for %s: %v", name, err)
	}
	if exists {
		return
	}

	// The identifier is built from the configured database name plus a
	// caller-supplied suffix, neither of which is user input, but quoting it
	// keeps a name with a hyphen from being a syntax error.
	if _, err := conn.Exec(ctx, fmt.Sprintf(`create database %s`, pgx.Identifier{name}.Sanitize())); err != nil {
		// Another package may have created it between the check and here.
		if !strings.Contains(err.Error(), "already exists") {
			t.Fatalf("create database %s: %v", name, err)
		}
	}
}
