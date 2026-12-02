package bot

// Not upstream, and not part of the image: kraken's tests for bot_rich.go (patch 10), cutting a message into rich
// messages and sending them. They run against a local server, never Telegram. To run them, mount this file into the
// builder stage (see RUNBOOK, tldr → Telegram delivery):
//   go test ./internal/bot -run KrakenRich -count=1

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
)

const richTestTitle = "每日总览 · 2026-11-18"

// richTestDigest is a digest shaped like the real ones: a lead section, 各领域要点 with nothing under it, and sections
// of about 7,800 bytes of HTML each, with links.
func richTestDigest(sections int) string {
	var out strings.Builder
	out.WriteString("**" + richTestTitle + "**\n\n## 今日重点\n\n")
	for i := 1; i <= 4; i++ {
		fmt.Fprintf(&out, "- **重点 %d**：%s [原帖](https://www.uscardforum.com/t/%d)\n", i, strings.Repeat("今日重点内容", 60), 500000+i)
	}
	out.WriteString("\n---\n\n## 各领域要点\n\n")
	for s := 1; s <= sections; s++ {
		fmt.Fprintf(&out, "### 主题%02d\n\n", s)
		for i := 1; i <= 5; i++ {
			fmt.Fprintf(&out, "- **主题%02d 第 %d 条**：%s [原帖](https://www.uscardforum.com/t/%d)\n", s, i, strings.Repeat("各领域要点", 90), 540000+s*10+i)
		}
		out.WriteString("\n")
	}
	return strings.TrimSpace(out.String())
}

var richTestSummary = regexp.MustCompile(`<summary>([^<]*)</summary>`)

func TestKrakenRichShortMessageIsOnePart(t *testing.T) {
	markdown := "**" + richTestTitle + "**\n\n## 今日重点\n\n- **一件事**：内容\n\n---\n\n## 各领域要点\n\n### 旅行\n\n- **航司**：内容"
	parts := richMessages(markdown)
	if len(parts) != 1 {
		t.Fatalf("got %d parts, want 1", len(parts))
	}
	want := "<h1>" + richTestTitle + "</h1><h2>今日重点</h2><ul><li><b>一件事</b>：内容</li></ul>" +
		"<h2>各领域要点</h2><details><summary>旅行</summary><ul><li><b>航司</b>：内容</li></ul></details>"
	if parts[0].html != want {
		t.Fatalf("html:\n%s\nwant:\n%s", parts[0].html, want)
	}
	if parts[0].rest != markdown {
		t.Fatalf("rest of part 1 should be the whole message")
	}
}

func TestKrakenRichNoLeadIsOnePiece(t *testing.T) {
	markdown := "**标题**\n\n## 别的标题\n\n正文"
	parts := richMessages(markdown)
	if len(parts) != 1 || parts[0].html != "<h1>标题</h1><h2>别的标题</h2><p>正文</p>" {
		t.Fatalf("got %+v", parts)
	}
	tooBig := "**标题**\n\n" + strings.Repeat("没有分节的长文。", 1500)
	if parts := richMessages(tooBig); parts != nil {
		t.Fatalf("a message without sections over the limit should not be cut, got %d parts", len(parts))
	}
}

func TestKrakenRichCutsBetweenSections(t *testing.T) {
	markdown := richTestDigest(10)
	parts := richMessages(markdown)
	if len(parts) < 3 {
		t.Fatalf("got %d parts, want at least 3", len(parts))
	}
	var summaries []string
	for index, part := range parts {
		if len(part.html) > richMessageHTMLLimit {
			t.Errorf("part %d is %d bytes of HTML", index+1, len(part.html))
		}
		if blocks := len(richBlockPattern.FindAllString(part.html, -1)); blocks > richMessageBlockLimit {
			t.Errorf("part %d has %d blocks", index+1, blocks)
		}
		heading := fmt.Sprintf("<h1>%s · %d/%d</h1>", richTestTitle, index+1, len(parts))
		if !strings.HasPrefix(part.html, heading) {
			t.Errorf("part %d starts %q, want %q", index+1, part.html[:min(len(part.html), 80)], heading)
		}
		if strings.Contains(part.html, "<h2>今日重点</h2>") != (index == 0) {
			t.Errorf("part %d: the lead section belongs in part 1 only", index+1)
		}
		if strings.HasSuffix(part.html, "<h2>各领域要点</h2>") {
			t.Errorf("part %d ends on a heading with nothing under it", index+1)
		}
		for _, match := range richTestSummary.FindAllStringSubmatch(part.html, -1) {
			summaries = append(summaries, match[1])
		}
	}
	if !strings.Contains(parts[0].html, "<h2>各领域要点</h2><details><summary>主题01</summary>") {
		t.Errorf("各领域要点 should be followed by its first section")
	}
	if len(summaries) != 10 {
		t.Fatalf("sections across parts: %v", summaries)
	}
	for index, summary := range summaries {
		if want := fmt.Sprintf("主题%02d", index+1); summary != want {
			t.Fatalf("section %d is %s, want %s (all: %v)", index+1, summary, want, summaries)
		}
	}
	// Everything a part leaves out, in rest, is its own sections and those after it.
	if parts[0].rest != markdown {
		t.Errorf("rest of part 1 should be the whole message")
	}
	for index := 1; index < len(parts); index++ {
		rest := parts[index].rest
		if want := fmt.Sprintf("**%s · %d/%d**\n\n### ", richTestTitle, index+1, len(parts)); !strings.HasPrefix(rest, want) {
			t.Errorf("rest of part %d starts %q", index+1, rest[:min(len(rest), 60)])
		}
		first := richTestSummary.FindStringSubmatch(parts[index].html)[1]
		if !strings.Contains(rest, "### "+first+"\n") || !strings.Contains(rest, "### 主题10\n") {
			t.Errorf("rest of part %d misses its own sections or later ones", index+1)
		}
		if strings.Contains(rest, "### 主题01\n") || strings.Contains(rest, "今日重点") {
			t.Errorf("rest of part %d repeats part 1", index+1)
		}
	}
}

func TestKrakenRichSectionTooBig(t *testing.T) {
	markdown := "**" + richTestTitle + "**\n\n## 今日重点\n\n- 内容\n\n## 各领域要点\n\n### 太长\n\n" + strings.Repeat("- "+strings.Repeat("很长的一条", 200)+"\n", 12)
	if parts := richMessages(markdown); parts != nil {
		t.Fatalf("a section over the limit by itself should send the message classic, got %d parts", len(parts))
	}
}

// richTestServer answers sendRichMessage with the text it got (as Telegram's echo would), or with what reply says, and
// sendMessage with ok. It records the method of every request.
type richTestServer struct {
	mu      sync.Mutex
	methods []string
	reply   func(n int, body string) (int, string)
}

func (s *richTestServer) start(t *testing.T) *Service {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var payload struct {
			RichMessage struct {
				HTML string `json:"html"`
			} `json:"rich_message"`
		}
		_ = json.NewDecoder(req.Body).Decode(&payload)
		method := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
		s.mu.Lock()
		s.methods = append(s.methods, method)
		n := len(s.methods)
		s.mu.Unlock()
		if method != "sendRichMessage" {
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
			return
		}
		status, answer := http.StatusOK, richTestEcho(payload.RichMessage.HTML)
		if s.reply != nil {
			if replyStatus, replyAnswer := s.reply(n, payload.RichMessage.HTML); replyStatus != 0 {
				status, answer = replyStatus, replyAnswer
			}
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(server.Close)
	return newService(server.URL)
}

func richTestEcho(body string) string {
	text := html.UnescapeString(htmlTagPattern.ReplaceAllString(body, ""))
	echo, _ := json.Marshal(map[string]any{"ok": true, "result": map[string]any{"message_id": 1, "rich_message": map[string]any{
		"blocks": []any{map[string]any{"type": "paragraph", "text": []any{"", map[string]any{"type": "bold", "text": text}}}},
	}}})
	return string(echo)
}

func (s *richTestServer) count(method string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, m := range s.methods {
		if m == method {
			n++
		}
	}
	return n
}

func richTestLog(t *testing.T) *bytes.Buffer {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &buf
}

func TestKrakenRichSendsEveryPart(t *testing.T) {
	logged := richTestLog(t)
	server := &richTestServer{}
	markdown := richTestDigest(10)
	if rest := server.start(t).sendRich(context.Background(), "token", "1", markdown); rest != "" {
		t.Fatalf("rest = %q, want everything sent", rest[:min(len(rest), 80)])
	}
	if got, want := server.count("sendRichMessage"), len(richMessages(markdown)); got != want {
		t.Fatalf("%d rich messages sent, want %d", got, want)
	}
	if logged.Len() > 0 {
		t.Fatalf("logged %q", logged.String())
	}
}

func TestKrakenRichRefusedLaterPart(t *testing.T) {
	logged := richTestLog(t)
	server := &richTestServer{reply: func(n int, _ string) (int, string) {
		if n == 2 {
			return http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: test"}`
		}
		return 0, ""
	}}
	markdown := richTestDigest(10)
	rest := server.start(t).sendRich(context.Background(), "token", "1", markdown)
	if want := richMessages(markdown)[1].rest; rest != want {
		t.Fatalf("rest after a refused part 2 should be part 2 and later, got %q", rest[:min(len(rest), 80)])
	}
	if server.count("sendRichMessage") != 2 {
		t.Fatalf("sent %v, want to stop at the refused part", server.methods)
	}
	if !strings.Contains(logged.String(), "telegram refused rich message 2 of") {
		t.Fatalf("logged %q", logged.String())
	}
}

func TestKrakenRichRefusedFirstPart(t *testing.T) {
	richTestLog(t)
	server := &richTestServer{reply: func(int, string) (int, string) {
		return http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: test"}`
	}}
	markdown := richTestDigest(10)
	if rest := server.start(t).sendRich(context.Background(), "token", "1", markdown); rest != markdown {
		t.Fatalf("a refused first part should send the whole message classic")
	}
}

func TestKrakenRichLogsLostText(t *testing.T) {
	logged := richTestLog(t)
	server := &richTestServer{reply: func(_ int, body string) (int, string) {
		return http.StatusOK, richTestEcho(body[:len(body)/2])
	}}
	markdown := richTestDigest(10)
	if rest := server.start(t).sendRich(context.Background(), "token", "1", markdown); rest != "" {
		t.Fatalf("a part Telegram cut was still sent; rest should be empty")
	}
	if !strings.Contains(logged.String(), "telegram kept only") {
		t.Fatalf("logged %q", logged.String())
	}
}

func TestKrakenRichAnswerLength(t *testing.T) {
	answer := `{"ok":true,"result":{"rich_message":{"blocks":[
		{"type":"heading","text":"标题","size":1},
		{"type":"list","items":[{"label":"•","blocks":[{"type":"paragraph","text":[{"type":"bold","text":"粗体"},"正文",{"type":"url","text":"原帖","url":"https://example.com/abc"}]}]}]},
		{"type":"table","cells":[[{"text":"表头","is_header":true,"align":"center"}],[{"text":"格子","align":"left"}]]},
		{"type":"details","summary":"折叠","blocks":[{"type":"paragraph","text":"里面"}]}]}}}`
	got, ok := richAnswerLength([]byte(answer))
	if want := len([]rune("标题粗体正文原帖表头格子折叠里面")); !ok || got != want {
		t.Fatalf("got %d %v, want %d", got, ok, want)
	}
	if _, ok := richAnswerLength([]byte(`{"ok":true,"result":{"message_id":1}}`)); ok {
		t.Fatalf("an answer without rich_message should not be counted")
	}
}

// Through patch 10's hook in SendLongMessage: what sendRich couldn't send goes out as classic messages.
func TestKrakenRichSendLongMessage(t *testing.T) {
	richTestLog(t)
	markdown := richTestDigest(10)

	all := &richTestServer{}
	if err := all.start(t).SendLongMessage(context.Background(), "token", "1", markdown); err != nil {
		t.Fatal(err)
	}
	if all.count("sendMessage") != 0 || all.count("sendRichMessage") != len(richMessages(markdown)) {
		t.Fatalf("all rich: sent %v", all.methods)
	}

	refused := &richTestServer{reply: func(n int, _ string) (int, string) {
		if n == 2 {
			return http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: test"}`
		}
		return 0, ""
	}}
	if err := refused.start(t).SendLongMessage(context.Background(), "token", "1", markdown); err != nil {
		t.Fatal(err)
	}
	if refused.count("sendRichMessage") != 2 || refused.count("sendMessage") == 0 {
		t.Fatalf("part 2 refused: sent %v", refused.methods)
	}
}
