package store_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestExecutionVisibilityAndSearch(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"alpha", "zulu"} {
		body := id + "-sensitive"
		check(s.PG().PutSource(ctx, s.Scope(), id, []byte(body)))
		check(s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-" + id, Source: id, Start: 0, End: len(body), Body: body}))
		check(s.PG().PutArtifact(ctx, s.Scope(), id, pgstore.HGArtifact{ID: "step1", Kind: pgstore.HGMessage, Step: 1, Body: body, ProjectionID: "p-" + id}))
		check(s.UpsertThread(ctx, store.Thread{ThreadID: id, SourceKind: "pi", SourceID: id, SessionID: id, Title: body}))
	}
	graph := func(q string, limit int) store.ThreeLayerGraph {
		opt := store.DefaultGraphOptions()
		opt.LimitPerLayer = limit
		opt.Query = q
		g, err := s.BuildThreeLayerGraph(ctx, opt)
		check(err)
		return g
	}
	if g := graph("", 10); g.Counts["E"] != 2 {
		t.Errorf("same step ID in distinct sessions merged: %v", g.Counts)
	}
	if g := graph("alpha-sensitive", 1); g.Counts["E"] != 1 || g.Counts["M0"] != 1 {
		t.Errorf("query must filter before limit: %v", g.Counts)
	}
	first, err := s.AddMemory(ctx, store.AddMemoryInput{Doc: "first", Body: "first", ProjectionID: "p-alpha"})
	check(err)
	dep, err := s.AddMemory(ctx, store.AddMemoryInput{Doc: "dep", Body: "dependency", ProjectionID: "p-zulu"})
	check(err)
	_, err = s.LinkMemories(ctx, first.Doc, pgstore.Requires, dep.Doc)
	check(err)
	_, err = s.AddMemory(ctx, store.AddMemoryInput{Doc: "other", Body: "new unrelated memory"})
	check(err)
	for _, focus := range []string{"M0:alpha", "E:alpha/step1"} {
		opt := store.DefaultGraphOptions()
		opt.Focus, opt.LimitPerLayer = focus, 1
		g, err := s.BuildThreeLayerGraph(ctx, opt)
		check(err)
		if !slices.ContainsFunc(g.Nodes, func(n store.GraphNode) bool { return n.ID == "D:first" }) {
			t.Errorf("%s lost citing memory at limit 1", focus)
		}
	}
	impact, err := s.RunAnalyzer(ctx, "blast_radius", store.AnalysisRequest{NodeID: "E:alpha/step1"})
	check(err)
	if !slices.Contains(impact.HighlightNodes, "D:first") || slices.Contains(impact.HighlightNodes, "D:dep") {
		t.Errorf("unexpected execution impact: %v", impact.HighlightNodes)
	}
	check(s.PG().WithdrawSource(ctx, s.Scope(), "zulu"))
	if _, arts, err := s.GetThread(ctx, "zulu"); err == nil || len(arts) > 0 {
		t.Error("withdrawn thread returned")
	}
	threads, total, err := s.ThreadPage(ctx, "", "zulu-sensitive", 10, 0)
	check(err)
	if total != 0 || len(threads) != 0 {
		t.Error("withdrawn title remains searchable")
	}
	if _, arts, err := s.GetThread(ctx, "alpha"); err == nil && len(arts) > 0 {
		t.Error("dependent artifact bypassed entry gate")
	}
	g := graph("", 10)
	for _, n := range g.Nodes {
		raw, _ := json.Marshal(n)
		if strings.Contains(string(raw), "zulu-sensitive") || n.Layer == "E" && strings.Contains(string(raw), "alpha-sensitive") {
			t.Errorf("graph leaked protected %s payload", n.Layer)
		}
	}
	if g := graph("alpha-sensitive", 10); g.Counts["E"] != 0 {
		t.Error("blocked artifact still searchable")
	}
}

// Reproduces Bug #2 (withdrawn source leaks body & body-derived title in GetMemory/ListMemories/Graph),
// Bug #4b (LinkMemories resurrects withdrawn memory),
// Bug #7 (proposal double-approve / reject-after-approve),
// Bug #9 (SearchFTS + label filter limit=1 returns 0),
// Bug #10 (custom edge propagates_closure=true rejected).
func TestCorrectnessBugs2_4b_7_9_10(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	// --- Bug #2: Withdrawn source must NOT leak body or body-derived title ---
	secret := "TOP_SECRET_CANARY_TOKEN_9942"
	_ = s.PG().PutSource(ctx, s.Scope(), "src-secret", []byte(secret))
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
		ID: "proj-secret", Source: "src-secret", Start: 0, End: len(secret), Body: secret,
	})
	mSec, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-secret", Body: secret, UnitType: "fact", Labels: []string{"sec"}, ProjectionID: "proj-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PG().WithdrawSource(ctx, s.Scope(), "src-secret"); err != nil {
		t.Fatal(err)
	}

	// Normal ListMemories (no query) must exclude withdrawn memories
	listed, err := s.ListMemories(ctx, "", "", "", 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range listed {
		if m.Doc == mSec.Doc || strings.Contains(m.Body, secret) || strings.Contains(m.Title, secret) {
			t.Fatalf("Bug #2: ListMemories leaked withdrawn memory: %+v", m)
		}
	}
	// GetMemory must redact body and body-derived title while keeping visible=false + reason
	got, err := s.GetMemory(ctx, mSec.Doc, 0, "e1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Visible || got.WithheldWhy == "" {
		t.Fatalf("expected visible=false with withheld reason, got %+v", got)
	}
	if strings.Contains(got.Body, secret) || strings.Contains(got.Title, secret) {
		t.Fatalf("Bug #2: GetMemory leaked withdrawn secret in body=%q title=%q", got.Body, got.Title)
	}
	// Graph must not leak withdrawn label either
	g, err := s.BuildThreeLayerGraph(ctx, store.DefaultGraphOptions())
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range g.Nodes {
		if strings.Contains(n.Label, secret) {
			t.Fatalf("Bug #2: ThreeLayerGraph leaked withdrawn secret in node label: %+v", n)
		}
	}

	// --- Bug #4b: Withdrawn D memory must refuse ordinary LinkMemories ---
	mA, err := s.AddMemory(ctx, store.AddMemoryInput{Doc: "mem-a", Title: "Alpha", Body: "shared keyword alpha", Labels: []string{"tag-a"}})
	if err != nil {
		t.Fatal(err)
	}
	mB, err := s.AddMemory(ctx, store.AddMemoryInput{Doc: "mem-b", Title: "Beta", Body: "shared keyword beta", Labels: []string{"tag-b"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.WithdrawMemory(ctx, mA.Doc); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LinkMemories(ctx, mA.Doc, pgstore.Requires, mB.Doc); err == nil {
		t.Fatalf("Bug #4b: LinkMemories succeeded on withdrawn memory %s and resurrected it", mA.Doc)
	}

	// --- Bug #9: SearchFTS + label filter with limit=1 must paginate past non-matching first hit ---
	if _, err := s.AddMemory(ctx, store.AddMemoryInput{Doc: "mem-kw-1", Title: "KW1", Body: "unique_zebra_query first", Labels: []string{"lbl-one"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddMemory(ctx, store.AddMemoryInput{Doc: "mem-kw-2", Title: "KW2", Body: "unique_zebra_query second", Labels: []string{"lbl-two"}}); err != nil {
		t.Fatal(err)
	}
	for _, target := range []struct{ lbl, doc string }{{"lbl-one", "mem-kw-1"}, {"lbl-two", "mem-kw-2"}} {
		hits, err := s.ListMemories(ctx, "unique_zebra_query", "", target.lbl, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 1 || hits[0].Doc != target.doc {
			t.Fatalf("Bug #9: SearchFTS+label(%s) limit=1 expected %s, got %+v", target.lbl, target.doc, hits)
		}
	}

	// --- Bug #7: Proposal cannot be approved twice or rejected after approval ---
	prop, err := s.AddProposal(ctx, store.Proposal{
		Kind: "memory", Title: "Single approval proposal", Body: "Must produce at most one memory", UnitType: "insight",
	})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	approvedCount := 0
	var mu sync.Mutex
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, mem, err := s.ResolveProposal(ctx, prop.ProposalID, true)
			if err == nil && mem != nil {
				mu.Lock()
				approvedCount++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if approvedCount != 1 {
		t.Fatalf("Bug #7: expected exactly 1 successful concurrent approval, got %d", approvedCount)
	}
	if _, _, err := s.ResolveProposal(ctx, prop.ProposalID, false); err == nil {
		t.Fatalf("Bug #7: rejecting an already-approved proposal must fail with conflict")
	}

	// --- Bug #10: Custom edge type with propagates_closure=true must be rejected ---
	if _, err := s.UpsertEdgeType(ctx, store.EdgeTypeDef{
		Name: "custom_must_follow", Description: "custom", PropagatesClosure: true, Directed: true,
	}); err == nil {
		t.Fatalf("Bug #10: expected custom edge type with propagates_closure=true to be rejected")
	}
}
