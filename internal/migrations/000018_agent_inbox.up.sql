-- Durable per-account queue of watch notifications for agents to drain.
--
-- The SSE hub drops frames for consumers that are not actively reading, which
-- suits a browser tab and not an agent: an agent is disconnected between turns
-- and would miss almost everything. Email and push already persist delivery in
-- their own way; this is the equivalent for an agent, so the same watch change
-- reaches all four channels.
create table agent_inbox_events (
    id uuid primary key default gen_random_uuid(),
    account_id uuid not null references accounts (id) on delete cascade,
    -- No foreign key to watches: a notification stays meaningful after the
    -- watch it came from is deleted, and losing the history on delete would
    -- silently shrink an agent's queue.
    watch_id uuid,
    event_type text not null,
    message text not null default '',
    -- The flight snapshot as it was when the event fired. Stored rather than
    -- re-fetched so a drain describes what actually changed, not the state now.
    flight jsonb,
    created_at timestamptz not null default now(),
    acknowledged_at timestamptz,
    constraint agent_inbox_events_type_not_blank check (btrim(event_type) <> '')
);

-- The drain query: unacknowledged rows for one account, oldest first.
create index agent_inbox_events_pending_idx
    on agent_inbox_events (account_id, created_at)
    where acknowledged_at is null;

-- Retention sweeps by age across all accounts.
create index agent_inbox_events_created_idx on agent_inbox_events (created_at);
