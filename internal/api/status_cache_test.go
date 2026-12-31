package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"sync"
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

func TestStatusStatsCacheSingleflightInvalidationScopeIsolationAndHealthProbe(t *testing.T) {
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

	sA := store.New(pool, "status-scope-a")
	sB := store.New(pool, "status-scope-b")
	if err := sA.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := sB.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	// Seed synthetic data in scope-a (including projections & artifacts so cold scan is measurable)
	// and a distinct count in scope-b.
	for i := 0; i < 6; i++ {
		if _, err := sA.AddMemory(ctx, store.AddMemoryInput{
			Doc:   fmt.Sprintf("doc-a-%d", i),
			Title: fmt.Sprintf("Scope A Memory %d", i),
			Body:  fmt.Sprintf("Scope A body %d", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Seed 200 artifacts in scope-a to give Stats real scan work.
	for i := 1; i <= 200; i++ {
		if err := sA.PG().PutArtifact(ctx, sA.Scope(), "sess-stat-a", pgstore.HGArtifact{
			ID: fmt.Sprintf("a-%03d", i), Kind: pgstore.HGMessage, Step: i, Body: fmt.Sprintf("artifact %d", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		if _, err := sB.AddMemory(ctx, store.AddMemoryInput{
			Doc:   fmt.Sprintf("doc-b-%d", i),
			Title: fmt.Sprintf("Scope B Memory %d", i),
			Body:  fmt.Sprintf("Scope B body %d", i),
		}); err != nil {
			t.Fatal(err)
		}
	}

	cfg := config.Default()
	cfg.Scope = sA.Scope()
	httpSrv := api.New(cfg, sA, importers.NewManager(sA, cfg.Sources), llm.New(sA, cfg.LLM), "16.test")
	ts := httptest.NewServer(httpSrv.Handler())
	t.Cleanup(ts.Close)

	// 1. Lightweight /health probe must return 200 with db_ok=true and perform ZERO full stats scans.
	hResp, err := http.Get(ts.URL + "/health")
	if err != nil {
		t.Fatalf("GET /health: %v", err)
	}
	var healthOut struct {
		Status string `json:"status"`
		Scope  string `json:"scope"`
		DBOK   bool   `json:"db_ok"`
	}
	if err := json.NewDecoder(hResp.Body).Decode(&healthOut); err != nil {
		hResp.Body.Close()
		t.Fatal(err)
	}
	hResp.Body.Close()
	if hResp.StatusCode != 200 || healthOut.Status != "ok" || !healthOut.DBOK || healthOut.Scope != sA.Scope() {
		t.Fatalf("unexpected /health payload: code=%d %+v", hResp.StatusCode, healthOut)
	}
	if got := sA.StatsComputeCount(); got != 0 {
		t.Fatalf("/health must not trigger full stats scan, got computeCount=%d", got)
	}

	type statusOut struct {
		Status string      `json:"status"`
		Stats  store.Stats `json:"stats"`
	}
	getStatus := func(path string) (statusOut, time.Duration) {
		t0 := time.Now()
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("GET %s status=%d", path, resp.StatusCode)
		}
		var out statusOut
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out, time.Since(t0)
	}

	// 2. Cold single /status timing baseline vs 12 concurrent coalesced burst.
	coldOut, coldDur := getStatus("/status?refresh=1")
	if coldOut.Stats.MemoriesD != 6 || coldOut.Stats.ClosureVisibleD != 6 {
		t.Fatalf("cold /status unexpected stats: %+v", coldOut.Stats)
	}
	sA.InvalidateStats()
	beforeBurstComputes := sA.StatsComputeCount()

	const burst = 12
	var wg sync.WaitGroup
	results := make([]statusOut, burst)
	wg.Add(burst)
	for i := 0; i < burst; i++ {
		i := i
		go func() {
			defer wg.Done()
			results[i], _ = getStatus("/status")
		}()
	}
	wg.Wait()

	afterBurstComputes := sA.StatsComputeCount()
	if afterBurstComputes != beforeBurstComputes+1 {
		t.Fatalf("expected 12 concurrent /status calls to coalesce into 1 stats compute, got delta=%d", afterBurstComputes-beforeBurstComputes)
	}
	for i, r := range results {
		if r.Stats.Scope != sA.Scope() || r.Stats.MemoriesD != 6 || r.Stats.ClosureVisibleD != 6 || r.Stats.HGArtifactsE != 200 {
			t.Fatalf("burst[%d] unexpected stats: %+v", i, r.Stats)
		}
	}

	// 3. Hot sequential /status calls must hit cache (0 additional computes) and stay fast.
	var hotDurs []time.Duration
	for i := 0; i < 10; i++ {
		out, d := getStatus("/status")
		hotDurs = append(hotDurs, d)
		if out.Stats.ClosureVisibleD != 6 {
			t.Fatalf("hot[%d] ClosureVisibleD=%d, want 6", i, out.Stats.ClosureVisibleD)
		}
	}
	if sA.StatsComputeCount() != afterBurstComputes {
		t.Fatalf("hot /status calls unexpectedly recomputed stats: before=%d after=%d", afterBurstComputes, sA.StatsComputeCount())
	}
	sort.Slice(hotDurs, func(i, j int) bool { return hotDurs[i] < hotDurs[j] })
	t.Logf("/status A/B: cold=%v -> hot median (10 cached calls)=%v (burst delta computes=%d)", coldDur, hotDurs[len(hotDurs)/2], afterBurstComputes-beforeBurstComputes)

	// 4. Strict scope isolation: scope-b on same pool returns its own counts (2) and never leaks scope-a (6).
	stB, err := sB.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stB.Scope != sB.Scope() || stB.MemoriesD != 2 || stB.ClosureVisibleD != 2 {
		t.Fatalf("scope-b isolation failed: got %+v", stB)
	}

	// 5. Immediate invalidation on Store write (AddMemory) -> next /status immediately reflects 7.
	addedMem, err := sA.AddMemory(ctx, store.AddMemoryInput{
		Doc:   "doc-a-new",
		Title: "Fresh Memory",
		Body:  "Must invalidate cached stats immediately",
	})
	if err != nil {
		t.Fatal(err)
	}
	afterAdd, _ := getStatus("/status")
	if afterAdd.Stats.MemoriesD != 7 || afterAdd.Stats.ClosureVisibleD != 7 {
		t.Fatalf("after AddMemory stats stale: got %+v, want 7/7", afterAdd.Stats)
	}

	// 6. Immediate invalidation on out-of-band WithdrawSource (bypassing Store write methods!).
	var addedSrc string
	for _, src := range addedMem.ProjectionSources {
		addedSrc = src
		break
	}
	if err := sA.PG().WithdrawSource(ctx, sA.Scope(), addedSrc); err != nil {
		t.Fatal(err)
	}
	afterWithdraw, _ := getStatus("/status")
	if afterWithdraw.Stats.ClosureVisibleD != 6 {
		t.Fatalf("SECURITY FAILURE: cached /status showed stale ClosureVisibleD=%d after WithdrawSource, want 6",
			afterWithdraw.Stats.ClosureVisibleD)
	}

	// 7. Immediate invalidation on direct SQL tampering (even with DISABLE TRIGGER USER!).
	m0, err := sA.GetMemory(ctx, "doc-a-0", 0, "e1")
	if err != nil {
		t.Fatal(err)
	}
	var tamperSrc string
	for _, src := range m0.ProjectionSources {
		tamperSrc = src
		break
	}
	if _, err := pool.Exec(ctx, `ALTER TABLE pm_sources DISABLE TRIGGER USER`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE pm_sources SET body = convert_to('TAMPERED', 'UTF8') WHERE scope=$1 AND source_id=$2`, sA.Scope(), tamperSrc); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ALTER TABLE pm_sources ENABLE TRIGGER USER`); err != nil {
		t.Fatal(err)
	}
	afterTamper, _ := getStatus("/status")
	if afterTamper.Stats.ClosureVisibleD != 5 {
		t.Fatalf("SECURITY FAILURE: cached /status showed stale ClosureVisibleD=%d after direct SQL tamper, want 5",
			afterTamper.Stats.ClosureVisibleD)
	}

	// 8. Explicit ?refresh=1 forces a fresh recompute even when nothing changed.
	beforeRefresh := sA.StatsComputeCount()
	refOut, _ := getStatus("/status?refresh=1")
	if refOut.Stats.ClosureVisibleD != 5 {
		t.Fatalf("refresh=1 ClosureVisibleD=%d, want 5", refOut.Stats.ClosureVisibleD)
	}
	if sA.StatsComputeCount() != beforeRefresh+1 {
		t.Fatalf("expected ?refresh=1 to force recompute: before=%d after=%d", beforeRefresh, sA.StatsComputeCount())
	}
}
