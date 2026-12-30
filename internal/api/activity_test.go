package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/api"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestActivityHitsFromMCPAndThreadTraceEndpoint(t *testing.T) {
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

	s := store.New(pool, "api-activity-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	cfg := config.Default()
	cfg.Sources.PiDir = t.TempDir()
	imp := importers.NewManager(s, cfg.Sources)
	l := llm.New(s, cfg.LLM)
	httpSrv := httptest.NewServer(api.New(cfg, s, imp, l, "PostgreSQL 16").Handler())
	t.Cleanup(httpSrv.Close)

	// Seed a workspace memory and an active Codex thread in /work/proj.
	mem, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:       "mem-proj-1",
		Title:     "Use REPEATABLE READ",
		Body:      "All closure reads run under REPEATABLE READ snapshot isolation.",
		UnitType:  "decision",
		Workspace: "/work/proj",
		Origin:    "test",
	})
	if err != nil {
		t.Fatalf("AddMemory: %v", err)
	}
	raw := []byte("[user step=1] Implement query runner\n")
	_ = s.PG().PutSource(ctx, s.Scope(), "src-codex-1", raw)
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-cx-1", Source: "src-codex-1", Start: 0, End: len(raw), Body: string(raw)})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-codex-1", pgstore.HGArtifact{ID: "ax-1", Kind: pgstore.HGMessage, Step: 1, Body: "Implement query runner", ProjectionID: "p-cx-1"})
	_ = s.UpsertThread(ctx, store.Thread{
		ThreadID:      "codex-live-1",
		SourceKind:    "codex",
		SourceID:      "src-codex-1",
		SessionID:     "sess-codex-1",
		Title:         "Implement query runner",
		Workspace:     "/work/proj",
		TurnCount:     1,
		ArtifactCount: 1,
		StartedAt:     time.Now().UTC().Add(-time.Minute),
		UpdatedAt:     time.Now().UTC(),
	})

	// 1. Agent calls POST /mcp smash_recall with X-SmashMem-Agent: codex -> hits mem-proj-1
	mcpCall := func(headers map[string]string, name string, args map[string]any) {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": name, "arguments": args},
		})
		req, _ := http.NewRequest(http.MethodPost, httpSrv.URL+"/mcp", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /mcp: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("expected 200, got %d", resp.StatusCode)
		}
	}

	mcpCall(
		map[string]string{"X-SmashMem-Agent": "codex", "X-SmashMem-Transport": "mcp"},
		"smash_recall",
		map[string]any{"query": "REPEATABLE READ", "workspace": "/work/proj"},
	)

	// 2. Gateway recall checks an unmatched query -> 0-hit passthrough recorded
	mcpCall(
		map[string]string{"X-SmashMem-Agent": "claude", "X-SmashMem-Transport": "gateway"},
		"smash_recall",
		map[string]any{"query": "nonexistent css token", "workspace": "/work/proj"},
	)

	// 3. Query GET /api/v1/activity/hits
	resp, err := http.Get(httpSrv.URL + "/api/v1/activity/hits?limit=20&days=7")
	if err != nil {
		t.Fatalf("GET /api/v1/activity/hits: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200 from /api/v1/activity/hits, got %d", resp.StatusCode)
	}
	var feed store.AgentHitFeed
	if err := json.NewDecoder(resp.Body).Decode(&feed); err != nil {
		t.Fatalf("decode feed: %v", err)
	}
	if feed.Summary.Total < 2 || feed.Summary.VerifiedHits < 1 || feed.Summary.Passthroughs < 1 {
		t.Fatalf("unexpected feed summary: %+v", feed.Summary)
	}
	foundDoc := false
	for _, h := range feed.Hits {
		for _, d := range h.MatchedDocs {
			if d == mem.Doc {
				foundDoc = true
			}
		}
	}
	if !foundDoc {
		t.Fatalf("expected matched_docs to contain %s in %+v", mem.Doc, feed.Hits)
	}

	// 4. Query GET /api/v1/threads/codex-live-1 -> must include smash_hits correlated to the running trace!
	tResp, err := http.Get(httpSrv.URL + "/api/v1/threads/codex-live-1")
	if err != nil {
		t.Fatalf("GET thread detail: %v", err)
	}
	defer tResp.Body.Close()
	var detail struct {
		Thread    store.Thread     `json:"thread"`
		SmashHits []store.AgentHit `json:"smash_hits"`
	}
	if err := json.NewDecoder(tResp.Body).Decode(&detail); err != nil {
		t.Fatalf("decode thread detail: %v", err)
	}
	if len(detail.SmashHits) < 1 {
		t.Fatalf("expected smash_hits correlated to codex-live-1, got %+v", detail)
	}
	if detail.Thread.SmashCallCount < 1 {
		t.Fatalf("expected thread.smash_call_count >= 1, got %+v", detail.Thread)
	}
}

func TestActivityHitsFromCLIRESTAndNoDesktopUIPollingNoise(t *testing.T) {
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

	s := store.New(pool, "api-cli-activity-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	cfg := config.Default()
	cfg.Sources.PiDir = t.TempDir()
	imp := importers.NewManager(s, cfg.Sources)
	l := llm.New(s, cfg.LLM)
	httpSrv := httptest.NewServer(api.New(cfg, s, imp, l, "PostgreSQL 16").Handler())
	t.Cleanup(httpSrv.Close)

	_, err = s.AddMemory(ctx, store.AddMemoryInput{
		Doc:       "mem-pi-1",
		Title:     "v1.2.2 release note",
		Body:      "Shipped v1.2.2 notarized build via homebrew tap.",
		UnitType:  "fact",
		Workspace: "/Users/pi-dal",
		Origin:    "test",
	})
	if err != nil {
		t.Fatalf("AddMemory: %v", err)
	}

	doReq := func(method, path string, headers map[string]string, body any) int {
		t.Helper()
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req, err := http.NewRequest(method, httpSrv.URL+path, rdr)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	// 1. Desktop UI / internal requests WITHOUT X-SmashMem-Transport or X-SmashMem-Agent must NOT record hits.
	for _, p := range []string{"/api/v1/memories?limit=25", "/api/v1/threads?limit=25", "/api/v1/working-memory"} {
		if code := doReq(http.MethodGet, p, nil, nil); code != 200 {
			t.Fatalf("GET %s expected 200, got %d", p, code)
		}
	}
	feed0, err := s.ListAgentHits(ctx, store.AgentHitQuery{Days: 7, Limit: 20})
	if err != nil {
		t.Fatalf("ListAgentHits: %v", err)
	}
	if feed0.Summary.Total != 0 {
		t.Fatalf("expected 0 hits from Desktop UI polling, got %d: %+v", feed0.Summary.Total, feed0.Hits)
	}

	// 2. CLI & pi-smashmem requests WITH X-SmashMem-Transport / X-SmashMem-Agent MUST record hits (except /status and /api/v1/import).
	piHeaders := map[string]string{
		"X-SmashMem-Transport": "cli",
		"X-SmashMem-Agent":     "pi",
		"X-SmashMem-Session":   "01a2c770-88c3-7560-ba7d-8f3b839c1129",
		"X-SmashMem-Workspace": "/Users/pi-dal",
	}
	_ = doReq(http.MethodGet, "/status", piHeaders, nil)
	_ = doReq(http.MethodPost, "/api/v1/import", piHeaders, map[string]any{"source": "pi", "limit": 1})
	if code := doReq(http.MethodGet, "/api/v1/memories?q=v1.2.2&limit=8", piHeaders, nil); code != 200 {
		t.Fatalf("memories search code=%d", code)
	}
	if code := doReq(http.MethodGet, "/api/v1/threads?limit=80", piHeaders, nil); code != 200 {
		t.Fatalf("threads list code=%d", code)
	}
	if code := doReq(http.MethodGet, "/api/v1/working-memory", piHeaders, nil); code != 200 {
		t.Fatalf("working-memory code=%d", code)
	}
	if code := doReq(http.MethodPost, "/api/v1/graph/closure-sql", piHeaders, map[string]any{"sql": "SELECT doc_id FROM v_active_d LIMIT 5"}); code != 200 {
		t.Fatalf("closure-sql code=%d", code)
	}
	if code := doReq(http.MethodPost, "/api/v1/guard/check", map[string]string{
		"X-SmashMem-Transport": "pi-ext",
		"X-SmashMem-Agent":     "pi",
	}, map[string]any{
		"tools":      map[string]string{"bash": "write"},
		"ident_args": []string{"command"},
		"calls":      []map[string]any{{"tool": "bash", "args": map[string]any{"command": "rm -f tmp.txt"}}},
	}); code != 200 {
		t.Fatalf("guard/check code=%d", code)
	}

	feed1, err := s.ListAgentHits(ctx, store.AgentHitQuery{Days: 7, Agent: "pi", Limit: 20})
	if err != nil {
		t.Fatalf("ListAgentHits pi: %v", err)
	}
	if feed1.Summary.Total != 5 {
		t.Fatalf("expected 5 Pi hits (memories, threads, wm, closure-sql, guard; excluding /status & /import), got %d: %+v", feed1.Summary.Total, feed1.Hits)
	}
}
