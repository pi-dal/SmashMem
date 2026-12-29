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

func TestSmash43EndToEndRESTAndMCPFlow(t *testing.T) {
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

	s := store.New(pool, "e2e-43")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	tmp := t.TempDir()
	piDir := filepath.Join(tmp, "pi")
	if err := os.MkdirAll(piDir, 0o755); err != nil {
		t.Fatal(err)
	}

	piFixture := strings.Join([]string{
		`{"type":"session","version":3,"id":"pi-e2e-43","timestamp":"2026-12-28T10:00:00Z","cwd":"/Users/private_owner/SecretWorkspace/SmashMem"}`,
		`{"type":"usage","id":"u_warm","parentId":null,"kind":"cache_warm","provider":"anthropic","model":"claude","usage":{}}`,
		`{"type":"message","id":"e1","parentId":"u_warm","message":{"role":"user","content":[{"type":"text","text":"Rotate snapshot credentials on vault-db"}]}}`,
		`{"type":"message","id":"e2","parentId":"e1","message":{"role":"assistant","content":[{"type":"toolCall","id":"tc_fail","name":"rotate_creds","arguments":{"cluster":"vault-db"}}]}}`,
		`{"type":"message","id":"e3","parentId":"e2","message":{"role":"toolResult","toolCallId":"tc_fail","toolName":"rotate_creds","isError":true,"content":[{"type":"text","text":"ERROR: sealed standby lock active on vault-db"}]}}`,
		`{"type":"message","id":"e4","parentId":"e1","message":{"role":"assistant","content":[{"type":"toolCall","id":"tc_unseal","name":"check_unseal","arguments":{"cluster":"vault-db"}}]}}`,
		`{"type":"message","id":"e5","parentId":"e4","message":{"role":"toolResult","toolCallId":"tc_unseal","toolName":"check_unseal","isError":false,"content":[{"type":"text","text":"STANDBY_UNSEALED_READY on vault-db"}]}}`,
		`{"type":"message","id":"e6","parentId":"e5","message":{"role":"assistant","content":[{"type":"toolCall","id":"tc_ok","name":"rotate_creds","arguments":{"cluster":"vault-db"}}]}}`,
		`{"type":"message","id":"e7","parentId":"e6","message":{"role":"toolResult","toolCallId":"tc_ok","toolName":"rotate_creds","isError":false,"content":[{"type":"text","text":"PASS rotate_creds succeeded on vault-db"}]}}`,
		`{"type":"message","id":"e8","parentId":"e7","message":{"role":"assistant","content":[{"type":"text","text":"Decision: Always verify STANDBY_UNSEALED_READY on vault-db before running rotate_creds in /Users/private_owner/SecretWorkspace/SmashMem/ops/rotate.sh."}]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(piDir, "e2e.jsonl"), []byte(piFixture), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.HomeDir = tmp
	cfg.Sources = config.SourcesConfig{PiDir: piDir}
	imp := importers.NewManager(s, cfg.Sources)
	llmSvc := llm.New(s, cfg.LLM)
	httpSrv := api.New(cfg, s, imp, llmSvc, "16.15")
	ts := httptest.NewServer(httpSrv.Handler())
	t.Cleanup(ts.Close)

	postJSON := func(path string, payload any) (int, []byte) {
		t.Helper()
		b, _ := json.Marshal(payload)
		resp, err := http.Post(ts.URL+path, "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return resp.StatusCode, buf.Bytes()
	}

	// 1. Import Pi session over HTTP API
	code, body := postJSON("/api/v1/import", map[string]any{"source": "pi", "limit": 10})
	if code != 200 || !strings.Contains(string(body), `"imported":1`) {
		t.Fatalf("POST /api/v1/import: code=%d body=%s", code, string(body))
	}

	// 2. Distill thread over HTTP API -> must emit contrastive learning draft + decision conclusion without local paths
	code, body = postJSON("/api/v1/llm/distill/pi:pi-e2e-43", map[string]any{})
	if code != 200 {
		t.Fatalf("POST distill: code=%d body=%s", code, string(body))
	}
	if strings.Contains(string(body), "/Users/private_owner") {
		t.Fatalf("distill HTTP response leaked local filesystem path: %s", string(body))
	}
	var distillResp struct {
		Proposals []store.Proposal `json:"proposals"`
	}
	if err := json.Unmarshal(body, &distillResp); err != nil || len(distillResp.Proposals) == 0 {
		t.Fatalf("decode distill proposals: len=%d err=%v body=%s", len(distillResp.Proposals), err, string(body))
	}

	// Approve proposals over HTTP API
	var approvedDocs []string
	for _, p := range distillResp.Proposals {
		c2, b2 := postJSON("/api/v1/proposals/"+p.ProposalID+"/resolve", map[string]any{"approve": true})
		if c2 != 200 {
			t.Fatalf("resolve proposal %s: code=%d body=%s", p.ProposalID, c2, string(b2))
		}
		var res struct {
			Memory *store.Memory `json:"memory"`
		}
		_ = json.Unmarshal(b2, &res)
		if res.Memory != nil {
			approvedDocs = append(approvedDocs, res.Memory.Doc)
		}
	}
	if len(approvedDocs) == 0 {
		t.Fatalf("expected >=1 approved memory doc")
	}

	// 3. Record 3 zero-yield FeedbackEvents on the first distilled draft via MCP HTTP (/mcp) -> verify SelectInlineContext demotes it!
	targetDraftDoc := approvedDocs[0]
	for i := 1; i <= 3; i++ {
		mcpCall := map[string]any{
			"jsonrpc": "2.0",
			"id":      i,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "memory_feedback",
				"arguments": map[string]any{
					"outcome":        "completed",
					"delivered_docs": []string{targetDraftDoc},
					"trace_id":       "recall-e2e-" + string(rune('0'+i)),
				},
			},
		}
		mc, mb := postJSON("/mcp", mcpCall)
		if mc != 200 || strings.Contains(string(mb), `"isError":true`) {
			t.Fatalf("MCP memory_feedback #%d failed: code=%d body=%s", i, mc, string(mb))
		}
	}

	icCode, icBody := postJSON("/api/v1/memories/inline-context", map[string]any{
		"query":                       "Summarize all vault-db rotation sessions",
		"min_deliveries_for_demotion": 3,
	})
	if icCode != 200 {
		t.Fatalf("POST /api/v1/memories/inline-context: code=%d body=%s", icCode, string(icBody))
	}
	var icRes store.InlineContextResult
	if err := json.Unmarshal(icBody, &icRes); err != nil {
		t.Fatal(err)
	}
	if len(icRes.DemotedLowYieldDocs) == 0 || icRes.DemotedLowYieldDocs[0] != targetDraftDoc {
		t.Fatalf("expected %s in DemotedLowYieldDocs via REST inline-context, got %+v", targetDraftDoc, icRes)
	}

	// 4. Seed root + 2 supplements and compact via REST /api/v1/memories/{doc}/compact-supplements
	_, bRoot := postJSON("/api/v1/memories", map[string]any{"doc": "mem-e2e-root", "body": "Base vault-db rotation window: Sunday 02:00 UTC."})
	_ = bRoot
	postJSON("/api/v1/memories", map[string]any{"doc": "mem-e2e-s1", "body": "Condition: pause batch jobs first."})
	postJSON("/api/v1/memories", map[string]any{"doc": "mem-e2e-s2", "body": "Omission: skip dr-region standby during drills."})
	postJSON("/api/v1/memories/mem-e2e-s1/links", map[string]any{"kind": "supplements", "dst_doc": "mem-e2e-root"})
	postJSON("/api/v1/memories/mem-e2e-s2/links", map[string]any{"kind": "supplements", "dst_doc": "mem-e2e-root"})

	ccCode, ccBody := postJSON("/api/v1/memories/mem-e2e-root/compact-supplements", map[string]any{
		"compacted_doc":   "mem-e2e-compacted",
		"max_supplements": 1,
	})
	if ccCode != 200 {
		t.Fatalf("POST compact-supplements: code=%d body=%s", ccCode, string(ccBody))
	}
	var ccRes store.CompactSupplementsResult
	if err := json.Unmarshal(ccBody, &ccRes); err != nil || !ccRes.Compacted || ccRes.Memory == nil {
		t.Fatalf("expected Compacted=true via REST, got res=%+v err=%v body=%s", ccRes, err, string(ccBody))
	}
}
