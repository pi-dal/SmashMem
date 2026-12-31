package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/pi-dal/smashmem/internal/store"
)

func syntheticDiaryGraph(count int, hasMore bool) store.ThreeLayerGraph {
	kinds := []string{"decision", "insight", "procedure", "fact"}
	g := store.ThreeLayerGraph{
		Scope:   "default",
		Layers:  []string{"D"},
		Counts:  map[string]int{"D": count},
		HasMore: hasMore,
	}
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("D:doc-%03d", i)
		g.Nodes = append(g.Nodes, store.GraphNode{
			ID:      id,
			RawID:   fmt.Sprintf("doc-%03d", i),
			Layer:   "D",
			SubKind: kinds[i%len(kinds)],
			Label:   fmt.Sprintf("Memory Node %03d", i),
			Subtitle: "rev 1 manual",
			Status:  "visible",
			Properties: map[string]any{
				"anchor":   fmt.Sprintf("doc-%03d@1#e1", i),
				"doc":      fmt.Sprintf("doc-%03d", i),
				"revision": 1,
				"eid":      "e1",
			},
		})
		if i > 0 {
			g.Edges = append(g.Edges, store.GraphEdge{
				ID:                fmt.Sprintf("ge-%d", i),
				Source:            id,
				Target:            fmt.Sprintf("D:doc-%03d", i-1),
				Kind:              "requires",
				Origin:            "authored",
				PropagatesClosure: true,
			})
		}
	}
	return g
}

func TestProgressiveGraphLoadingPreservesSelectionViewportCancellationAndRecovery(t *testing.T) {
	var stage2Started atomic.Int32
	var stage2Canceled atomic.Int32
	var stage2Fail atomic.Bool
	var stage2Gate chan struct{}
	stage2Gate = make(chan struct{})

	var muGate = make(chan chan struct{}, 1)
	muGate <- stage2Gate
	getGate := func() chan struct{} {
		g := <-muGate
		muGate <- g
		return g
	}
	resetGate := func() chan struct{} {
		<-muGate
		g := make(chan struct{})
		muGate <- g
		return g
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			_ = json.NewEncoder(w).Encode(statusPayload{
				Status: "ok",
				Stats:  store.Stats{MemoriesD: 160, ClosureVisibleD: 160},
			})
		case "/api/v1/jobs":
			_, _ = w.Write([]byte(`{"jobs":[]}`))
		case "/api/v1/threads":
			_, _ = w.Write([]byte(`{"threads":[],"total":0,"offset":0}`))
		case "/api/v1/graph/layers":
			lim, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			q := r.URL.Query().Get("q")
			if q != "" {
				_ = json.NewEncoder(w).Encode(syntheticDiaryGraph(3, false))
				return
			}
			if lim > 0 && lim <= diaryProgressiveStageLimit {
				_ = json.NewEncoder(w).Encode(syntheticDiaryGraph(diaryProgressiveStageLimit, true))
				return
			}
			stage2Started.Add(1)
			gate := getGate()
			select {
			case <-gate:
			case <-r.Context().Done():
				stage2Canceled.Add(1)
				return
			}
			if stage2Fail.Load() {
				http.Error(w, "temporary backend timeout", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(syntheticDiaryGraph(160, false))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)

	a := newApplication(ts.URL)
	a.online = true
	tt := ui.NewTester(a.view, 1280, 760)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})

	// 1. Open Graph -> Stage 1 returns immediately with real usable partial graph while Stage 2 runs in background.
	a.selectPage(pageGraph)
	waitCondition(t, tt, func() bool {
		return !a.graphLoading && a.graphExpanding && len(a.graphData.Nodes) == diaryProgressiveStageLimit && stage2Started.Load() >= 1
	})
	tt.Frame()
	if !tt.HasText("Loading full graph") {
		t.Fatalf("expected subtle progressive status caption while Stage 2 loads; texts=%v", tt.Texts())
	}

	// Capture progressive loading state screenshots if requested.
	if dir := os.Getenv("SMASHMEM_CAPTURE_DIR"); dir != "" {
		tt.SetDark(false)
		tt.Frame()
		checkSurface(t, tt, "graph-progressive-loading-light", false)
		savePNG(t, dir, "graph-progressive-loading-light.png", tt)
		tt.SetDark(true)
		tt.Frame()
		checkSurface(t, tt, "graph-progressive-loading-dark", true)
		savePNG(t, dir, "graph-progressive-loading-dark.png", tt)
		tt.SetDark(false)
		tt.Frame()
	}

	// 2. While Stage 2 is in flight, user selects a node AND pans/zooms the viewport!
	a.inspectNode("D:doc-010")
	tt.Frame()
	a.diaryState.ready = true
	a.diaryState.userInteracted = true
	a.diaryState.zoom, a.diaryState.targetZoom = 0.72, 0.72
	a.diaryState.panX, a.diaryState.targetPanX = 36, 36
	a.diaryState.panY, a.diaryState.targetPanY = -24, -24

	// Release Stage 2 -> full 160 nodes + 159 edges MUST merge cleanly WITHOUT losing selection or viewport!
	close(getGate())
	waitCondition(t, tt, func() bool {
		return !a.graphExpanding && len(a.graphData.Nodes) == 160 && len(a.graphData.Edges) == 159
	})
	tt.Frame()
	if a.selectedNodeID != "D:doc-010" {
		t.Fatalf("Stage 2 lost user selection: got %q, want D:doc-010", a.selectedNodeID)
	}
	if !a.diaryState.userInteracted || a.diaryState.zoom != 0.72 || a.diaryState.panX != 36 || a.diaryState.panY != -24 {
		t.Fatalf("Stage 2 reset user viewport: interacted=%v zoom=%.2f pan=(%.1f,%.1f)",
			a.diaryState.userInteracted, a.diaryState.zoom, a.diaryState.panX, a.diaryState.panY)
	}

	// Capture complete expanded graph screenshots (1280x760 and 1040x680, light & dark).
	if dir := os.Getenv("SMASHMEM_CAPTURE_DIR"); dir != "" {
		checkSurface(t, tt, "graph-progressive-full-1280-light", false)
		savePNG(t, dir, "graph-progressive-full-1280-light.png", tt)
		tt.SetDark(true)
		tt.Frame()
		checkSurface(t, tt, "graph-progressive-full-1280-dark", true)
		savePNG(t, dir, "graph-progressive-full-1280-dark.png", tt)
		ttMin := ui.NewTester(a.view, 1040, 680)
		ttMin.SetPreferences(ui.Preferences{ReduceMotion: true})
		ttMin.SetDark(false)
		ttMin.Frame()
		checkSurface(t, ttMin, "graph-progressive-full-1040-light", false)
		savePNG(t, dir, "graph-progressive-full-1040-light.png", ttMin)
		ttMin.SetDark(true)
		ttMin.Frame()
		checkSurface(t, ttMin, "graph-progressive-full-1040-dark", true)
		savePNG(t, dir, "graph-progressive-full-1040-dark.png", ttMin)
		tt.SetDark(false)
		tt.Frame()
	}

	// 3. Stale / cancelled Stage 2 request MUST be cancelled and NEVER overwrite a newer search or page!
	staleGate := resetGate()
	prevStarted := stage2Started.Load()
	a.refreshGraph()
	waitCondition(t, tt, func() bool {
		return !a.graphLoading && a.graphExpanding && stage2Started.Load() > prevStarted
	})
	a.graphSearch = "narrow-query"
	a.refreshGraph()
	waitCondition(t, tt, func() bool {
		return !a.graphLoading && !a.graphExpanding && len(a.graphData.Nodes) == 3
	})
	waitCondition(t, tt, func() bool { return stage2Canceled.Load() >= 1 })
	close(staleGate)
	time.Sleep(40 * time.Millisecond)
	tt.Frame()
	if len(a.graphData.Nodes) != 3 {
		t.Fatalf("cancelled Stage 2 overwrote current graph: got %d nodes, want 3", len(a.graphData.Nodes))
	}

	// 4. Recoverable Stage 2 error keeps usable Stage 1 partial graph and allows one-click Retry full!
	a.graphSearch = ""
	errGate := resetGate()
	stage2Fail.Store(true)
	a.refreshGraph()
	waitCondition(t, tt, func() bool {
		return !a.graphLoading && a.graphExpanding && len(a.graphData.Nodes) == diaryProgressiveStageLimit
	})
	close(errGate)
	waitCondition(t, tt, func() bool {
		return !a.graphExpanding && a.graphExpandErr != ""
	})
	tt.Frame()
	if a.graphFailed || len(a.graphData.Nodes) != diaryProgressiveStageLimit {
		t.Fatalf("Stage 2 failure wiped partial Stage 1 graph: failed=%v nodes=%d", a.graphFailed, len(a.graphData.Nodes))
	}
	if !tt.HasText("Retry full") {
		t.Fatalf("expected recoverable 'Retry full' action in status bar; texts=%v", tt.Texts())
	}
	if dir := os.Getenv("SMASHMEM_CAPTURE_DIR"); dir != "" {
		checkSurface(t, tt, "graph-progressive-error-light", false)
		savePNG(t, dir, "graph-progressive-error-light.png", tt)
		tt.SetDark(true)
		tt.Frame()
		checkSurface(t, tt, "graph-progressive-error-dark", true)
		savePNG(t, dir, "graph-progressive-error-dark.png", tt)
		tt.SetDark(false)
		tt.Frame()
	}

	// Retry full succeeds via UI button click and completes all 160 nodes + 159 edges.
	stage2Fail.Store(false)
	okGate := resetGate()
	close(okGate)
	if err := tt.Click("Retry full"); err != nil {
		t.Fatalf("clicking Retry full button failed: %v", err)
	}
	waitCondition(t, tt, func() bool {
		return !a.graphExpanding && a.graphExpandErr == "" && len(a.graphData.Nodes) == 160 && len(a.graphData.Edges) == 159
	})
}

func TestDesktopThreadsUsesSummaryListAndFullDetail(t *testing.T) {
	var sawSummary atomic.Bool
	var sawDetail atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/threads":
			if r.URL.Query().Get("summary") == "1" {
				sawSummary.Store(true)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"threads": []store.Thread{{
					ThreadID:   "pi:sum-1",
					SourceKind: "pi",
					SourceID:   "src-sum-1",
					SessionID:  "sess-sum-1",
					Title:      "Lightweight Thread Title",
					Workspace:  "/ws/demo",
					TurnCount:  12,
					Summary:    "Summary preview without metadata blob",
					UpdatedAt:  time.Now(),
				}},
				"total":  1,
				"offset": 0,
			})
		case "/api/v1/threads/pi:sum-1":
			sawDetail.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"thread": store.Thread{
					ThreadID:   "pi:sum-1",
					SourceKind: "pi",
					SourceID:   "src-sum-1",
					SessionID:  "sess-sum-1",
					Title:      "Lightweight Thread Title",
					Workspace:  "/ws/demo",
					TurnCount:  12,
					Metadata:   map[string]any{"full_detail_key": "present"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)

	a := newApplication(ts.URL)
	a.online = true
	tt := ui.NewTester(a.view, 1280, 760)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})

	a.selectPage(pageThreads)
	waitCondition(t, tt, func() bool { return !a.threadLoading && len(a.threads) == 1 })
	tt.Frame()
	if !sawSummary.Load() {
		t.Fatalf("Desktop thread list did not pass summary=1")
	}
	if !tt.HasText("Summary preview without metadata blob") {
		t.Fatalf("Desktop thread row did not render lightweight Summary preview; texts=%v", tt.Texts())
	}

	a.navigate(location{page: pageThreads, thread: &a.threads[0]})
	waitCondition(t, tt, func() bool { return a.threadVerified })
	if !sawDetail.Load() || a.selectedThread == nil || a.selectedThread.Metadata["full_detail_key"] != "present" {
		t.Fatalf("Desktop thread detail did not fetch full metadata: sawDetail=%v thread=%+v", sawDetail.Load(), a.selectedThread)
	}
}
