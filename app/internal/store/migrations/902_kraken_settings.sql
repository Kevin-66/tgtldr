-- Not upstream: copied into tgtldr as store/migrations/902_kraken_settings.sql by kraken's tldr-app Dockerfile
-- (patch 7). kraken's own switches, which tgtldr's settings don't have, as key -> JSON value; a missing key means
-- its default. Read and written through /api/kraken-settings (api/kraken_settings.go).
create table if not exists kraken_settings (
    key text primary key,
    value jsonb not null,
    updated_at timestamptz not null default now()
);
