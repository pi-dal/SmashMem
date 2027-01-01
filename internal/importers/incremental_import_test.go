package importers_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/core/guard"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/store"
	"github.com/pi-dal/smashmem/internal/syncer"
)

func buildPiJSONLLines(sessionID, workspace string, count int) []string {
	t0 := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	lines := []string{
		fmt.Sprintf(`{"type":"session","id":%q,"cwd":%q,"timestamp":%q}`, sessionID, workspace, t0.Format(time.RFC3339)),
	}
	prevID := ""
	pad := strings.Repeat("repeatable read closure verification payload ", 22)
	for i := 1; i <= count; i++ {
		id := fmt.Sprintf("e-%04d", i)
		role := "user"
		if i%2 == 0 {
			role = "assistant"
		}
		text := fmt.Sprintf("turn-%04d unique_marker_%04d %s", i, i, pad)
		rec := map[string]any{
			"type":      "message",
			"id":        id,
			"timestamp": t0.Add(time.Duration(i) * time.Second).Format(time.RFC3339),
			"message": map[string]any{
				"role":    role,
				"content": []map[string]any{{"type": "text", "text": text}},
			},
		}
		if prevID != "" {
			rec["parentId"] = prevID
		}
		b, _ := json.Marshal(rec)
		lines = append(lines, string(b))
		prevID = id
	}
	return lines
}

func measureDerivedTablesBytes(t *testing.T, s *store.Store) (totalBytes int64, projRows, artRows, heRows int) {
	t.Helper()
	ctx := context.Background()
	tables := []string{
		"pm_projections", "pm_projection_bodies",
		"pm_hg_artifacts", "pm_artifact_bodies",
		"pm_hg_hyperedges", "pm_hg_out", "pm_hg_vis", "pm_hg_vis_specs", "pm_hg_vis_deltas", "pm_hg_fn_edges",
	}
	for _, tbl := range tables {
		var exists bool
		if err := s.DB().QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, tbl).Scan(&exists); err != nil {
			t.Fatalf("to_regclass %s: %v", tbl, err)
		}
		if !exists {
			continue
		}
		var sz int64
		if err := s.DB().QueryRow(ctx, `SELECT pg_total_relation_size($1)`, tbl).Scan(&sz); err != nil {
			t.Fatalf("pg_total_relation_size %s: %v", tbl, err)
		}
		totalBytes += sz
	}
	_ = s.DB().QueryRow(ctx, `SELECT COUNT(*) FROM pm_projections WHERE scope=$1`, s.Scope()).Scan(&projRows)
	_ = s.DB().QueryRow(ctx, `SELECT COUNT(*) FROM pm_hg_artifacts WHERE scope=$1`, s.Scope()).Scan(&artRows)
	_ = s.DB().QueryRow(ctx, `SELECT COUNT(*) FROM pm_hg_hyperedges WHERE scope=$1`, s.Scope()).Scan(&heRows)
	return totalBytes, projRows, artRows, heRows
}

func TestIncrementalImportPrefixReuseVsFullABAndFallbacks(t *testing.T) {
	srv, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srv.Stop)

	ctx := context.Background()
	const baseTurns = 80
	const appendSteps = 15
	const turnsPerAppend = 2
	const finalTurns = baseTurns + appendSteps*turnsPerAppend // 110 turns
	const wsPath = "/tmp/ws-inc-import"
	allLines := buildPiJSONLLines("pi-inc-001", wsPath, finalTurns)

	runSequence := func(label string, disableContentReuse, disableIncremental bool) (*store.Store, *importers.Manager, string, time.Duration, int64, int, int, int) {
		t.Helper()
		pool, cleanup, err := srv.Schema(ctx)
		if err != nil {
			t.Fatalf("%s Schema: %v", label, err)
		}
		t.Cleanup(cleanup)

		s := store.New(pool, "inc-"+label)
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("%s Migrate: %v", label, err)
		}
		s.PG().SetContentReuseDisabled(disableContentReuse)

		dir := t.TempDir()
		filePath := filepath.Join(dir, "pi-inc-001.jsonl")
		mgr := importers.NewManager(s, config.SourcesConfig{PiDir: dir})
		mgr.SetIncrementalReuseDisabled(disableIncremental)

		writePrefix := func(nTurns int, mtime time.Time) {
			content := strings.Join(allLines[:1+nTurns], "\n") + "\n"
			if err := os.WriteFile(filePath, []byte(content), 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			_ = os.Chtimes(filePath, mtime, mtime)
		}

		// Initial import of baseTurns.
		baseTime := time.Now().Add(-time.Hour)
		writePrefix(baseTurns, baseTime)
		rep, err := mgr.Import(ctx, "pi", 10)
		if err != nil || rep.Imported != 1 {
			t.Fatalf("%s initial import: rep=%+v err=%v", label, rep, err)
		}

		// Measure 15 incremental appends.
		tStart := time.Now()
		for step := 1; step <= appendSteps; step++ {
			writePrefix(baseTurns+step*turnsPerAppend, baseTime.Add(time.Duration(step)*time.Second))
			r, err := mgr.Import(ctx, "pi", 10)
			if err != nil || r.Imported != 1 {
				t.Fatalf("%s append %d: rep=%+v err=%v", label, step, r, err)
			}
		}
		appendDur := time.Since(tStart)
		bytesTot, pRows, aRows, hRows := measureDerivedTablesBytes(t, s)
		return s, mgr, filePath, appendDur, bytesTot, pRows, aRows, hRows
	}

	// A: Baseline (inline bodies + whole-document re-ingest)
	sBase, _, _, baseDur, baseBytes, baseProjs, baseArts, baseHEs := runSequence("baseline", true, true)
	// B: Optimized (per-scope content reuse + true incremental prefix reuse)
	sOpt, mgrOpt, optFile, optDur, optBytes, optProjs, optArts, optHEs := runSequence("optimized", false, false)

	statsOpt := mgrOpt.IncrementalStats()
	t.Logf("INCREMENTAL_IMPORT_AB turns=%d->%d appends=%d | BASELINE bytes=%d projs=%d arts=%d hes=%d append_ms=%.2f | OPT bytes=%d projs=%d arts=%d hes=%d append_ms=%.2f | prefix_reused=%d parsed_suffix_bytes=%d full_fallbacks=%d",
		baseTurns, finalTurns, appendSteps,
		baseBytes, baseProjs, baseArts, baseHEs, float64(baseDur.Microseconds())/1000.0,
		optBytes, optProjs, optArts, optHEs, float64(optDur.Microseconds())/1000.0,
		statsOpt.PrefixReused, statsOpt.SuffixBytesParsed, statsOpt.Fallbacks,
	)

	// 1. Verify massive real physical, row-count, and incremental parse wins!
	if optProjs != finalTurns || optArts != finalTurns || optHEs != finalTurns {
		t.Fatalf("expected exact %d projections/artifacts/hyperedges with prefix reuse, got projs=%d arts=%d hes=%d",
			finalTurns, optProjs, optArts, optHEs)
	}
	if baseProjs <= optProjs*5 {
		t.Fatalf("expected baseline to have >5x projection rows vs optimized: base=%d opt=%d", baseProjs, optProjs)
	}
	if optBytes >= baseBytes/3 {
		t.Fatalf("expected real physical derived table+TOAST+index bytes to drop by >66%%: base=%d opt=%d", baseBytes, optBytes)
	}
	if statsOpt.PrefixReused != appendSteps {
		t.Fatalf("expected %d incremental prefix reuses, got %+v", appendSteps, statsOpt)
	}

	// 2. Verify exact semantic equivalence between Baseline A and Optimized B:
	//    - ThreadDetail steps match turn-for-turn!
	//    - Backtrace from final turn matches turn-for-turn!
	//    - Workspace-scoped M0 search finds BOTH prefix turn (unique_marker_0010) and suffix turn (unique_marker_0109)!
	const tid = "pi:pi-inc-001"
	thBase, artsBase, stepsBase, err := sBase.ThreadDetail(ctx, tid)
	if err != nil {
		t.Fatalf("base ThreadDetail: %v", err)
	}
	thOpt, artsOpt, stepsOpt, err := sOpt.ThreadDetail(ctx, tid)
	if err != nil {
		t.Fatalf("opt ThreadDetail: %v", err)
	}
	if len(stepsBase) != finalTurns || len(stepsOpt) != finalTurns {
		t.Fatalf("step count mismatch: base=%d opt=%d want=%d", len(stepsBase), len(stepsOpt), finalTurns)
	}
	for i := range stepsBase {
		if stepsBase[i].Role != stepsOpt[i].Role || stepsBase[i].Body != stepsOpt[i].Body ||
			stepsBase[i].ByteStart != stepsOpt[i].ByteStart || stepsBase[i].ByteEnd != stepsOpt[i].ByteEnd ||
			stepsBase[i].Digest != stepsOpt[i].Digest {
			t.Fatalf("step[%d] mismatch:\nbase=%+v\nopt=%+v", i, stepsBase[i], stepsOpt[i])
		}
	}

	// Compare Backtrace from final artifact across prefix/suffix boundary!
	btBase, err := sBase.PG().Backtrace(ctx, sBase.Scope(), thBase.SessionID, artsBase[len(artsBase)-1].ID, 256*1024)
	if err != nil {
		t.Fatalf("base Backtrace: %v", err)
	}
	btOpt, err := sOpt.PG().Backtrace(ctx, sOpt.Scope(), thOpt.SessionID, artsOpt[len(artsOpt)-1].ID, 256*1024)
	if err != nil {
		t.Fatalf("opt Backtrace: %v", err)
	}
	if len(btBase.Selected) != len(btOpt.Selected) || len(btOpt.Selected) == 0 {
		t.Fatalf("Backtrace length mismatch: base=%d opt=%d", len(btBase.Selected), len(btOpt.Selected))
	}
	for i := range btBase.Selected {
		if btBase.Selected[i].Body != btOpt.Selected[i].Body || btBase.Selected[i].Step != btOpt.Selected[i].Step {
			t.Fatalf("Backtrace[%d] mismatch: base=%+v opt=%+v", i, btBase.Selected[i], btOpt.Selected[i])
		}
	}

	// Workspace-scoped M0 search must find BOTH prefix turn 10 and suffix turn 109!
	for _, needle := range []string{"unique_marker_0010", "unique_marker_0109"} {
		res, err := sOpt.SearchM0Paged(ctx, store.M0SearchRequest{
			Query:     needle,
			Workspace: wsPath,
			Limit:     10,
		})
		if err != nil || len(res.Hits) != 1 {
			t.Fatalf("SearchM0Paged(%s, ws=%s) = (hits=%d, err=%v), want 1 hit", needle, wsPath, len(res.Hits), err)
		}
	}

	// Write Guard pinned to a prefix projection must stay healthy before withdrawal.
	prefixProjID := artsOpt[9].ProjectionID
	if _, err := sOpt.AddMemory(ctx, store.AddMemoryInput{
		Doc:          "mem-inc-prefix",
		Title:        "Prefix pinned rule",
		Body:         "write config/inc.yaml requires verified prefix",
		ProjectionID: prefixProjID,
	}); err != nil {
		t.Fatalf("AddMemory: %v", err)
	}
	guardReq := store.GuardCheckRequest{
		Tools:     map[string]guard.Mode{"write": guard.Write},
		IdentArgs: []string{"path"},
		Calls:     []guard.Call{{Tool: "write", Args: map[string]any{"path": "config/inc.yaml"}}},
	}
	if gRes, err := sOpt.EvaluateWriteGuard(ctx, guardReq); err != nil || !gRes.Allowed {
		t.Fatalf("EvaluateWriteGuard before withdraw = (%+v, %v), want allowed", gRes, err)
	}

	// 3. Syncer round-trip: ExportBundle from prefix-reused + shared-content DB -> ApplyBundle to fresh DB!
	poolPeer, cleanupPeer, err := srv.Schema(ctx)
	if err != nil {
		t.Fatalf("peer Schema: %v", err)
	}
	t.Cleanup(cleanupPeer)
	sPeer := store.New(poolPeer, sOpt.Scope())
	if err := sPeer.Migrate(ctx); err != nil {
		t.Fatalf("peer Migrate: %v", err)
	}
	syncSrc := syncer.New(sOpt, config.SyncConfig{DeviceID: "dev-a"})
	syncDst := syncer.New(sPeer, config.SyncConfig{DeviceID: "dev-b"})
	bundle, err := syncSrc.ExportBundle(ctx)
	if err != nil {
		t.Fatalf("ExportBundle: %v", err)
	}
	if _, err := syncDst.ApplyBundle(ctx, bundle); err != nil {
		t.Fatalf("ApplyBundle: %v", err)
	}
	_, _, peerSteps, err := sPeer.ThreadDetail(ctx, tid)
	if err != nil || len(peerSteps) != finalTurns {
		t.Fatalf("peer ThreadDetail after sync: len=%d err=%v", len(peerSteps), err)
	}

	// 4. Safe fallback #1: In-place prefix rewrite -> MUST mint a fresh session_id without corrupting old session!
	origSessionID := thOpt.SessionID
	rewrittenLines := append([]string(nil), allLines[:1+finalTurns]...)
	rewrittenLines[5] = strings.Replace(rewrittenLines[5], "unique_marker_0005", "REWRITTEN_MARKER_0005", 1)
	if err := os.WriteFile(optFile, []byte(strings.Join(rewrittenLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write rewrite: %v", err)
	}
	tNow := time.Now().Add(time.Minute)
	_ = os.Chtimes(optFile, tNow, tNow)
	if r, err := mgrOpt.Import(ctx, "pi", 10); err != nil || r.Imported != 1 {
		t.Fatalf("rewrite import: rep=%+v err=%v", r, err)
	}
	thRew, _, stepsRew, err := sOpt.ThreadDetail(ctx, tid)
	if err != nil || thRew.SessionID == origSessionID || !strings.Contains(stepsRew[4].Body, "REWRITTEN_MARKER_0005") {
		t.Fatalf("rewrite fallback failed: oldSess=%s newSess=%s step5=%q err=%v", origSessionID, thRew.SessionID, stepsRew[4].Body, err)
	}

	// 5. Safe fallback #2: Truncation -> MUST mint a fresh session_id with fewer turns!
	rewSessionID := thRew.SessionID
	truncLines := rewrittenLines[:1+30]
	if err := os.WriteFile(optFile, []byte(strings.Join(truncLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write truncation: %v", err)
	}
	tNow = tNow.Add(time.Second)
	_ = os.Chtimes(optFile, tNow, tNow)
	if r, err := mgrOpt.Import(ctx, "pi", 10); err != nil || r.Imported != 1 {
		t.Fatalf("truncation import: rep=%+v err=%v", r, err)
	}
	thTrunc, _, stepsTrunc, err := sOpt.ThreadDetail(ctx, tid)
	if err != nil || thTrunc.SessionID == rewSessionID || len(stepsTrunc) != 30 {
		t.Fatalf("truncation fallback failed: oldSess=%s newSess=%s steps=%d err=%v", rewSessionID, thTrunc.SessionID, len(stepsTrunc), err)
	}

	// 6. Safe fallback #3: Branch fork (parentId points to e-0010 instead of tip e-0030) -> MUST fall back cleanly and mark rewound branch inactive!
	truncSessionID := thTrunc.SessionID
	forkRec, _ := json.Marshal(map[string]any{
		"type":      "message",
		"id":        "e-fork-01",
		"parentId":  "e-0010",
		"timestamp": time.Now().UTC().Format(time.RFC3339),
		"message": map[string]any{
			"role":    "user",
			"content": []map[string]any{{"type": "text", "text": "forked branch from turn 10"}},
		},
	})
	forkLines := append(append([]string(nil), truncLines...), string(forkRec))
	if err := os.WriteFile(optFile, []byte(strings.Join(forkLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write fork: %v", err)
	}
	tNow = tNow.Add(time.Second)
	_ = os.Chtimes(optFile, tNow, tNow)
	if r, err := mgrOpt.Import(ctx, "pi", 10); err != nil || r.Imported != 1 {
		t.Fatalf("fork import: rep=%+v err=%v", r, err)
	}
	thFork, artsFork, _, err := sOpt.ThreadDetail(ctx, tid)
	if err != nil || thFork.SessionID == truncSessionID {
		t.Fatalf("fork fallback failed: oldSess=%s newSess=%s err=%v", truncSessionID, thFork.SessionID, err)
	}
	// Backtrace from the forked leaf e-fork-01 must ONLY see ancestor steps 1..10 (never rewound steps 11..30).
	btFork, err := sOpt.PG().Backtrace(ctx, sOpt.Scope(), thFork.SessionID, artsFork[len(artsFork)-1].ID, 256*1024)
	if err != nil {
		t.Fatalf("fork Backtrace: %v", err)
	}
	if len(btFork.Selected) != 10 {
		t.Fatalf("expected fork Backtrace to isolate exactly 10 ancestor steps, got %d", len(btFork.Selected))
	}
	for _, a := range btFork.Selected {
		if a.Step > 10 {
			t.Fatalf("fork Backtrace leaked rewound step %d: %s", a.Step, a.Body)
		}
	}

	// 7. CaptureConversation prefix reuse test (40 -> 42 turns reuses session_id and adds only 2 artifacts!).
	var capMsgs []importers.CaptureMessage
	for i := 0; i < 40; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		capMsgs = append(capMsgs, importers.CaptureMessage{Role: role, Content: fmt.Sprintf("capture turn %02d", i)})
	}
	if _, err := mgrOpt.CaptureConversation(ctx, importers.CaptureRequest{
		ThreadID: "cap-inc-1", SourceKind: "magpie", Title: "Capture Inc", Workspace: wsPath, Messages: capMsgs,
	}); err != nil {
		t.Fatalf("CaptureConversation v1: %v", err)
	}
	thCap1, _, err := sOpt.GetThread(ctx, "magpie:cap-inc-1")
	if err != nil {
		t.Fatalf("GetThread cap v1: %v", err)
	}
	capMsgs = append(capMsgs,
		importers.CaptureMessage{Role: "user", Content: "capture turn 40"},
		importers.CaptureMessage{Role: "assistant", Content: "capture turn 41"},
	)
	if _, err := mgrOpt.CaptureConversation(ctx, importers.CaptureRequest{
		ThreadID: "cap-inc-1", SourceKind: "magpie", Title: "Capture Inc", Workspace: wsPath, Messages: capMsgs,
	}); err != nil {
		t.Fatalf("CaptureConversation v2: %v", err)
	}
	thCap2, artsCap2, err := sOpt.GetThread(ctx, "magpie:cap-inc-1")
	if err != nil {
		t.Fatalf("GetThread cap v2: %v", err)
	}
	if thCap2.SessionID != thCap1.SessionID || len(artsCap2) != 42 {
		t.Fatalf("expected CaptureConversation prefix reuse: sess1=%s sess2=%s arts=%d", thCap1.SessionID, thCap2.SessionID, len(artsCap2))
	}

	// 8. Withdraw prefix source -> Write Guard blocks AND thread reads fail closed AND re-import refuses resurrection!
	var prefixSrc string
	_ = sOpt.DB().QueryRow(ctx, `SELECT source_id FROM pm_projections WHERE scope=$1 AND projection_id=$2`, sOpt.Scope(), prefixProjID).Scan(&prefixSrc)
	if err := sOpt.PG().WithdrawSource(ctx, sOpt.Scope(), prefixSrc); err != nil {
		t.Fatalf("WithdrawSource prefix: %v", err)
	}
	if gRes, err := sOpt.EvaluateWriteGuard(ctx, guardReq); err != nil || gRes.Allowed {
		t.Fatalf("EvaluateWriteGuard after prefix withdraw = (%+v, %v), want blocked", gRes, err)
	}
	// Withdraw magpie cap v1 prefix source -> magpie:cap-inc-1 MUST immediately be withheld!
	if err := sOpt.PG().WithdrawSource(ctx, sOpt.Scope(), thCap1.SourceID); err != nil {
		t.Fatalf("WithdrawSource cap v1: %v", err)
	}
	if _, _, err := sOpt.GetThread(ctx, "magpie:cap-inc-1"); err == nil {
		t.Fatalf("expected magpie:cap-inc-1 withheld after withdrawing prefix source %s", thCap1.SourceID)
	}
	if _, err := sOpt.ThreadActivity(ctx, "magpie:cap-inc-1", "", 10); err == nil {
		t.Fatalf("expected ThreadActivity withheld after withdrawing prefix source %s", thCap1.SourceID)
	}
	// Re-importing magpie:cap-inc-1 must refuse resurrection (Skipped=true, Imported=false, thread remains withheld)!
	capMsgs = append(capMsgs, importers.CaptureMessage{Role: "user", Content: "capture turn 42 after withdraw"})
	capResAfter, err := mgrOpt.CaptureConversation(ctx, importers.CaptureRequest{
		ThreadID: "cap-inc-1", SourceKind: "magpie", Title: "Capture Inc", Workspace: wsPath, Messages: capMsgs,
	})
	if err != nil || !capResAfter.Skipped || capResAfter.Imported {
		t.Fatalf("expected CaptureConversation to refuse resurrecting withdrawn prefix source, got res=%+v err=%v", capResAfter, err)
	}
	if _, _, err := sOpt.GetThread(ctx, "magpie:cap-inc-1"); err == nil {
		t.Fatalf("thread magpie:cap-inc-1 must remain withheld after refused re-capture")
	}
	// ThreadPageWithOpts must also hide magpie:cap-inc-1 immediately when its prefix source is withdrawn!
	listedThreads, _, err := sOpt.ThreadPageWithOpts(ctx, store.ThreadPageOptions{Limit: 50, SummaryOnly: true})
	if err != nil {
		t.Fatalf("ThreadPageWithOpts: %v", err)
	}
	for _, lt := range listedThreads {
		if lt.ThreadID == "magpie:cap-inc-1" {
			t.Fatalf("ThreadPageWithOpts leaked thread magpie:cap-inc-1 after withdrawing prefix source %s", thCap1.SourceID)
		}
	}
	// Peer DB after sync must also find BOTH prefix and suffix turns under workspace filter (sm_thread_sources synced!).
	for _, needle := range []string{"unique_marker_0010", "unique_marker_0109"} {
		res, err := sPeer.SearchM0Paged(ctx, store.M0SearchRequest{
			Query:     needle,
			Workspace: wsPath,
			Limit:     10,
		})
		if err != nil || len(res.Hits) != 1 {
			t.Fatalf("peer SearchM0Paged(%s, ws=%s) = (hits=%d, err=%v), want 1", needle, wsPath, len(res.Hits), err)
		}
	}
}

func TestIncrementalImportEdgeCasesToolReturnCompactionTailNoise(t *testing.T) {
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

	s := store.New(pool, "inc-edge")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	dir := t.TempDir()
	mgr := importers.NewManager(s, config.SourcesConfig{PiDir: dir})
	filePath := filepath.Join(dir, "pi-edge.jsonl")
	t0 := time.Date(2026, 12, 31, 11, 0, 0, 0, time.UTC)

	writeLines := func(lines []string, mtime time.Time) {
		if err := os.WriteFile(filePath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(filePath, mtime, mtime)
	}

	// Case 1: Tail noise entry ("usage") sits between tip m2 and appended m3 -> MUST still reuse prefix!
	lines := []string{
		`{"type":"session","id":"pi-edge-1","cwd":"/tmp/ws-edge","timestamp":"2026-12-31T11:00:00Z"}`,
		`{"type":"message","id":"m1","parentId":null,"message":{"role":"user","content":[{"type":"text","text":"start edge session"}]}}`,
		`{"type":"message","id":"m2","parentId":"m1","message":{"role":"assistant","content":[{"type":"text","text":"acknowledged"}]}}`,
		`{"type":"usage","id":"u1","parentId":"m2","tokens":42}`,
	}
	writeLines(lines, t0)
	if rep, err := mgr.Import(ctx, "pi", 10); err != nil || rep.Imported != 1 {
		t.Fatalf("v1 import: rep=%+v err=%v", rep, err)
	}
	th1, _, err := s.GetThread(ctx, "pi:pi-edge-1")
	if err != nil {
		t.Fatal(err)
	}

	lines = append(lines, `{"type":"message","id":"m3","parentId":"u1","message":{"role":"user","content":[{"type":"text","text":"after tail usage noise"}]}}`)
	writeLines(lines, t0.Add(time.Second))
	if rep, err := mgr.Import(ctx, "pi", 10); err != nil || rep.Imported != 1 {
		t.Fatalf("v2 import: rep=%+v err=%v", rep, err)
	}
	th2, arts2, err := s.GetThread(ctx, "pi:pi-edge-1")
	if err != nil {
		t.Fatal(err)
	}
	if th2.SessionID != th1.SessionID || len(arts2) != 3 {
		t.Fatalf("tail-noise append should reuse prefix: sess1=%s sess2=%s arts=%d", th1.SessionID, th2.SessionID, len(arts2))
	}
	if st := mgr.IncrementalStats(); st.PrefixReused != 1 || st.Fallbacks != 0 {
		t.Fatalf("expected 1 reuse / 0 fallbacks after tail-noise append, got %+v", st)
	}

	// Case 2: Append tool_call in v3 (reuses prefix!), then append matching toolResult in v4 (cross-boundary -> MUST fall back and pair pm_hg_fn_edges!).
	lines = append(lines, `{"type":"message","id":"m4","parentId":"m3","message":{"role":"assistant","content":[{"type":"toolCall","id":"tc-cross-1","name":"bash","arguments":{"cmd":"echo hi"}}]}}`)
	writeLines(lines, t0.Add(2*time.Second))
	if rep, err := mgr.Import(ctx, "pi", 10); err != nil || rep.Imported != 1 {
		t.Fatalf("v3 import: rep=%+v err=%v", rep, err)
	}
	th3, _, err := s.GetThread(ctx, "pi:pi-edge-1")
	if err != nil {
		t.Fatal(err)
	}
	if th3.SessionID != th2.SessionID {
		t.Fatalf("toolCall-only append should reuse prefix: sess2=%s sess3=%s", th2.SessionID, th3.SessionID)
	}

	lines = append(lines, `{"type":"message","id":"m5","parentId":"m4","message":{"role":"toolResult","toolCallId":"tc-cross-1","toolName":"bash","content":[{"type":"text","text":"hi"}]}}`)
	writeLines(lines, t0.Add(3*time.Second))
	if rep, err := mgr.Import(ctx, "pi", 10); err != nil || rep.Imported != 1 {
		t.Fatalf("v4 import: rep=%+v err=%v", rep, err)
	}
	th4, _, err := s.GetThread(ctx, "pi:pi-edge-1")
	if err != nil {
		t.Fatal(err)
	}
	if th4.SessionID == th3.SessionID {
		t.Fatalf("cross-boundary toolResult MUST fall back to fresh session so pm_hg_fn_edges pairs cleanly")
	}
	var fnCount int
	_ = s.DB().QueryRow(ctx, `SELECT COUNT(*) FROM pm_hg_fn_edges WHERE scope=$1 AND session_id=$2`, s.Scope(), th4.SessionID).Scan(&fnCount)
	if fnCount != 1 {
		t.Fatalf("expected 1 paired pm_hg_fn_edges row after cross-boundary toolResult fallback, got %d", fnCount)
	}

	// Case 3: Append compaction record in v5 -> MUST fall back cleanly and persist pm_hg_checkpoints!
	lines = append(lines,
		`{"type":"compaction","id":"cp1","parentId":"m5","summary":"Compacted edge session","firstKeptEntryId":"m4","tokensBefore":1200}`,
		`{"type":"message","id":"m6","parentId":"cp1","message":{"role":"user","content":[{"type":"text","text":"post compaction turn"}]}}`,
	)
	writeLines(lines, t0.Add(4*time.Second))
	if rep, err := mgr.Import(ctx, "pi", 10); err != nil || rep.Imported != 1 {
		t.Fatalf("v5 import: rep=%+v err=%v", rep, err)
	}
	th5, _, err := s.GetThread(ctx, "pi:pi-edge-1")
	if err != nil {
		t.Fatal(err)
	}
	if th5.SessionID == th4.SessionID {
		t.Fatalf("compaction append MUST fall back to fresh session")
	}
	var ckptCount int
	_ = s.DB().QueryRow(ctx, `SELECT COUNT(*) FROM pm_hg_checkpoints WHERE scope=$1 AND session_id=$2`, s.Scope(), th5.SessionID).Scan(&ckptCount)
	if ckptCount != 1 {
		t.Fatalf("expected 1 pm_hg_checkpoints row after compaction fallback, got %d", ckptCount)
	}
}
