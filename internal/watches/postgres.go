package watches

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

type PostgresStore struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

func NewPostgresStore(pool *pgxpool.Pool) *PostgresStore {
	return &PostgresStore{pool: pool, now: time.Now}
}

func (s *PostgresStore) List(ctx context.Context, accountID string) ([]domain.Watch, error) {
	rows, err := s.pool.Query(ctx, `
		select id::text, flight_number, coalesce(trip_id::text, ''), coalesce(team_id::text, ''), status,
		       last_snapshot, coalesce(last_event_type, ''), coalesce(last_event_at, to_timestamp(0)),
		       created_at, updated_at
		from watches
		where account_id = $1 and status = $2
		order by created_at desc, id desc
	`, accountID, StatusActive)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []domain.Watch
	for rows.Next() {
		watch, err := scanWatch(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, watch)
	}
	return items, rows.Err()
}

func (s *PostgresStore) ListByTeam(ctx context.Context, teamID string) ([]domain.Watch, error) {
	teamID = strings.TrimSpace(teamID)
	if teamID == "" {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		select id::text, flight_number, coalesce(trip_id::text, ''), coalesce(team_id::text, ''), status,
		       last_snapshot, coalesce(last_event_type, ''), coalesce(last_event_at, to_timestamp(0)),
		       created_at, updated_at
		from watches
		where team_id = $1 and status = $2
		order by created_at desc, id desc
	`, teamID, StatusActive)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []domain.Watch
	for rows.Next() {
		watch, err := scanWatch(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, watch)
	}
	return items, rows.Err()
}

func (s *PostgresStore) Create(ctx context.Context, accountID string, input domain.CreateWatch, flight *domain.Flight) (domain.Watch, error) {
	now := s.now().UTC()
	watch := domain.Watch{
		ID:           uuid.NewString(),
		FlightNumber: input.FlightNumber,
		TripID:       input.TripID,
		TeamID:       strings.TrimSpace(input.TeamID),
		Status:       StatusActive,
		Flight:       flight,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	var snapshot []byte
	if flight != nil {
		var err error
		snapshot, err = json.Marshal(flight)
		if err != nil {
			return domain.Watch{}, err
		}
	}
	var tripID any
	if input.TripID != "" {
		tripID = input.TripID
	}
	var teamID any
	if watch.TeamID != "" {
		teamID = watch.TeamID
	}
	_, err := s.pool.Exec(ctx, `
		insert into watches (id, account_id, flight_number, trip_id, team_id, status, last_snapshot, created_at, updated_at)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9)
	`, watch.ID, accountID, input.FlightNumber, tripID, teamID, StatusActive, snapshot, now, now)
	if err != nil {
		if isUniqueViolation(err) {
			return domain.Watch{}, ErrAlreadyWatching
		}
		return domain.Watch{}, err
	}
	return watch, nil
}

func (s *PostgresStore) Delete(ctx context.Context, accountID, id string) error {
	tag, err := s.pool.Exec(ctx, `
		update watches
		set status = $3, updated_at = now(), last_snapshot = null
		where id = $1 and account_id = $2 and status = $4
	`, id, accountID, StatusStopped, StatusActive)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) CountActive(ctx context.Context, accountID string) (int, error) {
	var count int
	err := s.pool.QueryRow(ctx, `
		select count(*) from watches where account_id = $1 and status = $2
	`, accountID, StatusActive).Scan(&count)
	return count, err
}

func (s *PostgresStore) ListActive(ctx context.Context) ([]ActiveWatch, error) {
	rows, err := s.pool.Query(ctx, `
		select id::text, account_id::text, flight_number, last_snapshot
		from watches
		where status = $1
	`, StatusActive)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []ActiveWatch
	for rows.Next() {
		var item ActiveWatch
		var raw []byte
		if err := rows.Scan(&item.ID, &item.AccountID, &item.FlightNumber, &raw); err != nil {
			return nil, err
		}
		if len(raw) > 0 {
			var flight domain.Flight
			if err := json.Unmarshal(raw, &flight); err != nil {
				return nil, fmt.Errorf("decode watch snapshot: %w", err)
			}
			item.Snapshot = &flight
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *PostgresStore) UpdateSnapshot(ctx context.Context, id string, flight *domain.Flight, eventType string, at time.Time) error {
	var snapshot []byte
	if flight != nil {
		var err error
		snapshot, err = json.Marshal(flight)
		if err != nil {
			return err
		}
	}
	var event any
	if eventType != "" {
		event = eventType
	}
	var eventAt any
	if !at.IsZero() && eventType != "" {
		eventAt = at
	}
	tag, err := s.pool.Exec(ctx, `
		update watches
		set last_snapshot = $2,
		    updated_at = $3,
		    last_event_type = coalesce($4, last_event_type),
		    last_event_at = coalesce($5, last_event_at)
		where id = $1 and status = $6
	`, id, snapshot, at, event, eventAt, StatusActive)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

type scannable interface {
	Scan(dest ...any) error
}

func scanWatch(row scannable) (domain.Watch, error) {
	var watch domain.Watch
	var tripID string
	var teamID string
	var raw []byte
	var lastEventAt time.Time
	if err := row.Scan(
		&watch.ID, &watch.FlightNumber, &tripID, &teamID, &watch.Status,
		&raw, &watch.LastEventType, &lastEventAt,
		&watch.CreatedAt, &watch.UpdatedAt,
	); err != nil {
		return domain.Watch{}, err
	}
	watch.TripID = tripID
	watch.TeamID = teamID
	if !lastEventAt.IsZero() && lastEventAt.Unix() > 0 {
		watch.LastEventAt = lastEventAt
	}
	if len(raw) > 0 {
		var flight domain.Flight
		if err := json.Unmarshal(raw, &flight); err != nil {
			return domain.Watch{}, err
		}
		watch.Flight = &flight
	}
	return watch, nil
}

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	message := err.Error()
	return strings.Contains(message, "watches_account_flight_active") ||
		strings.Contains(message, "duplicate key")
}

var _ Store = (*PostgresStore)(nil)
