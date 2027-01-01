package llm_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestDistillAndCommitDirectlyAdmitsMemoriesWithZeroPendingProposals(t *testing.T) {
	ctx := context.Background()
	s := openLLMTestStore(t, "distill-direct-commit")

	l1 := "[user step=1] Fix connection pool starvation in sync_worker.\n"
	l2 := "[assistant step=2] Root cause & decision: cap sync_worker max_idle_conns=8 so idle workers release pgx slots deterministically.\n"
	raw := []byte(l1 + l2)
	if err := s.PG().PutSource(ctx, s.Scope(), "src-dc-1", raw); err != nil {
		t.Fatal(err)
	}
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-dc-1", Source: "src-dc-1", Start: 0, End: len(l1), Body: l1})
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-dc-2", Source: "src-dc-1", Start: len(l1), End: len(raw), Body: l2})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-dc-1", pgstore.HGArtifact{ID: "a1", Kind: pgstore.HGMessage, Step: 1, Body: "Fix connection pool starvation in sync_worker.", ProjectionID: "p-dc-1"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-dc-1", pgstore.HGArtifact{ID: "a2", Kind: pgstore.HGMessage, Step: 2, Body: "Root cause & decision: cap sync_worker max_idle_conns=8 so idle workers release pgx slots deterministically.", ProjectionID: "p-dc-2"})
	if err := s.UpsertThread(ctx, store.Thread{
		ThreadID: "pi:dc-1", SourceKind: "pi", SourceID: "src-dc-1", SessionID: "sess-dc-1",
		Title: "Fix connection pool starvation", Workspace: "/Users/dev/RepoA",
		TurnCount: 2, ArtifactCount: 2, UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	svc := llm.New(s, config.LLMConfig{Enabled: false})
	props, mems, err := svc.DistillAndCommit(ctx, "pi:dc-1")
	if err != nil {
		t.Fatalf("DistillAndCommit: %v", err)
	}
	if len(mems) == 0 || len(props) != len(mems) {
		t.Fatalf("expected >=1 committed memory matching resolved proposals, got props=%+v mems=%+v", props, mems)
	}
	for i, p := range props {
		if p.Status != "approved" || p.ResultDoc != mems[i].Doc {
			t.Fatalf("proposal[%d] not auto-approved with ResultDoc=%s: %+v", i, mems[i].Doc, p)
		}
	}
	got, err := s.GetMemory(ctx, mems[0].Doc, 0, "e1")
	if err != nil || !got.Visible || got.Status != "active" {
		t.Fatalf("committed memory not active/visible in Layer D: mem=%+v err=%v", got, err)
	}
	st, err := s.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.PendingProposals != 0 {
		t.Fatalf("expected 0 pending proposals after DistillAndCommit, got %d", st.PendingProposals)
	}
}

func TestSuggestAndCommitLinksDowngradesInferredStrongEdgesToRelatedAndPreservesGraphProvenance(t *testing.T) {
	ctx := context.Background()
	s := openLLMTestStore(t, "links-direct-commit-1a")

	mOld, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:       "mem-lease-old",
		Title:     "Initial lease_ttl_seconds policy",
		Body:      "Configure cluster_sync_worker with lease_ttl_seconds=30.",
		UnitType:  "decision",
		Workspace: "/Users/dev/RepoA",
	})
	if err != nil {
		t.Fatal(err)
	}
	mNew, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:       "mem-lease-new",
		Title:     "Updated lease_ttl_seconds policy",
		Body:      "Instead of lease_ttl_seconds=30, set cluster_sync_worker lease_ttl_seconds=120 to prevent premature failover.",
		UnitType:  "decision",
		Workspace: "/Users/dev/RepoA",
	})
	if err != nil {
		t.Fatal(err)
	}

	svc := llm.New(s, config.LLMConfig{Enabled: false})
	props, updated, err := svc.SuggestAndCommitLinks(ctx, mNew.Doc)
	if err != nil {
		t.Fatalf("SuggestAndCommitLinks: %v", err)
	}
	if len(props) != 1 || updated == nil {
		t.Fatalf("expected 1 committed link proposal and updated memory, got props=%+v updated=%+v", props, updated)
	}
	if props[0].Status != "approved" || props[0].LinkKind != pgstore.Related || props[0].ResultDoc != mNew.Doc {
		t.Fatalf("expected approved related link proposal under policy 1a, got %+v", props[0])
	}
	if len(updated.Links) != 1 || updated.Links[0].Dst.Doc != mOld.Doc || updated.Links[0].Kind != pgstore.Related {
		t.Fatalf("expected Layer-D link downgraded to related toward %s, got %+v", mOld.Doc, updated.Links)
	}

	// Formal ReadDelivery on mOld must NOT pull mNew into mOld's closure (zero closure pollution).
	delOld, err := s.ReadDelivery(ctx, []string{mOld.ID})
	if err != nil {
		t.Fatalf("ReadDelivery(mOld): %v", err)
	}
	for _, n := range delOld.Closure.Nodes {
		if n.Anchor.Doc == mNew.Doc {
			t.Fatalf("inferred link polluted formal ReadDelivery closure of %s with %s", mOld.Doc, mNew.Doc)
		}
	}

	// BuildThreeLayerGraph must mark the related edge as Origin="inferred" with its semantic rationale preserved.
	g, err := s.BuildThreeLayerGraph(ctx, store.GraphQueryOptions{IncludeD: true, LimitPerLayer: 20})
	if err != nil {
		t.Fatalf("BuildThreeLayerGraph: %v", err)
	}
	foundEdge := false
	for _, e := range g.Edges {
		if e.Source == "D:"+mNew.Doc && e.Target == "D:"+mOld.Doc {
			foundEdge = true
			if e.Kind != pgstore.Related || e.PropagatesClosure {
				t.Fatalf("expected non-closure-propagating related graph edge, got %+v", e)
			}
			if e.Origin != "inferred" || strings.TrimSpace(e.Reason) == "" {
				t.Fatalf("expected Origin=inferred with preserved semantic reason, got %+v", e)
			}
		}
	}
	if !foundEdge {
		t.Fatalf("expected D:%s -> D:%s edge in ThreeLayerGraph, got %+v", mNew.Doc, mOld.Doc, g.Edges)
	}

	// Re-running via Hybrid LLM proposing `supplements` on the already-linked pair must be idempotent (0 duplicates).
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		drafts, _ := json.Marshal([]map[string]any{{
			"dst_doc": mOld.Doc,
			"kind":    "supplements",
			"reason":  "Adds cluster_sync_worker failover boundary.",
		}})
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": string(drafts)}}},
		})
	}))
	t.Cleanup(ts.Close)

	hybridSvc := llm.New(s, config.LLMConfig{
		Enabled:  true,
		Provider: "magpie",
		BaseURL:  ts.URL,
		Model:    "auto/gpt-5.4-mini",
	})
	dupProps, _, err := hybridSvc.SuggestAndCommitLinks(ctx, mNew.Doc)
	if err != nil {
		t.Fatalf("second SuggestAndCommitLinks: %v", err)
	}
	if len(dupProps) != 0 {
		t.Fatalf("expected 0 duplicate proposals when related link already exists, got %+v", dupProps)
	}

	st, err := s.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.PendingProposals != 0 {
		t.Fatalf("expected 0 pending proposals, got %d", st.PendingProposals)
	}
}

func TestDrainPendingProposalsMigratesSameWorkspaceBacklogToRelatedAndRejectsCrossWorkspace(t *testing.T) {
	ctx := context.Background()
	s := openLLMTestStore(t, "drain-pending-1a")

	mSrc, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-drain-src", Title: "Source policy", Body: "Use batch_limit=64 in sync_worker.",
		UnitType: "decision", Workspace: "/Users/dev/RepoA",
	})
	if err != nil {
		t.Fatal(err)
	}
	mSameWS, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-drain-same", Title: "Same-workspace target", Body: "Baseline sync_worker batch_limit=16.",
		UnitType: "decision", Workspace: "/Users/dev/RepoA",
	})
	if err != nil {
		t.Fatal(err)
	}
	mOtherWS, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-drain-other", Title: "Other-workspace target", Body: "Unrelated repo sync_worker note.",
		UnitType: "fact", Workspace: "/Users/dev/RepoB",
	})
	if err != nil {
		t.Fatal(err)
	}
	mAuthDst, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-drain-auth", Title: "Authored prerequisite", Body: "WAL enabled.",
		UnitType: "decision", Workspace: "/Users/dev/RepoA",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Explicit authored strong link must remain `requires` and not get duplicated.
	if _, err := s.LinkMemories(ctx, mSrc.Doc, pgstore.Requires, mAuthDst.Doc); err != nil {
		t.Fatal(err)
	}

	// Seed 4 legacy pending proposals (simulating the 402-item backlog):
	if _, err := s.AddProposal(ctx, store.Proposal{
		ProposalID: "prop-mem-1", Kind: "memory", Title: "Backlog distilled memory",
		Body: "Drain pending memory directly into Layer D.", UnitType: "insight",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddProposal(ctx, store.Proposal{
		ProposalID: "prop-link-same", Kind: "link",
		Title: mSrc.Doc + " --supplements--> " + mSameWS.Doc, Body: "same-ws inferred boundary qualifier",
		LinkSrc: mSrc.Doc, LinkKind: pgstore.Supplements, LinkDst: mSameWS.Doc,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddProposal(ctx, store.Proposal{
		ProposalID: "prop-link-cross", Kind: "link",
		Title: mSrc.Doc + " --requires--> " + mOtherWS.Doc, Body: "cross-ws hallucinated prerequisite",
		LinkSrc: mSrc.Doc, LinkKind: pgstore.Requires, LinkDst: mOtherWS.Doc,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddProposal(ctx, store.Proposal{
		ProposalID: "prop-link-dup", Kind: "link",
		Title: mSrc.Doc + " --supplements--> " + mAuthDst.Doc, Body: "redundant with authored requires",
		LinkSrc: mSrc.Doc, LinkKind: pgstore.Supplements, LinkDst: mAuthDst.Doc,
	}); err != nil {
		t.Fatal(err)
	}

	svc := llm.New(s, config.LLMConfig{Enabled: false})
	rep, err := svc.DrainPendingProposals(ctx)
	if err != nil {
		t.Fatalf("DrainPendingProposals: %v", err)
	}
	if rep.CommittedMemories != 1 || rep.CommittedLinks != 1 || rep.Rejected != 2 {
		t.Fatalf("unexpected DrainReport: %+v", rep)
	}

	st, err := s.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.PendingProposals != 0 {
		t.Fatalf("expected 0 pending proposals after drain, got %d", st.PendingProposals)
	}

	gotSrc, err := s.GetMemory(ctx, mSrc.Doc, 0, "e1")
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]string{}
	for _, l := range gotSrc.Links {
		kinds[l.Dst.Doc] = l.Kind
	}
	if len(gotSrc.Links) != 2 || kinds[mAuthDst.Doc] != pgstore.Requires || kinds[mSameWS.Doc] != pgstore.Related {
		t.Fatalf("expected authored requires + drained same-ws related link only, got %+v", gotSrc.Links)
	}
	if _, exists := kinds[mOtherWS.Doc]; exists {
		t.Fatalf("cross-workspace pending proposal should have been rejected, found link: %+v", gotSrc.Links)
	}
}
