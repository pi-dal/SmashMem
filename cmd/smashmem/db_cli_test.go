package main

import (
	"context"
	"fmt"
	"testing"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestDBMaintenanceCommandsLifecycle(t *testing.T) {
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

	s := store.New(pool, "db-cli-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	// Seed a legacy 60-turn session directly into pm_hg_vis.
	s.PG().SetCompactVisDisabled(true)
	for i := 1; i <= 60; i++ {
		if err := s.PG().PutArtifact(ctx, s.Scope(), "sess-cli", pgstore.HGArtifact{
			ID: fmt.Sprintf("a-%02d", i), Kind: pgstore.HGMessage, Step: i, Body: fmt.Sprintf("msg %d", i),
		}); err != nil {
			t.Fatal(err)
		}
		var vis []string
		for k := 1; k < i; k++ {
			vis = append(vis, fmt.Sprintf("a-%02d", k))
		}
		if err := s.PG().AppendHyperedge(ctx, s.Scope(), "sess-cli", pgstore.Hyperedge{
			ID: fmt.Sprintf("he-%02d", i), Step: i, Vis: vis, Out: []string{fmt.Sprintf("a-%02d", i)},
		}); err != nil {
			t.Fatal(err)
		}
	}
	s.PG().SetCompactVisDisabled(false)

	// 1. Guardrails: --prune / --swap without --apply must fail; rehydrate without --apply must fail;
	// --swap (whole-DB table rewrite) must reject partial filters (--scope, --session, --max-sessions),
	// and --drop-backup / --vacuum-full must require their parent action flags.
	for _, badArgs := range [][]string{
		{"--prune"},
		{"--swap"},
		{"--apply", "--swap", "--scope", s.Scope()},
		{"--apply", "--swap", "--session", "sess-cli"},
		{"--apply", "--swap", "--max-sessions", "1"},
		{"--apply", "--swap", "--scope", s.Scope(), "--drop-backup"},
		{"--apply", "--drop-backup"},
		{"--apply", "--vacuum-full"},
		{"--apply", "--prune", "--swap"},
	} {
		if _, err := executeDBCommand(ctx, s, "compact-vis", badArgs); err == nil {
			t.Fatalf("expected compact-vis %v to be rejected", badArgs)
		}
	}
	if _, err := executeDBCommand(ctx, s, "rehydrate-vis", nil); err == nil {
		t.Fatal("expected rehydrate-vis without --apply to fail")
	}

	// 2. Default compact-vis is read-only dry-run.
	outDry, err := executeDBCommand(ctx, s, "compact-vis", []string{"--scope", s.Scope()})
	if err != nil {
		t.Fatalf("compact-vis dry-run: %v", err)
	}
	dryRep := outDry.(pgstore.CompactVisReport)
	if !dryRep.DryRun || !dryRep.VerifiedEquivalent || dryRep.OldVisRows != 1770 || dryRep.ReductionPct < 95.0 {
		t.Fatalf("unexpected dry-run report: %+v", dryRep)
	}

	// 3. Apply whole-DB backfill + swap (keeping backup, no scope/session/max-sessions filters), then restore backup!
	outSwap, err := executeDBCommand(ctx, s, "compact-vis", []string{"--apply", "--swap"})
	if err != nil {
		t.Fatalf("compact-vis --apply --swap: %v", err)
	}
	swapMap := outSwap.(map[string]any)
	swapRep := swapMap["swap"].(pgstore.SwapVisTableReport)
	if !swapRep.Verified || swapRep.BackupTable != "pm_hg_vis_legacy_backup" || swapRep.KeptExplicitRows != 1 {
		t.Fatalf("unexpected swap report: %+v", swapRep)
	}

	if _, err := executeDBCommand(ctx, s, "restore-vis-backup", []string{"--apply"}); err != nil {
		t.Fatalf("restore-vis-backup: %v", err)
	}

	// 4. Apply prune + vacuum-full, then rollback via rehydrate-vis --apply.
	outPrune, err := executeDBCommand(ctx, s, "compact-vis", []string{"--apply", "--prune", "--vacuum-full", "--scope", s.Scope()})
	if err != nil {
		t.Fatalf("compact-vis --apply --prune --vacuum-full: %v", err)
	}
	pruneRep := outPrune.(pgstore.CompactVisReport)
	if !pruneRep.VerifiedEquivalent || pruneRep.PrunedVisRows != 1769 {
		t.Fatalf("unexpected prune report: %+v", pruneRep)
	}

	outReh, err := executeDBCommand(ctx, s, "rehydrate-vis", []string{"--apply", "--scope", s.Scope()})
	if err != nil {
		t.Fatalf("rehydrate-vis --apply: %v", err)
	}
	rehRep := outReh.(pgstore.RehydrateVisReport)
	if !rehRep.VerifiedEquivalent || rehRep.RowsInserted != 1769 {
		t.Fatalf("unexpected rehydrate report: %+v", rehRep)
	}

	// 5. M0 source chunk compaction & rollback CLI guardrails + lifecycle.
	s.PG().SetChunkedSourcesDisabled(true)
	base := make([]byte, 140*1024)
	for i := range base {
		base[i] = byte('a' + (i*17+i/131)%26)
	}
	if err := s.PG().PutSource(ctx, s.Scope(), "src-cli-v1", base); err != nil {
		t.Fatal(err)
	}
	v2 := append(append([]byte(nil), base...), []byte("tail-append-v2")...)
	if err := s.PG().PutSource(ctx, s.Scope(), "src-cli-v2", v2); err != nil {
		t.Fatal(err)
	}
	s.PG().SetChunkedSourcesDisabled(false)

	for _, badArgs := range [][]string{
		{"--prune-orphans"},
		{"--vacuum-full"},
		{"--apply", "--vacuum-full", "--scope", s.Scope()},
		{"--apply", "--vacuum-full", "--source", "src-cli-v1"},
		{"--apply", "--vacuum-full", "--max-sources", "1"},
	} {
		if _, err := executeDBCommand(ctx, s, "compact-sources", badArgs); err == nil {
			t.Fatalf("expected compact-sources %v to be rejected", badArgs)
		}
	}
	if _, err := executeDBCommand(ctx, s, "rehydrate-sources", []string{"--prune-orphans"}); err == nil {
		t.Fatal("expected rehydrate-sources --prune-orphans without --apply to fail")
	}

	srcDryOut, err := executeDBCommand(ctx, s, "compact-sources", []string{"--scope", s.Scope()})
	if err != nil {
		t.Fatalf("compact-sources dry-run: %v", err)
	}
	srcDry := srcDryOut.(pgstore.CompactSourcesReport)
	if !srcDry.DryRun || srcDry.CandidateSources != 2 || srcDry.CompactedSources != 0 || srcDry.SavedLogicalBytes <= 0 {
		t.Fatalf("unexpected compact-sources dry-run report: %+v", srcDry)
	}

	srcApplyOut, err := executeDBCommand(ctx, s, "compact-sources", []string{"--apply", "--vacuum-full"})
	if err != nil {
		t.Fatalf("compact-sources --apply --vacuum-full: %v", err)
	}
	srcApply := srcApplyOut.(pgstore.CompactSourcesReport)
	if srcApply.CompactedSources != 2 || !srcApply.VacuumedFull || !srcApply.VerifiedExact {
		t.Fatalf("unexpected compact-sources apply report: %+v", srcApply)
	}

	srcRehOut, err := executeDBCommand(ctx, s, "rehydrate-sources", []string{"--apply", "--scope", s.Scope(), "--prune-orphans"})
	if err != nil {
		t.Fatalf("rehydrate-sources --apply: %v", err)
	}
	srcReh := srcRehOut.(pgstore.RehydrateSourcesReport)
	if srcReh.RehydratedSources != 2 || !srcReh.VerifiedExact || srcReh.OrphansPruned == 0 {
		t.Fatalf("unexpected rehydrate-sources report: %+v", srcReh)
	}

	// 8. compact-content / rehydrate-content CLI safety guards, dry-run, apply, and rollback!
	s.PG().SetContentReuseDisabled(true)
	if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
		ID: "p-cli-inline-1", Source: "src-cli-v1", Start: 0, End: 64, Body: "shared inline projection content",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
		ID: "p-cli-inline-2", Source: "src-cli-v2", Start: 0, End: 64, Body: "shared inline projection content",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().PutArtifact(ctx, s.Scope(), "sess-cli-inline", pgstore.HGArtifact{
		ID: "a-cli-1", Kind: pgstore.HGMessage, Step: 1, Body: "shared inline artifact content", ProjectionID: "p-cli-inline-1",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().PutArtifact(ctx, s.Scope(), "sess-cli-inline", pgstore.HGArtifact{
		ID: "a-cli-2", Kind: pgstore.HGMessage, Step: 2, Body: "shared inline artifact content", ProjectionID: "p-cli-inline-2",
	}); err != nil {
		t.Fatal(err)
	}
	s.PG().SetContentReuseDisabled(false)

	for _, badArgs := range [][]string{
		{"--prune-orphans"},
		{"--vacuum-full"},
		{"--apply", "--vacuum-full", "--scope", s.Scope()},
		{"--apply", "--vacuum-full", "--max-rows", "10"},
	} {
		if _, err := executeDBCommand(ctx, s, "compact-content", badArgs); err == nil {
			t.Fatalf("expected compact-content %v to be rejected", badArgs)
		}
	}
	if _, err := executeDBCommand(ctx, s, "rehydrate-content", []string{"--prune-orphans"}); err == nil {
		t.Fatal("expected rehydrate-content --prune-orphans without --apply to fail")
	}

	cDryOut, err := executeDBCommand(ctx, s, "compact-content", []string{"--scope", s.Scope()})
	if err != nil {
		t.Fatalf("compact-content dry-run: %v", err)
	}
	cDry := cDryOut.(pgstore.CompactContentReport)
	if !cDry.DryRun || cDry.CandidateProjections < 2 || cDry.CandidateArtifacts < 2 || cDry.CompactedProjections != 0 {
		t.Fatalf("unexpected compact-content dry-run report: %+v", cDry)
	}

	cApplyOut, err := executeDBCommand(ctx, s, "compact-content", []string{"--apply", "--vacuum-full"})
	if err != nil {
		t.Fatalf("compact-content --apply --vacuum-full: %v", err)
	}
	cApply := cApplyOut.(pgstore.CompactContentReport)
	if cApply.CompactedProjections < 2 || cApply.CompactedArtifacts < 2 || !cApply.VacuumedFull || !cApply.VerifiedExact {
		t.Fatalf("unexpected compact-content apply report: %+v", cApply)
	}

	cRehOut, err := executeDBCommand(ctx, s, "rehydrate-content", []string{"--apply", "--scope", s.Scope(), "--prune-orphans"})
	if err != nil {
		t.Fatalf("rehydrate-content --apply: %v", err)
	}
	cReh := cRehOut.(pgstore.RehydrateContentReport)
	if cReh.RehydratedProjections < 2 || cReh.RehydratedArtifacts < 2 || !cReh.VerifiedExact {
		t.Fatalf("unexpected rehydrate-content report: %+v", cReh)
	}
}
