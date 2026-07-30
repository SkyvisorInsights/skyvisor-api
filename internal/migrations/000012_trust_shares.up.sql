-- Public, redacted trust reports shared via unguessable tokens.
-- The report column holds only the already-redacted PublicTrustReport;
-- raw DecisionTrustMetrics are never persisted here.
create table trust_shares (
    token text primary key,
    account_id uuid not null references accounts (id) on delete cascade,
    label text not null default '',
    include_financials boolean not null default false,
    report jsonb not null,
    generated_at timestamptz not null,
    expires_at timestamptz not null,
    created_at timestamptz not null default now()
);

create index trust_shares_account_idx on trust_shares (account_id, expires_at desc);
