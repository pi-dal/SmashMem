package llm_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
