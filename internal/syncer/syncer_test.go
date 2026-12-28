package syncer_test

import (
	"context"
	"testing"

	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/store"
	"github.com/pi-dal/smashmem/internal/syncer"
)

func TestCrossDeviceFolderSyncConvergenceAndClosureIntegrity(t *testing.T) {
	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srvPG.Stop)

	ctx := context.Background()
	poolA, cleanA, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanA)
	poolB, cleanB, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanB)

	storeA := store.New(poolA, "default")
	storeB := store.New(poolB, "default")
	if err := storeA.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := storeB.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	// Seed distinct memories & working memory on Device A and Device B
	if _, err := storeA.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-from-a", Title: "MacBook Pro Decision", Body: "Sync via iCloud folder using append-only SMASH bundles", UnitType: "decision", Labels: []string{"sync"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := storeA.PutWorkingMemory(ctx, "2026-12-24", "# Device A Brief", "manual"); err != nil {
		t.Fatal(err)
	}

	if _, err := storeB.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-from-b", Title: "Mac Studio Insight", Body: "Verify closure reproof holds on synced M0 projections", UnitType: "insight", Labels: []string{"smash"},
	}); err != nil {
		t.Fatal(err)
	}

	syncDir := t.TempDir()
	syncA := syncer.New(storeA, config.SyncConfig{Enabled: true, DeviceID: "macbook-a", Mode: "folder", FolderPath: syncDir})
	syncB := syncer.New(storeB, config.SyncConfig{Enabled: true, DeviceID: "studio-b", Mode: "folder", FolderPath: syncDir})

	// Round 1: A exports, B syncs (gets A's data + writes B's bundle), A syncs (gets B's data)
	if _, err := syncA.SyncNow(ctx); err != nil {
		t.Fatalf("syncA pass 1: %v", err)
	}
	repB, err := syncB.SyncNow(ctx)
	if err != nil {
		t.Fatalf("syncB pass 1: %v", err)
	}
	if repB.PeerFiles != 1 || repB.Merged.EntriesAdded != 1 || repB.Merged.SourcesAdded != 1 {
		t.Fatalf("unexpected syncB merge: %+v", repB)
	}
	repA, err := syncA.SyncNow(ctx)
	if err != nil {
		t.Fatalf("syncA pass 2: %v", err)
	}
	if repA.PeerFiles != 1 || repA.Merged.EntriesAdded != 1 {
		t.Fatalf("unexpected syncA merge: %+v", repA)
	}

	// Both devices must now have BOTH memories and pass SMASH ReadDelivery closure Visible_T verification!
	for name, st := range map[string]*store.Store{"DeviceA": storeA, "DeviceB": storeB} {
		del, err := st.ReadDelivery(ctx, []string{"mem-from-a", "mem-from-b"})
		if err != nil {
			t.Fatalf("%s ReadDelivery failed: %v", name, err)
		}
		if len(del.Closure.Nodes) != 2 || len(del.Withheld) != 0 {
			t.Fatalf("%s expected 2 visible closure nodes, got nodes=%d withheld=%+v", name, len(del.Closure.Nodes), del.Withheld)
		}
	}

	// Re-sync must be strictly idempotent (0 newly added entries).
	repAgain, err := syncB.SyncNow(ctx)
	if err != nil {
		t.Fatalf("syncB idempotent pass: %v", err)
	}
	if repAgain.Merged.EntriesAdded != 0 {
		t.Fatalf("expected 0 duplicate entries on idempotent re-sync, got %+v", repAgain.Merged)
	}

	// Reproduces Bug #3: Round 2 where Device A adds a brand-new memory while keeping its old memory in the bundle!
	// Previously pm_documents upsert fired UPDATE on equal head_revision and triggered SQLSTATE 23001, rolling back the whole batch silently.
	if _, err := storeA.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-from-a-round2", Title: "Round 2 Decision", Body: "Must sync cleanly alongside already-synced documents", UnitType: "decision",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := syncA.SyncNow(ctx); err != nil {
		t.Fatalf("syncA round 2: %v", err)
	}
	repB2, err := syncB.SyncNow(ctx)
	if err != nil {
		t.Fatalf("Bug #3: syncB round 2 failed: %v (rep=%+v)", err, repB2)
	}
	if repB2.Merged.EntriesAdded != 1 {
		t.Fatalf("Bug #3: expected 1 newly merged memory on round 2, got %+v", repB2)
	}
	if _, err := storeB.GetMemory(ctx, "mem-from-a-round2", 0, "e1"); err != nil {
		t.Fatalf("Bug #3: Device B missing mem-from-a-round2 after round 2 sync: %v", err)
	}

	if _, err := storeA.LinkMemories(ctx, "mem-from-a-round2", "requires", "mem-from-b"); err != nil {
		t.Fatal(err)
	}
	if _, err := syncA.SyncNow(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := syncB.SyncNow(ctx); err != nil {
		t.Fatal(err)
	}
	del, err := storeB.ReadDelivery(ctx, []string{"mem-from-a-round2"})
	if err != nil || len(del.Closure.Nodes) != 2 {
		t.Fatalf("lost Diary dependency across sync: %v %v", del.Closure.Nodes, err)
	}
}
