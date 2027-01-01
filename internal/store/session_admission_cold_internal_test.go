package store

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
)

// TestColdVerifyProofExactWarmHandoffAndDiamondAncestors white-box verifies that coldVerifySessionTx:
//  1. Operates inside a single ReadOnly Repeatable Read snapshot (deferred Rollback) on both empty,
//     small (<=64 steps), and large (>64 steps) sessions, and on hasReuse=true & hasReuse=false paths.
//  2. Records diamond ancestor projections (referenced both at depth=0 by one step and at depth>0 by another)
//     in proof.ancestorIDs, excludes unused sm_thread_sources from proof.sourceIDs, sorts artTuples &
//     projTuples strictly by CTID, and produces a proof that verifyWarmSessionExactTx immediately accepts.
func TestColdVerifyProofExactWarmHandoffAndDiamondAncestors(t *testing.T) {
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

	const scope = "cold-wb-proof"
	seed := New(pool, scope)
	if err := seed.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	// 1. Empty 0-step session cold -> warm proof handoff.
	{
		s0 := New(pool, scope)
		tx, err := s0.beginReadOnlySnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		var prof SessionStageProfile
		st, err := s0.coldVerifySessionTx(ctx, tx, "sess-empty-0", true, &prof)
		if err != nil || st.totalSteps != 0 {
			t.Fatalf("empty session coldVerify: st=%+v err=%v", st, err)
		}
		proof, ok := s0.sessVisCache.get(scope, "sess-empty-0")
		if !ok || proof == nil {
			t.Fatalf("expected cached empty session proof")
		}
		hit, warmSt, err := s0.verifyWarmSessionExactTx(ctx, tx, "sess-empty-0", proof, &prof)
		if err != nil || !hit || warmSt != st {
			t.Fatalf("empty session warm handoff: hit=%v st=%+v err=%v", hit, warmSt, err)
		}
		_ = tx.Rollback(ctx)
	}

	// 2. Large (>64 steps) mixed chunked + inline session with a diamond ancestor projection
	// (proj-diamond-root is referenced directly at depth=0 by step 1 AND as depth=1 parent by step 2)
	// plus an unused sm_thread_sources row ('src-unused-prefix').
	chunkBody := []byte(strings.Repeat("0123456789abcdef-chunked-line-for-whitebox-proof\n", 1600)) // ~78 KiB (>64 KiB -> 2 chunks)
	if err := seed.PG().PutSource(ctx, scope, "src-wb-chunk", chunkBody); err != nil {
		t.Fatal(err)
	}
	inlineBody := []byte("[user step=1] diamond root inline body\n")
	if err := seed.PG().PutSource(ctx, scope, "src-wb-inline", inlineBody); err != nil {
		t.Fatal(err)
	}
	if err := seed.PG().PutSource(ctx, scope, "src-unused-prefix", []byte("unused\n")); err != nil {
		t.Fatal(err)
	}
	if err := seed.RecordThreadSource(ctx, "pi:wb", "sess-wb-large", "src-unused-prefix", "/tmp/ws-wb"); err != nil {
		t.Fatal(err)
	}

	if err := seed.PG().PutProjection(ctx, scope, pgstore.Projection{
		ID: "proj-diamond-root", Source: "src-wb-inline", Start: 0, End: len(inlineBody), Body: string(inlineBody),
	}); err != nil {
		t.Fatal(err)
	}
	if err := seed.PG().PutProjection(ctx, scope, pgstore.Projection{
		ID: "proj-diamond-child", Source: "src-wb-inline", Parent: "proj-diamond-root",
		Start: 0, End: 14, Body: string(inlineBody[:14]),
	}); err != nil {
		t.Fatal(err)
	}
	// Step 1 uses proj-diamond-root directly (depth 0); Step 2 uses proj-diamond-child (depth 1 -> proj-diamond-root).
	if err := seed.PG().PutArtifact(ctx, scope, "sess-wb-large", pgstore.HGArtifact{
		ID: "art-wb-0001", Kind: pgstore.HGMessage, Step: 1, Body: "root msg", ProjectionID: "proj-diamond-root",
	}); err != nil {
		t.Fatal(err)
	}
	if err := seed.PG().PutArtifact(ctx, scope, "sess-wb-large", pgstore.HGArtifact{
		ID: "art-wb-0002", Kind: pgstore.HGToolCall, Step: 2, Body: `smash_recall {"query":"diamond"}`, ProjectionID: "proj-diamond-child",
	}); err != nil {
		t.Fatal(err)
	}
	for i := 3; i <= 90; i++ {
		st := (i - 3) * 64
		en := st + 48
		pid := fmt.Sprintf("proj-wb-ch-%04d", i)
		aid := fmt.Sprintf("art-wb-%04d", i)
		_ = sha256.Sum256(chunkBody[st:en])
		if err := seed.PG().PutProjection(ctx, scope, pgstore.Projection{
			ID: pid, Source: "src-wb-chunk", Start: st, End: en, Body: string(chunkBody[st:en]),
		}); err != nil {
			t.Fatal(err)
		}
		if err := seed.PG().PutArtifact(ctx, scope, "sess-wb-large", pgstore.HGArtifact{
			ID: aid, Kind: pgstore.HGMessage, Step: i, Body: fmt.Sprintf("msg %d", i), ProjectionID: pid,
		}); err != nil {
			t.Fatal(err)
		}
	}

	for _, hasReuse := range []bool{true, false} {
		sCold := New(pool, scope)
		tx, err := sCold.beginReadOnlySnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var prof SessionStageProfile
		stats, err := sCold.coldVerifySessionTx(ctx, tx, "sess-wb-large", hasReuse, &prof)
		if err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("hasReuse=%v coldVerifySessionTx: %v", hasReuse, err)
		}
		if stats.totalSteps != 90 || stats.toolCount != 1 || stats.msgCount != 89 || !stats.m0Anchored {
			_ = tx.Rollback(ctx)
			t.Fatalf("hasReuse=%v unexpected stats: %+v", hasReuse, stats)
		}
		if hasReuse && stats.smashStepCount != 1 {
			_ = tx.Rollback(ctx)
			t.Fatalf("expected smashStepCount=1 with hasReuse=true, got %d", stats.smashStepCount)
		}

		proof, ok := sCold.sessVisCache.get(scope, "sess-wb-large")
		if !ok || proof == nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("hasReuse=%v missing cached proof", hasReuse)
		}
		wantSources := []string{"src-wb-chunk", "src-wb-inline"}
		if !slices.Equal(proof.sourceIDs, wantSources) {
			_ = tx.Rollback(ctx)
			t.Fatalf("proof.sourceIDs=%v, want %v (must exclude unused sm_thread_sources)", proof.sourceIDs, wantSources)
		}
		wantAnc := []string{"proj-diamond-root"}
		if !slices.Equal(proof.ancestorIDs, wantAnc) {
			_ = tx.Rollback(ctx)
			t.Fatalf("proof.ancestorIDs=%v, want %v (must include diamond root reached at depth>0)", proof.ancestorIDs, wantAnc)
		}
		if !slices.IsSortedFunc(proof.artTuples, cmpTupleCTID) || !slices.IsSortedFunc(proof.projTuples, cmpTupleCTID) {
			_ = tx.Rollback(ctx)
			t.Fatalf("expected artTuples and projTuples strictly sorted by CTID")
		}

		var warmProf SessionStageProfile
		hit, warmStats, err := sCold.verifyWarmSessionExactTx(ctx, tx, "sess-wb-large", proof, &warmProf)
		_ = tx.Rollback(ctx)
		if err != nil || !hit || warmStats != stats {
			t.Fatalf("hasReuse=%v verifyWarmSessionExactTx handoff failed: hit=%v warmStats=%+v want=%+v err=%v",
				hasReuse, hit, warmStats, stats, err)
		}
	}

	// 3. Non-NULL empty-string parent_projection_id ('') resolving to valid projection_id = ''
	// must record "" in proof.ancestorIDs and pass verifyWarmSessionExactTx.
	emptyAncBody := []byte("whitebox empty-id ancestor source\n")
	if err := seed.PG().PutSource(ctx, scope, "src-wb-empty-anc", emptyAncBody); err != nil {
		t.Fatal(err)
	}
	emptyAncSum := sha256.Sum256(emptyAncBody)
	inlineSum := sha256.Sum256(inlineBody)
	if _, err := pool.Exec(ctx, `
		INSERT INTO pm_projections (scope, projection_id, source_id, parent_projection_id, byte_start, byte_end, digest, body, is_meta, branch_state)
		VALUES
		  ($1, '', 'src-wb-empty-anc', NULL, 0, $2, $3, $4, false, 'active'),
		  ($1, 'proj-wb-has-empty-parent', 'src-wb-inline', '', 0, $5, $6, $7, false, 'active')`,
		scope, len(emptyAncBody), emptyAncSum[:], string(emptyAncBody),
		len(inlineBody), inlineSum[:], string(inlineBody)); err != nil {
		t.Fatalf("insert empty-id ancestor & child: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO pm_hg_artifacts (scope, session_id, artifact_id, kind, step_idx, body, projection_id)
		VALUES ($1, 'sess-wb-empty-anc', 'art-wb-ep-1', 'message', 1, 'child of empty-id', 'proj-wb-has-empty-parent')`, scope); err != nil {
		t.Fatal(err)
	}
	{
		sEP := New(pool, scope)
		tx, err := sEP.beginReadOnlySnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		var prof SessionStageProfile
		st, err := sEP.coldVerifySessionTx(ctx, tx, "sess-wb-empty-anc", true, &prof)
		if err != nil || st.totalSteps != 1 {
			t.Fatalf("coldVerifySessionTx on valid empty-id ancestor failed: st=%+v err=%v", st, err)
		}
		proof, ok := sEP.sessVisCache.get(scope, "sess-wb-empty-anc")
		if !ok || !slices.Equal(proof.ancestorIDs, []string{""}) {
			t.Fatalf("expected proof.ancestorIDs=[\"\"], got %q", proof.ancestorIDs)
		}
		if !slices.Equal(proof.sourceIDs, []string{"src-wb-empty-anc", "src-wb-inline"}) {
			t.Fatalf("expected proof.sourceIDs=[src-wb-empty-anc src-wb-inline], got %v", proof.sourceIDs)
		}
		hit, warmSt, err := sEP.verifyWarmSessionExactTx(ctx, tx, "sess-wb-empty-anc", proof, &prof)
		if err != nil || !hit || warmSt != st {
			t.Fatalf("warm handoff on empty-id ancestor failed: hit=%v st=%+v err=%v", hit, warmSt, err)
		}
		_ = tx.Rollback(ctx)
	}
}
