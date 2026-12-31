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

	llmSvc := llm.New(s, config.LLMConfig{}) // deterministic offline path in tests
	rep, err := daemon.RunAutoMemoryPass(ctx, s, llmSvc, 5, 10, 30*time.Second)
	if err != nil {
		t.Fatalf("RunAutoMemoryPass: %v", err)
	}
	if rep.DistilledThreads != 1 || rep.CommittedMemories < 1 {
		t.Fatalf("expected 1 auto-distilled thread & >=1 auto-committed memory, got %+v", rep)
	}
	if rep.PendingStrongLinks < 1 {
		t.Fatalf("expected >=1 closure-propagating link proposal held pending for human approval, got %+v", rep)
	}
	if rep.CommittedLinks != 0 {
		t.Fatalf("expected 0 auto-committed closure-propagating links, got %+v", rep)
	}
	if !rep.RefreshedBrief {
		t.Fatal("expected working memory brief to refresh after auto-commit")
	}

	st, err := s.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.PendingProposals < 1 {
		t.Errorf("expected >=1 pending closure-propagating link proposal awaiting approval, got %d", st.PendingProposals)
	}
	if st.MemoriesD < 2 || st.LinksD != 0 {
		t.Errorf("expected >=2 D memories and 0 unapproved strong D links, got memories=%d links=%d", st.MemoriesD, st.LinksD)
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
