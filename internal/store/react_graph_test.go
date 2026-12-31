package store_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestBuildReActGraphCompleteHyperedgesAndMemoryFilter(t *testing.T) {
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

	s := store.New(pool, "react-graph-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	raw := []byte("[user step=1] Inspect repo\n[tool_call step=2] read DESIGN.md\n[tool_call step=2] edit theme.go\n[tool_return step=3] design text\n[tool_return step=3] edited theme.go\n[assistant step=4] Done.\n")
	if err := s.PG().PutSource(ctx, s.Scope(), "src-react-1", raw); err != nil {
		t.Fatal(err)
	}
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p1", Source: "src-react-1", Start: 0, End: 27, Body: "[user step=1] Inspect repo\n"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-r1", pgstore.HGArtifact{ID: "q1", Kind: pgstore.HGMessage, Step: 1, Body: "Inspect repo", ProjectionID: "p1"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-r1", pgstore.HGArtifact{ID: "c1", Kind: pgstore.HGToolCall, Step: 2, Body: `read {"path":"DESIGN.md"}`})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-r1", pgstore.HGArtifact{ID: "c2", Kind: pgstore.HGToolCall, Step: 2, Body: `edit {"path":"theme.go"}`})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-r1", pgstore.HGArtifact{ID: "r1", Kind: pgstore.HGToolReturn, Step: 3, Body: "design text"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-r1", pgstore.HGArtifact{ID: "r2", Kind: pgstore.HGToolReturn, Step: 3, Body: "edited theme.go"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-r1", pgstore.HGArtifact{ID: "m1", Kind: pgstore.HGMessage, Step: 4, Body: "Done."})

	if err := s.PG().AppendHyperedge(ctx, s.Scope(), "sess-r1", pgstore.Hyperedge{
		ID: "he1", Step: 2, Vis: []string{"q1"}, Out: []string{"c1", "c2"},
		FnEdges: []pgstore.FnEdge{{CallID: "c1", ReturnID: "r1"}, {CallID: "c2", ReturnID: "r2"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), "sess-r1", pgstore.Hyperedge{
		ID: "he2", Step: 4, Vis: []string{"q1", "c1", "c2", "r1", "r2"}, Out: []string{"m1"},
	}); err != nil {
		t.Fatal(err)
	}

	_ = s.UpsertThread(ctx, store.Thread{
		ThreadID: "pi:react-1", SourceKind: "pi", SourceID: "src-react-1", SessionID: "sess-r1",
		Title: "Inspect repo", Workspace: "/Users/dev/SmashMem", TurnCount: 4, ArtifactCount: 6, UpdatedAt: time.Now(),
	})

	g, err := s.BuildReActGraph(ctx, "pi:react-1", "session", 0, 16)
	if err != nil {
		t.Fatalf("BuildReActGraph: %v", err)
	}
	if g.Stats.Artifacts != 6 || g.Stats.Hyperedges != 2 || g.Stats.FnEdges != 2 {
		t.Fatalf("unexpected stats: %+v", g.Stats)
	}
	// Memory filter retains query (q1), write action + return (c2, r2), and conclusion (m1),
	// while pruning passive read-only exploration (c1, r1).
	if g.Stats.Retained != 4 || g.Stats.Pruned != 2 {
		t.Fatalf("expected 4 retained & 2 pruned in memory filter, got %+v", g.Stats)
	}
	retained := map[string]bool{}
	for _, n := range g.Nodes {
		retained[n.ID] = n.Retained
	}
	if !retained["A:q1"] || retained["A:c1"] || retained["A:r1"] || !retained["A:c2"] || !retained["A:r2"] || !retained["A:m1"] {
		t.Fatalf("unexpected memory retention flags: %+v", retained)
	}

	// Verify ALL 5 Vis(m) hyperedges connect to H:he2 (Q->H2, C1->H2, C2->H2, R1->H2, R2->H2)
	// matching SMASH Def. 2 and Catslog blog §04!
	hasEdge := func(src, dst string, allowedKinds ...string) bool {
		for _, e := range g.Edges {
			if e.Source == src && e.Target == dst {
				for _, k := range allowedKinds {
					if e.Kind == k {
						return true
					}
				}
			}
		}
		return false
	}
	for _, src := range []string{"A:q1", "A:c1", "A:c2", "A:r1", "A:r2"} {
		if !hasEdge(src, "H:he2", "submitted_input", "context_input") {
			t.Errorf("missing Vis(m) hyperedge %s -> H:he2 in %+v", src, g.Edges)
		}
	}
	if !hasEdge("A:q1", "H:he1", "submitted_input") || !hasEdge("H:he1", "A:c1", "generated_output") || !hasEdge("H:he1", "A:c2", "generated_output") {
		t.Fatalf("missing LLM 1 fan-out edges: %+v", g.Edges)
	}
	if !hasEdge("A:c1", "A:r1", "function") || !hasEdge("A:c2", "A:r2", "function") {
		t.Fatalf("missing Function edges: %+v", g.Edges)
	}

	// Withdrawal must fail closed.
	if err := s.PG().WithdrawSource(ctx, s.Scope(), "src-react-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BuildReActGraph(ctx, "pi:react-1", "session", 0, 16); !errors.Is(err, store.ErrSessionUnavailable) {
		t.Fatalf("expected ErrSessionUnavailable after withdrawal, got %v", err)
	}
}

func TestBuildMergedReActGraphCombinesVisibleSessions(t *testing.T) {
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

	s := store.New(pool, "merged-react-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	now := time.Now()
	for i, spec := range []struct {
		tid, src, sess, title, ws string
	}{
		{"pi:s1", "src-s1", "sess-1", "Redesign orbital ReAct graph", "/Users/dev/SmashMem"},
		{"pi:s2", "src-s2", "sess-2", "Add boot loading stage", "/Users/dev/SmashMem"},
		{"codex:s3", "src-s3", "sess-3", "Verify Lean4 closure proofs", "/Users/dev/SMASH"},
	} {
		_ = s.PG().PutSource(ctx, s.Scope(), spec.src, []byte("raw "+spec.title))
		_ = s.PG().PutArtifact(ctx, s.Scope(), spec.sess, pgstore.HGArtifact{ID: "q1", Kind: pgstore.HGMessage, Step: 1, Body: spec.title})
		_ = s.PG().PutArtifact(ctx, s.Scope(), spec.sess, pgstore.HGArtifact{ID: "m1", Kind: pgstore.HGMessage, Step: 2, Body: "Done " + spec.title})
		_ = s.PG().AppendHyperedge(ctx, s.Scope(), spec.sess, pgstore.Hyperedge{ID: "he1", Step: 2, Vis: []string{"q1"}, Out: []string{"m1"}})
		_ = s.UpsertThread(ctx, store.Thread{
			ThreadID: spec.tid, SourceKind: "pi", SourceID: spec.src, SessionID: spec.sess,
			Title: spec.title, Workspace: spec.ws, TurnCount: 2, ArtifactCount: 2,
			UpdatedAt: now.Add(-time.Duration(i) * time.Minute),
		})
	}

	merged, err := s.BuildMergedReActGraph(ctx, "session", 10, 10)
	if err != nil {
		t.Fatalf("BuildMergedReActGraph: %v", err)
	}
	if !merged.Merged || merged.Stats.Sessions != 3 || len(merged.Sessions) != 3 {
		t.Fatalf("expected 3 merged sessions, got merged=%v stats=%+v", merged.Merged, merged.Stats)
	}
	if len(merged.Nodes) != 9 {
		t.Fatalf("expected 9 merged nodes (3 sessions x 3 nodes), got %d", len(merged.Nodes))
	}
	continuesCount := 0
	for _, e := range merged.Edges {
		if e.Kind == "continues" {
			continuesCount++
		}
	}
	if continuesCount != 1 {
		t.Fatalf("expected 1 workspace continues bridge between s1 and s2, got %d", continuesCount)
	}
}

func TestBuildMergedReActGraphSupportsMoreThan64Sessions(t *testing.T) {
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

	s := store.New(pool, "react-unbounded-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	const nSessions = 75
	now := time.Now()
	for i := 0; i < nSessions; i++ {
		src := fmt.Sprintf("src-u-%03d", i)
		sess := fmt.Sprintf("sess-u-%03d", i)
		tid := fmt.Sprintf("pi:u-%03d", i)
		if err := s.PG().PutSource(ctx, s.Scope(), src, []byte("payload "+tid)); err != nil {
			t.Fatal(err)
		}
		if err := s.PG().PutArtifact(ctx, s.Scope(), sess, pgstore.HGArtifact{ID: "q1", Kind: pgstore.HGMessage, Step: 1, Body: "Prompt " + tid}); err != nil {
			t.Fatal(err)
		}
		if err := s.PG().PutArtifact(ctx, s.Scope(), sess, pgstore.HGArtifact{ID: "t1", Kind: pgstore.HGToolCall, Step: 2, Body: "read_file foo.go"}); err != nil {
			t.Fatal(err)
		}
		if err := s.PG().PutArtifact(ctx, s.Scope(), sess, pgstore.HGArtifact{ID: "m1", Kind: pgstore.HGMessage, Step: 3, Body: "Finished " + tid}); err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertThread(ctx, store.Thread{
			ThreadID: tid, SourceKind: "pi", SourceID: src, SessionID: sess,
			Title: "Session " + tid, Workspace: "/Users/dev/SmashMem", TurnCount: 3, ArtifactCount: 3,
			UpdatedAt: now.Add(-time.Duration(i) * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}

	for _, mode := range []string{"session", "memory"} {
		merged, err := s.BuildMergedReActGraph(ctx, mode, 10000, 12)
		if err != nil {
			t.Fatalf("BuildMergedReActGraph(%s): %v", mode, err)
		}
		if len(merged.Sessions) != nSessions || merged.Stats.Sessions != nSessions {
			t.Fatalf("mode=%s: expected all %d sessions without 20/64 cap, got %d", mode, nSessions, len(merged.Sessions))
		}
		if merged.Stats.Pruned < nSessions {
			t.Fatalf("mode=%s: expected read_file tool_calls to be marked pruned, got pruned=%d", mode, merged.Stats.Pruned)
		}
	}
}
