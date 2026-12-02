package openai

// Not upstream: copied into tgtldr's openai package by kraken's tldr-app Dockerfile. OpenCode Go refuses any
// request without an x-opencode-session header (400 MissingSessionID) and asks clients to name themselves in
// User-Agent. A Client lives for one summary job, so its chunk and merge calls share one session id, which
// OpenCode uses for routing and prompt caching. Nothing is added for other base URLs.

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"
)

func newOpencodeSession(baseURL string) string {
	if !strings.HasPrefix(strings.TrimSpace(baseURL), "https://opencode.ai/") {
		return ""
	}
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	return "tgtldr-" + hex.EncodeToString(id)
}

func (c *Client) setOpencodeHeaders(req *http.Request) {
	if c.opencodeSession == "" {
		return
	}
	req.Header.Set("x-opencode-session", c.opencodeSession)
	req.Header.Set("User-Agent", "tgtldr")
}
