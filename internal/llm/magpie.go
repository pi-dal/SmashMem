package llm

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// MagpiePricing holds per-token USD prices advertised by Magpie's /v1/models catalog.
type MagpiePricing struct {
	PromptPerToken     float64 `json:"prompt_per_token,omitempty"`
	CompletionPerToken float64 `json:"completion_per_token,omitempty"`
	CacheReadPerToken  float64 `json:"cache_read_per_token,omitempty"`
	CacheWritePerToken float64 `json:"cache_write_per_token,omitempty"`
	HasPricing         bool    `json:"has_pricing,omitempty"`
}

// EstimateCost computes USD cost from OpenAI-style token counts (where input/prompt_tokens
// includes cached prompt tokens when cacheRead <= input).
func (p MagpiePricing) EstimateCost(input, output, cacheRead, cacheWrite int64) (float64, bool) {
	if !p.HasPricing {
		return 0, false
	}
	inTok := max(int64(0), input)
	outTok := max(int64(0), output)
	crTok := max(int64(0), cacheRead)
	cwTok := max(int64(0), cacheWrite)
	uncached := inTok
	if crTok+cwTok <= inTok {
		uncached = inTok - crTok - cwTok
	}
	cost := float64(uncached)*p.PromptPerToken +
		float64(outTok)*p.CompletionPerToken +
		float64(crTok)*p.CacheReadPerToken +
		float64(cwTok)*p.CacheWritePerToken
	return cost, true
}

func parseFlexFloat(v any) (float64, bool) {
	switch val := v.(type) {
	case float64:
		return val, true
	case string:
		val = strings.TrimSpace(val)
		if val == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(val, 64)
		return f, err == nil
	case json.Number:
		f, err := val.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

// MagpieModel summarizes one model exposed by a local Magpie gateway.
type MagpieModel struct {
	ID            string        `json:"id"`
	DisplayName   string        `json:"display_name,omitempty"`
	OwnedBy       string        `json:"owned_by,omitempty"`
	ContextLength int           `json:"context_length,omitempty"`
	Pricing       MagpiePricing `json:"pricing,omitempty"`
}

// MagpieStatus describes the local Magpie gateway (~/.config/magpie/gateway.json) and live /v1/models catalog.
type MagpieStatus struct {
	Detected       bool          `json:"detected"`
	Reachable      bool          `json:"reachable"`
	Version        string        `json:"version,omitempty"`
	BaseURL        string        `json:"base_url"`
	DefaultModel   string        `json:"default_model,omitempty"`
	ModelCount     int           `json:"model_count"`
	FeaturedModels []MagpieModel `json:"featured_models,omitempty"`
	Models         []MagpieModel `json:"models,omitempty"`
}

type magpieGatewayFile struct {
	Addr    string `json:"addr"`
	Version string `json:"version"`
}

// MagpieGatewayPath returns ~/.config/magpie/gateway.json (or SMASHMEM_MAGPIE_GATEWAY if overridden).
func MagpieGatewayPath() string {
	if env := os.Getenv("SMASHMEM_MAGPIE_GATEWAY"); env != "" {
		return env
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "magpie", "gateway.json")
}

// DiscoverMagpie detects a running local Magpie gateway and queries its /v1/models list.
func DiscoverMagpie(ctx context.Context) MagpieStatus {
	st := MagpieStatus{BaseURL: "http://127.0.0.1:3425/v1"}
	if raw, err := os.ReadFile(MagpieGatewayPath()); err == nil {
		var gw magpieGatewayFile
		if json.Unmarshal(raw, &gw) == nil {
			st.Detected = true
			st.Version = gw.Version
			if base := normalizeMagpieBaseURL(gw.Addr); base != "" {
				st.BaseURL = base
			}
		}
	}

	reqCtx, cancel := context.WithTimeout(ctx, 1800*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, strings.TrimRight(st.BaseURL, "/")+"/models", nil)
	if err != nil {
		return st
	}
	req.Header.Set("Authorization", "Bearer magpie")
	req.Header.Set("User-Agent", "SmashMem/0.1")

	resp, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
	if err != nil {
		return st
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return st
	}

	var payload struct {
		Data []struct {
			ID            string         `json:"id"`
			DisplayName   string         `json:"display_name"`
			OwnedBy       string         `json:"owned_by"`
			ContextLength int            `json:"context_length"`
			ContextWindow int            `json:"context_window"`
			Pricing       map[string]any `json:"pricing"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return st
	}

	st.Reachable = true
	st.Detected = true
	st.ModelCount = len(payload.Data)

	preferred := []string{
		"auto/gpt-5.4-mini",
		"auto/claude-haiku-4-5",
		"auto/gpt-5.6-luna",
		"auto/claude-sonnet-5-5",
		"auto/gpt-6.1-sol",
		"auto/kimi-k3",
		"auto/gpt-5.4",
		"auto/claude-opus-4-8",
	}
	byID := map[string]MagpieModel{}
	all := make([]MagpieModel, 0, len(payload.Data))
	for _, m := range payload.Data {
		ctxLen := m.ContextLength
		if ctxLen == 0 {
			ctxLen = m.ContextWindow
		}
		var mp MagpiePricing
		if len(m.Pricing) > 0 {
			if f, ok := parseFlexFloat(m.Pricing["prompt"]); ok {
				mp.PromptPerToken = f
				mp.HasPricing = true
			}
			if f, ok := parseFlexFloat(m.Pricing["completion"]); ok {
				mp.CompletionPerToken = f
				mp.HasPricing = true
			}
			if f, ok := parseFlexFloat(m.Pricing["input_cache_read"]); ok {
				mp.CacheReadPerToken = f
				mp.HasPricing = true
			}
			if f, ok := parseFlexFloat(m.Pricing["input_cache_write"]); ok {
				mp.CacheWritePerToken = f
				mp.HasPricing = true
			}
		}
		mm := MagpieModel{ID: m.ID, DisplayName: m.DisplayName, OwnedBy: m.OwnedBy, ContextLength: ctxLen, Pricing: mp}
		if mm.DisplayName == "" {
			mm.DisplayName = mm.ID
		}
		byID[mm.ID] = mm
		all = append(all, mm)
	}
	st.Models = all
	rememberSharedCatalog(st.BaseURL, all)

	seen := map[string]bool{}
	for _, id := range preferred {
		if mm, ok := byID[id]; ok {
			if st.DefaultModel == "" {
				st.DefaultModel = mm.ID
			}
			st.FeaturedModels = append(st.FeaturedModels, mm)
			seen[mm.ID] = true
		}
	}
	for _, mm := range all {
		if len(st.FeaturedModels) >= 12 {
			break
		}
		if !seen[mm.ID] {
			if st.DefaultModel == "" {
				st.DefaultModel = mm.ID
			}
			st.FeaturedModels = append(st.FeaturedModels, mm)
			seen[mm.ID] = true
		}
	}
	return st
}

func normalizeMagpieBaseURL(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}
	if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
		base := strings.TrimRight(addr, "/")
		if !strings.HasSuffix(base, "/v1") {
			base += "/v1"
		}
		return base
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	if host == "" || host == "::" || host == "0.0.0.0" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/v1"
}
