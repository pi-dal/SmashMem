package importers_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestIncrementalExactRewindReforkAndAllReadPaths(t *testing.T) {
	srv, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	defer srv.Stop()

	ctx := context.Background()
	pool, clean, err := srv.Schema(ctx)
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	defer clean()

	s := store.New(pool, "inc-rewind")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	dir := t.TempDir()
	piFile := filepath.Join(dir, "pi-rewind.jsonl")
	mgr := importers.NewManager(s, config.SourcesConfig{PiDir: dir})
	const tid = "pi:pi-rewind"
	const ws = "/tmp/ws-inc-rewind"

	lines := buildPiJSONLLines("pi-rewind", ws, 6)
	mt := time.Now().Add(-time.Hour)
	writeAndImport := func(rows []string) importers.ImportReport {
		t.Helper()
		mt = mt.Add(time.Second)
		if err := os.WriteFile(piFile, []byte(strings.Join(rows, "\n")+"\n"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if err := os.Chtimes(piFile, mt, mt); err != nil {
			t.Fatalf("Chtimes: %v", err)
		}
		rep, err := mgr.Import(ctx, "pi", 10)
		if err != nil || rep.Errors != 0 || rep.Imported != 1 {
			t.Fatalf("Import failed: rep=%+v err=%v", rep, err)
		}
		return rep
	}

	assertAllReadPathsExact := func(label string, wantSteps int, mustHaveMarker, mustNotHaveMarker string) (store.Thread, string) {
		t.Helper()
		th, arts, steps, err := s.ThreadDetail(ctx, tid)
		if err != nil {
			t.Fatalf("%s ThreadDetail: %v", label, err)
		}
		if th.ArtifactCount != wantSteps || th.TurnCount != wantSteps || len(arts) != wantSteps || len(steps) != wantSteps {
			t.Fatalf("%s ThreadDetail mismatch: meta(turns=%d,arts=%d) actual(arts=%d,steps=%d) want=%d",
				label, th.TurnCount, th.ArtifactCount, len(arts), len(steps), wantSteps)
		}

		gt, gArts, err := s.GetThread(ctx, tid)
		if err != nil {
			t.Fatalf("%s GetThread: %v", label, err)
		}
		if gt.SessionID != th.SessionID || gt.SourceID != th.SourceID || len(gArts) != wantSteps {
			t.Fatalf("%s GetThread mismatch: got sess=%s len=%d want sess=%s len=%d",
				label, gt.SessionID, len(gArts), th.SessionID, wantSteps)
		}

		pg, err := s.ThreadStepsPage(ctx, tid, store.ThreadStepsPageOptions{
			Offset:        0,
			Limit:         100,
			IncludeTools:  true,
			IncludeThread: true,
		})
		if err != nil {
			t.Fatalf("%s ThreadStepsPage: %v", label, err)
		}
		if pg.TotalSteps != wantSteps || len(pg.Steps) != wantSteps || pg.SessionID != th.SessionID {
			t.Fatalf("%s ThreadStepsPage mismatch: total=%d len=%d sess=%s want=%d",
				label, pg.TotalSteps, len(pg.Steps), pg.SessionID, wantSteps)
		}

		act, err := s.ThreadActivity(ctx, tid, "", 10)
		if err != nil {
			t.Fatalf("%s ThreadActivity: %v", label, err)
		}
		if act.ArtifactCount != wantSteps || act.TurnCount != wantSteps || act.SessionID != th.SessionID || act.SourceID != th.SourceID {
			t.Fatalf("%s ThreadActivity mismatch: %+v want steps=%d", label, act, wantSteps)
		}

		rg, err := s.BuildReActGraph(ctx, tid, "session", 0, 100)
		if err != nil {
			t.Fatalf("%s BuildReActGraph: %v", label, err)
		}
		if rg.Thread.SessionID != th.SessionID || rg.TotalSteps != wantSteps || rg.Stats.Artifacts != wantSteps {
			t.Fatalf("%s BuildReActGraph mismatch: sess=%s totalSteps=%d statsArts=%d want=%d",
				label, rg.Thread.SessionID, rg.TotalSteps, rg.Stats.Artifacts, wantSteps)
		}

		g3, err := s.BuildThreeLayerGraph(ctx, store.GraphQueryOptions{
			IncludeE:      true,
			IncludeM0:     true,
			LimitPerLayer: 50,
			Focus:         "M0:" + th.SourceID,
		})
		if err != nil {
			t.Fatalf("%s BuildThreeLayerGraph: %v", label, err)
		}
		activeENodes := 0
		for _, n := range g3.Nodes {
			if n.Layer == "E" {
				if sid, _ := n.Properties["session_id"].(string); sid == th.SessionID {
					activeENodes++
				}
			}
		}
		if activeENodes != wantSteps {
			t.Fatalf("%s BuildThreeLayerGraph E nodes for active session %s: got %d want %d", label, th.SessionID, activeENodes, wantSteps)
		}

		bt, err := s.PG().Backtrace(ctx, s.Scope(), th.SessionID, arts[len(arts)-1].ID, 256*1024)
		if err != nil {
			t.Fatalf("%s Backtrace: %v", label, err)
		}
		// Backtrace returns strict causal ancestors Vis(output) of the final step (wantSteps - 1).
		if len(bt.Selected) != wantSteps-1 {
			t.Fatalf("%s Backtrace selected=%d want=%d", label, len(bt.Selected), wantSteps-1)
		}
		for _, sel := range bt.Selected {
			if sel.Step >= wantSteps {
				t.Fatalf("%s Backtrace leaked step %d >= %d (%s)", label, sel.Step, wantSteps, sel.Body)
			}
			if mustNotHaveMarker != "" && strings.Contains(sel.Body, mustNotHaveMarker) {
				t.Fatalf("%s Backtrace leaked forbidden marker %q in step %d", label, mustNotHaveMarker, sel.Step)
			}
		}

		if mustHaveMarker != "" {
			res, err := s.SearchM0Paged(ctx, store.M0SearchRequest{Query: mustHaveMarker, Workspace: ws, Limit: 10})
			if err != nil {
				t.Fatalf("%s SearchM0Paged(%s): %v", label, mustHaveMarker, err)
			}
			if len(res.Hits) == 0 {
				t.Fatalf("%s expected SearchM0Paged(%s) hit in active workspace %s", label, mustHaveMarker, ws)
			}
		}
		if mustNotHaveMarker != "" {
			res, err := s.SearchM0Paged(ctx, store.M0SearchRequest{Query: mustNotHaveMarker, Workspace: ws, Limit: 10})
			if err != nil {
				t.Fatalf("%s SearchM0Paged(%s): %v", label, mustNotHaveMarker, err)
			}
			if len(res.Hits) != 0 {
				t.Fatalf("%s expected 0 SearchM0Paged(%s) hits after rewind, got %d (%+v)", label, mustNotHaveMarker, len(res.Hits), res.Hits)
			}
		}
		return th, arts[len(arts)-1].Body
	}

	// 1. Initial 4 turns.
	writeAndImport(lines[:5])
	th4a, _ := assertAllReadPathsExact("v1-4turns", 4, "unique_marker_0004", "")

	// 2. Append linearly to 6 turns (must reuse prefix!).
	writeAndImport(lines[:7])
	if got := mgr.IncrementalStats().PrefixReused; got != 1 {
		t.Fatalf("expected 1 prefix reuse on 4->6 linear append, got %d", got)
	}
	th6, _ := assertAllReadPathsExact("v2-6turns", 6, "unique_marker_0006", "")
	if th6.SessionID != th4a.SessionID {
		t.Fatalf("linear append should stay on session %s, got %s", th4a.SessionID, th6.SessionID)
	}

	// 3. Exact rewind back to original 4 turns (must isolate into a new clean session, NOT collide with 6-step session!).
	writeAndImport(lines[:5])
	th4b, _ := assertAllReadPathsExact("v3-exact-rewind-4", 4, "unique_marker_0004", "unique_marker_0005")
	if th4b.SessionID == th6.SessionID {
		t.Fatalf("exact rewind reused mutated 6-step session %s", th6.SessionID)
	}
	if th4b.SourceID == th4a.SourceID || th4b.SourceID == th6.SourceID {
		t.Fatalf("exact rewind reused old source_id %s", th4b.SourceID)
	}

	// 4. Re-fork from the rewound 4-turn state with brand-new steps 5' and 6' (must incrementally append onto th4b!).
	refork := append([]string(nil), lines[:7]...)
	refork[5] = strings.ReplaceAll(refork[5], "unique_marker_0005", "refork_marker_0005")
	refork[6] = strings.ReplaceAll(refork[6], "unique_marker_0006", "refork_marker_0006")
	writeAndImport(refork)
	if got := mgr.IncrementalStats().PrefixReused; got != 2 {
		t.Fatalf("expected prefix reuse on rewound-4 -> refork-6', got %d", got)
	}
	thRefork, lastBody := assertAllReadPathsExact("v4-refork-6", 6, "refork_marker_0006", "unique_marker_0006")
	if thRefork.SessionID != th4b.SessionID {
		t.Fatalf("re-fork linear append should extend rewound session %s, got %s", th4b.SessionID, thRefork.SessionID)
	}
	if !strings.Contains(lastBody, "refork_marker_0006") {
		t.Fatalf("expected refork step 6 body, got %q", lastBody)
	}

	// 5. Second exact rewind back to the same 4 turns (gen:2 must stay clean too!).
	writeAndImport(lines[:5])
	th4c, _ := assertAllReadPathsExact("v5-second-exact-rewind-4", 4, "unique_marker_0004", "refork_marker_0005")
	if th4c.SessionID == th4a.SessionID || th4c.SessionID == th4b.SessionID {
		t.Fatalf("second exact rewind collided with prior session %s", th4c.SessionID)
	}

	// 6. CaptureConversation 4 -> 6 -> exact rewind to 4 must also stay strictly consistent.
	capMsgs := func(n int, suffix string) []importers.CaptureMessage {
		out := make([]importers.CaptureMessage, n)
		for i := 0; i < n; i++ {
			role := "user"
			if i%2 == 1 {
				role = "assistant"
			}
			out[i] = importers.CaptureMessage{
				Role:    role,
				Content: fmt.Sprintf("capture turn %d marker_%s_%02d", i+1, suffix, i+1),
			}
		}
		return out
	}
	if _, err := mgr.CaptureConversation(ctx, importers.CaptureRequest{
		ThreadID: "cap-rewind", SourceKind: "magpie", Workspace: ws, Messages: capMsgs(4, "base"),
	}); err != nil {
		t.Fatalf("Capture 4: %v", err)
	}
	if _, err := mgr.CaptureConversation(ctx, importers.CaptureRequest{
		ThreadID: "cap-rewind", SourceKind: "magpie", Workspace: ws, Messages: capMsgs(6, "base"),
	}); err != nil {
		t.Fatalf("Capture 6: %v", err)
	}
	if _, err := mgr.CaptureConversation(ctx, importers.CaptureRequest{
		ThreadID: "cap-rewind", SourceKind: "magpie", Workspace: ws, Messages: capMsgs(4, "base"),
	}); err != nil {
		t.Fatalf("Capture exact rewind 4: %v", err)
	}
	capTh, capArts, capSteps, err := s.ThreadDetail(ctx, "magpie:cap-rewind")
	if err != nil {
		t.Fatalf("Capture ThreadDetail: %v", err)
	}
	if capTh.ArtifactCount != 4 || len(capArts) != 4 || len(capSteps) != 4 {
		t.Fatalf("Capture exact rewind mismatch: meta=%d arts=%d steps=%d", capTh.ArtifactCount, len(capArts), len(capSteps))
	}
}

func TestIncrementalAtomicFailureIsolationConcurrencyCancelAndRetry(t *testing.T) {
	srv, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	defer srv.Stop()

	ctx := context.Background()
	pool, clean, err := srv.Schema(ctx)
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	defer clean()

	s := store.New(pool, "inc-atomic")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	dir := t.TempDir()
	piFile := filepath.Join(dir, "pi-atomic.jsonl")
	mgr := importers.NewManager(s, config.SourcesConfig{PiDir: dir})
	const tid = "pi:pi-atomic"
	const ws = "/tmp/ws-inc-atomic"

	lines := buildPiJSONLLines("pi-atomic", ws, 6)
	mt := time.Now().Add(-time.Hour)
	writeFile := func(rows []string) {
		t.Helper()
		mt = mt.Add(time.Second)
		if err := os.WriteFile(piFile, []byte(strings.Join(rows, "\n")+"\n"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if err := os.Chtimes(piFile, mt, mt); err != nil {
			t.Fatalf("Chtimes: %v", err)
		}
	}

	// 1. Seed clean 4-turn session.
	writeFile(lines[:5])
	rep, err := mgr.Import(ctx, "pi", 10)
	if err != nil || rep.Imported != 1 || rep.Errors != 0 {
		t.Fatalf("seed import: rep=%+v err=%v", rep, err)
	}
	thBefore, _, stepsBefore, err := s.ThreadDetail(ctx, tid)
	if err != nil || len(stepsBefore) != 4 {
		t.Fatalf("seed ThreadDetail: len=%d err=%v", len(stepsBefore), err)
	}

	countRows := func(table string) int {
		t.Helper()
		var n int
		if err := s.DB().QueryRow(ctx, "SELECT COUNT(*) FROM "+table+" WHERE scope=$1", s.Scope()).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		return n
	}
	srcCntBefore := countRows("pm_sources")
	projCntBefore := countRows("pm_projections")
	artCntBefore := countRows("pm_hg_artifacts")
	heCntBefore := countRows("pm_hg_hyperedges")
	tsCntBefore := countRows("sm_thread_sources")

	// 2. Simulate failure at step 5 hyperedge write -> ENTIRE incremental tx must roll back atomically!
	if _, err := s.DB().Exec(ctx, `ALTER TABLE pm_hg_hyperedges ADD CONSTRAINT test_fail_step5 CHECK (step_idx <= 4)`); err != nil {
		t.Fatalf("add check constraint: %v", err)
	}
	writeFile(lines[:7])
	repFail, err := mgr.Import(ctx, "pi", 10)
	if err != nil {
		t.Fatalf("Import transport err: %v", err)
	}
	if repFail.Imported != 0 || repFail.Errors != 1 {
		t.Fatalf("expected failed import (imported=0 errors=1), got %+v", repFail)
	}

	// Verify ZERO leaked rows across M0, E, sm_threads, sm_thread_sources, and sm_ingest_checkpoints!
	thAfterFail, _, stepsAfterFail, err := s.ThreadDetail(ctx, tid)
	if err != nil {
		t.Fatalf("ThreadDetail after failure: %v", err)
	}
	if thAfterFail.SourceID != thBefore.SourceID || thAfterFail.SessionID != thBefore.SessionID ||
		thAfterFail.ArtifactCount != 4 || len(stepsAfterFail) != 4 {
		t.Fatalf("published session corrupted by failed append: before=%+v after=%+v steps=%d", thBefore, thAfterFail, len(stepsAfterFail))
	}
	if got := countRows("pm_sources"); got != srcCntBefore {
		t.Fatalf("pm_sources leaked rows on failed append: before=%d after=%d", srcCntBefore, got)
	}
	if got := countRows("pm_projections"); got != projCntBefore {
		t.Fatalf("pm_projections leaked rows on failed append: before=%d after=%d", projCntBefore, got)
	}
	if got := countRows("pm_hg_artifacts"); got != artCntBefore {
		t.Fatalf("pm_hg_artifacts leaked rows on failed append: before=%d after=%d", artCntBefore, got)
	}
	if got := countRows("pm_hg_hyperedges"); got != heCntBefore {
		t.Fatalf("pm_hg_hyperedges leaked rows on failed append: before=%d after=%d", heCntBefore, got)
	}
	if got := countRows("sm_thread_sources"); got != tsCntBefore {
		t.Fatalf("sm_thread_sources leaked rows on failed append: before=%d after=%d", tsCntBefore, got)
	}

	// 3. Drop fault constraint and retry -> must cleanly reuse prefix and land at 6 steps!
	if _, err := s.DB().Exec(ctx, `ALTER TABLE pm_hg_hyperedges DROP CONSTRAINT test_fail_step5`); err != nil {
		t.Fatalf("drop check constraint: %v", err)
	}
	reuseBefore := mgr.IncrementalStats().PrefixReused
	repRetry, err := mgr.Import(ctx, "pi", 10)
	if err != nil || repRetry.Imported != 1 || repRetry.Errors != 0 {
		t.Fatalf("retry import failed: rep=%+v err=%v", repRetry, err)
	}
	if mgr.IncrementalStats().PrefixReused != reuseBefore+1 {
		t.Fatalf("expected clean incremental retry to reuse prefix: before=%d after=%d", reuseBefore, mgr.IncrementalStats().PrefixReused)
	}
	th6, _, steps6, err := s.ThreadDetail(ctx, tid)
	if err != nil || th6.ArtifactCount != 6 || len(steps6) != 6 || th6.SessionID != thBefore.SessionID {
		t.Fatalf("retry ThreadDetail mismatch: th=%+v len=%d err=%v", th6, len(steps6), err)
	}

	// 4. Context cancellation must not corrupt the published 6-step session.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	_, _ = mgr.CaptureConversation(cancelCtx, importers.CaptureRequest{
		ThreadID:   "pi-atomic",
		SourceKind: "pi",
		Workspace:  ws,
		Messages:   []importers.CaptureMessage{{Role: "user", Content: "canceled payload"}},
	})
	thStill6, _, stepsStill6, err := s.ThreadDetail(ctx, tid)
	if err != nil || thStill6.ArtifactCount != 6 || len(stepsStill6) != 6 {
		t.Fatalf("canceled call perturbed session: th=%+v len=%d err=%v", thStill6, len(stepsStill6), err)
	}

	// 5. Concurrent CaptureConversation goroutines racing on the same thread must serialize cleanly.
	const concThread = "cap-race-thread"
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := 0; g < 6; g++ {
		wg.Add(1)
		n := 2 + g
		go func(turnCount int) {
			defer wg.Done()
			msgs := make([]importers.CaptureMessage, turnCount)
			for i := 0; i < turnCount; i++ {
				role := "user"
				if i%2 == 1 {
					role = "assistant"
				}
				msgs[i] = importers.CaptureMessage{
					Role:    role,
					Content: fmt.Sprintf("race message turn %d payload", i+1),
				}
			}
			if _, err := mgr.CaptureConversation(ctx, importers.CaptureRequest{
				ThreadID:   concThread,
				SourceKind: "magpie",
				Workspace:  ws,
				Messages:   msgs,
			}); err != nil {
				errs <- err
			}
		}(n)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("concurrent CaptureConversation failed: %v", e)
	}
	raceTh, raceArts, raceSteps, err := s.ThreadDetail(ctx, "magpie:"+concThread)
	if err != nil {
		t.Fatalf("concurrent ThreadDetail: %v", err)
	}
	if raceTh.ArtifactCount != len(raceArts) || len(raceArts) != len(raceSteps) || raceTh.ArtifactCount < 2 {
		t.Fatalf("concurrent race left inconsistent metadata vs artifacts: meta=%d arts=%d steps=%d",
			raceTh.ArtifactCount, len(raceArts), len(raceSteps))
	}
	cp, hasCP, err := s.GetIngestCheckpoint(ctx, "magpie:"+concThread)
	if err != nil || !hasCP {
		t.Fatalf("missing checkpoint after concurrent capture: has=%v err=%v", hasCP, err)
	}
	tipOK, err := s.VerifySessionTip(ctx, cp.SessionID, cp.ArtifactCount, cp.LastStep, cp.LastEmittedEdge)
	if err != nil || !tipOK {
		t.Fatalf("checkpoint tip diverged from DB after concurrent capture: ok=%v err=%v cp=%+v", tipOK, err, cp)
	}
}

func TestIncrementalWorkspaceReassignmentIsolationAndAntiResurrection(t *testing.T) {
	srv, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	defer srv.Stop()

	ctx := context.Background()
	pool, clean, err := srv.Schema(ctx)
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	defer clean()

	s := store.New(pool, "inc-ws")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	dir := t.TempDir()
	piFile := filepath.Join(dir, "pi-ws.jsonl")
	mgr := importers.NewManager(s, config.SourcesConfig{PiDir: dir})
	const tid = "pi:pi-ws"
	const wsA = "/tmp/ws-alpha-iso"
	const wsB = "/tmp/ws-beta-iso"

	linesA := buildPiJSONLLines("pi-ws", wsA, 4)
	linesA[2] = strings.ReplaceAll(linesA[2], "unique_marker_0002", "alpha_only_secret_0002")

	mt := time.Now().Add(-time.Hour)
	writeAndImport := func(rows []string, expectImported int) importers.ImportReport {
		t.Helper()
		mt = mt.Add(time.Second)
		if err := os.WriteFile(piFile, []byte(strings.Join(rows, "\n")+"\n"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if err := os.Chtimes(piFile, mt, mt); err != nil {
			t.Fatalf("Chtimes: %v", err)
		}
		rep, err := mgr.Import(ctx, "pi", 10)
		if err != nil || rep.Errors != 0 {
			t.Fatalf("Import failed: rep=%+v err=%v", rep, err)
		}
		if rep.Imported != expectImported {
			t.Fatalf("Import expected imported=%d got %+v", expectImported, rep)
		}
		return rep
	}

	// 1. Import initial thread in ws-alpha.
	writeAndImport(linesA, 1)
	thA, artsA, _, err := s.ThreadDetail(ctx, tid)
	if err != nil {
		t.Fatalf("ThreadDetail A: %v", err)
	}

	// Distill a memory anchored to ws-alpha's projection, then clear mm.workspace in SQL
	// to test dynamic inference when thread_id is later reassigned to ws-beta.
	memA, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:      "mem-alpha-evidence",
		Title:    "Alpha Workspace Decision",
		Body:     "alpha_memory_keyword decided strictly inside ws-alpha",
		UnitType: "decision",
		ThreadID: tid,
		Manifest: []string{artsA[1].ProjectionID},
	})
	if err != nil {
		t.Fatalf("AddMemory A: %v", err)
	}
	if _, err := s.DB().Exec(ctx, `UPDATE sm_memory_meta SET workspace = '' WHERE scope=$1 AND doc=$2`, s.Scope(), memA.Doc); err != nil {
		t.Fatalf("clear mm.workspace: %v", err)
	}

	// 2. Full rewrite moving the same thread_id from ws-alpha -> ws-beta and replacing alpha_only_secret_0002.
	linesB := buildPiJSONLLines("pi-ws", wsB, 6)
	linesB[2] = strings.ReplaceAll(linesB[2], "unique_marker_0002", "beta_only_marker_0002")
	writeAndImport(linesB, 1)

	thB, artsB, _, err := s.ThreadDetail(ctx, tid)
	if err != nil {
		t.Fatalf("ThreadDetail B: %v", err)
	}
	if thB.Workspace != wsB || thB.SessionID == thA.SessionID || thB.SourceID == thA.SourceID {
		t.Fatalf("expected clean version switch ws-a -> ws-b: A=%+v B=%+v", thA, thB)
	}

	// Workspace M0 search in ws-beta must NEVER return ws-alpha-only content!
	resLeak, err := s.SearchM0Paged(ctx, store.M0SearchRequest{Query: "alpha_only_secret_0002", Workspace: wsB, Limit: 10})
	if err != nil {
		t.Fatalf("SearchM0Paged leak check: %v", err)
	}
	if len(resLeak.Hits) != 0 {
		t.Fatalf("ws-alpha content leaked into ws-beta search: %+v", resLeak.Hits)
	}
	resBeta, err := s.SearchM0Paged(ctx, store.M0SearchRequest{Query: "beta_only_marker_0002", Workspace: wsB, Limit: 10})
	if err != nil || len(resBeta.Hits) == 0 {
		t.Fatalf("expected ws-beta search hit, got len=%d err=%v", len(resBeta.Hits), err)
	}

	// Memory workspace inference must keep mem-alpha-evidence in ws-alpha (NOT teleport it to ws-beta!).
	gotMemA, err := s.GetMemory(ctx, memA.Doc, 0, "e1")
	if err != nil {
		t.Fatalf("GetMemory A after reassignment: %v", err)
	}
	if gotMemA.Workspace != wsA {
		t.Fatalf("GetMemory A workspace drifted to %q, want %q", gotMemA.Workspace, wsA)
	}
	listB, err := s.ListMemoriesWithOpts(ctx, store.ListMemoriesOptions{Workspace: wsB, Limit: 20})
	if err != nil {
		t.Fatalf("ListMemories wsB: %v", err)
	}
	for _, m := range listB {
		if m.Doc == memA.Doc {
			t.Fatalf("ws-alpha memory %s leaked into ws-beta ListMemories", m.Doc)
		}
	}
	ftsB, err := s.ListMemoriesWithOpts(ctx, store.ListMemoriesOptions{Query: "alpha_memory_keyword", Workspace: wsB, Limit: 20})
	if err != nil {
		t.Fatalf("ListMemories FTS wsB: %v", err)
	}
	if len(ftsB) != 0 {
		t.Fatalf("ws-alpha memory leaked into ws-beta FTS search: %+v", ftsB)
	}
	listA, err := s.ListMemoriesWithOpts(ctx, store.ListMemoriesOptions{Workspace: wsA, Limit: 20})
	if err != nil {
		t.Fatalf("ListMemories wsA: %v", err)
	}
	foundA := false
	for _, m := range listA {
		if m.Doc == memA.Doc {
			foundA = true
		}
	}
	if !foundA {
		t.Fatalf("expected ws-alpha memory %s to remain discoverable in ws-alpha", memA.Doc)
	}

	// New memory citing ws-beta projection infers ws-beta.
	memB, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:      "mem-beta-evidence",
		Title:    "Beta Workspace Decision",
		Body:     "beta_memory_keyword decided inside ws-beta",
		UnitType: "decision",
		ThreadID: tid,
		Manifest: []string{artsB[1].ProjectionID},
	})
	if err != nil {
		t.Fatalf("AddMemory B: %v", err)
	}
	if memB.Workspace != wsB {
		t.Fatalf("AddMemory B inferred workspace %q, want %q", memB.Workspace, wsB)
	}

	// Graph M0 focus on historical pinned source preserves ws-alpha while active head shows ws-beta.
	gOld, err := s.BuildThreeLayerGraph(ctx, store.GraphQueryOptions{IncludeM0: true, LimitPerLayer: 20, Focus: "M0:" + thA.SourceID})
	if err != nil {
		t.Fatalf("BuildThreeLayerGraph old M0: %v", err)
	}
	for _, n := range gOld.Nodes {
		if n.ID == "M0:"+thA.SourceID {
			if nws, _ := n.Properties["workspace"].(string); nws != wsA {
				t.Fatalf("historical M0 node %s workspace=%q want %q", n.ID, nws, wsA)
			}
		}
	}

	// Same-turn CaptureConversation workspace change (identical turn bodies, ws-alpha -> ws-beta).
	sameMsgs := []importers.CaptureMessage{
		{Role: "user", Content: "same_turn_ws_check_prompt"},
		{Role: "assistant", Content: "same_turn_ws_check_reply"},
	}
	if _, err := mgr.CaptureConversation(ctx, importers.CaptureRequest{
		ThreadID: "cap-same-turn-ws", SourceKind: "magpie", Workspace: wsA, Messages: sameMsgs,
	}); err != nil {
		t.Fatalf("Capture same turns wsA: %v", err)
	}
	if _, err := mgr.CaptureConversation(ctx, importers.CaptureRequest{
		ThreadID: "cap-same-turn-ws", SourceKind: "magpie", Workspace: wsB, Messages: sameMsgs,
	}); err != nil {
		t.Fatalf("Capture same turns wsB: %v", err)
	}
	capWSTh, _, _, err := s.ThreadDetail(ctx, "magpie:cap-same-turn-ws")
	if err != nil || capWSTh.Workspace != wsB {
		t.Fatalf("Capture same-turn workspace reassignment failed: th=%+v err=%v", capWSTh, err)
	}

	// 3. Anti-resurrection: withdrawing historical ws-alpha source MUST block re-importing pi:pi-ws!
	if err := s.PG().WithdrawSource(ctx, s.Scope(), thA.SourceID); err != nil {
		t.Fatalf("WithdrawSource old ws-alpha: %v", err)
	}
	linesC := buildPiJSONLLines("pi-ws", "/tmp/ws-gamma-iso", 7)
	repAfterWD := writeAndImport(linesC, 0)
	if repAfterWD.Skipped == 0 {
		t.Fatalf("expected re-import after historical withdrawal to be skipped (ErrSourceWithdrawn), got %+v", repAfterWD)
	}

	// 4. Incremental prefix withdrawal immediately withholds ALL active read paths + ReAct + ThreadRewoundContrasts!
	piIncFile := filepath.Join(dir, "pi-prefix-wd.jsonl")
	const incTID = "pi:pi-prefix-wd"
	incLines := buildPiJSONLLines("pi-prefix-wd", "/tmp/ws-prefix-wd", 6)
	writeInc := func(rows []string) {
		mt = mt.Add(time.Second)
		if err := os.WriteFile(piIncFile, []byte(strings.Join(rows, "\n")+"\n"), 0o600); err != nil {
			t.Fatalf("WriteFile inc: %v", err)
		}
		if err := os.Chtimes(piIncFile, mt, mt); err != nil {
			t.Fatalf("Chtimes inc: %v", err)
		}
		if rep, err := mgr.Import(ctx, "pi", 10); err != nil || rep.Imported != 1 {
			t.Fatalf("Import inc: rep=%+v err=%v", rep, err)
		}
	}
	writeInc(incLines[:5])
	thP1, _, _, err := s.ThreadDetail(ctx, incTID)
	if err != nil {
		t.Fatalf("ThreadDetail prefix v1: %v", err)
	}
	writeInc(incLines[:7])
	thP2, _, _, err := s.ThreadDetail(ctx, incTID)
	if err != nil || thP2.SessionID != thP1.SessionID || thP2.SourceID == thP1.SourceID {
		t.Fatalf("expected incremental append sharing session across 2 sources: p1=%+v p2=%+v", thP1, thP2)
	}

	// Withdraw ONLY the prefix source thP1.SourceID (head thP2.SourceID stays unwithdrawn).
	if err := s.PG().WithdrawSource(ctx, s.Scope(), thP1.SourceID); err != nil {
		t.Fatalf("WithdrawSource prefix: %v", err)
	}
	if _, _, err := s.GetThread(ctx, incTID); !errors.Is(err, store.ErrThreadWithheld) {
		t.Fatalf("expected GetThread ErrThreadWithheld, got %v", err)
	}
	if _, err := s.ThreadActivity(ctx, incTID, "", 10); !errors.Is(err, store.ErrThreadWithheld) {
		t.Fatalf("expected ThreadActivity ErrThreadWithheld, got %v", err)
	}
	if _, err := s.ThreadStepsPage(ctx, incTID, store.ThreadStepsPageOptions{Limit: 10}); !errors.Is(err, store.ErrThreadWithheld) {
		t.Fatalf("expected ThreadStepsPage ErrThreadWithheld, got %v", err)
	}
	if _, err := s.BuildReActGraph(ctx, incTID, "session", 0, 50); !errors.Is(err, store.ErrSessionUnavailable) {
		t.Fatalf("expected BuildReActGraph ErrSessionUnavailable, got %v", err)
	}
	if _, err := s.ThreadRewoundContrasts(ctx, incTID); !errors.Is(err, store.ErrThreadWithheld) {
		t.Fatalf("expected ThreadRewoundContrasts ErrThreadWithheld, got %v", err)
	}
	listed, err := s.ListThreads(ctx, "pi", "pi-prefix-wd", 20)
	if err != nil {
		t.Fatalf("ListThreads: %v", err)
	}
	for _, th := range listed {
		if th.ThreadID == incTID {
			t.Fatalf("withdrawn-prefix thread %s still visible in ListThreads", incTID)
		}
	}
}
