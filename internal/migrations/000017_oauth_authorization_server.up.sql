-- Thin OAuth 2.1 authorization server for MCP clients.
--
-- Clients register dynamically (RFC 7591) so an agent host can connect
-- without a human pasting a token. Registration is open and unauthenticated
-- by design, which is why the endpoint is IP rate limited and no secret is
-- issued: every client is public and must use PKCE S256.
create table oauth_clients (
    client_id text primary key,
    client_name text not null,
    redirect_uris text[] not null,
    grant_types text[] not null default array['authorization_code', 'refresh_token'],
    response_types text[] not null default array['code'],
    token_endpoint_auth_method text not null default 'none',
    scope text not null default 'skyvisor:read',
    software_id text,
    software_version text,
    created_at timestamptz not null default now(),
    constraint oauth_clients_name_not_blank check (btrim(client_name) <> ''),
    constraint oauth_clients_redirect_uris_present check (cardinality(redirect_uris) > 0),
    -- Public PKCE clients only. Storing no secret keeps open registration from
    -- minting credentials that would then need rotation.
    constraint oauth_clients_public_only check (token_endpoint_auth_method = 'none')
);

-- Authorization codes are single-use and short-lived. Only a hash is stored,
-- matching personal_access_tokens: a leaked database row must not be
-- redeemable. consumed_at is set on redemption rather than deleting the row so
-- a replay is detectable instead of merely unknown.
create table oauth_authorization_codes (
    code_hash bytea primary key,
    client_id text not null references oauth_clients (client_id) on delete cascade,
    account_id uuid not null references accounts (id) on delete cascade,
    issuer text not null,
    subject text not null,
    redirect_uri text not null,
    code_challenge text not null,
    code_challenge_method text not null default 'S256',
    scope text not null,
    -- RFC 8707 resource indicator. Bound into the issued token's audience so a
    -- code minted for the MCP resource cannot be redeemed for another.
    resource text,
    created_at timestamptz not null default now(),
    expires_at timestamptz not null,
    consumed_at timestamptz,
    constraint oauth_authorization_codes_pkce_s256 check (code_challenge_method = 'S256')
);

create index oauth_authorization_codes_expires_idx on oauth_authorization_codes (expires_at);
create index oauth_authorization_codes_account_idx on oauth_authorization_codes (account_id);

-- OAuth-issued tokens live in the existing PAT table so that
-- pats.Store.Authenticate, account resolution, metering and revocation all
-- keep working through one code path. kind separates them; client_id and
-- scope are null for user-minted PATs.
alter table personal_access_tokens
    add column kind text not null default 'pat',
    add column client_id text references oauth_clients (client_id) on delete cascade,
    add column scope text,
    -- Refresh rotation: the replacement token points at the one it superseded
    -- so a reused refresh token can be detected and the chain revoked.
    add column rotated_from uuid references personal_access_tokens (id) on delete set null;

alter table personal_access_tokens
    add constraint personal_access_tokens_kind_valid
        check (kind in ('pat', 'oauth_access', 'oauth_refresh'));

-- An OAuth token without an owning client would be unrevocable when the client
-- is removed, so require the pairing in both directions.
alter table personal_access_tokens
    add constraint personal_access_tokens_oauth_has_client
        check ((kind = 'pat' and client_id is null) or (kind <> 'pat' and client_id is not null));

create index personal_access_tokens_client_idx on personal_access_tokens (client_id);
