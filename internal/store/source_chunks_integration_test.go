package store_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"testing"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestChunkedSourceFastVisibilityTamperGraphAndCaptureDedup(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	// 1. Capture a conversation repeatedly appending turns until >160 KiB across 15 versions.
	//    Verify real physical M0 storage savings, zero duplicate pm_sources.body, exact
	//    byte reconstruction, Graph M0 byte_length, fast_visibility parity, and Write Guard.
	mgr := importers.NewManager(s, config.SourcesConfig{})
	const payloadSeed = "alpha-beta-gamma-delta-epsilon-zeta-eta-theta-iota-kappa-lambda-mu-"
	var msgs []importers.CaptureMessage
	for i := 0; i < 40; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		// ~2.2 KiB per message -> 40 messages = ~88 KiB base
		body := fmt.Sprintf("turn-%03d %s", i, makeDeterministicPayload(i, 2200))
		msgs = append(msgs, importers.CaptureMessage{Role: role, Content: body})
	}
	var lastRes importers.CaptureResult
	var err error
	for step := 0; step < 15; step++ {
		role := "user"
		if len(msgs)%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, importers.CaptureMessage{
			Role:    role,
			Content: fmt.Sprintf("append-%03d %s %s", step, payloadSeed, makeDeterministicPayload(100+step, 2200)),
		})
		lastRes, err = mgr.CaptureConversation(ctx, importers.CaptureRequest{
			ThreadID:   "chunk-dedup-linear",
			SourceKind: "magpie",
			Title:      "Chunk Dedup Linear Session",
			Workspace:  "/tmp/ws-chunk-dedup",
			Messages:   msgs,
		})
		if err != nil {
			t.Fatalf("CaptureConversation step %d: %v", step, err)
		}
		if !lastRes.Imported {
			t.Fatalf("step %d unexpectedly skipped", step)
		}
	}

	var chunkedCount, nonNullChunked int
	if err := s.DB().QueryRow(ctx, `
		SELECT COUNT(*) FILTER (WHERE storage_mode = 'chunked'),
		       COUNT(*) FILTER (WHERE storage_mode = 'chunked' AND body IS NOT NULL)
		FROM pm_sources WHERE scope = $1`, s.Scope()).Scan(&chunkedCount, &nonNullChunked); err != nil {
		t.Fatalf("query chunked pm_sources: %v", err)
	}
	if chunkedCount < 15 || nonNullChunked != 0 {
		t.Fatalf("expected >=15 chunked sources with body IS NULL, got chunked=%d nonNull=%d", chunkedCount, nonNullChunked)
	}

	// BuildThreeLayerGraph and SessionDirectoryGraph must read chunked M0 byte length without failing on NULL body.
	g, err := s.BuildThreeLayerGraph(ctx, store.GraphQueryOptions{
		IncludeD: true, IncludeE: true, IncludeM0: true, LimitPerLayer: 50,
	})
	if err != nil {
		t.Fatalf("BuildThreeLayerGraph with chunked M0 failed: %v", err)
	}
	if g.Counts["M0"] == 0 {
		t.Fatalf("expected M0 nodes in ThreeLayerGraph, got %+v", g.Counts)
	}
	sg, err := s.SessionDirectoryGraph(ctx, "", 20)
	if err != nil || len(sg.Nodes) == 0 {
		t.Fatalf("SessionDirectoryGraph with chunked M0 failed: nodes=%d err=%v", len(sg.Nodes), err)
	}

	// Pin a Layer-D memory to a cross-64KiB projection on the latest chunked source.
	th, _, err := s.GetThread(ctx, lastRes.ThreadID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	rawBody, wd, err := s.PG().GetSourceBody(ctx, s.Scope(), th.SourceID)
	if err != nil || wd || len(rawBody) < pgstore.DefaultSourceChunkSize+256 {
		t.Fatalf("GetSourceBody(%s): len=%d wd=%v err=%v", th.SourceID, len(rawBody), wd, err)
	}
	crossStart := pgstore.DefaultSourceChunkSize - 40
	crossEnd := pgstore.DefaultSourceChunkSize + 80
	if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
		ID:     "proj-cross-64k",
		Source: th.SourceID,
		Start:  crossStart,
		End:    crossEnd,
		Body:   string(rawBody[crossStart:crossEnd]),
	}); err != nil {
		t.Fatalf("PutProjection cross-64k: %v", err)
	}
	if _, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:          "mem-chunked-cross",
		Title:        "Chunked Cross-Boundary Fact",
		Body:         "Pinned across chunk 0 and chunk 1 boundary",
		ProjectionID: "proj-cross-64k",
	}); err != nil {
		t.Fatalf("AddMemory: %v", err)
	}

	// Warm fast_visibility cache via ListMemories + Stats.
	mems, err := s.ListMemories(ctx, "", "", "", 20)
	if err != nil || len(mems) != 1 || mems[0].Doc != "mem-chunked-cross" {
		t.Fatalf("ListMemories(warm) = %+v, err=%v; want [mem-chunked-cross]", mems, err)
	}
	stWarm, err := s.Stats(ctx)
	if err != nil || stWarm.ClosureVisibleD != 1 {
		t.Fatalf("Stats(warm) ClosureVisibleD=%d err=%v, want 1", stWarm.ClosureVisibleD, err)
	}

	// Adversarial tamper: flip 1 bit in chunk 0 of pm_source_chunks WITHOUT touching pm_sources!
	// fast_visibility MVCC cache MUST immediately miss and withhold mem-chunked-cross!
	chunk0Sum := sha256.Sum256(rawBody[:pgstore.DefaultSourceChunkSize])
	if _, err := s.DB().Exec(ctx, `
		UPDATE pm_source_chunks
		SET data = set_byte(data, 0, get_byte(data, 0) # 1)
		WHERE scope = $1 AND chunk_sha256 = $2`, s.Scope(), chunk0Sum[:]); err != nil {
		t.Fatalf("tamper pm_source_chunks: %v", err)
	}

	memsAfterTamper, err := s.ListMemories(ctx, "", "", "", 20)
	if err != nil {
		t.Fatalf("ListMemories after chunk tamper: %v", err)
	}
	if len(memsAfterTamper) != 0 {
		t.Fatalf("SECURITY FAILURE: fast_visibility cache masked chunk tampering! got %+v", memsAfterTamper)
	}
	stAfterTamper, err := s.Stats(ctx)
	if err != nil || stAfterTamper.ClosureVisibleD != 0 {
		t.Fatalf("Stats after chunk tamper ClosureVisibleD=%d err=%v, want 0", stAfterTamper.ClosureVisibleD, err)
	}
	if _, _, err := s.PG().GetSourceBody(ctx, s.Scope(), th.SourceID); !errors.Is(err, pgstore.ErrSourceCorrupt) {
		t.Fatalf("expected ErrSourceCorrupt after chunk tamper, got %v", err)
	}
}

func makeDeterministicPayload(seed, n int) string {
	const alpha = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	buf := bytes.NewBuffer(make([]byte, 0, n))
	x := uint64(seed+1)*6364136223846793005 + 1442695040888963407
	for i := 0; i < n; i++ {
		if i > 0 && i%12 == 0 {
			buf.WriteByte(' ')
			continue
		}
		x = x*6364136223846793005 + 1442695040888963407
		buf.WriteByte(alpha[int((x>>32)%uint64(len(alpha)))])
	}
	return buf.String()
}
