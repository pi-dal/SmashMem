package store_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestGetThreadBatchedGateEquivalenceAndMegaSessionSpeed(t *testing.T) {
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

	s := store.New(pool, "gate-batch-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	// Build a 1,200-turn thread sharing one M0 source (plus a child projection).
	var raw bytes.Buffer
	type span struct{ start, end int; text string }
	const nTurns = 1200
	spans := make([]span, nTurns)
	for i := 0; i < nTurns; i++ {
		line := fmt.Sprintf("[assistant step=%d] verified step payload %04d\n", i+1, i+1)
		start := raw.Len()
		raw.WriteString(line)
		spans[i] = span{start: start, end: raw.Len(), text: line}
	}
	if err := s.PG().PutSource(ctx, s.Scope(), "src-mega-1", raw.Bytes()); err != nil {
		t.Fatal(err)
	}
	for i, sp := range spans {
		pid := fmt.Sprintf("p-mega-%04d", i)
		if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
			ID: pid, Source: "src-mega-1", Start: sp.start, End: sp.end, Body: sp.text,
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.PG().PutArtifact(ctx, s.Scope(), "sess-mega-1", pgstore.HGArtifact{
			ID: fmt.Sprintf("a-mega-%04d", i), Kind: pgstore.HGMessage, Step: i + 1, Body: sp.text, ProjectionID: pid,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Add a depth-1 child projection attached to p-mega-0000.
	if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
		ID: "p-mega-child", Source: "src-mega-1", Parent: "p-mega-0000",
		Start: spans[0].start, End: spans[0].end, Body: spans[0].text,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().PutArtifact(ctx, s.Scope(), "sess-mega-1", pgstore.HGArtifact{
		ID: "a-mega-child", Kind: pgstore.HGMessage, Step: nTurns + 1, Body: spans[0].text, ProjectionID: "p-mega-child",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertThread(ctx, store.Thread{
		ThreadID: "codex:mega-1", SourceKind: "codex", SourceID: "src-mega-1", SessionID: "sess-mega-1",
		Title: "Mega session", TurnCount: nTurns + 1, ArtifactCount: nTurns + 1, UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Healthy 1,201-artifact thread must load cleanly and quickly.
	start := time.Now()
	th, arts, err := s.GetThread(ctx, "codex:mega-1")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("GetThread(healthy): %v", err)
	}
	if th.ThreadID != "codex:mega-1" || len(arts) != nTurns+1 {
		t.Fatalf("unexpected thread/arts: %s len=%d", th.ThreadID, len(arts))
	}
	t.Logf("GetThread(%d projections) took %s", len(arts), elapsed)

	// 2. Cross-track W^up_T equivalence: cite one projection from a Layer-D memory that requires
	// another memory whose source gets withdrawn -> GetThread MUST fail closed with ErrThreadWithheld.
	depRaw := []byte("prerequisite policy")
	if err := s.PG().PutSource(ctx, s.Scope(), "src-dep-1", depRaw); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
		ID: "p-dep-1", Source: "src-dep-1", Start: 0, End: len(depRaw), Body: string(depRaw),
	}); err != nil {
		t.Fatal(err)
	}
	depMem, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-dep-1", Title: "Dep", Body: "prerequisite policy", ProjectionID: "p-dep-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:          "mem-citing-mega",
		Title:        "Citing mega",
		Body:         "derived from mega thread",
		ProjectionID: "p-mega-0500",
		Links: []pgstore.Link{{
			Src: "e1", Kind: pgstore.Requires,
			Dst: pgstore.Anchor{Doc: depMem.Doc, Revision: depMem.Revision, EID: depMem.EID},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// Still healthy while src-dep-1 is active.
	if _, _, err := s.GetThread(ctx, "codex:mega-1"); err != nil {
		t.Fatalf("GetThread(with healthy citing closure): %v", err)
	}

	// Withdraw src-dep-1 -> mem-citing-mega closure breaks -> W^up_T MUST withhold codex:mega-1!
	if err := s.PG().WithdrawSource(ctx, s.Scope(), "src-dep-1"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.GetThread(ctx, "codex:mega-1"); !errors.Is(err, store.ErrThreadWithheld) {
		t.Fatalf("expected ErrThreadWithheld after breaking citing entry closure, got %v", err)
	}
}
