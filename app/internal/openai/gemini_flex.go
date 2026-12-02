package openai

// Not upstream: copied into tgtldr's openai package by kraken's tldr-app Dockerfile (patch 13). Google's Gemini API
// has a Flex tier: half price, slower (Google's target is 1 to 15 minutes) and best effort. A Flex request waits in
// Google's queue, or is refused when Google is short of capacity (503); Google never moves one to the standard tier
// itself.
//
// With TGTLDR_GEMINI_FLEX=true, calls that allow it (FlexAllowed: daily summaries and the daily digest; not 测试连接
// and not Catch Ups, where someone is waiting) and go to Google's own API ask for service_tier "flex". What happens
// when a Flex request fails depends on why:
//   - no capacity (503), a rate limit (429) or a passing fault (network, timeout, 408, 5xx): the request is tried
//     again on Flex until TGTLDR_GEMINI_FLEX_RETRY (default 2m) has passed since the call began, then once on the
//     standard tier. Tries start a minute apart, the standard one too: Google counts a failed request against the
//     per-minute quota, which both tiers share.
//   - Google says Flex isn't available for the request (a 4xx naming Flex or the service tier): standard at once.
//   - any other client error (400, 403, a prompt that is too long): the error goes back as it is. The standard tier
//     would fail the same way, and Google asks clients not to repeat such requests.
// One Flex try waits up to TGTLDR_GEMINI_FLEX_TIMEOUT (default 15m) for its answer. Google's OpenAI-format answers
// don't say which tier served them, so the outcome of every call is logged ("gemini flex: ...").

import (
	"context"
	"errors"
	"log"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const geminiFlexTier = "flex"

// Variables, not constants, so the tests can point them at a local server and wait milliseconds.
var (
	geminiFlexHost   = "generativelanguage.googleapis.com"
	geminiFlexEvery  = time.Minute      // from the start of one try to the start of the next
	geminiFlexSpread = 10 * time.Second // plus up to this much: all of a day's summaries start together
)

// What a failed Flex request means for the next step.
type geminiFlexNext int

const (
	geminiFlexAgain    geminiFlexNext = iota // try Flex again while the retry window lasts, then the standard tier
	geminiFlexStandard                       // Flex isn't available for this request: the standard tier at once
	geminiFlexGiveUp                         // the standard tier would fail the same way: hand the error back
)

type geminiFlexKey struct{}

// FlexAllowed marks the model calls made with ctx as ones that may wait for the Flex tier.
func FlexAllowed(ctx context.Context) context.Context {
	return context.WithValue(ctx, geminiFlexKey{}, true)
}

func (c *Client) useGeminiFlex(ctx context.Context) bool {
	if os.Getenv("TGTLDR_GEMINI_FLEX") != "true" {
		return false
	}
	if allowed, _ := ctx.Value(geminiFlexKey{}).(bool); !allowed {
		return false
	}
	parsed, err := url.Parse(c.baseURL)
	return err == nil && strings.EqualFold(parsed.Host, geminiFlexHost)
}

func geminiFlexDuration(name string, fallback time.Duration) time.Duration {
	value, err := time.ParseDuration(strings.TrimSpace(os.Getenv(name)))
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}

// chatPlain is upstream's choice between the two request modes, with whatever tier the client carries.
func (c *Client) chatPlain(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	if c.stream {
		return c.chatStream(ctx, req)
	}
	return c.chatNonStream(ctx, req)
}

func (c *Client) chatGeminiFlex(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	// A copy of the client that asks for Flex and waits longer; c itself stays on the standard tier.
	flex := *c
	flex.serviceTier = geminiFlexTier
	flex.httpClient = &http.Client{Timeout: geminiFlexDuration("TGTLDR_GEMINI_FLEX_TIMEOUT", 15*time.Minute)}
	retryFor := geminiFlexDuration("TGTLDR_GEMINI_FLEX_RETRY", 2*time.Minute)

	started := time.Now()
	for attempt := 1; ; attempt++ {
		tryStarted := time.Now()
		response, err := flex.chatPlain(ctx, req)
		if err == nil {
			log.Printf("gemini flex: %s answered on Flex in %s (attempt %d)", c.model, geminiFlexSince(started), attempt)
			return response, nil
		}
		if ctx.Err() != nil {
			return ChatResponse{}, err
		}
		next := geminiFlexVerdict(err)
		if next == geminiFlexGiveUp {
			return ChatResponse{}, err
		}
		if next == geminiFlexStandard {
			log.Printf("gemini flex: %s can't use Flex (%s); using the standard tier", c.model, geminiFlexReason(err))
			break
		}
		// The next try, on Flex or on the standard tier, starts a minute after this one started.
		pause := max(0, geminiFlexEvery-time.Since(tryStarted)) + time.Duration(rand.Int63n(int64(geminiFlexSpread)+1))
		flexIsOver := time.Since(started)+pause > retryFor
		select {
		case <-ctx.Done():
			return ChatResponse{}, ctx.Err()
		case <-time.After(pause):
		}
		if flexIsOver {
			log.Printf("gemini flex: %s got no Flex answer in %s (%d tries, last: %s); using the standard tier",
				c.model, geminiFlexSince(started), attempt, geminiFlexReason(err))
			break
		}
	}
	return c.chatPlain(ctx, req)
}

// geminiFlexVerdict sorts a Flex failure: no capacity, a rate limit or a passing fault (try Flex again), Flex not
// on offer for this request (standard tier), or a client error the standard tier would repeat (give up).
func geminiFlexVerdict(err error) geminiFlexNext {
	if IsContextLimitError(err) {
		return geminiFlexGiveUp
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode == 0 {
		return geminiFlexAgain // a network fault, a timeout or a broken stream
	}
	if status := apiErr.StatusCode; status == http.StatusTooManyRequests || status == http.StatusRequestTimeout || status >= 500 {
		return geminiFlexAgain
	}
	said := strings.ToLower(apiErr.Message + " " + apiErr.Response)
	if strings.Contains(said, "flex") || strings.Contains(said, "service tier") || strings.Contains(said, "service_tier") {
		return geminiFlexStandard
	}
	return geminiFlexGiveUp
}

func geminiFlexSince(started time.Time) time.Duration {
	return time.Since(started).Round(100 * time.Millisecond)
}

func geminiFlexReason(err error) string {
	reason := []rune(strings.Join(strings.Fields(err.Error()), " "))
	if len(reason) > 200 {
		return string(reason[:200]) + "…"
	}
	return string(reason)
}
