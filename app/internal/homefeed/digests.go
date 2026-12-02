package homefeed

// Not upstream: copied into tgtldr as app/internal/homefeed/digests.go by kraken's tldr-app Dockerfile
// (patch 14), and started from cmd/server/main.go beside rssfeed.Run. Exports succeeded daily digests
// (plus their included source chat metadata) atomically to TGTLDR_HOME_DIR/digests.json so the home page
// can read them via a read-only bind mount without sharing a Docker network with tldr-app or tldr-postgres.

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/fr0der1c/tgtldr/app/internal/store"
)

type digestSource struct {
	SummaryID          int64  `json:"summaryId"`
	ChatID             int64  `json:"chatId"`
	ChatTitle          string `json:"chatTitle"`
	SourceMessageCount int    `json:"sourceMessageCount"`
	Included           bool   `json:"included"`
}

type digestExport struct {
	ID                 int64          `json:"id"`
	SummaryDate        string         `json:"summaryDate"`
	Content            string         `json:"content"`
	Model              string         `json:"model"`
	ParticipantCount   int            `json:"participantCount"`
	SourceSummaryCount int            `json:"sourceSummaryCount"`
	GeneratedAt        *time.Time     `json:"generatedAt,omitempty"`
	CompletedAt        *time.Time     `json:"completedAt,omitempty"`
	UpdatedAt          time.Time      `json:"updatedAt"`
	Sources            []digestSource `json:"sources"`
}

type exportPayload struct {
	ExportedAt time.Time      `json:"exportedAt"`
	Digests    []digestExport `json:"digests"`
}

// Run writes digests.json to TGTLDR_HOME_DIR until ctx ends. It returns nil when TGTLDR_HOME_DIR is unset.
func Run(ctx context.Context, st *store.Store) error {
	dir := strings.TrimSpace(os.Getenv("TGTLDR_HOME_DIR"))
	if dir == "" {
		return nil
	}
	poll := envDuration("TGTLDR_HOME_POLL", time.Minute)
	outPath := filepath.Join(dir, "digests.json")

	var lastErr string
	var lastState string

	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}

		nextState, err := syncOnce(ctx, st, outPath, lastState)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil && err.Error() != lastErr {
			log.Printf("home digests: %v; retrying every %s", err, poll)
		} else if err == nil && lastErr != "" {
			log.Printf("home digests: working again")
		}
		lastErr = ""
		if err != nil {
			lastErr = err.Error()
		} else {
			lastState = nextState
		}
		timer.Reset(poll)
	}
}

func syncOnce(ctx context.Context, st *store.Store, outPath, lastState string) (string, error) {
	var count int
	var maxUpdated time.Time
	if err := st.Pool.QueryRow(ctx, `
		select count(*), coalesce(max(updated_at), 'epoch'::timestamptz)
		from daily_digests
		where status = 'succeeded'
	`).Scan(&count, &maxUpdated); err != nil {
		return "", err
	}
	state := strconv.Itoa(count) + "/" + maxUpdated.UTC().Format(time.RFC3339Nano)
	if state == lastState {
		if _, err := os.Stat(outPath); err == nil {
			return state, nil
		}
	}

	rows, err := st.Pool.Query(ctx, `
		select id, summary_date::text, content, model, participant_count,
		       source_summary_count, generated_at, completed_at, updated_at
		from daily_digests
		where status = 'succeeded'
		order by summary_date desc, id desc
	`)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	var digests []digestExport
	var ids []int64
	byID := map[int64]int{}
	for rows.Next() {
		var d digestExport
		if err := rows.Scan(
			&d.ID, &d.SummaryDate, &d.Content, &d.Model,
			&d.ParticipantCount, &d.SourceSummaryCount,
			&d.GeneratedAt, &d.CompletedAt, &d.UpdatedAt,
		); err != nil {
			return "", err
		}
		d.Sources = []digestSource{}
		byID[d.ID] = len(digests)
		digests = append(digests, d)
		ids = append(ids, d.ID)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}

	if len(ids) > 0 {
		sRows, err := st.Pool.Query(ctx, `
			select daily_digest_id, summary_id, chat_id, chat_title, source_message_count, included
			from daily_digest_sources
			where daily_digest_id = any($1)
			order by daily_digest_id, chat_title, chat_id
		`, ids)
		if err != nil {
			return "", err
		}
		defer sRows.Close()
		for sRows.Next() {
			var did int64
			var src digestSource
			if err := sRows.Scan(&did, &src.SummaryID, &src.ChatID, &src.ChatTitle, &src.SourceMessageCount, &src.Included); err != nil {
				return "", err
			}
			if idx, ok := byID[did]; ok {
				digests[idx].Sources = append(digests[idx].Sources, src)
			}
		}
		if err := sRows.Err(); err != nil {
			return "", err
		}
	}

	if digests == nil {
		digests = []digestExport{}
	}
	doc, err := json.Marshal(exportPayload{
		ExportedAt: time.Now().UTC(),
		Digests:    digests,
	})
	if err != nil {
		return "", err
	}
	doc = append(doc, '\n')
	if err := writeIfChanged(outPath, doc); err != nil {
		return "", err
	}
	return state, nil
}

func writeIfChanged(path string, data []byte) error {
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) {
		return nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func envDuration(name string, fallback time.Duration) time.Duration {
	value, err := time.ParseDuration(strings.TrimSpace(os.Getenv(name)))
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}
