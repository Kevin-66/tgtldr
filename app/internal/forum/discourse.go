package forum

// Not upstream: copied into tgtldr as app/internal/forum by kraken's tldr-app Dockerfile, and started with one hook
// in cmd/server/main.go. Follows Discourse forums (here www.uscardforum.com) as if they were Telegram groups: every
// category becomes a chat (chat_type "forum", no Telegram account), and every post in an enabled one becomes a
// message, so search, the message pages, daily digests and bot delivery work on forum posts unchanged. Summaries are
// per top-level category (summary/forum_summary.go): this file records the category tree in kraken_forum_categories,
// and every topic's title and opening post in kraken_forum_topics (900_kraken_forum.sql).
//
// TGTLDR_FORUMS lists the forums' base URLs, comma-separated; unset, nothing runs. It polls /posts.json (the
// latest 50 posts site-wide, with the Markdown source) every TGTLDR_FORUM_POLL (default 1m) and pages back with
// ?before= to the last post it stored. A category switched on in 群组 (消息保存) gets the last
// TGTLDR_FORUM_BACKFILL (default 48h) of its posts; that bound also caps the catch-up after downtime. 加载历史消息
// reaches further back through Backfill (hooked in from telegram/forum_backfill.go). Every page read, by the poller
// or a backfill, is cached in every category (kraken_forum_posts, with the stretches read in full in
// kraken_forum_stream; 901_kraken_forum_cache.sql), so the forum is read only where nobody has read yet; the oldest
// posts drop out once the cache passes TGTLDR_FORUM_CACHE_MB (default 1024, about 1 GB). A topic's
// opening post is fetched once (/posts/by_number/<topic>/1.json) when one of its replies is stored first. Only what an
// anonymous visitor can see is read. Requests to a host are spaced TGTLDR_FORUM_PACE apart (default 1s); hosts behind
// Cloudflare's challenge (TGTLDR_FORUM_CLEARANCE, here linux.do) are read with a uTLS Firefox client and the cookies
// that forum-clearance's browser earns (see access). Errors are logged and retried on the next poll; they never stop
// the app.

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fr0der1c/tgtldr/app/internal/model"
	"github.com/fr0der1c/tgtldr/app/internal/store"
	utls "github.com/refraction-networking/utls"
	"golang.org/x/net/http2"
)

const (
	// Telegram chat ids stay far below 2^53; forum chats sit at 9e18 + forumHash*1e6 + categoryID.
	chatIDBase          int64 = 9_000_000_000_000_000_000
	chatType                  = "forum"
	maxPages                  = 600
	categoryRefresh           = 6 * time.Hour
	maxPostRunes              = 3000
	maxQuoteRunes             = 80
	replyLookback             = 30 * 24 * time.Hour
	openingPostsPerPoll       = 40
	cacheBatch                = 2000 // cached posts handed to a walk at a time
	cacheTrimEvery            = time.Hour
	cacheTrimChunk            = 10000
)

// Run polls every forum in TGTLDR_FORUMS until ctx ends. It returns nil when none is configured.
func Run(ctx context.Context, st *store.Store) error {
	forums := configuredForums(st, true)
	if len(forums) == 0 {
		return nil
	}
	var wg sync.WaitGroup
	for _, f := range forums {
		wg.Go(func() { f.run(ctx) })
	}
	wg.Wait()
	return nil
}

func configuredForums(st *store.Store, logInvalid bool) []*source {
	var forums []*source
	for _, raw := range strings.Split(os.Getenv("TGTLDR_FORUMS"), ",") {
		raw = strings.TrimRight(strings.TrimSpace(raw), "/")
		if raw == "" {
			continue
		}
		base, err := url.Parse(raw)
		if err != nil || base.Scheme == "" || base.Host == "" {
			if logInvalid {
				log.Printf("forum: ignoring TGTLDR_FORUMS entry %q: not a URL", raw)
			}
			continue
		}
		forums = append(forums, &source{
			base:     raw,
			host:     base.Host,
			st:       st,
			access:   accessFor(base.Host),
			poll:     envDuration("TGTLDR_FORUM_POLL", time.Minute),
			backfill: envDuration("TGTLDR_FORUM_BACKFILL", 48*time.Hour),
			cacheMB:  envInt("TGTLDR_FORUM_CACHE_MB", 1024),
		})
	}
	return forums
}

// Backfill saves the posts written in [start, end) in the given forum categories, and in those of their sub-categories
// that have 消息保存 on, for 加载历史消息 (telegram/forum_backfill.go), one category or a batch. It reads each forum's
// post stream back from the newest post once, whatever the number of categories: from the cache where it has been
// read before, else at the host's pace (uscardforum, 1 s: about 3 minutes per day of stretch not yet read). progress
// gets how far back it has read and how many posts it has found after every batch. It returns the posts saved.
func Backfill(ctx context.Context, st *store.Store, chats []model.Chat, start, end time.Time, progress func(reached time.Time, found int)) (int, error) {
	ids := make([]int64, 0, len(chats))
	for _, chat := range chats {
		ids = append(ids, chat.ID)
	}
	rows, err := st.Pool.Query(ctx, `
		select f.forum_host, f.category_id, f.chat_id from kraken_forum_categories f join chats c on c.id = f.chat_id
		where f.chat_id = any($1) or (f.parent_chat_id = any($1) and c.enabled)
	`, ids)
	if err != nil {
		return 0, fmt.Errorf("list categories to backfill: %w", err)
	}
	byHost := map[string]map[int]int64{}
	for rows.Next() {
		var host string
		var category int
		var chatID int64
		if err := rows.Scan(&host, &category, &chatID); err != nil {
			rows.Close()
			return 0, err
		}
		if byHost[host] == nil {
			byHost[host] = map[int]int64{}
		}
		byHost[host][category] = chatID
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(byHost) == 0 {
		return 0, errors.New("选中的群组里没有论坛版块")
	}

	saved := 0
	for host, categories := range byHost {
		var f *source
		for _, candidate := range configuredForums(st, false) {
			if candidate.host == host {
				f = candidate
			}
		}
		if f == nil {
			return saved, fmt.Errorf("%s 不在 TGTLDR_FORUMS 里，无法回补", host)
		}
		f.categories = categories
		count, err := f.backfillRange(ctx, start, end, func(reached time.Time, found int) {
			if progress != nil {
				progress(reached, saved+found)
			}
		})
		saved += count
		if err != nil {
			return saved, err
		}
	}
	return saved, nil
}

// backfillRange reads this forum's post stream back to start and saves the posts in f.categories from [start, end).
func (f *source) backfillRange(ctx context.Context, start, end time.Time, progress func(reached time.Time, found int)) (int, error) {
	var keep []post
	err := f.walk(ctx, 0, func(posts []post) {
		for _, p := range posts {
			if _, ok := f.categories[p.CategoryID]; !ok || p.PostType != 1 || p.Hidden || p.DeletedAt != nil || p.UserDeleted ||
				p.CreatedAt.Before(start) || !p.CreatedAt.Before(end) {
				continue
			}
			keep = append(keep, p)
		}
	}, func(oldestID int, oldestAt time.Time) bool {
		progress(oldestAt, len(keep))
		return !oldestAt.Before(start)
	})
	if err != nil {
		return 0, err
	}
	if err := f.save(ctx, keep); err != nil {
		return 0, err
	}
	return len(keep), nil
}

type source struct {
	base     string
	host     string
	st       *store.Store
	access   *access
	poll     time.Duration
	backfill time.Duration
	cacheMB  int

	title        string
	categories   map[int]int64 // Discourse category id -> tgtldr chat id
	refreshedAt  time.Time
	watermark    int            // highest post id already handled for every chat enabled at the time
	knownEnabled map[int64]bool // enabled forum chats that the watermark covers
	started      bool
	lastErr      string
	trimmedAt    time.Time
}

func (f *source) run(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		err := f.tick(ctx)
		if ctx.Err() != nil {
			return
		}
		// The app logs nothing in normal operation; say only when the forum starts failing or recovers.
		if err != nil && err.Error() != f.lastErr {
			log.Printf("forum %s: %v; retrying every %s", f.host, err, f.poll)
		} else if err == nil && f.lastErr != "" {
			log.Printf("forum %s: working again", f.host)
		}
		f.lastErr = ""
		if err != nil {
			f.lastErr = err.Error()
		}
		timer.Reset(f.poll)
	}
}

func (f *source) tick(ctx context.Context) error {
	if f.categories == nil || time.Since(f.refreshedAt) > categoryRefresh {
		if err := f.syncCategories(ctx); err != nil {
			if f.categories == nil {
				return err
			}
			log.Printf("forum %s: category refresh failed, keeping the old list: %v", f.host, err)
		}
	}
	chats, err := f.forumChats(ctx)
	if err != nil {
		return err
	}
	enabled := make(map[int64]model.Chat)
	for _, chat := range chats {
		if chat.Enabled {
			enabled[chat.ID] = chat
		}
	}
	if !f.started {
		if err := f.loadWatermark(ctx, enabled); err != nil {
			return err
		}
		f.started = true
	}
	if err := f.collect(ctx, enabled); err != nil {
		return err
	}
	if time.Since(f.trimmedAt) > cacheTrimEvery {
		if err := f.trimCache(ctx); err != nil {
			return err
		}
		f.trimmedAt = time.Now()
	}
	return f.fetchOpeningPosts(ctx)
}

// --- categories -> chats

type siteCategory struct {
	ID               int    `json:"id"`
	Name             string `json:"name"`
	Slug             string `json:"slug"`
	ParentCategoryID int    `json:"parent_category_id"`
}

func (f *source) syncCategories(ctx context.Context) error {
	if f.title == "" {
		var about struct {
			About struct {
				Title string `json:"title"`
			} `json:"about"`
		}
		if err := f.getJSON(ctx, "/about.json", &about); err != nil {
			return err
		}
		f.title = strings.TrimSpace(about.About.Title)
		if f.title == "" {
			f.title = f.host
		}
	}
	var site struct {
		Categories []siteCategory `json:"categories"`
	}
	if err := f.getJSON(ctx, "/site.json", &site); err != nil {
		return err
	}
	if len(site.Categories) == 0 {
		return errors.New("site.json lists no categories")
	}
	names := make(map[int]string, len(site.Categories))
	parents := make(map[int]int, len(site.Categories))
	for _, c := range site.Categories {
		names[c.ID] = strings.TrimSpace(c.Name)
		parents[c.ID] = c.ParentCategoryID
	}
	// The top-level category a category's posts are summarized under (Discourse nests at most a few levels).
	root := func(id int) int {
		for range 5 {
			parent := parents[id]
			if _, known := names[parent]; parent == 0 || !known {
				return id
			}
			id = parent
		}
		return id
	}
	mapping := make(map[int]int64, len(site.Categories))
	for _, c := range site.Categories {
		label := names[c.ID]
		if parent, ok := names[c.ParentCategoryID]; ok && c.ParentCategoryID != 0 {
			label = parent + " › " + names[c.ID]
		}
		path := "/c/" + strconv.Itoa(c.ID)
		if c.Slug != "" {
			path = "/c/" + c.Slug + "/" + strconv.Itoa(c.ID)
		}
		top := ""
		if r := root(c.ID); r != c.ID {
			top = names[r]
		}
		chat, err := f.ensureChat(ctx, model.Chat{
			TelegramChatID: f.chatID(c.ID),
			Title:          f.title + " · " + label,
			Username:       f.host + path,
			ChatType:       chatType,
		}, label, top)
		if err != nil {
			return err
		}
		mapping[c.ID] = chat.ID
	}
	for _, c := range site.Categories {
		var parentChat *int64
		if r := root(c.ID); r != c.ID {
			id := mapping[r]
			parentChat = &id
		}
		_, err := f.st.Pool.Exec(ctx, `
			insert into kraken_forum_categories (chat_id, forum_host, category_id, parent_chat_id)
			values ($1, $2, $3, $4)
			on conflict (chat_id) do update
			set forum_host = excluded.forum_host, category_id = excluded.category_id, parent_chat_id = excluded.parent_chat_id
		`, mapping[c.ID], f.host, c.ID, parentChat)
		if err != nil {
			return fmt.Errorf("record category %d: %w", c.ID, err)
		}
	}
	if f.categories == nil {
		log.Printf("forum %s: following %d categories as chats (enable them under 群组)", f.host, len(mapping))
	}
	f.categories = mapping
	f.refreshedAt = time.Now()
	return nil
}

// ensureChat creates or renames the category's chat; a new one starts disabled. Its 群聊背景 is seeded once (and
// replaced while it still holds an earlier version's seed text); later edits in the UI are kept. top is the
// top-level category's name for a sub-category, "" for a top-level one.
func (f *source) ensureChat(ctx context.Context, chat model.Chat, category, top string) (model.Chat, error) {
	existing, err := f.st.Chats.GetByTelegramID(ctx, chat.TelegramChatID)
	if err != nil && !store.IsNotFound(err) {
		return model.Chat{}, err
	}
	saved := existing
	if err != nil || existing.Title != chat.Title || existing.Username != chat.Username || existing.ChatType != chat.ChatType {
		if saved, err = f.st.Chats.EnsureExists(ctx, chat); err != nil {
			return model.Chat{}, err
		}
	}
	seed := fmt.Sprintf("这是论坛「%s」（%s）的「%s」版块及其子版块，不是群聊。", f.title, f.host, category)
	if top != "" {
		seed = fmt.Sprintf("「%s」不单独生成摘要：AI 总结开启时，它的帖子并入「%s」的每日摘要。这里的群聊背景和额外要求不起作用，"+
			"请在「%s」中设置。", category, top, top)
	}
	firstSeed := fmt.Sprintf(
		"这是论坛「%s」（%s）的「%s」版块，不是群聊。每条消息是一个帖子（楼层），开头的【…】是它所属的话题标题和编号，"+
			"标题相同的帖子属于同一个话题；标有「新话题」的是当天新开的话题。话题链接是 %s/t/<编号>。请按话题归纳，"+
			"提到话题时附上它的链接。",
		f.title, f.host, category, f.base)
	if existing.ID == 0 || (saved.SummaryContext == firstSeed && seed != firstSeed) {
		saved.SummaryContext = seed
		if saved, err = f.st.Chats.Save(ctx, saved); err != nil {
			return model.Chat{}, err
		}
	}
	return saved, nil
}

func (f *source) chatID(categoryID int) int64 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(f.host))
	return chatIDBase + int64(h.Sum32()%1_000_000)*1_000_000 + int64(categoryID)
}

func (f *source) forumChats(ctx context.Context) ([]model.Chat, error) {
	chats, err := f.st.Chats.List(ctx)
	if err != nil {
		return nil, err
	}
	ids := make(map[int64]bool, len(f.categories))
	for _, id := range f.categories {
		ids[id] = true
	}
	out := chats[:0]
	for _, chat := range chats {
		if ids[chat.ID] {
			out = append(out, chat)
		}
	}
	return out, nil
}

// loadWatermark resumes from the newest post already stored, so a restart only fetches what it missed.
func (f *source) loadWatermark(ctx context.Context, enabled map[int64]model.Chat) error {
	ids := make([]int64, 0, len(f.categories))
	for _, id := range f.categories {
		ids = append(ids, id)
	}
	var watermark int
	err := f.st.Pool.QueryRow(ctx,
		`select coalesce(max(telegram_message_id), 0) from messages where chat_id = any($1)`, ids).Scan(&watermark)
	if err != nil {
		return fmt.Errorf("read last stored post: %w", err)
	}
	f.watermark = watermark
	f.knownEnabled = make(map[int64]bool, len(enabled))
	if watermark > 0 {
		for id := range enabled {
			f.knownEnabled[id] = true
		}
	}
	return nil
}

// --- the post stream and its cache

// walk reads the forum's post stream (/posts.json: every public post, newest first, 50 a page) from the newest post
// back, handing each batch to visit until keepGoing, given the oldest post so far, says stop. Stretches already read
// in full (kraken_forum_stream) come from kraken_forum_posts instead of the forum, so only stretches nobody has read
// yet are fetched (at the host's pace) and cached in turn; the newest page is always fetched. limit caps the batches
// (0: no cap).
func (f *source) walk(ctx context.Context, limit int, visit func(posts []post), keepGoing func(oldestID int, oldestAt time.Time) bool) error {
	before := 0
	for batch := 0; limit == 0 || batch < limit; batch++ {
		var posts []post
		if before > 0 {
			cached, covered, err := f.cachedBelow(ctx, before)
			if err != nil {
				return err
			}
			if covered > 0 && len(cached) == 0 {
				before = covered // read in full, but no public posts there
				batch--
				continue
			}
			posts = cached
		}
		if posts == nil {
			path := "/posts.json"
			if before > 0 {
				path += "?before=" + strconv.Itoa(before)
			}
			var resp struct {
				LatestPosts []post `json:"latest_posts"`
			}
			if err := f.getJSON(ctx, path, &resp); err != nil {
				return err
			}
			if len(resp.LatestPosts) == 0 {
				return nil
			}
			posts = resp.LatestPosts
			if err := f.cachePage(ctx, posts, before); err != nil {
				return err
			}
		}
		visit(posts)
		oldestID, oldestAt := posts[0].ID, posts[0].CreatedAt
		for _, p := range posts {
			if p.ID < oldestID {
				oldestID, oldestAt = p.ID, p.CreatedAt
			}
		}
		before = oldestID
		if !keepGoing(oldestID, oldestAt) {
			return nil
		}
	}
	log.Printf("forum %s: stopped reading after %d pages; older posts are skipped", f.host, limit)
	return nil
}

// cachedBelow returns up to cacheBatch cached posts below the given id, newest first, when the stretch just below it
// has been read in full; covered is that stretch's lowest id (0: not read, fetch from the forum).
func (f *source) cachedBelow(ctx context.Context, before int) (posts []post, covered int, err error) {
	err = f.st.Pool.QueryRow(ctx, `
		select lo from kraken_forum_stream where forum_host = $1 and lo <= $2 and hi >= $2
	`, f.host, before-1).Scan(&covered)
	if store.IsNotFound(err) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("read post cache coverage: %w", err)
	}
	rows, err := f.st.Pool.Query(ctx, `
		select data from kraken_forum_posts where forum_host = $1 and post_id >= $2 and post_id < $3
		order by post_id desc limit $4
	`, f.host, covered, before, cacheBatch)
	if err != nil {
		return nil, 0, fmt.Errorf("read post cache: %w", err)
	}
	defer rows.Close()
	posts = []post{}
	for rows.Next() {
		var data []byte
		var p post
		if err := rows.Scan(&data); err != nil {
			return nil, 0, err
		}
		if err := json.Unmarshal(data, &p); err != nil {
			return nil, 0, fmt.Errorf("read cached post: %w", err)
		}
		posts = append(posts, p)
	}
	return posts, covered, rows.Err()
}

// cachePage stores a page fetched with ?before= (0 for the newest page) and records the stretch it covers: every
// public post from its oldest id up to just below before (or up to its newest post).
func (f *source) cachePage(ctx context.Context, posts []post, before int) error {
	lo, hi := posts[0].ID, posts[0].ID
	for _, p := range posts {
		lo, hi = min(lo, p.ID), max(hi, p.ID)
	}
	if before > 0 {
		hi = before - 1
	}
	data, err := json.Marshal(posts)
	if err != nil {
		return err
	}
	tx, err := f.st.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		insert into kraken_forum_posts (forum_host, post_id, created_at, data)
		select $1, (p->>'id')::int, (p->>'created_at')::timestamptz, p from jsonb_array_elements($2::jsonb) p
		on conflict (forum_host, post_id) do update set created_at = excluded.created_at, data = excluded.data
	`, f.host, string(data)); err != nil {
		return fmt.Errorf("cache posts: %w", err)
	}
	// Merge with every recorded stretch it overlaps or touches; the lock keeps the poller and a backfill apart.
	if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtext('kraken_forum_stream:' || $1))`, f.host); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		with gone as (
			delete from kraken_forum_stream where forum_host = $1 and lo <= $3 + 1 and hi >= $2 - 1 returning lo, hi
		)
		insert into kraken_forum_stream (forum_host, lo, hi)
		select $1, least($2, coalesce(min(lo), $2)), greatest($3, coalesce(max(hi), $3)) from gone
	`, f.host, lo, hi); err != nil {
		return fmt.Errorf("record read stretch: %w", err)
	}
	return tx.Commit(ctx)
}

// trimCache keeps the post cache (all forums) at about cacheMB: once over, it drops the oldest posts and shrinks the
// recorded stretches to what is left, so walks reaching further back read the forum again. Deleted rows leave the
// table file as large as before (Postgres reuses the space), so the size is estimated from the rows instead: their
// count times the average size of recent posts' data plus a fixed per-row overhead for the tuple and its index entries.
func (f *source) trimCache(ctx context.Context) error {
	var rows int64
	var avg float64
	err := f.st.Pool.QueryRow(ctx, `
		select (select count(*) from kraken_forum_posts),
		       coalesce((select avg(pg_column_size(data)) from
		                (select data from kraken_forum_posts order by created_at desc limit 5000) recent), 0)
	`).Scan(&rows, &avg)
	if err != nil {
		return fmt.Errorf("measure post cache: %w", err)
	}
	budget := int64(float64(f.cacheMB) * 1024 * 1024 / (avg + 120))
	for excess := rows - budget; excess > 0; excess -= cacheTrimChunk {
		if _, err := f.st.Pool.Exec(ctx, `
			delete from kraken_forum_posts where ctid in (
				select ctid from kraken_forum_posts order by created_at limit $1)
		`, min(excess, cacheTrimChunk)); err != nil {
			return fmt.Errorf("trim post cache: %w", err)
		}
	}
	if rows <= budget {
		return nil
	}
	// Stretches now start at each forum's oldest cached post; stretches entirely below it are gone.
	_, err = f.st.Pool.Exec(ctx, `
		with kept as (select forum_host, min(post_id) as first from kraken_forum_posts group by forum_host),
		dropped as (
			delete from kraken_forum_stream s where not exists (
				select 1 from kept where kept.forum_host = s.forum_host and s.hi >= kept.first)
		)
		update kraken_forum_stream s set lo = kept.first from kept
		where s.forum_host = kept.forum_host and s.lo < kept.first and s.hi >= kept.first
	`)
	if err != nil {
		return fmt.Errorf("trim post cache coverage: %w", err)
	}
	return nil
}

// --- posts -> messages

type post struct {
	ID                int       `json:"id"`
	TopicID           int       `json:"topic_id"`
	TopicTitle        string    `json:"topic_title"`
	TopicSlug         string    `json:"topic_slug"`
	PostNumber        int       `json:"post_number"`
	ReplyToPostNumber int       `json:"reply_to_post_number"`
	PostType          int       `json:"post_type"`
	CategoryID        int       `json:"category_id"`
	UserID            int64     `json:"user_id"`
	Username          string    `json:"username"`
	Raw               string    `json:"raw"`
	CreatedAt         time.Time `json:"created_at"`
	Hidden            bool      `json:"hidden"`
	DeletedAt         *string   `json:"deleted_at"`
	UserDeleted       bool      `json:"user_deleted"`
}

func (f *source) collect(ctx context.Context, enabled map[int64]model.Chat) error {
	floor := time.Now().Add(-f.backfill)
	// Chats switched on since the last poll want their posts back to the floor, or to their newest stored message.
	since := make(map[int64]time.Time)
	for id := range enabled {
		if f.knownEnabled[id] {
			continue
		}
		start := floor
		var latest *time.Time
		err := f.st.Pool.QueryRow(ctx, `select max(message_time) from messages where chat_id = $1`, id).Scan(&latest)
		if err != nil {
			return fmt.Errorf("read newest message of chat %d: %w", id, err)
		}
		if latest != nil && latest.After(start) {
			start = *latest
		}
		since[id] = start
	}
	oldestWanted := time.Now()
	for _, start := range since {
		if start.Before(oldestWanted) {
			oldestWanted = start
		}
	}

	var keep []post
	newest := 0
	err := f.walk(ctx, maxPages, func(posts []post) {
		for _, p := range posts {
			if p.ID > newest {
				newest = p.ID
			}
			chatID, ok := f.categories[p.CategoryID]
			if !ok || p.PostType != 1 || p.Hidden || p.DeletedAt != nil || p.UserDeleted || p.CreatedAt.Before(floor) {
				continue
			}
			if _, on := enabled[chatID]; !on {
				continue
			}
			if p.ID <= f.watermark {
				if start, wanted := since[chatID]; !wanted || !p.CreatedAt.After(start) {
					continue
				}
			}
			keep = append(keep, p)
		}
	}, func(oldestID int, oldestAt time.Time) bool {
		if f.watermark == 0 && len(since) == 0 {
			return false // first run with nothing enabled: just learn where the forum is
		}
		caughtUp := oldestID <= f.watermark || f.watermark == 0
		return !((caughtUp && (len(since) == 0 || oldestAt.Before(oldestWanted))) || oldestAt.Before(floor))
	})
	if err != nil {
		return err
	}

	if err := f.save(ctx, keep); err != nil {
		return err
	}
	if newest > f.watermark {
		f.watermark = newest
	}
	f.knownEnabled = make(map[int64]bool, len(enabled))
	for id := range enabled {
		f.knownEnabled[id] = true
	}
	return nil
}

// save stores the posts as messages of their categories' chats, oldest first so a reply finds the post it answers.
func (f *source) save(ctx context.Context, posts []post) error {
	sort.Slice(posts, func(i, j int) bool { return posts[i].ID < posts[j].ID })
	seen := make(map[[2]int]int, len(posts))
	for _, p := range posts {
		chatID := f.categories[p.CategoryID]
		message, err := f.message(ctx, chatID, p, seen)
		if err != nil {
			return err
		}
		if err := f.st.Messages.Upsert(ctx, message); err != nil {
			return err
		}
		if err := f.saveTopic(ctx, p); err != nil {
			return err
		}
		seen[[2]int{p.TopicID, p.PostNumber}] = p.ID
	}
	return nil
}

func (f *source) message(ctx context.Context, chatID int64, p post, seen map[[2]int]int) (model.Message, error) {
	replyTo := 0
	if p.ReplyToPostNumber > 0 {
		if id, ok := seen[[2]int{p.TopicID, p.ReplyToPostNumber}]; ok {
			replyTo = id
		} else {
			ref, _ := json.Marshal(map[string]int{"topic_id": p.TopicID, "post_number": p.ReplyToPostNumber})
			err := f.st.Pool.QueryRow(ctx, `
				select telegram_message_id from messages
				where chat_id = $1 and message_time >= $2 and raw_json @> $3::jsonb
				order by message_time desc limit 1
			`, chatID, p.CreatedAt.Add(-replyLookback), string(ref)).Scan(&replyTo)
			if err != nil && !store.IsNotFound(err) {
				return model.Message{}, fmt.Errorf("look up replied post: %w", err)
			}
		}
	}

	header := fmt.Sprintf("【%s · t/%d】", strings.TrimSpace(p.TopicTitle), p.TopicID)
	if p.PostNumber == 1 {
		header = fmt.Sprintf("【新话题 · %s · t/%d】", strings.TrimSpace(p.TopicTitle), p.TopicID)
	}
	slug := p.TopicSlug
	if slug == "" {
		slug = "topic"
	}
	raw, _ := json.Marshal(map[string]any{
		"source":               "discourse",
		"forum":                f.host,
		"post_id":              p.ID,
		"topic_id":             p.TopicID,
		"post_number":          p.PostNumber,
		"reply_to_post_number": p.ReplyToPostNumber,
		"category_id":          p.CategoryID,
		"url":                  fmt.Sprintf("%s/t/%s/%d/%d", f.base, slug, p.TopicID, p.PostNumber),
	})
	return model.Message{
		ChatID:            chatID,
		TelegramMessageID: p.ID,
		TelegramSenderID:  p.UserID,
		SenderName:        p.Username,
		SenderUsername:    p.Username,
		SenderIsBot:       p.UserID <= 0, // system, discobot
		TextContent:       header + "\n" + PlainText(p.Raw),
		MessageType:       "text",
		ReplyToMessageID:  replyTo,
		MessageTime:       p.CreatedAt,
		RawJSON:           string(raw),
	}, nil
}

// --- topics and their opening posts

// saveTopic keeps the topic's current title; an opening post that is itself stored also fills in its body.
func (f *source) saveTopic(ctx context.Context, p post) error {
	var err error
	if p.PostNumber == 1 {
		_, err = f.st.Pool.Exec(ctx, `
			insert into kraken_forum_topics (forum_host, topic_id, title, slug, opener, opened_at, body)
			values ($1, $2, $3, $4, $5, $6, $7)
			on conflict (forum_host, topic_id) do update
			set title = excluded.title, slug = excluded.slug, opener = excluded.opener, opened_at = excluded.opened_at,
			    body = excluded.body
		`, f.host, p.TopicID, strings.TrimSpace(p.TopicTitle), p.TopicSlug, p.Username, p.CreatedAt, PlainText(p.Raw))
	} else {
		_, err = f.st.Pool.Exec(ctx, `
			insert into kraken_forum_topics (forum_host, topic_id, title, slug) values ($1, $2, $3, $4)
			on conflict (forum_host, topic_id) do update set title = excluded.title, slug = excluded.slug
		`, f.host, p.TopicID, strings.TrimSpace(p.TopicTitle), p.TopicSlug)
	}
	if err != nil {
		return fmt.Errorf("save topic %d: %w", p.TopicID, err)
	}
	return nil
}

// fetchOpeningPosts fills in the opening post of topics first seen through a reply, newest topics first, a few per
// poll: as many as take half a poll interval at the host's pace, at most openingPostsPerPoll. A topic whose opening
// post is gone or not public gets an empty body, so it isn't asked for again.
func (f *source) fetchOpeningPosts(ctx context.Context) error {
	perPoll := min(openingPostsPerPoll, max(1, int(f.poll/2/f.access.pace)))
	rows, err := f.st.Pool.Query(ctx, `
		select topic_id from kraken_forum_topics where forum_host = $1 and body is null
		order by topic_id desc limit $2
	`, f.host, perPoll)
	if err != nil {
		return fmt.Errorf("list topics without opening post: %w", err)
	}
	var topics []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		topics = append(topics, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, topic := range topics {
		var op post
		err := f.getJSON(ctx, "/posts/by_number/"+strconv.Itoa(topic)+"/1.json", &op)
		var status statusError
		switch {
		case errors.As(err, &status) && status.gone():
			op = post{}
		case err != nil:
			return err
		}
		body, opener, openedAt := "", op.Username, &op.CreatedAt
		if op.ID != 0 && op.PostType == 1 && !op.Hidden && op.DeletedAt == nil && !op.UserDeleted {
			body = PlainText(op.Raw)
		}
		if op.ID == 0 {
			openedAt = nil
		}
		_, err = f.st.Pool.Exec(ctx, `
			update kraken_forum_topics set opener = $3, opened_at = $4, body = $5 where forum_host = $1 and topic_id = $2
		`, f.host, topic, opener, openedAt, body)
		if err != nil {
			return fmt.Errorf("save opening post of topic %d: %w", topic, err)
		}
	}
	return nil
}

// --- Discourse Markdown -> transcript text

var (
	imageRe      = regexp.MustCompile(`!\[[^\]]*\]\([^)]*\)`)
	attachmentRe = regexp.MustCompile(`\[([^\]|]*)\|attachment\]\([^)]*\)`)
	bbcodeRe     = regexp.MustCompile(`\[/?(details|spoiler|poll|center|right|left|size|color|b|i|u|s)([ =][^\]]*)?\]`)
	quoteOpenRe  = regexp.MustCompile(`^\[quote(?:="?([^,"\]]*)[^\]]*)?\]`)
	blankLinesRe = regexp.MustCompile(`\n{3,}`)
)

// PlainText shortens a post's Markdown for the summarizer: images and attachments become markers, quotes become a
// one-line excerpt (tgtldr already shows the replied-to post), and very long posts are cut.
func PlainText(raw string) string {
	text := strings.ReplaceAll(raw, "\r\n", "\n")
	text = collapseQuotes(text)
	text = imageRe.ReplaceAllString(text, "[图片]")
	text = attachmentRe.ReplaceAllString(text, "[附件 $1]")
	text = bbcodeRe.ReplaceAllString(text, "")
	text = blankLinesRe.ReplaceAllString(strings.TrimSpace(text), "\n\n")
	if runes := []rune(text); len(runes) > maxPostRunes {
		text = string(runes[:maxPostRunes]) + "…（帖子过长，已截断）"
	}
	return text
}

// collapseQuotes replaces [quote="user, post:3, topic:1"]…[/quote] blocks, innermost first, with
// 「引用 user：excerpt」.
func collapseQuotes(text string) string {
	for range 50 {
		end := strings.Index(text, "[/quote]")
		if end < 0 {
			return text
		}
		start := strings.LastIndex(text[:end], "[quote")
		if start < 0 {
			return text[:end] + text[end+len("[/quote]"):]
		}
		open := quoteOpenRe.FindStringSubmatch(text[start:end])
		if open == nil {
			return text
		}
		body := strings.Join(strings.Fields(text[start+len(open[0]):end]), " ")
		if runes := []rune(body); len(runes) > maxQuoteRunes {
			body = string(runes[:maxQuoteRunes]) + "…"
		}
		who := strings.TrimSpace(open[1])
		replacement := "「引用：" + body + "」"
		if who != "" {
			replacement = "「引用 " + who + "：" + body + "」"
		}
		text = text[:start] + replacement + text[end+len("[/quote]"):]
	}
	return text
}

// --- HTTP

type statusError struct {
	code       int
	retryAfter time.Duration
	html       bool // an HTML page instead of Discourse's JSON error: Cloudflare, not the forum
}

func (e statusError) Error() string {
	if e.code == http.StatusForbidden && e.html {
		return "HTTP 403 (probably a Cloudflare challenge for this server's IP)"
	}
	return fmt.Sprintf("HTTP %d", e.code)
}

// gone reports the forum itself saying a post doesn't exist or isn't public.
func (e statusError) gone() bool {
	return !e.html && (e.code == http.StatusNotFound || e.code == http.StatusForbidden)
}

func (f *source) getJSON(ctx context.Context, path string, out any) error {
	a := f.access
	fail := func(err error) error {
		// Without the ?before= cursor, so a lasting failure logs once instead of once per poll.
		return fmt.Errorf("GET %s: %w", strings.SplitN(path, "?", 2)[0], err)
	}
	if a.clearance != "" && !a.cleared() {
		if err := a.clear(ctx, time.Time{}); err != nil {
			return fail(err)
		}
	}
	recleared := false
	for attempt := 0; ; attempt++ {
		sent := time.Now()
		err := f.getJSONOnce(ctx, path, out)
		if err == nil {
			a.succeeded()
			return nil
		}
		var status statusError
		if !errors.As(err, &status) {
			return fail(err)
		}
		switch {
		case status.code == http.StatusTooManyRequests && a.clearance != "":
			log.Printf("forum %s: rate-limited (HTTP 429), leaving it alone for %s", a.host, a.rateLimited())
			return fail(err)
		case status.code == http.StatusTooManyRequests && attempt < 2:
			wait := status.retryAfter
			if wait <= 0 || wait > 2*time.Minute {
				wait = 30 * time.Second
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		case status.code == http.StatusForbidden && status.html && a.clearance != "" && !recleared:
			if err := a.clear(ctx, sent); err != nil {
				return fail(err)
			}
			recleared = true
		default:
			return fail(err)
		}
	}
}

func (f *source) getJSONOnce(ctx context.Context, path string, out any) error {
	a := f.access
	if err := a.turn(ctx); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.base+path, nil)
	if err != nil {
		return err
	}
	a.prepare(req)
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	a.remember(resp)
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		seconds, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		return statusError{
			code:       resp.StatusCode,
			retryAfter: time.Duration(seconds) * time.Second,
			html:       strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html"),
		}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(out); err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	return nil
}

// --- access: pace, Cloudflare clearance, uTLS

// access is shared by everything that reads one forum host: the poller and any backfill. It spaces their requests
// TGTLDR_FORUM_PACE apart (host=duration pairs; default 1s). Hosts in TGTLDR_FORUM_CLEARANCE (host=URL of
// forum-clearance) sit behind Cloudflare's challenge: they are read with a uTLS Firefox client, sending the cookies,
// user agent and languages that forum-clearance's browser earned, and asking it again when Cloudflare challenges
// (403). A 429 from such a host leaves it alone for 2 minutes, doubling up to 30, during which requests fail at once.
type access struct {
	host      string
	pace      time.Duration
	clearance string
	client    *http.Client

	mu         sync.Mutex
	next       time.Time
	pausedTill time.Time
	backoff    time.Duration
	cookies    map[string]string
	ua, lang   string
	clearedAt  time.Time
	clearing   sync.Mutex
}

var (
	accessesMu sync.Mutex
	accesses   = map[string]*access{}
)

func accessFor(host string) *access {
	accessesMu.Lock()
	defer accessesMu.Unlock()
	if a := accesses[host]; a != nil {
		return a
	}
	a := &access{host: host, pace: time.Second, cookies: map[string]string{}, client: &http.Client{Timeout: 30 * time.Second}}
	if value, ok := hostSetting("TGTLDR_FORUM_PACE", host); ok {
		if pace, err := time.ParseDuration(value); err == nil && pace > 0 {
			a.pace = pace
		}
	}
	if value, ok := hostSetting("TGTLDR_FORUM_CLEARANCE", host); ok && value != "" {
		a.clearance = strings.TrimRight(value, "/")
		a.client = &http.Client{Timeout: 30 * time.Second, Transport: &http2.Transport{DialTLSContext: firefoxTLS}}
	}
	accesses[host] = a
	return a
}

// hostSetting reads host's value from a comma-separated list of host=value pairs in an environment variable.
func hostSetting(name, host string) (string, bool) {
	for _, entry := range strings.Split(os.Getenv(name), ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(entry), "=")
		if ok && strings.TrimSpace(key) == host {
			return strings.TrimSpace(value), true
		}
	}
	return "", false
}

// firefoxTLS dials with Firefox's TLS ClientHello (uTLS), matching the user agent of forum-clearance's Firefox.
func firefoxTLS(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	raw, err := (&net.Dialer{Timeout: 15 * time.Second}).DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	conn := utls.UClient(raw, &utls.Config{ServerName: host}, utls.HelloFirefox_Auto)
	if err := conn.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, err
	}
	return conn, nil
}

// turn waits for the host's next request slot; while the host is left alone after a 429 it fails at once instead.
func (a *access) turn(ctx context.Context) error {
	a.mu.Lock()
	now := time.Now()
	if now.Before(a.pausedTill) {
		till := a.pausedTill
		a.mu.Unlock()
		return fmt.Errorf("left alone after HTTP 429 until %s", till.Format("15:04"))
	}
	start := now
	if a.next.After(now) {
		start = a.next
	}
	a.next = start.Add(a.pace)
	a.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Until(start)):
		return nil
	}
}

func (a *access) rateLimited() time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.backoff = min(max(2*a.backoff, 2*time.Minute), 30*time.Minute)
	a.pausedTill = time.Now().Add(a.backoff)
	return a.backoff
}

func (a *access) succeeded() {
	a.mu.Lock()
	a.backoff = 0
	a.mu.Unlock()
}

func (a *access) cleared() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.clearedAt.IsZero()
}

func (a *access) prepare(req *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "tgtldr")
	if a.ua != "" {
		req.Header.Set("User-Agent", a.ua)
	}
	if a.lang != "" {
		req.Header.Set("Accept-Language", a.lang)
	}
	if len(a.cookies) > 0 {
		names := make([]string, 0, len(a.cookies))
		for name := range a.cookies {
			names = append(names, name)
		}
		sort.Strings(names)
		parts := make([]string, 0, len(names))
		for _, name := range names {
			parts = append(parts, name+"="+a.cookies[name])
		}
		req.Header.Set("Cookie", strings.Join(parts, "; "))
	}
}

// remember keeps the cookies a clearance host sets or renews in its responses (Cloudflare rotates __cf_bm).
func (a *access) remember(resp *http.Response) {
	if a.clearance == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, cookie := range resp.Cookies() {
		if cookie.MaxAge < 0 {
			delete(a.cookies, cookie.Name)
		} else {
			a.cookies[cookie.Name] = cookie.Value
		}
	}
}

// clear asks forum-clearance's browser for new cookies, unless another request got some after since.
func (a *access) clear(ctx context.Context, since time.Time) error {
	a.clearing.Lock()
	defer a.clearing.Unlock()
	a.mu.Lock()
	fresh := a.clearedAt.After(since)
	a.mu.Unlock()
	if fresh {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		a.clearance+"/clearance?url="+url.QueryEscape("https://"+a.host+"/"), nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("forum-clearance: %w", err)
	}
	defer resp.Body.Close()
	var body struct {
		Cookies   map[string]string `json:"cookies"`
		UA        string            `json:"ua"`
		Languages string            `json:"languages"`
		Seconds   float64           `json:"seconds"`
		Error     string            `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return fmt.Errorf("forum-clearance: HTTP %d: %w", resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK || body.UA == "" {
		return fmt.Errorf("forum-clearance: HTTP %d: %s", resp.StatusCode, body.Error)
	}
	a.mu.Lock()
	a.cookies, a.ua, a.lang, a.clearedAt = body.Cookies, body.UA, body.Languages, time.Now()
	if a.cookies == nil {
		a.cookies = map[string]string{}
	}
	a.mu.Unlock()
	log.Printf("forum %s: new Cloudflare clearance from forum-clearance's browser (%.0fs)", a.host, body.Seconds)
	return nil
}

func envInt(name string, fallback int) int {
	value, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name)))
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}

func envDuration(name string, fallback time.Duration) time.Duration {
	value, err := time.ParseDuration(strings.TrimSpace(os.Getenv(name)))
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}
