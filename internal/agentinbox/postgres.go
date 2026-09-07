package agentinbox

import (
	"context"
	"encoding/json"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/jackc/pgx/v5/pgxpool"
)

type PostgresStore struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

func NewPostgresStore(pool *pgxpool.Pool) *PostgresStore {
	return &PostgresStore{pool: pool, now: time.Now}
}

func (s *PostgresStore) Append(ctx context.Context, in AppendInput) error {
	var flight []byte
	if in.Flight != nil {
		encoded, err := json.Marshal(in.Flight)
		if err != nil {
			return err
		}
		flight = encoded
	}
	at := in.At
	if at.IsZero() {
		at = s.now().UTC()
	}
	var watchID *string
	if in.WatchID != "" {
		watchID = &in.WatchID
	}
	_, err := s.pool.Exec(ctx, `
		insert into agent_inbox_events (account_id, watch_id, event_type, message, flight, created_at)
		values ($1, $2, $3, $4, $5, $6)
	`, in.AccountID, watchID, in.EventType, in.Message, flight, at)
	return err
}

func (s *PostgresStore) Pending(ctx context.Context, accountID string, limit int) ([]domain.AgentInboxEvent, int, error) {
	limit = NormalizeLimit(limit)
	rows, err := s.pool.Query(ctx, `
		select id, coalesce(watch_id::text, ''), event_type, message, flight, created_at
		from agent_inbox_events
		where account_id = $1 and acknowledged_at is null
		order by created_at
		limit $2
	`, accountID, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var events []domain.AgentInboxEvent
	for rows.Next() {
		var (
			event  domain.AgentInboxEvent
			flight []byte
		)
		if err := rows.Scan(&event.ID, &event.WatchID, &event.Type, &event.Message, &flight, &event.At); err != nil {
			return nil, 0, err
		}
		if len(flight) > 0 {
			var decoded domain.Flight
			// A row whose snapshot cannot be decoded still describes a real
			// event, so the event is returned without it rather than dropped.
			if err := json.Unmarshal(flight, &decoded); err == nil {
				event.Flight = &decoded
			}
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	var pending int
	if err := s.pool.QueryRow(ctx, `
		select count(*) from agent_inbox_events
		where account_id = $1 and acknowledged_at is null
	`, accountID).Scan(&pending); err != nil {
		return nil, 0, err
	}
	return events, pending, nil
}

func (s *PostgresStore) Acknowledge(ctx context.Context, accountID string, eventIDs []string) (int, int, error) {
	if len(eventIDs) > MaxAckIDs {
		return 0, 0, ErrTooManyIDs
	}
	var acknowledged int
	if len(eventIDs) > 0 {
		// account_id in the predicate is the tenant boundary: one account must
		// not be able to acknowledge another's events by guessing an ID.
		tag, err := s.pool.Exec(ctx, `
			update agent_inbox_events
			set acknowledged_at = $3
			where account_id = $1 and id = any($2::uuid[]) and acknowledged_at is null
		`, accountID, eventIDs, s.now().UTC())
		if err != nil {
			return 0, 0, err
		}
		acknowledged = int(tag.RowsAffected())
	}
	var pending int
	if err := s.pool.QueryRow(ctx, `
		select count(*) from agent_inbox_events
		where account_id = $1 and acknowledged_at is null
	`, accountID).Scan(&pending); err != nil {
		return 0, 0, err
	}
	return acknowledged, pending, nil
}

func (s *PostgresStore) Prune(ctx context.Context) (int64, error) {
	now := s.now().UTC()
	tag, err := s.pool.Exec(ctx, `
		delete from agent_inbox_events
		where acknowledged_at is not null and acknowledged_at < $1
	`, now.Add(-Retention))
	if err != nil {
		return 0, err
	}
	removed := tag.RowsAffected()

	// Trim accounts over the cap, oldest first. An account nobody drains would
	// otherwise grow for as long as its watches keep changing.
	overflow, err := s.pool.Exec(ctx, `
		delete from agent_inbox_events
		where id in (
			select id from (
				select id, row_number() over (
					partition by account_id order by created_at desc
				) as position
				from agent_inbox_events
				where acknowledged_at is null
			) ranked
			where position > $1
		)
	`, PerAccountCap)
	if err != nil {
		return removed, err
	}
	return removed + overflow.RowsAffected(), nil
}

var _ Store = (*PostgresStore)(nil)
