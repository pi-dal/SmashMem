package llm_test

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/llm"
)

func TestMagpiePricingGatewayKeyAndUsageQuotaClient(t *testing.T) {
	var (
		usageHits atomic.Int32
		quotaHits atomic.Int32
		usageAuth atomic.Value
		quotaAuth atomic.Value
	)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
							"prompt":           "0.00000075",
							"completion":       "0.0000045",
							"input_cache_read": "0.000000075",
						},
					},
					{
						"id":             "auto/gpt-6-luna",
						"display_name":   "GPT-6 Luna",
						"owned_by":       "codex",
						"context_window": 272000,
						"pricing": map[string]any{
							"prompt":     "0.0000001",
							"completion": "0.0000005",
						},
					},
				},
			})
		case "/v1/magpie/usage":
			if r.URL.Query().Get("period") == "all" {
				t.Errorf("unexpected slow period=all request to /v1/magpie/usage")
			}
			usageHits.Add(1)
			usageAuth.Store(r.Header.Get("Authorization"))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"period":      r.URL.Query().Get("period"),
				"since":       "2027-01-01T00:00:00-08:00",
				"calls":       441,
				"input":       889619,
				"output":      563271,
				"cache_read":  1210560,
				"cache_write": 20000,
				"reasoning":   398383,
				"agents": []map[string]any{
					{
						"id":         "pi",
						"name":       "Pi",
						"calls":      200,
						"input":      500000,
						"output":     100000,
						"cache_read": 1200000,
						"cost":       4.20,
					},
					{
						"id":         "SmashMem",
						"name":       "SmashMem",
						"calls":      167,
						"errors":     1,
						"input":      389619,
						"output":     463271,
						"cache_read": 10560,
						"reasoning":  398383,
						"cost":       0.33643713,
						"last":       "2027-01-01T16:54:48.63046-08:00",
					},
				},
			})
		case "/v1/magpie/quotas":
			quotaHits.Add(1)
			quotaAuth.Store(r.Header.Get("Authorization"))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data": []map[string]any{
					{
						"provider":     "codex",
						"name":         "ChatGPT",
						"kind":         "subscription",
						"plan":         "plus",
						"pin":          "codex/acct1",
						"readAt":       "2027-01-01T16:51:29-08:00",
						"lastServedAt": "2027-01-01T16:30:00Z",
						"windows": []map[string]any{
							{
								"name":      "5 hours",
								"used":      82,
								"remaining": 18,
								"resetsAt":  "2027-01-01T18:23:28-08:00",
							},
						},
					},
					{
						"provider":     "opencode-go",
						"name":         "OpenCode Go",
						"kind":         "plan",
						"lastServedAt": "2027-01-01T15:00:00Z",
						"windows": []map[string]any{
							{
								"name":      "daily",
								"used":      35,
								"remaining": 65,
								"resetsAt":  "2027-01-02T00:00:00-08:00",
							},
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)

	port := strings.TrimPrefix(ts.URL, "http://127.0.0.1:")
	tmpDir := t.TempDir()
	gwPath := filepath.Join(tmpDir, "gateway.json")
	if err := os.WriteFile(gwPath, []byte(`{"addr":"[::]:`+port+`","version":"0.1.6649"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SMASHMEM_MAGPIE_GATEWAY", gwPath)

	// 1. DiscoverMagpie parses per-token pricing and estimates exact USD cost (prompt includes cached_tokens).
	ctx := context.Background()
	st := llm.DiscoverMagpie(ctx)
	if len(st.Models) != 2 {
		t.Fatalf("len(Models) = %d, want 2", len(st.Models))
	}
	// 1000 prompt tokens (600 cached + 400 uncached) * $0.00000075/uncached + 600 * $0.000000075 + 200 * $0.0000045 = $0.001245
	cost, ok := st.Models[0].Pricing.EstimateCost(1000, 200, 600, 0)
	if !ok || math.Abs(cost-0.001245) > 1e-10 {
		t.Fatalf("EstimateCost = (%f, %v), want (0.001245, true)", cost, ok)
	}

	// 2. Fake magpie CLI binary verifies dedicated SmashMem gateway-key provisioning & limit syncing without touching existing user keys.
	stateFile := filepath.Join(tmpDir, "keys.txt")
	logFile := filepath.Join(tmpDir, "cli.log")
	if err := os.WriteFile(stateFile, []byte("77e121a50e2a22959d58ff50  Magpie  enabled  sk-magpie-key-…cc6e59  -  all  all  full\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeBin := filepath.Join(tmpDir, "fake-magpie.sh")
	script := `#!/bin/sh
echo "$*" >> "` + logFile + `"
if [ "$1" = "gateway-key" ] && [ "$2" = "list" ]; then
  echo "ID                        NAME                   STATE              GATEWAY KEY            LIMIT  MODELS  ACCOUNTS  ACCESS"
  cat "` + stateFile + `"
  exit 0
fi
if [ "$1" = "gateway-key" ] && [ "$2" = "add" ]; then
  echo "aa11bb22cc33dd44ee55ff66  $3  enabled  sk-magpie-key-…998877  -  all  all  full" >> "` + stateFile + `"
  echo "sk-magpie-key-testsecret998877"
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

	keyID, apiKey, provisioned, err := llm.EnsureMagpieGatewayKey(ctx, st.BaseURL, "", "magpie")
	if err != nil {
		t.Fatalf("EnsureMagpieGatewayKey: %v", err)
	}
	if !provisioned || keyID != "aa11bb22cc33dd44ee55ff66" || apiKey != "sk-magpie-key-testsecret998877" {
		t.Fatalf("provisioned=(%v, %q, %q), want (true, aa11bb22cc33dd44ee55ff66, sk-magpie-key-testsecret998877)", provisioned, keyID, apiKey)
	}
	// Re-running with stored keyID + apiKey reuses existing key without creating duplicates.
	keyID2, apiKey2, provisioned2, err := llm.EnsureMagpieGatewayKey(ctx, st.BaseURL, keyID, apiKey)
	if err != nil || provisioned2 || keyID2 != keyID || apiKey2 != apiKey {
		t.Fatalf("reuse EnsureMagpieGatewayKey = (%v, %q, %q, %v)", provisioned2, keyID2, apiKey2, err)
	}

	// Sync periodic Token + USD limit, then sync Window="off" (StopAtWindowPct-only) which must issue `limit <id> off`.
	synced, err := llm.SyncMagpieGatewayKeyLimit(ctx, st.BaseURL, keyID, config.LLMLimitsConfig{
		Enabled:    true,
		Window:     "day",
		MaxTokens:  500000,
		MaxCostUSD: 2.5,
	})
	if err != nil || !synced {
		t.Fatalf("SyncMagpieGatewayKeyLimit active: synced=%v err=%v", synced, err)
	}
	syncedOff, err := llm.SyncMagpieGatewayKeyLimit(ctx, st.BaseURL, keyID, config.LLMLimitsConfig{
		Enabled:         true,
		Window:          "off",
		MaxTokens:       500000,
		StopAtWindowPct: 80,
	})
	if err != nil || !syncedOff {
		t.Fatalf("SyncMagpieGatewayKeyLimit window=off: synced=%v err=%v", syncedOff, err)
	}
	cliLogBytes, _ := os.ReadFile(logFile)
	cliLog := string(cliLogBytes)
	if !strings.Contains(cliLog, "gateway-key limit aa11bb22cc33dd44ee55ff66 day --tokens 500000 --cost 2.5") {
		t.Fatalf("missing periodic limit sync in CLI log:\n%s", cliLog)
	}
	if !strings.Contains(cliLog, "gateway-key limit aa11bb22cc33dd44ee55ff66 off") {
		t.Fatalf("missing limit off sync in CLI log:\n%s", cliLog)
	}

	// 3. MagpieMonitor reads loopback /v1/magpie/usage (SmashMem agent slice) and /v1/magpie/quotas with Bearer magpie + TTL cache.
	mon := llm.NewMagpieMonitor()
	u1, ok, err := mon.FetchUsage(ctx, st.BaseURL, apiKey, "today", false)
	if err != nil || !ok {
		t.Fatalf("FetchUsage today: ok=%v err=%v", ok, err)
	}
	if u1.Calls != 167 || u1.InputTokens != 389619 || u1.OutputTokens != 463271 || math.Abs(u1.CostUSD-0.33643713) > 1e-9 {
		t.Fatalf("unexpected Magpie SmashMem usage: %+v", u1)
	}
	if got, _ := usageAuth.Load().(string); got != "Bearer magpie" {
		t.Fatalf("expected loopback Bearer magpie on /v1/magpie/usage, got %q", got)
	}
	// Cached second call makes 0 extra HTTP requests; refresh=true forces a fresh read.
	_, _, _ = mon.FetchUsage(ctx, st.BaseURL, apiKey, "today", false)
	if usageHits.Load() != 1 {
		t.Fatalf("usageHits = %d, want 1 (cached)", usageHits.Load())
	}
	_, _, _ = mon.FetchUsage(ctx, st.BaseURL, apiKey, "today", true)
	if usageHits.Load() != 2 {
		t.Fatalf("usageHits after refresh = %d, want 2", usageHits.Load())
	}

	qCards, err := mon.FetchQuotas(ctx, st.BaseURL, apiKey, false)
	if err != nil || len(qCards) != 2 {
		t.Fatalf("FetchQuotas: len=%d err=%v", len(qCards), err)
	}
	if qCards[0].Provider != "codex" || qCards[0].Windows[0].UsedPct != 82 || qCards[1].Provider != "opencode-go" {
		t.Fatalf("unexpected quota cards: %+v", qCards)
	}
	if got, _ := quotaAuth.Load().(string); got != "Bearer magpie" {
		t.Fatalf("expected loopback Bearer magpie on /v1/magpie/quotas, got %q", got)
	}
	_, _ = mon.FetchQuotas(ctx, st.BaseURL, apiKey, false)
	if quotaHits.Load() != 1 {
		t.Fatalf("quotaHits = %d, want 1 (cached)", quotaHits.Load())
	}

	// Gateway-wide & peer external coding agents KV cache stats come from the same cached /v1/magpie/usage call (0 extra HTTP hits).
	gw, peers, foundOverview, err := mon.FetchUsageOverview(ctx, st.BaseURL, apiKey, "today", false)
	if err != nil || !foundOverview {
		t.Fatalf("FetchUsageOverview: found=%v err=%v", foundOverview, err)
	}
	if usageHits.Load() != 2 {
		t.Fatalf("FetchUsageOverview must reuse cached /v1/magpie/usage snapshot, got hits=%d want 2", usageHits.Load())
	}
	if len(peers) == 0 || peers[0].ID != "pi" || peers[0].CacheReadTokens != 1200000 {
		t.Fatalf("expected peer coding agent 'pi' KV cache stats, got gw=%+v peers=%+v", gw, peers)
	}
	// Pi in mock fixture: input=500000 (uncached), cache_read=1200000 -> 1200000 / 1700000 = 70.59% KV cache hit!
	if math.Abs(peers[0].CacheHitPct-70.59) > 0.05 {
		t.Fatalf("pi CacheHitPct = %.2f, want ~70.59", peers[0].CacheHitPct)
	}
	// Gateway top-level: 1210560 / (889619 + 1210560 + 20000) = 1210560 / 2120179 = 57.10%
	if gw.CacheWriteTokens != 20000 || math.Abs(gw.CacheHitPct-57.10) > 0.05 {
		t.Fatalf("gateway cache = %+v, want write=20000 hitPct~57.10", gw)
	}
}

func TestUsageFiltersQuotasToSelectedModelAndBuildsTimelineSeries(t *testing.T) {
	ctx := context.Background()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"id": "auto/gpt-5.4-mini", "display_name": "GPT-5.4 mini", "owned_by": "jiezi"},
					{"id": "auto/gpt-6-luna", "display_name": "GPT-6 Luna", "owned_by": "codex"},
				},
			})
		case "/v1/magpie/usage":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"period": r.URL.Query().Get("period"),
				"bucket": "hour",
				"series": []map[string]any{
					{"label": "10", "time": "2027-01-01T10:00:00-08:00", "calls": 5, "input": 4000, "output": 2000, "cache_read": 8000},
					{"label": "11", "time": "2027-01-01T11:00:00-08:00", "calls": 8, "input": 6000, "output": 3000, "cache_read": 12000},
				},
				"agents": []map[string]any{
					{"id": "SmashMem", "name": "SmashMem", "calls": 13, "input": 10000, "output": 5000, "cache_read": 2000},
				},
			})
		case "/v1/magpie/quotas":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{
						"provider": "codex",
						"name":     "ChatGPT",
						"kind":     "subscription",
						"windows":  []map[string]any{{"name": "5 hours", "used": 25, "remaining": 75}},
					},
					{
						"provider": "qoder",
						"name":     "Qoder",
						"kind":     "plan",
						"windows":  []map[string]any{{"name": "Credits", "used": 100, "remaining": 0}},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)

	// 1. Model auto/gpt-5.4-mini resolves owned_by="jiezi" (no subscription card) -> Quotas MUST be empty, Series populated!
	svc := llm.New(nil, config.LLMConfig{
		Enabled:  true,
		Provider: "magpie",
		BaseURL:  ts.URL + "/v1",
		APIKey:   "magpie",
		Model:    "auto/gpt-5.4-mini",
	})
	snapUnsub, err := svc.Usage(ctx, "today", true)
	if err != nil {
		t.Fatalf("Usage unsub: %v", err)
	}
	if len(snapUnsub.Quotas) != 0 {
		t.Fatalf("expected 0 quotas when selected model owned_by=jiezi has no subscription, got %+v", snapUnsub.Quotas)
	}
	if len(snapUnsub.Series) == 0 {
		t.Fatalf("expected non-empty timeline Series on UsageSnapshot")
	}

	// 2. Switching model to auto/gpt-6-luna (owned_by="codex") surfaces ONLY ChatGPT (codex), never Qoder!
	svc.UpdateConfig(config.LLMConfig{
		Enabled:  true,
		Provider: "magpie",
		BaseURL:  ts.URL + "/v1",
		APIKey:   "magpie",
		Model:    "auto/gpt-6-luna",
	})
	snapCodex, err := svc.Usage(ctx, "today", true)
	if err != nil {
		t.Fatalf("Usage codex: %v", err)
	}
	if len(snapCodex.Quotas) != 1 || snapCodex.Quotas[0].Provider != "codex" {
		t.Fatalf("expected strictly 1 matched quota card (codex), got %+v", snapCodex.Quotas)
	}
}

func TestReviewFix11GatewayKeyRejectsGarbageStdoutAndClearsDeletedKeyID(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	// 1. CLI stdout printing a non-secret warning/banner must NOT corrupt APIKey.
	garbageBin := filepath.Join(tmpDir, "garbage-magpie.sh")
	garbageScript := `#!/bin/sh
if [ "$1" = "gateway-key" ] && [ "$2" = "list" ]; then
  echo "ID  NAME  STATE"
  exit 0
fi
if [ "$1" = "gateway-key" ] && [ "$2" = "add" ]; then
  echo "Warning: database locked\nretry later"
  exit 0
fi
exit 1
`
	if err := os.WriteFile(garbageBin, []byte(garbageScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SMASHMEM_MAGPIE_BIN", garbageBin)

	keyID, apiKey, provisioned, err := llm.EnsureMagpieGatewayKey(ctx, "http://127.0.0.1:3425/v1", "", "magpie")
	if provisioned || keyID != "" || apiKey != "magpie" || err == nil {
		t.Fatalf("expected garbage stdout to fail safely with apiKey='magpie', got id=%q key=%q prov=%v err=%v", keyID, apiKey, provisioned, err)
	}

	// 2. If a previously stored MagpieKeyID was deleted in Magpie and post-add list fails, ApplyConfigWithLimits must NOT retain the stale deleted MagpieKeyID.
	deletedBin := filepath.Join(tmpDir, "deleted-magpie.sh")
	countFile := filepath.Join(tmpDir, "list_cnt")
	deletedScript := `#!/bin/sh
if [ "$1" = "gateway-key" ] && [ "$2" = "list" ]; then
  if [ ! -f "` + countFile + `" ]; then
    echo "1" > "` + countFile + `"
    echo "ID  NAME  STATE"
    exit 0
  fi
  exit 1
fi
if [ "$1" = "gateway-key" ] && [ "$2" = "add" ]; then
  echo "sk-magpie-key-freshsecret112233"
  exit 0
fi
if [ "$1" = "gateway-key" ] && [ "$2" = "limit" ]; then
  echo "ERROR: tried to sync deleted key $3" >&2
  exit 1
fi
exit 1
`
	if err := os.WriteFile(deletedBin, []byte(deletedScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SMASHMEM_MAGPIE_BIN", deletedBin)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
	}))
	t.Cleanup(ts.Close)

	svc := llm.New(nil, config.LLMConfig{})
	applied, synced, aerr := svc.ApplyConfigWithLimits(ctx, config.LLMConfig{
		Enabled:     true,
		Provider:    "magpie",
		BaseURL:     ts.URL + "/v1",
		APIKey:      "sk-magpie-key-olddeleted",
		MagpieKeyID: "deadbeefdeadbeefdeadbeef",
		Model:       "auto/gpt-5.4-mini",
		Limits:      config.LLMLimitsConfig{Enabled: true, Window: "day", MaxTokens: 1000},
	})
	if aerr != nil {
		t.Fatalf("ApplyConfigWithLimits error: %v", aerr)
	}
	if applied.MagpieKeyID == "deadbeefdeadbeefdeadbeef" || synced {
		t.Fatalf("retained deleted MagpieKeyID %q (synced=%v)", applied.MagpieKeyID, synced)
	}
}
