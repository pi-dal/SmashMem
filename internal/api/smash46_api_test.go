package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/api"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/mcp"
	"github.com/pi-dal/smashmem/internal/store"
)

func newSmash46TestServer(t *testing.T) (context.Context, *store.Store, *api.Server, *httptest.Server, *api.Client) {
	t.Helper()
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

	s := store.New(pool, "api-46")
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

	return ctx, s, httpSrv, ts, api.NewClient(ts.URL, ts.Client())
}

func appendProj(t *testing.T, ctx context.Context, s *store.Store, srcID, projID, body string, isMeta bool, branchState string) {
	t.Helper()
	if branchState == "" {
		branchState = pgstore.BranchActive
	}
	raw := []byte(body)
	if err := s.PG().PutSource(ctx, s.Scope(), srcID, raw); err != nil {
		t.Fatalf("PutSource(%s): %v", srcID, err)
	}
	if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
		ID:          projID,
		Source:      srcID,
		Start:       0,
		End:         len(raw),
		Body:        body,
		IsMeta:      isMeta,
		BranchState: branchState,
	}); err != nil {
		t.Fatalf("PutProjection(%s): %v", projID, err)
	}
}

func callMCPTool(t *testing.T, url, name string, args map[string]any) (bool, string) {
	t.Helper()
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	}
	b, _ := json.Marshal(payload)
	resp, err := http.Post(url+"/mcp", "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatalf("POST /mcp %s: %v", name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("POST /mcp %s: status=%d", name, resp.StatusCode)
	}
	var out struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode mcp %s: %v", name, err)
	}
	if out.Error != nil {
		return true, out.Error.Message
	}
	if len(out.Result.Content) == 0 {
		return out.Result.IsError, ""
	}
	return out.Result.IsError, out.Result.Content[0].Text
}

func TestSmash46OpenAPIAndMCPToolSchemas(t *testing.T) {
	_, s, _, ts, _ := newSmash46TestServer(t)

	// OpenAPI 3.1 spec checks
	resp, err := http.Get(ts.URL + "/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	rawSpec := new(bytes.Buffer)
	_, _ = rawSpec.ReadFrom(resp.Body)
	specText := rawSpec.String()
	for _, want := range []string{
		"/api/v1/m0/search",
		"/api/v1/graph/closure-sql",
		"/api/v1/graph/backtrace",
		"/api/v1/threads/{id}/contrasts",
		`"delta_spine"`,
		`"atif"`,
	} {
		if !strings.Contains(specText, want) {
			t.Fatalf("OpenAPI spec missing %s", want)
		}
	}

	// MCP tools/list checks: /mcp is Lite (4 tools), /mcp/full exposes full SMASH #46 toolset
	mcpReq := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
	liteResp, err := http.Post(ts.URL+"/mcp", "application/json", strings.NewReader(mcpReq))
	if err != nil {
		t.Fatal(err)
	}
	liteRaw := new(bytes.Buffer)
	_, _ = liteRaw.ReadFrom(liteResp.Body)
	liteResp.Body.Close()
	for _, want := range []string{"smash_recall", "smash_raw", "smash_trace", "smash_remember"} {
		if !strings.Contains(liteRaw.String(), want) {
			t.Fatalf("Lite MCP tools/list missing %s", want)
		}
	}

	mResp, err := http.Post(ts.URL+"/mcp/full", "application/json", strings.NewReader(mcpReq))
	if err != nil {
		t.Fatal(err)
	}
	defer mResp.Body.Close()
	rawTools := new(bytes.Buffer)
	_, _ = rawTools.ReadFrom(mResp.Body)
	toolsText := rawTools.String()
	for _, want := range []string{
		"m0_search_paged",
		"query_closure_sql",
		"backtrace_hierarchical",
		"thread_rewound_contrasts",
		`"delta_spine"`,
		"atif",
	} {
		if !strings.Contains(toolsText, want) {
			t.Fatalf("Full MCP tools/list missing %s", want)
		}
	}

	// Stdio Full MCP tools/list sanity
	mcpSrv := mcp.NewWithProfile(s, importers.NewManager(s, config.Default().Sources), llm.New(s, config.Default().LLM), mcp.ProfileFull)
	var out bytes.Buffer
	if err := mcpSrv.ServeStdio(context.Background(), strings.NewReader(mcpReq+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "query_closure_sql") {
		t.Fatalf("stdio tools/list missing query_closure_sql")
	}
}

func TestSmash46M0SearchClosureSQLBacktraceContrastsAndDeltaSpine(t *testing.T) {
	ctx, s, _, ts, client := newSmash46TestServer(t)

	// 1. Seed M0 projections: active CJK long body, active normal, is_meta, inactive, excluded self-source.
	longActive := "quorum_lease_token 中文校验记录 " + strings.Repeat("验证节点一致性状态-", 40) + "TAIL_SECRET_MARKER"
	appendProj(t, ctx, s, "src-act-1", "p-act-1", longActive, false, pgstore.BranchActive)
	appendProj(t, ctx, s, "src-act-2", "p-act-2", "quorum_lease_token second active projection", false, pgstore.BranchActive)
	appendProj(t, ctx, s, "src-meta", "p-meta", "quorum_lease_token META_HIDDEN_CONTROL_PLANE", true, pgstore.BranchActive)
	appendProj(t, ctx, s, "src-inact", "p-inact", "quorum_lease_token INACTIVE_REWOUND_BRANCH", false, pgstore.BranchInactive)
	appendProj(t, ctx, s, "src-self", "p-self", "quorum_lease_token SELF_SESSION_ECHO", false, pgstore.BranchActive)

	// Excerpt mode (default) excludes meta, inactive, and self before LIMIT; truncates rune-safely.
	page1, err := client.SearchM0Paged(ctx, store.M0SearchRequest{
		Query:           "quorum_lease_token",
		Limit:           1,
		ExcludeSourceID: "src-self",
		DisclosureMode:  "excerpt",
		ExcerptBytes:    120,
	})
	if err != nil {
		t.Fatalf("SearchM0Paged page1: %v", err)
	}
	if len(page1.Hits) != 1 || page1.NextCursor == "" || page1.DisclosureMode != "excerpt" {
		t.Fatalf("expected 1 hit + cursor in excerpt mode, got hits=%d next=%q mode=%q", len(page1.Hits), page1.NextCursor, page1.DisclosureMode)
	}
	if !utf8.ValidString(page1.Hits[0].Body) {
		t.Fatalf("excerpt hit body is not valid UTF-8: %q", page1.Hits[0].Body)
	}
	if strings.Contains(page1.Hits[0].Body, "META_HIDDEN_CONTROL_PLANE") || strings.Contains(page1.Hits[0].Body, "INACTIVE_REWOUND_BRANCH") || strings.Contains(page1.Hits[0].Body, "SELF_SESSION_ECHO") {
		t.Fatalf("pre-LIMIT gating leaked disallowed hit: %q", page1.Hits[0].Body)
	}
	if strings.Contains(page1.Hits[0].Body, "TAIL_SECRET_MARKER") {
		t.Fatalf("excerpt mode leaked full verbatim tail: %q", page1.Hits[0].Body)
	}

	// Cross-option cursor replay MUST fail closed with HTTP 400.
	_, err = client.SearchM0Paged(ctx, store.M0SearchRequest{
		Query:           "quorum_lease_token",
		Limit:           1,
		Cursor:          page1.NextCursor,
		IncludeMeta:     true, // changed option!
		ExcludeSourceID: "src-self",
	})
	var apiErr *api.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 400 {
		t.Fatalf("expected HTTP 400 on cross-option cursor replay, got %v", err)
	}

	// Verbatim mode returns full body for page1 hit.
	verb, err := client.SearchM0Paged(ctx, store.M0SearchRequest{
		Query:           "TAIL_SECRET_MARKER",
		Limit:           5,
		ExcludeSourceID: "src-self",
		DisclosureMode:  "verbatim",
	})
	if err != nil || len(verb.Hits) != 1 || !strings.Contains(verb.Hits[0].Body, "TAIL_SECRET_MARKER") {
		t.Fatalf("verbatim SearchM0Paged failed: err=%v hits=%+v", err, verb.Hits)
	}

	// MCP m0_search_paged matches pre-LIMIT behavior.
	isErr, text := callMCPTool(t, ts.URL, "m0_search_paged", map[string]any{
		"query":             "quorum_lease_token",
		"limit":             10,
		"exclude_source_id": "src-self",
	})
	if isErr || strings.Contains(text, "META_HIDDEN_CONTROL_PLANE") || strings.Contains(text, "INACTIVE_REWOUND_BRANCH") || strings.Contains(text, "SELF_SESSION_ECHO") {
		t.Fatalf("MCP m0_search_paged failed or leaked: isErr=%v text=%s", isErr, text)
	}

	// 2. Closure SQL tests (via client, HTTP, and MCP).
	if _, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:          "mem-sql-vis",
		Title:        "Visible Rule",
		Body:         "alpha beta replace-target rule",
		ProjectionID: "p-act-2",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:          "mem-sql-wd",
		Title:        "Withdrawn Rule",
		Body:         "SECRET_WITHDRAWN_SQL_TOKEN",
		ProjectionID: "p-act-2",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WithdrawMemory(ctx, "mem-sql-wd"); err != nil {
		t.Fatal(err)
	}

	// Empty SQL -> 400
	_, err = client.QueryClosureSQL(ctx, "   ")
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 400 {
		t.Fatalf("expected 400 on empty SQL, got %v", err)
	}

	// Unsafe ANSI comma-join -> 400
	_, err = client.QueryClosureSQL(ctx, "SELECT * FROM v_active_d, pm_entries")
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 400 {
		t.Fatalf("expected 400 on comma-join closure SQL, got %v", err)
	}

	// Safe replace() over v_active_d -> 200 and excludes withdrawn memory!
	sqlRes, err := client.QueryClosureSQL(ctx, "SELECT doc_id, replace(body, 'alpha', 'ALPHA') AS preview FROM v_active_d ORDER BY doc_id")
	if err != nil {
		t.Fatalf("QueryClosureSQL safe replace(): %v", err)
	}
	sqlRaw, _ := json.Marshal(sqlRes)
	if !strings.Contains(string(sqlRaw), "ALPHA beta") {
		t.Fatalf("expected replaced body in SQL result, got %s", string(sqlRaw))
	}
	if strings.Contains(string(sqlRaw), "SECRET_WITHDRAWN_SQL_TOKEN") {
		t.Fatalf("v_active_d leaked withdrawn memory: %s", string(sqlRaw))
	}

	// v_visible_m0 excludes is_meta and inactive projections!
	m0SQL, err := client.QueryClosureSQL(ctx, "SELECT projection_id, body FROM v_visible_m0")
	if err != nil {
		t.Fatalf("QueryClosureSQL v_visible_m0: %v", err)
	}
	m0Raw, _ := json.Marshal(m0SQL)
	if strings.Contains(string(m0Raw), "META_HIDDEN_CONTROL_PLANE") || strings.Contains(string(m0Raw), "INACTIVE_REWOUND_BRANCH") {
		t.Fatalf("v_visible_m0 leaked meta/inactive row: %s", string(m0Raw))
	}

	// MCP query_closure_sql rejects unsafe comma-join cleanly.
	isErr, text = callMCPTool(t, ts.URL, "query_closure_sql", map[string]any{
		"sql": "SELECT * FROM v_active_d, pm_entries",
	})
	if !isErr {
		t.Fatalf("expected MCP query_closure_sql to reject unsafe comma-join, got text=%s", text)
	}

	// 3. Delta-Spine (<= 3.2 KiB) via POST /api/v1/memories/inline-context.
	for i := 0; i < 6; i++ {
		if _, err := s.AddMemory(ctx, store.AddMemoryInput{
			Doc:          "mem-spine-" + string(rune('a'+i)),
			Title:        "Spine Item",
			Body:         strings.Repeat("general-note-", 70),
			ProjectionID: "p-act-2",
		}); err != nil {
			t.Fatal(err)
		}
	}
	icBody, _ := json.Marshal(store.InlineContextRequest{DeltaSpine: true})
	icResp, err := http.Post(ts.URL+"/api/v1/memories/inline-context", "application/json", bytes.NewReader(icBody))
	if err != nil || icResp.StatusCode != 200 {
		t.Fatalf("inline-context delta_spine failed: resp=%v err=%v", icResp, err)
	}
	var icRes store.InlineContextResult
	if err := json.NewDecoder(icResp.Body).Decode(&icRes); err != nil {
		t.Fatal(err)
	}
	icResp.Body.Close()
	if icRes.BudgetBytes > 3200 || icRes.UsedBytes > 3200 {
		t.Fatalf("delta_spine exceeded 3200 B cap: budget=%d used=%d", icRes.BudgetBytes, icRes.UsedBytes)
	}

	// 4. Hierarchical Backtrace (parent -> child subagent) + fail-closed 409 on 1-byte leaf drift.
	parentSrc := "src-parent-bt"
	childSrc := "src-child-bt"
	pParts := []string{"parent task dispatch\n", "PARENT_SUMMARY_OUTPUT_SECRET\n"}
	pRaw := []byte(strings.Join(pParts, ""))
	if err := s.PG().PutSource(ctx, s.Scope(), parentSrc, pRaw); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
		ID: "p-parent-q", Source: parentSrc, Start: 0, End: len(pParts[0]), Body: pParts[0], BranchState: pgstore.BranchActive,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
		ID: "p-parent-out", Source: parentSrc, Start: len(pParts[0]), End: len(pRaw), Body: pParts[1], BranchState: pgstore.BranchActive,
	}); err != nil {
		t.Fatal(err)
	}
	appendProj(t, ctx, s, childSrc, "p-child-leaf", "CHILD_VERIFIED_FACT_42", false, pgstore.BranchActive)

	parentSess := "sess-parent-bt"
	childSess := "sess-child-bt"
	for _, a := range []pgstore.HGArtifact{
		{ID: "a_q", Kind: pgstore.HGMessage, Step: 0, Body: "parent task dispatch", ProjectionID: "p-parent-q"},
		{ID: "a_call", Kind: pgstore.HGToolCall, Step: 1, Body: "spawn_subagent child", Entities: []string{"child"}},
		{ID: "a_ret", Kind: pgstore.HGToolReturn, Step: 1, Body: "subagent completed", Entities: []string{"child"}},
		{ID: "a_out", Kind: pgstore.HGMessage, Step: 2, Body: "PARENT_SUMMARY_OUTPUT_SECRET", ProjectionID: "p-parent-out"},
	} {
		if err := s.PG().PutArtifact(ctx, s.Scope(), parentSess, a); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), parentSess, pgstore.Hyperedge{
		ID: "h_p1", Step: 1, Vis: []string{"a_q"}, Out: []string{"a_call"},
		FnEdges: []pgstore.FnEdge{{CallID: "a_call", ReturnID: "a_ret"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), parentSess, pgstore.Hyperedge{
		ID: "h_p2", Step: 2, Vis: []string{"a_q", "a_call", "a_ret"}, Out: []string{"a_out"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().PutArtifact(ctx, s.Scope(), childSess, pgstore.HGArtifact{
		ID: "c_fact", Kind: pgstore.HGMessage, Step: 0, Body: "CHILD_VERIFIED_FACT_42", ProjectionID: "p-child-leaf", Entities: []string{"child"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().PutArtifact(ctx, s.Scope(), childSess, pgstore.HGArtifact{
		ID: "c_leaf", Kind: pgstore.HGMessage, Step: 1, Body: "CHILD_TERMINAL_SUMMARY", Entities: []string{"child"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), childSess, pgstore.Hyperedge{
		ID: "h_c0", Step: 0, Out: []string{"c_fact"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), childSess, pgstore.Hyperedge{
		ID: "h_c1", Step: 1, Vis: []string{"c_fact"}, Out: []string{"c_leaf"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().AppendDelegation(ctx, s.Scope(), pgstore.Delegation{
		ParentSessionID: parentSess,
		ParentCallID:    "a_call",
		ParentReturnID:  "a_ret",
		ChildSessionID:  childSess,
		ChildTerminalID: "c_leaf",
	}); err != nil {
		t.Fatal(err)
	}

	// Missing required fields -> 400
	_, err = client.BacktraceSession(ctx, store.BacktraceRequest{SessionID: parentSess})
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 400 {
		t.Fatalf("expected 400 on missing output_artifact_id, got %v", err)
	}

	btRes, err := client.BacktraceSession(ctx, store.BacktraceRequest{
		SessionID:          parentSess,
		OutputArtifactID:   "a_out",
		ByteBudget:         24576,
		MaxDelegationDepth: 4,
	})
	if err != nil {
		t.Fatalf("BacktraceSession valid: %v", err)
	}
	if len(btRes.Hierarchical.Children) != 1 || btRes.Hierarchical.Children[0].ChildSessionID != childSess {
		t.Fatalf("expected 1 child backtrace result for %s, got %+v", childSess, btRes.Hierarchical.Children)
	}

	// MCP backtrace_hierarchical succeeds before drift.
	isErr, text = callMCPTool(t, ts.URL, "backtrace_hierarchical", map[string]any{
		"session_id":         parentSess,
		"output_artifact_id": "a_out",
	})
	if isErr || !strings.Contains(text, "CHILD_VERIFIED_FACT_42") {
		t.Fatalf("MCP backtrace_hierarchical failed: isErr=%v text=%s", isErr, text)
	}

	// 1-byte mutation on child leaf source -> MUST fail closed with HTTP 409 and ZERO leaked bytes!
	if _, err := s.DB().Exec(ctx, `UPDATE pm_sources SET body = $3 WHERE scope=$1 AND source_id=$2`,
		s.Scope(), childSrc, []byte("X"+string("CHILD_VERIFIED_FACT_42"[1:]))); err != nil {
		t.Fatal(err)
	}
	_, err = client.BacktraceSession(ctx, store.BacktraceRequest{
		SessionID:        parentSess,
		OutputArtifactID: "a_out",
	})
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 409 {
		t.Fatalf("expected HTTP 409 fail-closed on drifted child leaf, got %v", err)
	}
	if strings.Contains(apiErr.Message, "PARENT_SUMMARY_OUTPUT_SECRET") || strings.Contains(apiErr.Message, "CHILD_VERIFIED_FACT_42") {
		t.Fatalf("409 withheld error leaked artifact bytes: %s", apiErr.Message)
	}
	isErr, text = callMCPTool(t, ts.URL, "backtrace_hierarchical", map[string]any{
		"session_id":         parentSess,
		"output_artifact_id": "a_out",
	})
	if !isErr || strings.Contains(text, "PARENT_SUMMARY_OUTPUT_SECRET") || strings.Contains(text, "CHILD_VERIFIED_FACT_42") {
		t.Fatalf("MCP backtrace_hierarchical did not fail closed without leakage: isErr=%v text=%s", isErr, text)
	}

	// 5. Rewound branch contrasts endpoint + MCP tool.
	rewoundSrc := "src-rewound-api"
	rwParts := []string{
		"shared pre-fork context\n",
		"abandoned wrong approach\n",
		"adopted safe approach\n",
	}
	rwRaw := []byte(strings.Join(rwParts, ""))
	if err := s.PG().PutSource(ctx, s.Scope(), rewoundSrc, rwRaw); err != nil {
		t.Fatal(err)
	}
	putSliceProj := func(projID string, start, end int, branchState string) {
		t.Helper()
		if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
			ID:          projID,
			Source:      rewoundSrc,
			Start:       start,
			End:         end,
			Body:        string(rwRaw[start:end]),
			BranchState: branchState,
		}); err != nil {
			t.Fatal(err)
		}
	}
	rwOff1 := len(rwParts[0])
	rwOff2 := rwOff1 + len(rwParts[1])
	rwOff3 := rwOff2 + len(rwParts[2])
	putSliceProj("p-rw-0", 0, rwOff1, pgstore.BranchActive)
	putSliceProj("p-rw-bad", rwOff1, rwOff2, pgstore.BranchInactive)
	putSliceProj("p-rw-good", rwOff2, rwOff3, pgstore.BranchActive)
	rwSess := "sess-rewound-api"
	for _, a := range []pgstore.HGArtifact{
		{ID: "rw_0", Kind: pgstore.HGMessage, Step: 0, Body: "shared pre-fork context", ProjectionID: "p-rw-0"},
		{ID: "rw_bad", Kind: pgstore.HGMessage, Step: 1, Body: "abandoned wrong approach", ProjectionID: "p-rw-bad"},
		{ID: "rw_good", Kind: pgstore.HGMessage, Step: 1, Body: "adopted safe approach", ProjectionID: "p-rw-good"},
	} {
		if err := s.PG().PutArtifact(ctx, s.Scope(), rwSess, a); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), rwSess, pgstore.Hyperedge{
		ID: "h_rw0", Step: 0, Out: []string{"rw_0"}, BranchState: pgstore.BranchActive,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), rwSess, pgstore.Hyperedge{
		ID: "h_rw_inact", Step: 1, Vis: []string{"rw_0"}, Out: []string{"rw_bad"}, BranchState: pgstore.BranchInactive,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), rwSess, pgstore.Hyperedge{
		ID: "h_rw_act", Step: 1, Vis: []string{"rw_0"}, Out: []string{"rw_good"}, BranchState: pgstore.BranchActive,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertThread(ctx, store.Thread{
		ThreadID:   "atif:rw-api",
		SourceKind: "atif",
		SourceID:   rewoundSrc,
		SessionID:  rwSess,
		Title:      "Rewound API Test",
	}); err != nil {
		t.Fatal(err)
	}

	contrasts, err := client.ThreadRewoundContrasts(ctx, "atif:rw-api")
	if err != nil {
		t.Fatalf("ThreadRewoundContrasts: %v", err)
	}
	if len(contrasts) != 1 || contrasts[0].InactiveEdgeID != "h_rw_inact" || contrasts[0].ActiveEdgeID != "h_rw_act" {
		t.Fatalf("unexpected contrasts: %+v", contrasts)
	}

	isErr, text = callMCPTool(t, ts.URL, "thread_rewound_contrasts", map[string]any{"thread_id": "atif:rw-api"})
	if isErr || !strings.Contains(text, "h_rw_inact") || !strings.Contains(text, "h_rw_act") {
		t.Fatalf("MCP thread_rewound_contrasts failed: isErr=%v text=%s", isErr, text)
	}

	// Thread with NO rewound branch returns non-null empty JSON array.
	if err := s.UpsertThread(ctx, store.Thread{
		ThreadID:   "atif:no-rw",
		SourceKind: "atif",
		SourceID:   parentSrc,
		SessionID:  parentSess,
		Title:      "Linear API Test",
	}); err != nil {
		t.Fatal(err)
	}
	r2, err := http.Get(ts.URL + "/api/v1/threads/atif:no-rw/contrasts")
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Body.Close()
	buf := new(bytes.Buffer)
	_, _ = buf.ReadFrom(r2.Body)
	if r2.StatusCode != 200 || !strings.Contains(buf.String(), `"contrasts":[]`) {
		t.Fatalf("expected 200 with empty contrasts array, got code=%d body=%s", r2.StatusCode, buf.String())
	}
}
