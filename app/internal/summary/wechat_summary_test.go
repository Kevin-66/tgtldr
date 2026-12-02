package summary

import (
	"strings"
	"testing"

	"github.com/fr0der1c/tgtldr/app/internal/model"
)

func TestWechatDeadline(t *testing.T) {
	t.Setenv("TGTLDR_WECHAT_WAIT", "")
	got, err := wechatDeadline(model.Chat{SummaryTimeLocal: "09:00"}, "2026-12-02", "America/Toronto")
	if err != nil {
		t.Fatal(err)
	}
	if want := "2026-12-03 09:30 EST"; got.Format("2006-01-02 15:04 MST") != want {
		t.Fatalf("got %s, want %s", got.Format("2006-01-02 15:04 MST"), want)
	}
	t.Setenv("TGTLDR_WECHAT_WAIT", "1h")
	got, _ = wechatDeadline(model.Chat{SummaryTimeLocal: "08:15"}, "2026-12-02", "America/Toronto")
	if got.Format("15:04") != "09:15" {
		t.Fatalf("got %s", got.Format("15:04"))
	}
}

func TestWechatPromptIsADailySummaryPrompt(t *testing.T) {
	prompt := WechatPrompt(model.LanguageZhCN)
	for _, want := range []string{"今日主要结论", "微信群"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
}
