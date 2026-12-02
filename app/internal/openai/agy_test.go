package openai

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestAgyMessagesFitInOne(t *testing.T) {
	messages := agyMessages("Summarize.", "line one\nline two\n", 1000)
	if len(messages) != 1 {
		t.Fatalf("got %d messages, want 1", len(messages))
	}
	if !strings.HasPrefix(messages[0], "<instructions>\nSummarize.\n</instructions>\n\n") || !strings.HasSuffix(messages[0], "line two\n") {
		t.Fatalf("unexpected message: %q", messages[0])
	}
}

func TestAgyMessagesSplitLongInput(t *testing.T) {
	var b strings.Builder
	for i := 0; b.Len() < 40_000; i++ {
		b.WriteString("用户: 今天群里讨论信用卡积分和航班升级。\n")
	}
	input := b.String()
	const limit = 8_000
	messages := agyMessages("请总结。", input, limit)
	if len(messages) < 5 {
		t.Fatalf("got %d messages, want at least 5", len(messages))
	}
	var rebuilt strings.Builder
	for i, message := range messages {
		if len(message) > limit {
			t.Fatalf("message %d is %d bytes, over %d", i, len(message), limit)
		}
		if !utf8.ValidString(message) {
			t.Fatalf("message %d is not valid UTF-8", i)
		}
		start := strings.Index(message, "\">\n") + 3
		end := strings.Index(message, "\n</input>")
		rebuilt.WriteString(message[start:end])
	}
	if rebuilt.String() != input {
		t.Fatal("the parts don't add up to the input")
	}
	if !strings.Contains(messages[0], "请总结。") || !strings.Contains(messages[len(messages)-1], "请总结。") {
		t.Fatal("the instructions must come with the first and the last part")
	}
	for _, message := range messages[:len(messages)-1] {
		if !strings.HasSuffix(message, "Reply with only OK.") {
			t.Fatalf("a middle part must ask for OK: %q", message[len(message)-40:])
		}
	}
}

func TestSplitAtLinesWithoutLineBreaks(t *testing.T) {
	text := strings.Repeat("长", 1000) // 3000 bytes, no line breaks
	parts := splitAtLines(text, 100)
	if strings.Join(parts, "") != text {
		t.Fatal("the parts don't add up to the text")
	}
	for _, part := range parts {
		if len(part) > 100 || !utf8.ValidString(part) {
			t.Fatalf("bad part: %d bytes, valid %v", len(part), utf8.ValidString(part))
		}
	}
}

func TestAgyErrorStatus(t *testing.T) {
	cases := map[string]int{
		"authentication required":                           401,
		"authentication failed or timed out":                401, // agy in headless mode before anyone signed in
		"invalid model selection (--model \"x\")":           400,
		"RESOURCE_EXHAUSTED: weekly quota reached":          429,
		"stream closed unexpectedly":                        502,
		"":                                                  502,
		"model gemini-x is not recognized as a known model": 400,
	}
	for detail, want := range cases {
		var apiErr *APIError
		if !errors.As(agyError(detail), &apiErr) || apiErr.StatusCode != want {
			t.Errorf("%q: got %v, want status %d", detail, apiErr, want)
		}
	}
	if IsRetryableError(agyError("authentication required")) {
		t.Error("a missing sign-in must not be retried")
	}
	if !IsRetryableError(agyError("quota exceeded")) {
		t.Error("an exhausted quota should be retried later")
	}
}

// A stand-in for agy: answers OK to every message but the last, and on the last one reports the number of messages,
// its arguments, and whether tgtldr's secrets reached its environment.
const fakeAgy = `#!/bin/sh
if [ "$1" = conversations ]; then echo "$@" >> calls.log; exit 0; fi
n=0
while IFS= read -r line; do n=$((n+1)); done
echo '{"event":"init","conversation_id":"conv-1","init":{"agent":"tldr"}}'
i=1
while [ $i -lt $n ]; do
  echo '{"event":"result","result":{"conversation_id":"conv-1","status":"SUCCESS","response":"OK","num_turns":'$i'}}'
  i=$((i+1))
done
secret=absent
[ -n "$TGTLDR_MASTER_KEY" ] && secret=present
args=$(echo "$@" | tr '"' "'")
echo '{"event":"result","result":{"conversation_id":"conv-1","status":"SUCCESS","response":"messages='$n' secret='$secret' args='"$args"'","num_turns":'$n',"usage":{"input_tokens":10}}}'
`

func newFakeAgyClient(t *testing.T, script string) *Client {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TGTLDR_AGY_BIN", bin)
	t.Setenv("TGTLDR_AGY_WORKDIR", filepath.Join(dir, "work"))
	t.Setenv("TGTLDR_AGY_PART_BYTES", "2000")
	t.Setenv("TGTLDR_MASTER_KEY", "do-not-leak")
	return New(Config{BaseURL: "agy://", APIKey: "unused", Model: "gemini-test", Timeout: time.Minute})
}

func TestChatAgyRunsInParts(t *testing.T) {
	client := newFakeAgyClient(t, fakeAgy)
	response, err := client.Chat(context.Background(), ChatRequest{
		SystemPrompt: "Summarize.",
		UserPrompt:   strings.Repeat("a line of chat\n", 500), // 7500 bytes → 4 or more parts at 2000
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(response.Content, "messages=") || strings.Contains(response.Content, "messages=1 ") {
		t.Fatalf("expected several messages: %q", response.Content)
	}
	if !strings.Contains(response.Content, "secret=absent") {
		t.Fatalf("tgtldr's environment reached agy: %q", response.Content)
	}
	for _, want := range []string{"--agent tldr", "--input-format stream-json", "--output-format stream-json", "--model gemini-test", "deny"} {
		if !strings.Contains(response.Content, want) {
			t.Errorf("agy arguments lack %q: %q", want, response.Content)
		}
	}
	if response.Model != "gemini-test" {
		t.Errorf("model %q", response.Model)
	}
	calls, err := os.ReadFile(filepath.Join(os.Getenv("TGTLDR_AGY_WORKDIR"), "calls.log")) // agy runs in its workdir
	if err != nil || strings.TrimSpace(string(calls)) != "conversations clean --yes conv-1" {
		t.Fatalf("the run's conversation wasn't deleted: %q %v", calls, err)
	}
	agent, err := os.ReadFile(filepath.Join(os.Getenv("TGTLDR_AGY_WORKDIR"), ".agents", "agents", "tldr.md"))
	if err != nil || !strings.Contains(string(agent), "tools: []") {
		t.Fatalf("agent file missing or wrong: %v", err)
	}
}

func TestChatAgyError(t *testing.T) {
	client := newFakeAgyClient(t, `#!/bin/sh
cat >/dev/null
echo '{"event":"result","result":{"status":"ERROR","response":"","error":"authentication required"}}'
exit 1
`)
	_, err := client.Chat(context.Background(), ChatRequest{UserPrompt: "hi"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 401 {
		t.Fatalf("got %v, want a 401 APIError", err)
	}
}

func TestChatAgyNoOutput(t *testing.T) {
	client := newFakeAgyClient(t, "#!/bin/sh\ncat >/dev/null\necho 'boom' >&2\nexit 3\n")
	_, err := client.Chat(context.Background(), ChatRequest{UserPrompt: "hi"})
	if err == nil || !strings.Contains(err.Error(), "boom") || !IsRetryableError(err) {
		t.Fatalf("got %v, want a retryable error naming agy's stderr", err)
	}
}

func TestChatAgyTimeout(t *testing.T) {
	client := newFakeAgyClient(t, "#!/bin/sh\nsleep 30\n")
	client.httpClient.Timeout = 300 * time.Millisecond
	started := time.Now()
	_, err := client.Chat(context.Background(), ChatRequest{UserPrompt: "hi"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want a deadline error", err)
	}
	if time.Since(started) > 10*time.Second {
		t.Fatal("the run wasn't stopped at the timeout")
	}
}

// With TGTLDR_AGY_LIVE=1 and a signed-in agy on PATH, one real call that has to read every part.
func TestChatAgyLive(t *testing.T) {
	if os.Getenv("TGTLDR_AGY_LIVE") != "1" {
		t.Skip("set TGTLDR_AGY_LIVE=1 to call the real agy")
	}
	model := os.Getenv("TGTLDR_AGY_LIVE_MODEL")
	if model == "" {
		model = "gemini-4-hydrogen-medium"
	}
	t.Setenv("TGTLDR_AGY_WORKDIR", t.TempDir())
	t.Setenv("TGTLDR_AGY_PART_BYTES", "60000")
	var b strings.Builder
	for i := 0; b.Len() < 200_000; i++ {
		b.WriteString("用户: 今天群里讨论信用卡积分、航班升级和酒店优惠。\n")
		if i == 100 {
			b.WriteString("用户: 第一个暗号是石榴汁。\n")
		}
	}
	b.WriteString("用户: 第二个暗号是酸梅汤。\n") // in the last part
	client := New(Config{BaseURL: "agy://", APIKey: "unused", Model: model, Timeout: 5 * time.Minute})
	response, err := client.Chat(context.Background(), ChatRequest{
		SystemPrompt: "你会读到一段群聊记录。列出记录里提到的全部暗号，按出现顺序，用逗号分隔，只输出暗号。",
		UserPrompt:   b.String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(response.Content, "石榴汁") || !strings.Contains(response.Content, "酸梅汤") {
		t.Fatalf("missed a part: %q", response.Content)
	}
	t.Logf("answer: %s", response.Content)
}

func TestChatAgyRefusesToolUse(t *testing.T) {
	client := newFakeAgyClient(t, `#!/bin/sh
cat >/dev/null
echo '{"event":"step_update","step_update":{"step_type":"tool","tool_name":"run_command","state":"DONE"}}'
echo '{"event":"result","result":{"conversation_id":"c","status":"SUCCESS","response":"done"}}'
`)
	_, err := client.Chat(context.Background(), ChatRequest{UserPrompt: "hi"})
	if err == nil || !strings.Contains(err.Error(), "run_command") || IsRetryableError(err) {
		t.Fatalf("got %v, want a non-retryable error naming the tool", err)
	}
}

func TestChatAgyWrongAgent(t *testing.T) {
	client := newFakeAgyClient(t, `#!/bin/sh
cat >/dev/null
echo '{"event":"init","conversation_id":"c","init":{"agent":"default"}}'
echo '{"event":"result","result":{"conversation_id":"c","status":"SUCCESS","response":"done"}}'
`)
	_, err := client.Chat(context.Background(), ChatRequest{UserPrompt: "hi"})
	if err == nil || !strings.Contains(err.Error(), "default") || IsRetryableError(err) {
		t.Fatalf("got %v, want a non-retryable error naming the agent", err)
	}
}

func TestChatAgyForgetsKilledRun(t *testing.T) {
	client := newFakeAgyClient(t, `#!/bin/sh
if [ "$1" = conversations ]; then echo "$@" >> calls.log; exit 0; fi
echo '{"event":"init","conversation_id":"conv-9","init":{"agent":"tldr"}}'
sleep 30
`)
	client.httpClient.Timeout = 500 * time.Millisecond
	if _, err := client.Chat(context.Background(), ChatRequest{UserPrompt: "hi"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want a deadline error", err)
	}
	calls, err := os.ReadFile(filepath.Join(os.Getenv("TGTLDR_AGY_WORKDIR"), "calls.log"))
	if err != nil || strings.TrimSpace(string(calls)) != "conversations clean --yes conv-9" {
		t.Fatalf("the killed run's conversation wasn't deleted: %q %v", calls, err)
	}
}
