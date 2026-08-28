-- Global situational-awareness observations, normalised from many public feeds.
--
-- Deliberately not account-scoped: the world is the same for every caller, and
-- an in-process cache would give each API replica a different one.
--
-- Geometry is jsonb with four bbox columns rather than PostGIS. Every query is
-- "one layer, optionally clipped to a viewport, ordered by time", which a
-- composite btree answers; the extension would change the database image, the
-- Helm migrate job and every local Postgres for one containment test we do not
-- perform.
create table situation_observations (
    id uuid primary key,
    layer_id text not null,
    source_id text not null,
    fingerprint text not null,
    category text not null,
    severity text not null default 'info',
    severity_score integer not null default 0,
    headline text not null default '',
    summary text not null default '',
    link text not null default '',
    language text not null default '',
    country_iso2 text not null default '',
    geometry jsonb,
    min_lon double precision,
    min_lat double precision,
    max_lon double precision,
    max_lat double precision,
    metrics jsonb not null default '{}'::jsonb,
    attributes jsonb not null default '{}'::jsonb,
    valid_from timestamptz,
    valid_to timestamptz,
    observed_at timestamptz not null,
    ingested_at timestamptz not null default now(),
    expires_at timestamptz not null,
    unique (layer_id, source_id)
);

create index situation_obs_layer_observed_idx on situation_observations (layer_id, observed_at desc);

-- The reaper deletes on this every few minutes.
create index situation_obs_expiry_idx on situation_observations (expires_at);

-- Viewport queries. Partial, because non-spatial layers never use it.
create index situation_obs_bbox_idx
    on situation_observations (layer_id, min_lon, max_lon, min_lat, max_lat)
    where geometry is not null;
