package llm_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestLLMBudgetGuardDeferralAndLatch(t *testing.T) {
	t.Setenv("SMASHMEM_MAGPIE_BIN", "/nonexistent-magpie-bin")

	ctx := context.Background()
	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srvPG.Stop)
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	t.Cleanup(cleanup)

	s := store.New(pool, "guard-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	seedThread := func(tid, srcID, sessID, proj1, proj2 string) {
		l1 := "[user step=1] Set wal_keep_size policy for replica lag.\n"
		l2 := "[assistant step=2] Decision: set wal_keep_size=4096MB on primary nodes to prevent replica WAL recycling.\n"
		raw := []byte(l1 + l2)
		if err := s.PG().PutSource(ctx, s.Scope(), srcID, raw); err != nil {
			t.Fatal(err)
		}
		_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: proj1, Source: srcID, Start: 0, End: len(l1), Body: l1})
		_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: proj2, Source: srcID, Start: len(l1), End: len(raw), Body: l2})
		_ = s.PG().PutArtifact(ctx, s.Scope(), sessID, pgstore.HGArtifact{ID: "a1", Kind: pgstore.HGMessage, Step: 1, Body: l1, ProjectionID: proj1})
		_ = s.PG().PutArtifact(ctx, s.Scope(), sessID, pgstore.HGArtifact{ID: "a2", Kind: pgstore.HGMessage, Step: 2, Body: l2, ProjectionID: proj2})
		if err := s.UpsertThread(ctx, store.Thread{
			ThreadID: tid, SourceKind: "pi", SourceID: srcID, SessionID: sessID,
			Title: "WAL retention", Workspace: "/repo/db", TurnCount: 2, ArtifactCount: 2,
		}); err != nil {
			t.Fatal(err)
		}
	}
	seedThread("pi:th-1", "src-g-1", "sess-g-1", "p-g-1a", "p-g-1b")
	seedThread("pi:th-2", "src-g-2", "sess-g-2", "p-g-2a", "p-g-2b")

	memA, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:       "mem-wal-a",
		Title:     "Primary wal_keep_size baseline",
		Body:      "Configure wal_keep_size=2048MB on db_primary_cluster.",
		UnitType:  "decision",
		Workspace: "/repo/db",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.AddMemory(ctx, store.AddMemoryInput{
		Doc:       "mem-wal-b",
		Title:     "Replica lag alert threshold",
		Body:      "Alert when db_primary_cluster replication lag exceeds wal_keep_size safety window.",
		UnitType:  "fact",
		Workspace: "/repo/db",
	})
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu             sync.Mutex
		codexAcct2Used = 20.0
		force429       = false
		chatCalls      atomic.Int32
	)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{
						"id":           "auto/gpt-5.4-mini",
						"display_name": "GPT-5.4 mini",
						"owned_by":     "jiezi",
						"pricing": map[string]any{
							"prompt":           "0.000001",
							"completion":       "0.000004",
							"input_cache_read": "0.0000001",
						},
					},
					{
						"id":           "auto/gpt-6-luna",
						"display_name": "GPT-6 Luna",
						"owned_by":     "codex",
						"pricing": map[string]any{
							"prompt":     "0.000001",
							"completion": "0.000004",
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
			mu.Lock()
			acct2 := codexAcct2Used
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data": []map[string]any{
					{
						"provider":     "codex",
						"name":         "ChatGPT #1",
						"kind":         "subscription",
						"pin":          "codex/1",
						"lastServedAt": "2027-01-01T16:40:00Z",
						"windows": []map[string]any{
							{"name": "5 hours", "used": 95, "remaining": 5, "resetsAt": "2027-01-01T20:00:00Z"},
						},
					},
					{
						"provider":     "codex",
						"name":         "ChatGPT #2",
						"kind":         "subscription",
						"pin":          "codex/2",
						"lastServedAt": "2027-01-01T16:45:00Z",
						"windows": []map[string]any{
							{"name": "5 hours", "used": acct2, "remaining": 100 - acct2, "resetsAt": "2027-01-01T19:00:00Z"},
						},
					},
					{
						"provider":     "dormant-sub",
						"name":         "Dormant Plan",
						"kind":         "plan",
						"lastServedAt": "",
						"windows": []map[string]any{
							{"name": "monthly", "used": 100, "remaining": 0, "resetsAt": "2027-02-01T00:00:00Z"},
						},
					},
				},
			})
		case "/v1/chat/completions":
			chatCalls.Add(1)
			mu.Lock()
			should429 := force429
			mu.Unlock()
			if should429 {
				w.Header().Set("Retry-After", "120")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"message":"gateway key budget limit reached"}}`))
				return
			}
			var reqBody struct {
				Model    string `json:"model"`
				Messages []struct {
					Content string `json:"content"`
				} `json:"messages"`
			}
			_ = json.NewDecoder(r.Body).Decode(&reqBody)
			promptText := ""
			for _, m := range reqBody.Messages {
				promptText += m.Content + "\n"
			}
			content := "Grounded answer citing " + memA.ID
			switch {
			case strings.Contains(promptText, "p-g-1b"):
				content = `[{"title":"Primary WAL keep size","body":"Set wal_keep_size=4096MB on primary nodes.","unit_type":"decision","evidence_ids":["p-g-1b"]}]`
			case strings.Contains(promptText, "p-g-2b"):
				content = `[{"title":"Secondary WAL keep size","body":"Keep wal_keep_size=4096MB during basebackup.","unit_type":"decision","evidence_ids":["p-g-2b"]}]`
			case strings.Contains(promptText, "Working Memory"):
				content = "# Working Memory\n\n- Custom synthesized LLM briefing (`mem-wal-a`)"
			case strings.Contains(promptText, "Candidate target memories"):
				content = `[{"dst_doc":"mem-wal-b","kind":"related","reason":"shares db_primary_cluster wal_keep_size invariant"}]`
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": reqBody.Model,
				"choices": []map[string]any{
					{"message": map[string]any{"content": content}},
				},
				"usage": map[string]any{
					"prompt_tokens":     1000,
					"completion_tokens": 250,
					"prompt_tokens_details": map[string]any{
						"cached_tokens": 200,
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)

	// Unpriced direct OpenAI-compatible server (404 on /v1/models) must reject MaxCostUSD > 0.
	unpricedSrv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(unpricedSrv.Close)

	svc := llm.New(s, config.LLMConfig{
		Enabled:  true,
		Provider: "openai",
		BaseURL:  unpricedSrv.URL + "/v1",
		APIKey:   "sk-direct",
		Model:    "gpt-4o-mini",
	})
	if _, _, err := svc.ApplyConfigWithLimits(ctx, config.LLMConfig{
		Enabled:  true,
		Provider: "openai",
		BaseURL:  unpricedSrv.URL + "/v1",
		APIKey:   "sk-direct",
		Model:    "gpt-4o-mini",
		Limits: config.LLMLimitsConfig{
			Enabled:    true,
			Window:     "day",
			MaxCostUSD: 1.0,
		},
	}); err == nil {
		t.Fatalf("expected unpriced OpenAI-compatible endpoint to reject MaxCostUSD > 0")
	}

	// Connect to mock Magpie and run initial brief + distill(pi:th-1).
	if _, _, err := svc.ApplyConfigWithLimits(ctx, config.LLMConfig{
		Enabled:  true,
		Provider: "magpie",
		BaseURL:  ts.URL + "/v1",
		APIKey:   "magpie",
		Model:    "auto/gpt-5.4-mini",
	}); err != nil {
		t.Fatalf("ApplyConfigWithLimits magpie: %v", err)
	}

	wm, err := svc.RefreshWorkingMemory(ctx, "2027-01-01")
	if err != nil || wm.Source != "llm_brief" {
		t.Fatalf("initial RefreshWorkingMemory: wm=%+v err=%v", wm, err)
	}
	props1, err := svc.DistillThread(ctx, "pi:th-1")
	if err != nil || len(props1) != 1 {
		t.Fatalf("DistillThread pi:th-1: len=%d err=%v", len(props1), err)
	}

	// Verify Usage("5h") computed fallback cost from /v1/models pricing:
	// Each call: (1000-200)*$0.000001 + 200*$0.0000001 + 250*$0.000004 = $0.0008 + $0.00002 + $0.001 = $0.00182 (2 calls = $0.00364).
	snap5h, err := svc.Usage(ctx, "5h", false)
	if err != nil {
		t.Fatalf("Usage(5h): %v", err)
	}
	if snap5h.Totals.Calls != 2 || snap5h.Totals.TotalTokens != 2500 || !snap5h.Totals.Priced || snap5h.Totals.CostUSD < 0.0036 {
		t.Fatalf("unexpected 5h usage totals: %+v", snap5h.Totals)
	}

	// Trip 5h MaxCostUSD ($0.002 < $0.00364): DistillThread, SuggestLinks, RefreshWorkingMemory, and Ask must NOT silently degrade!
	if _, _, err := svc.ApplyConfigWithLimits(ctx, config.LLMConfig{
		Enabled:  true,
		Provider: "magpie",
		BaseURL:  ts.URL + "/v1",
		APIKey:   "magpie",
		Model:    "auto/gpt-5.4-mini",
		Limits: config.LLMLimitsConfig{
			Enabled:    true,
			Window:     "5h",
			MaxCostUSD: 0.002,
		},
	}); err != nil {
		t.Fatalf("ApplyConfigWithLimits 5h cap: %v", err)
	}

	callsBeforeCap := chatCalls.Load()
	if props2, derr := svc.DistillThread(ctx, "pi:th-2"); !errors.Is(derr, llm.ErrLLMBudgetExceeded) || len(props2) != 0 {
		t.Fatalf("expected ErrLLMBudgetExceeded and 0 degraded proposals on pi:th-2, got props=%d err=%v", len(props2), derr)
	}
	if lprops, lerr := svc.SuggestLinks(ctx, "mem-wal-a"); !errors.Is(lerr, llm.ErrLLMBudgetExceeded) || len(lprops) != 0 {
		t.Fatalf("expected ErrLLMBudgetExceeded on SuggestLinks, got props=%d err=%v", len(lprops), lerr)
	}
	if _, berr := svc.RefreshWorkingMemory(ctx, "2027-01-01"); !errors.Is(berr, llm.ErrLLMBudgetExceeded) {
		t.Fatalf("expected ErrLLMBudgetExceeded on RefreshWorkingMemory, got %v", berr)
	}
	keptWM, _ := s.GetWorkingMemory(ctx, "2027-01-01")
	if keptWM.Source != "llm_brief" || !strings.Contains(keptWM.Content, "Custom synthesized LLM briefing") {
		t.Fatalf("existing llm_brief was overwritten on budget error: %+v", keptWM)
	}
	if _, aerr := svc.Ask(ctx, "What is wal_keep_size?", memA.ID); !errors.Is(aerr, llm.ErrLLMBudgetExceeded) {
		t.Fatalf("expected ErrLLMBudgetExceeded on Ask, got %v", aerr)
	}
	if chatCalls.Load() != callsBeforeCap {
		t.Fatalf("pre-flight guard leaked %d upstream HTTP requests", chatCalls.Load()-callsBeforeCap)
	}

	// Verify sm_jobs has ZERO 'done' rows for pi:th-2 and mem-wal-a (only 'skipped') so queue stays intact!
	var doneJobs int
	if err := s.DB().QueryRow(ctx, `
		SELECT COUNT(*) FROM sm_jobs
		WHERE scope=$1 AND target IN ('pi:th-2', 'mem-wal-a') AND status='done'`, s.Scope()).Scan(&doneJobs); err != nil {
		t.Fatal(err)
	}
	if doneJobs != 0 {
		t.Fatalf("expected 0 done sm_jobs for budget-deferred targets, got %d", doneJobs)
	}

	// Test orthogonal Window="off" + StopAtWindowPct=80 with auto/* owned_by & multi-account pooling:
	// 1) auto/gpt-5.4-mini is owned_by "jiezi" (no quota windows) -> must NOT trip even though codex#1 is at 95% and dormant-sub is at 100%.
	if _, _, err := svc.ApplyConfigWithLimits(ctx, config.LLMConfig{
		Enabled:  true,
		Provider: "magpie",
		BaseURL:  ts.URL + "/v1",
		APIKey:   "magpie",
		Model:    "auto/gpt-5.4-mini",
		Limits: config.LLMLimitsConfig{
			Enabled:         true,
			Window:          "off",
			MaxCostUSD:      0.0001, // ignored because Window="off"
			StopAtWindowPct: 80,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, aerr := svc.Ask(ctx, "Does jiezi pass?", memA.ID); aerr != nil {
		t.Fatalf("expected unwindowed auto/gpt-5.4-mini (owned_by=jiezi) to pass StopAtWindowPct, got %v", aerr)
	}

	// 2) auto/gpt-6-luna is owned_by "codex": codex#1=95%, codex#2=20% -> pooled provider still has capacity -> must NOT trip!
	if _, _, err := svc.ApplyConfigWithLimits(ctx, config.LLMConfig{
		Enabled:  true,
		Provider: "magpie",
		BaseURL:  ts.URL + "/v1",
		APIKey:   "magpie",
		Model:    "auto/gpt-6-luna",
		Limits: config.LLMLimitsConfig{
			Enabled:         true,
			Window:          "off",
			StopAtWindowPct: 80,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, aerr := svc.Ask(ctx, "Does pooled codex#2 pass?", memA.ID); aerr != nil {
		t.Fatalf("expected pooled codex with healthy account #2 (20%%) to pass, got %v", aerr)
	}

	// 3) Exhaust codex#2 to 85% -> all codex accounts >= 80% -> MUST trip!
	mu.Lock()
	codexAcct2Used = 85
	mu.Unlock()
	if _, uerr := svc.Usage(ctx, "today", true); uerr != nil {
		t.Fatal(uerr)
	}
	if _, aerr := svc.Ask(ctx, "Should trip when all codex accounts >= 80%%", memA.ID); !errors.Is(aerr, llm.ErrLLMBudgetExceeded) {
		t.Fatalf("expected StopAtWindowPct trip when all codex accounts >= 80%%, got %v", aerr)
	}

	// Test upstream HTTP 429 cooldown latch & live manual Ask probe recovery:
	if _, _, err := svc.ApplyConfigWithLimits(ctx, config.LLMConfig{
		Enabled:  true,
		Provider: "magpie",
		BaseURL:  ts.URL + "/v1",
		APIKey:   "magpie",
		Model:    "auto/gpt-5.4-mini",
		Limits:   config.LLMLimitsConfig{Enabled: false},
	}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	force429 = true
	mu.Unlock()

	if _, derr := svc.DistillThread(ctx, "pi:th-2"); !errors.Is(derr, llm.ErrLLMBudgetExceeded) {
		t.Fatalf("expected upstream 429 to return ErrLLMBudgetExceeded, got %v", derr)
	}
	latchedSnap, _ := svc.Usage(ctx, "today", false)
	if !latchedSnap.Budget.Tripped {
		t.Fatalf("expected upstream 429 to latch Budget.Tripped=true, got %+v", latchedSnap.Budget)
	}
	// Background call during latch must short-circuit in Pre-Flight without hitting upstream again.
	after429Calls := chatCalls.Load()
	if _, derr := svc.DistillThread(ctx, "pi:th-2"); !errors.Is(derr, llm.ErrLLMBudgetExceeded) {
		t.Fatalf("expected latched DistillThread to block in pre-flight, got %v", derr)
	}
	if chatCalls.Load() != after429Calls {
		t.Fatalf("expected 0 upstream calls during 429 latch for background task, got +%d", chatCalls.Load()-after429Calls)
	}

	// Upstream recovers: manual Ask probes live, clears latch, and deferred pi:th-2 now distills cleanly!
	mu.Lock()
	force429 = false
	mu.Unlock()
	if ans, aerr := svc.Ask(ctx, "Probe recovery", memA.ID); aerr != nil || ans == "" {
		t.Fatalf("expected manual Ask to probe and clear 429 latch, got ans=%q err=%v", ans, aerr)
	}
	clearedSnap, _ := svc.Usage(ctx, "today", false)
	if clearedSnap.Budget.Tripped {
		t.Fatalf("expected successful Ask probe to clear 429 latch, got %+v", clearedSnap.Budget)
	}
	propsRecovered, derr := svc.DistillThread(ctx, "pi:th-2")
	if derr != nil || len(propsRecovered) != 1 {
		t.Fatalf("expected deferred pi:th-2 to distill after latch recovery, got len=%d err=%v", len(propsRecovered), derr)
	}
}

func TestReviewFix2ColdStartAndOpenAICatalogPricing(t *testing.T) {
	t.Setenv("SMASHMEM_MAGPIE_BIN", "/nonexistent-magpie-bin")
	ctx := context.Background()
	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srvPG.Stop)
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	s := store.New(pool, "fix2-cold-pricing")
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	mem, _ := s.AddMemory(ctx, store.AddMemoryInput{Doc: "mem-f2", Title: "Fix2", Body: "Catalog pricing test"})

	var modelsAuth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			modelsAuth.Store(r.Header.Get("Authorization"))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{
						"id": "priced/model",
						"pricing": map[string]any{
							"prompt":     "0.00001",
							"completion": "0.00002",
						},
					},
					{
						"id": "unpriced/local-llama",
					},
				},
			})
		case "/v1/chat/completions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "priced/model",
				"choices": []map[string]any{
					{"message": map[string]any{"content": "Answer citing " + mem.ID}},
				},
				"usage": map[string]any{
					"prompt_tokens":     1000,
					"completion_tokens": 500,
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	// 1. Cold-started non-Magpie OpenAI-Compatible service (like daemon.Start / feynman) with NO limits yet must still pass its real APIKey to /v1/models and record cost_usd > 0!
	svc := llm.New(s, config.LLMConfig{
		Enabled:  true,
		Provider: "openai",
		BaseURL:  srv.URL + "/v1",
		APIKey:   "sk-openrouter-real",
		Model:    "priced/model",
	})
	if _, err := svc.Ask(ctx, "Cold start cost?", mem.ID); err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if got, _ := modelsAuth.Load().(string); got != "Bearer sk-openrouter-real" {
		t.Fatalf("expected /v1/models on OpenAI-Compatible loopback proxy to receive Bearer sk-openrouter-real, got %q", got)
	}
	snap, _ := svc.Usage(ctx, "5h", false)
	if !snap.Totals.Priced || snap.Totals.CostUSD < 0.019 {
		t.Fatalf("expected cold-start OpenAI-Compatible call to compute $0.02 from /v1/models pricing, got %+v", snap.Totals)
	}

	// 2. Enabling a $0.01 5h USD cap AFTER the cold-start call must immediately see the $0.02 already spent and block!
	if _, _, err := svc.ApplyConfigWithLimits(ctx, config.LLMConfig{
		Enabled:  true,
		Provider: "openai",
		BaseURL:  srv.URL + "/v1",
		APIKey:   "sk-openrouter-real",
		Model:    "priced/model",
		Limits:   config.LLMLimitsConfig{Enabled: true, Window: "5h", MaxCostUSD: 0.01},
	}); err != nil {
		t.Fatalf("ApplyConfigWithLimits priced/model: %v", err)
	}
	if _, err := svc.Ask(ctx, "Should trip 5h USD cap", mem.ID); !errors.Is(err, llm.ErrLLMBudgetExceeded) {
		t.Fatalf("expected 5h USD cap to trip against prior cold-start spend, got %v", err)
	}

	// 3. Selecting unpriced/local-llama from the SAME catalog must reject MaxCostUSD > 0!
	if _, _, err := svc.ApplyConfigWithLimits(ctx, config.LLMConfig{
		Enabled:  true,
		Provider: "openai",
		BaseURL:  srv.URL + "/v1",
		APIKey:   "sk-openrouter-real",
		Model:    "unpriced/local-llama",
		Limits:   config.LLMLimitsConfig{Enabled: true, Window: "day", MaxCostUSD: 1.0},
	}); err == nil {
		t.Fatalf("expected unpriced/local-llama to reject MaxCostUSD > 0 even when sibling models have pricing")
	}
}

func TestReviewFix4ConcurrentWorkerDoesNotClearNewer429Latch(t *testing.T) {
	t.Setenv("SMASHMEM_MAGPIE_BIN", "/nonexistent-magpie-bin")
	ctx := context.Background()
	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srvPG.Stop)
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	s := store.New(pool, "fix4-latch-race")
	_ = s.Migrate(ctx)
	mem, _ := s.AddMemory(ctx, store.AddMemoryInput{Doc: "mem-f4", Title: "Fix4", Body: "Concurrent latch test"})

	workerAEntered := make(chan struct{})
	releaseWorkerA := make(chan struct{})
	var reqNum atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqNum.Add(1)
		if n == 1 {
			close(workerAEntered)
			<-releaseWorkerA
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"content": "ok " + mem.ID}}},
			})
			return
		}
		w.Header().Set("Retry-After", "300")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"rate limited"}`))
	}))
	t.Cleanup(srv.Close)

	svc := llm.New(s, config.LLMConfig{
		Enabled:  true,
		Provider: "openai",
		BaseURL:  srv.URL + "/v1",
		APIKey:   "sk-test",
		Model:    "gpt-4o-mini",
	})

	doneA := make(chan error, 1)
	go func() {
		_, aerr := svc.RefreshWorkingMemory(ctx, "2027-01-01")
		doneA <- aerr
	}()
	<-workerAEntered
	time.Sleep(15 * time.Millisecond)

	// Worker B starts after Worker A and hits HTTP 429, latching cooldown.
	if _, berr := svc.RefreshWorkingMemory(ctx, "2027-01-02"); !errors.Is(berr, llm.ErrLLMBudgetExceeded) {
		t.Fatalf("expected Worker B 429, got %v", berr)
	}
	// Now release older Worker A (HTTP 200): it started BEFORE the 429, so it must NOT clear the active latch!
	close(releaseWorkerA)
	if aerr := <-doneA; aerr != nil {
		t.Fatalf("Worker A error: %v", aerr)
	}
	if st := svc.Status(); st["budget_tripped"] != true {
		t.Fatalf("older in-flight Worker A wiped out newer 429 cooldown latch: status=%+v", st)
	}
}

func TestReviewFix5QuickStatusReflects5hAndMidnightRollover(t *testing.T) {
	t.Setenv("SMASHMEM_MAGPIE_BIN", "/nonexistent-magpie-bin")
	ctx := context.Background()
	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srvPG.Stop)
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	s := store.New(pool, "fix5-quick-status")
	_ = s.Migrate(ctx)

	_ = s.RecordLLMUsage(ctx, store.LLMUsageEntry{
		TaskKind:     "distill",
		Provider:     "openai",
		Model:        "gpt-4o-mini",
		Status:       "ok",
		InputTokens:  800,
		OutputTokens: 400,
		CreatedAt:    time.Now().Add(-1 * time.Hour),
	})

	svc := llm.New(s, config.LLMConfig{
		Enabled:  true,
		Provider: "openai",
		BaseURL:  "http://127.0.0.1:9/v1",
		APIKey:   "sk-test",
		Model:    "gpt-4o-mini",
		Limits: config.LLMLimitsConfig{
			Enabled:   true,
			Window:    "5h",
			MaxTokens: 1000,
		},
	})
	st := svc.Status()
	if st["budget_tripped"] != true || st["budget_reason"] != "max_tokens" {
		t.Fatalf("expected Status() to report 5h max_tokens trip without being overwritten to false, got %+v", st)
	}
}

func TestReviewFix6TimezoneMidnightAndRollingResetBounds(t *testing.T) {
	t.Setenv("SMASHMEM_MAGPIE_BIN", "/nonexistent-magpie-bin")
	ctx := context.Background()
	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srvPG.Stop)
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	s := store.New(pool, "fix6-tz-rolling")
	_ = s.Migrate(ctx)

	callTime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	_ = s.RecordLLMUsage(ctx, store.LLMUsageEntry{
		TaskKind:     "distill",
		Provider:     "openai",
		Model:        "gpt-4o-mini",
		Status:       "ok",
		InputTokens:  1000,
		OutputTokens: 500,
		CreatedAt:    callTime,
	})

	// Rolling 7d/week cap tripped today must NOT claim it resets tonight at midnight (within <25h); it ages out ~7 days after callTime!
	svc := llm.New(s, config.LLMConfig{
		Enabled:  true,
		Provider: "openai",
		BaseURL:  "http://127.0.0.1:9/v1",
		APIKey:   "sk-test",
		Model:    "gpt-4o-mini",
		Limits: config.LLMLimitsConfig{
			Enabled:   true,
			Window:    "week",
			MaxTokens: 1000,
		},
	})
	snap, err := svc.Usage(ctx, "7d", false)
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Budget.Tripped {
		t.Fatalf("expected week budget tripped")
	}
	if !snap.Budget.ResetsAt.IsZero() && snap.Budget.ResetsAt.Sub(callTime) < 6*24*time.Hour {
		t.Fatalf("weekly budget claimed premature midnight reset %v (callTime=%v)", snap.Budget.ResetsAt, callTime)
	}
}

func TestReviewFix8QuotaPoolingExcludesErroredAccountAndMultiWindowReset(t *testing.T) {
	t.Setenv("SMASHMEM_MAGPIE_BIN", "/nonexistent-magpie-bin")
	ctx := context.Background()
	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srvPG.Stop)
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	s := store.New(pool, "fix8-quota-error")
	_ = s.Migrate(ctx)
	mem, _ := s.AddMemory(ctx, store.AddMemoryInput{Doc: "mem-f8", Title: "Fix8", Body: "Quota error test"})

	shortReset := time.Now().Add(30 * time.Minute).UTC().Truncate(time.Second)
	longReset := time.Now().Add(5 * 24 * time.Hour).UTC().Truncate(time.Second)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"id": "auto/gpt-6-luna", "owned_by": "codex"},
				},
			})
		case "/v1/magpie/usage":
			_ = json.NewEncoder(w).Encode(map[string]any{"period": "today", "agents": []any{}})
		case "/v1/magpie/quotas":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data": []map[string]any{
					{
						// Account #1 tripped BOTH 5h (30m reset) and weekly (5d reset) -> cannot recover until longReset!
						"provider":     "codex",
						"name":         "ChatGPT #1",
						"kind":         "subscription",
						"pin":          "codex/1",
						"lastServedAt": time.Now().UTC().Format(time.RFC3339),
						"windows": []map[string]any{
							{"name": "5 hours", "used": 85, "remaining": 15, "resetsAt": shortReset.Format(time.RFC3339)},
							{"name": "weekly", "used": 92, "remaining": 8, "resetsAt": longReset.Format(time.RFC3339)},
						},
					},
					{
						// Account #2 has 0% used, BUT has an auth error -> must NOT count as healthy failover capacity!
						"provider": "codex",
						"name":     "ChatGPT #2 (expired)",
						"kind":     "subscription",
						"pin":      "codex/2",
						"error":    "oauth token expired",
						"windows": []map[string]any{
							{"name": "5 hours", "used": 0, "remaining": 100, "resetsAt": shortReset.Format(time.RFC3339)},
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)

	svc := llm.New(s, config.LLMConfig{
		Enabled:  true,
		Provider: "magpie",
		BaseURL:  ts.URL + "/v1",
		APIKey:   "magpie",
		Model:    "auto/gpt-6-luna",
		Limits: config.LLMLimitsConfig{
			Enabled:         true,
			Window:          "off",
			StopAtWindowPct: 80,
		},
	})
	_, askErr := svc.Ask(ctx, "Should trip despite errored account #2", mem.ID)
	var berr *llm.BudgetExceededError
	if !errors.As(askErr, &berr) {
		t.Fatalf("expected BudgetExceededError when healthy account #1 is >=80%% and account #2 has error, got %v", askErr)
	}
	if !berr.ResetsAt.Equal(longReset) {
		t.Fatalf("expected account recovery at max tripped window %v, got %v", longReset, berr.ResetsAt)
	}
}
