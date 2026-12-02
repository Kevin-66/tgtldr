-- Not upstream: copied into tgtldr as store/migrations/904_kraken_rss_posts.sql by kraken's tldr-app Dockerfile
-- (patch 9). Every stored post of the channels in TGTLDR_RSS_FEEDS with its Telegraph link ('' if none), read once
-- from messages.raw_json (rssfeed/feed.go), so finding the posts whose article is missing and the archive weeks that
-- changed doesn't read every post's raw_json each minute. message_row_id is messages.id: how far it has read.
create table if not exists kraken_rss_posts (
    chat_id bigint not null references chats(id) on delete cascade,
    telegram_message_id integer not null,
    message_row_id bigint not null,
    message_time timestamptz not null,
    url text not null default '',
    primary key (chat_id, telegram_message_id)
);

create index if not exists kraken_rss_posts_url on kraken_rss_posts (url);
