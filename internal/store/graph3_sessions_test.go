package store_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestM0HidesSupersededWatcherSnapshotsAndOrdersHeadConversationsFirst(t *testing.T) {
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

	s := store.New(pool, "m0-order-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	// Simulate an active Pi session that had two superseded snapshots before its current head snapshot.
	oldSnap1 := "src-pi-01a2c17d-79c9-76f0-8da4-ff636f10848b-fe0eb7c8"
	oldSnap2 := "src-pi-01a2c17d-79c9-76f0-8da4-ff636f10848b-fc8d0163"
	headSnap := "src-pi-01a2c17d-79c9-76f0-8da4-ff636f10848b-8400188b"
	for _, id := range []string{oldSnap1, oldSnap2, headSnap} {
		if err := s.PG().PutSource(ctx, s.Scope(), id, []byte("session payload "+id)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.UpsertThread(ctx, store.Thread{
		ThreadID:   "pi:01a2c17d-79c9-76f0-8da4-ff636f10848b",
		SourceKind: "pi",
		SourceID:   headSnap,
		SessionID:  "sess-pi-head",
		Title:      "Redesign Graph with Sunbeam",
		Workspace:  "/Users/pi-dal/Developer/SmashMem",
		TurnCount:  12,
		UpdatedAt:  time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	opt := store.DefaultGraphOptions()
	opt.IncludeD, opt.IncludeE, opt.IncludeM0 = false, false, true
	opt.IncludeOverlays = []string{"__none__"}
	g, err := s.BuildThreeLayerGraph(ctx, opt)
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Nodes) != 1 || g.Nodes[0].RawID != headSnap || g.Nodes[0].Label != "Redesign Graph with Sunbeam" {
		t.Fatalf("expected only current titled head source, got %+v", g.Nodes)
	}

	// Explicitly focusing an older immutable snapshot still returns it for provenance inspection.
	opt.Focus = "M0:" + oldSnap1
	focused, err := s.BuildThreeLayerGraph(ctx, opt)
	if err != nil {
		t.Fatal(err)
	}
	if len(focused.Nodes) < 1 || focused.Nodes[0].RawID != oldSnap1 || focused.Nodes[0].SubKind != "pi" {
		t.Fatalf("explicitly focused snapshot should remain inspectable with inferred kind: %+v", focused.Nodes)
	}
}

func TestSessionDirectoryGraphClustersByWorkspaceAndFailsClosedOnWithdrawal(t *testing.T) {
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

	s := store.New(pool, "sessions-graph-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	now := time.Now().Truncate(time.Second)
	seeds := []struct {
		id, kind, title, ws string
		age                 time.Duration
	}{
		{"src-1", "pi", "Design 2D/3D clustered graph", "/Users/dev/SmashMem", 1 * time.Minute},
		{"src-2", "pi", "Add boot loading screen", "/Users/dev/SmashMem", 2 * time.Minute},
		{"src-3", "codex", "Verify Lean4 closure parity", "/Users/dev/SMASH", 3 * time.Minute},
		{"src-4", "agy", "a2e7b459-98cb-4775-a44b-4b14df75efad", "/Users/dev/SMASH", 4 * time.Minute},
		{"src-withdrawn", "claude", "Secret withdrawn session", "/Users/dev/SmashMem", 5 * time.Minute},
	}
	for _, sd := range seeds {
		if err := s.PG().PutSource(ctx, s.Scope(), sd.id, []byte(sd.title)); err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertThread(ctx, store.Thread{
			ThreadID: sd.kind + ":" + sd.id, SourceKind: sd.kind, SourceID: sd.id, SessionID: "sess-" + sd.id,
			Title: sd.title, Workspace: sd.ws, TurnCount: 6, ArtifactCount: 12, UpdatedAt: now.Add(-sd.age),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PG().WithdrawSource(ctx, s.Scope(), "src-withdrawn"); err != nil {
		t.Fatal(err)
	}

	g, err := s.SessionDirectoryGraph(ctx, "", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Nodes) != 4 || len(g.Edges) != 2 {
		t.Fatalf("expected 4 visible sessions and 2 workspace continues edges, got %d nodes, %d edges", len(g.Nodes), len(g.Edges))
	}
	for _, n := range g.Nodes {
		if n.RawID == "src-withdrawn" {
			t.Fatal("withdrawn session leaked into SessionDirectoryGraph")
		}
		if n.RawID == "src-4" && n.Label == "a2e7b459-98cb-4775-a44b-4b14df75efad" {
			t.Errorf("raw UUID title was not cleaned up: %q", n.Label)
		}
		if ck, _ := n.Properties["cluster_key"].(string); ck != "SmashMem" && ck != "SMASH" {
			t.Errorf("unexpected workspace cluster_key %q for %s", ck, n.ID)
		}
	}
	for _, e := range g.Edges {
		if e.Kind != "continues" {
			t.Errorf("expected canonical SMASH continues edge, got %q", e.Kind)
		}
	}
}

func TestGraphEdgeOriginDistinguishesExecutionAuthoredAndInferred(t *testing.T) {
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

	s := store.New(pool, "edge-origin-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	mA, err := s.AddMemory(ctx, store.AddMemoryInput{Doc: "doc-a", Title: "A", Body: "Body A", UnitType: "decision"})
	if err != nil {
		t.Fatal(err)
	}
	mB, err := s.AddMemory(ctx, store.AddMemoryInput{Doc: "doc-b", Title: "B", Body: "Body B", UnitType: "decision"})
	if err != nil {
		t.Fatal(err)
	}
	mC, err := s.AddMemory(ctx, store.AddMemoryInput{Doc: "doc-c", Title: "C", Body: "Body C", UnitType: "decision"})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Explicitly authored link: doc-a --requires--> doc-b
	if _, err := s.LinkMemories(ctx, mA.Doc, "requires", mB.Doc); err != nil {
		t.Fatal(err)
	}
	// 2. Feynman/LLM inferred link via proposal approval: doc-c --supplements--> doc-b
	prop, err := s.AddProposal(ctx, store.Proposal{
		Kind: "link", Title: "doc-c --supplements--> doc-b", Body: "Feynman semantic qualifier",
		LinkSrc: mC.Doc, LinkKind: "supplements", LinkDst: mB.Doc,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ResolveProposal(ctx, prop.ProposalID, true); err != nil {
		t.Fatal(err)
	}

	opt := store.DefaultGraphOptions()
	opt.IncludeD, opt.IncludeE, opt.IncludeM0 = true, false, true
	opt.IncludeOverlays = []string{"__none__"}
	g, err := s.BuildThreeLayerGraph(ctx, opt)
	if err != nil {
		t.Fatal(err)
	}
	seenAuthored, seenInferred, seenExecution := false, false, false
	for _, e := range g.Edges {
		switch {
		case e.Source == "D:doc-a" && e.Target == "D:doc-b" && e.Kind == "requires":
			if e.Origin != "authored" {
				t.Errorf("authored link got origin=%q, want authored", e.Origin)
			}
			seenAuthored = true
		case e.Source == "D:doc-c" && e.Target == "D:doc-b" && e.Kind == "supplements":
			if e.Origin != "inferred" || e.Reason != "Feynman semantic qualifier" {
				t.Errorf("inferred link got origin=%q reason=%q", e.Origin, e.Reason)
			}
			seenInferred = true
		case e.Kind == "anchors_to":
			if e.Origin != "execution" {
				t.Errorf("provenance anchor got origin=%q, want execution", e.Origin)
			}
			seenExecution = true
		}
	}
	if !seenAuthored || !seenInferred || !seenExecution {
		t.Fatalf("missing edge origin coverage: authored=%v inferred=%v execution=%v edges=%+v", seenAuthored, seenInferred, seenExecution, g.Edges)
	}
}

func TestDiaryGraphSupportsMoreThan200Nodes(t *testing.T) {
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

	s := store.New(pool, "no-200-cap-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	const total = 220
	for i := 0; i < total; i++ {
		if _, err := s.AddMemory(ctx, store.AddMemoryInput{
			Doc:      fmt.Sprintf("doc-%03d", i),
			Title:    fmt.Sprintf("Memory %d", i),
			Body:     fmt.Sprintf("Body for memory %d", i),
			UnitType: "fact",
		}); err != nil {
			t.Fatal(err)
		}
	}

	opt := store.GraphQueryOptions{
		IncludeD:         true,
		VisibleDiaryOnly: true,
		IncludeOverlays:  []string{"__none__"},
		LimitPerLayer:    10000,
	}
	g, err := s.BuildThreeLayerGraph(ctx, opt)
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Nodes) != total || g.Counts["D"] != total {
		t.Fatalf("expected all %d Diary nodes without 200 cap, got %d (counts=%+v)", total, len(g.Nodes), g.Counts)
	}
}
