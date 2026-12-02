package api

// Not upstream: copied into tgtldr's api package by kraken's tldr-app Dockerfile, and registered with one hook in
// Handler(). Saved provider profiles (name, base URL, model, API key) for the provider dropdown that kraken's
// tldr-web patch adds to Settings → 摘要引擎. Applying a profile swaps only the base URL, model and key in the
// saved settings. Profiles live in provider-profiles.json next to the media folder (the data volume), with keys
// encrypted by the same master key as the database's secrets; keys never leave the server.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fr0der1c/tgtldr/app/internal/httpx"
	"github.com/fr0der1c/tgtldr/app/internal/model"
	"github.com/fr0der1c/tgtldr/app/internal/store"
)

const maxProviderProfileName = 60

type providerSettingsStore interface {
	Get(ctx context.Context) (model.AppSettings, error)
	Save(ctx context.Context, settings model.AppSettings) (model.AppSettings, error)
}

type providerProfile struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	BaseURL         string    `json:"baseUrl"`
	Model           string    `json:"model"`
	EncryptedAPIKey string    `json:"encryptedApiKey"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

type providerProfileView struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	BaseURL    string    `json:"baseUrl"`
	Model      string    `json:"model"`
	APIKeyHint string    `json:"apiKeyHint"`
	Active     bool      `json:"active"`
	UpdatedAt  time.Time `json:"updatedAt"`
}

type providerProfiles struct {
	mu        sync.Mutex
	path      string
	settings  providerSettingsStore
	cipher    store.Cipher
	localized func(ctx context.Context, zh string, en string) string
}

func (r *Router) registerProviderProfiles(mux *http.ServeMux) {
	p := &providerProfiles{
		path:      filepath.Join(filepath.Dir(filepath.Clean(r.mediaDir)), "provider-profiles.json"),
		localized: r.localized,
	}
	// Upstream's route-registration tests build a bare Router{}; register the routes without a store there.
	if r.store != nil {
		p.settings = r.store.Settings
		p.cipher = r.store.Cipher
	}
	mux.HandleFunc("GET /api/provider-profiles", p.handleList)
	mux.HandleFunc("POST /api/provider-profiles", p.handleSaveCurrent)
	mux.HandleFunc("POST /api/provider-profiles/{id}/apply", p.handleApply)
	mux.HandleFunc("DELETE /api/provider-profiles/{id}", p.handleDelete)
}

func (p *providerProfiles) handleList(w http.ResponseWriter, req *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	profiles, err := p.load()
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	current, err := p.settings.Get(req.Context())
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"profiles": p.views(profiles, current)})
}

// handleSaveCurrent stores the currently saved base URL, model and key under a name; an existing profile with
// the same name (ignoring case) is overwritten.
func (p *providerProfiles) handleSaveCurrent(w http.ResponseWriter, req *http.Request) {
	var payload struct {
		Name string `json:"name"`
	}
	if err := httpx.DecodeJSON(req, &payload); err != nil {
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	name := strings.TrimSpace(payload.Name)
	if name == "" || len([]rune(name)) > maxProviderProfileName {
		httpx.Error(w, http.StatusBadRequest, p.localized(req.Context(), "配置名称不能为空，且不超过 60 个字符。", "Profile name must be 1 to 60 characters."))
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	current, err := p.settings.Get(req.Context())
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	if strings.TrimSpace(current.OpenAIAPIKey) == "" || strings.TrimSpace(current.OpenAIModel) == "" {
		httpx.Error(w, http.StatusBadRequest, p.localized(req.Context(), "请先保存 Base URL、Model 和 API Key。", "Save a base URL, model and API key first."))
		return
	}
	encrypted, err := p.cipher.EncryptString(current.OpenAIAPIKey)
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	profiles, err := p.load()
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	saved := providerProfile{
		Name:            name,
		BaseURL:         strings.TrimSpace(current.OpenAIBaseURL),
		Model:           strings.TrimSpace(current.OpenAIModel),
		EncryptedAPIKey: encrypted,
		UpdatedAt:       time.Now().UTC(),
	}
	replaced := false
	for i := range profiles {
		if strings.EqualFold(profiles[i].Name, name) {
			saved.ID = profiles[i].ID
			profiles[i] = saved
			replaced = true
			break
		}
	}
	if !replaced {
		saved.ID = newProviderProfileID()
		profiles = append(profiles, saved)
	}
	if err := p.write(profiles); err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"profiles": p.views(profiles, current)})
}

func (p *providerProfiles) handleApply(w http.ResponseWriter, req *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	profiles, err := p.load()
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	index := findProviderProfile(profiles, req.PathValue("id"))
	if index < 0 {
		httpx.Error(w, http.StatusNotFound, p.localized(req.Context(), "找不到这个服务商配置。", "Provider profile not found."))
		return
	}
	profile := profiles[index]
	key, err := p.cipher.DecryptString(profile.EncryptedAPIKey)
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	current, err := p.settings.Get(req.Context())
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	current.OpenAIBaseURL = profile.BaseURL
	current.OpenAIModel = profile.Model
	current.OpenAIAPIKey = key
	saved, err := p.settings.Save(req.Context(), current)
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"profiles": p.views(profiles, saved),
		"settings": saved.Sanitized(),
	})
}

func (p *providerProfiles) handleDelete(w http.ResponseWriter, req *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	profiles, err := p.load()
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	index := findProviderProfile(profiles, req.PathValue("id"))
	if index < 0 {
		httpx.Error(w, http.StatusNotFound, p.localized(req.Context(), "找不到这个服务商配置。", "Provider profile not found."))
		return
	}
	profiles = append(profiles[:index], profiles[index+1:]...)
	if err := p.write(profiles); err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	current, err := p.settings.Get(req.Context())
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"profiles": p.views(profiles, current)})
}

// views never includes keys, only upstream's masked form; active means the saved settings use this exact base URL, model
// and key.
func (p *providerProfiles) views(profiles []providerProfile, current model.AppSettings) []providerProfileView {
	views := make([]providerProfileView, 0, len(profiles))
	for _, profile := range profiles {
		key, err := p.cipher.DecryptString(profile.EncryptedAPIKey)
		active := err == nil &&
			strings.TrimSpace(current.OpenAIBaseURL) == profile.BaseURL &&
			strings.TrimSpace(current.OpenAIModel) == profile.Model &&
			current.OpenAIAPIKey == key
		views = append(views, providerProfileView{
			ID:         profile.ID,
			Name:       profile.Name,
			BaseURL:    profile.BaseURL,
			Model:      profile.Model,
			APIKeyHint: redactSecret(key),
			Active:     active,
			UpdatedAt:  profile.UpdatedAt,
		})
	}
	sort.SliceStable(views, func(i, j int) bool {
		return strings.ToLower(views[i].Name) < strings.ToLower(views[j].Name)
	})
	return views
}

func (p *providerProfiles) load() ([]providerProfile, error) {
	raw, err := os.ReadFile(p.path)
	if errors.Is(err, os.ErrNotExist) {
		return []providerProfile{}, nil
	}
	if err != nil {
		return nil, err
	}
	var profiles []providerProfile
	if err := json.Unmarshal(raw, &profiles); err != nil {
		return nil, err
	}
	return profiles, nil
}

// write puts the profiles in a temporary file and renames it over the old one, so a crash never leaves half a file.
func (p *providerProfiles) write(profiles []providerProfile) error {
	raw, err := json.MarshalIndent(profiles, "", "  ")
	if err != nil {
		return err
	}
	tmp := p.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p.path)
}

func findProviderProfile(profiles []providerProfile, id string) int {
	for i, profile := range profiles {
		if profile.ID == id {
			return i
		}
	}
	return -1
}

func newProviderProfileID() string {
	id := make([]byte, 8)
	_, _ = rand.Read(id)
	return hex.EncodeToString(id)
}
