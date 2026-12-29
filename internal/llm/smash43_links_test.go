package llm_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/buildsense-ai/pledge-mem/core/guard"
	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestSuggestLinksRejectsSharedPiLabelsAndPreservesManualApprovalGuardAndBacktrace(t *testing.T) {
	ctx := context.Background()
	s := openLLMTestStore(t, "links-semantic")

	// Seed separate M0 sources + Layer-E hypergraph so D -> E -> M0 backtrace and transitive withdrawal can be verified end-to-end.
	rawPrereq := []byte("[assistant step=1] inventory-db must have wal_archiving=active before snapshot operations\n")
	if err := s.PG().PutSource(ctx, s.Scope(), "src-wal-prereq", rawPrereq); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
		ID: "proj-wal-prereq", Source: "src-wal-prereq", Start: 0, End: len(rawPrereq), Body: string(rawPrereq),
	}); err != nil {
		t.Fatal(err)
	}

	rawOps1 := []byte("[user step=1] Update restore_snapshot timeout policy on inventory-db\n")
	rawOps2 := []byte("[tool_call step=2] restore_snapshot {\"cluster\":\"inventory-db\",\"timeout\":\"120s\"}\n")
	rawOps := append(append([]byte{}, rawOps1...), rawOps2...)
	if err := s.PG().PutSource(ctx, s.Scope(), "src-ops-session", rawOps); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
		ID: "proj-ops-1", Source: "src-ops-session", Start: 0, End: len(rawOps1), Body: string(rawOps1),
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
		ID: "proj-ops-2", Source: "src-ops-session", Start: len(rawOps1), End: len(rawOps), Body: string(rawOps2),
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().PutArtifact(ctx, s.Scope(), "sess-ops-1", pgstore.HGArtifact{
		ID: "art-ops-1", Kind: pgstore.HGMessage, Step: 1, Body: "Update restore_snapshot timeout policy on inventory-db", ProjectionID: "proj-ops-1",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().PutArtifact(ctx, s.Scope(), "sess-ops-1", pgstore.HGArtifact{
		ID: "art-ops-2", Kind: pgstore.HGToolCall, Step: 2, Body: `restore_snapshot {"cluster":"inventory-db","timeout":"120s"}`, ProjectionID: "proj-ops-2",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), "sess-ops-1", pgstore.Hyperedge{
		ID: "he-ops-1", Step: 1, Out: []string{"art-ops-1"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), "sess-ops-1", pgstore.Hyperedge{
		ID: "he-ops-2", Step: 2, Vis: []string{"art-ops-1"}, Out: []string{"art-ops-2"},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Unrelated memory sharing "pi" and "session-distill" tags.
	mUnrelated, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:      "mem-unrelated-ui",
		Title:    "Tailwind CSS dark class toggle",
		Body:     "Configure darkMode class strategy in vite.config.ts for static docs.",
		UnitType: "fact",
		Labels:   []string{"pi", "session-distill", "frontend"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 2. Prerequisite invariant memory.
	mPrereq, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:          "mem-wal-prereq",
		Title:        "WAL archiving active invariant on inventory-db",
		Body:         "inventory-db requires wal_archiving=active and replica lag <= 20ms before running snapshot operations.",
		UnitType:     "decision",
		Labels:       []string{"pi", "session-distill"},
		ProjectionID: "proj-wal-prereq",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 3. Earlier superseded/corrected timeout memory on the same entity/tool slot.
	mOldTimeout, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:          "mem-old-timeout",
		Title:        "Snapshot restore timeout on inventory-db",
		Body:         "Use restore_snapshot timeout=10s on inventory-db.",
		UnitType:     "procedure",
		Labels:       []string{"pi"},
		ProjectionID: "proj-ops-1",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 4. Newer policy explicitly correcting timeout=10s -> 120s and requiring wal_archiving=active.
	mNewPolicy, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:          "mem-new-restore",
		Title:        "Restore snapshot timeout override on inventory-db",
		Body:         "Instead of timeout=10s, set restore_snapshot timeout=120s on inventory-db; requires wal_archiving=active prerequisite first.",
		UnitType:     "procedure",
		Labels:       []string{"pi", "session-distill"},
		ProjectionID: "proj-ops-2",
	})
	if err != nil {
		t.Fatal(err)
	}

	svc := llm.New(s, config.LLMConfig{Enabled: false})

	// Shared "pi" / "session-distill" labels alone MUST NOT generate any edge!
	noiseLinks, err := svc.SuggestLinks(ctx, mUnrelated.Doc)
	if err != nil {
		t.Fatalf("SuggestLinks(unrelated): %v", err)
	}
	if len(noiseLinks) != 0 {
		t.Fatalf("shared 'pi' label generated spurious link proposals: %+v", noiseLinks)
	}

	// Semantic & evolutionary evidence on mNewPolicy MUST propose typed pending links (corrects + requires), NEVER to mUnrelated.
	props, err := svc.SuggestLinks(ctx, mNewPolicy.Doc)
	if err != nil {
		t.Fatalf("SuggestLinks(mNewPolicy): %v", err)
	}
	if len(props) == 0 {
		t.Fatalf("expected semantic/evolutionary link proposals for %s, got 0", mNewPolicy.Doc)
	}

	gotKindsByDst := map[string]string{}
	for _, p := range props {
		if p.Status != "pending" || p.Kind != "link" {
			t.Fatalf("expected pending link proposal, got %+v", p)
		}
		if p.LinkDst == mUnrelated.Doc || strings.Contains(strings.ToLower(p.Body), "shared label") {
			t.Fatalf("unexpected shared-label or unrelated link proposal: %+v", p)
		}
		gotKindsByDst[p.LinkDst] = p.LinkKind
	}
	if gotKindsByDst[mOldTimeout.Doc] != pgstore.Corrects {
		t.Fatalf("expected corrects proposal toward %s, got map=%v (props=%+v)", mOldTimeout.Doc, gotKindsByDst, props)
	}
	if gotKindsByDst[mPrereq.Doc] != pgstore.Requires {
		t.Fatalf("expected requires proposal toward %s, got map=%v (props=%+v)", mPrereq.Doc, gotKindsByDst, props)
	}

	// Duplicate call before resolution must not duplicate pending link proposals.
	dupProps, err := svc.SuggestLinks(ctx, mNewPolicy.Doc)
	if err != nil {
		t.Fatalf("SuggestLinks second call: %v", err)
	}
	if len(dupProps) != 0 {
		t.Fatalf("expected 0 duplicate pending link proposals, got %+v", dupProps)
	}

	// Manual approval boundary: Layer-D memory must have 0 committed links until ResolveProposal(approve=true).
	beforeApprove, err := s.GetMemory(ctx, mNewPolicy.Doc, 0, "e1")
	if err != nil {
		t.Fatal(err)
	}
	if len(beforeApprove.Links) != 0 {
		t.Fatalf("links committed before manual approval: %+v", beforeApprove.Links)
	}

	for _, p := range props {
		if _, _, err := s.ResolveProposal(ctx, p.ProposalID, true); err != nil {
			t.Fatalf("ResolveProposal(%s): %v", p.ProposalID, err)
		}
	}

	// Verify end-to-end D -> E -> M0 backtrace across the approved link closure!
	bt, err := s.RunAnalyzer(ctx, "backtrace", store.AnalysisRequest{NodeID: "D:" + mNewPolicy.Doc})
	if err != nil {
		t.Fatalf("backtrace analyzer: %v", err)
	}
	for _, wantNode := range []string{
		"D:" + mNewPolicy.Doc,
		"D:" + mPrereq.Doc,
		"M0:src-ops-session",
		"M0:src-wal-prereq",
		store.ExecutionNodeID("sess-ops-1", "art-ops-1"),
	} {
		if !slices.Contains(bt.HighlightNodes, wantNode) {
			t.Fatalf("D->E->M0 backtrace missing %q; highlighted=%v", wantNode, bt.HighlightNodes)
		}
	}

	// Withdraw mPrereq's backing M0 source -> visibility fails closed on mNewPolicy closure AND write guard blocks restore_snapshot inventory-db!
	if err := s.PG().WithdrawSource(ctx, s.Scope(), "src-wal-prereq"); err != nil {
		t.Fatal(err)
	}
	del, err := s.ReadDelivery(ctx, []string{mNewPolicy.Doc})
	if err != nil {
		t.Fatal(err)
	}
	if len(del.Closure.Nodes) != 0 || len(del.Withheld) != 1 {
		t.Fatalf("expected transitive closure withhold after prerequisite withdrawal, got %+v", del)
	}

	verdict, err := s.EvaluateWriteGuard(ctx, store.GuardCheckRequest{
		Tools:     map[string]guard.Mode{"restore_snapshot": guard.Write},
		IdentArgs: []string{"cluster"},
		Calls: []guard.Call{{
			Tool: "restore_snapshot",
			Args: map[string]any{"cluster": "inventory-db"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if verdict.Allowed || len(verdict.Blocks) == 0 {
		t.Fatalf("expected write guard to block restore_snapshot inventory-db after prerequisite withdrawal, got %+v", verdict)
	}
}

func TestSuggestLinksHybridValidatesCandidatesAndRejectsUngroundedOrInvalidLinks(t *testing.T) {
	ctx := context.Background()
	s := openLLMTestStore(t, "links-hybrid")

	mBase, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:      "mem-base-pool",
		Title:    "Pgx pool max_conns baseline",
		Body:     "Configure pgxpool max_conns=16 on smashmemd embedded PostgreSQL.",
		UnitType: "decision",
	})
	if err != nil {
		t.Fatal(err)
	}
	mQual, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:      "mem-qual-pool",
		Title:    "Pgx pool read-only replica qualifier",
		Body:     "When running read-only analytical scans on smashmemd pgxpool, cap max_conns=4 unless batching.",
		UnitType: "procedure",
	})
	if err != nil {
		t.Fatal(err)
	}
	mUnrelated, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:      "mem-css-font",
		Title:    "Charter serif font stack",
		Body:     "Use Charter serif font for English printable whitepapers.",
		UnitType: "preference",
	})
	if err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		drafts, _ := json.Marshal([]map[string]any{
			{
				"dst_doc": mBase.Doc,
				"kind":    "supplements",
				"reason":  "Adds read-only analytical max_conns=4 qualifier to smashmemd pgxpool baseline.",
			},
			{
				"dst_doc": "mem-nonexistent-999",
				"kind":    "requires",
				"reason":  "Hallucinated target doc.",
			},
			{
				"dst_doc": mBase.Doc,
				"kind":    "made_up_kind",
				"reason":  "Invalid link kind.",
			},
			{
				"dst_doc": mUnrelated.Doc,
				"kind":    "related",
				"reason":  "shared label: pi",
			},
		})
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": string(drafts)}}},
		})
	}))
	t.Cleanup(ts.Close)

	svc := llm.New(s, config.LLMConfig{
		Enabled:  true,
		Provider: "magpie",
		BaseURL:  ts.URL,
		Model:    "auto/gpt-5.4-mini",
	})

	props, err := svc.SuggestLinks(ctx, mQual.Doc)
	if err != nil {
		t.Fatalf("SuggestLinks hybrid: %v", err)
	}
	if len(props) != 1 {
		t.Fatalf("expected exactly 1 validated grounded link proposal, got %d: %+v", len(props), props)
	}
	if props[0].LinkDst != mBase.Doc || props[0].LinkKind != pgstore.Supplements {
		t.Fatalf("unexpected surviving link proposal: %+v", props[0])
	}
}

func TestSuggestLinksPreventsMutualCorrectsClosureCycle(t *testing.T) {
	ctx := context.Background()
	s := openLLMTestStore(t, "links-cycle-guard")

	mB, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:      "mem-cycle-b",
		Title:    "Pool timeout policy B on ledger_db",
		Body:     "Instead of pool_timeout=30s, set pool_timeout=5s on ledger_db.",
		UnitType: "decision",
	})
	if err != nil {
		t.Fatal(err)
	}
	mA, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:      "mem-cycle-a",
		Title:    "Pool timeout policy A on ledger_db",
		Body:     "Instead of pool_timeout=5s, set pool_timeout=30s on ledger_db.",
		UnitType: "decision",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Commit mB --corrects--> mA first (so ReadDelivery(mA) now pulls incoming modifier mB!).
	if _, err := s.LinkMemories(ctx, mB.Doc, pgstore.Corrects, mA.Doc); err != nil {
		t.Fatal(err)
	}

	svc := llm.New(s, config.LLMConfig{Enabled: false})
	// Now asking SuggestLinks on mA must NOT propose mA --corrects--> mB (which would create a mutual corrects cycle!).
	props, err := svc.SuggestLinks(ctx, mA.Doc)
	if err != nil {
		t.Fatalf("SuggestLinks(mA): %v", err)
	}
	for _, p := range props {
		if p.LinkDst == mB.Doc && (p.LinkKind == pgstore.Corrects || p.LinkKind == pgstore.Supplements || p.LinkKind == pgstore.Requires) {
			t.Fatalf("wouldCreateClosureCycle failed to block mutual %s cycle %s -> %s: %+v", p.LinkKind, mA.Doc, mB.Doc, p)
		}
	}
}
