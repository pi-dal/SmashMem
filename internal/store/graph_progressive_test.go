package store_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestProgressiveThreeLayerAndReActGraphStages(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	// Seed 140 linked Layer-D memories (plus 5 withdrawn memories that must be excluded
	// pre-LIMIT so Stage 1 still returns a full 40 visible nodes).
	var prevDoc string
	for i := 0; i < 145; i++ {
		doc := fmt.Sprintf("prog-doc-%03d", i)
		in := store.AddMemoryInput{
			Doc:      doc,
			Title:    fmt.Sprintf("Progressive Memory %03d", i),
			Body:     fmt.Sprintf("Verified fact #%03d for progressive graph stage loading", i),
			UnitType: "fact",
		}
		if prevDoc != "" && i < 140 {
			in.Links = []pgstore.Link{{
				Src:  "e1",
				Kind: pgstore.Requires,
				Dst:  pgstore.Anchor{Doc: prevDoc, Revision: 1, EID: "e1"},
			}}
		}
		m, err := s.AddMemory(ctx, in)
		if err != nil {
			t.Fatalf("AddMemory %s: %v", doc, err)
		}
		if i >= 140 {
			// Withdraw the 5 newest entries so they sit at the top of ORDER BY created_at DESC.
			for _, src := range m.ProjectionSources {
				if err := s.PG().WithdrawSource(ctx, s.Scope(), src); err != nil {
					t.Fatal(err)
				}
			}
		} else {
			prevDoc = doc
		}
	}

	// Stage 1: fast bounded local graph focusing on an older node D:prog-doc-005.
	tStage1 := time.Now()
	g1, err := s.BuildThreeLayerGraph(ctx, store.GraphQueryOptions{
		IncludeD:         true,
		VisibleDiaryOnly: true,
		IncludeE:         false,
		IncludeM0:        false,
		IncludeOverlays:  []string{"__none__"},
		LimitPerLayer:    40,
		Focus:            "D:prog-doc-005",
	})
	dStage1 := time.Since(tStage1)
	if err != nil {
		t.Fatalf("Stage 1 BuildThreeLayerGraph: %v", err)
	}
	if len(g1.Nodes) != 40 {
		t.Fatalf("Stage 1 returned %d visible nodes, want 40 (withheld entries must not shrink page)", len(g1.Nodes))
	}
	if !g1.HasMore {
		t.Fatalf("Stage 1 expected HasMore=true when 140 visible nodes exist and limit=40")
	}
	foundFocus, foundNeighbor := false, false
	for _, n := range g1.Nodes {
		if n.Status != "visible" {
			t.Fatalf("Stage 1 leaked non-visible node %s (%s)", n.ID, n.Status)
		}
		if n.ID == "D:prog-doc-005" {
			foundFocus = true
		}
		if n.ID == "D:prog-doc-004" || n.ID == "D:prog-doc-006" {
			foundNeighbor = true
		}
	}
	if !foundFocus || !foundNeighbor {
		t.Fatalf("Stage 1 must prioritize focused node and linked neighbor: foundFocus=%v foundNeighbor=%v", foundFocus, foundNeighbor)
	}

	// Stage 2: full scope must return all 140 nodes, 139 links, and HasMore=false.
	tStage2 := time.Now()
	g2, err := s.BuildThreeLayerGraph(ctx, store.GraphQueryOptions{
		IncludeD:         true,
		VisibleDiaryOnly: true,
		IncludeE:         false,
		IncludeM0:        false,
		IncludeOverlays:  []string{"__none__"},
		LimitPerLayer:    10000,
		Focus:            "D:prog-doc-005",
	})
	dStage2 := time.Since(tStage2)
	if err != nil {
		t.Fatalf("Stage 2 BuildThreeLayerGraph: %v", err)
	}
	if len(g2.Nodes) != 140 || len(g2.Edges) != 139 || g2.HasMore {
		t.Fatalf("Stage 2 got nodes=%d edges=%d hasMore=%v, want 140/139/false", len(g2.Nodes), len(g2.Edges), g2.HasMore)
	}
	t.Logf("Diary graph progressive A/B (140 visible + 5 withdrawn): stage1(40)=%v stage2(140)=%v", dStage1, dStage2)

	// Seed 20 sessions to verify ReAct merged graph HasMore stage flag.
	for i := 0; i < 20; i++ {
		sid := fmt.Sprintf("src-react-prog-%02d", i)
		sessID := fmt.Sprintf("sess-react-prog-%02d", i)
		raw := []byte(fmt.Sprintf("[user] session %02d prompt\n[assistant] session %02d reply\n", i, i))
		if err := s.PG().PutSource(ctx, s.Scope(), sid, raw); err != nil {
			t.Fatal(err)
		}
		if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
			ID: fmt.Sprintf("p-rp-%02d", i), Source: sid, Start: 0, End: len(raw), Body: string(raw),
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.PG().PutArtifact(ctx, s.Scope(), sessID, pgstore.HGArtifact{
			ID: "a-1", Kind: pgstore.HGMessage, Step: 1, Body: string(raw), ProjectionID: fmt.Sprintf("p-rp-%02d", i),
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertThread(ctx, store.Thread{
			ThreadID:      fmt.Sprintf("pi:rp-%02d", i),
			SourceKind:    "pi",
			SourceID:      sid,
			SessionID:     sessID,
			Title:         fmt.Sprintf("Progressive Session %02d", i),
			Workspace:     "/ws/prog",
			TurnCount:     2,
			ArtifactCount: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	rg1, err := s.BuildMergedReActGraph(ctx, "session", 8, 12)
	if err != nil {
		t.Fatalf("Stage 1 BuildMergedReActGraph: %v", err)
	}
	if len(rg1.Sessions) != 8 || !rg1.HasMore {
		t.Fatalf("Stage 1 ReAct got sessions=%d hasMore=%v, want 8/true", len(rg1.Sessions), rg1.HasMore)
	}
	rg2, err := s.BuildMergedReActGraph(ctx, "session", 10000, 12)
	if err != nil {
		t.Fatalf("Stage 2 BuildMergedReActGraph: %v", err)
	}
	if len(rg2.Sessions) != 20 || rg2.HasMore {
		t.Fatalf("Stage 2 ReAct got sessions=%d hasMore=%v, want 20/false", len(rg2.Sessions), rg2.HasMore)
	}
}
