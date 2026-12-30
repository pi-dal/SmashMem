package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/api"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/mcp"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestHTTPAPIAndDualMCPTransports(t *testing.T) {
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

	s := store.New(pool, "api-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	cfg := config.Default()
	cfg.HomeDir = t.TempDir()
	cfg.Sync.RemoteToken = "private-sync-secret"
	imp := importers.NewManager(s, cfg.Sources)
	llmSvc := llm.New(s, cfg.LLM)
	httpSrv := api.New(cfg, s, imp, llmSvc, "16.15")
	ts := httptest.NewServer(httpSrv.Handler())
	t.Cleanup(ts.Close)

	t.Run("settings redact sync token", func(t *testing.T) {
		r, err := http.Get(ts.URL + "/api/v1/config")
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var settings config.Config
		if err := json.NewDecoder(r.Body).Decode(&settings); err != nil || settings.Sync.RemoteToken != "********" {
			t.Error("settings must return a placeholder for a configured token")
		}
	})
	t.Run("ask requires explicit consent", func(t *testing.T) {
		r, err := http.Post(ts.URL+"/api/v1/llm/ask", "application/json", strings.NewReader(`{"question":"anything"}`))
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var result struct{ Error string }
		if err := json.NewDecoder(r.Body).Decode(&result); err != nil || r.StatusCode != 400 || !strings.Contains(result.Error, "include_recent") {
			t.Error("expected explicit consent check")
		}
	})
	t.Run("graph focus beats recency", func(t *testing.T) {
		for _, id := range []string{"older", "newer"} {
			if _, err := s.AddMemory(ctx, store.AddMemoryInput{Doc: id, Body: "Test " + id}); err != nil {
				t.Fatal(err)
			}
		}
		r, err := http.Get(ts.URL + "/api/v1/graph/layers?limit=1&focus=D:older")
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var g store.ThreeLayerGraph
		if err := json.NewDecoder(r.Body).Decode(&g); err != nil || len(g.Nodes) == 0 || g.Nodes[0].ID != "D:older" {
			t.Errorf("missing selected older memory: %+v", g.Nodes)
		}
	})
	// 1. OpenAPI 3.1 + /docs HTML explorer
	resp, err := http.Get(ts.URL + "/openapi.json")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /openapi.json failed: %v", err)
	}
	var spec map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&spec); err != nil {
		t.Fatalf("decode openapi: %v", err)
	}
	resp.Body.Close()
	if spec["openapi"] != "3.1.0" {
		t.Fatalf("expected openapi 3.1.0, got %v", spec["openapi"])
	}

	docsResp, err := http.Get(ts.URL + "/docs")
	if err != nil || docsResp.StatusCode != 200 {
		t.Fatalf("GET /docs failed: %v", err)
	}
	docsResp.Body.Close()

	// 2. Create workspace-scoped memories via REST API and verify workspace filtering
	addBody := `{"doc":"mem-api-1","title":"API Test Memory","body":"Use SMASH three-layer graph","unit_type":"decision","labels":["smash","api"],"workspace":"/Users/dev/RepoAlpha"}`
	postResp, err := http.Post(ts.URL+"/api/v1/memories", "application/json", strings.NewReader(addBody))
	if err != nil || postResp.StatusCode != 201 {
		t.Fatalf("POST /api/v1/memories failed: status=%v err=%v", postResp.StatusCode, err)
	}
	postResp.Body.Close()

	wsMemResp, err := http.Get(ts.URL + "/api/v1/memories?workspace=/Users/dev/RepoAlpha")
	if err != nil || wsMemResp.StatusCode != 200 {
		t.Fatalf("GET /api/v1/memories?workspace failed: %v", err)
	}
	var wsMemOut struct {
		Memories []store.Memory `json:"memories"`
		Total    int            `json:"total"`
	}
	if err := json.NewDecoder(wsMemResp.Body).Decode(&wsMemOut); err != nil {
		t.Fatalf("decode workspace memories: %v", err)
	}
	wsMemResp.Body.Close()
	if wsMemOut.Total != 1 || wsMemOut.Memories[0].Doc != "mem-api-1" {
		t.Fatalf("expected strictly 1 workspace-filtered memory (mem-api-1), got total=%d %+v", wsMemOut.Total, wsMemOut.Memories)
	}

	// 3. Query Three-Layer Graph via REST API
	gResp, err := http.Get(ts.URL + "/api/v1/graph/layers")
	if err != nil || gResp.StatusCode != 200 {
		t.Fatalf("GET /api/v1/graph/layers failed: %v", err)
	}
	var g store.ThreeLayerGraph
	if err := json.NewDecoder(gResp.Body).Decode(&g); err != nil {
		t.Fatalf("decode graph: %v", err)
	}
	gResp.Body.Close()
	if g.Counts["D"] != 3 || g.Counts["M0"] != 3 {
		t.Fatalf("expected D=3 M0=3 in graph, got %+v", g.Counts)
	}

	// 4. Refresh Working Memory (deterministic fallback offline)
	wmResp, err := http.Post(ts.URL+"/api/v1/working-memory/refresh", "application/json", strings.NewReader(`{}`))
	if err != nil || wmResp.StatusCode != 200 {
		t.Fatalf("POST /api/v1/working-memory/refresh failed: %v", err)
	}
	wmResp.Body.Close()

	// 5. Streamable HTTP MCP (/mcp defaults to 4-tool Lite profile; /mcp/full exposes full catalog)
	mcpReq := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
	mResp, err := http.Post(ts.URL+"/mcp", "application/json", strings.NewReader(mcpReq))
	if err != nil || mResp.StatusCode != 200 {
		t.Fatalf("POST /mcp failed: %v", err)
	}
	var mcpOut struct {
		Result struct {
			Tools []map[string]any `json:"tools"`
		} `json:"result"`
	}
	if err := json.NewDecoder(mResp.Body).Decode(&mcpOut); err != nil {
		t.Fatalf("decode mcp: %v", err)
	}
	mResp.Body.Close()
	if len(mcpOut.Result.Tools) != 4 {
		t.Fatalf("expected 4 Lite MCP tools on /mcp, got %d", len(mcpOut.Result.Tools))
	}

	fullResp, err := http.Post(ts.URL+"/mcp/full", "application/json", strings.NewReader(mcpReq))
	if err != nil || fullResp.StatusCode != 200 {
		t.Fatalf("POST /mcp/full failed: status=%v err=%v", fullResp.StatusCode, err)
	}
	var fullOut struct {
		Result struct {
			Tools []map[string]any `json:"tools"`
		} `json:"result"`
	}
	if err := json.NewDecoder(fullResp.Body).Decode(&fullOut); err != nil {
		t.Fatalf("decode /mcp/full: %v", err)
	}
	fullResp.Body.Close()
	if len(fullOut.Result.Tools) < 25 {
		t.Fatalf("expected >=25 Full MCP tools on /mcp/full, got %d", len(fullOut.Result.Tools))
	}

	// 6. Stdio MCP transport
	mcpSrv := mcp.New(s, imp, llmSvc)
	stdioIn := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"memory_search","arguments":{"query":"three-layer"}}}`,
	}, "\n") + "\n"
	var stdioOut bytes.Buffer
	if err := mcpSrv.ServeStdio(ctx, strings.NewReader(stdioIn), &stdioOut); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}
	if !strings.Contains(stdioOut.String(), "mem-api-1") {
		t.Fatalf("expected stdio MCP memory_search to return mem-api-1, got: %s", stdioOut.String())
	}

	// 7. Audit log recorded HTTP & MCP traffic
	auditResp, err := http.Get(ts.URL + "/api/v1/audit/requests")
	if err != nil || auditResp.StatusCode != 200 {
		t.Fatalf("GET /api/v1/audit/requests failed: %v", err)
	}
	var auditData struct {
		Requests []store.APIAuditEntry `json:"requests"`
	}
	_ = json.NewDecoder(auditResp.Body).Decode(&auditData)
	auditResp.Body.Close()
	if len(auditData.Requests) < 3 {
		t.Fatalf("expected >=3 audited requests, got %d", len(auditData.Requests))
	}
}
