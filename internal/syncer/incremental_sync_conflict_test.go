package syncer_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/store"
	"github.com/pi-dal/smashmem/internal/syncer"
)

func buildSyncPiLines(sessionID, workspace string, count int) []string {
	t0 := time.Date(2026, 12, 31, 11, 0, 0, 0, time.UTC)
	lines := []string{
		fmt.Sprintf(`{"type":"session","id":%q,"cwd":%q,"timestamp":%q}`, sessionID, workspace, t0.Format(time.RFC3339)),
	}
	prevID := ""
	for i := 1; i <= count; i++ {
		id := fmt.Sprintf("se-%04d", i)
		role := "user"
		if i%2 == 0 {
			role = "assistant"
		}
		text := fmt.Sprintf("sync turn %04d sync_marker_%04d payload", i, i)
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

func TestSyncerDivergentIncrementalSessionRefusedAtomicallyAndLinearSyncSucceeds(t *testing.T) {
	srv, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	defer srv.Stop()

	ctx := context.Background()
	makePeer := func(t *testing.T, devID string) (*store.Store, *importers.Manager, *syncer.Service, func([]string, time.Time)) {
		t.Helper()
		pool, clean, err := srv.Schema(ctx)
		if err != nil {
			t.Fatalf("Schema %s: %v", devID, err)
		}
		t.Cleanup(clean)
		s := store.New(pool, "sync-inc")
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("Migrate %s: %v", devID, err)
		}
		dir := t.TempDir()
		f := filepath.Join(dir, "pi-sync-inc.jsonl")
		mgr := importers.NewManager(s, config.SourcesConfig{PiDir: dir})
		svc := syncer.New(s, config.SyncConfig{DeviceID: devID})
		ingest := func(rows []string, mt time.Time) {
			t.Helper()
			if err := os.WriteFile(f, []byte(strings.Join(rows, "\n")+"\n"), 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			if err := os.Chtimes(f, mt, mt); err != nil {
				t.Fatalf("Chtimes: %v", err)
			}
			rep, err := mgr.Import(ctx, "pi", 10)
			if err != nil || rep.Errors != 0 || rep.Imported != 1 {
				t.Fatalf("Import %s: rep=%+v err=%v", devID, rep, err)
			}
		}
		return s, mgr, svc, ingest
	}

	const tid = "pi:pi-sync-inc"
	const wsA = "/tmp/ws-sync-a"
	const wsB = "/tmp/ws-sync-b"
	baseLines := buildSyncPiLines("pi-sync-inc", wsA, 7)
	t0 := time.Now().Add(-time.Hour)

	// Subtest 1: Linear non-divergent incremental extension (A=4, B=4->7) syncs losslessly with v4 bundle.
	t.Run("LinearExtensionAndVersionGate", func(t *testing.T) {
		sA, _, svcA, ingestA := makePeer(t, "peer-a")
		_, _, svcB, ingestB := makePeer(t, "peer-b")

		ingestA(baseLines[:5], t0.Add(1*time.Second))
		ingestB(baseLines[:5], t0.Add(1*time.Second))
		ingestB(baseLines[:8], t0.Add(10*time.Second))

		bun, err := svcB.ExportBundle(ctx)
		if err != nil {
			t.Fatalf("ExportBundle B: %v", err)
		}
		if bun.Version != syncer.BundleVersionIncrementalSources {
			t.Fatalf("expected v%d bundle for multi-source incremental session, got v%d",
				syncer.BundleVersionIncrementalSources, bun.Version)
		}
		if len(bun.ThreadSources) < 2 {
			t.Fatalf("expected >=2 thread_sources rows in v4 bundle, got %d", len(bun.ThreadSources))
		}

		// Explicit version gate: v3 bundle carrying ThreadSources must be rejected.
		downgraded := bun
		downgraded.Version = syncer.BundleVersionChunkedSources
		if _, err := svcA.ApplyBundle(ctx, downgraded); err == nil {
			t.Fatal("expected ApplyBundle to reject downgraded v3 bundle carrying ThreadSources")
		}

		// Valid v4 linear bundle merges losslessly.
		if _, err := svcA.ApplyBundle(ctx, bun); err != nil {
			t.Fatalf("ApplyBundle linear v4: %v", err)
		}
		thA, _, stepsA, err := sA.ThreadDetail(ctx, tid)
		if err != nil {
			t.Fatalf("ThreadDetail A after linear sync: %v", err)
		}
		if thA.ArtifactCount != 7 || len(stepsA) != 7 {
			t.Fatalf("expected 7 steps after linear sync, got meta=%d steps=%d", thA.ArtifactCount, len(stepsA))
		}
		// Both prefix (turn 2) and suffix (turn 7) must match workspace search on Peer A.
		for _, marker := range []string{"sync_marker_0002", "sync_marker_0007"} {
			res, err := sA.SearchM0Paged(ctx, store.M0SearchRequest{Query: marker, Workspace: wsA, Limit: 10})
			if err != nil || len(res.Hits) == 0 {
				t.Fatalf("expected Peer A workspace search hit for %s, got len=%d err=%v", marker, len(res.Hits), err)
			}
		}
		// Stale ingest checkpoint on A must have been invalidated when sm_threads advanced.
		if _, hasCP, err := sA.GetIngestCheckpoint(ctx, tid); err != nil || hasCP {
			t.Fatalf("expected stale sm_ingest_checkpoints cleared after sync update, hasCP=%v err=%v", hasCP, err)
		}
	})

	// Subtest 2: Divergent incremental sessions (A=4->6 vs B=4->5'->7) MUST be atomically refused pre-write!
	t.Run("DivergentRefusedAtomicallyZeroMixing", func(t *testing.T) {
		sA, _, svcA, ingestA := makePeer(t, "peer-div-a")
		_, _, svcB, ingestB := makePeer(t, "peer-div-b")

		ingestA(baseLines[:5], t0.Add(1*time.Second))
		ingestA(baseLines[:7], t0.Add(5*time.Second))

		ingestB(baseLines[:5], t0.Add(1*time.Second))
		forkB := append([]string(nil), baseLines...)
		forkB[5] = strings.ReplaceAll(forkB[5], "sync_marker_0005", "fork_b_marker_0005")
		ingestB(forkB, t0.Add(15*time.Second))

		thBefore, _, stepsBefore, err := sA.ThreadDetail(ctx, tid)
		if err != nil || len(stepsBefore) != 6 {
			t.Fatalf("Peer A before sync: len=%d err=%v", len(stepsBefore), err)
		}
		var srcBefore, projBefore, artBefore, tsBefore int
		_ = sA.DB().QueryRow(ctx, `SELECT COUNT(*) FROM pm_sources WHERE scope=$1`, sA.Scope()).Scan(&srcBefore)
		_ = sA.DB().QueryRow(ctx, `SELECT COUNT(*) FROM pm_projections WHERE scope=$1`, sA.Scope()).Scan(&projBefore)
		_ = sA.DB().QueryRow(ctx, `SELECT COUNT(*) FROM pm_hg_artifacts WHERE scope=$1`, sA.Scope()).Scan(&artBefore)
		_ = sA.DB().QueryRow(ctx, `SELECT COUNT(*) FROM sm_thread_sources WHERE scope=$1`, sA.Scope()).Scan(&tsBefore)

		bunB, err := svcB.ExportBundle(ctx)
		if err != nil {
			t.Fatalf("ExportBundle B: %v", err)
		}
		_, err = svcA.ApplyBundle(ctx, bunB)
		if !errors.Is(err, syncer.ErrSyncConflict) {
			t.Fatalf("expected ErrSyncConflict on divergent session merge, got %v", err)
		}

		// Peer A must remain 100% untouched (zero mixed rows from B!).
		thAfter, _, stepsAfter, err := sA.ThreadDetail(ctx, tid)
		if err != nil {
			t.Fatalf("Peer A ThreadDetail after conflict: %v", err)
		}
		if thAfter.SourceID != thBefore.SourceID || thAfter.SessionID != thBefore.SessionID ||
			len(stepsAfter) != 6 || !strings.Contains(stepsAfter[4].Body, "sync_marker_0005") {
			t.Fatalf("Peer A mutated after conflict: before=%+v after=%+v step5=%q", thBefore, thAfter, stepsAfter[4].Body)
		}
		var srcAfter, projAfter, artAfter, tsAfter int
		_ = sA.DB().QueryRow(ctx, `SELECT COUNT(*) FROM pm_sources WHERE scope=$1`, sA.Scope()).Scan(&srcAfter)
		_ = sA.DB().QueryRow(ctx, `SELECT COUNT(*) FROM pm_projections WHERE scope=$1`, sA.Scope()).Scan(&projAfter)
		_ = sA.DB().QueryRow(ctx, `SELECT COUNT(*) FROM pm_hg_artifacts WHERE scope=$1`, sA.Scope()).Scan(&artAfter)
		_ = sA.DB().QueryRow(ctx, `SELECT COUNT(*) FROM sm_thread_sources WHERE scope=$1`, sA.Scope()).Scan(&tsAfter)
		if srcAfter != srcBefore || projAfter != projBefore || artAfter != artBefore || tsAfter != tsBefore {
			t.Fatalf("divergent ApplyBundle leaked partial writes: before=(%d,%d,%d,%d) after=(%d,%d,%d,%d)",
				srcBefore, projBefore, artBefore, tsBefore, srcAfter, projAfter, artAfter, tsAfter)
		}
	})

	// Subtest 3: Rewound + workspace-reassigned thread syncs exact lower artifact_count & isolates workspaces.
	t.Run("RewoundAndWorkspaceReassignedSync", func(t *testing.T) {
		sA, _, svcA, ingestA := makePeer(t, "peer-rw-a")
		_, _, svcB, ingestB := makePeer(t, "peer-rw-b")

		// Peer A holds 6 turns in wsA; Peer B imports 6 turns in wsA then rewrites to 4 turns in wsB.
		ingestA(baseLines[:7], t0.Add(2*time.Second))
		ingestB(baseLines[:7], t0.Add(2*time.Second))
		wsBLines := buildSyncPiLines("pi-sync-inc", wsB, 4)
		wsBLines[2] = strings.ReplaceAll(wsBLines[2], "sync_marker_0002", "wsb_only_marker_0002")
		ingestB(wsBLines, t0.Add(20*time.Second))

		bunB, err := svcB.ExportBundle(ctx)
		if err != nil {
			t.Fatalf("ExportBundle B: %v", err)
		}
		if _, err := svcA.ApplyBundle(ctx, bunB); err != nil {
			t.Fatalf("ApplyBundle rewound+reassigned: %v", err)
		}
		thA, _, stepsA, err := sA.ThreadDetail(ctx, tid)
		if err != nil {
			t.Fatalf("ThreadDetail A after rewind sync: %v", err)
		}
		if thA.ArtifactCount != 4 || thA.TurnCount != 4 || len(stepsA) != 4 || thA.Workspace != wsB {
			t.Fatalf("expected exact rewound metadata (4 steps, ws=%s), got turns=%d arts=%d len=%d ws=%s",
				wsB, thA.TurnCount, thA.ArtifactCount, len(stepsA), thA.Workspace)
		}
		leak, err := sA.SearchM0Paged(ctx, store.M0SearchRequest{Query: "sync_marker_0002", Workspace: wsB, Limit: 10})
		if err != nil || len(leak.Hits) != 0 {
			t.Fatalf("old wsA text leaked into wsB on synced peer: hits=%d err=%v", len(leak.Hits), err)
		}
	})

	// Subtest 4: Legacy single-source v3 bundle still applies cleanly and populates sm_thread_sources.
	t.Run("LegacyV3SingleSourceBundleStillApplies", func(t *testing.T) {
		sA, _, svcA, _ := makePeer(t, "peer-leg-a")
		_, _, svcB, ingestB := makePeer(t, "peer-leg-b")

		ingestB(baseLines[:5], t0.Add(1*time.Second))
		bun, err := svcB.ExportBundle(ctx)
		if err != nil {
			t.Fatalf("ExportBundle single-source: %v", err)
		}
		if bun.Version > syncer.BundleVersionChunkedSources || len(bun.ThreadSources) != 0 {
			t.Fatalf("single-source bundle should remain <= v3 compatible, got v%d thread_sources=%d",
				bun.Version, len(bun.ThreadSources))
		}
		if _, err := svcA.ApplyBundle(ctx, bun); err != nil {
			t.Fatalf("ApplyBundle legacy v%d: %v", bun.Version, err)
		}
		var tsCount int
		if err := sA.DB().QueryRow(ctx, `SELECT COUNT(*) FROM sm_thread_sources WHERE scope=$1 AND thread_id=$2`,
			sA.Scope(), tid).Scan(&tsCount); err != nil || tsCount != 1 {
			t.Fatalf("expected 1 populated sm_thread_sources row after legacy bundle apply, got %d err=%v", tsCount, err)
		}
	})

	// Subtest 5: sm_thread_sources query/write errors MUST propagate (never silently ignored!).
	t.Run("ThreadSourcesErrorsNeverSilentlyIgnored", func(t *testing.T) {
		sA, _, svcA, ingestA := makePeer(t, "peer-err-a")
		_, _, svcB, ingestB := makePeer(t, "peer-err-b")

		ingestA(baseLines[:5], t0.Add(1*time.Second))
		ingestA(baseLines[:7], t0.Add(5*time.Second))
		bunV4, err := svcA.ExportBundle(ctx)
		if err != nil {
			t.Fatalf("ExportBundle v4: %v", err)
		}

		// Break sm_thread_sources on A (rename source_id) -> ExportBundle MUST return an error!
		if _, err := sA.DB().Exec(ctx, `ALTER TABLE sm_thread_sources RENAME COLUMN source_id TO broken_source_id`); err != nil {
			t.Fatalf("alter sm_thread_sources on A: %v", err)
		}
		if _, err := svcA.ExportBundle(ctx); err == nil {
			t.Fatal("ExportBundle silently ignored sm_thread_sources query error")
		}

		// Break sm_thread_sources writes on B via failing CHECK constraint -> ApplyBundle MUST return an error!
		ingestB(baseLines[:5], t0.Add(1*time.Second))
		if _, err := svcB.ExportBundle(ctx); err != nil {
			t.Fatalf("sanity export B: %v", err)
		}
		// Add an always-failing write constraint on new inserts on a fresh target peer.
		sC, _, svcC, _ := makePeer(t, "peer-err-c")
		if _, err := sC.DB().Exec(ctx, `ALTER TABLE sm_thread_sources ADD CONSTRAINT reject_ts_write CHECK (false)`); err != nil {
			t.Fatalf("add reject constraint on C: %v", err)
		}
		if _, err := svcC.ApplyBundle(ctx, bunV4); err == nil {
			t.Fatal("ApplyBundle silently ignored sm_thread_sources write error")
		}
	})
}
