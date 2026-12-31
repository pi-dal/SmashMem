package store_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestFastVisibilityParityAndMVCCDriftDetection(t *testing.T) {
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

	s := store.New(pool, "fast-vis-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	// Create 4 memories:
	//   mBase (standalone)
	//   mReq  --requires--> mBase
	//   mRel  --related---> mBase
	//   mTamper (will have its source body mutated in-place to simulate drift)
	mBase, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:      "mem-base",
		Title:    "Base invariant",
		Body:     "Core truth grounded in M0.",
		UnitType: "fact",
		Origin:   "manual",
	})
	if err != nil {
		t.Fatalf("AddMemory mBase: %v", err)
	}
	_, err = s.AddMemory(ctx, store.AddMemoryInput{
		Doc:      "mem-req",
		Title:    "Requires base",
		Body:     "Depends on mem-base.",
		UnitType: "decision",
		Origin:   "manual",
		Links: []pgstore.Link{{
			Src:  "e1",
			Kind: "requires",
			Dst:  pgstore.Anchor{Doc: mBase.Doc, Revision: mBase.Revision, EID: mBase.EID},
		}},
	})
	if err != nil {
		t.Fatalf("AddMemory mReq: %v", err)
	}
	_, err = s.AddMemory(ctx, store.AddMemoryInput{
		Doc:      "mem-rel",
		Title:    "Related to base",
		Body:     "Weak association only.",
		UnitType: "fact",
		Origin:   "manual",
		Links: []pgstore.Link{{
			Src:  "e1",
			Kind: "related",
			Dst:  pgstore.Anchor{Doc: mBase.Doc, Revision: mBase.Revision, EID: mBase.EID},
		}},
	})
	if err != nil {
		t.Fatalf("AddMemory mRel: %v", err)
	}
	mTamper, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:      "mem-tamper",
		Title:    "Tamper target",
		Body:     "Original untouched payload.",
		UnitType: "fact",
		Origin:   "manual",
	})
	if err != nil {
		t.Fatalf("AddMemory mTamper: %v", err)
	}

	assertParity := func(label string, wantCount int) {
		t.Helper()
		st, err := s.Stats(ctx)
		if err != nil {
			t.Fatalf("%s: Stats: %v", label, err)
		}
		kernelCnt, err := s.PG().CountClosureAware(ctx, s.Scope(), "")
		if err != nil {
			t.Fatalf("%s: CountClosureAware: %v", label, err)
		}
		if st.ClosureVisibleD != kernelCnt || st.ClosureVisibleD != wantCount {
			t.Fatalf("%s: ClosureVisibleD=%d kernel=%d want=%d", label, st.ClosureVisibleD, kernelCnt, wantCount)
		}
	}

	// 1. Cold + warm cache parity (all 4 healthy).
	assertParity("initial-cold", 4)
	assertParity("initial-warm", 4)

	// 2. Withdraw mBase's M0 source -> mBase AND mReq (requires) must become
	//    uncountable while mRel (related) and mTamper stay countable (count=2).
	var baseSrc string
	for _, src := range mBase.ProjectionSources {
		baseSrc = src
		break
	}
	if baseSrc == "" {
		t.Fatalf("expected source for mBase")
	}
	if err := s.PG().WithdrawSource(ctx, s.Scope(), baseSrc); err != nil {
		t.Fatalf("WithdrawSource: %v", err)
	}
	assertParity("after-withdraw", 2)

	// 3. Adversarial drift check: warm cache first, then tamper with mTamper's
	//    source body directly in PostgreSQL (bypassing triggers via session_replication_role
	//    or disabling trigger in test schema) to verify MVCC xmin/ctid invalidates cache!
	var tamperSrc string
	for _, src := range mTamper.ProjectionSources {
		tamperSrc = src
		break
	}
	if _, err := pool.Exec(ctx, `ALTER TABLE pm_sources DISABLE TRIGGER USER`); err != nil {
		t.Fatalf("disable trigger: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE pm_sources SET body = convert_to('CORRUPTED BYTES', 'UTF8') WHERE scope=$1 AND source_id=$2`, s.Scope(), tamperSrc); err != nil {
		t.Fatalf("tamper update: %v", err)
	}
	if _, err := pool.Exec(ctx, `ALTER TABLE pm_sources ENABLE TRIGGER USER`); err != nil {
		t.Fatalf("enable trigger: %v", err)
	}

	// Must immediately detect drift (only mRel remains countable -> 1).
	assertParity("after-mvcc-drift", 1)

	// ListMemories checks entry-level Visible_T (pm_entry_reason IS NULL), so
	// mem-base (withdrawn) and mem-tamper (MVCC-detected drift) MUST be withheld,
	// while mem-rel and mem-req (own M0 sources intact) remain returned.
	mems, err := s.ListMemories(ctx, "", "", "", 10)
	if err != nil {
		t.Fatalf("ListMemories: %v", err)
	}
	gotDocs := map[string]bool{}
	for _, m := range mems {
		gotDocs[m.Doc] = true
	}
	if len(mems) != 2 || !gotDocs["mem-rel"] || !gotDocs["mem-req"] || gotDocs["mem-base"] || gotDocs["mem-tamper"] {
		t.Fatalf("ListMemories after withdraw+drift = %v, want {mem-rel, mem-req}", gotDocs)
	}

	// Diary graph with VisibleDiaryOnly=true must also exclude mem-base & mem-tamper,
	// and search for tampered body must NOT leak mem-tamper.
	g, err := s.BuildThreeLayerGraph(ctx, store.GraphQueryOptions{
		IncludeD:         true,
		VisibleDiaryOnly: true,
		LimitPerLayer:    50,
	})
	if err != nil {
		t.Fatalf("BuildThreeLayerGraph: %v", err)
	}
	gotGraph := map[string]bool{}
	for _, n := range g.Nodes {
		gotGraph[n.RawID] = true
	}
	if len(g.Nodes) != 2 || !gotGraph["mem-rel"] || !gotGraph["mem-req"] || gotGraph["mem-base"] || gotGraph["mem-tamper"] {
		t.Fatalf("VisibleDiaryOnly nodes = %v, want {mem-rel, mem-req}", gotGraph)
	}
	gSearch, err := s.BuildThreeLayerGraph(ctx, store.GraphQueryOptions{
		IncludeD:      true,
		Query:         "untouched",
		LimitPerLayer: 50,
	})
	if err != nil {
		t.Fatalf("BuildThreeLayerGraph search: %v", err)
	}
	if len(gSearch.Nodes) != 0 {
		t.Fatalf("expected drifted body search to withhold mTamper, got %d nodes", len(gSearch.Nodes))
	}

	// 4. Verify ListMemories pagination fills full limit even when newest rows are withdrawn.
	for i := 0; i < 6; i++ {
		m, err := s.AddMemory(ctx, store.AddMemoryInput{
			Doc:      fmt.Sprintf("mem-page-%02d", i),
			Title:    fmt.Sprintf("Page item %d", i),
			Body:     fmt.Sprintf("Body %d", i),
			UnitType: "fact",
			Origin:   "manual",
		})
		if err != nil {
			t.Fatalf("AddMemory page %d: %v", i, err)
		}
		if i >= 4 {
			for _, src := range m.ProjectionSources {
				if err := s.PG().WithdrawSource(ctx, s.Scope(), src); err != nil {
					t.Fatalf("withdraw page %d: %v", i, err)
				}
			}
		}
	}
	paged, err := s.ListMemories(ctx, "", "", "", 3)
	if err != nil {
		t.Fatalf("ListMemories paged: %v", err)
	}
	if len(paged) != 3 {
		t.Fatalf("expected 3 visible paged memories despite withdrawn newest rows, got %d", len(paged))
	}
	for _, m := range paged {
		if !m.Visible {
			t.Fatalf("ListMemories returned non-visible memory %s", m.Doc)
		}
	}

	// 5. Verify W^up_T upward-withholding parity on Layer E artifacts:
	// Create a session with two artifacts backed by the same M0 source, anchor a
	// memory to artifact #1 that `requires` a withdrawn dependency -> BOTH
	// artifact #1 AND sibling artifact #2 on the same source MUST be withheld
	// by GateEntryAware!
	srcBody := []byte("step-one-payload\nstep-two-payload\n")
	if err := s.PG().PutSource(ctx, s.Scope(), "src-wup-test", srcBody); err != nil {
		t.Fatalf("PutSource wup: %v", err)
	}
	if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "proj-wup-1", Source: "src-wup-test", Start: 0, End: 16, Body: "step-one-payload"}); err != nil {
		t.Fatalf("PutProjection 1: %v", err)
	}
	if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "proj-wup-2", Source: "src-wup-test", Start: 17, End: 33, Body: "step-two-payload"}); err != nil {
		t.Fatalf("PutProjection 2: %v", err)
	}
	if err := s.PG().PutArtifact(ctx, s.Scope(), "sess-wup", pgstore.HGArtifact{ID: "art-wup-1", Kind: pgstore.HGMessage, Step: 1, Body: "step-one-payload", ProjectionID: "proj-wup-1"}); err != nil {
		t.Fatalf("PutArtifact 1: %v", err)
	}
	if err := s.PG().PutArtifact(ctx, s.Scope(), "sess-wup", pgstore.HGArtifact{ID: "art-wup-2", Kind: pgstore.HGMessage, Step: 2, Body: "step-two-payload", ProjectionID: "proj-wup-2"}); err != nil {
		t.Fatalf("PutArtifact 2: %v", err)
	}
	_, err = s.AddMemory(ctx, store.AddMemoryInput{
		Doc:      "mem-wup-broken",
		Title:    "Cites proj-wup-1 and requires withdrawn mem-base",
		Body:     "Should trigger W^up_T withholding on src-wup-test artifacts.",
		UnitType: "decision",
		Origin:   "manual",
		Manifest: []string{"proj-wup-1"},
		Links: []pgstore.Link{{
			Src:  "e1",
			Kind: "requires",
			Dst:  pgstore.Anchor{Doc: mBase.Doc, Revision: mBase.Revision, EID: mBase.EID},
		}},
	})
	if err != nil {
		t.Fatalf("AddMemory mem-wup-broken: %v", err)
	}
	gE, err := s.BuildThreeLayerGraph(ctx, store.GraphQueryOptions{
		IncludeE:      true,
		Focus:         "E:sess-wup/art-wup-1",
		LimitPerLayer: 20,
	})
	if err != nil {
		t.Fatalf("BuildThreeLayerGraph E wup: %v", err)
	}
	seenWup := map[string]string{}
	for _, n := range gE.Nodes {
		if n.Layer == "E" {
			seenWup[n.RawID] = n.Status
		}
	}
	if seenWup["art-wup-1"] != "withheld" || seenWup["art-wup-2"] != "withheld" {
		t.Fatalf("expected W^up_T to withhold both art-wup-1 and sibling art-wup-2, got %v", seenWup)
	}
}
