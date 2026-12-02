-- Not upstream: copied into tgtldr as store/migrations/903_kraken_rss.sql by kraken's tldr-app Dockerfile (patch 9).
-- The Telegraph articles behind the posts of the channels in TGTLDR_RSS_FEEDS (rssfeed/feed.go): api.telegra.ph's
-- getPage result as returned (title, description, author, content nodes), fetched once per article and kept: the weekly
-- archives are built from them (about 10 KB per post before compression).
create table if not exists kraken_rss_articles (
    url text primary key,
    data jsonb not null,
    fetched_at timestamptz not null default now()
);

create index if not exists kraken_rss_articles_fetched_at on kraken_rss_articles (fetched_at);
