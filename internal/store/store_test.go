package store_test

import (
	"context"
	"strings"
	"testing"

	"github.com/buildsense-ai/pledge-mem/core/guard"
	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/store"
)

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	srv, err := pgtest.Start()
	if err != nil {
		t.Fatalf("start pgtest: %v", err)
	}
	t.Cleanup(srv.Stop)

	ctx := context.Background()
	pool, cleanup, err := srv.Schema(ctx)
	if err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(cleanup)

	s := store.New(pool, "test-scope")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("migrate first pass: %v", err)
	}
	// Verify Migrate is strictly idempotent.
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("migrate second pass: %v", err)
	}
	return s
}

func TestDiaryFiltersBeforeLimitAndPreservesPinnedTarget(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	add := func(doc string) store.Memory {
		m, err := s.AddMemory(ctx, store.AddMemoryInput{Doc: doc, Body: doc})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	first := add("target")
	add("origin")
	if _, err := s.LinkMemories(ctx, "origin", pgstore.Requires, "target"); err != nil {
		t.Fatal(err)
	}
	add("target")
	hidden := add("hidden")
	for _, source := range hidden.ProjectionSources {
		if err := s.PG().WithdrawSource(ctx, s.Scope(), source); err != nil {
			t.Fatal(err)
		}
	}
	opt := store.GraphQueryOptions{IncludeD: true, LimitPerLayer: 2, Focus: "D:hidden", VisibleDiaryOnly: true}
	g, err := s.BuildThreeLayerGraph(ctx, opt)
	if err != nil || len(g.Nodes) != 2 || len(g.Edges) != 1 || g.Edges[0].TargetAnchor != first.ID {
		t.Fatalf("Diary should retain both visible records and the original target revision: %+v %v", g, err)
	}
	opt.VisibleDiaryOnly = false
	g, err = s.BuildThreeLayerGraph(ctx, opt)
	if err != nil || len(g.Nodes) != 2 || g.Nodes[0].Status != "withheld" {
		t.Fatalf("diagnostics lost withheld node: %+v %v", g, err)
	}
}

func TestDiaryLinksSurviveEditsAndPropagateWithdrawal(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	for _, doc := range []string{"root", "left", "right"} {
		if _, err := s.AddMemory(ctx, store.AddMemoryInput{Doc: doc, Body: doc}); err != nil {
			t.Fatal(err)
		}
	}
	for _, dst := range []string{"left", "right"} {
		if _, err := s.LinkMemories(ctx, "root", pgstore.Requires, dst); err != nil {
			t.Fatal(err)
		}
	}
	root, err := s.GetMemory(ctx, "root", 0, "e1")
	if err != nil || len(root.Links) != 2 {
		t.Errorf("missing links after second edit: %v %v", root.Links, err)
	}
	for _, src := range root.ProjectionSources {
		if err := s.PG().WithdrawSource(ctx, s.Scope(), src); err != nil {
			t.Fatal(err)
		}
	}
	resp, err := s.EvaluateWriteGuard(ctx, store.GuardCheckRequest{})
	if err != nil || len(resp.Withheld) != 3 {
		t.Errorf("expected withdrawal across root and dependencies, got %v %v", resp.Withheld, err)
	}
}

func TestThreeLayerGraphClosureBacktraceAndWriteGuard(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	// 1. Seed M0 source & projection + Layer E execution hypergraph.
	raw := []byte("user: run pgstore closure test\nassistant: restore_snapshot db1 requires REPEATABLE READ\n")
	if err := s.PG().PutSource(ctx, s.Scope(), "src-pi-1", raw); err != nil {
		t.Fatalf("PutSource: %v", err)
	}
	if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
		ID:     "proj-pi-1",
		Source: "src-pi-1",
		Start:  0,
		End:    len(raw),
		Body:   string(raw),
	}); err != nil {
		t.Fatalf("PutProjection: %v", err)
	}
	if err := s.PG().PutArtifact(ctx, s.Scope(), "sess-pi-1", pgstore.HGArtifact{
		ID:           "art-msg-1",
		Kind:         pgstore.HGMessage,
		Step:         1,
		Body:         "run pgstore closure test",
		ProjectionID: "proj-pi-1",
	}); err != nil {
		t.Fatalf("PutArtifact 1: %v", err)
	}
	if err := s.PG().PutArtifact(ctx, s.Scope(), "sess-pi-1", pgstore.HGArtifact{
		ID:           "art-tool-2",
		Kind:         pgstore.HGToolCall,
		Step:         2,
		Body:         "restore_snapshot db1",
		ProjectionID: "proj-pi-1",
	}); err != nil {
		t.Fatalf("PutArtifact 2: %v", err)
	}
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), "sess-pi-1", pgstore.Hyperedge{
		ID:   "he-1",
		Step: 2,
		Vis:  []string{"art-msg-1"},
		Out:  []string{"art-tool-2"},
	}); err != nil {
		t.Fatalf("AppendHyperedge: %v", err)
	}

	// 2. Seed two Layer-D memories linked by `requires`, anchored to proj-pi-1.
	m2, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:          "mem-rr",
		Title:        "REPEATABLE READ invariant",
		Body:         "Closure reproof must run inside REPEATABLE READ snapshot for db1",
		UnitType:     "decision",
		Labels:       []string{"smash", "postgres"},
		ProjectionID: "proj-pi-1",
	})
	if err != nil {
		t.Fatalf("AddMemory m2: %v", err)
	}
	m1, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:          "mem-restore",
		Title:        "Restore snapshot db1 policy",
		Body:         "restore_snapshot db1 after verifying snapshot isolation",
		UnitType:     "procedure",
		Labels:       []string{"ops"},
		ProjectionID: "proj-pi-1",
	})
	if err != nil {
		t.Fatalf("AddMemory m1: %v", err)
	}
	m1Linked, err := s.LinkMemories(ctx, m1.Doc, pgstore.Requires, m2.Doc)
	if err != nil {
		t.Fatalf("LinkMemories: %v", err)
	}
	if m1Linked.Revision != 2 {
		t.Fatalf("expected revision 2 after linking, got %d", m1Linked.Revision)
	}

	if len(m1Linked.Links) != 1 || m1Linked.Links[0].Dst.Doc != m2.Doc {
		t.Errorf("missing Diary link in revision: %v", m1Linked.Links)
	}
	blast, err := s.RunAnalyzer(ctx, "blast_radius", store.AnalysisRequest{NodeID: "D:mem-rr"})
	if err != nil || len(blast.HighlightNodes) != 2 {
		t.Errorf("reverse Diary link missing: %v %v", blast.HighlightNodes, err)
	}

	// 3. Register a custom overlay + custom edge type and build ThreeLayerGraph.
	if _, err := s.UpsertOverlay(ctx, store.OverlayDef{
		OverlayID:   "architecture",
		Name:        "Architecture",
		Kind:        "custom",
		Description: "Custom architecture overlay",
		Enabled:     true,
		Color:       "#3e63dd",
	}); err != nil {
		t.Fatalf("UpsertOverlay: %v", err)
	}
	if err := s.UpsertOverlayNode(ctx, store.OverlayNode{
		OverlayID:   "architecture",
		NodeID:      "comp-pgstore",
		Label:       "SMASH/pgstore",
		NodeType:    "component",
		AnchorLayer: "D",
		AnchorID:    m2.Doc,
	}); err != nil {
		t.Fatalf("UpsertOverlayNode: %v", err)
	}
	if _, err := s.UpsertEdgeType(ctx, store.EdgeTypeDef{
		Name:              "verifies",
		Description:       "Test artifact verifies memory",
		Color:             "#1d764e",
		PropagatesClosure: false,
		Directed:          true,
	}); err != nil {
		t.Fatalf("UpsertEdgeType: %v", err)
	}
	if _, err := s.AddExtLink(ctx, store.ExtLink{
		SrcLayer: "E",
		SrcID:    "art-tool-2",
		DstLayer: "D",
		DstID:    m1.Doc,
		EdgeType: "verifies",
	}); err != nil {
		t.Fatalf("AddExtLink: %v", err)
	}

	g, err := s.BuildThreeLayerGraph(ctx, store.DefaultGraphOptions())
	if err != nil {
		t.Fatalf("BuildThreeLayerGraph: %v", err)
	}
	if g.Counts["D"] != 2 || g.Counts["E"] != 2 || g.Counts["M0"] != 1 || g.Counts["OVERLAY"] < 1 {
		t.Fatalf("unexpected 3-layer counts: %+v", g.Counts)
	}

	linked := false
	for _, edge := range g.Edges {
		if edge.Source == "D:mem-restore" && edge.Target == "D:mem-rr" && edge.Kind == "requires" {
			linked = true
		}
	}
	if !linked {
		t.Error("missing Diary graph edge")
	}

	// 4. Verify SearchFTS + ReadDelivery closure includes both m1 and m2.
	hits, err := s.ListMemories(ctx, "REPEATABLE", "", "", 10)
	if err != nil || len(hits) != 1 || hits[0].Doc != "mem-rr" {
		t.Fatalf("SearchFTS expected mem-rr, got %+v err=%v", hits, err)
	}
	del, err := s.ReadDelivery(ctx, []string{"mem-restore"})
	if err != nil {
		t.Fatalf("ReadDelivery: %v", err)
	}
	if len(del.Closure.Nodes) != 2 || len(del.Withheld) != 0 {
		t.Fatalf("expected 2 closure nodes and 0 withheld, got nodes=%d withheld=%d", len(del.Closure.Nodes), len(del.Withheld))
	}

	// 5. Verify Backtrace analyzer spans D -> E -> M0.
	bt, err := s.RunAnalyzer(ctx, "backtrace", store.AnalysisRequest{NodeID: "D:mem-restore"})
	if err != nil {
		t.Fatalf("backtrace analyzer: %v", err)
	}
	if len(bt.HighlightNodes) < 3 {
		t.Fatalf("expected >=3 highlighted nodes across D/E/M0, got %+v", bt.HighlightNodes)
	}

	for _, id := range bt.HighlightNodes {
		if !strings.HasPrefix(id, "E:") {
			continue
		}
		found := false
		for _, node := range g.Nodes {
			if id == node.ID {
				found = true
			}
		}
		if !found {
			t.Errorf("unreachable execution highlight %q", id)
		}
	}
	// 6. Now withdraw M0 source and verify fail-closed:
	//    - ReadDelivery withholds mem-restore whole
	//    - drift_audit flags both active memories
	//    - EvaluateWriteGuard blocks `restore_snapshot db1`!
	if err := s.PG().WithdrawSource(ctx, s.Scope(), "src-pi-1"); err != nil {
		t.Fatalf("WithdrawSource: %v", err)
	}
	delAfter, err := s.ReadDelivery(ctx, []string{"mem-restore"})
	if err != nil {
		t.Fatalf("ReadDelivery after withdraw: %v", err)
	}
	if len(delAfter.Closure.Nodes) != 0 || len(delAfter.Withheld) != 1 {
		t.Fatalf("expected fail-closed withhold after source withdrawal, got nodes=%d withheld=%+v", len(delAfter.Closure.Nodes), delAfter.Withheld)
	}

	audit, err := s.RunAnalyzer(ctx, "drift_audit", store.AnalysisRequest{})
	if err != nil {
		t.Fatalf("drift_audit: %v", err)
	}
	if len(audit.HighlightNodes) != 2 {
		t.Fatalf("expected 2 drifted/withheld memories, got %+v", audit.HighlightNodes)
	}

	guardResp, err := s.EvaluateWriteGuard(ctx, store.GuardCheckRequest{
		Tools:     map[string]guard.Mode{"restore_snapshot": guard.Write},
		IdentArgs: []string{"cluster"},
		Calls: []guard.Call{{
			Tool: "restore_snapshot",
			Args: map[string]any{"cluster": "db1"},
		}},
	})
	if err != nil {
		t.Fatalf("EvaluateWriteGuard: %v", err)
	}
	if guardResp.Allowed || len(guardResp.Blocks) == 0 {
		t.Fatalf("expected write guard to block restore_snapshot db1 on withdrawn source, got %+v", guardResp)
	}
}
