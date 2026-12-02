package summary

// Not upstream: copied into tgtldr's summary package by kraken's tldr-app Dockerfile (patch 7), used by two hooks in
// daily_generation.go, one in BuildContextPreview and by forum_summary.go. Like wxtldr's "Attach yesterday's summary as
// context": while the attachPreviousDaySummary switch is on (kraken_settings, default on; 系统配置 → 摘要引擎), a chat's
// daily summary is generated with the chat's own summary of the day before in front of its transcript, marked as
// background only, so the model can follow ongoing topics and say what changed instead of repeating them. Only a
// succeeded, non-empty summary of exactly the day before counts; without one nothing is added. When a day is too
// big for one request, it goes in front of the stage summaries at the final merge instead.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/fr0der1c/tgtldr/app/internal/model"
	"github.com/fr0der1c/tgtldr/app/internal/store"
)

// AttachPreviousDaySummary reports the switch; a missing or unreadable setting means on.
func AttachPreviousDaySummary(ctx context.Context, st *store.Store) bool {
	var on bool
	err := st.Pool.QueryRow(ctx, `select value::boolean from kraken_settings where key = 'attachPreviousDaySummary'`).Scan(&on)
	return err != nil || on
}

// previousDayBlock returns the text to put in front of the chat's transcript for date, or "".
func (s *Service) previousDayBlock(ctx context.Context, chat model.Chat, date string, language model.Language) string {
	if s.store == nil || s.store.Pool == nil || !AttachPreviousDaySummary(ctx, s.store) {
		return ""
	}
	day, err := time.Parse("2006-01-02", date)
	if err != nil {
		return ""
	}
	previous := day.AddDate(0, 0, -1).Format("2006-01-02")
	item, err := s.store.Summaries.GetByChatAndDate(ctx, chat.ID, previous)
	if err != nil || item.Status != model.SummaryStatusSucceeded {
		return ""
	}
	content := strings.TrimSpace(item.Content)
	if content == "" || content == emptySummaryContent(model.LanguageZhCN) || content == emptySummaryContent(model.LanguageEN) {
		return ""
	}
	if language == model.LanguageEN {
		whose, what := "this group's", "messages"
		if chat.ChatType == "forum" {
			whose, what = "this category's", "posts"
		}
		return fmt.Sprintf("--- %s summary of the day before (%s), for background only ---\n%s\n"+
			"--- End of the previous day's summary ---\n"+
			"Summarise only the new %s below. Use the previous day's summary just to follow ongoing topics and people: "+
			"don't repeat it, except to point out what has moved on or changed since then.\n\n",
			whose, previous, content, what)
	}
	whose, what := "本群", "聊天记录"
	if chat.ChatType == "forum" {
		whose, what = "本版块", "帖子"
	}
	return fmt.Sprintf("--- 前一天（%s）%s的摘要，仅作背景参考 ---\n%s\n--- 前一天摘要结束 ---\n"+
		"请只总结下方的新%s。前一天的摘要只用来理解延续的话题和人物：不要重复其中的内容，除非新%s带来了进展或变化，"+
		"这时可以点明与前一天相比有何不同。\n\n",
		previous, whose, content, what, what)
}
