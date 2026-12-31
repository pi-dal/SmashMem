package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/api"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestThreadsLightweightSummaryModePreservesDefaultAndDetail(t *testing.T) {
	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srvPG.Stop)

	ctx := context.Background()
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)

	s := store.New(pool, "threads-summary-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	// Seed 30 synthetic threads with ~50 KiB metadata each (~1.5 MB total metadata).
	hugeBlob := strings.Repeat("metadata-payload-segment-0123456789abcdef-", 1200)
	baseTime := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	kinds := []string{"pi", "codex", "claude"}
	for i := 0; i < 30; i++ {
		kind := kinds[i%len(kinds)]
		sid := fmt.Sprintf("src-sum-%02d", i)
		sessID := fmt.Sprintf("sess-sum-%02d", i)
		tid := fmt.Sprintf("%s:th-sum-%02d", kind, i)
		raw := []byte(fmt.Sprintf("thread %02d verbatim content\n", i))
		if err := s.PG().PutSource(ctx, s.Scope(), sid, raw); err != nil {
			t.Fatal(err)
		}
		if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
			ID: fmt.Sprintf("proj-sum-%02d", i), Source: sid, Start: 0, End: len(raw), Body: string(raw),
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.PG().PutArtifact(ctx, s.Scope(), sessID, pgstore.HGArtifact{
			ID: "a-1", Kind: pgstore.HGMessage, Step: 1, Body: string(raw), ProjectionID: fmt.Sprintf("proj-sum-%02d", i),
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertThread(ctx, store.Thread{
			ThreadID:      tid,
			SourceKind:    kind,
			SourceID:      sid,
			SessionID:     sessID,
			Title:         fmt.Sprintf("Session %02d Optimization", i),
			Workspace:     fmt.Sprintf("/workspace/proj-%02d", i%3),
			TurnCount:     10 + i,
			ArtifactCount: 1,
			Favorite:      i%5 == 0,
			StartedAt:     baseTime.Add(time.Duration(i) * time.Minute),
			UpdatedAt:     baseTime.Add(time.Duration(i) * time.Minute),
			Metadata: map[string]any{
				"summary":    fmt.Sprintf("Concise summary for session %02d", i),
				"agent_name": fmt.Sprintf("worker-%02d", i),
				"raw_blob":   hugeBlob,
			},
		}); err != nil {
			t.Fatalf("UpsertThread %d: %v", i, err)
		}
	}

	cfg := config.Default()
	cfg.Scope = s.Scope()
	imp := importers.NewManager(s, cfg.Sources)
	lm := llm.New(s, cfg.LLM)
	httpSrv := api.New(cfg, s, imp, lm, "16.test")
	ts := httptest.NewServer(httpSrv.Handler())
	t.Cleanup(ts.Close)

	fetchRaw := func(path string) ([]byte, time.Duration) {
		t0 := time.Now()
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if resp.StatusCode != 200 {
			t.Fatalf("GET %s status=%d body=%s", path, resp.StatusCode, string(body))
		}
		return body, time.Since(t0)
	}

	type listResp struct {
		Threads []store.Thread `json:"threads"`
		Total   int            `json:"total"`
		Offset  int            `json:"offset"`
	}

	// 1. Default API (backward compatibility): MUST keep full metadata including raw_blob.
	fullBytes, fullDur := fetchRaw("/api/v1/threads?limit=30")
	var fullOut listResp
	if err := json.Unmarshal(fullBytes, &fullOut); err != nil {
		t.Fatal(err)
	}
	if len(fullOut.Threads) != 30 || fullOut.Total != 30 {
		t.Fatalf("default list len=%d total=%d, want 30/30", len(fullOut.Threads), fullOut.Total)
	}
	if gotBlob, _ := fullOut.Threads[0].Metadata["raw_blob"].(string); len(gotBlob) != len(hugeBlob) {
		t.Fatalf("default API dropped metadata.raw_blob: got len=%d want %d", len(gotBlob), len(hugeBlob))
	}

	// 2. Summary mode (?summary=1 and ?view=summary): MUST omit large metadata, keep summary/agent_name/favorite, shrink payload >95%!
	sumBytes, sumDur := fetchRaw("/api/v1/threads?summary=1&limit=30")
	var sumOut listResp
	if err := json.Unmarshal(sumBytes, &sumOut); err != nil {
		t.Fatal(err)
	}
	if len(sumOut.Threads) != 30 || sumOut.Total != 30 {
		t.Fatalf("summary list len=%d total=%d, want 30/30", len(sumOut.Threads), sumOut.Total)
	}
	reduction := 1.0 - float64(len(sumBytes))/float64(len(fullBytes))
	t.Logf("30-thread list payload A/B: default=%d B (%v) -> summary=%d B (%v), reduction=%.2f%%",
		len(fullBytes), fullDur, len(sumBytes), sumDur, reduction*100)
	if reduction < 0.95 {
		t.Fatalf("expected >=95%% payload reduction in summary mode, got %.2f%% (full=%d B, summary=%d B)",
			reduction*100, len(fullBytes), len(sumBytes))
	}
	for i, th := range sumOut.Threads {
		if len(th.Metadata) != 0 {
			t.Fatalf("summary mode thread[%d] %s unexpectedly carried metadata keys: %v", i, th.ThreadID, th.Metadata)
		}
		if !strings.HasPrefix(th.Summary, "Concise summary for session ") {
			t.Fatalf("summary mode thread[%d] %s missing Summary, got %q", i, th.ThreadID, th.Summary)
		}
		if !strings.HasPrefix(th.AgentName, "worker-") {
			t.Fatalf("summary mode thread[%d] %s missing AgentName, got %q", i, th.ThreadID, th.AgentName)
		}
		if th.Favorite != fullOut.Threads[i].Favorite || th.ThreadID != fullOut.Threads[i].ThreadID || th.Title != fullOut.Threads[i].Title {
			t.Fatalf("summary mode thread[%d] drifted from default: got=%+v want_id=%s fav=%v",
				i, th, fullOut.Threads[i].ThreadID, fullOut.Threads[i].Favorite)
		}
	}

	// Alias ?view=summary must behave identically.
	viewSumBytes, _ := fetchRaw("/api/v1/threads?view=summary&limit=30")
	if len(viewSumBytes) != len(sumBytes) {
		t.Fatalf("?view=summary size %d != ?summary=1 size %d", len(viewSumBytes), len(sumBytes))
	}

	// 3. Search, source filter, pagination, and favorite filter in summary mode.
	filtBytes, _ := fetchRaw("/api/v1/threads?summary=1&source=codex&q=Optimization&limit=4&offset=2")
	var filtOut listResp
	if err := json.Unmarshal(filtBytes, &filtOut); err != nil {
		t.Fatal(err)
	}
	if filtOut.Total != 10 || len(filtOut.Threads) != 4 || filtOut.Offset != 2 {
		t.Fatalf("filtered summary pagination got len=%d total=%d offset=%d, want 4/10/2", len(filtOut.Threads), filtOut.Total, filtOut.Offset)
	}
	favBytes, _ := fetchRaw("/api/v1/threads?summary=1&favorite=1&limit=30")
	var favOut listResp
	if err := json.Unmarshal(favBytes, &favOut); err != nil {
		t.Fatal(err)
	}
	if favOut.Total != 6 || len(favOut.Threads) != 6 {
		t.Fatalf("favorite=1 summary filter got len=%d total=%d, want 6/6", len(favOut.Threads), favOut.Total)
	}
	for _, th := range favOut.Threads {
		if !th.Favorite {
			t.Fatalf("favorite=1 returned non-favorite thread %s", th.ThreadID)
		}
	}

	// 4. Detail endpoint MUST still return complete metadata including raw_blob and artifacts.
	detBytes, _ := fetchRaw("/api/v1/threads/" + sumOut.Threads[0].ThreadID)
	var det struct {
		Thread    store.Thread         `json:"thread"`
		Artifacts []pgstore.HGArtifact `json:"artifacts"`
	}
	if err := json.Unmarshal(detBytes, &det); err != nil {
		t.Fatal(err)
	}
	if gotBlob, _ := det.Thread.Metadata["raw_blob"].(string); len(gotBlob) != len(hugeBlob) {
		t.Fatalf("detail endpoint lost full metadata.raw_blob: got len=%d want %d", len(gotBlob), len(hugeBlob))
	}
	if len(det.Artifacts) != 1 {
		t.Fatalf("detail endpoint artifacts len=%d, want 1", len(det.Artifacts))
	}
}
