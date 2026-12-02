-- Not upstream: copied into tgtldr as store/migrations/905_kraken_rss_sources.sql by kraken's tldr-app Dockerfile
-- (patch 9). Each post's source link too, so the parts RSStT splits a long article into ("… (Part 1)", "… (Part 2)",
-- one source link) and its reposts become one item, in the file of their newest post. kraken_rss_posts is only an
-- index of messages: emptied here, the feed writer reads every post again (a few seconds), now with its source link.
alter table kraken_rss_posts add column if not exists source text not null default '';
truncate kraken_rss_posts;
create index if not exists kraken_rss_posts_source on kraken_rss_posts (chat_id, source);
