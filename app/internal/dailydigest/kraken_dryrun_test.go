package dailydigest

// Not upstream, and not part of the image: a dry run of a daily digest on kraken. It reads digest
// KRAKEN_DIGEST_DRYRUN's stored sources and history from the live database, calls the model with the prompts this
// build has, and prints the Telegram text. Nothing is saved and nothing is sent. With KRAKEN_DIGEST_PROFILE set to the
// name of a saved provider profile (provider-profiles.json, patch 4), that profile's base URL, model and key are used
// for this run only, as 应用 would, without saving them. The digest style is the saved switch (每日总览篇幅) unless
// KRAKEN_DIGEST_STYLE says full or concise. Without KRAKEN_DIGEST_DRYRUN it skips, so upstream's own
// `go test ./...` is unaffected. How to run it: RUNBOOK.md, "tldr: forums", daily digest.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/fr0der1c/tgtldr/app/internal/config"
	"github.com/fr0der1c/tgtldr/app/internal/store"
)

func TestKrakenDigestDryRun(t *testing.T) {
	raw := os.Getenv("KRAKEN_DIGEST_DRYRUN")
	if raw == "" {
		t.Skip("set KRAKEN_DIGEST_DRYRUN to a daily digest id")
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		t.Fatalf("KRAKEN_DIGEST_DRYRUN: %v", err)
	}
	ctx := context.Background()
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	item, err := st.DailyDigests.GetForGeneration(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	settings, err := st.Settings.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if name := os.Getenv("KRAKEN_DIGEST_PROFILE"); name != "" {
		data, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Clean(cfg.MediaDir)), "provider-profiles.json"))
		if err != nil {
			t.Fatal(err)
		}
		var profiles []struct {
			Name, BaseURL, Model, EncryptedAPIKey string
		}
		if err := json.Unmarshal(data, &profiles); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, profile := range profiles {
			if profile.Name != name {
				continue
			}
			key, err := st.Cipher.DecryptString(profile.EncryptedAPIKey)
			if err != nil {
				t.Fatal(err)
			}
			settings.OpenAIBaseURL, settings.OpenAIModel, settings.OpenAIAPIKey = profile.BaseURL, profile.Model, key
			found = true
		}
		if !found {
			t.Fatalf("no provider profile named %q", name)
		}
	}
	history, err := st.DailyDigests.ListHistory(ctx, item.SummaryDate, historyDays)
	if err != nil {
		t.Fatal(err)
	}
	ctx = withDigestStyle(ctx, st)
	if style := os.Getenv("KRAKEN_DIGEST_STYLE"); style != "" {
		ctx = context.WithValue(ctx, digestStyleKey{}, style)
	}
	started := time.Now()
	result := generate(ctx, settings, item, history, cfg.OpenAITimeout, started)
	fmt.Fprintf(os.Stderr, "style=%s status=%s mode=%s model=%s input_tokens=%d chunks=%d chars=%d took=%s %s\n",
		digestStyleOf(ctx), result.Status, result.ExecutionMode, result.Model, result.EstimatedInputTokens, result.ChunkCount,
		len([]rune(result.Content)), time.Since(started).Round(time.Second), result.ErrorMessage)
	fmt.Println(result.Content)
}
