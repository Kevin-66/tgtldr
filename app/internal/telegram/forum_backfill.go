package telegram

// Not upstream: copied into tgtldr's telegram package by kraken's tldr-app Dockerfile (patch 5), reached through one
// hook in StartHistoryBackfill and from api/forum_routes.go. 加载历史消息 on a forum category (no Telegram account)
// reads the forum's post stream back to the start of the range instead (forum.Backfill), reporting through the same
// task as a Telegram backfill: while it runs, the toast shows how far back it has read. StartForumBackfill does the
// same for a batch of forum categories in one pass, for the 群组 batch bar.

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/fr0der1c/tgtldr/app/internal/forum"
	"github.com/fr0der1c/tgtldr/app/internal/model"
)

func (s *Service) runForumOrHistoryBackfill(taskID string, chat model.Chat, fromDate, toDate string, start, endExclusive time.Time) {
	if chat.ChatType != "forum" {
		s.runHistoryBackfill(taskID, chat, fromDate, toDate, start, endExclusive)
		return
	}
	s.runForumBackfill(taskID, []model.Chat{chat}, fromDate, toDate, start, endExclusive)
}

// StartForumBackfill starts one task that loads [fromDate, toDate] for all the given forum categories.
func (s *Service) StartForumBackfill(chats []model.Chat, fromDate, toDate string) (model.HistoryBackfillTask, error) {
	if len(chats) == 0 {
		return model.HistoryBackfillTask{}, fmt.Errorf("没有选中论坛版块")
	}
	settings, err := s.store.Settings.Get(context.Background())
	if err != nil {
		return model.HistoryBackfillTask{}, err
	}
	timezone := strings.TrimSpace(settings.DefaultTimezone)
	if timezone == "" {
		timezone = time.Local.String()
	}
	start, endExclusive, err := parseHistoryRange(fromDate, toDate, timezone)
	if err != nil {
		return model.HistoryBackfillTask{}, err
	}

	title := chats[0].Title
	if len(chats) > 1 {
		forumName, _, _ := strings.Cut(title, " · ")
		title = fmt.Sprintf("%s · %d 个版块", forumName, len(chats))
	}
	task := model.HistoryBackfillTask{
		ID:        strconv.FormatInt(s.clock.Now().UnixNano(), 36),
		ChatID:    chats[0].ID,
		ChatTitle: title,
		FromDate:  fromDate,
		ToDate:    toDate,
		Status:    model.HistoryBackfillStatusPending,
		CreatedAt: s.clock.Now(),
		UpdatedAt: s.clock.Now(),
	}
	s.saveHistoryTask(task)
	go s.runForumBackfill(task.ID, chats, fromDate, toDate, start, endExclusive)
	return task, nil
}

func (s *Service) runForumBackfill(taskID string, chats []model.Chat, fromDate, toDate string, start, endExclusive time.Time) {
	location := time.Local
	if settings, err := s.store.Settings.Get(s.root); err == nil && strings.TrimSpace(settings.DefaultTimezone) != "" {
		if loaded, err := time.LoadLocation(settings.DefaultTimezone); err == nil {
			location = loaded
		}
	}
	s.updateHistoryTask(taskID, func(task *model.HistoryBackfillTask) {
		task.Status = model.HistoryBackfillStatusRunning
		task.ErrorMessage = "正在从最新的帖子往回翻论坛…"
		task.UpdatedAt = s.clock.Now()
	})
	count, err := forum.Backfill(s.root, s.store, chats, start, endExclusive, func(reached time.Time, found int) {
		s.updateHistoryTask(taskID, func(task *model.HistoryBackfillTask) {
			task.ImportedCount = found
			task.ErrorMessage = fmt.Sprintf("正在往回翻论坛（读过的部分走缓存，其余每秒一页）：已到 %s，找到 %d 帖。",
				reached.In(location).Format("01-02 15:04"), found)
			task.UpdatedAt = s.clock.Now()
		})
	})
	if err != nil {
		s.failHistoryTask(taskID, err)
		return
	}
	now := s.clock.Now()
	s.updateHistoryTask(taskID, func(task *model.HistoryBackfillTask) {
		task.Status = model.HistoryBackfillStatusSucceeded
		task.ImportedCount = count
		task.ErrorMessage = ""
		task.UpdatedAt = now
		task.CompletedAt = &now
	})
	if hook := s.historyBackfillCompletionHook(); hook != nil {
		for _, chat := range chats {
			go hook(chat, fromDate, toDate)
		}
	}
}
