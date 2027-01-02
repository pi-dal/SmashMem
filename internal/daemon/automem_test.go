package daemon_test

import (
	"context"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/daemon"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestRunAutoMemoryPassDistillsLinksAndCommitsAutomatically(t *testing.T) {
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

	s := store.New(pool, "automem-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	// Seed a settled Pi session + an existing related policy memory so offline/hybrid
	// auto-distill and auto-link both commit directly into Layer D without manual approval.
	line1 := "[user step=1] Update lease_ttl_seconds policy for cluster_sync_worker.\n"
	line2 := "[assistant step=2] Decision: increase lease_ttl_seconds=120 for cluster_sync_worker to replace the previous short lease and avoid premature failover.\n"
	raw := []byte(line1 + line2)
	if err := s.PG().PutSource(ctx, s.Scope(), "src-auto-1", raw); err != nil {
		t.Fatal(err)
	}
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-auto-1", Source: "src-auto-1", Start: 0, End: len(line1), Body: line1})
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-auto-2", Source: "src-auto-1", Start: len(line1), End: len(raw), Body: line2})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-auto-1", pgstore.HGArtifact{ID: "a1", Kind: pgstore.HGMessage, Step: 1, Body: "Update lease_ttl_seconds policy for cluster_sync_worker.", ProjectionID: "p-auto-1"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-auto-1", pgstore.HGArtifact{ID: "a2", Kind: pgstore.HGMessage, Step: 2, Body: "Decision: increase lease_ttl_seconds=120 for cluster_sync_worker to replace the previous short lease and avoid premature failover.", ProjectionID: "p-auto-2"})
	_ = s.UpsertThread(ctx, store.Thread{
		ThreadID: "pi:auto-1", SourceKind: "pi", SourceID: "src-auto-1", SessionID: "sess-auto-1",
		Title: "Update lease_ttl_seconds policy", Workspace: "/Users/dev/SmashMem",
		TurnCount: 2, ArtifactCount: 2, UpdatedAt: time.Now().Add(-5 * time.Minute),
	})

	if _, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:      "mem-old-lease",
		Title:    "Old lease_ttl_seconds policy",
		Body:     "Original cluster_sync_worker policy set lease_ttl_seconds=30.",
		UnitType: "decision",
	}); err != nil {
		t.Fatal(err)
	}

	// Also seed a legacy pending strong link proposal to verify RunAutoMemoryPass drains backlog to 0.
	if _, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:       "mem-legacy-target",
		Title:     "Legacy target policy",
		Body:      "Cluster sync baseline.",
		UnitType:  "fact",
		Workspace: "/Users/dev/SmashMem",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddProposal(ctx, store.Proposal{
		ProposalID: "prop-legacy-pending",
		Kind:       "link",
		Title:      "mem-old-lease --supplements--> mem-legacy-target",
		Body:       "legacy pending inferred qualifier",
		LinkSrc:    "mem-old-lease",
		LinkKind:   pgstore.Supplements,
		LinkDst:    "mem-legacy-target",
	}); err != nil {
		t.Fatal(err)
	}

	llmSvc := llm.New(s, config.LLMConfig{}) // deterministic offline path in tests
	rep, err := daemon.RunAutoMemoryPass(ctx, s, llmSvc, 5, 10, 30*time.Second)
	if err != nil {
		t.Fatalf("RunAutoMemoryPass: %v", err)
	}
	if rep.DistilledThreads != 1 || rep.CommittedMemories < 1 {
		t.Fatalf("expected 1 auto-distilled thread & >=1 auto-committed memory, got %+v", rep)
	}
	if rep.PendingStrongLinks != 0 {
		t.Fatalf("expected 0 pending strong links under policy 1a direct related commit, got %+v", rep)
	}
	if rep.CommittedLinks < 2 {
		t.Fatalf("expected >=2 auto-committed related links (drained backlog + newly inferred), got %+v", rep)
	}
	if !rep.RefreshedBrief {
		t.Fatal("expected working memory brief to refresh after auto-commit")
	}

	st, err := s.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.PendingProposals != 0 {
		t.Errorf("expected 0 pending proposals after RunAutoMemoryPass, got %d", st.PendingProposals)
	}
	if st.MemoriesD < 3 || st.LinksD < 2 {
		t.Errorf("expected >=3 D memories and >=2 committed related D links, got memories=%d links=%d", st.MemoriesD, st.LinksD)
	}

	// Second pass must be idempotent (zero duplicate work).
	rep2, err := daemon.RunAutoMemoryPass(ctx, s, llmSvc, 5, 10, 30*time.Second)
	if err != nil {
		t.Fatalf("second RunAutoMemoryPass: %v", err)
	}
	if rep2.DistilledThreads != 0 || rep2.CommittedMemories != 0 || rep2.CommittedLinks != 0 {
		t.Fatalf("expected idempotent second pass, got %+v", rep2)
	}
}

func TestAutoMemoryPassShortCircuitsOnBudgetExceeded(t *testing.T) {
	t.Setenv("SMASHMEM_MAGPIE_BIN", "/nonexistent-magpie-bin")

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

	s := store.New(pool, "automem-budget")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	for i, tid := range []string{"pi:b-1", "pi:b-2", "pi:b-3"} {
		srcID := "src-b-" + tid
		sessID := "sess-b-" + tid
		p1 := "p1-" + tid
		p2 := "p2-" + tid
		l1 := "[user step=1] Configure checkpoint_timeout on db.\n"
		l2 := "[assistant step=2] Decision: set checkpoint_timeout=15min on postgres production nodes.\n"
		raw := []byte(l1 + l2)
		if err := s.PG().PutSource(ctx, s.Scope(), srcID, raw); err != nil {
			t.Fatal(err)
		}
		_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: p1, Source: srcID, Start: 0, End: len(l1), Body: l1})
		_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: p2, Source: srcID, Start: len(l1), End: len(raw), Body: l2})
		_ = s.PG().PutArtifact(ctx, s.Scope(), sessID, pgstore.HGArtifact{ID: "a1", Kind: pgstore.HGMessage, Step: 1, Body: l1, ProjectionID: p1})
		_ = s.PG().PutArtifact(ctx, s.Scope(), sessID, pgstore.HGArtifact{ID: "a2", Kind: pgstore.HGMessage, Step: 2, Body: l2, ProjectionID: p2})
		if err := s.UpsertThread(ctx, store.Thread{
			ThreadID: tid, SourceKind: "pi", SourceID: srcID, SessionID: sessID,
			Title: "Checkpoint timeout", Workspace: "/repo/pg",
			TurnCount: 2, ArtifactCount: 2,
			UpdatedAt: time.Now().Add(-time.Duration(10-i) * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Pre-record 600 tokens used today with a 500-token daily cap so thread 1 immediately hits Pre-Flight budget pause.
	if err := s.RecordLLMUsage(ctx, store.LLMUsageEntry{
		TaskKind:     "distill",
		Provider:     "openai",
		Model:        "gpt-4o-mini",
		Status:       "ok",
		InputTokens:  400,
		OutputTokens: 200,
	}); err != nil {
		t.Fatal(err)
	}

	llmSvc := llm.New(s, config.LLMConfig{
		Enabled:  true,
		Provider: "openai",
		BaseURL:  "http://127.0.0.1:9/v1", // unreachable — Pre-Flight must stop before touching network
		APIKey:   "sk-test",
		Model:    "gpt-4o-mini",
		Limits: config.LLMLimitsConfig{
			Enabled:   true,
			Window:    "day",
			MaxTokens: 500,
		},
	})

	rep, err := daemon.RunAutoMemoryPass(ctx, s, llmSvc, 5, 5, 30*time.Second)
	if err != nil {
		t.Fatalf("RunAutoMemoryPass: %v", err)
	}
	if !rep.BudgetPaused || rep.PauseReason == "" {
		t.Fatalf("expected BudgetPaused=true with PauseReason, got %+v", rep)
	}
	if rep.DistilledThreads != 0 || rep.CommittedMemories != 0 {
		t.Fatalf("expected 0 distilled/committed under budget pause, got %+v", rep)
	}

	// Only the first thread should have been checked and marked 'skipped' (short-circuit spared threads 2 and 3),
	// and ZERO threads may be marked 'done'.
	var skippedCnt, doneCnt int
	_ = s.DB().QueryRow(ctx, `SELECT COUNT(*) FROM sm_jobs WHERE scope=$1 AND kind='llm_distill' AND status='skipped'`, s.Scope()).Scan(&skippedCnt)
	_ = s.DB().QueryRow(ctx, `SELECT COUNT(*) FROM sm_jobs WHERE scope=$1 AND kind='llm_distill' AND status='done'`, s.Scope()).Scan(&doneCnt)
	if skippedCnt != 1 || doneCnt != 0 {
		t.Fatalf("expected 1 skipped and 0 done sm_jobs after short-circuit, got skipped=%d done=%d", skippedCnt, doneCnt)
	}
}
