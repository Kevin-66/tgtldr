-- Not upstream (kraken). WeChat groups whose daily summaries are written on the owner's Mac by WeChat TLDR and pushed
-- here (api/wechat_routes.go): tldr keeps no WeChat messages and calls no model for them.

-- Each WeChat group is a chat (chat_type 'wechat'), keyed by WeChat's conversation id.
create table if not exists kraken_wechat_groups (
    chat_id bigint primary key references chats(id) on delete cascade,
    conversation_id text not null unique
);

-- The summaries the Mac pushed, by group and local day. summary/wechat_summary.go turns them into the chats' daily
-- summaries; message_count is the messages from others it summarised.
create table if not exists kraken_wechat_summaries (
    chat_id bigint not null references chats(id) on delete cascade,
    summary_date date not null,
    content text not null,
    message_count integer not null default 0,
    model text not null default '',
    pushed_at timestamptz not null default now(),
    primary key (chat_id, summary_date)
);

-- Days the Mac has pushed: a WeChat group without a summary on such a day had no messages from others.
create table if not exists kraken_wechat_days (
    summary_date date primary key,
    pushed_at timestamptz not null default now()
);
