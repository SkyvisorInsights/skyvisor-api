drop index if exists personal_access_tokens_client_idx;

alter table personal_access_tokens
    drop constraint if exists personal_access_tokens_oauth_has_client,
    drop constraint if exists personal_access_tokens_kind_valid;

-- Drop rotated_from before client_id: it self-references this table and must
-- go while the table is otherwise intact.
alter table personal_access_tokens
    drop column if exists rotated_from,
    drop column if exists scope,
    drop column if exists client_id,
    drop column if exists kind;

drop table if exists oauth_authorization_codes;
drop table if exists oauth_clients;
