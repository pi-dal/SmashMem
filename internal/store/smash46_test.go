package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/buildsense-ai/pledge-mem/core/knowledge"
	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestMigrateUpgradesPre46PMSchemaIdempotently(t *testing.T) {
	srv, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srv.Stop)

	ctx := context.Background()
	pool, cleanup, err := srv.Schema(ctx)
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	t.Cleanup(cleanup)

	// Bootstrap a pre-#46 pm_* schema by running the current schema and dropping the #46/#47 additions.
	pg := pgstore.New(pool)
	if err := pg.Migrate(ctx); err != nil {
		t.Fatalf("pg.Migrate: %v", err)
	}
	pre46 := `
		DROP VIEW IF EXISTS pm_projections_effective;
		DROP VIEW IF EXISTS pm_hg_artifacts_effective;
		DROP TABLE pm_hg_delegations;
		ALTER TABLE pm_projections DROP COLUMN is_meta;
		ALTER TABLE pm_projections DROP COLUMN branch_state;
		ALTER TABLE pm_hg_hyperedges DROP COLUMN branch_state;
	`
	if _, err := pool.Exec(ctx, pre46); err != nil {
		t.Fatalf("simulate pre-#46 schema: %v", err)
	}

	s := store.New(pool, "upgrade-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("first Migrate upgrade: %v", err)
	}
	// Second run must be strictly idempotent.
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate upgrade: %v", err)
	}

	// Verify columns exist with expected defaults.
	var colCount int
	err = pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM information_schema.columns
		WHERE table_schema = current_schema()
		  AND (
			(table_name = 'pm_projections' AND column_name IN ('is_meta', 'branch_state'))
			OR (table_name = 'pm_hg_hyperedges' AND column_name = 'branch_state')
		  )`).Scan(&colCount)
	if err != nil || colCount != 3 {
		t.Fatalf("upgraded columns count = %d, err=%v (want 3)", colCount, err)
	}

	// Verify trigger exists and blocks UPDATE / DELETE on pm_hg_delegations.
	var trigExists bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_trigger
			WHERE tgname = 'pm_hg_delegations_immutable'
			  AND tgrelid = 'pm_hg_delegations'::regclass
		)`).Scan(&trigExists); err != nil || !trigExists {
		t.Fatalf("pm_hg_delegations_immutable trigger missing: exists=%v err=%v", trigExists, err)
	}

	// Seed parent/child artifacts and verify immutability trigger rejects mutation.
	_ = s.PG().PutArtifact(ctx, s.Scope(), "p-sess", pgstore.HGArtifact{ID: "c1", Kind: pgstore.HGToolCall, Step: 1, Body: "delegate"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "p-sess", pgstore.HGArtifact{ID: "r1", Kind: pgstore.HGToolReturn, Step: 2, Body: "ok"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "c-sess", pgstore.HGArtifact{ID: "t1", Kind: pgstore.HGMessage, Step: 1, Body: "done"})
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), "p-sess", pgstore.Hyperedge{
		ID: "he1", Step: 1, Vis: []string{}, Out: []string{"c1"},
		FnEdges: []pgstore.FnEdge{{CallID: "c1", ReturnID: "r1"}},
	}); err != nil {
		t.Fatalf("AppendHyperedge parent: %v", err)
	}
	if err := s.PG().AppendDelegation(ctx, s.Scope(), pgstore.Delegation{
		ParentSessionID: "p-sess", ParentCallID: "c1", ParentReturnID: "r1",
		ChildSessionID: "c-sess", ChildTerminalID: "t1",
	}); err != nil {
		t.Fatalf("AppendDelegation: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE pm_hg_delegations SET child_terminal_id = 'x' WHERE scope=$1`, s.Scope()); err == nil {
		t.Fatal("expected UPDATE on pm_hg_delegations to be rejected by immutability trigger")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM pm_hg_delegations WHERE scope=$1`, s.Scope()); err == nil {
		t.Fatal("expected DELETE on pm_hg_delegations to be rejected by immutability trigger")
	}

	// Verify Stats exposes new fields cleanly.
	st, err := s.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if st.DelegationsE != 1 {
		t.Fatalf("Stats.DelegationsE = %d, want 1", st.DelegationsE)
	}
}

func TestSearchM0PagedPreLimitCursorDomainAndDisclosure(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	// Seed 4 sources: one meta, one inactive, one excluded self-session, and two valid active matches (including CJK).
	seed := func(srcID, projID, body string, isMeta bool, branchState string) {
		raw := []byte(body)
		if err := s.PG().PutSource(ctx, s.Scope(), srcID, raw); err != nil {
			t.Fatal(err)
		}
		if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
			ID: projID, Source: srcID, Start: 0, End: len(raw), Body: body,
			IsMeta: isMeta, BranchState: branchState,
		}); err != nil {
			t.Fatal(err)
		}
	}
	seed("src-meta", "p-meta", "alpha control plane boilerplate", true, "active")
	seed("src-inact", "p-inact", "alpha rewound branch attempt", false, "inactive")
	seed("src-self", "p-self", "alpha self session echo", false, "active")
	seed("src-ok-1", "p-ok-1", "alpha first valid record 中文测试数据内容"+strings.Repeat("甲", 150), false, "active")
	seed("src-ok-2", "p-ok-2", "alpha second valid record payload", false, "active")
	seed("src-ok-3", "p-ok-3", "alpha third valid record payload", false, "active")

	// Pre-LIMIT gating with Limit=2 must return a FULL page of 2 valid hits (p-ok-1, p-ok-2) with NextCursor.
	res1, err := s.SearchM0Paged(ctx, store.M0SearchRequest{
		Query:           "alpha",
		Limit:           2,
		ExcludeSourceID: "src-self",
		DisclosureMode:  "excerpt",
		ExcerptBytes:    60,
	})
	if err != nil {
		t.Fatalf("SearchM0Paged excerpt page 1: %v", err)
	}
	if len(res1.Hits) != 2 || res1.Hits[0].ProjectionID != "p-ok-1" || res1.Hits[1].ProjectionID != "p-ok-2" {
		t.Fatalf("expected full pre-LIMIT page [p-ok-1, p-ok-2], got %+v", res1.Hits)
	}
	if res1.NextCursor == "" || res1.DisclosureMode != "excerpt" {
		t.Fatalf("expected cursor and excerpt mode, got cursor=%q mode=%q", res1.NextCursor, res1.DisclosureMode)
	}
	if !utf8.ValidString(res1.Hits[0].Body) || len(res1.Hits[0].Body) > 60 {
		t.Fatalf("excerpt truncation violated UTF-8 validity or byte cap: len=%d valid=%v", len(res1.Hits[0].Body), utf8.ValidString(res1.Hits[0].Body))
	}
	if res1.Receipt.ReturnedExcerptCount != 2 || res1.Receipt.DeliveredVerbatimCount != 0 || len(res1.Receipt.RemainingUnreadTurns) != 2 {
		t.Fatalf("unexpected excerpt receipt: %+v", res1.Receipt)
	}

	// Cross-option cursor replay MUST fail closed.
	if _, err := s.SearchM0Paged(ctx, store.M0SearchRequest{
		Query:       "alpha",
		Limit:       2,
		Cursor:      res1.NextCursor,
		IncludeMeta: true,
	}); err == nil {
		t.Fatal("expected HMAC cursor replay with changed IncludeMeta to fail")
	}
	if _, err := s.SearchM0Paged(ctx, store.M0SearchRequest{
		Query:           "alpha",
		Limit:           2,
		Cursor:          res1.NextCursor,
		IncludeInactive: true,
	}); err == nil {
		t.Fatal("expected HMAC cursor replay with changed IncludeInactive to fail")
	}
	if _, err := s.SearchM0Paged(ctx, store.M0SearchRequest{
		Query:           "alpha",
		Limit:           2,
		Cursor:          res1.NextCursor,
		ExcludeSourceID: "other",
	}); err == nil {
		t.Fatal("expected HMAC cursor replay with changed ExcludeSourceID to fail")
	}

	// Valid continuation page returns p-ok-3 with empty NextCursor.
	res2, err := s.SearchM0Paged(ctx, store.M0SearchRequest{
		Query:           "alpha",
		Limit:           2,
		Cursor:          res1.NextCursor,
		ExcludeSourceID: "src-self",
		DisclosureMode:  "verbatim",
	})
	if err != nil {
		t.Fatalf("SearchM0Paged page 2: %v", err)
	}
	if len(res2.Hits) != 1 || res2.Hits[0].ProjectionID != "p-ok-3" || res2.NextCursor != "" {
		t.Fatalf("unexpected page 2: %+v next=%q", res2.Hits, res2.NextCursor)
	}

	// Single-page verbatim timeline scan marks exact total and zero remaining unread turns.
	tl, err := s.SearchM0Paged(ctx, store.M0SearchRequest{
		Limit:           10,
		ExcludeSourceID: "src-self",
		DisclosureMode:  "verbatim",
	})
	if err != nil {
		t.Fatalf("SearchM0Paged timeline verbatim: %v", err)
	}
	if len(tl.Hits) != 3 || tl.Receipt.DeliveredVerbatimCount != 3 || len(tl.Receipt.RemainingUnreadTurns) != 0 {
		t.Fatalf("unexpected verbatim timeline receipt: hits=%d receipt=%+v", len(tl.Hits), tl.Receipt)
	}
	if tl.Receipt.ExactTotalMatches == nil || *tl.Receipt.ExactTotalMatches != 3 {
		t.Fatalf("expected ExactTotalMatches=3, got %v", tl.Receipt.ExactTotalMatches)
	}

	// ActiveProjectionsM0 excludes meta and inactive projections.
	st, err := s.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.ProjectionsM0 != 6 || st.ActiveProjectionsM0 != 4 {
		t.Fatalf("expected ProjectionsM0=6 ActiveProjectionsM0=4, got %+v", st)
	}
}

func TestQueryClosureSQLValidationAndLeastPrivilegeGating(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	good, err := s.AddMemory(ctx, store.AddMemoryInput{Doc: "sql-good", Body: "banana healthy entry"})
	if err != nil {
		t.Fatal(err)
	}
	bad, err := s.AddMemory(ctx, store.AddMemoryInput{Doc: "sql-bad", Body: "secret faulted payload"})
	if err != nil {
		t.Fatal(err)
	}
	for _, src := range bad.ProjectionSources {
		if err := s.PG().WithdrawSource(ctx, s.Scope(), src); err != nil {
			t.Fatal(err)
		}
	}

	// Safe replace() over v_active_d MUST succeed and exclude the withdrawn entry.
	res, err := s.QueryClosureSQL(ctx, `SELECT doc_id, replace(body, 'banana', 'apple') AS rewritten FROM v_active_d ORDER BY doc_id`)
	if err != nil {
		t.Fatalf("QueryClosureSQL replace() failed: %v", err)
	}
	if res.RowCount != 1 || res.Rows[0]["doc_id"] != good.Doc || res.Rows[0]["rewritten"] != "apple healthy entry" {
		t.Fatalf("unexpected QueryClosureSQL result: %+v", res)
	}

	// v_visible_m0 must also exclude withdrawn sources.
	m0Res, err := s.QueryClosureSQL(ctx, `SELECT projection_id FROM v_visible_m0`)
	if err != nil {
		t.Fatalf("QueryClosureSQL v_visible_m0 failed: %v", err)
	}
	if m0Res.RowCount != len(good.Projections) {
		t.Fatalf("v_visible_m0 leaked withdrawn projection: got %d want %d", m0Res.RowCount, len(good.Projections))
	}

	// Security rejections.
	rejected := []string{
		`SELECT * FROM v_active_d, pm_entries`,
		`WITH v_active_d AS (SELECT 1 AS x) SELECT * FROM v_active_d`,
		`SELECT $$dollar$$ FROM v_active_d`,
		`SELECT doc_id FROM v_active_d FOR UPDATE`,
		`SELECT body FROM pm_entries`,
	}
	for _, q := range rejected {
		if _, err := s.QueryClosureSQL(ctx, q); err == nil {
			t.Errorf("expected QueryClosureSQL to reject unsafe query: %s", q)
		}
	}
}

func TestBacktraceSessionDelegationAndFailClosedLeafDrift(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	parentRaw := []byte("parent ask\nparent call delegate\nparent return summary\nparent final answer\n")
	childRaw := []byte("child prompt\nchild leaf secret evidence\n")
	if err := s.PG().PutSource(ctx, s.Scope(), "src-parent", parentRaw); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().PutSource(ctx, s.Scope(), "src-child", childRaw); err != nil {
		t.Fatal(err)
	}
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-parent", Source: "src-parent", Start: 0, End: len(parentRaw), Body: string(parentRaw)})
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-child", Source: "src-child", Start: 0, End: len(childRaw), Body: string(childRaw)})

	// Parent session hypergraph
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-parent", pgstore.HGArtifact{ID: "pq", Kind: pgstore.HGMessage, Step: 1, Body: "parent ask", ProjectionID: "p-parent"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-parent", pgstore.HGArtifact{ID: "pc", Kind: pgstore.HGToolCall, Step: 2, Body: "delegate subagent", ProjectionID: "p-parent"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-parent", pgstore.HGArtifact{ID: "pr", Kind: pgstore.HGToolReturn, Step: 3, Body: "subagent summary", ProjectionID: "p-parent"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-parent", pgstore.HGArtifact{ID: "pf", Kind: pgstore.HGMessage, Step: 4, Body: "parent final answer", ProjectionID: "p-parent"})
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), "sess-parent", pgstore.Hyperedge{
		ID: "phe1", Step: 2, Vis: []string{"pq"}, Out: []string{"pc"},
		FnEdges: []pgstore.FnEdge{{CallID: "pc", ReturnID: "pr"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), "sess-parent", pgstore.Hyperedge{
		ID: "phe2", Step: 4, Vis: []string{"pq", "pc", "pr"}, Out: []string{"pf"},
	}); err != nil {
		t.Fatal(err)
	}

	// Child session hypergraph
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-child", pgstore.HGArtifact{ID: "cq", Kind: pgstore.HGMessage, Step: 1, Body: "child prompt", ProjectionID: "p-child"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-child", pgstore.HGArtifact{ID: "ct", Kind: pgstore.HGMessage, Step: 2, Body: "child leaf secret evidence", ProjectionID: "p-child"})
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), "sess-child", pgstore.Hyperedge{
		ID: "che1", Step: 2, Vis: []string{"cq"}, Out: []string{"ct"},
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.PG().AppendDelegation(ctx, s.Scope(), pgstore.Delegation{
		ParentSessionID: "sess-parent", ParentCallID: "pc", ParentReturnID: "pr",
		ChildSessionID: "sess-child", ChildTerminalID: "ct",
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Hierarchical backtrace traverses parent -> child.
	bt, err := s.BacktraceSession(ctx, store.BacktraceRequest{
		SessionID:        "sess-parent",
		OutputArtifactID: "pf",
	})
	if err != nil {
		t.Fatalf("BacktraceSession: %v", err)
	}
	if len(bt.Hierarchical.Children) != 1 || bt.Hierarchical.Children[0].ChildSessionID != "sess-child" {
		t.Fatalf("expected child delegation traversal, got %+v", bt.Hierarchical)
	}
	if bt.UsedBytes <= 0 || bt.BudgetBytes != 24576 {
		t.Fatalf("unexpected byte accounting: used=%d budget=%d", bt.UsedBytes, bt.BudgetBytes)
	}

	// 2. BuildReActGraph includes delegation edge and child session metadata.
	_ = s.UpsertThread(ctx, store.Thread{
		ThreadID: "atif:parent", SourceKind: "atif", SourceID: "src-parent", SessionID: "sess-parent",
		Title: "ATIF Parent", Workspace: "/ws", TurnCount: 4, ArtifactCount: 4, UpdatedAt: time.Now(),
	})
	rg, err := s.BuildReActGraph(ctx, "atif:parent", "session", 0, 20)
	if err != nil {
		t.Fatalf("BuildReActGraph: %v", err)
	}
	if rg.Stats.Delegations != 1 {
		t.Fatalf("expected Stats.Delegations=1, got %+v", rg.Stats)
	}
	sawDelEdge := false
	for _, e := range rg.Edges {
		if e.Kind == "delegation" {
			sawDelEdge = true
		}
	}
	if !sawDelEdge {
		t.Fatalf("expected delegation ReActEdge, got %+v", rg.Edges)
	}

	// 3. Backtrace analyzer highlights child subagent nodes too.
	if _, err := s.AddMemory(ctx, store.AddMemoryInput{Doc: "mem-parent", Body: "derived from parent", ProjectionID: "p-parent"}); err != nil {
		t.Fatal(err)
	}
	an, err := s.RunAnalyzer(ctx, "backtrace", store.AnalysisRequest{NodeID: "D:mem-parent"})
	if err != nil {
		t.Fatalf("backtrace analyzer: %v", err)
	}
	sawChildHighlight := false
	for _, id := range an.HighlightNodes {
		if strings.Contains(id, "sess-child") || id == "M0:src-child" {
			sawChildHighlight = true
		}
	}
	if !sawChildHighlight {
		t.Fatalf("expected backtrace analyzer to highlight delegated child nodes, got %+v", an.HighlightNodes)
	}

	// 4. 1-byte mutation in child M0 source MUST fail closed with *pgstore.WithheldError.
	mutated := append([]byte(nil), childRaw...)
	mutated[len(mutated)-2] ^= 0x01
	if _, err := s.DB().Exec(ctx, `UPDATE pm_sources SET body=$1 WHERE scope=$2 AND source_id='src-child'`, mutated, s.Scope()); err != nil {
		t.Fatal(err)
	}
	_, err = s.BacktraceSession(ctx, store.BacktraceRequest{
		SessionID:        "sess-parent",
		OutputArtifactID: "pf",
	})
	var we *pgstore.WithheldError
	if !errors.As(err, &we) {
		t.Fatalf("expected *pgstore.WithheldError on child 1-byte drift, got %v", err)
	}
}

func TestBacktraceAnalyzerDoesNotCrossIntoUnrelatedSessionSharingArtifactAndEdgeID(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	// Session A (healthy, cited by memory mem-a) and Session B (unrelated, shares artifact_id "out"
	// and edge_id "he-1", and delegates to a child whose M0 source has drifted).
	rawA := []byte("session A prompt\nsession A final out\n")
	rawB := []byte("session B prompt\nsession B call\nsession B ret\nsession B final out\n")
	rawBChild := []byte("session B child leaf\n")
	for id, body := range map[string][]byte{
		"src-a":       rawA,
		"src-b":       rawB,
		"src-b-child": rawBChild,
	} {
		if err := s.PG().PutSource(ctx, s.Scope(), id, body); err != nil {
			t.Fatal(err)
		}
		if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
			ID: "p-" + id, Source: id, Start: 0, End: len(body), Body: string(body),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Healthy session A
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-a", pgstore.HGArtifact{ID: "q", Kind: pgstore.HGMessage, Step: 1, Body: "session A prompt", ProjectionID: "p-src-a"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-a", pgstore.HGArtifact{ID: "out", Kind: pgstore.HGMessage, Step: 2, Body: "session A final out", ProjectionID: "p-src-a"})
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), "sess-a", pgstore.Hyperedge{
		ID: "he-1", Step: 2, Vis: []string{"q"}, Out: []string{"out"},
	}); err != nil {
		t.Fatal(err)
	}

	// Unrelated session B reusing artifact_id "out" and edge_id "he-1", with a drifted delegated child leaf.
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-b", pgstore.HGArtifact{ID: "q", Kind: pgstore.HGMessage, Step: 1, Body: "session B prompt", ProjectionID: "p-src-b"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-b", pgstore.HGArtifact{ID: "call", Kind: pgstore.HGToolCall, Step: 2, Body: "delegate b", ProjectionID: "p-src-b"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-b", pgstore.HGArtifact{ID: "ret", Kind: pgstore.HGToolReturn, Step: 3, Body: "ret b", ProjectionID: "p-src-b"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-b", pgstore.HGArtifact{ID: "out", Kind: pgstore.HGMessage, Step: 4, Body: "session B final out", ProjectionID: "p-src-b"})
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), "sess-b", pgstore.Hyperedge{
		ID: "he-call", Step: 2, Vis: []string{"q"}, Out: []string{"call"},
		FnEdges: []pgstore.FnEdge{{CallID: "call", ReturnID: "ret"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), "sess-b", pgstore.Hyperedge{
		ID: "he-1", Step: 4, Vis: []string{"q", "call", "ret"}, Out: []string{"out"},
	}); err != nil {
		t.Fatal(err)
	}
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-b-child", pgstore.HGArtifact{ID: "cq", Kind: pgstore.HGMessage, Step: 1, Body: "child q", ProjectionID: "p-src-b-child"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-b-child", pgstore.HGArtifact{ID: "ct", Kind: pgstore.HGMessage, Step: 2, Body: "child leaf", ProjectionID: "p-src-b-child"})
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), "sess-b-child", pgstore.Hyperedge{
		ID: "che-1", Step: 2, Vis: []string{"cq"}, Out: []string{"ct"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().AppendDelegation(ctx, s.Scope(), pgstore.Delegation{
		ParentSessionID: "sess-b", ParentCallID: "call", ParentReturnID: "ret",
		ChildSessionID: "sess-b-child", ChildTerminalID: "ct",
	}); err != nil {
		t.Fatal(err)
	}
	// Corrupt unrelated session B's child M0 source by 1 byte.
	corrupt := append([]byte(nil), rawBChild...)
	corrupt[0] ^= 0x01
	if _, err := s.DB().Exec(ctx, `UPDATE pm_sources SET body=$1 WHERE scope=$2 AND source_id='src-b-child'`, corrupt, s.Scope()); err != nil {
		t.Fatal(err)
	}

	if _, err := s.AddMemory(ctx, store.AddMemoryInput{Doc: "mem-a", Body: "derived from session A only", ProjectionID: "p-src-a"}); err != nil {
		t.Fatal(err)
	}
	an, err := s.RunAnalyzer(ctx, "backtrace", store.AnalysisRequest{NodeID: "D:mem-a"})
	if err != nil {
		t.Fatalf("backtrace analyzer crossed into unrelated session B and failed: %v", err)
	}
	for _, id := range an.HighlightNodes {
		if strings.Contains(id, "sess-b") || id == "M0:src-b" || id == "M0:src-b-child" {
			t.Fatalf("backtrace analyzer leaked unrelated session B node %q in %+v", id, an.HighlightNodes)
		}
	}
}

func TestThreadRewoundContrastsAndReActBranchFiltering(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	raw := []byte("shared\nmeta noise\nrewound out\nnew hint\nactive out\n")
	if err := s.PG().PutSource(ctx, s.Scope(), "src-fork", raw); err != nil {
		t.Fatal(err)
	}
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-shared", Source: "src-fork", Start: 0, End: 7, Body: "shared\n"})
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-meta", Source: "src-fork", Start: 7, End: 18, Body: "meta noise\n", IsMeta: true})
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-inact", Source: "src-fork", Start: 18, End: 29, Body: "rewound out", BranchState: "inactive"})
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-hint", Source: "src-fork", Start: 29, End: 38, Body: "new hint\n"})
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-act", Source: "src-fork", Start: 38, End: len(raw), Body: "active out\n"})

	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-fork", pgstore.HGArtifact{ID: "shared-q", Kind: pgstore.HGMessage, Step: 1, Body: "shared question", ProjectionID: "p-shared"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-fork", pgstore.HGArtifact{ID: "meta-m", Kind: pgstore.HGMessage, Step: 1, Body: "control plane", ProjectionID: "p-meta"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-fork", pgstore.HGArtifact{ID: "hint-m", Kind: pgstore.HGMessage, Step: 2, Body: "use WAL check", ProjectionID: "p-hint"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-fork", pgstore.HGArtifact{ID: "bad-out", Kind: pgstore.HGMessage, Step: 3, Body: "rewound bad answer", ProjectionID: "p-inact"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-fork", pgstore.HGArtifact{ID: "good-out", Kind: pgstore.HGMessage, Step: 3, Body: "active good answer", ProjectionID: "p-act"})

	if err := s.PG().AppendHyperedge(ctx, s.Scope(), "sess-fork", pgstore.Hyperedge{
		ID: "he-inact", Step: 3, BranchState: "inactive", Vis: []string{"shared-q"}, Out: []string{"bad-out"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), "sess-fork", pgstore.Hyperedge{
		ID: "he-act", Step: 3, BranchState: "active", Vis: []string{"shared-q", "hint-m"}, Out: []string{"good-out"},
	}); err != nil {
		t.Fatal(err)
	}
	_ = s.UpsertThread(ctx, store.Thread{
		ThreadID: "pi:fork-1", SourceKind: "pi", SourceID: "src-fork", SessionID: "sess-fork",
		Title: "Fork session", Workspace: "/ws", TurnCount: 3, ArtifactCount: 5, UpdatedAt: time.Now(),
	})

	items, err := s.ThreadRewoundContrasts(ctx, "pi:fork-1")
	if err != nil {
		t.Fatalf("ThreadRewoundContrasts: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 contrast, got %d: %+v", len(items), items)
	}
	if items[0].InactiveEdgeID != "he-inact" || items[0].ActiveEdgeID != "he-act" {
		t.Fatalf("unexpected edge pair: %+v", items[0])
	}
	if len(items[0].AddedVisIDs) != 1 || items[0].AddedVisIDs[0] != "hint-m" {
		t.Fatalf("expected AddedVisIDs=[hint-m], got %+v", items[0].AddedVisIDs)
	}
	if items[0].Draft.Entry.Status != knowledge.EntryStatusDraft {
		t.Fatalf("contrastive draft must have EntryStatusDraft, got %s", items[0].Draft.Entry.Status)
	}

	// Analyzer exposes rewound_contrasts cleanly.
	an, err := s.RunAnalyzer(ctx, "rewound_contrasts", store.AnalysisRequest{NodeID: "pi:fork-1"})
	if err != nil {
		t.Fatalf("rewound_contrasts analyzer: %v", err)
	}
	if len(an.HighlightNodes) < 3 {
		t.Fatalf("expected >=3 highlighted fork nodes, got %+v", an.HighlightNodes)
	}

	// BuildReActGraph marks meta & inactive as Retained=false with explicit reasons.
	rg, err := s.BuildReActGraph(ctx, "pi:fork-1", "memory", 0, 20)
	if err != nil {
		t.Fatalf("BuildReActGraph: %v", err)
	}
	if rg.Stats.Inactive != 1 {
		t.Fatalf("expected Stats.Inactive=1, got %+v", rg.Stats)
	}
	reasons := map[string]string{}
	retained := map[string]bool{}
	for _, n := range rg.Nodes {
		reasons[n.ID] = n.RetentionReason
		retained[n.ID] = n.Retained
	}
	if retained["A:meta-m"] || reasons["A:meta-m"] != "control_plane_meta" {
		t.Fatalf("meta-m should be pruned with control_plane_meta: retained=%v reason=%q", retained["A:meta-m"], reasons["A:meta-m"])
	}
	if retained["A:bad-out"] || reasons["A:bad-out"] != "rewound_branch" {
		t.Fatalf("bad-out should be pruned with rewound_branch: retained=%v reason=%q", retained["A:bad-out"], reasons["A:bad-out"])
	}
	if retained["H:he-inact"] || reasons["H:he-inact"] != "rewound_branch" {
		t.Fatalf("H:he-inact should be inactive rewound_branch: retained=%v reason=%q", retained["H:he-inact"], reasons["H:he-inact"])
	}
}

func TestDeltaSpineBudgetCapAndMetaInactiveExclusionFromCoverage(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	// Add bulky general notes first so naive ordering would fill the 3.2 KiB Delta-Spine budget.
	for i := 0; i < 4; i++ {
		_, err := s.AddMemory(ctx, store.AddMemoryInput{
			Doc:      "note-" + string(rune('a'+i)),
			Title:    "Bulky note",
			Body:     strings.Repeat("general narrative context ", 60),
			UnitType: "fact",
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	pref, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:      "pref-spine",
		Title:    "Strict rule",
		Body:     "Always run REPEATABLE READ snapshots before closure counts.",
		UnitType: "preference",
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := s.SelectInlineContext(ctx, store.InlineContextRequest{
		DeltaSpine: true,
	})
	if err != nil {
		t.Fatalf("SelectInlineContext DeltaSpine: %v", err)
	}
	if res.BudgetBytes != 3200 || res.UsedBytes > 3200 {
		t.Fatalf("DeltaSpine budget cap violated: used=%d budget=%d", res.UsedBytes, res.BudgetBytes)
	}
	if len(res.AdmittedMemories) == 0 || res.AdmittedMemories[0].Doc != pref.Doc {
		t.Fatalf("expected preference spine memory admitted first, got %+v", res.AdmittedMemories)
	}

	// Verify meta & inactive projections do NOT create false conjunctive episode hits.
	_ = s.PG().PutSource(ctx, s.Scope(), "src-ep-meta", []byte("quantummeta"))
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
		ID: "p-ep-meta", Source: "src-ep-meta", Start: 0, End: 11, Body: "quantummeta", IsMeta: true,
	})
	_ = s.UpsertThread(ctx, store.Thread{
		ThreadID: "pi:ep-meta", SourceKind: "pi", SourceID: "src-ep-meta", SessionID: "sess-ep-meta",
		Title: "Meta only", Workspace: "/ws", StartedAt: time.Now(), UpdatedAt: time.Now(),
	})
	cov, err := s.SelectInlineContext(ctx, store.InlineContextRequest{Query: "quantummeta"})
	if err != nil {
		t.Fatalf("SelectInlineContext conjunctive coverage: %v", err)
	}
	if cov.ConjunctiveCoverage.ConjunctiveHitCount != 0 {
		t.Fatalf("is_meta projection created false conjunctive hit: %+v", cov.ConjunctiveCoverage)
	}
}
