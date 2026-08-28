package situation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PostgresStore is the production Store.
//
// Observations are global rather than account-scoped, so this table is shared
// by every caller and every replica. That is the point: an in-process cache
// would give each pod a different world.
type PostgresStore struct {
	pool *pgxpool.Pool
}

func NewPostgresStore(pool *pgxpool.Pool) *PostgresStore {
	return &PostgresStore{pool: pool}
}

// upsertObservation writes one observation and reports whether it was new.
//
// The guard on fingerprint is what makes a no-op refresh free: an unchanged
// row updates nothing and returns nothing, so a five-minute poll of a quiet
// feed costs no writes and raises no delta. xmax is zero only on a genuine
// insert, which is how an add is told from an update in one round trip.
const upsertObservation = `
insert into situation_observations (
    id, layer_id, source_id, fingerprint, category, severity, severity_score,
    headline, summary, link, language, country_iso2, geometry,
    min_lon, min_lat, max_lon, max_lat, metrics, attributes,
    valid_from, valid_to, observed_at, ingested_at, expires_at
) values (
    gen_random_uuid(), $1, $2, $3, $4, $5, $6,
    $7, $8, $9, $10, $11, $12,
    $13, $14, $15, $16, $17, $18,
    $19, $20, $21, now(), $22
)
on conflict (layer_id, source_id) do update set
    fingerprint = excluded.fingerprint,
    category = excluded.category,
    severity = excluded.severity,
    severity_score = excluded.severity_score,
    headline = excluded.headline,
    summary = excluded.summary,
    link = excluded.link,
    language = excluded.language,
    country_iso2 = excluded.country_iso2,
    geometry = excluded.geometry,
    min_lon = excluded.min_lon,
    min_lat = excluded.min_lat,
    max_lon = excluded.max_lon,
    max_lat = excluded.max_lat,
    metrics = excluded.metrics,
    attributes = excluded.attributes,
    valid_from = excluded.valid_from,
    valid_to = excluded.valid_to,
    observed_at = excluded.observed_at,
    ingested_at = now(),
    expires_at = excluded.expires_at
where situation_observations.fingerprint is distinct from excluded.fingerprint
returning (xmax = 0) as inserted`

func (p *PostgresStore) Apply(ctx context.Context, batch Batch, replace bool) (Delta, error) {
	transaction, err := p.pool.Begin(ctx)
	if err != nil {
		return Delta{}, fmt.Errorf("begin situation apply: %w", err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()

	delta := Delta{LayerID: batch.LayerID}
	sourceIDs := make([]string, 0, len(batch.Observations))

	for _, observation := range batch.Observations {
		sourceIDs = append(sourceIDs, observation.SourceID)

		metrics, err := json.Marshal(nonNilMetrics(observation.Metrics))
		if err != nil {
			return Delta{}, fmt.Errorf("encode metrics for %s: %w", observation.SourceID, err)
		}
		attributes, err := json.Marshal(nonNilAttributes(observation.Attributes))
		if err != nil {
			return Delta{}, fmt.Errorf("encode attributes for %s: %w", observation.SourceID, err)
		}

		var geometry any
		var minLon, minLat, maxLon, maxLat any
		if len(observation.Geometry) > 0 {
			geometry = []byte(observation.Geometry)
			minLon, minLat = observation.BBox.MinLon, observation.BBox.MinLat
			maxLon, maxLat = observation.BBox.MaxLon, observation.BBox.MaxLat
		}

		var inserted bool
		err = transaction.QueryRow(ctx, upsertObservation,
			observation.LayerID, observation.SourceID, observation.Fingerprint,
			string(observation.Category), string(observation.Severity), observation.SeverityScore,
			observation.Headline, observation.Summary, observation.Link,
			observation.Language, observation.CountryISO2, geometry,
			minLon, minLat, maxLon, maxLat, metrics, attributes,
			nullableTime(observation.ValidFrom), nullableTime(observation.ValidTo),
			observation.ObservedAt, observation.ExpiresAt,
		).Scan(&inserted)

		switch {
		case err == pgx.ErrNoRows:
			// The fingerprint guard rejected the write: nothing changed.
			continue
		case err != nil:
			return Delta{}, fmt.Errorf("upsert observation %s: %w", observation.SourceID, err)
		case inserted:
			delta.Added++
		default:
			delta.Updated++
		}

		delta.note(observation, inserted)
	}

	// A replace-mode feed publishes the whole current world, so an observation
	// absent from the batch has been withdrawn. The layer_id predicate is not
	// optional: without it the first feed to refresh wipes the whole table.
	if replace {
		tag, err := transaction.Exec(ctx,
			`delete from situation_observations where layer_id = $1 and source_id <> all($2)`,
			batch.LayerID, sourceIDs)
		if err != nil {
			return Delta{}, fmt.Errorf("prune layer %s: %w", batch.LayerID, err)
		}
		delta.Removed = int(tag.RowsAffected())
	}

	if err := transaction.Commit(ctx); err != nil {
		return Delta{}, fmt.Errorf("commit situation apply: %w", err)
	}
	return delta, nil
}

const selectObservations = `
select layer_id, source_id, fingerprint, category, severity, severity_score,
       headline, summary, link, language, country_iso2, geometry,
       coalesce(min_lon, 0), coalesce(min_lat, 0), coalesce(max_lon, 0), coalesce(max_lat, 0),
       metrics, attributes, valid_from, valid_to, observed_at, expires_at
from situation_observations
where layer_id = $1
  and expires_at >= $2
  and ($3::timestamptz is null or observed_at >= $3)
  and ($4::double precision is null or (
        min_lon <= $6 and max_lon >= $4 and min_lat <= $7 and max_lat >= $5))
order by severity_score desc, source_id
`

func (p *PostgresStore) ListLayer(ctx context.Context, layerID string, query LayerQuery) ([]Observation, error) {
	now := query.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	statement := selectObservations
	if query.Limit > 0 {
		statement += fmt.Sprintf(" limit %d", query.Limit)
	}

	var minLon, minLat, maxLon, maxLat any
	if query.BBox != nil {
		minLon, minLat = query.BBox.MinLon, query.BBox.MinLat
		maxLon, maxLat = query.BBox.MaxLon, query.BBox.MaxLat
	}

	rows, err := p.pool.Query(ctx, statement,
		layerID, now, nullableTime(query.Since), minLon, minLat, maxLon, maxLat)
	if err != nil {
		return nil, fmt.Errorf("list layer %s: %w", layerID, err)
	}
	defer rows.Close()

	observations := make([]Observation, 0, 64)
	for rows.Next() {
		var (
			observation         Observation
			category, severity  string
			geometry            []byte
			metrics, attributes []byte
			validFrom, validTo  *time.Time
		)
		if err := rows.Scan(
			&observation.LayerID, &observation.SourceID, &observation.Fingerprint,
			&category, &severity, &observation.SeverityScore,
			&observation.Headline, &observation.Summary, &observation.Link,
			&observation.Language, &observation.CountryISO2, &geometry,
			&observation.BBox.MinLon, &observation.BBox.MinLat,
			&observation.BBox.MaxLon, &observation.BBox.MaxLat,
			&metrics, &attributes, &validFrom, &validTo,
			&observation.ObservedAt, &observation.ExpiresAt,
		); err != nil {
			return nil, fmt.Errorf("scan observation: %w", err)
		}

		observation.Category = Category(category)
		observation.Severity = Severity(severity)
		if len(geometry) > 0 {
			observation.Geometry = json.RawMessage(geometry)
		}
		if err := json.Unmarshal(metrics, &observation.Metrics); err != nil {
			return nil, fmt.Errorf("decode metrics for %s: %w", observation.SourceID, err)
		}
		if err := json.Unmarshal(attributes, &observation.Attributes); err != nil {
			return nil, fmt.Errorf("decode attributes for %s: %w", observation.SourceID, err)
		}
		if validFrom != nil {
			observation.ValidFrom = validFrom.UTC()
		}
		if validTo != nil {
			observation.ValidTo = validTo.UTC()
		}
		observation.ObservedAt = observation.ObservedAt.UTC()
		observation.ExpiresAt = observation.ExpiresAt.UTC()

		observations = append(observations, observation)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read observations for %s: %w", layerID, err)
	}
	return observations, nil
}

const selectHealth = `
select etag, last_modified, content_hash, cursor,
       last_fetched_at, last_success_at, last_error, consecutive_failures, observation_count
from situation_sources
where layer_id = $1`

const upsertHealth = `
insert into situation_sources (
    layer_id, etag, last_modified, content_hash, cursor,
    last_fetched_at, last_success_at, last_error, consecutive_failures, observation_count
) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
on conflict (layer_id) do update set
    etag = excluded.etag,
    last_modified = excluded.last_modified,
    content_hash = excluded.content_hash,
    cursor = excluded.cursor,
    last_fetched_at = excluded.last_fetched_at,
    last_success_at = excluded.last_success_at,
    last_error = excluded.last_error,
    consecutive_failures = excluded.consecutive_failures,
    observation_count = excluded.observation_count`

// LoadHealth returns zero state for a layer that has never been polled. A
// missing row is the normal first-run case, not an error.
func (p *PostgresStore) LoadHealth(ctx context.Context, layerID string) (SourceHealth, error) {
	health := SourceHealth{LayerID: layerID}

	var lastFetched, lastSuccess *time.Time
	err := p.pool.QueryRow(ctx, selectHealth, layerID).Scan(
		&health.State.ETag, &health.State.LastModified,
		&health.State.ContentHash, &health.State.Cursor,
		&lastFetched, &lastSuccess, &health.LastError,
		&health.ConsecutiveFailures, &health.ObservationCount,
	)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return health, nil
	case err != nil:
		return SourceHealth{}, fmt.Errorf("load health for %s: %w", layerID, err)
	}

	if lastFetched != nil {
		health.LastFetchedAt = lastFetched.UTC()
		health.State.FetchedAt = lastFetched.UTC()
	}
	if lastSuccess != nil {
		health.LastSuccessAt = lastSuccess.UTC()
	}
	return health, nil
}

func (p *PostgresStore) SaveHealth(ctx context.Context, health SourceHealth) error {
	_, err := p.pool.Exec(ctx, upsertHealth,
		health.LayerID, health.State.ETag, health.State.LastModified,
		health.State.ContentHash, health.State.Cursor,
		nullableTime(health.LastFetchedAt), nullableTime(health.LastSuccessAt),
		health.LastError, health.ConsecutiveFailures, health.ObservationCount,
	)
	if err != nil {
		return fmt.Errorf("save health for %s: %w", health.LayerID, err)
	}
	return nil
}

// ListNews returns a page of the news rail, newest first.
//
// Keyset paging rather than OFFSET: the rail is prepended to constantly, and an
// offset page would shift under the reader between requests, showing an item
// twice or skipping it. The (observed_at, source_id) tie-break is load-bearing
// because GDELT stamps articles to the quarter hour, so dozens share a
// timestamp exactly.
func (p *PostgresStore) ListNews(ctx context.Context, query NewsQuery) (NewsPage, error) {
	cursor, err := decodeCursor(query.Cursor)
	if err != nil {
		return NewsPage{}, err
	}

	now := query.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	limit := newsLimit(query.Limit)

	var cursorAt any
	var cursorID string
	if query.Cursor != "" {
		cursorAt, cursorID = cursor.ObservedAt, cursor.SourceID
	}

	// One row over the limit, to learn whether another page exists without a
	// second count query.
	rows, err := p.pool.Query(ctx, `
        select layer_id, source_id, fingerprint, category, severity, severity_score,
               headline, summary, link, language, country_iso2,
               metrics, attributes, observed_at, expires_at
        from situation_observations
        where category = 'news'
          and expires_at >= $1
          and ($2::text[] is null or language = any($2))
          and ($3::text[] is null or country_iso2 = any($3))
          and ($4::timestamptz is null
               or observed_at < $4
               or (observed_at = $4 and source_id > $5))
        order by observed_at desc, source_id
        limit $6`,
		now, textArray(query.Languages), textArray(query.Countries),
		cursorAt, cursorID, limit+1)
	if err != nil {
		return NewsPage{}, fmt.Errorf("list news: %w", err)
	}
	defer rows.Close()

	items := make([]Observation, 0, limit+1)
	for rows.Next() {
		var (
			observation         Observation
			category, severity  string
			metrics, attributes []byte
		)
		if err := rows.Scan(
			&observation.LayerID, &observation.SourceID, &observation.Fingerprint,
			&category, &severity, &observation.SeverityScore,
			&observation.Headline, &observation.Summary, &observation.Link,
			&observation.Language, &observation.CountryISO2,
			&metrics, &attributes, &observation.ObservedAt, &observation.ExpiresAt,
		); err != nil {
			return NewsPage{}, fmt.Errorf("scan news: %w", err)
		}

		observation.Category = Category(category)
		observation.Severity = Severity(severity)
		if err := json.Unmarshal(metrics, &observation.Metrics); err != nil {
			return NewsPage{}, fmt.Errorf("decode news metrics: %w", err)
		}
		if err := json.Unmarshal(attributes, &observation.Attributes); err != nil {
			return NewsPage{}, fmt.Errorf("decode news attributes: %w", err)
		}
		observation.ObservedAt = observation.ObservedAt.UTC()
		observation.ExpiresAt = observation.ExpiresAt.UTC()

		items = append(items, observation)
	}
	if err := rows.Err(); err != nil {
		return NewsPage{}, fmt.Errorf("read news: %w", err)
	}

	page := NewsPage{}
	if len(items) > limit {
		items = items[:limit]
		last := items[len(items)-1]
		page.NextCursor = encodeCursor(newsCursor{ObservedAt: last.ObservedAt, SourceID: last.SourceID})
	}
	page.Items = items
	return page, nil
}

// textArray maps an empty filter to SQL NULL, which the query reads as "no
// constraint". An empty array would match nothing.
func textArray(values []string) any {
	if len(values) == 0 {
		return nil
	}
	return values
}

// ReplacePlaces swaps the whole reference set inside one transaction.
//
// Wholesale rather than merged: an aerodrome that closes should leave the
// table, which a merge would never do. The delete and the insert share a
// transaction so a concurrent lookup sees the old set or the new one, never an
// empty table mid-refresh.
//
// The loader is responsible for refusing a truncated download — a wholesale
// replace cannot tell a small update from a failed fetch.
func (p *PostgresStore) ReplacePlaces(ctx context.Context, places []Place) (int, error) {
	transaction, err := p.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin replace places: %w", err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()

	if _, err := transaction.Exec(ctx, `delete from situation_places`); err != nil {
		return 0, fmt.Errorf("clear places: %w", err)
	}

	rows := make([][]any, 0, len(places))
	for _, place := range places {
		rows = append(rows, []any{
			place.Ident,
			strings.ToUpper(strings.TrimSpace(place.ICAO)),
			strings.ToUpper(strings.TrimSpace(place.IATA)),
			place.Name, place.Kind,
			strings.ToUpper(strings.TrimSpace(place.Country)),
			place.Municipality,
			place.Latitude, place.Longitude,
		})
	}

	// CopyFrom rather than a batch of inserts: this is eleven thousand rows
	// once a day, and the round trips dominate everything else.
	copied, err := transaction.CopyFrom(ctx,
		pgx.Identifier{"situation_places"},
		[]string{"ident", "icao", "iata", "name", "kind", "country_iso2", "municipality", "lat", "lon"},
		pgx.CopyFromRows(rows))
	if err != nil {
		return 0, fmt.Errorf("copy places: %w", err)
	}

	if err := transaction.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit places: %w", err)
	}
	return int(copied), nil
}

// LookupPlace resolves an aerodrome by either code system.
//
// Both are in daily use and a caller has whichever it was given, so one query
// checks both columns rather than making the caller guess which it holds.
func (p *PostgresStore) LookupPlace(ctx context.Context, code string) (Place, bool, error) {
	normalised := strings.ToUpper(strings.TrimSpace(code))
	// An empty code must not match the many rows whose ICAO or IATA is blank.
	if normalised == "" {
		return Place{}, false, nil
	}

	var place Place
	err := p.pool.QueryRow(ctx, `
        select ident, icao, iata, name, kind, country_iso2, municipality, lat, lon
        from situation_places
        where icao = $1 or iata = $1
        limit 1`, normalised).Scan(
		&place.Ident, &place.ICAO, &place.IATA, &place.Name, &place.Kind,
		&place.Country, &place.Municipality, &place.Latitude, &place.Longitude)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// Absent is reported, not faked: a zero-valued Place would put the
		// aerodrome at the origin, which looks like data.
		return Place{}, false, nil
	case err != nil:
		return Place{}, false, fmt.Errorf("lookup place %s: %w", normalised, err)
	}
	return place, true, nil
}

// Reap deletes observations whose validity has lapsed, plus anything older than
// the retention ceiling.
//
// The ceiling is not redundant with expiry: a feed is free to publish a
// validity window years out, and one that does would otherwise keep its rows
// forever. Retention makes table growth predictable regardless of what an
// upstream claims about its own data.
func (p *PostgresStore) Reap(ctx context.Context, now time.Time, observedBefore time.Time) (int, error) {
	// Measured on observed_at rather than ingested_at: retention is about how
	// old the data is, not when this deployment happened to write it. A
	// backfill would otherwise be reaped on the wrong clock.
	tag, err := p.pool.Exec(ctx, `
        delete from situation_observations
        where expires_at < $1
           or ($2::timestamptz is not null and observed_at < $2)`,
		now, nullableTime(observedBefore))
	if err != nil {
		return 0, fmt.Errorf("reap observations: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// nullableTime maps Go's zero time to SQL NULL. Writing year 1 into a
// timestamptz column would sort ahead of every real row forever.
func nullableTime(value time.Time) any {
	if value.IsZero() {
		return nil
	}
	return value
}

func nonNilMetrics(values map[string]float64) map[string]float64 {
	if values == nil {
		return map[string]float64{}
	}
	return values
}

func nonNilAttributes(values map[string]string) map[string]string {
	if values == nil {
		return map[string]string{}
	}
	return values
}

var _ Store = (*PostgresStore)(nil)
