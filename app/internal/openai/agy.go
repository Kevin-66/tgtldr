package openai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

// Antigravity CLI (agy) as the model provider: a base URL starting with "agy:" (for example agy://) sends each Chat()
// to a local `agy` run in headless mode instead of an HTTP API, on the Google account agy is signed in to. The model is
// an agy slug such as gemini-4-hydrogen-medium (`agy models`); the API key is unused.
//
// agy keeps only about 190 KB of one message, so a longer prompt goes in parts, one turn each, in the same run: every
// part but the last asks for a bare OK, and the last carries the instructions again and asks for the answer. The run
// uses the tool-less "tldr" agent written into its working directory, plus deny rules for every tool, so nothing in a
// chat can make agy run commands, read files or open pages.

const (
	agyAgentName        = "tldr"
	defaultAgyPartBytes = 150_000
	defaultAgySlots     = 2
)

// The agent's own system prompt; the summary instructions come in the first message.
const agyAgentFile = `---
name: tldr
description: Plain text model for tgtldr's summaries. No tools.
tools: []
mainAgent: true
subagent: false
commandExecutionPolicy: "off"
---
You are the text model inside a chat summarization service. You have no tools. Follow the instructions in the
user's messages and answer with the requested text only, without preamble.
`

var agyDenyAll = `{"permissions":{"deny":["command(*)","read_file(*)","write_file(*)","read_url(*)","execute_url(*)","mcp(*)"]}}`

var (
	agySlotsOnce sync.Once
	agySlots     chan struct{}
)

func agyAcquire(ctx context.Context) (func(), error) {
	agySlotsOnce.Do(func() {
		agySlots = make(chan struct{}, envInt("TGTLDR_AGY_CONCURRENCY", defaultAgySlots))
	})
	select {
	case agySlots <- struct{}{}:
		return func() { <-agySlots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func envInt(name string, fallback int) int {
	if value, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name))); err == nil && value > 0 {
		return value
	}
	return fallback
}

func (c *Client) useAgy() bool {
	return isAgyBaseURL(c.baseURL)
}

func isAgyBaseURL(baseURL string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(baseURL)), "agy:")
}

type agyEvent struct {
	Event          string `json:"event"`
	ConversationID string `json:"conversation_id"`
	Init           *struct {
		Agent string `json:"agent"`
	} `json:"init"`
	Result     *agyResult `json:"result"`
	StepUpdate *struct {
		StepType string `json:"step_type"`
		ToolName string `json:"tool_name"`
	} `json:"step_update"`
}

type agyResult struct {
	ConversationID  string  `json:"conversation_id"`
	Status          string  `json:"status"`
	Response        string  `json:"response"`
	Error           string  `json:"error"`
	NumTurns        int     `json:"num_turns"`
	DurationSeconds float64 `json:"duration_seconds"`
	Usage           struct {
		InputTokens     int `json:"input_tokens"`
		OutputTokens    int `json:"output_tokens"`
		ThinkingTokens  int `json:"thinking_tokens"`
		CacheReadTokens int `json:"cache_read_tokens"`
	} `json:"usage"`
}

func (c *Client) chatAgy(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	release, err := agyAcquire(ctx)
	if err != nil {
		return ChatResponse{}, err
	}
	defer release()

	workdir, err := agyWorkdir()
	if err != nil {
		return ChatResponse{}, err
	}
	messages := agyMessages(req.SystemPrompt, req.UserPrompt, envInt("TGTLDR_AGY_PART_BYTES", defaultAgyPartBytes))
	var input bytes.Buffer
	for _, message := range messages {
		line, err := json.Marshal(map[string]any{"event": "user", "message": map[string]string{"content": message}})
		if err != nil {
			return ChatResponse{}, fmt.Errorf("encode agy message: %w", err)
		}
		input.Write(line)
		input.WriteByte('\n')
	}

	timeout := c.httpClient.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	bin := strings.TrimSpace(os.Getenv("TGTLDR_AGY_BIN"))
	if bin == "" {
		bin = "agy"
	}
	args := []string{
		"--agent", agyAgentName,
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--settings", agyDenyAll,
		"--print-timeout", timeout.String(),
	}
	if model := strings.TrimSpace(c.model); model != "" {
		args = append(args, "--model", model)
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = workdir
	cmd.Env = agyEnv()
	cmd.Stdin = &input
	// agy may start helpers; end the whole process group when the call is canceled or times out.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	started := time.Now()
	runErr := cmd.Run()
	run := parseAgyStream(stdout.Bytes())
	results, tools := run.results, run.tools
	defer agyForget(bin, workdir, run.conversationID)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ChatResponse{}, fmt.Errorf("agy run: %w", ctxErr)
	}
	if run.started && run.agent != agyAgentName {
		return ChatResponse{}, &APIError{StatusCode: 400, Message: fmt.Sprintf("agy: ran agent %q, not %q", run.agent, agyAgentName)}
	}
	if len(tools) > 0 {
		// The agent has no tools, so this means agy's setup changed: refuse the answer rather than trust it.
		return ChatResponse{}, &APIError{StatusCode: 400, Message: "agy: the run tried to use tools: " + strings.Join(tools, ", ")}
	}

	if len(results) == 0 {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" && runErr != nil {
			detail = runErr.Error()
		}
		return ChatResponse{}, agyError(detail)
	}
	for _, result := range results {
		if result.Status != "SUCCESS" {
			detail := strings.TrimSpace(result.Error)
			if detail == "" {
				detail = "agy status " + result.Status + " " + strings.TrimSpace(stderr.String())
			}
			return ChatResponse{}, agyError(detail)
		}
	}
	if len(results) < len(messages) {
		return ChatResponse{}, agyError(fmt.Sprintf("agy answered %d of %d parts: %s", len(results), len(messages), strings.TrimSpace(stderr.String())))
	}
	last := results[len(results)-1]
	log.Printf("agy: model=%s parts=%d input_tokens=%d cache_read_tokens=%d output_tokens=%d took=%s",
		c.model, len(messages), last.Usage.InputTokens, last.Usage.CacheReadTokens,
		last.Usage.OutputTokens+last.Usage.ThinkingTokens, time.Since(started).Round(time.Second))
	return ChatResponse{Content: strings.TrimSpace(last.Response), Model: c.model}, nil
}

type agyRun struct {
	started        bool   // an init event came
	agent          string // the agent init names
	conversationID string // from init, so a run killed before its result is deleted too
	results        []agyResult
	tools          []string // tools the run tried to use
}

func parseAgyStream(stdout []byte) agyRun {
	var run agyRun
	scanner := bufio.NewScanner(bytes.NewReader(stdout))
	scanner.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var event agyEvent
		if json.Unmarshal(line, &event) != nil {
			continue
		}
		switch {
		case event.Event == "init":
			run.started = true
			if event.Init != nil {
				run.agent = event.Init.Agent
			}
			if run.conversationID == "" {
				run.conversationID = event.ConversationID
			}
		case event.Event == "result" && event.Result != nil:
			run.results = append(run.results, *event.Result)
			if run.conversationID == "" {
				run.conversationID = event.Result.ConversationID
			}
		case event.Event == "step_update" && event.StepUpdate != nil && event.StepUpdate.StepType == "tool":
			run.tools = append(run.tools, event.StepUpdate.ToolName)
		}
	}
	return run
}

// agyForget deletes the run's saved conversation, which holds the whole prompt, so chats don't pile up in agy's
// history. A failure is only logged.
func agyForget(bin, workdir, conversationID string) {
	if conversationID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "conversations", "clean", "--yes", conversationID)
	cmd.Dir = workdir
	cmd.Env = agyEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		log.Printf("agy: could not delete conversation %s: %v %s", conversationID, err, strings.TrimSpace(string(out)))
	}
}

// agyError maps agy's failures onto APIError so tgtldr's retry rules apply: quota and capacity are worth another try
// later (429), a missing sign-in or an unknown model isn't (401, 400), anything else is treated as a passing fault.
func agyError(detail string) error {
	if detail == "" {
		detail = "agy returned no result"
	}
	lower := strings.ToLower(detail)
	status := 502
	switch {
	case strings.Contains(lower, "authentication") || strings.Contains(lower, "not signed in") ||
		strings.Contains(lower, "sign in") || strings.Contains(lower, "log in"):
		status = 401
	case strings.Contains(lower, "invalid model selection") || strings.Contains(lower, "not recognized as a known model"):
		status = 400
	case strings.Contains(lower, "quota") || strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "resource_exhausted") || strings.Contains(lower, "429") ||
		strings.Contains(lower, "capacity"):
		status = 429
	}
	return &APIError{StatusCode: status, Message: "agy: " + detail, Response: compactErrorResponse(detail)}
}

// agyWorkdir is agy's working directory: empty except for the tool-less agent definition.
func agyWorkdir() (string, error) {
	dir := strings.TrimSpace(os.Getenv("TGTLDR_AGY_WORKDIR"))
	if dir == "" {
		dir = filepath.Join(os.TempDir(), "tgtldr-agy")
	}
	agentDir := filepath.Join(dir, ".agents", "agents")
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		return "", fmt.Errorf("agy workdir: %w", err)
	}
	path := filepath.Join(agentDir, agyAgentName+".md")
	if current, err := os.ReadFile(path); err != nil || string(current) != agyAgentFile {
		if err := os.WriteFile(path, []byte(agyAgentFile), 0o600); err != nil {
			return "", fmt.Errorf("agy agent file: %w", err)
		}
	}
	return dir, nil
}

// agyEnv passes agy only what it needs: none of tgtldr's own secrets (master key, database URL) reach it.
func agyEnv() []string {
	env := []string{"PATH=" + os.Getenv("PATH")}
	for _, name := range []string{"HOME", "TMPDIR", "LANG", "LC_ALL", "TZ", "HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	return env
}

// agyMessages builds the turns of one agy run: the whole prompt in one message when it fits in limit bytes, otherwise
// the instructions first, the input in parts that each fit, and the instructions again with the last part.
func agyMessages(systemPrompt, userPrompt string, limit int) []string {
	systemPrompt = strings.TrimSpace(systemPrompt)
	instructions := ""
	if systemPrompt != "" {
		instructions = "<instructions>\n" + systemPrompt + "\n</instructions>\n\n"
	}
	single := instructions + userPrompt
	if len(single) <= limit {
		return []string{single}
	}

	const (
		firstHead = "This request is too long for one message, so its input arrives in %d parts. Read each part and reply " +
			"with only OK until the last part arrives.\n\n"
		partHead = "<input part=\"%d\" of=\"%d\">\n"
		partTail = "\n</input>\n\nReply with only OK."
		lastTail = "\n</input>\n\nThat was the last part. Now follow the instructions above on the whole input (all %d parts) " +
			"and answer.\n\n"
	)
	// Room for headers and tails, the instructions repeated with the last part, and part numbers.
	overhead := len(firstHead) + len(partHead) + len(lastTail) + 32
	budget := limit - overhead - len(instructions)
	if budget < limit/4 {
		budget = limit / 4
	}
	parts := splitAtLines(userPrompt, budget)
	n := len(parts)
	messages := make([]string, 0, n)
	for i, part := range parts {
		var b strings.Builder
		if i == 0 {
			b.WriteString(instructions)
			fmt.Fprintf(&b, firstHead, n)
		}
		fmt.Fprintf(&b, partHead, i+1, n)
		b.WriteString(part)
		if i < n-1 {
			b.WriteString(partTail)
		} else {
			fmt.Fprintf(&b, lastTail, n)
			b.WriteString(instructions)
		}
		messages = append(messages, b.String())
	}
	return messages
}

// splitAtLines cuts text into pieces of at most limit bytes, at line breaks where it can and never inside a UTF-8
// character.
func splitAtLines(text string, limit int) []string {
	var parts []string
	for len(text) > limit {
		cut := strings.LastIndexByte(text[:limit], '\n') + 1
		if cut < limit/2 {
			cut = limit
			for cut > 0 && !utf8.RuneStart(text[cut]) {
				cut--
			}
		}
		parts = append(parts, text[:cut])
		text = text[cut:]
	}
	return append(parts, text)
}
