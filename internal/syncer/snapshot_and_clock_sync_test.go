package syncer_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/store"
	"github.com/pi-dal/smashmem/internal/syncer"
)

func TestSyncerSameSessionClockSkewFastForwardNoRegressionAndEdgeCases(t *testing.T) {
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
		s := store.New(pool, "sync-clock")
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("Migrate %s: %v", devID, err)
		}
		dir := t.TempDir()
		f := filepath.Join(dir, "pi-sync-clock.jsonl")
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

	const tid = "pi:pi-sync-clock"
	const ws = "/tmp/ws-sync-clock"
	lines := buildSyncPiLines("pi-sync-clock", ws, 9)
	t0 := time.Now().Add(-time.Hour).Truncate(time.Second)

	// 1. Matrix across clock skew, both directions, different step counts (2->5, 4->7, 4->9),
	//    repeat idempotent sync, and checkpoint preservation/invalidation.
	for _, tc := range []struct {
		name      string
		shortN    int
		longN     int
		shortSec  int
		longSec   int
		reverse   bool
		wantMerge int
	}{
		{"LinearFastForwardNewer", 4, 7, 1, 2, false, 1},
		{"FastForwardSameMtime", 4, 7, 2, 2, false, 1},
		{"FastForwardOlderLong", 4, 7, 5, 2, false, 1},
		{"FastForwardMultiStep2To9", 2, 9, 8, 3, false, 1},
		{"NoRegressionNewerShort", 4, 7, 5, 2, true, 0},
		{"NoRegressionOlderShort", 4, 7, 1, 2, true, 0},
		{"NoRegression2Into9Newer", 2, 9, 9, 3, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shortDB, _, shortSvc, ingestShort := makePeer(t, "short")
			longDB, longMgr, longSvc, ingestLong := makePeer(t, "long")

			ingestShort(lines[:tc.shortN+1], t0.Add(time.Duration(tc.shortSec)*time.Second))
			ingestLong(lines[:tc.shortN+1], t0)
			ingestLong(lines[:tc.longN+1], t0.Add(time.Duration(tc.longSec)*time.Second))

			thShort, _, _, err := shortDB.ThreadDetail(ctx, tid)
			if err != nil {
				t.Fatalf("short ThreadDetail: %v", err)
			}
			thLong, _, _, err := longDB.ThreadDetail(ctx, tid)
			if err != nil {
				t.Fatalf("long ThreadDetail: %v", err)
			}
			if thShort.SessionID != thLong.SessionID || thShort.SourceID == thLong.SourceID {
				t.Fatalf("expected same session with distinct head sources: short=%+v long=%+v", thShort, thLong)
			}

			dstDB, recvSvc, sendSvc := shortDB, shortSvc, longSvc
			if tc.reverse {
				dstDB, recvSvc, sendSvc = longDB, longSvc, shortSvc
			}
			bun, err := sendSvc.ExportBundle(ctx)
			if err != nil {
				t.Fatalf("ExportBundle: %v", err)
			}
			stats, err := recvSvc.ApplyBundle(ctx, bun)
			if err != nil {
				t.Fatalf("ApplyBundle: %v", err)
			}
			if stats.ThreadsMerged != tc.wantMerge {
				t.Fatalf("ThreadsMerged=%d want=%d", stats.ThreadsMerged, tc.wantMerge)
			}

			thAfter, _, stepsAfter, err := dstDB.ThreadDetail(ctx, tid)
			if err != nil {
				t.Fatalf("dst ThreadDetail: %v", err)
			}
			if thAfter.SourceID != thLong.SourceID || thAfter.SessionID != thLong.SessionID ||
				thAfter.ArtifactCount != tc.longN || thAfter.TurnCount != tc.longN || len(stepsAfter) != tc.longN {
				t.Fatalf("inconsistent head after sync: th=%+v len=%d want longN=%d src=%s",
					thAfter, len(stepsAfter), tc.longN, thLong.SourceID)
			}

			// Repeat sync in the same direction must be strictly idempotent (ThreadsMerged == 0).
			repStats, err := recvSvc.ApplyBundle(ctx, bun)
			if err != nil {
				t.Fatalf("repeat ApplyBundle: %v", err)
			}
			if repStats.ThreadsMerged != 0 {
				t.Fatalf("expected 0 ThreadsMerged on repeat sync, got %d", repStats.ThreadsMerged)
			}

			// Syncing back in the opposite direction after convergence must also be idempotent.
			backBun, err := recvSvc.ExportBundle(ctx)
			if err != nil {
				t.Fatalf("reverse ExportBundle: %v", err)
			}
			backStats, err := sendSvc.ApplyBundle(ctx, backBun)
			if err != nil {
				t.Fatalf("reverse ApplyBundle: %v", err)
			}
			if backStats.ThreadsMerged != 0 && tc.reverse {
				// When tc.reverse is true, sendSvc (short) now fast-forwards cleanly to long!
				if backStats.ThreadsMerged != 1 {
					t.Fatalf("expected fast-forward back-sync merged=1, got %d", backStats.ThreadsMerged)
				}
			}

			// Checkpoint invariant:
			// - On fast-forward (!reverse): stale short checkpoint was invalidated.
			// - On keep-local (reverse): long checkpoint stayed intact and supports incremental append!
			_, hasCP, err := dstDB.GetIngestCheckpoint(ctx, tid)
			if err != nil {
				t.Fatalf("GetIngestCheckpoint: %v", err)
			}
			if !tc.reverse && hasCP {
				t.Fatal("expected stale short checkpoint cleared after fast-forward")
			}
			if tc.reverse {
				if !hasCP {
					t.Fatal("expected long checkpoint preserved after non-regressing shorter prefix sync")
				}
				if tc.longN < len(lines)-1 {
					beforeReuse := longMgr.IncrementalStats().PrefixReused
					ingestLong(lines[:tc.longN+2], t0.Add(time.Duration(tc.longSec+30)*time.Second))
					if longMgr.IncrementalStats().PrefixReused != beforeReuse+1 {
						t.Fatalf("expected long peer to retain incremental prefix reuse after shorter sync, before=%d after=%d",
							beforeReuse, longMgr.IncrementalStats().PrefixReused)
					}
				}
			}
		})
	}

	// 2. Withdrawal propagation across skewed clocks in BOTH directions (never un-withdrawn).
	t.Run("WithdrawalPropagationBothDirectionsSkewedClock", func(t *testing.T) {
		shortDB, _, shortSvc, ingestShort := makePeer(t, "wd-short")
		longDB, _, longSvc, ingestLong := makePeer(t, "wd-long")

		ingestShort(lines[:5], t0.Add(10*time.Second))
		ingestLong(lines[:5], t0)
		ingestLong(lines[:8], t0.Add(2*time.Second))

		thShort, _, _, err := shortDB.ThreadDetail(ctx, tid)
		if err != nil {
			t.Fatal(err)
		}
		// Short (t=10) withdraws prefix source and syncs to Long (t=2, 7 steps):
		// Long must keep its 7-step head AND immediately become withheld!
		if err := shortDB.PG().WithdrawSource(ctx, shortDB.Scope(), thShort.SourceID); err != nil {
			t.Fatal(err)
		}
		shortBun, err := shortSvc.ExportBundle(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := longSvc.ApplyBundle(ctx, shortBun); err != nil {
			t.Fatalf("ApplyBundle withdrawn short -> long: %v", err)
		}
		if _, _, _, err := longDB.ThreadDetail(ctx, tid); !errors.Is(err, store.ErrThreadWithheld) {
			t.Fatalf("expected long ThreadDetail withheld after prefix withdrawal sync, got %v", err)
		}
		// Syncing unwithdrawn long head back to short must NOT un-withdraw prefix on short!
		longBun, err := longSvc.ExportBundle(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := shortSvc.ApplyBundle(ctx, longBun); err != nil {
			t.Fatalf("ApplyBundle long -> withdrawn short: %v", err)
		}
		if _, _, _, err := shortDB.ThreadDetail(ctx, tid); !errors.Is(err, store.ErrThreadWithheld) {
			t.Fatalf("expected short ThreadDetail to stay withheld after fast-forward, got %v", err)
		}
	})

	// 3. Real rewind creating a brand-new generation session_id still switches cleanly via LWW!
	t.Run("DisjointSessionRealRewindUnaffected", func(t *testing.T) {
		peerA, _, svcA, ingestA := makePeer(t, "rw-a")
		peerB, _, svcB, ingestB := makePeer(t, "rw-b")

		ingestA(lines[:5], t0.Add(1*time.Second))
		ingestA(lines[:8], t0.Add(2*time.Second))

		ingestB(lines[:5], t0.Add(1*time.Second))
		ingestB(lines[:8], t0.Add(2*time.Second))
		// Real exact rewind 7 -> 4 on peer B mints a brand-new session_id at t0+20s.
		ingestB(lines[:5], t0.Add(20*time.Second))

		thB, _, stepsB, err := peerB.ThreadDetail(ctx, tid)
		if err != nil || len(stepsB) != 4 {
			t.Fatalf("peerB rewind ThreadDetail: len=%d err=%v", len(stepsB), err)
		}
		bunB, err := svcB.ExportBundle(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svcA.ApplyBundle(ctx, bunB); err != nil {
			t.Fatalf("ApplyBundle real rewind B -> A: %v", err)
		}
		thA, _, stepsA, err := peerA.ThreadDetail(ctx, tid)
		if err != nil {
			t.Fatal(err)
		}
		if thA.SessionID != thB.SessionID || thA.SourceID != thB.SourceID || thA.ArtifactCount != 4 || len(stepsA) != 4 {
			t.Fatalf("peerA failed to adopt real rewound session: A=%+v (steps=%d) want B=%+v", thA, len(stepsA), thB)
		}
	})

	// 4. Bundle that attempts to extend local peer's active session while NOT advancing head
	//    (e.g. peer B rewound at older timestamp while also exporting 7-step historical session)
	//    must be atomically refused with ErrSyncConflict.
	t.Run("RefusesSilentMutationOfRetainedActiveSession", func(t *testing.T) {
		peerA, _, svcA, ingestA := makePeer(t, "mut-a")
		_, _, svcB, ingestB := makePeer(t, "mut-b")

		// Peer A sits at 4 steps (session S1) with a newer clock t0+50s.
		ingestA(lines[:5], t0.Add(50*time.Second))
		// Peer B grew S1 to 7 steps at t0+2s, then rewound to disjoint S2 (4 steps) at t0+10s (< t0+50s).
		ingestB(lines[:5], t0.Add(1*time.Second))
		ingestB(lines[:8], t0.Add(2*time.Second))
		ingestB(lines[:5], t0.Add(10*time.Second))

		bunB, err := svcB.ExportBundle(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, err = svcA.ApplyBundle(ctx, bunB)
		if !errors.Is(err, syncer.ErrSyncConflict) {
			t.Fatalf("expected ErrSyncConflict when bundle would extend retained active session without advancing head, got %v", err)
		}
		// Peer A must remain completely untouched at 4 steps.
		thA, _, stepsA, err := peerA.ThreadDetail(ctx, tid)
		if err != nil || thA.ArtifactCount != 4 || len(stepsA) != 4 {
			t.Fatalf("Peer A mutated after refusal: th=%+v len=%d err=%v", thA, len(stepsA), err)
		}
	})
}

func TestSyncerExportConsistentSnapshotSingleConnAndTornBundleRejection(t *testing.T) {
	srv, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	defer srv.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	makePeer := func(t *testing.T, devID string) (*store.Store, *importers.Manager, *syncer.Service, func([]string, time.Time), string) {
		t.Helper()
		pool, clean, err := srv.Schema(ctx)
		if err != nil {
			t.Fatalf("Schema %s: %v", devID, err)
		}
		t.Cleanup(clean)
		s := store.New(pool, "sync-snap")
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("Migrate %s: %v", devID, err)
		}
		dir := t.TempDir()
		f := filepath.Join(dir, "pi-sync-snap.jsonl")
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
		var schemaName string
		if err := pool.QueryRow(ctx, `SELECT current_schema()`).Scan(&schemaName); err != nil {
			t.Fatal(err)
		}
		return s, mgr, svc, ingest, schemaName
	}

	const tid = "pi:pi-sync-snap"
	const ws = "/tmp/ws-sync-snap"
	t0 := time.Now().Add(-time.Hour).Truncate(time.Second)

	// Build >= 64 KiB Pi JSONL so M0 uses chunked source storage (verifying chunks + D + E + threads in one snapshot!).
	bigLines := buildSyncPiLines("pi-sync-snap", ws, 7)
	pad := strings.Repeat("chunked_snapshot_payload_segment_", 600) // ~20 KiB per turn -> >80 KiB at 4 turns
	for i := 1; i < len(bigLines); i++ {
		bigLines[i] = strings.Replace(bigLines[i], "payload", pad, 1)
	}

	// 1. Paused mid-export while concurrent 4->7 append commits: snapshot MUST stay atomic (4 steps + chunked source + D memory).
	t.Run("ConsistentSnapshotDuringConcurrentAppendWithChunkedSourcesAndLayerD", func(t *testing.T) {
		sA, _, svcA, ingestA, _ := makePeer(t, "snap-a")
		sB, _, svcB, _, _ := makePeer(t, "snap-b")

		ingestA(bigLines[:5], t0)
		if _, err := sA.AddMemory(ctx, store.AddMemoryInput{
			Doc: "snap-mem-1", Title: "Snapshot Decision", Body: "Export must keep M0 chunks, E artifacts, D entries, and thread head on one snapshot", UnitType: "decision",
		}); err != nil {
			t.Fatal(err)
		}

		barrier, err := sA.DB().Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer barrier.Rollback(context.Background())
		if _, err := barrier.Exec(ctx, `LOCK TABLE sm_memory_meta IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatal(err)
		}

		type expRes struct {
			b   syncer.Bundle
			err error
		}
		done := make(chan expRes, 1)
		go func() {
			b, err := svcA.ExportBundle(ctx)
			done <- expRes{b, err}
		}()

		for {
			var waiting bool
			if err := barrier.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE relation='sm_memory_meta'::regclass AND NOT granted)`).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting {
				break
			}
			select {
			case r := <-done:
				t.Fatalf("ExportBundle completed before lock barrier: %v", r.err)
			case <-time.After(10 * time.Millisecond):
			}
		}

		// Commit concurrent append 4 -> 7 while ExportBundle is paused inside its read-only snapshot.
		ingestA(bigLines[:8], t0.Add(time.Minute))
		if err := barrier.Rollback(ctx); err != nil {
			t.Fatal(err)
		}

		res := <-done
		if res.err != nil {
			t.Fatalf("ExportBundle failed: %v", res.err)
		}
		bun := res.b
		if bun.Version < syncer.BundleVersionChunkedSources || len(bun.SourceChunks) == 0 {
			t.Fatalf("expected chunked source bundle (>=v3), got v%d chunks=%d", bun.Version, len(bun.SourceChunks))
		}
		if len(bun.Threads) != 1 || bun.Threads[0].ArtifactCount != 4 || len(bun.HGArtifacts) != 4 {
			t.Fatalf("snapshot tore between layers: threads=%+v artifacts=%d", bun.Threads, len(bun.HGArtifacts))
		}
		if _, err := svcB.ApplyBundle(ctx, bun); err != nil {
			t.Fatalf("ApplyBundle snapshot to B: %v", err)
		}
		thB, _, stepsB, err := sB.ThreadDetail(ctx, tid)
		if err != nil || thB.ArtifactCount != 4 || len(stepsB) != 4 {
			t.Fatalf("Peer B ThreadDetail mismatch: th=%+v len=%d err=%v", thB, len(stepsB), err)
		}
		if _, err := sB.GetMemory(ctx, "snap-mem-1", 0, "e1"); err != nil {
			t.Fatalf("Peer B missing Layer-D memory from snapshot: %v", err)
		}
	})

	// 2. Single-connection pool (MaxConns=1) ExportBundle MUST complete without cursor or pool self-deadlock!
	t.Run("SingleConnectionPoolExportNoDeadlock", func(t *testing.T) {
		sA, _, _, ingestA, schemaName := makePeer(t, "single-conn")
		ingestA(bigLines[:5], t0)
		ingestA(bigLines[:8], t0.Add(time.Minute))
		if _, err := sA.AddMemory(ctx, store.AddMemoryInput{
			Doc: "single-conn-mem", Title: "Single Conn", Body: "No pool self-deadlock on MaxConns=1", UnitType: "fact",
		}); err != nil {
			t.Fatal(err)
		}

		cfg := sA.DB().Config().Copy()
		cfg.MaxConns = 1
		cfg.MinConns = 1
		cfg.ConnConfig.RuntimeParams["search_path"] = schemaName + ",public"
		singlePool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatalf("pgxpool.NewWithConfig(MaxConns=1): %v", err)
		}
		defer singlePool.Close()

		singleStore := store.New(singlePool, "sync-snap")
		singleSvc := syncer.New(singleStore, config.SyncConfig{DeviceID: "single-conn"})

		expCtx, expCancel := context.WithTimeout(ctx, 5*time.Second)
		defer expCancel()
		bun, err := singleSvc.ExportBundle(expCtx)
		if err != nil {
			t.Fatalf("ExportBundle on MaxConns=1 pool failed: %v", err)
		}
		if len(bun.Threads) != 1 || bun.Threads[0].ArtifactCount != 7 || len(bun.HGArtifacts) != 7 || len(bun.SourceChunks) == 0 {
			t.Fatalf("unexpected single-conn export: threads=%d arts=%d chunks=%d",
				len(bun.Threads), len(bun.HGArtifacts), len(bun.SourceChunks))
		}
	})

	// 3. ApplyBundle MUST atomically reject torn / incomplete bundles before writing a single row!
	t.Run("ApplyBundleAtomicallyRejectsTornAndIncompleteBundles", func(t *testing.T) {
		sSrc, _, svcSrc, ingestSrc, _ := makePeer(t, "torn-src")
		ingestSrc(bigLines[:5], t0)
		ingestSrc(bigLines[:8], t0.Add(time.Minute))
		if _, err := sSrc.AddMemory(ctx, store.AddMemoryInput{
			Doc: "d-a", Title: "A", Body: "memory A", UnitType: "fact",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := sSrc.AddMemory(ctx, store.AddMemoryInput{
			Doc: "d-b", Title: "B", Body: "memory B", UnitType: "fact",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := sSrc.LinkMemories(ctx, "d-a", "requires", "d-b"); err != nil {
			t.Fatal(err)
		}

		validBun, err := svcSrc.ExportBundle(ctx)
		if err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name   string
			mutate func(syncer.Bundle) syncer.Bundle
		}{
			{
				name: "MissingHeadSourceAndTruncatedArtifacts",
				mutate: func(b syncer.Bundle) syncer.Bundle {
					headSrc := b.Threads[0].SourceID
					var kept []syncer.SourceRow
					for _, sr := range b.Sources {
						if sr.SourceID != headSrc {
							kept = append(kept, sr)
						}
					}
					b.Sources = kept
					b.HGArtifacts = append([]syncer.HGArtifactRow(nil), b.HGArtifacts[:4]...)
					return b
				},
			},
			{
				name: "PresentHeadSourceButTruncatedArtifacts",
				mutate: func(b syncer.Bundle) syncer.Bundle {
					b.HGArtifacts = append([]syncer.HGArtifactRow(nil), b.HGArtifacts[:4]...)
					return b
				},
			},
			{
				name: "MissingProjectionReferencedByArtifact",
				mutate: func(b syncer.Bundle) syncer.Bundle {
					b.Projections = append([]syncer.ProjectionRow(nil), b.Projections[:len(b.Projections)-1]...)
					return b
				},
			},
			{
				name: "MissingSourceReferencedByProjection",
				mutate: func(b syncer.Bundle) syncer.Bundle {
					b.Sources = nil
					b.SourceChunks = nil
					b.SourceManifests = nil
					return b
				},
			},
			{
				name: "ThreadSourcesMissingThreadHead",
				mutate: func(b syncer.Bundle) syncer.Bundle {
					headSrc := b.Threads[0].SourceID
					var kept []syncer.ThreadSourceRow
					for _, ts := range b.ThreadSources {
						if ts.SourceID != headSrc {
							kept = append(kept, ts)
						}
					}
					b.ThreadSources = kept
					return b
				},
			},
			{
				name: "LinkReferencingMissingEntry",
				mutate: func(b syncer.Bundle) syncer.Bundle {
					b.Links = append(append([]syncer.LinkRow(nil), b.Links...), syncer.LinkRow{
						DocID: "d-a", Revision: 1, SrcEID: "e1", Kind: "requires",
						DstDocID: "d-missing", DstRevision: 1, DstEID: "e1",
					})
					return b
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sDst, _, svcDst, _, _ := makePeer(t, "torn-dst")
				bad := tc.mutate(validBun)
				if _, err := svcDst.ApplyBundle(ctx, bad); !errors.Is(err, syncer.ErrIncompleteBundle) {
					t.Fatalf("expected ErrIncompleteBundle for %s, got %v", tc.name, err)
				}
				// Verify zero rows were committed into receiver on rejection!
				for _, tbl := range []string{"pm_sources", "pm_projections", "pm_hg_artifacts", "sm_threads", "sm_thread_sources", "pm_entries"} {
					var cnt int
					if err := sDst.DB().QueryRow(ctx, "SELECT COUNT(*) FROM "+tbl+" WHERE scope=$1", sDst.Scope()).Scan(&cnt); err != nil {
						t.Fatalf("count %s: %v", tbl, err)
					}
					if cnt != 0 {
						t.Fatalf("rejected torn bundle %s leaked %d rows into %s", tc.name, cnt, tbl)
					}
				}
			})
		}
	})

	// 4. ExportBundle MUST propagate table query errors (including sm_memory_meta / companion tables)
	//    instead of silently omitting layers.
	t.Run("ExportBundlePropagatesCompanionTableErrors", func(t *testing.T) {
		sA, _, svcA, ingestA, _ := makePeer(t, "err-exp")
		ingestA(bigLines[:5], t0)
		if _, err := sA.DB().Exec(ctx, `ALTER TABLE sm_memory_meta RENAME COLUMN thread_id TO broken_thread_id`); err != nil {
			t.Fatal(err)
		}
		if _, err := svcA.ExportBundle(ctx); err == nil {
			t.Fatal("ExportBundle silently ignored sm_memory_meta query error")
		}
	})

	// 5. Legitimate legacy v1 bundle (E-only, no threads/sources) continues to apply cleanly.
	t.Run("LegacyV1BundleRemainsCompatible", func(t *testing.T) {
		sDst, _, svcDst, _, _ := makePeer(t, "leg-v1")
		legacy := syncer.Bundle{
			Version: syncer.BundleVersionLegacy,
			Scope:   sDst.Scope(),
			HGArtifacts: []syncer.HGArtifactRow{
				{SessionID: "sess-leg", ArtifactID: "a1", Kind: string(pgstore.HGMessage), StepIdx: 1, Body: "hello"},
				{SessionID: "sess-leg", ArtifactID: "a2", Kind: string(pgstore.HGMessage), StepIdx: 2, Body: "world"},
			},
			HGHyperedges: []syncer.HGHyperedgeRow{
				{SessionID: "sess-leg", EdgeID: "e1", StepIdx: 1},
				{SessionID: "sess-leg", EdgeID: "e2", StepIdx: 2},
			},
			HGVis: []syncer.HGEdgeRefRow{
				{SessionID: "sess-leg", EdgeID: "e2", ArtifactID: "a1"},
			},
			HGOut: []syncer.HGEdgeRefRow{
				{SessionID: "sess-leg", EdgeID: "e1", ArtifactID: "a1"},
				{SessionID: "sess-leg", EdgeID: "e2", ArtifactID: "a2"},
			},
		}
		if _, err := svcDst.ApplyBundle(ctx, legacy); err != nil {
			t.Fatalf("ApplyBundle legitimate legacy v1: %v", err)
		}
	})
}

func TestSyncerV4PrefixSourceMappingCompletenessAndAtomicity(t *testing.T) {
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
		s := store.New(pool, "sync-prefix-map")
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("Migrate %s: %v", devID, err)
		}
		dir := t.TempDir()
		f := filepath.Join(dir, "pi-prefix-map.jsonl")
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

	const tid = "pi:pi-prefix-map"
	const wsA = "/tmp/ws-prefix-map-a"
	const wsB = "/tmp/ws-prefix-map-b"
	linesA := buildSyncPiLines("pi-prefix-map", wsA, 7)
	t0 := time.Now().Add(-time.Hour).Truncate(time.Second)

	_, _, sender, ingestSender := makePeer(t, "v4-sender")
	ingestSender(linesA[:5], t0)
	ingestSender(linesA[:8], t0.Add(time.Minute))
	fullV4, err := sender.ExportBundle(ctx)
	if err != nil {
		t.Fatalf("ExportBundle v4: %v", err)
	}
	if fullV4.Version != syncer.BundleVersionIncrementalSources || len(fullV4.Threads) != 1 || len(fullV4.ThreadSources) != 2 {
		t.Fatalf("expected v4 bundle with 1 thread and 2 thread_sources, got v%d threads=%d ts=%d",
			fullV4.Version, len(fullV4.Threads), len(fullV4.ThreadSources))
	}

	// 1. Valid complete v4 bundle succeeds and preserves both prefix & suffix workspace search.
	t.Run("CompleteV4PreservesPrefixAndSuffixWorkspaceSearch", func(t *testing.T) {
		dst, _, recv, _ := makePeer(t, "v4-full-dst")
		if _, err := recv.ApplyBundle(ctx, fullV4); err != nil {
			t.Fatalf("ApplyBundle full v4: %v", err)
		}
		_, _, steps, err := dst.ThreadDetail(ctx, tid)
		if err != nil || len(steps) != 7 {
			t.Fatalf("ThreadDetail expected 7 steps, got %d err=%v", len(steps), err)
		}
		for _, needle := range []string{"sync_marker_0002", "sync_marker_0007"} {
			res, err := dst.SearchM0Paged(ctx, store.M0SearchRequest{Query: needle, Workspace: wsA, Limit: 10})
			if err != nil || len(res.Hits) != 1 {
				t.Fatalf("workspace search %s expected 1 hit, got %d err=%v", needle, len(res.Hits), err)
			}
		}
	})

	// 2. Incomplete or inconsistent ThreadSources on v4/multi-source bundles MUST be refused
	//    atomically before writing a single row (0 partial writes).
	badCases := []struct {
		name   string
		mutate func(syncer.Bundle) syncer.Bundle
	}{
		{
			name: "MissingNonHeadPrefixMapping",
			mutate: func(b syncer.Bundle) syncer.Bundle {
				headSrc := b.Threads[0].SourceID
				b.ThreadSources = nil
				for _, r := range fullV4.ThreadSources {
					if r.SourceID == headSrc {
						b.ThreadSources = append(b.ThreadSources, r)
					}
				}
				return b
			},
		},
		{
			name: "ClearedAllThreadSourcesOnV4",
			mutate: func(b syncer.Bundle) syncer.Bundle {
				b.ThreadSources = nil
				return b
			},
		},
		{
			name: "DisguisedMultiSourceAsV3WithoutMappings",
			mutate: func(b syncer.Bundle) syncer.Bundle {
				b.Version = syncer.BundleVersionChunkedSources
				b.ThreadSources = nil
				return b
			},
		},
		{
			name: "PrefixMappingWrongWorkspace",
			mutate: func(b syncer.Bundle) syncer.Bundle {
				headSrc := b.Threads[0].SourceID
				b.ThreadSources = append([]syncer.ThreadSourceRow(nil), fullV4.ThreadSources...)
				for i := range b.ThreadSources {
					if b.ThreadSources[i].SourceID != headSrc {
						b.ThreadSources[i].Workspace = wsB
					}
				}
				return b
			},
		},
		{
			name: "PrefixMappingEmptyWorkspace",
			mutate: func(b syncer.Bundle) syncer.Bundle {
				headSrc := b.Threads[0].SourceID
				b.ThreadSources = append([]syncer.ThreadSourceRow(nil), fullV4.ThreadSources...)
				for i := range b.ThreadSources {
					if b.ThreadSources[i].SourceID != headSrc {
						b.ThreadSources[i].Workspace = ""
					}
				}
				return b
			},
		},
		{
			name: "HeadMappingWrongWorkspace",
			mutate: func(b syncer.Bundle) syncer.Bundle {
				headSrc := b.Threads[0].SourceID
				b.ThreadSources = append([]syncer.ThreadSourceRow(nil), fullV4.ThreadSources...)
				for i := range b.ThreadSources {
					if b.ThreadSources[i].SourceID == headSrc {
						b.ThreadSources[i].Workspace = wsB
					}
				}
				return b
			},
		},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			dst, _, recv, _ := makePeer(t, "v4-bad-dst")
			bad := tc.mutate(fullV4)
			if _, err := recv.ApplyBundle(ctx, bad); !errors.Is(err, syncer.ErrIncompleteBundle) {
				t.Fatalf("expected ErrIncompleteBundle for %s, got %v", tc.name, err)
			}
			for _, tbl := range []string{"pm_sources", "pm_projections", "pm_hg_artifacts", "sm_threads", "sm_thread_sources"} {
				var cnt int
				if err := dst.DB().QueryRow(ctx, "SELECT COUNT(*) FROM "+tbl+" WHERE scope=$1", dst.Scope()).Scan(&cnt); err != nil {
					t.Fatalf("count %s: %v", tbl, err)
				}
				if cnt != 0 {
					t.Fatalf("%s leaked %d rows into %s", tc.name, cnt, tbl)
				}
			}
		})
	}

	// 3. Legitimate single-source <=v3 bundle (no ThreadSources) and legitimate v4 multi-version
	//    workspace-reassigned bundle (old session retains wsA while active session uses wsB) remain accepted.
	t.Run("SingleSourceLegacyAndMultiVersionWorkspaceReassignmentRemainValid", func(t *testing.T) {
		_, _, legSender, ingestLeg := makePeer(t, "leg-single-sender")
		ingestLeg(linesA[:5], t0)
		legBun, err := legSender.ExportBundle(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if legBun.Version >= syncer.BundleVersionIncrementalSources || len(legBun.ThreadSources) != 0 {
			t.Fatalf("expected legacy <=v3 single-source bundle, got v%d ts=%d", legBun.Version, len(legBun.ThreadSources))
		}
		legDst, _, legRecv, _ := makePeer(t, "leg-single-dst")
		if _, err := legRecv.ApplyBundle(ctx, legBun); err != nil {
			t.Fatalf("ApplyBundle legacy single-source v%d: %v", legBun.Version, err)
		}
		res, err := legDst.SearchM0Paged(ctx, store.M0SearchRequest{Query: "sync_marker_0002", Workspace: wsA, Limit: 10})
		if err != nil || len(res.Hits) != 1 {
			t.Fatalf("legacy single-source workspace search expected 1 hit, got %d err=%v", len(res.Hits), err)
		}

		// Reassign sender from wsA -> wsB: old session retains wsA in ThreadSources while active session uses wsB.
		linesB := buildSyncPiLines("pi-prefix-map", wsB, 5)
		linesB[2] = strings.ReplaceAll(linesB[2], "sync_marker_0002", "wsb_marker_0002")
		ingestSender(linesB, t0.Add(2*time.Minute))
		reassignedV4, err := sender.ExportBundle(ctx)
		if err != nil {
			t.Fatal(err)
		}
		mvDst, _, mvRecv, _ := makePeer(t, "mv-ws-dst")
		if _, err := mvRecv.ApplyBundle(ctx, reassignedV4); err != nil {
			t.Fatalf("ApplyBundle valid multi-version reassigned v4: %v", err)
		}
		leak, err := mvDst.SearchM0Paged(ctx, store.M0SearchRequest{Query: "sync_marker_0002", Workspace: wsB, Limit: 10})
		if err != nil || len(leak.Hits) != 0 {
			t.Fatalf("old wsA content leaked into wsB: hits=%d err=%v", len(leak.Hits), err)
		}
		okB, err := mvDst.SearchM0Paged(ctx, store.M0SearchRequest{Query: "wsb_marker_0002", Workspace: wsB, Limit: 10})
		if err != nil || len(okB.Hits) != 1 {
			t.Fatalf("active wsB content missing: hits=%d err=%v", len(okB.Hits), err)
		}
	})
}
