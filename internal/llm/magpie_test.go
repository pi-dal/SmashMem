package llm_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestMagpieDiscoveryAndWorkingMemorySynthesis(t *testing.T) {
	// 1. Mock local Magpie gateway serving /v1/models and /v1/chat/completions
	gotAuth := ""
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"id": "auto/gpt-5.4-mini", "display_name": "GPT-5.4 mini"},
					{"id": "auto/claude-haiku-4-5", "display_name": "Claude Haiku 4.5"},
				},
			})
		case "/v1/chat/completions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{
					{"message": map[string]any{"content": "# Working Memory\n\nSynthesized via Magpie gateway."}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)

	// Point SMASHMEM_MAGPIE_GATEWAY to a temp gateway.json using [::]:<port> format like real Magpie
	port := strings.TrimPrefix(ts.URL, "http://127.0.0.1:")
	gwPath := filepath.Join(t.TempDir(), "gateway.json")
	if err := os.WriteFile(gwPath, []byte(`{"addr":"[::]:`+port+`","version":"0.1.6649"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SMASHMEM_MAGPIE_GATEWAY", gwPath)

	ctx := context.Background()
	st := llm.DiscoverMagpie(ctx)
	if !st.Detected || !st.Reachable || st.Version != "0.1.6649" {
		t.Fatalf("expected detected+reachable Magpie gateway, got %+v", st)
	}
	if st.DefaultModel != "auto/gpt-5.4-mini" || st.ModelCount != 2 {
		t.Fatalf("unexpected default model/count: %+v", st)
	}

	// 2. Verify Hybrid LLM Service calls Magpie gateway seamlessly with zero external API key.
	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srvPG.Stop)
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)

	s := store.New(pool, "magpie-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	svc := llm.New(s, config.LLMConfig{
		Enabled:  true,
		Provider: "magpie",
		BaseURL:  st.BaseURL,
		Model:    st.DefaultModel,
	})
	wm, err := svc.RefreshWorkingMemory(ctx, "2026-12-24")
	if err != nil {
		t.Fatalf("RefreshWorkingMemory via Magpie: %v", err)
	}
	if wm.Source != "llm_brief" || !strings.Contains(wm.Content, "Synthesized via Magpie") {
		t.Fatalf("expected llm_brief from Magpie, got source=%s content=%q", wm.Source, wm.Content)
	}
	if gotAuth != "Bearer magpie" {
		t.Fatalf("expected default Bearer magpie header, got %q", gotAuth)
	}
}

// Reproduces Bug #8 (data race on concurrent UpdateConfig + Status) and Bug #2b (withdrawn memory sent to LLM SuggestLinks).
func TestCorrectnessBug8ConcurrentConfigRaceAndBug2bWithdrawnPromptLeak(t *testing.T) {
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

	s := store.New(pool, "llm-correctness")
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var capturedPrompts []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		mu.Lock()
		capturedPrompts = append(capturedPrompts, string(raw))
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": "[]"}}},
		})
	}))
	t.Cleanup(ts.Close)

	svc := llm.New(s, config.LLMConfig{Enabled: true, Provider: "magpie", BaseURL: ts.URL, Model: "auto/gpt-5.4-mini"})

	// Bug #8: Concurrent UpdateConfig and Status must be race-free
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			for range 50 {
				svc.UpdateConfig(config.LLMConfig{Enabled: idx%2 == 0, BaseURL: ts.URL, Model: "m"})
			}
		}(i)
		go func() {
			defer wg.Done()
			for range 50 {
				_ = svc.Status()
			}
		}()
	}
	wg.Wait()

	// Restore enabled config & test Bug #2b: SuggestLinks must NEVER send withdrawn memory content to LLM
	svc.UpdateConfig(config.LLMConfig{Enabled: true, Provider: "magpie", BaseURL: ts.URL, Model: "auto/gpt-5.4-mini"})
	canary := "WITHDRAWN_LLM_CANARY_7731"
	_ = s.PG().PutSource(ctx, s.Scope(), "src-llm-wd", []byte(canary))
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "proj-llm-wd", Source: "src-llm-wd", Start: 0, End: len(canary), Body: canary})
	_, err = s.AddMemory(ctx, store.AddMemoryInput{Doc: "mem-wd-llm", Body: canary, ProjectionID: "proj-llm-wd"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PG().WithdrawSource(ctx, s.Scope(), "src-llm-wd"); err != nil {
		t.Fatal(err)
	}
	mNormal, err := s.AddMemory(ctx, store.AddMemoryInput{Doc: "mem-normal-llm", Title: "Normal", Body: "Ordinary visible memory"})
	if err != nil {
		t.Fatal(err)
	}
	answer, err := svc.Ask(ctx, "What is visible?")
	if err != nil || answer != "[]" {
		t.Fatalf("ask: %q %v", answer, err)
	}
	mu.Lock()
	if len(capturedPrompts) != 1 || !strings.Contains(capturedPrompts[0], "Ordinary visible memory") {
		t.Error("no visible memory in answer context")
	}
	mu.Unlock()
	t.Run("selected dependency closure", func(t *testing.T) {
		seed, err := s.AddMemory(ctx, store.AddMemoryInput{Doc: "seed", Title: "Dependent title", Body: "Selected seed"})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.PG().PutSource(ctx, s.Scope(), "dep-s", []byte("evidence")); err != nil {
			t.Fatal(err)
		}
		if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "dep-p", Source: "dep-s", Start: 0, End: 8, Body: "evidence"}); err != nil {
			t.Fatal(err)
		}
		dep, err := s.AddMemory(ctx, store.AddMemoryInput{Doc: "dep", Body: "Dependency body", ProjectionID: "dep-p"})
		if err != nil {
			t.Fatal(err)
		}
		seed, err = s.LinkMemories(ctx, seed.Doc, pgstore.Requires, dep.Doc)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Ask(ctx, "why?", seed.ID); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		last := capturedPrompts[len(capturedPrompts)-1]
		n := len(capturedPrompts)
		mu.Unlock()
		if strings.Contains(last, "Ordinary visible memory") || !strings.Contains(last, "Dependency body") || !strings.Contains(last, seed.ID) {
			t.Error("prompt must contain only the pinned seed and its closure")
		}
		if err := s.PG().WithdrawSource(ctx, s.Scope(), "dep-s"); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Ask(ctx, "why?", seed.ID); err == nil {
			t.Error("question bypassed withheld dependency")
		}
		if _, err := svc.SuggestLinks(ctx, seed.Doc); err == nil {
			t.Error("link suggestion accepted withheld source dependencies")
		}
		mu.Lock()
		if len(capturedPrompts) != n {
			t.Error("contacted provider despite withheld dependency")
		}
		mu.Unlock()
		if _, err := s.AddMemory(ctx, store.AddMemoryInput{Doc: "safe", Body: "Independent candidate"}); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.SuggestLinks(ctx, mNormal.Doc); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.RefreshWorkingMemory(ctx, "2026-01-01"); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(capturedPrompts) < n+2 {
			t.Error("independent candidates should remain available")
		}
		for _, prompt := range capturedPrompts[n:] {
			if strings.Contains(prompt, "Dependent title") || strings.Contains(prompt, "Selected seed") {
				t.Error("unverified dependent memory sent by automatic feature")
			}
		}
	})
	svc.UpdateConfig(config.LLMConfig{})
	if _, err := svc.Ask(ctx, "offline"); err == nil {
		t.Error("no provider should not produce an answer")
	}
	svc.UpdateConfig(config.LLMConfig{Enabled: true, Provider: "magpie", BaseURL: ts.URL, Model: "auto/gpt-5.4-mini"})
	if _, err := svc.SuggestLinks(ctx, mNormal.Doc); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, p := range capturedPrompts {
		if strings.Contains(p, canary) {
			t.Fatalf("Bug #2b: withdrawn memory canary leaked into LLM prompt: %s", p)
		}
	}
}
