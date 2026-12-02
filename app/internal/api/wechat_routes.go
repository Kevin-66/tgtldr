package api

// Not upstream (kraken). WeChat TLDR on the owner's Mac summarises WeChat groups itself and pushes the results here,
// so they join the daily digest without their messages leaving the Mac (summary/wechat_summary.go):
//   GET  /api/wechat/prompt     → {"language", "systemPrompt"}: the prompt to summarise each group with
//   POST /api/wechat/summaries  {"date": "YYYY-MM-DD", "groups": [{"conversationId", "name", "content",
//                                "messageCount", "model"}]} → stores them, creates missing 微信 chats (AI 总结 on,
//                                Bot delivery), and marks the day pushed: groups left out had no messages that day.
// The Mac reaches them through SSH and tldr-web's container, never through the Internet.

import (
	"context"
	"fmt"
	"hash/fnv"
	"net/http"
	"strings"
	"time"

	"github.com/fr0der1c/tgtldr/app/internal/httpx"
	"github.com/fr0der1c/tgtldr/app/internal/model"
	"github.com/fr0der1c/tgtldr/app/internal/store"
	"github.com/fr0der1c/tgtldr/app/internal/summary"
)

// WeChat chats need a unique telegram_chat_id; this range is far from Telegram's ids and the forums' (9e18).
const wechatChatIDBase int64 = 8_000_000_000_000_000_000

type wechatGroupPush struct {
	ConversationID string `json:"conversationId"`
	Name           string `json:"name"`
	Content        string `json:"content"`
	MessageCount   int    `json:"messageCount"`
	Model          string `json:"model"`
}

func (r *Router) registerWechatRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/wechat/prompt", r.handleWechatPrompt)
	mux.HandleFunc("POST /api/wechat/summaries", r.handleWechatSummaries)
}

func (r *Router) handleWechatPrompt(w http.ResponseWriter, req *http.Request) {
	settings, err := r.store.Settings.Get(req.Context())
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"language":     settings.Language,
		"systemPrompt": summary.WechatPrompt(settings.Language),
	})
}

func (r *Router) handleWechatSummaries(w http.ResponseWriter, req *http.Request) {
	var payload struct {
		Date   string            `json:"date"`
		Groups []wechatGroupPush `json:"groups"`
	}
	if err := httpx.DecodeJSON(req, &payload); err != nil {
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := time.Parse("2006-01-02", payload.Date); err != nil {
		httpx.Error(w, http.StatusBadRequest, "date must be YYYY-MM-DD")
		return
	}
	for _, g := range payload.Groups {
		if strings.TrimSpace(g.ConversationID) == "" || strings.TrimSpace(g.Name) == "" || g.MessageCount < 0 {
			httpx.Error(w, http.StatusBadRequest, "every group needs a conversationId and a name")
			return
		}
	}
	ctx := req.Context()
	settings, err := r.store.Settings.Get(ctx)
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	mode := model.ResolveBotSummaryDeliveryMode(settings, payload.Date)
	created := 0
	for _, g := range payload.Groups {
		chat, isNew, err := r.ensureWechatChat(ctx, g)
		if err != nil {
			httpx.Error(w, http.StatusInternalServerError, err.Error())
			return
		}
		if isNew {
			created++
		}
		content := strings.TrimSpace(g.Content)
		if _, err := r.store.Pool.Exec(ctx, `
			insert into kraken_wechat_summaries (chat_id, summary_date, content, message_count, model, pushed_at)
			values ($1, $2::date, $3, $4, $5, now())
			on conflict (chat_id, summary_date) do update
			set content = excluded.content, message_count = excluded.message_count, model = excluded.model, pushed_at = now()
		`, chat.ID, payload.Date, content, g.MessageCount, g.Model); err != nil {
			httpx.Error(w, http.StatusInternalServerError, fmt.Sprintf("store WeChat summary: %v", err))
			return
		}
		// Show it at once; the scheduler's own run reads the same row (summary/wechat_summary.go).
		if err := r.store.Summaries.UpsertPending(ctx, chat.ID, payload.Date, mode); err != nil {
			httpx.Error(w, http.StatusInternalServerError, err.Error())
			return
		}
		result := model.Summary{
			ChatID: chat.ID, SummaryDate: payload.Date, Status: model.SummaryStatusSucceeded, Content: content,
			SourceMessageCount: g.MessageCount, Model: g.Model, RequestedModel: g.Model, ReturnedModel: g.Model,
			GeneratedAt: time.Now(),
		}
		if g.MessageCount > 0 {
			result.ChunkCount = 1
		}
		if err := r.store.Summaries.SaveResult(ctx, result); err != nil {
			httpx.Error(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if _, err := r.store.Pool.Exec(ctx, `
		insert into kraken_wechat_days (summary_date, pushed_at) values ($1::date, now())
		on conflict (summary_date) do update set pushed_at = now()
	`, payload.Date); err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	_, digestErr := r.store.DailyDigests.GetByDate(ctx, payload.Date)
	httpx.JSON(w, http.StatusOK, map[string]any{
		"date": payload.Date, "groups": len(payload.Groups), "createdChats": created,
		"digestAlreadyMade": digestErr == nil, // then rerun it to include these
	})
}

func (r *Router) ensureWechatChat(ctx context.Context, g wechatGroupPush) (model.Chat, bool, error) {
	h := fnv.New64a()
	_, _ = h.Write([]byte(g.ConversationID))
	telegramID := wechatChatIDBase + int64(h.Sum64()%100_000_000_000_000_000)
	title := summary.WechatTitlePrefix + strings.TrimSpace(g.Name)

	existing, err := r.store.Chats.GetByTelegramID(ctx, telegramID)
	if err != nil && !store.IsNotFound(err) {
		return model.Chat{}, false, err
	}
	isNew := err != nil
	if !isNew && existing.Title == title && existing.ChatType == summary.WechatChatType {
		return existing, false, nil
	}
	saved, err := r.store.Chats.EnsureExists(ctx, model.Chat{
		TelegramChatID: telegramID, Title: title, Username: g.ConversationID, ChatType: summary.WechatChatType,
	})
	if err != nil {
		return model.Chat{}, false, fmt.Errorf("create WeChat chat %q: %w", g.Name, err)
	}
	if isNew {
		saved.SummaryEnabled = true
		saved.DeliveryMode = model.DeliveryModeBot
		saved.SummaryContext = summary.WechatSummaryContext()
		if saved, err = r.store.Chats.Save(ctx, saved); err != nil {
			return model.Chat{}, false, err
		}
	}
	if _, err := r.store.Pool.Exec(ctx, `
		insert into kraken_wechat_groups (chat_id, conversation_id) values ($1, $2)
		on conflict (chat_id) do nothing
	`, saved.ID, g.ConversationID); err != nil {
		return model.Chat{}, false, fmt.Errorf("record WeChat group %q: %w", g.Name, err)
	}
	return saved, isNew, nil
}
