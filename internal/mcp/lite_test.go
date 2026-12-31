package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/mcp"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestLiteMCPProfileAndCompactTools(t *testing.T) {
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

	s := store.New(pool, "mcp-lite-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	cfg := config.Default()
	imp := importers.NewManager(s, cfg.Sources)
	llmSvc := llm.New(s, cfg.LLM)

	liteSrv := mcp.New(s, imp, llmSvc)
	fullSrv := mcp.NewWithProfile(s, imp, llmSvc, mcp.ProfileFull)

	callRPC := func(srv *mcp.Server, method string, params any) (string, map[string]any) {
		t.Helper()
		reqObj := map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  method,
			"params":  params,
		}
		b, _ := json.Marshal(reqObj)
		var out bytes.Buffer
		if err := srv.ServeStdio(ctx, bytes.NewReader(append(b, '\n')), &out); err != nil {
			t.Fatalf("ServeStdio %s: %v", method, err)
		}
		var parsed map[string]any
		if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
			t.Fatalf("unmarshal rpc %s: %v (%s)", method, err, out.String())
		}
		return out.String(), parsed
	}

	callToolText := func(srv *mcp.Server, name string, args map[string]any) string {
		t.Helper()
		_, resp := callRPC(srv, "tools/call", map[string]any{
			"name":      name,
			"arguments": args,
		})
		res, _ := resp["result"].(map[string]any)
		if isErr, _ := res["isError"].(bool); isErr {
			t.Fatalf("tool %s returned error: %+v", name, res)
		}
		content, _ := res["content"].([]any)
		if len(content) == 0 {
			t.Fatalf("tool %s returned empty content", name)
		}
		first, _ := content[0].(map[string]any)
		txt, _ := first["text"].(string)
		return txt
	}

	// 1. Default Lite tools/list has strictly 4 tools and compact schema (< 3600 bytes).
	rawList, listResp := callRPC(liteSrv, "tools/list", map[string]any{})
	resMap := listResp["result"].(map[string]any)
	tools := resMap["tools"].([]any)
	if len(tools) != 4 {
		t.Fatalf("expected strictly 4 tools in ProfileLite, got %d: %s", len(tools), rawList)
	}
	if len(rawList) > 3600 {
		t.Fatalf("expected compact tools/list (< 3600 bytes), got %d bytes", len(rawList))
	}
	wantNames := map[string]bool{
		"smash_recall":   true,
		"smash_raw":      true,
		"smash_trace":    true,
		"smash_remember": true,
	}
	for _, item := range tools {
		tm := item.(map[string]any)
		name := tm["name"].(string)
		if !wantNames[name] {
			t.Fatalf("unexpected tool %q in ProfileLite", name)
		}
	}

	// 2. Full profile retains >= 25 tools (and HTTP ?profile=full override works on liteSrv).
	_, fullListResp := callRPC(fullSrv, "tools/list", map[string]any{})
	fullTools := fullListResp["result"].(map[string]any)["tools"].([]any)
	if len(fullTools) < 25 {
		t.Fatalf("expected >= 25 tools in ProfileFull, got %d", len(fullTools))
	}

	req := httptest.NewRequest(http.MethodPost, "/mcp?profile=full", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	rec := httptest.NewRecorder()
	liteSrv.HandleHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), "query_closure_sql") {
		t.Fatalf("expected ?profile=full on HandleHTTP to expose full tools, got %s", rec.Body.String())
	}

	// 3. Seed two workspaces + M0 projections + smash_remember + smash_recall closure check.
	wsA := "/Users/dev/RepoA"
	wsB := "/Users/dev/RepoB"
	longBodyA := "alpha_protocol_key " + strings.Repeat("详细设计约束说明-", 30) + "VERBATIM_TAIL_MARKER"
	if err := s.PG().PutSource(ctx, s.Scope(), "src-a", []byte(longBodyA)); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
		ID: "proj-a", Source: "src-a", Start: 0, End: len(longBodyA), Body: longBodyA, BranchState: pgstore.BranchActive,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertThread(ctx, store.Thread{
		ThreadID: "th-a", SourceKind: "claude", SourceID: "src-a", SessionID: "sess-a",
		Title: "RepoA Architecture", Workspace: wsA, TurnCount: 2, ArtifactCount: 2,
		StartedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	// Remember base + dependent memory in RepoA, and an unrelated memory in RepoB.
	remBase := callToolText(liteSrv, "smash_remember", map[string]any{
		"action":    "add",
		"doc":       "mem-base",
		"title":     "Base Isolation Rule",
		"body":      "alpha_protocol_key requires repeatable read snapshot",
		"unit_type": "decision",
		"workspace": wsA,
	})
	if !strings.Contains(remBase, "mem-base") {
		t.Fatalf("unexpected smash_remember output: %s", remBase)
	}

	callToolText(liteSrv, "smash_remember", map[string]any{
		"action":    "add",
		"doc":       "mem-child",
		"title":     "Child Delivery Rule",
		"body":      "alpha_protocol_key child secret body payload",
		"unit_type": "decision",
		"workspace": wsA,
		"link_kind": "requires",
		"dst_doc":   "mem-base",
	})
	callToolText(liteSrv, "smash_remember", map[string]any{
		"action":    "add",
		"doc":       "mem-other-ws",
		"title":     "RepoB Leak Candidate",
		"body":      "alpha_protocol_key unrelated RepoB secret",
		"unit_type": "fact",
		"workspace": wsB,
	})

	// Recall scoped to wsA: returns RepoA memories with closure status, excludes RepoB, and has no verbose Receipt JSON!
	recallTxt := callToolText(liteSrv, "smash_recall", map[string]any{
		"query":     "alpha_protocol_key",
		"workspace": wsA,
	})
	if strings.Contains(recallTxt, "mem-other-ws") || strings.Contains(recallTxt, "RepoB") {
		t.Fatalf("RepoB memory leaked into RepoA smash_recall: %s", recallTxt)
	}
	if !strings.Contains(recallTxt, "mem-child") || !strings.Contains(recallTxt, "mem-base") {
		t.Fatalf("expected mem-child and dependency mem-base in smash_recall: %s", recallTxt)
	}
	if strings.Contains(recallTxt, `"projection_sources"`) {
		t.Fatalf("expected compact text output, got raw JSON dump: %s", recallTxt)
	}

	// Withdraw required dependency mem-base -> smash_recall must NOT leak mem-child's body!
	callToolText(liteSrv, "smash_remember", map[string]any{
		"action": "withdraw",
		"doc":    "mem-base",
	})
	recallAfterWithdraw := callToolText(liteSrv, "smash_recall", map[string]any{
		"query":     "alpha_protocol_key",
		"workspace": wsA,
	})
	if strings.Contains(recallAfterWithdraw, "child secret body payload") {
		t.Fatalf("fail-closed violation: withheld dependent memory leaked body after dependency withdrawal: %s", recallAfterWithdraw)
	}
	if !strings.Contains(recallAfterWithdraw, "withheld") {
		t.Fatalf("expected withheld indicator for broken dependency closure, got: %s", recallAfterWithdraw)
	}

	// 4. smash_raw defaults to excerpt (omitting VERBATIM_TAIL_MARKER) and respects verbatim=true.
	rawExcerpt := callToolText(liteSrv, "smash_raw", map[string]any{
		"query":     "alpha_protocol_key",
		"workspace": wsA,
	})
	if !strings.Contains(rawExcerpt, "proj-a") || strings.Contains(rawExcerpt, "VERBATIM_TAIL_MARKER") {
		t.Fatalf("expected truncated excerpt for proj-a, got: %s", rawExcerpt)
	}
	if strings.Contains(rawExcerpt, `"authorized_match_turns"`) {
		t.Fatalf("expected compact text without PagedSearchReceipt JSON, got: %s", rawExcerpt)
	}
	rawFull := callToolText(liteSrv, "smash_raw", map[string]any{
		"query":     "alpha_protocol_key",
		"workspace": wsA,
		"verbatim":  true,
	})
	if !strings.Contains(rawFull, "VERBATIM_TAIL_MARKER") {
		t.Fatalf("expected full body when verbatim=true, got: %s", rawFull)
	}

	// 5. smash_trace inspects closure and history cleanly.
	traceClosure := callToolText(liteSrv, "smash_trace", map[string]any{
		"target": "mem-child",
		"mode":   "closure",
	})
	if !strings.Contains(traceClosure, "withheld") {
		t.Fatalf("expected withheld closure details in smash_trace, got: %s", traceClosure)
	}
	traceHist := callToolText(liteSrv, "smash_trace", map[string]any{
		"target": "mem-base",
		"mode":   "history",
	})
	if !strings.Contains(traceHist, "withdrawn") {
		t.Fatalf("expected withdrawn revision in smash_trace history, got: %s", traceHist)
	}
	if strings.Contains(traceHist, "repeatable read snapshot") {
		t.Fatalf("withdrawn doc history leaked prior revision body: %s", traceHist)
	}
	childHist := callToolText(liteSrv, "smash_trace", map[string]any{
		"target": "mem-child",
		"mode":   "history",
	})
	if strings.Contains(childHist, "child secret body payload") {
		t.Fatalf("withheld dependent history leaked body after dependency withdrawal: %s", childHist)
	}
	gotBase, err := s.GetMemory(ctx, "mem-base", 0, "e1")
	if err != nil {
		t.Fatalf("GetMemory withdrawn mem-base: %v", err)
	}
	if gotBase.Visible || gotBase.Body != "" {
		t.Fatalf("expected withdrawn head revision GetMemory to be redacted/not visible, got %+v", gotBase)
	}
}

func TestSmashRecallCompactMicroIndex(t *testing.T) {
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

	s := store.New(pool, "mcp-compact-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	cfg := config.Default()
	imp := importers.NewManager(s, cfg.Sources)
	llmSvc := llm.New(s, cfg.LLM)
	liteSrv := mcp.New(s, imp, llmSvc)

	callRPC := func(method string, params any) (string, map[string]any) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  method,
			"params":  params,
		})
		var out bytes.Buffer
		if err := liteSrv.ServeStdio(ctx, bytes.NewReader(append(b, '\n')), &out); err != nil {
			t.Fatalf("ServeStdio %s: %v", method, err)
		}
		var parsed map[string]any
		if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
			t.Fatalf("unmarshal rpc %s: %v (%s)", method, err, out.String())
		}
		return out.String(), parsed
	}

	callToolText := func(name string, args map[string]any) string {
		t.Helper()
		_, resp := callRPC("tools/call", map[string]any{
			"name":      name,
			"arguments": args,
		})
		res, _ := resp["result"].(map[string]any)
		if isErr, _ := res["isError"].(bool); isErr {
			t.Fatalf("tool %s returned error: %+v", name, res)
		}
		content, _ := res["content"].([]any)
		first, _ := content[0].(map[string]any)
		return first["text"].(string)
	}

	// 1. Schema exposes boolean "compact" on smash_recall while keeping tools/list < 3600 bytes.
	rawList, listResp := callRPC("tools/list", map[string]any{})
	if len(rawList) > 3600 {
		t.Fatalf("expected compact tools/list (< 3600 bytes), got %d bytes", len(rawList))
	}
	var recallSchema map[string]any
	for _, item := range listResp["result"].(map[string]any)["tools"].([]any) {
		tm := item.(map[string]any)
		if tm["name"] == "smash_recall" {
			recallSchema = tm["inputSchema"].(map[string]any)["properties"].(map[string]any)
		}
	}
	compactProp, ok := recallSchema["compact"].(map[string]any)
	if !ok || compactProp["type"] != "boolean" {
		t.Fatalf("expected boolean 'compact' property on smash_recall schema, got %+v", recallSchema["compact"])
	}
	if desc, _ := compactProp["description"].(string); !strings.Contains(desc, "session-start micro-briefing") {
		t.Fatalf("unexpected compact description: %q", desc)
	}

	ws := "/Users/dev/CompactRepo"

	// 2. Seed older Tier-1 memories (procedure, preference, decision) then newer Tier-2 memories (fact, insight, plan, fact),
	// plus a broken-closure Tier-1 memory that depends on a withdrawn base.
	callToolText("smash_remember", map[string]any{
		"action":    "add",
		"doc":       "mem-dep-base",
		"title":     "Withdrawn Base",
		"body":      "Base prerequisite that will be withdrawn",
		"unit_type": "decision",
		"workspace": ws,
	})
	callToolText("smash_remember", map[string]any{
		"action":    "add",
		"doc":       "mem-proc",
		"title":     "Run Race Detector",
		"body":      "Always run go test -race ./internal/mcp ./internal/agentkit before finishing changes in this repository so concurrency regressions never ship.",
		"unit_type": "procedure",
		"workspace": ws,
	})
	// Same title and body -> should NOT duplicate "Title — Body".
	callToolText("smash_remember", map[string]any{
		"action":    "add",
		"doc":       "mem-pref",
		"title":     "Prefer pnpm for all Node.js package operations in this monorepo",
		"body":      "Prefer pnpm for all Node.js package operations in this monorepo",
		"unit_type": "preference",
		"workspace": ws,
	})
	callToolText("smash_remember", map[string]any{
		"action":    "add",
		"doc":       "mem-dec",
		"title":     "Fail-Closed Delivery",
		"body":      "Enforce Cl_T dependency closure verification on every recall path",
		"unit_type": "decision",
		"workspace": ws,
	})
	// Dependent Tier-1 decision whose dependency we will withdraw.
	callToolText("smash_remember", map[string]any{
		"action":    "add",
		"doc":       "mem-withheld-dec",
		"title":     "Secret Dependent Decision",
		"body":      "TOP_SECRET_DEPENDENT_PAYLOAD must never appear when base is withdrawn",
		"unit_type": "decision",
		"workspace": ws,
		"link_kind": "requires",
		"dst_doc":   "mem-dep-base",
	})
	callToolText("smash_remember", map[string]any{
		"action": "withdraw",
		"doc":    "mem-dep-base",
	})

	// Add 4 newer Tier-2 memories so a naive limit=3 query without wider pool + tier sort would miss Tier-1!
	for _, item := range []struct{ doc, ut, title, body string }{
		{"mem-fact-1", "fact", "Port Fact", "Default HTTP port is 14343"},
		{"mem-ins-1", "insight", "Pool Sizing", "Connection pool contention drops below 8 workers"},
		{"mem-plan-1", "plan", "Next Milestone", "Ship session-start micro-briefing"},
		{"mem-fact-2", "fact", "Schema Scope", "Default scope string is default"},
	} {
		callToolText("smash_remember", map[string]any{
			"action":    "add",
			"doc":       item.doc,
			"title":     item.title,
			"body":      item.body,
			"unit_type": item.ut,
			"workspace": ws,
		})
	}

	// Request compact=true with limit=4:
	// Should omit mem-withheld-dec (no withheld noise, no secret leak), surface all 3 healthy Tier-1 memories first
	// (preserving relative order: mem-dec, mem-pref, mem-proc), and fill the 4th slot with the top Tier-2 memory (mem-fact-2).
	compactOut := callToolText("smash_recall", map[string]any{
		"workspace": ws,
		"limit":     4,
		"compact":   true,
	})
	lines := strings.Split(compactOut, "\n")
	if len(lines) != 5 {
		t.Fatalf("expected header + 4 ultra-compact lines (5 lines total), got %d:\n%s", len(lines), compactOut)
	}
	if !strings.HasPrefix(lines[0], "[smash_recall] 4 memories (workspace=") {
		t.Fatalf("unexpected header line: %q", lines[0])
	}
	if strings.Contains(compactOut, "withheld") || strings.Contains(compactOut, "mem-withheld-dec") || strings.Contains(compactOut, "TOP_SECRET_DEPENDENT_PAYLOAD") {
		t.Fatalf("compact mode must silently omit withheld closures without leaking or emitting noise:\n%s", compactOut)
	}

	// Verify Tier-1 ordering before Tier-2 and relative order within Tier-1 (mem-dec, mem-pref, mem-proc, then mem-fact-2).
	wantOrder := []string{
		"- mem-dec [decision] Fail-Closed Delivery — Enforce Cl_T dependency closure verification on every recall path",
		"- mem-pref [preference] Prefer pnpm for all Node.js package operations in this monorepo",
		"- mem-proc [procedure] Run Race Detector — ",
		"- mem-fact-2 [fact] Schema Scope — Default scope string is default",
	}
	for i, prefix := range wantOrder {
		if !strings.HasPrefix(lines[i+1], prefix) {
			t.Fatalf("line %d mismatch:\n got: %q\nwant prefix: %q\nfull:\n%s", i+1, lines[i+1], prefix, compactOut)
		}
	}
	// Verify mem-pref did not repeat title — body.
	if strings.Contains(lines[2], " — ") {
		t.Fatalf("expected identical Title and Body not to repeat with ' — ', got: %q", lines[2])
	}
	// Verify long body on mem-proc was truncated cleanly onto 1 compact line (<= ~125 runes).
	if !strings.HasSuffix(lines[3], "…") || len([]rune(lines[3])) > 125 {
		t.Fatalf("expected mem-proc line to be compact and truncated (~110 chars), got (%d runes): %q", len([]rune(lines[3])), lines[3])
	}

	// 3. When ALL candidates in a workspace have broken/withheld closures, compact=true returns "[smash_recall] 0 memories (...)".
	wsBroken := "/Users/dev/BrokenOnlyRepo"
	callToolText("smash_remember", map[string]any{
		"action":    "add",
		"doc":       "mem-b-base",
		"title":     "Base",
		"body":      "Will be withdrawn",
		"unit_type": "decision",
		"workspace": wsBroken,
	})
	callToolText("smash_remember", map[string]any{
		"action":    "add",
		"doc":       "mem-b-child",
		"title":     "Broken Child",
		"body":      "Depends on withdrawn base",
		"unit_type": "decision",
		"workspace": wsBroken,
		"link_kind": "requires",
		"dst_doc":   "mem-b-base",
	})
	callToolText("smash_remember", map[string]any{
		"action": "withdraw",
		"doc":    "mem-b-base",
	})
	brokenCompact := callToolText("smash_recall", map[string]any{
		"workspace": wsBroken,
		"compact":   true,
	})
	if !strings.HasPrefix(brokenCompact, "[smash_recall] 0 memories (workspace=") || strings.Contains(brokenCompact, "\n") {
		t.Fatalf("expected silent '[smash_recall] 0 memories (...)' when all candidates are withheld, got:\n%s", brokenCompact)
	}
}
