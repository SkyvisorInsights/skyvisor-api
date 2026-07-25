package trips

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type PostgresStore struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

func NewPostgresStore(pool *pgxpool.Pool) *PostgresStore {
	return &PostgresStore{pool: pool, now: time.Now}
}

func (s *PostgresStore) List(ctx context.Context, accountID string) ([]domain.Trip, error) {
	if strings.TrimSpace(accountID) == "" {
		return nil, ErrInvalidAccount
	}
	rows, err := s.pool.Query(ctx, `
		select t.id::text, t.name, t.starts_at, t.created_at
		from trips t
		where t.account_id = $1
		order by t.created_at desc, t.id desc
	`, accountID)
	if err != nil {
		return nil, fmt.Errorf("query trips: %w", err)
	}
	trips, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Trip, error) {
		trip := domain.Trip{Segments: []domain.TripSegment{}}
		var startsAt *time.Time
		if err := row.Scan(&trip.ID, &trip.Name, &startsAt, &trip.CreatedAt); err != nil {
			return domain.Trip{}, err
		}
		if startsAt != nil {
			trip.StartsAt = startsAt.UTC()
		}
		return trip, nil
	})
	if err != nil {
		return nil, fmt.Errorf("collect trips: %w", err)
	}
	if len(trips) == 0 {
		return trips, nil
	}

	index := make(map[string]int, len(trips))
	ids := make([]string, len(trips))
	for i, trip := range trips {
		index[trip.ID] = i
		ids[i] = trip.ID
	}
	segmentRows, err := s.pool.Query(ctx, `
		select trip_id::text, flight_number, departure_iata, arrival_iata,
			departs_at, arrives_at, booking_reference, notes
		from trip_segments
		where trip_id = any($1::uuid[])
		order by trip_id, position
	`, ids)
	if err != nil {
		return nil, fmt.Errorf("query trip segments: %w", err)
	}
	defer segmentRows.Close()
	for segmentRows.Next() {
		var tripID string
		segment, err := scanSegment(segmentRows, &tripID)
		if err != nil {
			return nil, fmt.Errorf("scan trip segment: %w", err)
		}
		if i, ok := index[tripID]; ok {
			trips[i].Segments = append(trips[i].Segments, segment)
		}
	}
	if err := segmentRows.Err(); err != nil {
		return nil, fmt.Errorf("collect trip segments: %w", err)
	}
	return trips, nil
}

func (s *PostgresStore) Get(ctx context.Context, accountID, id string) (domain.Trip, error) {
	if strings.TrimSpace(accountID) == "" {
		return domain.Trip{}, ErrInvalidAccount
	}
	trip := domain.Trip{Segments: []domain.TripSegment{}}
	var startsAt *time.Time
	err := s.pool.QueryRow(ctx, `
		select id::text, name, starts_at, created_at
		from trips
		where account_id = $1 and id = $2
	`, accountID, id).Scan(&trip.ID, &trip.Name, &startsAt, &trip.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Trip{}, ErrNotFound
	}
	if err != nil {
		return domain.Trip{}, fmt.Errorf("get trip: %w", err)
	}
	if startsAt != nil {
		trip.StartsAt = startsAt.UTC()
	}
	segmentRows, err := s.pool.Query(ctx, `
		select trip_id::text, flight_number, departure_iata, arrival_iata,
			departs_at, arrives_at, booking_reference, notes
		from trip_segments
		where trip_id = $1
		order by position
	`, id)
	if err != nil {
		return domain.Trip{}, fmt.Errorf("query trip segments: %w", err)
	}
	defer segmentRows.Close()
	for segmentRows.Next() {
		var tripID string
		segment, err := scanSegment(segmentRows, &tripID)
		if err != nil {
			return domain.Trip{}, fmt.Errorf("scan trip segment: %w", err)
		}
		trip.Segments = append(trip.Segments, segment)
	}
	if err := segmentRows.Err(); err != nil {
		return domain.Trip{}, fmt.Errorf("collect trip segments: %w", err)
	}
	return trip, nil
}

func (s *PostgresStore) Create(ctx context.Context, accountID string, input domain.CreateTrip) (domain.Trip, error) {
	if strings.TrimSpace(accountID) == "" {
		return domain.Trip{}, ErrInvalidAccount
	}
	trip := newTrip(input, s.now())
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Trip{}, fmt.Errorf("begin create trip: %w", err)
	}
	defer func() {
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()

	var startsAt *time.Time
	if !trip.StartsAt.IsZero() {
		startsAt = &trip.StartsAt
	}
	_, err = tx.Exec(ctx, `
		insert into trips (id, account_id, name, starts_at, created_at)
		values ($1, $2, $3, $4, $5)
	`, trip.ID, accountID, trip.Name, startsAt, trip.CreatedAt)
	if err != nil {
		return domain.Trip{}, fmt.Errorf("insert trip: %w", err)
	}
	for position, segment := range trip.Segments {
		_, err = tx.Exec(ctx, `
			insert into trip_segments (
				trip_id, position, flight_number, departure_iata, arrival_iata,
				departs_at, arrives_at, booking_reference, notes
			)
			values ($1, $2, $3, nullif($4, ''), nullif($5, ''), $6, $7, nullif($8, ''), nullif($9, ''))
		`, trip.ID, position, segment.FlightNumber, segment.DepartureIATA, segment.ArrivalIATA,
			nullableTime(segment.DepartsAt), nullableTime(segment.ArrivesAt),
			segment.BookingReference, segment.Notes)
		if err != nil {
			return domain.Trip{}, fmt.Errorf("insert trip segment: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Trip{}, fmt.Errorf("commit create trip: %w", err)
	}
	return trip, nil
}

func (s *PostgresStore) Delete(ctx context.Context, accountID, id string) error {
	if strings.TrimSpace(accountID) == "" {
		return ErrInvalidAccount
	}
	tag, err := s.pool.Exec(ctx, `delete from trips where id = $1 and account_id = $2`, id, accountID)
	if err != nil {
		return fmt.Errorf("delete trip: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func scanSegment(rows pgx.Rows, tripID *string) (domain.TripSegment, error) {
	var segment domain.TripSegment
	var departureIATA, arrivalIATA, bookingReference, notes *string
	var departsAt, arrivesAt *time.Time
	if err := rows.Scan(tripID, &segment.FlightNumber, &departureIATA, &arrivalIATA,
		&departsAt, &arrivesAt, &bookingReference, &notes); err != nil {
		return domain.TripSegment{}, err
	}
	if departureIATA != nil {
		segment.DepartureIATA = *departureIATA
	}
	if arrivalIATA != nil {
		segment.ArrivalIATA = *arrivalIATA
	}
	if bookingReference != nil {
		segment.BookingReference = *bookingReference
	}
	if notes != nil {
		segment.Notes = *notes
	}
	if departsAt != nil {
		segment.DepartsAt = departsAt.UTC()
	}
	if arrivesAt != nil {
		segment.ArrivesAt = arrivesAt.UTC()
	}
	return segment, nil
}

func nullableTime(value time.Time) *time.Time {
	if value.IsZero() {
		return nil
	}
	return &value
}

var _ Store = (*PostgresStore)(nil)
