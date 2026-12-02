package summary

// Not upstream: copied into tgtldr's summary package by kraken's tldr-app Dockerfile (patch 5), and reached through one
// hook at the top of RunDailySummary and one in BuildContextPreview. A forum's top-level category is summarized as one
// unit: the day's posts of every category in its family (itself and its sub-categories, per kraken_forum_categories)
// whose AI 总结 is on, in one model call that is never split into chunks. The transcript groups the posts by topic:
// title, category and link once, then the opening post (also when it was posted on an earlier day; from
// kraken_forum_topics), then the day's replies by floor number. Sub-categories get no summaries of their own.
//
// Days are cut in the default timezone (Settings), like the scheduler's target date; upstream's own summaries use
// each chat's summary_timezone column instead. With the attachPreviousDaySummary switch on, the category's summary of
// the day before goes in front of the transcript (previous_day.go).

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fr0der1c/tgtldr/app/internal/model"
	"github.com/fr0der1c/tgtldr/app/internal/openai"
	"github.com/fr0der1c/tgtldr/app/internal/store"
)

const forumReplyExcerptRunes = 80

type forumUnit struct {
	host     string
	sub      bool
	parentID int64
	members  []model.Chat // the family's categories with AI 总结 on
}

type forumPost struct {
	message    model.Message
	category   string
	topicID    int
	postNumber int
	replyTo    int // floor number of the post it answers, 0 for the topic itself
}

type forumTopic struct {
	id       int
	title    string
	slug     string
	opener   string
	openedAt *time.Time
	body     *string
	posts    []forumPost
}

// forumUnitFor reports ok=false for chats that aren't forum categories, which keep upstream's path.
func (s *Service) forumUnitFor(ctx context.Context, chat model.Chat) (forumUnit, bool, error) {
	var unit forumUnit
	var parent *int64
	err := s.store.Pool.QueryRow(ctx,
		`select forum_host, parent_chat_id from kraken_forum_categories where chat_id = $1`, chat.ID,
	).Scan(&unit.host, &parent)
	if store.IsNotFound(err) {
		return forumUnit{}, false, nil
	}
	if err != nil {
		return forumUnit{}, false, fmt.Errorf("read forum category of chat %d: %w", chat.ID, err)
	}
	if parent != nil {
		unit.sub, unit.parentID = true, *parent
		return unit, true, nil
	}
	rows, err := s.store.Pool.Query(ctx, `
		select c.id from chats c join kraken_forum_categories f on f.chat_id = c.id
		where (c.id = $1 or f.parent_chat_id = $1) and c.summary_enabled
		order by c.id
	`, chat.ID)
	if err != nil {
		return forumUnit{}, false, fmt.Errorf("list forum categories under chat %d: %w", chat.ID, err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return forumUnit{}, false, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return forumUnit{}, false, err
	}
	for _, id := range ids {
		member, err := s.store.Chats.GetByID(ctx, id)
		if err != nil {
			return forumUnit{}, false, err
		}
		unit.members = append(unit.members, member)
	}
	return unit, true, nil
}

func (s *Service) runForumSummary(ctx context.Context, chat model.Chat, date string) (model.Summary, bool, error) {
	unit, ok, err := s.forumUnitFor(ctx, chat)
	if !ok || err != nil {
		return model.Summary{}, ok, err
	}
	settings, err := s.store.Settings.Get(ctx)
	if err != nil {
		return model.Summary{}, true, err
	}
	result := model.Summary{
		ChatID:         chat.ID,
		SummaryDate:    date,
		Status:         model.SummaryStatusSucceeded,
		Model:          resolveSummaryModel(chat, settings),
		RequestedModel: resolveSummaryModel(chat, settings),
		GeneratedAt:    s.clock.Now(),
	}
	if unit.sub {
		message, err := s.forumSubNotice(ctx, unit)
		if err != nil {
			return model.Summary{}, true, err
		}
		result.Status, result.ErrorMessage = model.SummaryStatusFailed, message
		return result, true, nil
	}

	transcript, count, err := s.forumTranscript(ctx, chat, unit, settings, date)
	if err != nil {
		return model.Summary{}, true, err
	}
	result.SourceMessageCount = count
	if count == 0 {
		result.Content = emptySummaryContent(settings.Language)
		return result, true, nil
	}
	transcript = s.previousDayBlock(ctx, chat, date, settings.Language) + transcript
	ctx = openai.FlexAllowed(ctx)
	client := openai.New(openai.Config{
		BaseURL: settings.OpenAIBaseURL,
		APIKey:  settings.OpenAIAPIKey,
		Model:   result.Model,
		Timeout: s.openAITimeout,
		Stream:  settings.OpenAIRequestMode != model.OpenAIRequestModeNonStream,
	})
	prompt := buildFinalPrompt(settings.Language, chat.SummaryContext, chat.SummaryPrompt)
	budget := resolveSummaryBudget(settings, result.Model, prompt)
	response, err := callDailyModel(ctx, client, settings, result.Model, "direct", nil, prompt, transcript, budget.FinalRequestMax)
	if err != nil {
		return failDailySummary(result, err), true, nil
	}
	result.ChunkCount = 1
	return completeDailySummary(result, response), true, nil
}

func (s *Service) forumContextPreview(ctx context.Context, summary model.Summary, chat model.Chat) (model.SummaryContextPreview, bool, error) {
	unit, ok, err := s.forumUnitFor(ctx, chat)
	if !ok || err != nil {
		return model.SummaryContextPreview{}, ok, err
	}
	if unit.sub {
		message, err := s.forumSubNotice(ctx, unit)
		if err != nil {
			return model.SummaryContextPreview{}, true, err
		}
		return model.SummaryContextPreview{}, true, fmt.Errorf("%s", message)
	}
	settings, err := s.store.Settings.Get(ctx)
	if err != nil {
		return model.SummaryContextPreview{}, true, err
	}
	transcript, count, err := s.forumTranscript(ctx, chat, unit, settings, summary.SummaryDate)
	if err != nil {
		return model.SummaryContextPreview{}, true, err
	}
	preview := model.SummaryContextPreview{
		SummaryID:     summary.ID,
		ChatID:        summary.ChatID,
		SummaryDate:   summary.SummaryDate,
		Model:         resolveSummaryModel(chat, settings),
		SystemPrompt:  buildFinalPrompt(settings.Language, chat.SummaryContext, chat.SummaryPrompt),
		MessageCount:  count,
		Chunks:        []model.SummaryContextChunk{},
		PreviewNotice: previewNotice(settings.Language),
	}
	if count > 0 {
		transcript = s.previousDayBlock(ctx, chat, summary.SummaryDate, settings.Language) + transcript
		preview.ChunkCount = 1
		preview.Chunks = append(preview.Chunks, model.SummaryContextChunk{Index: 0, MessageCount: count, Content: transcript})
	}
	return preview, true, nil
}

func (s *Service) forumSubNotice(ctx context.Context, unit forumUnit) (string, error) {
	parent, err := s.store.Chats.GetByID(ctx, unit.parentID)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("论坛子版块不单独生成摘要：AI 总结开启时，它的帖子并入「%s」的每日摘要。", parent.Title), nil
}

// forumTranscript returns the day's posts of the unit's members grouped by topic, and how many posts it holds.
func (s *Service) forumTranscript(ctx context.Context, chat model.Chat, unit forumUnit, settings model.AppSettings, date string) (string, int, error) {
	timezone := strings.TrimSpace(settings.DefaultTimezone)
	if timezone == "" {
		timezone = resolveSummaryTimezone(chat, "")
	}
	location, err := loadLocation(timezone)
	if err != nil {
		return "", 0, err
	}
	start, end, err := dayRange(date, timezone)
	if err != nil {
		return "", 0, err
	}

	forumName, _, _ := strings.Cut(chat.Title, " · ")
	memberIDs := make([]int64, 0, len(unit.members))
	var posts []forumPost
	for _, member := range unit.members {
		memberIDs = append(memberIDs, member.ID)
		messages, err := s.store.Messages.ListForRange(ctx, member.ID, start, end)
		if err != nil {
			return "", 0, err
		}
		_, category, _ := strings.Cut(member.Title, " · ")
		for _, message := range messages {
			if shouldSkipMessage(message, member) || strings.TrimSpace(message.SummaryText()) == "" {
				continue
			}
			var raw struct {
				TopicID           int `json:"topic_id"`
				PostNumber        int `json:"post_number"`
				ReplyToPostNumber int `json:"reply_to_post_number"`
			}
			if err := json.Unmarshal([]byte(message.RawJSON), &raw); err != nil || raw.TopicID == 0 {
				continue
			}
			posts = append(posts, forumPost{
				message: message, category: category, topicID: raw.TopicID, postNumber: raw.PostNumber,
				replyTo: raw.ReplyToPostNumber,
			})
		}
	}
	if len(posts) == 0 {
		return "", 0, nil
	}

	// Replies stored before reply_to_post_number was recorded: recover the floor from the replied post's id.
	byID := make(map[int]int, len(posts))
	for _, post := range posts {
		byID[post.message.TelegramMessageID] = post.postNumber
	}
	var missing []int
	for _, post := range posts {
		if post.replyTo == 0 && post.message.ReplyToMessageID != 0 {
			if _, ok := byID[post.message.ReplyToMessageID]; !ok {
				missing = append(missing, post.message.ReplyToMessageID)
			}
		}
	}
	excerpts, err := s.forumReplyTargets(ctx, memberIDs, posts, missing, byID, start.Add(-30*24*time.Hour))
	if err != nil {
		return "", 0, err
	}
	for i := range posts {
		if posts[i].replyTo == 0 && posts[i].message.ReplyToMessageID != 0 {
			posts[i].replyTo = byID[posts[i].message.ReplyToMessageID]
		}
	}

	topics, err := s.forumTopics(ctx, unit.host, posts)
	if err != nil {
		return "", 0, err
	}

	categories := make([]string, 0, len(unit.members))
	for _, member := range unit.members {
		_, category, _ := strings.Cut(member.Title, " · ")
		categories = append(categories, category)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "以下是论坛「%s」（%s）%s 的帖子（%s），共 %d 帖、%d 个话题，来自这些版块：%s。\n",
		forumName, unit.host, date, timezone, len(posts), len(topics), strings.Join(categories, "、"))
	b.WriteString("帖子按话题分组：每个话题先给出标题、版块和链接，再给出主帖（楼主原文；若主帖不是当天发的会注明日期），" +
		"然后是当天的回复。#数字 是楼层号，「回复 #数字」表示回复的是该楼。\n")
	for _, topic := range topics {
		b.WriteString("\n=== 话题：")
		b.WriteString(topic.title)
		fmt.Fprintf(&b, "\n链接：https://%s/t/%d ｜ 版块：%s ｜ 当天 %d 帖\n", unit.host, topic.id, topic.posts[0].category, len(topic.posts))

		replies := topic.posts
		if topic.posts[0].postNumber == 1 {
			op := topic.posts[0]
			fmt.Fprintf(&b, "主帖 #1 %s（%s，当天发布）：\n%s\n", op.message.SenderName,
				formatTranscriptTime(op.message.MessageTime, location), forumPostBody(op.message))
			replies = topic.posts[1:]
		} else if topic.body != nil && *topic.body != "" {
			when := ""
			if topic.openedAt != nil {
				when = "（" + topic.openedAt.In(location).Format("2006-01-02") + " 发布）"
				if topic.openedAt.In(location).Format("2006-01-02") == date {
					when = "（" + formatTranscriptTime(*topic.openedAt, location) + "，当天发布）"
				}
			}
			fmt.Fprintf(&b, "主帖 #1 %s%s：\n%s\n", topic.opener, when, *topic.body)
		} else {
			b.WriteString("主帖：（未能获取）\n")
		}
		if len(replies) > 0 {
			b.WriteString("当天回复：\n")
		}
		for _, reply := range replies {
			fmt.Fprintf(&b, "#%d %s %s", reply.postNumber, formatTranscriptTime(reply.message.MessageTime, location),
				reply.message.SenderName)
			switch {
			case reply.replyTo == 1:
				b.WriteString("（回复主帖）")
			case reply.replyTo > 0:
				fmt.Fprintf(&b, "（回复 #%d", reply.replyTo)
				if excerpt, ok := excerpts[[2]int{reply.topicID, reply.replyTo}]; ok {
					b.WriteString("：" + excerpt)
				}
				b.WriteString("）")
			}
			b.WriteString("：\n")
			b.WriteString(forumPostBody(reply.message))
			b.WriteString("\n")
		}
	}
	return b.String(), len(posts), nil
}

// forumReplyTargets resolves floors of replied posts outside the day (by post id), and returns an excerpt of every
// replied post that isn't in the day's transcript, keyed by topic and floor.
func (s *Service) forumReplyTargets(ctx context.Context, memberIDs []int64, posts []forumPost, missing []int, byID map[int]int, since time.Time) (map[[2]int]string, error) {
	inDay := make(map[[2]int]bool, len(posts))
	for _, post := range posts {
		inDay[[2]int{post.topicID, post.postNumber}] = true
	}
	wanted := map[[2]int]bool{}
	for _, post := range posts {
		if post.replyTo > 1 && !inDay[[2]int{post.topicID, post.replyTo}] {
			wanted[[2]int{post.topicID, post.replyTo}] = true
		}
	}
	excerpts := map[[2]int]string{}
	if len(wanted) == 0 && len(missing) == 0 {
		return excerpts, nil
	}
	var pairs []string
	for key := range wanted {
		pairs = append(pairs, fmt.Sprintf(`{"topic_id":%d,"post_number":%d}`, key[0], key[1]))
	}
	rows, err := s.store.Pool.Query(ctx, `
		select telegram_message_id, sender_name, text_content,
		       (raw_json->>'topic_id')::int, (raw_json->>'post_number')::int
		from messages
		where chat_id = any($1) and message_time >= $4
		  and (telegram_message_id = any($2) or raw_json @> any($3::text[]::jsonb[]))
	`, memberIDs, missing, pairs, since)
	if err != nil {
		return nil, fmt.Errorf("look up replied posts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, topic, floor int
		var sender, text string
		if err := rows.Scan(&id, &sender, &text, &topic, &floor); err != nil {
			return nil, err
		}
		byID[id] = floor
		if !inDay[[2]int{topic, floor}] {
			excerpt := []rune(strings.Join(strings.Fields(forumPostBody(model.Message{TextContent: text})), " "))
			if len(excerpt) > forumReplyExcerptRunes {
				excerpt = append(excerpt[:forumReplyExcerptRunes], '…')
			}
			excerpts[[2]int{topic, floor}] = sender + "「" + string(excerpt) + "」"
		}
	}
	return excerpts, rows.Err()
}

// forumTopics groups the posts by topic with the topic's stored title and opening post: busiest topics first, posts
// by floor within a topic.
func (s *Service) forumTopics(ctx context.Context, host string, posts []forumPost) ([]*forumTopic, error) {
	byID := map[int]*forumTopic{}
	var ids []int
	for _, post := range posts {
		topic := byID[post.topicID]
		if topic == nil {
			topic = &forumTopic{id: post.topicID, title: forumHeaderTitle(post.message)}
			byID[post.topicID] = topic
			ids = append(ids, post.topicID)
		}
		topic.posts = append(topic.posts, post)
	}
	rows, err := s.store.Pool.Query(ctx, `
		select topic_id, title, slug, opener, opened_at, body from kraken_forum_topics
		where forum_host = $1 and topic_id = any($2)
	`, host, ids)
	if err != nil {
		return nil, fmt.Errorf("read forum topics: %w", err)
	}
	for rows.Next() {
		var id int
		var title, slug, opener string
		var openedAt *time.Time
		var body *string
		if err := rows.Scan(&id, &title, &slug, &opener, &openedAt, &body); err != nil {
			rows.Close()
			return nil, err
		}
		topic := byID[id]
		if strings.TrimSpace(title) != "" {
			topic.title = title
		}
		topic.slug, topic.opener, topic.openedAt, topic.body = slug, opener, openedAt, body
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	topics := make([]*forumTopic, 0, len(byID))
	for _, id := range ids {
		topic := byID[id]
		sort.SliceStable(topic.posts, func(i, j int) bool { return topic.posts[i].postNumber < topic.posts[j].postNumber })
		if topic.title == "" {
			topic.title = "t/" + strconv.Itoa(id)
		}
		topics = append(topics, topic)
	}
	sort.SliceStable(topics, func(i, j int) bool {
		if len(topics[i].posts) != len(topics[j].posts) {
			return len(topics[i].posts) > len(topics[j].posts)
		}
		return topics[i].posts[0].message.MessageTime.Before(topics[j].posts[0].message.MessageTime)
	})
	return topics, nil
}

// forumPostBody drops the 【title · t/id】 line the poller puts above every stored post.
func forumPostBody(message model.Message) string {
	text := strings.TrimSpace(message.SummaryText())
	if first, rest, ok := strings.Cut(text, "\n"); ok && strings.HasPrefix(first, "【") && strings.HasSuffix(first, "】") {
		return strings.TrimSpace(rest)
	}
	return text
}

// forumHeaderTitle reads the topic title back from that line, for topics missing from kraken_forum_topics.
func forumHeaderTitle(message model.Message) string {
	first, _, _ := strings.Cut(strings.TrimSpace(message.SummaryText()), "\n")
	if !strings.HasPrefix(first, "【") || !strings.HasSuffix(first, "】") {
		return ""
	}
	title := strings.TrimSuffix(strings.TrimPrefix(first, "【"), "】")
	title = strings.TrimPrefix(title, "新话题 · ")
	if index := strings.LastIndex(title, " · t/"); index >= 0 {
		title = title[:index]
	}
	return title
}
