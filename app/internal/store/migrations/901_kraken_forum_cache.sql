-- Not upstream: copied into tgtldr as store/migrations/901_kraken_forum_cache.sql by kraken's tldr-app Dockerfile
-- (patch 5). The forum post-stream cache: every post the poller or a backfill reads from /posts.json, in every
-- category, so a later backfill reads the forum only for stretches nobody has read yet.

-- The posts, as forum_discourse.go's post struct (the /posts.json fields it uses).
create table if not exists kraken_forum_posts (
    forum_host text not null,
    post_id integer not null,
    created_at timestamptz not null,
    data jsonb not null,
    primary key (forum_host, post_id)
);

-- The poller trims the oldest posts first once the cache is over TGTLDR_FORUM_CACHE_MB (default 1 GB).
create index if not exists kraken_forum_posts_created_at on kraken_forum_posts (created_at);

-- Stretches of the stream read in full: every public post with an id in [lo, hi] is in kraken_forum_posts.
-- Overlapping and touching stretches are merged as they are recorded.
create table if not exists kraken_forum_stream (
    forum_host text not null,
    lo integer not null,
    hi integer not null,
    primary key (forum_host, lo)
);
