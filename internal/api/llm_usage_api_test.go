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
	"sync"
	"sync/atomic"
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

func TestReviewFix1ProviderSwitchPreservesLimitsAndIsolatesMagpieSecret(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SMASHMEM_HOME", home)

	// Fake magpie CLI tracking how many times `gateway-key add` is invoked.
	stateFile := filepath.Join(home, "mp-keys.txt")
	addCountFile := filepath.Join(home, "add-count.txt")
	_ = os.WriteFile(stateFile, []byte(""), 0o600)
	fakeBin := filepath.Join(home, "fake-mp.sh")
	script := `#!/bin/sh
if [ "$1" = "gateway-key" ] && [ "$2" = "list" ]; then
  echo "ID  NAME  STATE"
  cat "` + stateFile + `"
  exit 0
fi
if [ "$1" = "gateway-key" ] && [ "$2" = "add" ]; then
  echo "x" >> "` + addCountFile + `"
  echo "11223344556677889900aabb  SmashMem  enabled  sk-magpie-key-…secret  -  all  all  full" >> "` + stateFile + `"
  echo "sk-magpie-key-managedsecret999"
  exit 0
fi
if [ "$1" = "gateway-key" ] && [ "$2" = "limit" ]; then
  exit 0
fi
exit 1
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SMASHMEM_MAGPIE_BIN", fakeBin)

	mockMP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": "auto/gpt-5.4-mini"}}})
		case "/v1/magpie/usage":
			_ = json.NewEncoder(w).Encode(map[string]any{"period": "today", "agents": []any{}})
		case "/v1/magpie/quotas":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(mockMP.Close)
	port := strings.TrimPrefix(mockMP.URL, "http://127.0.0.1:")
	gwPath := filepath.Join(home, "gateway.json")
	_ = os.WriteFile(gwPath, []byte(`{"addr":"127.0.0.1:`+port+`","version":"0.1.6649"}`), 0o600)
	t.Setenv("SMASHMEM_MAGPIE_GATEWAY", gwPath)

	var extAuth atomic.Value
	extSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		extAuth.Store(r.Header.Get("Authorization"))
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
	}))
	t.Cleanup(extSrv.Close)

	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srvPG.Stop)
	ctx := context.Background()
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	s := store.New(pool, "fix1-api")
	_ = s.Migrate(ctx)

	cfg := config.Default()
	cfg.HomeDir = home
	httpSrv := api.New(cfg, s, importers.NewManager(s, cfg.Sources), llm.New(s, cfg.LLM), "16.16")
	ts := httptest.NewServer(httpSrv.Handler())
	t.Cleanup(ts.Close)

	doJSON := func(method, path string, in any) (int, map[string]any) {
		raw, _ := json.Marshal(in)
		req, _ := http.NewRequest(method, ts.URL+path, bytes.NewReader(raw))
		if in != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// 1. Connect to Magpie (provisions sk-magpie-key-managedsecret999 once) & save a 200k token limit.
	if code, _ := doJSON(http.MethodPost, "/api/v1/llm/magpie/connect", map[string]any{"model": "auto/gpt-5.4-mini"}); code != 200 {
		t.Fatalf("magpie/connect code=%d", code)
	}
	if code, _ := doJSON(http.MethodPut, "/api/v1/config/llm/limits", map[string]any{
		"enabled":    true,
		"window":     "day",
		"max_tokens": 200000,
	}); code != 200 {
		t.Fatalf("save limits code=%d", code)
	}

	// 2. Simulate Desktop saving OpenAI-Compatible with struct literal config.LLMConfig (zero Limits + APIKey="********"):
	// Must NOT wipe out the 200k token limit AND must NOT send sk-magpie-key-managedsecret999 to extSrv!
	desktopOpenAIPayload := config.LLMConfig{
		Enabled:  true,
		Provider: "openai",
		BaseURL:  extSrv.URL + "/v1",
		Model:    "qwen2.5:14b",
		APIKey:   "********",
	}
	if code, out := doJSON(http.MethodPut, "/api/v1/config/llm", desktopOpenAIPayload); code != 200 {
		t.Fatalf("PUT /api/v1/config/llm openai code=%d out=%v", code, out)
	}
	doJSON(http.MethodPost, "/api/v1/llm/test", map[string]any{})
	if gotAuth, _ := extAuth.Load().(string); strings.Contains(gotAuth, "sk-magpie-key-") {
		t.Fatalf("leaked Magpie managed gateway key to external OpenAI-Compatible server: %q", gotAuth)
	}

	_, cfgAfterOpenAI := doJSON(http.MethodGet, "/api/v1/config", nil)
	limMap, _ := cfgAfterOpenAI["llm"].(map[string]any)["limits"].(map[string]any)
	if limMap["enabled"] != true || int(limMap["max_tokens"].(float64)) != 200000 {
		t.Fatalf("saving OpenAI-Compatible wiped out Limits: %+v", limMap)
	}

	// 3. Reconnect back to Magpie -> must reuse existing MagpieKeyID without spawning a duplicate `gateway-key add`!
	if code, _ := doJSON(http.MethodPost, "/api/v1/llm/magpie/connect", map[string]any{"model": "auto/gpt-5.4-mini"}); code != 200 {
		t.Fatalf("second magpie/connect code=%d", code)
	}
	adds, _ := os.ReadFile(addCountFile)
	if strings.Count(string(adds), "x") != 1 {
		t.Fatalf("expected gateway-key add called once across provider round-trip, called %d times", strings.Count(string(adds), "x"))
	}
}

func TestReviewFix3ConcurrentConfigEndpointsRaceFree(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SMASHMEM_HOME", home)
	t.Setenv("SMASHMEM_MAGPIE_BIN", "/nonexistent-magpie-bin")

	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srvPG.Stop)
	ctx := context.Background()
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	s := store.New(pool, "fix3-race")
	_ = s.Migrate(ctx)

	cfg := config.Default()
	cfg.HomeDir = home
	httpSrv := api.New(cfg, s, importers.NewManager(s, cfg.Sources), llm.New(s, cfg.LLM), "16.16")
	ts := httptest.NewServer(httpSrv.Handler())
	t.Cleanup(ts.Close)

	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(3)
		go func(idx int) {
			defer wg.Done()
			for range 8 {
				resp, err := http.Get(ts.URL + "/api/v1/config")
				if err == nil {
					resp.Body.Close()
				}
			}
		}(i)
		go func(idx int) {
			defer wg.Done()
			for j := range 8 {
				raw, _ := json.Marshal(map[string]any{"enabled": true, "window": "day", "max_tokens": 1000 + idx*10 + j})
				req, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/v1/config/llm/limits", bytes.NewReader(raw))
				req.Header.Set("Content-Type", "application/json")
				if resp, err := http.DefaultClient.Do(req); err == nil {
					resp.Body.Close()
				}
			}
		}(i)
		go func() {
			defer wg.Done()
			for range 8 {
				if resp, err := http.Get(ts.URL + "/status"); err == nil {
					resp.Body.Close()
				}
			}
		}()
	}
	wg.Wait()
}

func TestReviewFix9WorkingMemoryRefreshReturns429OnBudgetExceeded(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SMASHMEM_HOME", home)
	t.Setenv("SMASHMEM_MAGPIE_BIN", "/nonexistent-magpie-bin")

	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srvPG.Stop)
	ctx := context.Background()
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	s := store.New(pool, "fix9-wm-429")
	_ = s.Migrate(ctx)
	_ = s.RecordLLMUsage(ctx, store.LLMUsageEntry{
		TaskKind:     "brief",
		Provider:     "openai",
		Model:        "gpt-4o-mini",
		Status:       "ok",
		InputTokens:  1000,
		OutputTokens: 500,
	})

	cfg := config.Default()
	cfg.HomeDir = home
	cfg.LLM = config.LLMConfig{
		Enabled:  true,
		Provider: "openai",
		BaseURL:  "http://127.0.0.1:9/v1",
		APIKey:   "sk-test",
		Model:    "gpt-4o-mini",
		Limits:   config.LLMLimitsConfig{Enabled: true, Window: "day", MaxTokens: 1000},
	}
	httpSrv := api.New(cfg, s, importers.NewManager(s, cfg.Sources), llm.New(s, cfg.LLM), "16.16")
	ts := httptest.NewServer(httpSrv.Handler())
	t.Cleanup(ts.Close)

	resp, err := http.Post(ts.URL+"/api/v1/working-memory/refresh", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("POST /api/v1/working-memory/refresh status = %d, want 429", resp.StatusCode)
	}
}
