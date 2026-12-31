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
}
