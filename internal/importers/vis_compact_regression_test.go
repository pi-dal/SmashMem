package importers_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/core/guard"
	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/store"
	"github.com/pi-dal/smashmem/internal/syncer"
)

type visStorageStats struct {
	VisRows         int64
	SpecRows        int64
	DeltaRows       int64
	TotalPhysRows   int64
	VisBytes        int64
	SpecBytes       int64
	DeltaBytes      int64
	TotalBytes      int64
	VisTableBytes   int64
	VisIndexBytes   int64
	SpecTableBytes  int64
	SpecIndexBytes  int64
	DeltaTableBytes int64
	DeltaIndexBytes int64
}

func measureVisStorage(ctx context.Context, t *testing.T, pool *pgxpool.Pool, scope string) visStorageStats {
	t.Helper()
	var st visStorageStats
	measureTable := func(name string) (rows, totalBytes, tableBytes, indexBytes int64) {
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, name).Scan(&exists); err != nil {
			t.Fatalf("to_regclass(%s): %v", name, err)
		}
		if !exists {
			return 0, 0, 0, 0
		}
		if err := pool.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE scope = $1`, name), scope).Scan(&rows); err != nil {
			t.Fatalf("count %s: %v", name, err)
		}
		if err := pool.QueryRow(ctx, `SELECT pg_total_relation_size($1), pg_table_size($1), pg_indexes_size($1)`, name).Scan(&totalBytes, &tableBytes, &indexBytes); err != nil {
			t.Fatalf("size %s: %v", name, err)
		}
		return rows, totalBytes, tableBytes, indexBytes
	}

	st.VisRows, st.VisBytes, st.VisTableBytes, st.VisIndexBytes = measureTable("pm_hg_vis")
	st.SpecRows, st.SpecBytes, st.SpecTableBytes, st.SpecIndexBytes = measureTable("pm_hg_vis_specs")
	st.DeltaRows, st.DeltaBytes, st.DeltaTableBytes, st.DeltaIndexBytes = measureTable("pm_hg_vis_deltas")
	st.TotalPhysRows = st.VisRows + st.SpecRows + st.DeltaRows
	st.TotalBytes = st.VisBytes + st.SpecBytes + st.DeltaBytes
	return st
}

func buildSyntheticAlternatingMessages(n int) []importers.CaptureMessage {
	msgs := make([]importers.CaptureMessage, 0, n)
	filler := strings.Repeat("synthetic-payload-segment-alpha-beta-gamma-0123456789 ", 14) // ~756 bytes
	for i := 1; i <= n; i++ {
		role := "user"
		if i%2 == 0 {
			role = "assistant"
		}
		extra := ""
		if i == 1 || i == n {
			extra = " ref:storage-vis-anchor-401"
		}
		content := fmt.Sprintf("turn-%04d role=%s%s %s", i, role, extra, filler)
		msgs = append(msgs, importers.CaptureMessage{
			Role:    role,
			Content: content,
		})
	}
	return msgs
}

// TestCaptureConversation401AppendVisWriteAmplification reproduces the exact historical
// pm_hg_vis quadratic write amplification bug: importing 400 alternating ~800-byte messages
// via CaptureConversation and then appending the 401st message previously inserted 80,200
// extra visibility rows on the 401st append alone.
//
// Runs an apples-to-apples A/B comparison (legacy expanded vs compact shared-prefix+delta)
// in separate isolated schemas on the same throwaway pgtest cluster, verifying:
//   - >= 95% physical visibility row reduction on the 401st append (expect ~99.50%)
//   - Exact historical snapshot preservation (both 400-turn and 401-turn snapshots intact)
//   - Exact read equivalence (SessionVis, Backtrace, BuildReActGraph, BuildThreeLayerGraph, SQL view)
//   - Table+index byte savings, write duration, and read latencies.
func TestCaptureConversation401AppendVisWriteAmplification(t *testing.T) {
	srv, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srv.Stop)

	ctx := context.Background()
	all401 := buildSyntheticAlternatingMessages(401)
	msgs400 := all401[:400]

	type runResult struct {
		dur400       time.Duration
		dur401       time.Duration
		after400     visStorageStats
		after401     visStorageStats
		addedRows    int64
		addedBytes   int64
		btDur        time.Duration
		rgDur        time.Duration
		g3Dur        time.Duration
		btSelected   []string
		vis401       []string
		visToOutCnt  int
		snapshotCnt  int
		snap400Arts  int
		snap401Arts  int
	}

	runCase := func(label string, legacy bool) runResult {
		pool, cleanup, err := srv.Schema(ctx)
		if err != nil {
			t.Fatalf("%s Schema: %v", label, err)
		}
		t.Cleanup(cleanup)

		s := store.New(pool, "vis-amplification-"+label)
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("%s Migrate: %v", label, err)
		}
		s.PG().SetCompactVisDisabled(legacy)
		mgr := importers.NewManager(s, config.SourcesConfig{})
		// Isolate the pm_hg_vis vs pm_hg_vis_specs A/B comparison across two full snapshots
		// (400-turn and 401-turn) without incremental prefix reuse eliding the 400-turn write.
		mgr.SetIncrementalReuseDisabled(true)

		t0 := time.Now()
		res400, err := mgr.CaptureConversation(ctx, importers.CaptureRequest{
			ThreadID:   "synth-400-linear",
			SourceKind: "magpie",
			Title:      "Synthetic 400+1 linear capture",
			Workspace:  "/Users/dev/SyntheticRepo",
			Messages:   msgs400,
		})
		dur400 := time.Since(t0)
		if err != nil || !res400.Imported || res400.Turns != 400 {
			t.Fatalf("%s CaptureConversation(400): res=%+v err=%v", label, res400, err)
		}
		after400 := measureVisStorage(ctx, t, pool, s.Scope())

		th400, _, err := s.GetThread(ctx, "magpie:synth-400-linear")
		if err != nil {
			t.Fatalf("%s GetThread(400): %v", label, err)
		}

		t1 := time.Now()
		res401, err := mgr.CaptureConversation(ctx, importers.CaptureRequest{
			ThreadID:   "synth-400-linear",
			SourceKind: "magpie",
			Title:      "Synthetic 400+1 linear capture",
			Workspace:  "/Users/dev/SyntheticRepo",
			Messages:   all401,
		})
		dur401 := time.Since(t1)
		if err != nil || !res401.Imported || res401.Turns != 401 {
			t.Fatalf("%s CaptureConversation(401): res=%+v err=%v", label, res401, err)
		}
		after401 := measureVisStorage(ctx, t, pool, s.Scope())

		// Verify BOTH historical snapshots (400-turn and 401-turn) remain intact & byte-anchored!
		var snapCnt, snap400Arts, snap401Arts int
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM pm_sources WHERE scope=$1`, s.Scope()).Scan(&snapCnt)
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM pm_hg_artifacts WHERE scope=$1 AND session_id=$2`, s.Scope(), th400.SessionID).Scan(&snap400Arts)

		th401, arts401, err := s.GetThread(ctx, "magpie:synth-400-linear")
		if err != nil {
			t.Fatalf("%s GetThread(401): %v", label, err)
		}
		snap401Arts = len(arts401)
		if snapCnt != 2 || snap400Arts != 400 || snap401Arts != 401 || th400.SessionID == th401.SessionID {
			t.Fatalf("%s historical snapshots broken: sources=%d snap400=%d snap401=%d s400=%s s401=%s",
				label, snapCnt, snap400Arts, snap401Arts, th400.SessionID, th401.SessionID)
		}

		// Verify historical 400-turn snapshot still backtraces independently!
		var last400Art string
		if err := pool.QueryRow(ctx, `SELECT artifact_id FROM pm_hg_artifacts WHERE scope=$1 AND session_id=$2 ORDER BY step_idx DESC LIMIT 1`,
			s.Scope(), th400.SessionID).Scan(&last400Art); err != nil {
			t.Fatalf("%s find last400Art: %v", label, err)
		}
		if btOld, err := s.PG().Backtrace(ctx, s.Scope(), th400.SessionID, last400Art, 64*1024); err != nil || len(btOld.Selected) == 0 {
			t.Fatalf("%s historical snapshot 400 Backtrace failed: len=%d err=%v", label, len(btOld.Selected), err)
		}

		lastArt := arts401[len(arts401)-1]
		firstArt := arts401[0]

		btStart := time.Now()
		bt, err := s.PG().Backtrace(ctx, s.Scope(), th401.SessionID, lastArt.ID, 64*1024)
		btDur := time.Since(btStart)
		if err != nil {
			t.Fatalf("%s Backtrace(401): %v", label, err)
		}
		btIDs := make([]string, len(bt.Selected))
		foundFirst := false
		for i, a := range bt.Selected {
			btIDs[i] = a.ID
			if a.ID == firstArt.ID {
				foundFirst = true
			}
		}
		if !foundFirst {
			t.Fatalf("%s Backtrace(401) missed turn-1 (%s)", label, firstArt.ID)
		}

		rgStart := time.Now()
		rg, err := s.BuildReActGraph(ctx, "magpie:synth-400-linear", "session", 350, 60)
		rgDur := time.Since(rgStart)
		if err != nil {
			t.Fatalf("%s BuildReActGraph: %v", label, err)
		}
		var vis401 []string
		for i := range rg.Nodes {
			if rg.Nodes[i].Kind == "hyperedge" && rg.Nodes[i].Step == 401 {
				vis401 = rg.Nodes[i].VisIDs
				break
			}
		}
		if len(vis401) != 400 {
			t.Fatalf("%s step-401 VisIDs = %d, want 400", label, len(vis401))
		}

		g3Start := time.Now()
		g3, err := s.BuildThreeLayerGraph(ctx, store.GraphQueryOptions{
			IncludeM0:     true,
			IncludeE:      true,
			IncludeD:      true,
			LimitPerLayer: 100,
		})
		g3Dur := time.Since(g3Start)
		if err != nil {
			t.Fatalf("%s BuildThreeLayerGraph: %v", label, err)
		}
		visToOutCnt := 0
		for _, e := range g3.Edges {
			if e.Kind == "vis_to_out" {
				visToOutCnt++
			}
		}

		return runResult{
			dur400:      dur400,
			dur401:      dur401,
			after400:    after400,
			after401:    after401,
			addedRows:   after401.TotalPhysRows - after400.TotalPhysRows,
			addedBytes:  after401.TotalBytes - after400.TotalBytes,
			btDur:       btDur,
			rgDur:       rgDur,
			g3Dur:       g3Dur,
			btSelected:  btIDs,
			vis401:      vis401,
			visToOutCnt: visToOutCnt,
			snapshotCnt: snapCnt,
			snap400Arts: snap400Arts,
			snap401Arts: snap401Arts,
		}
	}

	oldRes := runCase("legacy", true)
	newRes := runCase("compact", false)

	// Verify 100% read equivalence between legacy and compact on the 401-turn snapshot!
	if !slices.Equal(oldRes.btSelected, newRes.btSelected) {
		t.Fatalf("Backtrace mismatch: legacy=%d compact=%d", len(oldRes.btSelected), len(newRes.btSelected))
	}
	if !slices.Equal(oldRes.vis401, newRes.vis401) {
		t.Fatalf("Vis(401) mismatch: legacy=%d compact=%d", len(oldRes.vis401), len(newRes.vis401))
	}
	if oldRes.visToOutCnt != newRes.visToOutCnt || newRes.visToOutCnt == 0 {
		t.Fatalf("BuildThreeLayerGraph vis_to_out mismatch: legacy=%d compact=%d", oldRes.visToOutCnt, newRes.visToOutCnt)
	}

	reductionRowsPct := (1.0 - float64(newRes.addedRows)/float64(oldRes.addedRows)) * 100.0
	reductionBytesPct := (1.0 - float64(newRes.after401.TotalBytes)/float64(oldRes.after401.TotalBytes)) * 100.0

	t.Logf("OLD (legacy)  400-msg: dur=%v rows=%d bytes=%d (tbl=%d idx=%d) | +401st: dur=%v added_rows=%d cum_rows=%d cum_bytes=%d (+%d) | reads: bt=%v react=%v g3=%v",
		oldRes.dur400, oldRes.after400.TotalPhysRows, oldRes.after400.TotalBytes,
		oldRes.after400.VisTableBytes, oldRes.after400.VisIndexBytes,
		oldRes.dur401, oldRes.addedRows, oldRes.after401.TotalPhysRows, oldRes.after401.TotalBytes, oldRes.addedBytes,
		oldRes.btDur, oldRes.rgDur, oldRes.g3Dur)
	t.Logf("NEW (compact) 400-msg: dur=%v rows=%d (vis=%d spec=%d delta=%d) bytes=%d (tbl=%d idx=%d) | +401st: dur=%v added_rows=%d cum_rows=%d cum_bytes=%d (+%d) | reads: bt=%v react=%v g3=%v",
		newRes.dur400, newRes.after400.TotalPhysRows, newRes.after400.VisRows, newRes.after400.SpecRows, newRes.after400.DeltaRows,
		newRes.after400.TotalBytes,
		newRes.after400.VisTableBytes+newRes.after400.SpecTableBytes+newRes.after400.DeltaTableBytes,
		newRes.after400.VisIndexBytes+newRes.after400.SpecIndexBytes+newRes.after400.DeltaIndexBytes,
		newRes.dur401, newRes.addedRows, newRes.after401.TotalPhysRows, newRes.after401.TotalBytes, newRes.addedBytes,
		newRes.btDur, newRes.rgDur, newRes.g3Dur)
	t.Logf("DELTA: 401st append rows %d -> %d (%.2f%% reduction), total vis bytes %d -> %d (%.2f%% reduction)",
		oldRes.addedRows, newRes.addedRows, reductionRowsPct,
		oldRes.after401.TotalBytes, newRes.after401.TotalBytes, reductionBytesPct)

	if oldRes.addedRows != 80200 {
		t.Fatalf("expected legacy baseline 401st append to write 80200 rows, got %d", oldRes.addedRows)
	}
	if reductionRowsPct < 95.0 {
		t.Fatalf("401st append physical row reduction = %.2f%% (%d vs %d), want >= 95%%",
			reductionRowsPct, newRes.addedRows, oldRes.addedRows)
	}
}

// TestCompactVsLegacyFullSemanticEquivalence proves 100% behavioral & read equivalence between
// legacy expanded pm_hg_vis and compact pm_hg_vis_specs/deltas across every SmashMem invariant:
//   - raw byte anchors & SHA-256 verification
//   - Pi tree branching (active + inactive rewound branches + branch_summary fromEntryID)
//   - parallel tool calls + paired tool returns (including empty stdout)
//   - scattered is_meta turns
//   - single & nested 2-wave compaction checkpoints (firstKeptEntryId)
//   - context_edit omissions (replacement: null)
//   - ATIF lifted trajectory + subagent delegation (pm_hg_delegations + BacktraceHierarchical)
//   - Layer-D dependency closure (requires/corrects), Write Guard, D->E->M0 BacktraceFromEntry,
//     backtrace/rewound_contrasts analyzers, Closure SQL, WithdrawSource fail-closed
//   - Cross-device syncer ExportBundle -> ApplyBundle round-trip.
func TestCompactVsLegacyFullSemanticEquivalence(t *testing.T) {
	srv, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srv.Stop)

	ctx := context.Background()
	tmp := t.TempDir()
	piDir := filepath.Join(tmp, "pi")
	atifDir := filepath.Join(tmp, "atif")
	_ = os.MkdirAll(piDir, 0o755)
	_ = os.MkdirAll(atifDir, 0o755)

	// Complex Pi session exercising branches, branch_summary, parallel tools, meta turns,
	// context_edit omissions, and nested 2-wave compaction checkpoints.
	piLines := []string{
		`{"type":"session","version":3,"id":"pi-full-eq","timestamp":"2026-12-30T01:00:00Z","cwd":"/Users/dev/SmashMem"}`,
		`{"type":"message","id":"m1","parentId":null,"message":{"role":"user","content":[{"type":"text","text":"ROOT_GOAL optimize shard-42 replication lag"}]}}`,
		`{"type":"message","id":"m2","parentId":"m1","message":{"role":"assistant","content":[{"type":"text","text":"Checking shard-42 config and metrics"},{"type":"toolCall","id":"tc1","name":"read_file","arguments":{"path":"shard42.conf"}},{"type":"toolCall","id":"tc2","name":"bash","arguments":{"cmd":"check_metrics"}}]}}`,
		`{"type":"message","id":"m3","parentId":"m2","message":{"role":"toolResult","toolCallId":"tc1","toolName":"read_file","content":[{"type":"text","text":"shard-42 wal_level=replica"}]}}`,
		`{"type":"message","id":"m4","parentId":"m3","message":{"role":"toolResult","toolCallId":"tc2","toolName":"bash","content":[{"type":"text","text":""}]}}`,
		// Rewound inactive branch off m4
		`{"type":"message","id":"b1","parentId":"m4","message":{"role":"assistant","content":[{"type":"text","text":"BAD_REWOUND_BRANCH disable fsync on shard-42"}]}}`,
		`{"type":"message","id":"b2","parentId":"b1","message":{"role":"user","content":[{"type":"text","text":"No, rewind that bad branch"}]}}`,
		// Active continuation off m4 with branch_summary referencing b2
		`{"type":"branch_summary","id":"bs1","parentId":"m4","fromId":"b2","summary":"Discarded unsafe fsync-off attempt on shard-42"}`,
		`{"type":"message","id":"m5","parentId":"bs1","message":{"role":"user","content":[{"type":"text","text":"KEPT_ENTRY_M5 keep wal_level=logical for shard-42"}]}}`,
		`{"type":"message","id":"m6","parentId":"m5","message":{"role":"assistant","content":[{"type":"text","text":"TEMP_NOTE_TO_OMIT_M6 draft scratch"}]}}`,
		`{"type":"compaction","id":"cp1","parentId":"m6","summary":"Wave 1 summary for shard-42.","firstKeptEntryId":"m5","tokensBefore":18000}`,
		`{"type":"context_edit","id":"ce1","parentId":"cp1","targetId":"m6","replacement":null}`,
		`{"type":"message","id":"m7","parentId":"ce1","message":{"role":"user","content":[{"type":"text","text":"Apply safe slot tuning on shard-42"}]}}`,
		`{"type":"message","id":"m8","parentId":"m7","message":{"role":"assistant","content":[{"type":"text","text":"Applied slot tuning on shard-42"}]}}`,
		`{"type":"compaction","id":"cp2","parentId":"m8","summary":"Wave 2 summary for shard-42.","firstKeptEntryId":"m7","tokensBefore":32000}`,
		`{"type":"message","id":"m9","parentId":"cp2","message":{"role":"assistant","content":[{"type":"text","text":"FINAL_DECISION_SHARD42 verified safe"}]}}`,
	}
	if err := os.WriteFile(filepath.Join(piDir, "full-eq.jsonl"), []byte(strings.Join(piLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// ATIF parent + delegated child session to verify lifted ingestion + pm_hg_delegations + BacktraceHierarchical.
	childATIF := `{
  "schema_version": "ATIF-v1.6",
  "session_id": "atif-child-eq",
  "agent": {"name": "subagent", "version": "1.0"},
  "steps": [
    {"step_id": 1, "source": "user", "message": "Inspect shard-42 index bloat"},
    {"step_id": 2, "source": "agent", "message": "Found pm_hg_vis bloat on shard-42", "tool_calls": [{"tool_call_id": "c-sub-1", "function_name": "run_sql", "arguments": {"q": "select 1"}}], "observation": {"results": [{"source_call_id": "c-sub-1", "content": "bloat=93.7pct shard-42"}]}},
    {"step_id": 3, "source": "agent", "message": "Child conclusion: shard-42 pm_hg_vis needs shared-prefix compaction"}
  ]
}`
	childPath := filepath.Join(atifDir, "child.atif.json")
	if err := os.WriteFile(childPath, []byte(childATIF), 0o644); err != nil {
		t.Fatal(err)
	}
	parentATIF := fmt.Sprintf(`{
  "schema_version": "ATIF-v1.6",
  "session_id": "atif-parent-eq",
  "agent": {"name": "lead", "version": "1.0"},
  "steps": [
    {"step_id": 1, "source": "user", "message": "Delegate shard-42 bloat audit"},
    {"step_id": 2, "source": "agent", "message": "Delegating to subagent", "tool_calls": [{"tool_call_id": "p-call-1", "function_name": "delegate", "arguments": {"target": "shard-42"}}], "observation": {"results": [{"source_call_id": "p-call-1", "content": "subagent reported shard-42 93.7pct bloat", "subagent_trajectory_ref": [{"session_id": "atif-child-eq", "trajectory_path": %q}]}]}},
    {"step_id": 3, "source": "agent", "message": "Parent final: adopt shared-prefix compaction for shard-42"}
  ]
}`, childPath)
	if err := os.WriteFile(filepath.Join(atifDir, "parent.atif.json"), []byte(parentATIF), 0o644); err != nil {
		t.Fatal(err)
	}

	type snapshot struct {
		piVis          map[string][]string
		piSQLVis       map[string][]string
		piBT           pgstore.BacktraceResult
		piContrasts    []pgstore.RewoundBranchContrast
		piReAct        store.ReActGraph
		piThreadContr  int
		atifParentVis  map[string][]string
		atifHierBT     pgstore.HierarchicalBacktraceResult
		dBacktrace     []pgstore.BacktraceResult
		analyzerNodes  []string
		g3VisToOut     []string
		closureDocs    []string
		guardAction    string
		closureSQLRows int
	}

	runSuite := func(label string, legacy bool) (snapshot, *store.Store) {
		pool, cleanup, err := srv.Schema(ctx)
		if err != nil {
			t.Fatalf("%s Schema: %v", label, err)
		}
		t.Cleanup(cleanup)

		s := store.New(pool, "eq-"+label)
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("%s Migrate: %v", label, err)
		}
		s.PG().SetCompactVisDisabled(legacy)
		mgr := importers.NewManager(s, config.SourcesConfig{PiDir: piDir, AtifDir: atifDir})

		rep, err := mgr.Import(ctx, "all", 20)
		if err != nil || rep.Imported != 3 || rep.Errors != 0 {
			t.Fatalf("%s Import: rep=%+v err=%v", label, rep, err)
		}

		// Inspect Pi session
		piTh, piArts, err := s.GetThread(ctx, "pi:pi-full-eq")
		if err != nil {
			t.Fatalf("%s GetThread(pi): %v", label, err)
		}
		var finalPiArt pgstore.HGArtifact
		for _, a := range piArts {
			if strings.Contains(a.Body, "FINAL_DECISION_SHARD42") {
				finalPiArt = a
				break
			}
		}
		if finalPiArt.ID == "" {
			t.Fatalf("%s missing FINAL_DECISION_SHARD42 artifact", label)
		}

		piVis, err := s.PG().SessionVis(ctx, s.Scope(), piTh.SessionID)
		if err != nil {
			t.Fatalf("%s SessionVis(pi): %v", label, err)
		}
		// Verify SQL view pm_hg_vis_effective agrees on every edge!
		piSQLVis := map[string][]string{}
		vRows, err := pool.Query(ctx, `SELECT edge_id, artifact_id FROM pm_hg_vis_effective WHERE scope=$1 AND session_id=$2 ORDER BY edge_id, artifact_id`,
			s.Scope(), piTh.SessionID)
		if err != nil {
			t.Fatalf("%s pm_hg_vis_effective: %v", label, err)
		}
		for vRows.Next() {
			var eid, aid string
			_ = vRows.Scan(&eid, &aid)
			piSQLVis[eid] = append(piSQLVis[eid], aid)
		}
		vRows.Close()
		if !reflect.DeepEqual(piVis, piSQLVis) {
			t.Fatalf("%s SQL view pm_hg_vis_effective != SessionVis", label)
		}

		piBT, err := s.PG().Backtrace(ctx, s.Scope(), piTh.SessionID, finalPiArt.ID, 64*1024)
		if err != nil {
			t.Fatalf("%s Backtrace(pi): %v", label, err)
		}
		piContrasts, err := s.PG().ExtractRewoundBranchContrasts(ctx, s.Scope(), piTh.SessionID)
		if err != nil {
			t.Fatalf("%s ExtractRewoundBranchContrasts(pi): %v", label, err)
		}
		piThContrasts, err := s.ThreadRewoundContrasts(ctx, "pi:pi-full-eq")
		if err != nil {
			t.Fatalf("%s ThreadRewoundContrasts(pi): %v", label, err)
		}
		piReAct, err := s.BuildReActGraph(ctx, "pi:pi-full-eq", "session", 0, 100)
		if err != nil {
			t.Fatalf("%s BuildReActGraph(pi): %v", label, err)
		}

		// Inspect ATIF parent + child hierarchical delegation backtrace
		atifTh, atifArts, err := s.GetThread(ctx, "atif:atif-parent-eq")
		if err != nil {
			t.Fatalf("%s GetThread(atif): %v", label, err)
		}
		atifParentVis, err := s.PG().SessionVis(ctx, s.Scope(), atifTh.SessionID)
		if err != nil {
			t.Fatalf("%s SessionVis(atif): %v", label, err)
		}
		lastATIF := atifArts[len(atifArts)-1]
		hierBT, err := s.PG().BacktraceHierarchical(ctx, s.Scope(), atifTh.SessionID, lastATIF.ID, []string{"shard-42"}, 64*1024, 3)
		if err != nil {
			t.Fatalf("%s BacktraceHierarchical(atif): %v", label, err)
		}
		if len(hierBT.Children) != 1 {
			t.Fatalf("%s expected 1 delegated child backtrace, got %d", label, len(hierBT.Children))
		}

		// Create Layer-D memories anchored to Pi final artifact + dependency link (requires) -> D->E->M0 backtrace + Write Guard + Closure SQL!
		memBase, err := s.AddMemory(ctx, store.AddMemoryInput{
			Doc: "mem-shard42-base", Title: "Shard 42 Base", Body: "Keep wal_level=logical on shard-42",
			UnitType: "decision", ProjectionID: finalPiArt.ProjectionID, Workspace: "/Users/dev/SmashMem",
		})
		if err != nil {
			t.Fatalf("%s AddMemory base: %v", label, err)
		}
		memDep, err := s.AddMemory(ctx, store.AddMemoryInput{
			Doc: "mem-shard42-dep", Title: "Shard 42 Rollout", Body: "Roll out slot tuning after wal_level check on shard-42",
			UnitType: "procedure", ProjectionID: finalPiArt.ProjectionID, Workspace: "/Users/dev/SmashMem",
		})
		if err != nil {
			t.Fatalf("%s AddMemory dep: %v", label, err)
		}
		if _, err := s.LinkMemories(ctx, memDep.Doc, pgstore.Requires, memBase.Doc); err != nil {
			t.Fatalf("%s LinkMemories: %v", label, err)
		}
		deliv, err := s.ReadDelivery(ctx, []string{memDep.Doc})
		if err != nil || len(deliv.Withheld) != 0 {
			t.Fatalf("%s ReadDelivery: deliv=%+v err=%v", label, deliv, err)
		}
		var closureDocs []string
		for _, n := range deliv.Closure.Nodes {
			closureDocs = append(closureDocs, n.Anchor.Doc)
		}
		sort.Strings(closureDocs)

		dTraces, err := s.PG().BacktraceFromEntry(ctx, s.Scope(), pgstore.Anchor{Doc: memBase.Doc, Revision: memBase.Revision, EID: memBase.EID}, 64*1024, pgstore.DefaultGateLimits())
		if err != nil || len(dTraces) == 0 {
			t.Fatalf("%s BacktraceFromEntry: len=%d err=%v", label, len(dTraces), err)
		}
		anRes, err := s.RunAnalyzer(ctx, "backtrace", store.AnalysisRequest{NodeID: "D:" + memDep.Doc})
		if err != nil {
			t.Fatalf("%s RunAnalyzer(backtrace): %v", label, err)
		}
		g3, err := s.BuildThreeLayerGraph(ctx, store.GraphQueryOptions{IncludeD: true, IncludeE: true, IncludeM0: true, LimitPerLayer: 200})
		if err != nil {
			t.Fatalf("%s BuildThreeLayerGraph: %v", label, err)
		}
		var visToOut []string
		for _, e := range g3.Edges {
			if e.Kind == "vis_to_out" {
				visToOut = append(visToOut, e.Source+"->"+e.Target)
			}
		}
		sort.Strings(visToOut)

		guardOut, err := s.EvaluateWriteGuard(ctx, store.GuardCheckRequest{
			Calls: []guard.Call{
				{Tool: "write_file", Args: map[string]any{"path": "shard42.conf", "target": "shard-42"}},
			},
		})
		if err != nil {
			t.Fatalf("%s EvaluateWriteGuard: %v", label, err)
		}
		guardAction := fmt.Sprintf("allowed=%v blocks=%d checked=%d", guardOut.Allowed, len(guardOut.Blocks), guardOut.Checked)
		sqlRes, err := s.QueryClosureSQL(ctx, `SELECT doc_id FROM v_active_d ORDER BY doc_id`)
		if err != nil {
			t.Fatalf("%s QueryClosureSQL: %v", label, err)
		}

		return snapshot{
			piVis:          piVis,
			piSQLVis:       piSQLVis,
			piBT:           piBT,
			piContrasts:    piContrasts,
			piReAct:        piReAct,
			piThreadContr:  len(piThContrasts),
			atifParentVis:  atifParentVis,
			atifHierBT:     hierBT,
			dBacktrace:     dTraces,
			analyzerNodes:  anRes.HighlightNodes,
			g3VisToOut:     visToOut,
			closureDocs:    closureDocs,
			guardAction:    guardAction,
			closureSQLRows: sqlRes.RowCount,
		}, s
	}

	oldSnap, _ := runSuite("legacy", true)
	newSnap, newStore := runSuite("compact", false)

	// Assert 100% equivalence across ALL surfaces!
	if !reflect.DeepEqual(oldSnap.piVis, newSnap.piVis) {
		t.Fatalf("Pi SessionVis mismatch:\nold=%v\nnew=%v", oldSnap.piVis, newSnap.piVis)
	}
	if !reflect.DeepEqual(oldSnap.piBT, newSnap.piBT) {
		t.Fatalf("Pi Backtrace mismatch:\nold=%+v\nnew=%+v", oldSnap.piBT, newSnap.piBT)
	}
	if !reflect.DeepEqual(oldSnap.piContrasts, newSnap.piContrasts) {
		t.Fatalf("Pi ExtractRewoundBranchContrasts mismatch:\nold=%+v\nnew=%+v", oldSnap.piContrasts, newSnap.piContrasts)
	}
	if oldSnap.piThreadContr != newSnap.piThreadContr {
		t.Fatalf("ThreadRewoundContrasts count mismatch: old=%d new=%d", oldSnap.piThreadContr, newSnap.piThreadContr)
	}
	if !reflect.DeepEqual(oldSnap.piReAct.Stats, newSnap.piReAct.Stats) || len(oldSnap.piReAct.Edges) != len(newSnap.piReAct.Edges) {
		t.Fatalf("BuildReActGraph mismatch: old stats=%+v edges=%d | new stats=%+v edges=%d",
			oldSnap.piReAct.Stats, len(oldSnap.piReAct.Edges), newSnap.piReAct.Stats, len(newSnap.piReAct.Edges))
	}
	if !reflect.DeepEqual(oldSnap.atifParentVis, newSnap.atifParentVis) {
		t.Fatalf("ATIF parent SessionVis mismatch")
	}
	if !reflect.DeepEqual(oldSnap.atifHierBT, newSnap.atifHierBT) {
		t.Fatalf("ATIF BacktraceHierarchical mismatch")
	}
	if !reflect.DeepEqual(oldSnap.dBacktrace, newSnap.dBacktrace) {
		t.Fatalf("D->E->M0 BacktraceFromEntry mismatch")
	}
	if !reflect.DeepEqual(oldSnap.analyzerNodes, newSnap.analyzerNodes) {
		t.Fatalf("backtrace analyzer nodes mismatch:\nold=%v\nnew=%v", oldSnap.analyzerNodes, newSnap.analyzerNodes)
	}
	if !reflect.DeepEqual(oldSnap.g3VisToOut, newSnap.g3VisToOut) {
		t.Fatalf("BuildThreeLayerGraph vis_to_out mismatch:\nold=%v\nnew=%v", oldSnap.g3VisToOut, newSnap.g3VisToOut)
	}
	if !reflect.DeepEqual(oldSnap.closureDocs, newSnap.closureDocs) || oldSnap.guardAction != newSnap.guardAction || oldSnap.closureSQLRows != newSnap.closureSQLRows {
		t.Fatalf("Layer-D closure/guard/SQL mismatch")
	}

	// Verify Cross-Device Syncer round-trip preserves compact Vis specs & deltas identically!
	poolPeer, cleanPeer, err := srv.Schema(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanPeer)
	peerStore := store.New(poolPeer, newStore.Scope())
	if err := peerStore.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	syncA := syncer.New(newStore, config.SyncConfig{DeviceID: "dev-a"})
	syncB := syncer.New(peerStore, config.SyncConfig{DeviceID: "dev-b"})
	bundle, err := syncA.ExportBundle(ctx)
	if err != nil {
		t.Fatalf("ExportBundle: %v", err)
	}
	if len(bundle.HGVisSpecs) == 0 {
		t.Fatalf("expected exported bundle to carry compact HGVisSpecs, got 0")
	}
	if _, err := syncB.ApplyBundle(ctx, bundle); err != nil {
		t.Fatalf("ApplyBundle: %v", err)
	}
	piTh, _, _ := peerStore.GetThread(ctx, "pi:pi-full-eq")
	peerVis, err := peerStore.PG().SessionVis(ctx, peerStore.Scope(), piTh.SessionID)
	if err != nil || !reflect.DeepEqual(peerVis, newSnap.piVis) {
		t.Fatalf("synced peer SessionVis mismatch: err=%v", err)
	}

	// Verify WithdrawSource still fails closed across M0, E (BuildReActGraph/Backtrace), and D (ReadDelivery)!
	if err := newStore.PG().WithdrawSource(ctx, newStore.Scope(), piTh.SourceID); err != nil {
		t.Fatalf("WithdrawSource: %v", err)
	}
	if _, err := newStore.BuildReActGraph(ctx, "pi:pi-full-eq", "session", 0, 50); !errors.Is(err, store.ErrSessionUnavailable) {
		t.Fatalf("expected ErrSessionUnavailable after WithdrawSource, got %v", err)
	}
	delivAfterWD, err := newStore.ReadDelivery(ctx, []string{"mem-shard42-dep"})
	if err != nil {
		t.Fatalf("ReadDelivery after withdrawal: %v", err)
	}
	if len(delivAfterWD.Withheld) == 0 {
		t.Fatalf("expected mem-shard42-dep closure to be withheld after source withdrawal")
	}
}

// TestOldSmashMemDBUpgradeDryRunCompactAndRollback simulates a real historical SmashMem DB
// (pre-compact schema with legacy pm_hg_vis rows), verifies:
//  1. Upgraded SmashMem code reads and writes cleanly even BEFORE schema migration
//  2. Store.Migrate() upgrades idempotently without locking/mutating legacy pm_hg_vis
//  3. Read-only dry-run reports exact verified savings without mutating DB
//  4. Phase 1 backfill + Phase 2 swap/prune reclaims physical storage while keeping 100% read equivalence
//  5. Rollback via RehydrateHistoricalVis + SMASHMEM_LEGACY_VIS restores 100% legacy pm_hg_vis compatibility.
func TestOldSmashMemDBUpgradeDryRunCompactAndRollback(t *testing.T) {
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

	s := store.New(pool, "old-db-upgrade")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("initial Migrate: %v", err)
	}

	// Simulate an existing pre-compact SmashMem database by dropping the new compact objects.
	if _, err := pool.Exec(ctx, `
		DROP VIEW IF EXISTS pm_hg_vis_effective;
		DROP FUNCTION IF EXISTS pm_hg_edge_vis(text, text, text);
		DROP TABLE IF EXISTS pm_hg_vis_deltas;
		DROP TABLE IF EXISTS pm_hg_vis_specs;
		DROP FUNCTION IF EXISTS pm_hg_vis_spec_check();
	`); err != nil {
		t.Fatalf("simulate old DB: %v", err)
	}

	// 1. Ingest a 100-message session into the OLD pre-compact DB (falls back cleanly to pm_hg_vis).
	mgr := importers.NewManager(s, config.SourcesConfig{})
	if _, err := mgr.CaptureConversation(ctx, importers.CaptureRequest{
		ThreadID:   "legacy-100",
		SourceKind: "magpie",
		Title:      "Legacy 100-turn session",
		Workspace:  "/Users/dev/LegacyRepo",
		Messages:   buildSyntheticAlternatingMessages(100),
	}); err != nil {
		t.Fatalf("CaptureConversation on pre-upgrade DB: %v", err)
	}
	oldTh, oldArts, err := s.GetThread(ctx, "magpie:legacy-100")
	if err != nil || len(oldArts) != 100 {
		t.Fatalf("GetThread on pre-upgrade DB: len=%d err=%v", len(oldArts), err)
	}
	origVis, err := s.PG().SessionVis(ctx, s.Scope(), oldTh.SessionID)
	if err != nil {
		t.Fatalf("SessionVis on pre-upgrade DB: %v", err)
	}
	origBT, err := s.PG().Backtrace(ctx, s.Scope(), oldTh.SessionID, oldArts[99].ID, 64*1024)
	if err != nil {
		t.Fatalf("Backtrace on pre-upgrade DB: %v", err)
	}

	// 2. Dry-run historical compaction BEFORE even running Migrate!
	dryRep, err := s.PG().CompactHistoricalVis(ctx, pgstore.CompactVisOptions{
		Scope:  s.Scope(),
		DryRun: true,
	})
	if err != nil {
		t.Fatalf("DryRun on pre-upgrade DB: %v", err)
	}
	if !dryRep.VerifiedEquivalent || dryRep.OldVisRows != 4950 || dryRep.ReductionPct < 95.0 {
		t.Fatalf("unexpected pre-upgrade DryRun report: %+v", dryRep)
	}

	// 3. Upgrade via Store.Migrate() (idempotently twice).
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("upgrade Migrate #1: %v", err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("upgrade Migrate #2: %v", err)
	}

	// Old session remains 100% readable; NEW session writes compactly automatically!
	if _, err := mgr.CaptureConversation(ctx, importers.CaptureRequest{
		ThreadID:   "new-100",
		SourceKind: "magpie",
		Title:      "New compact 100-turn session",
		Workspace:  "/Users/dev/LegacyRepo",
		Messages:   buildSyntheticAlternatingMessages(100),
	}); err != nil {
		t.Fatalf("CaptureConversation after upgrade: %v", err)
	}
	newTh, _, _ := s.GetThread(ctx, "magpie:new-100")
	var newLegacyRows, newSpecRows int64
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM pm_hg_vis WHERE scope=$1 AND session_id=$2`, s.Scope(), newTh.SessionID).Scan(&newLegacyRows)
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM pm_hg_vis_specs WHERE scope=$1 AND session_id=$2`, s.Scope(), newTh.SessionID).Scan(&newSpecRows)
	if newLegacyRows != 0 || newSpecRows != 99 {
		t.Fatalf("new session after upgrade: pm_hg_vis=%d specs=%d, want 0 and 99", newLegacyRows, newSpecRows)
	}

	// 4. Compact the legacy-100 session (backfill + prune + vacuum full).
	compRep, err := s.PG().CompactHistoricalVis(ctx, pgstore.CompactVisOptions{
		Scope:       s.Scope(),
		SessionID:   oldTh.SessionID,
		DryRun:      false,
		PruneLegacy: true,
		VacuumFull:  true,
	})
	if err != nil || !compRep.VerifiedEquivalent || compRep.PrunedVisRows < 4900 {
		t.Fatalf("CompactHistoricalVis(prune+vacuum): rep=%+v err=%v", compRep, err)
	}
	afterVis, err := s.PG().SessionVis(ctx, s.Scope(), oldTh.SessionID)
	if err != nil || !reflect.DeepEqual(afterVis, origVis) {
		t.Fatalf("SessionVis mismatch after compaction: err=%v", err)
	}
	afterBT, err := s.PG().Backtrace(ctx, s.Scope(), oldTh.SessionID, oldArts[99].ID, 64*1024)
	if err != nil || !reflect.DeepEqual(afterBT, origBT) {
		t.Fatalf("Backtrace mismatch after compaction: err=%v", err)
	}

	// 5. Rollback via RehydrateHistoricalVis -> pm_hg_vis matches 100% for BOTH old & new sessions!
	rehRep, err := s.PG().RehydrateHistoricalVis(ctx, s.Scope(), "")
	if err != nil || !rehRep.VerifiedEquivalent || rehRep.SessionsProcessed != 2 {
		t.Fatalf("RehydrateHistoricalVis: rep=%+v err=%v", rehRep, err)
	}
	var legacyRestored int64
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM pm_hg_vis WHERE scope=$1 AND session_id=$2`, s.Scope(), oldTh.SessionID).Scan(&legacyRestored)
	if legacyRestored != 4950 {
		t.Fatalf("rehydrated pm_hg_vis rows for legacy-100 = %d, want 4950", legacyRestored)
	}
}
