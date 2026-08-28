-- Per-layer poll state: conditional-GET validators and health.
--
-- Separate from situation_observations because it survives a layer being empty,
-- and because the scheduler writes it on every cycle while observations are
-- written only when something actually changed.
--
-- Persisting this rather than holding it in memory is what lets a restarted or
-- newly-elected scheduler resume without re-downloading every feed, and what
-- makes a failing provider's backoff survive a deploy.
create table situation_sources (
    layer_id text primary key,
    etag text not null default '',
    last_modified text not null default '',
    content_hash text not null default '',
    cursor text not null default '',
    last_fetched_at timestamptz,
    last_success_at timestamptz,
    last_error text not null default '',
    consecutive_failures integer not null default 0,
    observation_count integer not null default 0
);
