package store_test

import (
	"bytes"
	"context"
	"encoding/json"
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

func TestBuildReActGraphResolvesSourceExecutionStepAndManualFallbackFailClosed(t *testing.T) {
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

	s := store.New(pool, "react-source-step-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	var lines []string
	for i := 1; i <= 8; i++ {
		lines = append(lines, fmt.Sprintf("[step=%d] line payload %d\n", i, i))
	}
	raw := []byte(lines[0] + lines[1] + lines[2] + lines[3] + lines[4] + lines[5] + lines[6] + lines[7])
	if err := s.PG().PutSource(ctx, s.Scope(), "src-sess-v1", raw[:len(lines[0])+len(lines[1])]); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().PutSource(ctx, s.Scope(), "src-sess-v2", raw); err != nil {
		t.Fatal(err)
	}
	off := 0
	for i, ln := range lines {
		pid := fmt.Sprintf("proj-%d", i+1)
		aid := fmt.Sprintf("art-%d", i+1)
		src := "src-sess-v2"
		if i == 0 {
			src = "src-sess-v1"
		}
		if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
			ID: pid, Source: src, Start: off, End: off + len(ln), Body: ln,
		}); err != nil {
			t.Fatal(err)
		}
		off += len(ln)
		kind := pgstore.HGMessage
		if i%2 == 1 {
			kind = pgstore.HGToolCall
		}
		if err := s.PG().PutArtifact(ctx, s.Scope(), "sess-deep", pgstore.HGArtifact{
			ID: aid, Kind: kind, Step: i + 1, Body: fmt.Sprintf("step %d body", i+1), ProjectionID: pid,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), "sess-deep", pgstore.Hyperedge{
		ID: "he-deep", Step: 8, Vis: []string{"art-1", "art-6", "art-7"}, Out: []string{"art-8"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertThread(ctx, store.Thread{
		ThreadID: "pi:deep", SourceKind: "pi", SourceID: "src-sess-v1", SessionID: "sess-deep",
		Title: "Deep session", Workspace: "/ws/deep", TurnCount: 2, ArtifactCount: 2,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertThread(ctx, store.Thread{
		ThreadID: "pi:deep", SourceKind: "pi", SourceID: "src-sess-v2", SessionID: "sess-deep",
		Title: "Deep session", Workspace: "/ws/deep", TurnCount: 8, ArtifactCount: 8,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Resolve by M0:<current_source>, M0:<historical_source>, and session_id.
	for _, target := range []string{"M0:src-sess-v2", "M0:src-sess-v1", "sess-deep"} {
		rg, err := s.BuildReActGraph(ctx, target, "session", 0, 20)
		if err != nil {
			t.Fatalf("BuildReActGraph(%s): %v", target, err)
		}
		if rg.TotalSteps != 8 || rg.Stats.Hyperedges != 1 || rg.Thread.SessionID != "sess-deep" {
			t.Fatalf("target %s: unexpected ReAct graph %+v thread=%+v", target, rg.Stats, rg.Thread)
		}
	}

	// 2. Resolve by E:<session>/<artifact> and center window around step 8 even when limit=3.
	stepTarget := store.ExecutionNodeID("sess-deep", "art-8")
	rgWindow, err := s.BuildReActGraph(ctx, stepTarget, "session", 0, 3)
	if err != nil {
		t.Fatalf("BuildReActGraph(%s): %v", stepTarget, err)
	}
	foundArt8 := false
	for _, nd := range rgWindow.Nodes {
		if nd.ID == "A:art-8" {
			foundArt8 = true
			break
		}
	}
	if !foundArt8 {
		t.Fatalf("windowed E target %s did not include A:art-8: window=%d..%d nodes=%+v",
			stepTarget, rgWindow.WindowStart, rgWindow.WindowEnd, rgWindow.Nodes)
	}

	// Unknown artifact inside a valid session must fail closed.
	if _, err := s.BuildReActGraph(ctx, store.ExecutionNodeID("sess-deep", "art-missing"), "session", 0, 20); !errors.Is(err, store.ErrSessionUnavailable) {
		t.Fatalf("expected ErrSessionUnavailable for missing E artifact, got %v", err)
	}

	// 3. Non-session manual M0 source (0 Layer-E artifacts) returns TotalSteps=0 without error when visible,
	// and ErrSessionUnavailable once withdrawn.
	if err := s.PG().PutSource(ctx, s.Scope(), "src-mem-manual", []byte("manual note")); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
		ID: "proj-manual", Source: "src-mem-manual", Start: 0, End: 11, Body: "manual note",
	}); err != nil {
		t.Fatal(err)
	}
	manualRG, err := s.BuildReActGraph(ctx, "M0:src-mem-manual", "session", 0, 20)
	if err != nil {
		t.Fatalf("manual non-session M0 source should return empty ReActGraph, got err=%v", err)
	}
	if manualRG.TotalSteps != 0 || len(manualRG.Nodes) != 0 {
		t.Fatalf("expected empty ReActGraph for manual M0 source, got %+v", manualRG)
	}
	if err := s.PG().WithdrawSource(ctx, s.Scope(), "src-mem-manual"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BuildReActGraph(ctx, "M0:src-mem-manual", "session", 0, 20); !errors.Is(err, store.ErrSessionUnavailable) {
		t.Fatalf("withdrawn manual M0 source must fail closed, got %v", err)
	}

	// 4. Withdrawing historical source src-sess-v1 must fail closed for the session across all selectors.
	if err := s.PG().WithdrawSource(ctx, s.Scope(), "src-sess-v1"); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"pi:deep", "M0:src-sess-v2", "M0:src-sess-v1", stepTarget} {
		if _, err := s.BuildReActGraph(ctx, target, "session", 0, 20); !errors.Is(err, store.ErrSessionUnavailable) {
			t.Fatalf("target %s should fail closed after ancestor source withdrawal, got %v", target, err)
		}
	}
}

func TestBuildReActGraphFocusedLargeSessionEliminatesQuadraticWireBlowupAndDefaultsTailWindow(t *testing.T) {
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

	s := store.New(pool, "react-large-scale")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	const totalSteps = 320
	var rawBuf bytes.Buffer
	type lineSpan struct {
		start, end int
		line       string
	}
	spans := make([]lineSpan, totalSteps)
	for i := 0; i < totalSteps; i++ {
		step := i + 1
		role := "user"
		if step%2 == 0 {
			role = "assistant"
		}
		line := fmt.Sprintf("[%s step=%d] Step payload #%d for large session ReAct scaling check.\n", role, step, step)
		st := rawBuf.Len()
		rawBuf.WriteString(line)
		spans[i] = lineSpan{start: st, end: rawBuf.Len(), line: line}
	}
	if err := s.PG().PutSource(ctx, s.Scope(), "src-large-320", rawBuf.Bytes()); err != nil {
		t.Fatal(err)
	}

	var visSoFar []string
	for i := 0; i < totalSteps; i++ {
		step := i + 1
		pid := fmt.Sprintf("p-lg-%04d", step)
		aid := fmt.Sprintf("a-lg-%04d", step)
		if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
			ID: pid, Source: "src-large-320", Start: spans[i].start, End: spans[i].end, Body: spans[i].line,
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.PG().PutArtifact(ctx, s.Scope(), "sess-large-320", pgstore.HGArtifact{
			ID: aid, Kind: pgstore.HGMessage, Step: step, Body: spans[i].line, ProjectionID: pid,
		}); err != nil {
			t.Fatal(err)
		}
		if step%2 == 1 {
			visSoFar = append(visSoFar, aid)
		} else {
			visCopy := append([]string(nil), visSoFar...)
			if err := s.PG().AppendHyperedge(ctx, s.Scope(), "sess-large-320", pgstore.Hyperedge{
				ID: fmt.Sprintf("he-lg-%04d", step), Step: step, Vis: visCopy, Out: []string{aid},
			}); err != nil {
				t.Fatal(err)
			}
			visSoFar = append(visSoFar, aid)
		}
	}
	if err := s.UpsertThread(ctx, store.Thread{
		ThreadID: "pi:large-320", SourceKind: "pi", SourceID: "src-large-320", SessionID: "sess-large-320",
		Title: "Large 320-step session", Workspace: "/projects/SmashMem", TurnCount: totalSteps, ArtifactCount: totalSteps,
		UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Auto-focus offset=-1 on unfocused M0:<source_id> lands on the latest 240 steps (81..320),
	// records exact VisCount on every hyperedge, bounds VisIDs preview, and omits O(N^2) context_input chords.
	rgTail, err := s.BuildReActGraphFocused(ctx, "M0:src-large-320", "", "memory", -1, 240)
	if err != nil {
		t.Fatalf("BuildReActGraphFocused(tail): %v", err)
	}
	if rgTail.WindowStart != 81 || rgTail.WindowEnd != 320 || rgTail.TotalSteps != 320 {
		t.Fatalf("expected auto-tail window 81..320 of 320, got %d..%d of %d",
			rgTail.WindowStart, rgTail.WindowEnd, rgTail.TotalSteps)
	}
	if len(rgTail.Edges) > 720 {
		t.Fatalf("expected O(N) causal skeleton edges (<=720) for 240-step window, got %d", len(rgTail.Edges))
	}
	var lastHE *store.ReActNode
	for i := range rgTail.Nodes {
		if rgTail.Nodes[i].ID == "H:he-lg-0320" {
			lastHE = &rgTail.Nodes[i]
		}
	}
	if lastHE == nil {
		t.Fatalf("missing final hyperedge H:he-lg-0320 in tail window")
	}
	if lastHE.VisCount != 319 {
		t.Fatalf("expected exact VisCount=319 on final hyperedge, got %d", lastHE.VisCount)
	}
	if len(lastHE.VisIDs) > 16 || len(lastHE.VisIDs) == 0 {
		t.Fatalf("expected bounded 1..16 VisIDs preview on large window hyperedge, got %d", len(lastHE.VisIDs))
	}
	rawJSON, err := json.Marshal(rgTail)
	if err != nil {
		t.Fatal(err)
	}
	if len(rawJSON) > 350*1024 {
		t.Fatalf("expected compact JSON (<350 KiB) for 240-step ReAct window, got %d bytes", len(rawJSON))
	}

	// 2. Providing focusProjID with offset=-1 centers around that projection (step 50 -> 1..240) instead of tail.
	rgMid, err := s.BuildReActGraphFocused(ctx, "M0:src-large-320", "p-lg-0050", "memory", -1, 240)
	if err != nil {
		t.Fatalf("BuildReActGraphFocused(focusProj): %v", err)
	}
	if rgMid.WindowStart != 1 || rgMid.WindowEnd != 240 {
		t.Fatalf("expected focusProj p-lg-0050 to center in 1..240, got %d..%d", rgMid.WindowStart, rgMid.WindowEnd)
	}

	// 3. Small <=64-step window preserves full VisIDs slice and context_input chords.
	rgSmall, err := s.BuildReActGraphFocused(ctx, "M0:src-large-320", "", "session", 260, 60)
	if err != nil {
		t.Fatalf("BuildReActGraphFocused(small 60): %v", err)
	}
	hasContextInput := false
	for _, e := range rgSmall.Edges {
		if e.Kind == "context_input" {
			hasContextInput = true
			break
		}
	}
	if !hasContextInput {
		t.Fatalf("expected <=64-step window to preserve context_input chords")
	}
	for _, nd := range rgSmall.Nodes {
		if nd.ID == "H:he-lg-0320" && len(nd.VisIDs) != 319 {
			t.Fatalf("expected <=64-step window to retain full 319 VisIDs, got %d", len(nd.VisIDs))
		}
	}
}
