package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/api"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestLLMUsageAndLimitsAPI(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SMASHMEM_HOME", home)
	t.Setenv("SMASHMEM_MAGPIE_BIN", "/nonexistent-magpie-bin")

	mockMP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{
						"id":             "auto/gpt-5.4-mini",
						"display_name":   "GPT-5.4 mini",
						"owned_by":       "jiezi",
						"context_window": 272000,
						"pricing": map[string]any{
							"prompt":     "0.000001",
							"completion": "0.000004",
						},
					},
					{
						"id":           "auto/claude-haiku-4-5",
						"display_name": "Claude Haiku 4.5",
						"owned_by":     "claude",
						"pricing": map[string]any{
							"prompt":     "0.000001",
							"completion": "0.000005",
						},
					},
				},
			})
		case "/v1/magpie/usage":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"period": r.URL.Query().Get("period"),
				"since":  "2027-01-01T00:00:00-08:00",
				"agents": []map[string]any{},
			})
		case "/v1/magpie/quotas":
			_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(mockMP.Close)

	port := strings.TrimPrefix(mockMP.URL, "http://127.0.0.1:")
	gwPath := filepath.Join(home, "gateway.json")
	if err := os.WriteFile(gwPath, []byte(`{"addr":"[::]:`+port+`","version":"0.1.6649"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SMASHMEM_MAGPIE_GATEWAY", gwPath)

	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srvPG.Stop)
	ctx := context.Background()
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)

	s := store.New(pool, "api-usage-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	mem, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:      "mem-api-ask",
		Title:    "API budget test memory",
		Body:     "Verified independent Layer-D memory for HTTP 429 Ask test.",
		UnitType: "fact",
	})
	if err != nil {
		t.Fatal(err)
	}

	autoFalse := false
	cfg := config.Default()
	cfg.HomeDir = home
	cfg.LLM = config.LLMConfig{
		Enabled:             true,
		Provider:            "magpie",
		BaseURL:             mockMP.URL + "/v1",
		APIKey:              "sk-magpie-key-secret123",
		MagpieKeyID:         "aa11bb22cc33dd44ee55ff66",
		Model:               "auto/gpt-5.4-mini",
		ContextWindowTokens: 16384,
		AutoMemory:          &autoFalse,
	}
	imp := importers.NewManager(s, cfg.Sources)
	llmSvc := llm.New(s, cfg.LLM)
	httpSrv := api.New(cfg, s, imp, llmSvc, "16.16")
	ts := httptest.NewServer(httpSrv.Handler())
	t.Cleanup(ts.Close)

	doJSON := func(method, path string, in any) (int, map[string]any) {
		var body []byte
		if in != nil {
			body, _ = json.Marshal(in)
		}
		req, _ := http.NewRequest(method, ts.URL+path, bytes.NewReader(body))
		if in != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// 1. OpenAPI 3.1 includes GET /api/v1/llm/usage and PUT /api/v1/config/llm/limits.
	code, oa := doJSON(http.MethodGet, "/openapi.json", nil)
	if code != 200 {
		t.Fatalf("/openapi.json status=%d", code)
	}
	paths, _ := oa["paths"].(map[string]any)
	if paths["/api/v1/llm/usage"] == nil || paths["/api/v1/config/llm/limits"] == nil {
		t.Fatalf("missing new LLM usage/limits endpoints in /openapi.json")
	}

	// 2. PUT /api/v1/config/llm/limits saves limits, and POST /api/v1/llm/magpie/connect preserves Limits + AutoMemory + ContextWindowTokens + secret masking.
	code, limOut := doJSON(http.MethodPut, "/api/v1/config/llm/limits", map[string]any{
		"enabled":            true,
		"window":             "day",
		"max_tokens":         500,
		"max_cost_usd":       1.5,
		"stop_at_window_pct": 80,
	})
	if code != 200 {
		t.Fatalf("PUT /api/v1/config/llm/limits status=%d body=%v", code, limOut)
	}

	code, _ = doJSON(http.MethodPost, "/api/v1/llm/magpie/connect", map[string]any{"model": "auto/claude-haiku-4-5"})
	if code != 200 {
		t.Fatalf("POST /api/v1/llm/magpie/connect status=%d", code)
	}

	code, cfgOut := doJSON(http.MethodGet, "/api/v1/config", nil)
	if code != 200 {
		t.Fatalf("GET /api/v1/config status=%d", code)
	}
	llmCfg, _ := cfgOut["llm"].(map[string]any)
	if llmCfg["api_key"] != "********" {
		t.Fatalf("expected masked api_key in GET /api/v1/config, got %v", llmCfg["api_key"])
	}
	if llmCfg["model"] != "auto/claude-haiku-4-5" || int(llmCfg["context_window_tokens"].(float64)) != 16384 || llmCfg["auto_memory"] != false {
		t.Fatalf("magpie/connect clobbered existing LLMConfig fields: %+v", llmCfg)
	}
	limitsMap, _ := llmCfg["limits"].(map[string]any)
	if limitsMap["enabled"] != true || int(limitsMap["max_tokens"].(float64)) != 500 || int(limitsMap["stop_at_window_pct"].(float64)) != 80 {
		t.Fatalf("magpie/connect clobbered Limits: %+v", limitsMap)
	}

	// 3. Seed 600 tokens used today -> GET /api/v1/llm/usage, GET /status, and POST /api/v1/llm/ask (429) all reflect budget trip.
	if err := s.RecordLLMUsage(ctx, store.LLMUsageEntry{
		TaskKind:     "distill",
		Provider:     "magpie",
		Model:        "auto/claude-haiku-4-5",
		Status:       "ok",
		InputTokens:  400,
		OutputTokens: 200,
		CostUSD:      0.0014,
		Priced:       true,
	}); err != nil {
		t.Fatal(err)
	}

	code, usageOut := doJSON(http.MethodGet, "/api/v1/llm/usage?period=today", nil)
	if code != 200 {
		t.Fatalf("GET /api/v1/llm/usage status=%d", code)
	}
	totals, _ := usageOut["totals"].(map[string]any)
	budget, _ := usageOut["budget"].(map[string]any)
	if int(totals["total_tokens"].(float64)) != 600 || budget["tripped"] != true {
		t.Fatalf("unexpected usage/budget response: totals=%v budget=%v", totals, budget)
	}

	code, stOut := doJSON(http.MethodGet, "/status", nil)
	if code != 200 {
		t.Fatalf("GET /status status=%d", code)
	}
	stLLM, _ := stOut["llm"].(map[string]any)
	if int(stLLM["today_tokens"].(float64)) != 600 || stLLM["budget_tripped"] != true {
		t.Fatalf("expected /status llm to carry today_tokens=600 and budget_tripped=true, got %+v", stLLM)
	}

	askCode, askOut := doJSON(http.MethodPost, "/api/v1/llm/ask", map[string]any{
		"question":             "Is budget tripped?",
		"anchor":               mem.ID,
		"include_dependencies": true,
	})
	if askCode != http.StatusTooManyRequests {
		t.Fatalf("POST /api/v1/llm/ask status=%d, want 429; body=%v", askCode, askOut)
	}
	if errText, _ := askOut["error"].(string); !strings.Contains(errText, "limit") {
		t.Fatalf("expected actionable limit message in 429 response, got %q", errText)
	}
}
