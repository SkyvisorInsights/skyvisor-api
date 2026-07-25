//go:build integration

package trips

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/database"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPostgresStoreContract(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	if err := database.Migrate(databaseURL); err != nil {
		t.Fatalf("migrate test database: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatalf("create pool: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping test database: %v", err)
	}
	if _, err := pool.Exec(ctx, `truncate table accounts, trips cascade`); err != nil {
		t.Fatalf("clean test database: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_, _ = pool.Exec(cleanupCtx, `truncate table accounts, trips cascade`)
		pool.Close()
	})

	accountStore := accounts.NewPostgresStore(pool)
	alice, err := accountStore.Resolve(ctx, accounts.Identity{Issuer: "https://issuer.test", Subject: "oidc|alice"})
	if err != nil {
		t.Fatalf("resolve alice account: %v", err)
	}
	bob, err := accountStore.Resolve(ctx, accounts.Identity{Issuer: "https://issuer.test", Subject: "oidc|bob"})
	if err != nil {
		t.Fatalf("resolve bob account: %v", err)
	}

	store := NewPostgresStore(pool)
	departs := time.Date(2026, time.August, 10, 15, 0, 0, 0, time.UTC)
	created, err := store.Create(ctx, alice.ID, domain.CreateTrip{
		Name: "Lisbon to London",
		Segments: []domain.TripSegment{{
			FlightNumber:     "TP1363",
			DepartureIATA:    "LIS",
			ArrivalIATA:      "LHR",
			DepartsAt:        departs,
			ArrivesAt:        departs.Add(2*time.Hour + 45*time.Minute),
			BookingReference: "ABC123",
			Notes:            "Window seat requested",
		}},
		StartsAt: departs,
	})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if created.ID == "" {
		t.Fatal("Create() returned an empty ID")
	}

	aliceTrips, err := store.List(ctx, alice.ID)
	if err != nil {
		t.Fatalf("List(alice) error = %v", err)
	}
	if len(aliceTrips) != 1 || len(aliceTrips[0].Segments) != 1 {
		t.Fatalf("List(alice) = %#v", aliceTrips)
	}
	segment := aliceTrips[0].Segments[0]
	if segment.FlightNumber != "TP1363" || segment.DepartureIATA != "LIS" || segment.ArrivalIATA != "LHR" ||
		!segment.DepartsAt.Equal(departs) || segment.BookingReference != "ABC123" ||
		segment.Notes != "Window seat requested" {
		t.Fatalf("List(alice) segment = %#v", segment)
	}
	bobTrips, err := store.List(ctx, bob.ID)
	if err != nil {
		t.Fatalf("List(bob) error = %v", err)
	}
	if len(bobTrips) != 0 {
		t.Fatalf("List(bob) returned %d trips, want 0", len(bobTrips))
	}

	if err := store.Delete(ctx, bob.ID, created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Delete(other account) error = %v, want ErrNotFound", err)
	}
	if err := store.Delete(ctx, alice.ID, created.ID); err != nil {
		t.Fatalf("Delete(owner) error = %v", err)
	}
}
