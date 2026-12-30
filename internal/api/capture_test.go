package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/api"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestCaptureConversationEndpoint(t *testing.T) {
	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srvPG.Stop)

	ctx := context.Background()
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	t.Cleanup(cleanup)

	s := store.New(pool, "capture-api-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	cfg := config.Default()
	cfg.HomeDir = t.TempDir()
	imp := importers.NewManager(s, cfg.Sources)
	llmSvc := llm.New(s, cfg.LLM)
	httpSrv := api.New(cfg, s, imp, llmSvc, "16.15")
	ts := httptest.NewServer(httpSrv.Handler())
	t.Cleanup(ts.Close)

	payload := map[string]any{
		"thread_id":   "magpie-opencode-sess1",
		"source_kind": "magpie",
		"title":       "Verify closure capture",
		"workspace":   "/Users/dev/RepoMagpie",
		"metadata": map[string]any{
			"agent":    "opencode",
			"protocol": "chat",
		},
		"messages": []map[string]any{
			{"role": "user", "content": "How should magpie capture non-watched sessions?"},
			{
				"role":    "assistant",
				"content": "",
				"tool_calls": []map[string]any{
					{"id": "call-1", "name": "read_file", "arguments": map[string]any{"path": "README.md"}},
				},
			},
			{"role": "tool", "tool_call_id": "call-1", "name": "read_file", "content": "SmashMem M0/E/D"},
			{"role": "assistant", "content": "Ingest directly into M0 projections and Layer-E hypergraph via POST /api/v1/threads/capture."},
		},
	}
	raw, _ := json.Marshal(payload)

	// 1. First capture persists M0 + E + sm_threads.
	resp, err := http.Post(ts.URL+"/api/v1/threads/capture", "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("POST /api/v1/threads/capture: %v", err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	var out1 struct {
		ThreadID string `json:"thread_id"`
		Imported bool   `json:"imported"`
		Skipped  bool   `json:"skipped"`
		Turns    int    `json:"turns"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out1); err != nil {
		t.Fatalf("decode capture response: %v", err)
	}
	resp.Body.Close()
	if !out1.Imported || out1.Skipped || out1.Turns != 4 {
		t.Fatalf("expected imported=true turns=4, got %+v", out1)
	}
	if out1.ThreadID != "magpie:magpie-opencode-sess1" {
		t.Fatalf("expected canonical prefixed thread_id magpie:magpie-opencode-sess1, got %q", out1.ThreadID)
	}
	thDetailResp, err := http.Get(ts.URL + "/api/v1/threads/" + out1.ThreadID)
	if err != nil {
		t.Fatalf("GET /api/v1/threads/%s: %v", out1.ThreadID, err)
	}
	thDetailResp.Body.Close()
	if thDetailResp.StatusCode != 200 {
		t.Fatalf("expected captured thread detail 200 at %s, got %d", out1.ThreadID, thDetailResp.StatusCode)
	}

	// Secret-bearing direct HTTP capture must be skipped safely!
	secRaw, _ := json.Marshal(map[string]any{
		"thread_id":   "magpie-secret-1",
		"source_kind": "magpie",
		"workspace":   "/Users/dev/RepoMagpie",
		"messages": []map[string]any{
			{"role": "user", "content": "Deploy with OPENAI_API_KEY=sk-1234567890abcdef123456"},
			{"role": "assistant", "content": "Done."},
		},
	})
	secResp, err := http.Post(ts.URL+"/api/v1/threads/capture", "application/json", bytes.NewReader(secRaw))
	if err != nil {
		t.Fatal(err)
	}
	var secOut struct {
		Imported bool `json:"imported"`
		Skipped  bool `json:"skipped"`
	}
	_ = json.NewDecoder(secResp.Body).Decode(&secOut)
	secResp.Body.Close()
	if secOut.Imported || !secOut.Skipped {
		t.Fatalf("expected secret-bearing capture to be skipped, got %+v", secOut)
	}

	// 2. Identical replay is deduplicated via content hash cursor (skipped=true).
	resp2, err := http.Post(ts.URL+"/api/v1/threads/capture", "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	var out2 struct {
		Imported bool `json:"imported"`
		Skipped  bool `json:"skipped"`
	}
	_ = json.NewDecoder(resp2.Body).Decode(&out2)
	resp2.Body.Close()
	if out2.Imported || !out2.Skipped {
		t.Fatalf("expected duplicate replay to skip, got %+v", out2)
	}

	// 3. M0 FTS scoped to workspace finds the captured session projection!
	m0Res, err := s.SearchM0Paged(ctx, store.M0SearchRequest{
		Query:     "hypergraph",
		Workspace: "/Users/dev/RepoMagpie",
	})
	if err != nil {
		t.Fatalf("SearchM0Paged: %v", err)
	}
	if len(m0Res.Hits) == 0 {
		t.Fatalf("expected M0 projection hit from captured Magpie conversation")
	}
}
