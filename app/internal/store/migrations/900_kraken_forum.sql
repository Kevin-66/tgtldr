-- Not upstream: copied into tgtldr as store/migrations/900_kraken_forum.sql by kraken's tldr-app Dockerfile (patch 5).
-- Applied once by name like upstream's own files; "900_" sorts it after them.

-- The forum categories that kraken's forum poller stores as chats, and for a sub-category the chat of its top-level
-- category, whose daily summary its posts go into.
create table if not exists kraken_forum_categories (
    chat_id bigint primary key references chats(id) on delete cascade,
    forum_host text not null,
    category_id integer not null,
    parent_chat_id bigint references chats(id) on delete cascade
);

-- Every topic with a stored post: its title, and its opening post, which forum summaries print above the day's
-- replies even when it was posted on an earlier day. body is null until the poller has fetched it, '' if it is gone.
create table if not exists kraken_forum_topics (
    forum_host text not null,
    topic_id integer not null,
    title text not null default '',
    slug text not null default '',
    opener text not null default '',
    opened_at timestamptz,
    body text,
    primary key (forum_host, topic_id)
);

-- Whether a chat gets a daily summary of its own; upstream's queries for "AI 总结 is on" are patched to ask this.
-- Telegram chats: their AI 总结 switch. Forum sub-categories: never. A forum's top-level category: when it or any of
-- its sub-categories has AI 总结 on; its one summary covers exactly those categories' posts.
create or replace function kraken_summarizes(target bigint) returns boolean
language sql stable as $$
    select case
        when f.chat_id is null then c.summary_enabled
        when f.parent_chat_id is not null then false
        else c.summary_enabled or exists (
            select 1
            from kraken_forum_categories sub
            join chats sc on sc.id = sub.chat_id
            where sub.parent_chat_id = c.id and sc.summary_enabled
        )
    end
    from chats c
    left join kraken_forum_categories f on f.chat_id = c.id
    where c.id = target
$$;
