package openai

// Not upstream: copied into tgtldr's openai package by kraken's tldr-app Dockerfile, next to opencode_session.go.
// OpenCode Go serves Gemini models only in Google's own API format (its /chat/completions answers "Model does not
// support this protocol"), so for a gemini-* model on a Go base URL, Chat() sends Google's generateContent /
// streamGenerateContent requests to Go's Google endpoint instead and turns the reply back into a ChatResponse.
// Errors come back as APIError, so tgtldr's retry and context-shrinking logic keeps working. Everything else
// (other models, other providers) still goes through /chat/completions.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const (
	opencodeGoGoogleBaseURL = "https://opencode.ai/inference/go/google/v1beta"
	// Gemini counts thinking tokens against maxOutputTokens, so a tiny cap (the connection test asks for 16)
	// leaves nothing for the answer. Smaller caps are raised to this; summaries normally send no cap at all.
	minGeminiOutputTokens = 1024
)

type geminiPart struct {
	Text    string `json:"text"`
	Thought bool   `json:"thought,omitempty"`
}

type geminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

type geminiGenerationConfig struct {
	Temperature     *float64 `json:"temperature,omitempty"`
	MaxOutputTokens int      `json:"maxOutputTokens,omitempty"`
}

type geminiRequest struct {
	SystemInstruction *geminiContent         `json:"systemInstruction,omitempty"`
	Contents          []geminiContent        `json:"contents"`
	GenerationConfig  geminiGenerationConfig `json:"generationConfig"`
}

type geminiError struct {
	Code    int    `json:"code"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

type geminiResponse struct {
	Candidates []struct {
		Content      geminiContent `json:"content"`
		FinishReason string        `json:"finishReason"`
	} `json:"candidates"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	ModelVersion string       `json:"modelVersion"`
	Error        *geminiError `json:"error"`
}

func (c *Client) useOpencodeGemini() bool {
	if c.opencodeSession == "" {
		return false
	}
	base := strings.ToLower(c.baseURL)
	onGo := strings.Contains(base, "/zen/go/") || strings.HasSuffix(base, "/zen/go") || strings.Contains(base, "/inference/go/")
	return onGo && strings.HasPrefix(strings.ToLower(strings.TrimSpace(c.model)), "gemini-")
}

func (c *Client) chatOpencodeGemini(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	payload := geminiRequest{
		Contents: []geminiContent{{Role: "user", Parts: []geminiPart{{Text: req.UserPrompt}}}},
	}
	if strings.TrimSpace(req.SystemPrompt) != "" {
		payload.SystemInstruction = &geminiContent{Parts: []geminiPart{{Text: req.SystemPrompt}}}
	}
	if req.Temperature > 0 {
		temperature := req.Temperature
		payload.GenerationConfig.Temperature = &temperature
	}
	if req.MaxOutput > 0 {
		payload.GenerationConfig.MaxOutputTokens = max(req.MaxOutput, minGeminiOutputTokens)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("marshal gemini request: %w", err)
	}

	endpoint := opencodeGoGoogleBaseURL + "/models/" + url.PathEscape(strings.TrimSpace(c.model))
	if c.stream {
		endpoint += ":streamGenerateContent?alt=sse"
	} else {
		endpoint += ":generateContent"
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return ChatResponse{}, fmt.Errorf("build gemini request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	c.setOpencodeHeaders(httpReq)
	if c.stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("request gemini content: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		respBody, err := io.ReadAll(resp.Body)
		if err != nil {
			return ChatResponse{}, fmt.Errorf("read gemini content: %w", err)
		}
		return ChatResponse{}, decodeGeminiError(resp.StatusCode, respBody)
	}
	if c.stream {
		return c.readGeminiStream(resp.Body)
	}

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("read gemini content: %w", err)
	}
	var decoded geminiResponse
	if err := json.Unmarshal(respBody, &decoded); err != nil {
		return ChatResponse{}, fmt.Errorf("decode gemini content: %w", err)
	}
	var content strings.Builder
	model := c.model
	finish, err := collectGemini(decoded, &content, &model)
	if err != nil {
		return ChatResponse{}, err
	}
	return finishGemini(content.String(), model, finish)
}

// readGeminiStream reads Google's server-sent events. Unlike OpenAI there is no [DONE] line: the stream simply
// ends after the chunk that carries a finishReason, so ending without one means it was cut off.
func (c *Client) readGeminiStream(body io.Reader) (ChatResponse, error) {
	reader := bufio.NewReader(body)
	var content strings.Builder
	model := c.model
	finish := ""

	for {
		line, readErr := reader.ReadString('\n')
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "data:") {
			var decoded geminiResponse
			data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if err := json.Unmarshal([]byte(data), &decoded); err != nil {
				return ChatResponse{}, fmt.Errorf("decode gemini stream: %w", err)
			}
			chunkFinish, err := collectGemini(decoded, &content, &model)
			if err != nil {
				return ChatResponse{}, err
			}
			if chunkFinish != "" {
				finish = chunkFinish
			}
		}
		if readErr == nil {
			continue
		}
		if readErr != io.EOF {
			return ChatResponse{}, fmt.Errorf("read gemini stream: %w", readErr)
		}
		if finish == "" {
			return ChatResponse{}, fmt.Errorf("gemini stream ended before finish")
		}
		return finishGemini(content.String(), model, finish)
	}
}

// collectGemini appends the answer text of one response or stream chunk, skipping thought parts, and returns its
// finishReason.
func collectGemini(decoded geminiResponse, content *strings.Builder, model *string) (string, error) {
	if decoded.Error != nil {
		raw, _ := json.Marshal(map[string]any{"error": decoded.Error})
		return "", decodeGeminiError(decoded.Error.Code, raw)
	}
	if decoded.ModelVersion != "" {
		*model = decoded.ModelVersion
	}
	if len(decoded.Candidates) == 0 {
		if decoded.PromptFeedback != nil && decoded.PromptFeedback.BlockReason != "" {
			return "", &APIError{Code: "blocked", Message: "Gemini blocked the prompt: " + decoded.PromptFeedback.BlockReason}
		}
		return "", nil
	}
	candidate := decoded.Candidates[0]
	for _, part := range candidate.Content.Parts {
		if !part.Thought {
			content.WriteString(part.Text)
		}
	}
	return candidate.FinishReason, nil
}

// finishGemini turns a stop without text (safety, recitation and the like) into a non-retryable error; an empty
// answer after STOP or MAX_TOKENS is left to Chat()'s usual empty-response handling.
func finishGemini(content, model, finish string) (ChatResponse, error) {
	if strings.TrimSpace(content) == "" && finish != "" && finish != "STOP" && finish != "MAX_TOKENS" {
		return ChatResponse{}, &APIError{Code: "blocked", Message: "Gemini returned no text (finish reason " + finish + ")"}
	}
	return ChatResponse{Content: content, Model: model}, nil
}

// decodeGeminiError reads Google's {"error":{"code","status","message"}} shape. Google reports an over-long prompt
// as "The input token count (N) exceeds the maximum…", which upstream's IsContextLimitError doesn't recognise, so
// it is tagged context_length_exceeded to let tgtldr shrink the input.
func decodeGeminiError(statusCode int, body []byte) *APIError {
	var payload struct {
		Error geminiError `json:"error"`
	}
	_ = json.Unmarshal(body, &payload)
	apiErr := &APIError{
		StatusCode: statusCode,
		Code:       payload.Error.Status,
		Message:    payload.Error.Message,
		Response:   compactErrorResponse(string(body)),
	}
	message := strings.ToLower(apiErr.Message)
	if strings.Contains(message, "token count") && strings.Contains(message, "exceeds") {
		apiErr.Code = "context_length_exceeded"
	}
	return apiErr
}
