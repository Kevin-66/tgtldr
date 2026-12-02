package api

// Not upstream: copied into tgtldr's api package by kraken's tldr-app Dockerfile (patch 7), and registered with one
// hook in Handler(). GET/PUT /api/kraken-settings reads and saves kraken's own switches (kraken_settings), shown by
// kraken's tldr-web build in 系统配置 → 摘要引擎. Today: attachPreviousDaySummary (default on; summary/previous_day.go)
// and digestStyle, "full" (default) or "concise" (patch 12; dailydigest/kraken_prompt.go). A PUT saves only the
// switches it names.

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/fr0der1c/tgtldr/app/internal/dailydigest"
	"github.com/fr0der1c/tgtldr/app/internal/httpx"
	"github.com/fr0der1c/tgtldr/app/internal/summary"
)

type krakenSettings struct {
	AttachPreviousDaySummary bool   `json:"attachPreviousDaySummary"`
	DigestStyle              string `json:"digestStyle"`
}

type krakenSettingsUpdate struct {
	AttachPreviousDaySummary *bool   `json:"attachPreviousDaySummary"`
	DigestStyle              *string `json:"digestStyle"`
}

func (r *Router) registerKrakenSettings(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/kraken-settings", r.handleKrakenSettings)
	mux.HandleFunc("PUT /api/kraken-settings", r.handleKrakenSettings)
}

func (r *Router) handleKrakenSettings(w http.ResponseWriter, req *http.Request) {
	if req.Method == http.MethodPut {
		var payload krakenSettingsUpdate
		if err := httpx.DecodeJSON(req, &payload); err != nil {
			httpx.Error(w, http.StatusBadRequest, err.Error())
			return
		}
		if payload.DigestStyle != nil && *payload.DigestStyle != dailydigest.DigestStyleFull &&
			*payload.DigestStyle != dailydigest.DigestStyleConcise {
			httpx.Error(w, http.StatusBadRequest, `digestStyle must be "full" or "concise"`)
			return
		}
		if payload.AttachPreviousDaySummary != nil {
			if err := r.saveKrakenSetting(req.Context(), "attachPreviousDaySummary", *payload.AttachPreviousDaySummary); err != nil {
				httpx.Error(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
		if payload.DigestStyle != nil {
			if err := r.saveKrakenSetting(req.Context(), "digestStyle", *payload.DigestStyle); err != nil {
				httpx.Error(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
	}
	httpx.JSON(w, http.StatusOK, krakenSettings{
		AttachPreviousDaySummary: summary.AttachPreviousDaySummary(req.Context(), r.store),
		DigestStyle:              dailydigest.DigestStyle(req.Context(), r.store),
	})
}

func (r *Router) saveKrakenSetting(ctx context.Context, key string, value any) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = r.store.Pool.Exec(ctx, `
		insert into kraken_settings (key, value) values ($1, $2::jsonb)
		on conflict (key) do update set value = excluded.value, updated_at = now()
	`, key, string(encoded))
	return err
}
