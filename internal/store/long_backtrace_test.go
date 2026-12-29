package store_test

import (
	"context"
	"fmt"
	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/pi-dal/smashmem/internal/store"
	"testing"
)

func TestDiaryBacktraceAcrossLongConversation(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	const n = 270
	if err := s.PG().PutSource(ctx, s.Scope(), "history", []byte("input output")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []pgstore.Projection{{ID: "in", Source: "history", Start: 0, End: 5, Body: "input"}, {ID: "out", Source: "history", Start: 6, End: 12, Body: "output"}} {
		if err := s.PG().PutProjection(ctx, s.Scope(), p); err != nil {
			t.Fatal(err)
		}
	}
	var vis []string
	for i := 1; i <= n+1; i++ {
		id := fmt.Sprintf("turn-%d", i)
		a := pgstore.HGArtifact{ID: id, Kind: pgstore.HGMessage, Step: i, Body: "input", ProjectionID: "in"}
		if i == n+1 {
			a.Body = "output"
			a.ProjectionID = "out"
		} else {
			vis = append(vis, id)
		}
		if err := s.PG().PutArtifact(ctx, s.Scope(), "long", a); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), "long", pgstore.Hyperedge{ID: "edge", Step: n + 1, Vis: vis, Out: []string{"turn-271"}}); err != nil {
		t.Fatal(err)
	}
	m, err := s.AddMemory(ctx, store.AddMemoryInput{Title: "Verification", Body: "Verification result", UnitType: "fact", ProjectionID: "out"})
	if err != nil {
		t.Fatal(err)
	}
	result, err := s.RunAnalyzer(ctx, "backtrace", store.AnalysisRequest{NodeID: "D:" + m.Doc})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.HighlightNodes) < n {
		t.Fatalf("got %d highlights", len(result.HighlightNodes))
	}
}
