package api

// Not upstream: copied into tgtldr's api package by kraken's tldr-app Dockerfile (patch 5), and registered with one
// hook in Handler(). POST /api/forum-history-backfills {chatIds, fromDate, toDate} starts one 加载历史消息 task for
// several forum categories (the 群组 batch bar), which reads the forum once for all of them; poll it like any task at
// /api/history-backfills/{id}.

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/fr0der1c/tgtldr/app/internal/httpx"
	"github.com/fr0der1c/tgtldr/app/internal/model"
)

func (r *Router) registerForumRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/forum-history-backfills", r.handleStartForumBackfill)
}

func (r *Router) handleStartForumBackfill(w http.ResponseWriter, req *http.Request) {
	var payload struct {
		ChatIDs  []int64 `json:"chatIds"`
		FromDate string  `json:"fromDate"`
		ToDate   string  `json:"toDate"`
	}
	if err := httpx.DecodeJSON(req, &payload); err != nil {
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(payload.ChatIDs) == 0 {
		httpx.Error(w, http.StatusBadRequest, "没有选中论坛版块。")
		return
	}
	if strings.TrimSpace(payload.FromDate) == "" || strings.TrimSpace(payload.ToDate) == "" {
		httpx.Error(w, http.StatusBadRequest, "请填写回补的开始和结束日期。")
		return
	}
	chats := make([]model.Chat, 0, len(payload.ChatIDs))
	for _, id := range payload.ChatIDs {
		chat, err := r.store.Chats.GetByID(req.Context(), id)
		if err != nil {
			httpx.Error(w, http.StatusNotFound, err.Error())
			return
		}
		if chat.ChatType != "forum" {
			httpx.Error(w, http.StatusBadRequest, fmt.Sprintf("「%s」不是论坛版块。", chat.Title))
			return
		}
		chats = append(chats, chat)
	}
	task, err := r.telegram.StartForumBackfill(chats, payload.FromDate, payload.ToDate)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	httpx.JSON(w, http.StatusAccepted, task)
}
