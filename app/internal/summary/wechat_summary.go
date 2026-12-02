package summary

// Not upstream (kraken). WeChat groups (chat_type "wechat") are summarised on the owner's Mac by WeChat TLDR, which
// keeps the messages locally and pushes only each group's finished daily summary (api/wechat_routes.go, written in
// the prompt WechatPrompt returns). Their daily summary here is that pushed text: until the Mac has pushed the day,
// the summary stays pending, so the daily digest waits for it, at most TGTLDR_WECHAT_WAIT (30m) past the chat's
// summary time; after that it fails and the digest goes out without it.

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/fr0der1c/tgtldr/app/internal/model"
	"github.com/fr0der1c/tgtldr/app/internal/store"
)

const WechatChatType = "wechat"

// WechatTitlePrefix starts every WeChat group's title; Telegram deliveries show such sources only as 微信群.
const WechatTitlePrefix = "微信 · "

const wechatSummaryContext = "这是一个微信群（不是 Telegram 群）的聊天记录，由用户的 Mac 导出，已排除用户本人的发言。"

// WechatPrompt is the system prompt the Mac summarises each WeChat group with: a daily summary's own.
func WechatPrompt(language model.Language) string {
	return buildFinalPrompt(language, wechatSummaryContext, "")
}

// WechatSummaryContext is the background WeChat chats start with.
func WechatSummaryContext() string { return wechatSummaryContext }

func wechatWait() time.Duration {
	if d, err := time.ParseDuration(strings.TrimSpace(os.Getenv("TGTLDR_WECHAT_WAIT"))); err == nil && d >= 0 {
		return d
	}
	return 30 * time.Minute
}

func (s *Service) runWechatSummary(ctx context.Context, chat model.Chat, date string) (model.Summary, bool, error) {
	if chat.ChatType != WechatChatType {
		return model.Summary{}, false, nil
	}
	settings, err := s.store.Settings.Get(ctx)
	if err != nil {
		return model.Summary{}, true, err
	}
	now := s.clock.Now()
	result := model.Summary{ChatID: chat.ID, SummaryDate: date, Status: model.SummaryStatusSucceeded, GeneratedAt: now}

	var content, modelName string
	var count int
	err = s.store.Pool.QueryRow(ctx, `
		select content, message_count, model from kraken_wechat_summaries where chat_id = $1 and summary_date = $2::date
	`, chat.ID, date).Scan(&content, &count, &modelName)
	switch {
	case err == nil:
		result.Content, result.SourceMessageCount = content, count
		result.Model, result.RequestedModel, result.ReturnedModel = modelName, modelName, modelName
		if count > 0 {
			result.ChunkCount = 1
		}
		return result, true, nil
	case !store.IsNotFound(err):
		return model.Summary{}, true, fmt.Errorf("read pushed WeChat summary of chat %d: %w", chat.ID, err)
	}

	var pushed bool
	if err := s.store.Pool.QueryRow(ctx,
		`select exists (select 1 from kraken_wechat_days where summary_date = $1::date)`, date,
	).Scan(&pushed); err != nil {
		return model.Summary{}, true, fmt.Errorf("read pushed WeChat days: %w", err)
	}
	if pushed {
		// The Mac pushed the day without this group: nobody else wrote in it.
		result.Content = emptySummaryContent(settings.Language)
		return result, true, nil
	}

	deadline, err := wechatDeadline(chat, date, settings.DefaultTimezone)
	if err != nil {
		return model.Summary{}, true, err
	}
	if now.Before(deadline) {
		result.Status = model.SummaryStatusPending // asked again next minute; the daily digest waits meanwhile
		return result, true, nil
	}
	result.Status = model.SummaryStatusFailed
	result.ErrorMessage = fmt.Sprintf("Mac 上的 WeChat TLDR 到 %s 仍未推送 %s 的微信群摘要（Mac 关机或睡眠？）。推送后重新生成当天的每日总览即可补上。",
		deadline.Format("15:04"), date)
	return result, true, nil
}

// wechatDeadline is the chat's summary time on the day after date, plus TGTLDR_WECHAT_WAIT.
func wechatDeadline(chat model.Chat, date, timezone string) (time.Time, error) {
	location, err := loadLocation(timezone)
	if err != nil {
		return time.Time{}, err
	}
	day, err := time.ParseInLocation("2006-01-02", date, location)
	if err != nil {
		return time.Time{}, err
	}
	at, err := time.ParseInLocation("15:04", chat.SummaryTimeLocal, location)
	if err != nil {
		at = time.Date(0, 1, 1, 9, 0, 0, 0, location)
	}
	next := day.AddDate(0, 0, 1)
	return time.Date(next.Year(), next.Month(), next.Day(), at.Hour(), at.Minute(), 0, 0, location).Add(wechatWait()), nil
}
