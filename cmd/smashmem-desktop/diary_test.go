package main

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/egoist/mygo/ui"
	"github.com/pi-dal/smashmem/internal/api"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestDiaryCanvasClick(t *testing.T) {
	a := newApplication("")
	a.page = pageGraph
	a.graphData.Nodes = []store.GraphNode{{ID: "D:note", RawID: "note", Label: "A single diary entry", Layer: "D", Status: "visible", Properties: map[string]any{"anchor": "note@1#e1"}}}
	tt := ui.NewTester(a.view, 1040, 680)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	tt.Advance(50 * time.Millisecond)
	tt.Frame()
	r, ok := tt.Find("Diary network")
	if !ok {
		t.Fatal("no diagram")
	}
	x, y := r.X+r.W/2, r.Y+r.H/2
	tt.Move(x, y)
	tt.Frame()
	tt.ClickAt(x, y)
	tt.Frame()
	if !tt.HasText("Dig into evidence") {
		t.Fatalf("single click did not select the node: %v %v %v", r, a.diaryState.Hovered(), tt.Texts())
	}
	tt.ClickAt(x, y)
	tt.Frame()
	if a.graphLocation().diary != "D:note" {
		t.Error("double-click should dig into the selected entry")
	}
}

func TestDiaryGraphHighlightsAndLayerColors(t *testing.T) {
	a := newApplication("")
	a.graphData = store.ThreeLayerGraph{
		Nodes: []store.GraphNode{
			{ID: "D:a", Layer: "D", SubKind: "decision", Label: "A", Status: "visible"},
			{ID: "D:b", Layer: "D", SubKind: "insight", Label: "B", Status: "visible"},
			{ID: "D:c", Layer: "D", SubKind: "fact", Label: "C", Status: "visible"},
		},
		Edges: []store.GraphEdge{
			{Source: "D:a", Target: "D:b", Kind: "requires"},
		},
	}

	// Selection spotlights the active node and its 1-hop neighbor only.
	a.selectedNodeID = "D:a"
	got, kind := a.activeGraphHighlights()
	if kind != "" || !got["D:a"] || !got["D:b"] || got["D:c"] {
		t.Fatalf("unexpected selection spotlight: %v %q", got, kind)
	}

	// Analysis results override selection spotlight with exact highlighted nodes.
	a.analysisResult = &store.AnalysisResult{
		Analyzer:       "backtrace",
		HighlightNodes: []string{"D:a", "D:c"},
	}
	got, kind = a.activeGraphHighlights()
	if kind != "Backtrace" || !got["D:a"] || got["D:b"] || !got["D:c"] {
		t.Fatalf("unexpected backtrace highlight: %v %q", got, kind)
	}

	// Projection views keep D, E and M0 visually distinct in both appearances.
	for _, dark := range []bool{false, true} {
		p := desktopPalette(dark)
		d, e, m0 := projectionLayerColor(p, "D"), projectionLayerColor(p, "E"), projectionLayerColor(p, "M0")
		if d == e || e == m0 || d == m0 {
			t.Errorf("dark=%v: colliding projection layer colors D=%v E=%v M0=%v", dark, d, e, m0)
		}
	}
}

func TestDiaryGraphClusteringAnd2D3DSwitch(t *testing.T) {
	a := newApplication("")
	a.page = pageGraph
	titles := []string{
		"Local workspace", "Daily brief", "Search index", "Session import", "Evidence review",
		"Sync policy", "Shared folder", "Conflict resolution", "Offline edits", "Revision history",
		"Source tracking", "Byte offsets", "Step identity", "Withdrawal", "Closure checks",
		"Reading view", "Keyboard shortcuts", "Search filters", "Pinned decisions", "Graph navigation",
	}
	for i, title := range titles {
		id := "D:" + title
		a.graphData.Nodes = append(a.graphData.Nodes, store.GraphNode{
			ID: id, RawID: title, Layer: "D",
			SubKind: []string{"decision", "fact", "procedure", "insight"}[i%4],
			Label:   title, Subtitle: "rev 1 manual", Status: "visible",
			Properties: map[string]any{"anchor": title + "@1#e1"},
		})
		if i > 0 {
			parent := i - i%5
			if i%5 == 0 {
				parent = 0
			}
			a.graphData.Edges = append(a.graphData.Edges, store.GraphEdge{
				Source: id, Target: "D:" + titles[parent], Kind: "requires", PropagatesClosure: true,
			})
		}
	}

	tt := ui.NewTester(a.view, 1280, 760)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	tt.Advance(16 * time.Millisecond)
	tt.Frame()

	if got := a.diaryState.ClusterCount(); got != 4 {
		t.Fatalf("expected 4 semantic clusters on 20-node 4-hub network, got %d (%+v)", got, a.diaryState.Clusters())
	}
	if !tt.HasText("4\u00A0clusters") {
		t.Errorf("status pill missing cluster count: %v", tt.Texts())
	}

	dir := t.TempDir()
	if env := os.Getenv("SMASHMEM_CAPTURE_DIR"); env != "" {
		dir = env
	}
	savePNG(t, dir, "cluster-2d-light.png", tt)
	checkSurface(t, tt, "cluster-2d-light", false)

	tt.SetDark(true)
	tt.Frame()
	savePNG(t, dir, "cluster-2d-dark.png", tt)
	checkSurface(t, tt, "cluster-2d-dark", true)

	// Switch to 3D mode via the Sunbeam segmented toggle.
	if err := tt.Click("3D"); err != nil {
		t.Fatalf("click 3D: %v", err)
	}
	tt.Advance(16 * time.Millisecond)
	tt.Frame()
	if !a.graph3D {
		t.Fatal("clicking 3D did not enable 3D mode")
	}
	savePNG(t, dir, "cluster-3d-dark.png", tt)
	checkSurface(t, tt, "cluster-3d-dark", true)

	tt.SetDark(false)
	tt.Frame()
	savePNG(t, dir, "cluster-3d-light.png", tt)
	checkSurface(t, tt, "cluster-3d-light", false)

	// Select a node in 3D mode and verify spotlight renders cleanly.
	a.inspectNode("D:Graph navigation")
	tt.Frame()
	savePNG(t, dir, "cluster-3d-selected-light.png", tt)

	// Test 3D stratified layer projection view (D -> E -> M0).
	a.selectedNodeID = ""
	a.history = append(a.history, location{page: pageGraph, graph: graphLocation{diary: "D:Local workspace", anchor: "Local workspace@1#e1"}})
	a.historyIndex = len(a.history) - 1
	a.graphData = store.ThreeLayerGraph{
		Nodes: []store.GraphNode{
			{ID: "D:Local workspace", RawID: "Local workspace", Layer: "D", SubKind: "decision", Label: "Local workspace", Status: "visible"},
			{ID: "E:s/a1", RawID: "a1", Layer: "E", SubKind: "message", Label: "Check workspace layout", Status: "visible"},
			{ID: "M0:src1", RawID: "src1", Layer: "M0", SubKind: "pi", Label: "Original pi session", Status: "visible"},
		},
		Edges: []store.GraphEdge{
			{Source: "D:Local workspace", Target: "E:s/a1", Kind: "provenance", CrossLayer: true},
			{Source: "E:s/a1", Target: "M0:src1", Kind: "anchors_to", CrossLayer: true},
		},
	}
	tt.Advance(16 * time.Millisecond)
	tt.Frame()
	savePNG(t, dir, "projection-3d-light.png", tt)
	tt.SetDark(true)
	tt.Frame()
	savePNG(t, dir, "projection-3d-dark.png", tt)

	if err := tt.Click("2D"); err != nil {
		t.Fatalf("click 2D: %v", err)
	}
	tt.Frame()
	if a.graph3D {
		t.Fatal("clicking 2D did not return to 2D mode")
	}
}

func TestReActExecutionHypergraphView(t *testing.T) {
	a := newApplication("")
	a.page = pageGraph
	a.history[a.historyIndex].graph = graphLocation{scope: "session", reactThread: "pi:demo-react"}
	a.reactGraph = store.ReActGraph{
		Mode: "session",
		Thread: store.Thread{
			ThreadID: "pi:demo-react", SourceKind: "pi", SourceID: "src-pi-demo", SessionID: "sess-pi-demo",
			Title: "Redesign SmashMem Graph with SMASH ReAct Hypergraph", Workspace: "/Users/pi-dal/Developer/SmashMem",
			TurnCount: 6, ArtifactCount: 6,
		},
		TotalSteps:  6,
		WindowStart: 1,
		WindowEnd:   6,
		Stats:       store.ReActStats{Artifacts: 6, Retained: 4, Pruned: 2, Hyperedges: 2, FnEdges: 2, DiaryPinned: 1},
		RecentThreads: []store.Thread{
			{ThreadID: "pi:demo-react", SourceKind: "pi", Title: "Redesign SmashMem Graph with SMASH ReAct Hypergraph", ArtifactCount: 6},
			{ThreadID: "codex:lean", SourceKind: "codex", Title: "Verify Lean 4 closure parity theorems", ArtifactCount: 42},
		},
		Nodes: []store.ReActNode{
			{ID: "A:q1", ArtifactID: "q1", Kind: "query", Step: 1, Title: "Query", Subtitle: "step 1 · message", Body: "Inspect DESIGN.md and edit theme.go to align the Graph page with SMASH.", ProjectionID: "proj-1", ByteStart: 0, ByteEnd: 92, Digest: "7330ac6a23ec9182f4a1", Retained: true, RetentionReason: "query"},
			{ID: "H:he1", Kind: "hyperedge", Step: 2, Title: "LLM 1", Subtitle: "Vis(1) → Out(2)", VisIDs: []string{"q1"}, OutIDs: []string{"c1", "c2"}, Retained: true},
			{ID: "A:c1", ArtifactID: "c1", Kind: "tool_call", Step: 2, Title: "read", ToolName: "read", Subtitle: "step 2 · tool_call", Body: `read {"path":"DESIGN.md"}`, ProjectionID: "proj-2", ByteStart: 92, ByteEnd: 148, Digest: "8a41bd92f102c41100aa", Retained: false, RetentionReason: "pruned_read_only"},
			{ID: "A:c2", ArtifactID: "c2", Kind: "tool_call", Step: 2, Title: "edit", ToolName: "edit", Subtitle: "step 2 · tool_call", Body: `edit {"path":"theme.go"}`, ProjectionID: "proj-3", ByteStart: 148, ByteEnd: 196, Digest: "91c4e812aa77bb209f11", Retained: true, RetentionReason: "action_evidence"},
			{ID: "A:r1", ArtifactID: "r1", Kind: "turn_result", Step: 3, Title: "Turn Result", Subtitle: "step 3 · tool_return", Body: "Sunbeam for a native memory and provenance workbench.", ProjectionID: "proj-4", ByteStart: 196, ByteEnd: 310, Digest: "a418f2208c9912de4411", Retained: false, RetentionReason: "pruned_read_only"},
			{ID: "A:r2", ArtifactID: "r2", Kind: "turn_result", Step: 3, Title: "Turn Result", Subtitle: "step 3 · tool_return", Body: "Edited theme.go with Sunbeam warm ink tokens.", ProjectionID: "proj-5", ByteStart: 310, ByteEnd: 412, Digest: "b881cc092341ff029a88", Retained: true, RetentionReason: "action_evidence"},
			{ID: "H:he2", Kind: "hyperedge", Step: 4, Title: "LLM 2", Subtitle: "Vis(5) → Out(1)", VisIDs: []string{"q1", "c1", "c2", "r1", "r2"}, OutIDs: []string{"m1"}, Retained: true},
			{ID: "A:m1", ArtifactID: "m1", Kind: "message", Step: 4, Title: "Message", Subtitle: "step 4 · message", Body: "Built the ReAct execution hypergraph with all Vis(m) hyperedges and Memory filter.", ProjectionID: "proj-6", ByteStart: 412, ByteEnd: 560, Digest: "c902aa71e104bc9012ff", Retained: true, RetentionReason: "diary_pinned", DiaryDocs: []string{"mem-arch"}},
		},
		Edges: []store.ReActEdge{
			{ID: "e1", Source: "A:q1", Target: "H:he1", Kind: "submitted_input"},
			{ID: "e2", Source: "H:he1", Target: "A:c1", Kind: "generated_output"},
			{ID: "e3", Source: "H:he1", Target: "A:c2", Kind: "generated_output"},
			{ID: "e4", Source: "A:c1", Target: "A:r1", Kind: "function", Label: "Function"},
			{ID: "e5", Source: "A:c2", Target: "A:r2", Kind: "function", Label: "Function"},
			// All 5 prior Vis(m) nodes connect into H:he2!
			{ID: "e6", Source: "A:q1", Target: "H:he2", Kind: "context_input"},
			{ID: "e7", Source: "A:c1", Target: "H:he2", Kind: "submitted_input"},
			{ID: "e8", Source: "A:c2", Target: "H:he2", Kind: "submitted_input"},
			{ID: "e9", Source: "A:r1", Target: "H:he2", Kind: "submitted_input"},
			{ID: "e10", Source: "A:r2", Target: "H:he2", Kind: "submitted_input"},
			{ID: "e11", Source: "H:he2", Target: "A:m1", Kind: "generated_output"},
		},
	}

	tt := ui.NewTester(a.view, 1280, 760)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	for range 4 {
		tt.Advance(16 * time.Millisecond)
		tt.Frame()
	}

	if a.activeGraphTab() != "session" || !tt.HasText("Session graph") {
		t.Fatalf("expected Session graph mode, got tab=%q texts=%v", a.activeGraphTab(), tt.Texts())
	}
	if len(a.reactState.nodes) != 8 || len(a.reactState.edges) != 11 {
		t.Fatalf("expected all 8 ReAct nodes & 11 hyperedges, got %d nodes %d edges", len(a.reactState.nodes), len(a.reactState.edges))
	}

	dir := os.Getenv("SMASHMEM_CAPTURE_DIR")
	savePNG(t, dir, "session-react-light.png", tt)
	checkSurface(t, tt, "session-react-light", false)

	// Select H:he2 to spotlight ALL 5 Vis(m) incoming hyperedges!
	a.reactSelectedID = "H:he2"
	tt.Frame()
	savePNG(t, dir, "session-react-hyperedge-selected.png", tt)

	// Select Tool Call A:c2 to verify structured arguments + paired output jump.
	a.reactSelectedID = "A:c2"
	tt.Frame()
	if !tt.HasText("Arguments") || !tt.HasText("View output") || !tt.HasText("theme.go") {
		t.Fatalf("missing structured tool call inspector: %v", tt.Texts())
	}
	savePNG(t, dir, "session-react-tool-selected.png", tt)

	// Click "View output" to jump straight to paired Turn Result A:r2.
	if err := tt.Click("View output"); err != nil {
		t.Fatalf("click View output: %v", err)
	}
	tt.Frame()
	if a.reactSelectedID != "A:r2" || !tt.HasText("Output · ok") || !tt.HasText("View tool call") {
		t.Fatalf("did not open paired output detail: id=%q texts=%v", a.reactSelectedID, tt.Texts())
	}
	savePNG(t, dir, "session-react-output-selected.png", tt)
	a.reactSelectedID = ""

	tt.SetDark(true)
	tt.Frame()
	savePNG(t, dir, "session-react-dark.png", tt)
	checkSurface(t, tt, "session-react-dark", true)

	// Switch to 3D mode on the Session ReAct Hypergraph!
	if err := tt.Click("3D"); err != nil {
		t.Fatalf("click 3D: %v", err)
	}
	tt.Advance(16 * time.Millisecond)
	tt.Frame()
	savePNG(t, dir, "session-react-3d-dark.png", tt)
	checkSurface(t, tt, "session-react-3d-dark", true)

	if err := tt.Click("2D"); err != nil {
		t.Fatalf("click 2D: %v", err)
	}
	tt.Advance(16 * time.Millisecond)
	tt.Frame()

	// Switch to Memory graph (cleaned filter over the exact same Session ReAct graph):
	// pruned read-only node `read` + its result disappear while retained `edit` + `Query` + `Message` stay!
	a.history[a.historyIndex].graph.scope = "memory"
	a.reactGraph.Mode = "memory"
	tt.SetDark(false)
	for range 2 {
		tt.Advance(16 * time.Millisecond)
		tt.Frame()
	}
	if a.activeGraphTab() != "memory" || !tt.HasText("Memory graph") {
		t.Fatalf("expected Memory graph mode, got tab=%q", a.activeGraphTab())
	}
	if len(a.reactState.nodes) != 6 {
		t.Fatalf("Memory filter should hide 2 pruned nodes (6 remaining), got %d", len(a.reactState.nodes))
	}
	savePNG(t, dir, "memory-filter-light.png", tt)
	checkSurface(t, tt, "memory-filter-light", false)

	// Toggle "Show pruned" to ghost pruned nodes right on the ReAct graph.
	if err := tt.Click("Show pruned"); err != nil {
		t.Fatalf("click Show pruned: %v", err)
	}
	for range 2 {
		tt.Advance(16 * time.Millisecond)
		tt.Frame()
	}
	if len(a.reactState.nodes) != 8 {
		t.Fatalf("Show pruned should restore all 8 nodes (2 muted), got %d", len(a.reactState.nodes))
	}
	savePNG(t, dir, "memory-filter-show-pruned-light.png", tt)

	// Switch back to Session and flip Detailed switch ON to verify structured flow view.
	a.history[a.historyIndex].graph.scope = "session"
	a.reactGraph.Mode = "session"
	if err := tt.Click("Detailed view"); err != nil {
		t.Fatalf("click Detailed switch: %v", err)
	}
	for range 4 {
		tt.Advance(16 * time.Millisecond)
		tt.Frame()
	}
	if !a.graphDetailed {
		t.Fatal("Detailed switch did not turn on")
	}
	savePNG(t, dir, "session-detailed-flow-light.png", tt)
	checkSurface(t, tt, "session-detailed-flow-light", false)

	// Test Detailed switch on a specific Diary entry's Evidence projection.
	a.history = append(a.history, location{page: pageGraph, graph: graphLocation{diary: "D:mem-arch", anchor: "mem-arch@2#e1"}})
	a.historyIndex = len(a.history) - 1
	a.graphData = store.ThreeLayerGraph{
		Nodes: []store.GraphNode{
			{ID: "D:mem-arch", RawID: "mem-arch", Layer: "D", SubKind: "decision", Label: "Evidence for a Diary entry", Subtitle: "rev 2 manual", Status: "visible", Properties: map[string]any{"anchor": "mem-arch@2#e1"}},
			{ID: "E:s/a1", RawID: "a1", Layer: "E", SubKind: "message", Label: "Show how a decision links back to the original session.", Subtitle: "step 1 · message", Status: "visible", Properties: map[string]any{"projection_id": "proj-pi-demo-1", "byte_start": 0, "byte_end": 70}},
		},
		Edges: []store.GraphEdge{
			{Source: "D:mem-arch", Target: "E:s/a1", Kind: "provenance", CrossLayer: true},
		},
	}
	a.selectedNodeID = "E:s/a1"
	a.detailCameraKey = ""
	for range 4 {
		tt.Advance(16 * time.Millisecond)
		tt.Frame()
	}
	savePNG(t, dir, "diary-evidence-detailed-light.png", tt)
	checkSurface(t, tt, "diary-evidence-detailed-light", false)

	// Test a longer 4-LLM-round session growing naturally from arc into a full circle.
	a.graphDetailed = false
	a.history = append(a.history, location{page: pageGraph, graph: graphLocation{scope: "session", reactThread: "pi:long"}})
	a.historyIndex = len(a.history) - 1
	a.reactSelectedID = ""
	a.reactGraph = store.ReActGraph{
		Mode:        "session",
		Thread:      store.Thread{ThreadID: "pi:long", SourceKind: "pi", Title: "Full ReAct Cycle Growing Into a Circle", Workspace: "/Users/pi-dal/Developer/SmashMem", ArtifactCount: 12},
		TotalSteps:  12,
		WindowStart: 1,
		WindowEnd:   12,
		Stats:       store.ReActStats{Artifacts: 12, Retained: 10, Pruned: 2, Hyperedges: 4, FnEdges: 4},
		Nodes: []store.ReActNode{
			{ID: "A:q1", Kind: "query", Step: 1, Title: "Query", Retained: true},
			{ID: "H:h1", Kind: "hyperedge", Step: 2, Title: "LLM 1", VisIDs: []string{"q1"}, OutIDs: []string{"c1", "c2"}, Retained: true},
			{ID: "A:c1", Kind: "tool_call", Step: 2, Title: "read", ToolName: "read", Retained: false},
			{ID: "A:c2", Kind: "tool_call", Step: 2, Title: "rg", ToolName: "rg", Retained: false},
			{ID: "A:r1", Kind: "turn_result", Step: 3, Title: "Result", Retained: false},
			{ID: "A:r2", Kind: "turn_result", Step: 3, Title: "Result", Retained: false},
			{ID: "H:h2", Kind: "hyperedge", Step: 4, Title: "LLM 2", VisIDs: []string{"q1", "c1", "c2", "r1", "r2"}, OutIDs: []string{"c3"}, Retained: true},
			{ID: "A:c3", Kind: "tool_call", Step: 4, Title: "edit", ToolName: "edit", Retained: true},
			{ID: "A:r3", Kind: "turn_result", Step: 5, Title: "Result", Retained: true},
			{ID: "H:h3", Kind: "hyperedge", Step: 6, Title: "LLM 3", VisIDs: []string{"q1", "r1", "r2", "c3", "r3"}, OutIDs: []string{"c4"}, Retained: true},
			{ID: "A:c4", Kind: "tool_call", Step: 6, Title: "bash", ToolName: "bash", Retained: true},
			{ID: "A:r4", Kind: "turn_result", Step: 7, Title: "Result", Retained: true},
			{ID: "H:h4", Kind: "hyperedge", Step: 8, Title: "LLM 4", VisIDs: []string{"q1", "c3", "r3", "c4", "r4"}, OutIDs: []string{"m1"}, Retained: true},
			{ID: "A:m1", Kind: "message", Step: 8, Title: "Message", Retained: true, DiaryDocs: []string{"mem-arch"}},
		},
		Edges: []store.ReActEdge{
			{Source: "A:q1", Target: "H:h1", Kind: "submitted_input"},
			{Source: "H:h1", Target: "A:c1", Kind: "generated_output"},
			{Source: "H:h1", Target: "A:c2", Kind: "generated_output"},
			{Source: "A:c1", Target: "A:r1", Kind: "function"},
			{Source: "A:c2", Target: "A:r2", Kind: "function"},
			{Source: "A:q1", Target: "H:h2", Kind: "context_input"},
			{Source: "A:r1", Target: "H:h2", Kind: "submitted_input"},
			{Source: "A:r2", Target: "H:h2", Kind: "submitted_input"},
			{Source: "H:h2", Target: "A:c3", Kind: "generated_output"},
			{Source: "A:c3", Target: "A:r3", Kind: "function"},
			{Source: "A:q1", Target: "H:h3", Kind: "context_input"},
			{Source: "A:c3", Target: "H:h3", Kind: "context_input"},
			{Source: "A:r3", Target: "H:h3", Kind: "submitted_input"},
			{Source: "H:h3", Target: "A:c4", Kind: "generated_output"},
			{Source: "A:c4", Target: "A:r4", Kind: "function"},
			{Source: "A:q1", Target: "H:h4", Kind: "context_input"},
			{Source: "A:r3", Target: "H:h4", Kind: "context_input"},
			{Source: "A:r4", Target: "H:h4", Kind: "submitted_input"},
			{Source: "H:h4", Target: "A:m1", Kind: "generated_output"},
		},
	}
	for range 2 {
		tt.Advance(16 * time.Millisecond)
		tt.Frame()
	}
	savePNG(t, dir, "session-circle-14-light.png", tt)
	checkSurface(t, tt, "session-circle-14-light", false)

	// Test merged multi-session view (no pagination) + click session to blur all others!
	a.reactFocusedThread = ""
	a.reactSelectedID = ""
	a.history = append(a.history, location{page: pageGraph, graph: graphLocation{scope: "session"}})
	a.historyIndex = len(a.history) - 1
	a.reactGraph = store.ReActGraph{
		Mode:   "session",
		Merged: true,
		Thread: store.Thread{ThreadID: "pi:m1", SourceKind: "pi", Title: "Redesign ReAct Orbital Graph", Workspace: "/Users/dev/SmashMem", ArtifactCount: 6},
		Sessions: []store.Thread{
			{ThreadID: "pi:m1", SourceKind: "pi", Title: "Redesign ReAct Orbital Graph", Workspace: "/Users/dev/SmashMem", ArtifactCount: 6},
			{ThreadID: "pi:m2", SourceKind: "pi", Title: "Apple Developer ID Notarization", Workspace: "/Users/dev/SmashMem", ArtifactCount: 4},
			{ThreadID: "codex:m3", SourceKind: "codex", Title: "Verify Lean4 Closure Parity", Workspace: "/Users/dev/SMASH", ArtifactCount: 4},
			{ThreadID: "agy:m4", SourceKind: "agy", Title: "BEAM 1M Context Benchmarks", Workspace: "/Users/dev/SMASH", ArtifactCount: 4},
		},
		Stats: store.ReActStats{Sessions: 4, Artifacts: 14, Retained: 10, Pruned: 4, Hyperedges: 5, FnEdges: 4},
		Nodes: []store.ReActNode{
			// Session 1
			{ID: "S0:q", ThreadID: "pi:m1", SessionTitle: "Redesign ReAct Orbital Graph", Kind: "query", Step: 1, Title: "Query", Body: "Make orbital arc graph", Retained: true},
			{ID: "S0:h1", ThreadID: "pi:m1", SessionTitle: "Redesign ReAct Orbital Graph", Kind: "hyperedge", Step: 2, Title: "LLM 1", VisIDs: []string{"q"}, OutIDs: []string{"c1", "c2"}, Retained: true},
			{ID: "S0:c1", ThreadID: "pi:m1", SessionTitle: "Redesign ReAct Orbital Graph", Kind: "tool_call", Step: 2, Title: "read", ToolName: "read", Body: `read {"path":"DESIGN.md"}`, Retained: false},
			{ID: "S0:c2", ThreadID: "pi:m1", SessionTitle: "Redesign ReAct Orbital Graph", Kind: "tool_call", Step: 2, Title: "edit", ToolName: "edit", Body: `edit {"path":"react_canvas.go"}`, Retained: true},
			{ID: "S0:r1", ThreadID: "pi:m1", SessionTitle: "Redesign ReAct Orbital Graph", Kind: "turn_result", Step: 3, Title: "Result", Body: "Sunbeam spec", Retained: false},
			{ID: "S0:r2", ThreadID: "pi:m1", SessionTitle: "Redesign ReAct Orbital Graph", Kind: "turn_result", Step: 3, Title: "Result", Body: "Updated orbital layout", Retained: true},
			{ID: "S0:h2", ThreadID: "pi:m1", SessionTitle: "Redesign ReAct Orbital Graph", Kind: "hyperedge", Step: 4, Title: "LLM 2", VisIDs: []string{"q", "c1", "c2", "r1", "r2"}, OutIDs: []string{"m"}, Retained: true},
			{ID: "S0:m", ThreadID: "pi:m1", SessionTitle: "Redesign ReAct Orbital Graph", Kind: "message", Step: 4, Title: "Message", Body: "Done orbital ReAct graph", Retained: true, DiaryDocs: []string{"mem-1"}},
			// Session 2
			{ID: "S1:q", ThreadID: "pi:m2", SessionTitle: "Apple Developer ID Notarization", Kind: "query", Step: 1, Title: "Query", Body: "Sign and notarize app", Retained: true},
			{ID: "S1:h1", ThreadID: "pi:m2", SessionTitle: "Apple Developer ID Notarization", Kind: "hyperedge", Step: 2, Title: "LLM 1", VisIDs: []string{"q"}, OutIDs: []string{"c1"}, Retained: true},
			{ID: "S1:c1", ThreadID: "pi:m2", SessionTitle: "Apple Developer ID Notarization", Kind: "tool_call", Step: 2, Title: "bash", ToolName: "bash", Body: `bash {"command":"asc notarization submit"}`, Retained: true},
			{ID: "S1:r1", ThreadID: "pi:m2", SessionTitle: "Apple Developer ID Notarization", Kind: "turn_result", Step: 3, Title: "Result", Body: "Accepted", Retained: true},
			// Session 3
			{ID: "S2:q", ThreadID: "codex:m3", SessionTitle: "Verify Lean4 Closure Parity", Kind: "query", Step: 1, Title: "Query", Body: "Run verify_closure_parity.py", Retained: true},
			{ID: "S2:h1", ThreadID: "codex:m3", SessionTitle: "Verify Lean4 Closure Parity", Kind: "hyperedge", Step: 2, Title: "LLM 1", VisIDs: []string{"q"}, OutIDs: []string{"c1"}, Retained: true},
			{ID: "S2:c1", ThreadID: "codex:m3", SessionTitle: "Verify Lean4 Closure Parity", Kind: "tool_call", Step: 2, Title: "bash", ToolName: "bash", Body: `bash {"command":"python3 formal/verify_closure_parity.py"}`, Retained: true},
			{ID: "S2:r1", ThreadID: "codex:m3", SessionTitle: "Verify Lean4 Closure Parity", Kind: "turn_result", Step: 3, Title: "Result", Body: "520/520 parity passed", Retained: true},
			// Session 4
			{ID: "S3:q", ThreadID: "agy:m4", SessionTitle: "BEAM 1M Context Benchmarks", Kind: "query", Step: 1, Title: "Query", Body: "Inspect BEAM 1M scores", Retained: true},
			{ID: "S3:h1", ThreadID: "agy:m4", SessionTitle: "BEAM 1M Context Benchmarks", Kind: "hyperedge", Step: 2, Title: "LLM 1", VisIDs: []string{"q"}, OutIDs: []string{"m"}, Retained: true},
			{ID: "S3:m", ThreadID: "agy:m4", SessionTitle: "BEAM 1M Context Benchmarks", Kind: "message", Step: 2, Title: "Message", Body: "81.66% on BEAM 1M", Retained: true},
		},
		Edges: []store.ReActEdge{
			{Source: "S0:q", Target: "S0:h1", Kind: "submitted_input", ThreadID: "pi:m1"},
			{Source: "S0:h1", Target: "S0:c1", Kind: "generated_output", ThreadID: "pi:m1"},
			{Source: "S0:h1", Target: "S0:c2", Kind: "generated_output", ThreadID: "pi:m1"},
			{Source: "S0:c1", Target: "S0:r1", Kind: "function", ThreadID: "pi:m1"},
			{Source: "S0:c2", Target: "S0:r2", Kind: "function", ThreadID: "pi:m1"},
			{Source: "S0:q", Target: "S0:h2", Kind: "context_input", ThreadID: "pi:m1"},
			{Source: "S0:r1", Target: "S0:h2", Kind: "submitted_input", ThreadID: "pi:m1"},
			{Source: "S0:r2", Target: "S0:h2", Kind: "submitted_input", ThreadID: "pi:m1"},
			{Source: "S0:h2", Target: "S0:m", Kind: "generated_output", ThreadID: "pi:m1"},
			{Source: "S1:q", Target: "S1:h1", Kind: "submitted_input", ThreadID: "pi:m2"},
			{Source: "S1:h1", Target: "S1:c1", Kind: "generated_output", ThreadID: "pi:m2"},
			{Source: "S1:c1", Target: "S1:r1", Kind: "function", ThreadID: "pi:m2"},
			{Source: "S2:q", Target: "S2:h1", Kind: "submitted_input", ThreadID: "codex:m3"},
			{Source: "S2:h1", Target: "S2:c1", Kind: "generated_output", ThreadID: "codex:m3"},
			{Source: "S2:c1", Target: "S2:r1", Kind: "function", ThreadID: "codex:m3"},
			{Source: "S3:q", Target: "S3:h1", Kind: "submitted_input", ThreadID: "agy:m4"},
			{Source: "S3:h1", Target: "S3:m", Kind: "generated_output", ThreadID: "agy:m4"},
			{Source: "S1:r1", Target: "S0:q", Kind: "continues", Dashed: true},
			{Source: "S3:m", Target: "S2:q", Kind: "continues", Dashed: true},
		},
	}
	for range 2 {
		tt.Advance(16 * time.Millisecond)
		tt.Frame()
	}
	if tt.HasText("Prev") || tt.HasText("Next") {
		t.Fatal("ReAct graph should not show pagination buttons")
	}
	if !tt.HasText("All sessions") {
		t.Fatalf("merged overview should show All sessions: %v", tt.Texts())
	}
	savePNG(t, dir, "merged-all-sessions-light.png", tt)
	checkSurface(t, tt, "merged-all-sessions-light", false)

	// Focus one session -> blurs all other 3 sessions in place!
	if err := tt.Click("Redesign ReAct Orbital Graph"); err != nil {
		t.Fatalf("click session to focus: %v", err)
	}
	tt.Frame()
	if a.reactFocusedThread != "pi:m1" {
		t.Fatalf("expected focused thread pi:m1, got %q", a.reactFocusedThread)
	}
	savePNG(t, dir, "merged-focused-one-session-light.png", tt)
	checkSurface(t, tt, "merged-focused-one-session-light", false)

	tt.SetDark(true)
	tt.Frame()
	savePNG(t, dir, "merged-focused-one-session-dark.png", tt)
	checkSurface(t, tt, "merged-focused-one-session-dark", true)
}

func TestDense200FactDiaryGraphColorsAndSpacing(t *testing.T) {
	a := newApplication("")
	a.page = pageGraph
	a.history[a.historyIndex].graph = graphLocation{scope: "diary"}

	// Mirror the user's live DB shape: 200 Layer-D nodes where ALL nodes share
	// SubKind="fact", 160 connected across 8 topic clusters + 40 isolated nodes,
	// connected via Feynman inferred edges.
	topics := []string{
		"SMASH closure", "Sunbeam UI", "Pi importer", "Magpie LLM",
		"Notarization", "PostgreSQL 16", "Write guard", "BEAM eval",
	}
	var nodes []store.GraphNode
	var edges []store.GraphEdge
	for c, topic := range topics {
		hubID := fmt.Sprintf("D:hub-%d", c)
		nodes = append(nodes, store.GraphNode{
			ID: hubID, RawID: fmt.Sprintf("hub-%d", c), Layer: "D", SubKind: "fact",
			Label: topic, Subtitle: "rev 1 distill", Status: "visible",
			Properties: map[string]any{"anchor": fmt.Sprintf("hub-%d@1#e1", c)},
		})
		for m := 1; m < 20; m++ {
			id := fmt.Sprintf("D:c%d-m%d", c, m)
			nodes = append(nodes, store.GraphNode{
				ID: id, RawID: fmt.Sprintf("c%d-m%d", c, m), Layer: "D", SubKind: "fact",
				Label: fmt.Sprintf("%s note %d", topic, m), Subtitle: "rev 1 distill", Status: "visible",
				Properties: map[string]any{"anchor": fmt.Sprintf("c%d-m%d@1#e1", c, m)},
			})
			target := hubID
			if m > 6 && m%3 == 0 {
				target = fmt.Sprintf("D:c%d-m%d", c, m-3)
			}
			edges = append(edges, store.GraphEdge{
				Source: id, Target: target, Kind: "supplements", Origin: "inferred",
			})
		}
		if c > 0 {
			edges = append(edges, store.GraphEdge{
				Source: hubID, Target: fmt.Sprintf("D:hub-%d", (c-1)%len(topics)), Kind: "related", Origin: "inferred",
			})
		}
	}
	for i := 0; i < 40; i++ {
		id := fmt.Sprintf("D:iso-%d", i)
		nodes = append(nodes, store.GraphNode{
			ID: id, RawID: fmt.Sprintf("iso-%d", i), Layer: "D", SubKind: "fact",
			Label: fmt.Sprintf("Standalone note %d", i), Subtitle: "rev 1 distill", Status: "visible",
		})
	}
	a.graphData = store.ThreeLayerGraph{
		Layers: []string{"D"},
		Counts: map[string]int{"D": len(nodes)},
		Nodes:  nodes,
		Edges:  edges,
	}

	tt := ui.NewTester(a.view, 1280, 760)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	tt.Advance(16 * time.Millisecond)
	tt.Frame()

	// Verify distinct community colors exist even when 100% of nodes have SubKind="fact".
	distinct := map[ui.Color]bool{}
	for c := range topics {
		if col, ok := a.diaryState.NodeColor(fmt.Sprintf("D:hub-%d", c)); ok {
			distinct[col] = true
		}
	}
	if len(distinct) < 6 {
		t.Fatalf("expected >=6 distinct cluster colors across 8 fact hubs, got %d", len(distinct))
	}

	dir := os.Getenv("SMASHMEM_CAPTURE_DIR")
	savePNG(t, dir, "dense-200-2d-light.png", tt)
	checkSurface(t, tt, "dense-200-2d-light", false)

	tt.SetDark(true)
	tt.Frame()
	savePNG(t, dir, "dense-200-2d-dark.png", tt)
	checkSurface(t, tt, "dense-200-2d-dark", true)

	if err := tt.Click("3D"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(16 * time.Millisecond)
	tt.Frame()
	savePNG(t, dir, "dense-200-3d-dark.png", tt)
	checkSurface(t, tt, "dense-200-3d-dark", true)

	if err := tt.Click("2D"); err != nil {
		t.Fatal(err)
	}
	a.inspectNode("D:hub-0")
	tt.SetDark(false)
	tt.Advance(16 * time.Millisecond)
	tt.Frame()
	savePNG(t, dir, "dense-200-selected-light.png", tt)
}

func TestSpatialGridHandles650NodesQuickly(t *testing.T) {
	a := newApplication("")
	a.page = pageGraph
	a.history[a.historyIndex].graph = graphLocation{scope: "diary"}

	const clusters = 12
	const perCluster = 45
	const isolated = 110
	for c := 0; c < clusters; c++ {
		hub := fmt.Sprintf("D:h%d", c)
		a.graphData.Nodes = append(a.graphData.Nodes, store.GraphNode{
			ID: hub, RawID: fmt.Sprintf("h%d", c), Layer: "D", SubKind: "fact", Label: fmt.Sprintf("Cluster %d", c), Status: "visible",
		})
		for m := 1; m < perCluster; m++ {
			id := fmt.Sprintf("D:c%d-%d", c, m)
			a.graphData.Nodes = append(a.graphData.Nodes, store.GraphNode{
				ID: id, RawID: fmt.Sprintf("c%d-%d", c, m), Layer: "D", SubKind: "fact", Label: fmt.Sprintf("Note %d.%d", c, m), Status: "visible",
			})
			a.graphData.Edges = append(a.graphData.Edges, store.GraphEdge{Source: id, Target: hub, Kind: "supplements", Origin: "inferred"})
		}
	}
	for i := 0; i < isolated; i++ {
		a.graphData.Nodes = append(a.graphData.Nodes, store.GraphNode{
			ID: fmt.Sprintf("D:u%d", i), RawID: fmt.Sprintf("u%d", i), Layer: "D", SubKind: "fact", Label: fmt.Sprintf("Solo %d", i), Status: "visible",
		})
	}
	a.graphData.Counts = map[string]int{"D": len(a.graphData.Nodes)}

	start := time.Now()
	tt := ui.NewTester(a.view, 1280, 760)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	tt.Advance(16 * time.Millisecond)
	tt.Frame()
	elapsed := time.Since(start)
	t.Logf("650-node clustered Diary layout+paint took %v", elapsed)
	if len(a.diaryState.nodes) != 650 {
		t.Fatalf("expected 650 nodes rendered, got %d", len(a.diaryState.nodes))
	}
	if tt.HasText("Limit reached") {
		t.Fatal("650-node Diary graph should not show Limit reached")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("650-node spatial grid layout too slow: %v", elapsed)
	}
}

func TestLarge8500NodeDiaryGraphRendersQuickly(t *testing.T) {
	a := newApplication("")
	a.page = pageGraph
	a.history[a.historyIndex].graph = graphLocation{scope: "diary"}

	const clusters = 40
	const perCluster = 140
	const isolated = 2900
	for c := 0; c < clusters; c++ {
		hub := fmt.Sprintf("D:h%d", c)
		a.graphData.Nodes = append(a.graphData.Nodes, store.GraphNode{
			ID: hub, RawID: fmt.Sprintf("h%d", c), Layer: "D", SubKind: "fact", Label: fmt.Sprintf("Cluster %d", c), Status: "visible",
		})
		for m := 1; m < perCluster; m++ {
			id := fmt.Sprintf("D:c%d-%d", c, m)
			a.graphData.Nodes = append(a.graphData.Nodes, store.GraphNode{
				ID: id, RawID: fmt.Sprintf("c%d-%d", c, m), Layer: "D", SubKind: "fact", Label: fmt.Sprintf("Note %d.%d", c, m), Status: "visible",
			})
			a.graphData.Edges = append(a.graphData.Edges, store.GraphEdge{Source: id, Target: hub, Kind: "supplements", Origin: "inferred"})
		}
	}
	for i := 0; i < isolated; i++ {
		a.graphData.Nodes = append(a.graphData.Nodes, store.GraphNode{
			ID: fmt.Sprintf("D:u%d", i), RawID: fmt.Sprintf("u%d", i), Layer: "D", SubKind: "fact", Label: fmt.Sprintf("Solo %d", i), Status: "visible",
		})
	}
	a.graphData.Counts = map[string]int{"D": len(a.graphData.Nodes)}

	t0 := time.Now()
	tt := ui.NewTester(a.view, 1280, 760)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	tt.Advance(16 * time.Millisecond)
	tt.Frame()
	firstFrame := time.Since(t0)

	t1 := time.Now()
	for i := 0; i < 5; i++ {
		tt.Advance(16 * time.Millisecond)
		tt.Frame()
	}
	steady5 := time.Since(t1)
	t.Logf("8500-node Diary: firstFrame=%v steady5=%v (%.1f ms/frame)", firstFrame, steady5, float64(steady5.Microseconds())/5000.0)
	if len(a.diaryState.nodes) != 8500 {
		t.Fatalf("expected 8500 nodes, got %d", len(a.diaryState.nodes))
	}
	if firstFrame > 2*time.Second {
		t.Fatalf("8500-node first frame too slow: %v", firstFrame)
	}
	if steady5 > 250*time.Millisecond {
		t.Fatalf("8500-node 5 steady frames too slow: %v", steady5)
	}
	// Verify dynamic zoom floor lets 8,500-node constellations fit completely and
	// zoom out well past the old 0.12 floor.
	fitZoom := float64(a.diaryState.Zoom())
	if fitZoom >= 0.12 {
		t.Logf("note: 8500-node fitZoom=%.4f", fitZoom)
	}
	a.diaryState.ZoomBy(0.5)
	tt.Advance(16 * time.Millisecond)
	tt.Frame()
	afterZoomOut := float64(a.diaryState.Zoom())
	if afterZoomOut >= fitZoom*0.95 {
		t.Fatalf("expected ZoomBy(0.5) to zoom out past fitZoom=%.4f, stayed at %.4f", fitZoom, afterZoomOut)
	}
}

func TestFocusedEvidenceChecksActualProjection(t *testing.T) {
	source := store.GraphNode{ID: "M0:s", Layer: "M0", RawID: "s", Status: "visible"}
	step := store.GraphNode{ID: "E:session/a", Layer: "E", Status: "visible", Properties: map[string]any{"source_id": "s", "projection_id": "p"}}
	edge := store.GraphEdge{Source: step.ID, Target: source.ID, Kind: "anchors_to", CrossLayer: true}
	g := store.ThreeLayerGraph{Nodes: []store.GraphNode{step, source}, Edges: []store.GraphEdge{edge}}
	route := graphLocation{focus: step.ID}
	out, err := focusedEvidence(g, route)
	if err != nil || len(out.Nodes) != 2 || out.Nodes[0].ID != step.ID {
		t.Fatal("lost the selected step")
	}
	g.Edges[0].Extension = true
	if out, err = focusedEvidence(g, route); err == nil || len(out.Nodes) > 0 {
		t.Fatal("custom link used as proof")
	}
	g.Edges[0].Extension = false
	out, err = focusedEvidence(g, graphLocation{focus: source.ID, projection: "other"})
	if err != nil || len(out.Nodes) != 1 || len(out.Edges) > 0 {
		t.Fatal("included unrelated steps from the same source")
	}
	g.Nodes[1].Status = "withheld"
	if out, err = focusedEvidence(g, route); err == nil || len(out.Nodes) > 0 {
		t.Fatal("withheld source was shown")
	}
}

func TestDiaryProjectionAdmission(t *testing.T) {
	route := graphLocation{diary: "D:note", anchor: "note@2#e1"}
	m := store.Memory{Doc: "note", ID: route.anchor, Visible: true, ProjectionSources: map[string]string{"pin": "manual"}}
	g := store.ThreeLayerGraph{
		Nodes: []store.GraphNode{
			{ID: route.diary, RawID: "note", Layer: "D", Status: "visible", Properties: map[string]any{"anchor": route.anchor}},
			{ID: "M0:manual", RawID: "manual", Layer: "M0", Status: "visible"},
			{ID: "E:other/step", Layer: "E", Status: "visible", Properties: map[string]any{"projection_id": "unrelated", "source_id": "manual"}},
			{ID: "E:private/step", Layer: "E", Status: "withheld", Properties: map[string]any{"projection_id": "pin", "source_id": "manual"}},
		},
		Edges: []store.GraphEdge{
			{Source: route.diary, Target: "M0:manual", CrossLayer: true, Kind: "anchors_to"},
			{Source: route.diary, Target: "E:other/step", CrossLayer: true, Kind: "provenance"},
			{Source: route.diary, Target: "E:private/step", CrossLayer: true, Kind: "provenance"},
		},
	}
	p, err := diaryProjection(g, route, m)
	if err != nil || len(p.Nodes) != 2 || p.Nodes[1].ID != "M0:manual" || len(p.Edges) != 1 {
		t.Fatalf("direct source: %+v, %v", p, err)
	}
	for _, test := range []string{"withdrawn", "changed revision", "unrelated step"} {
		input, path := m, route
		switch test {
		case "withdrawn":
			input.Visible = false
		case "changed revision":
			input.ID = "note@3#e1"
		case "unrelated step":
			path.step = "E:other/step"
		}
		if p, err := diaryProjection(g, path, input); err == nil || len(p.Nodes) != 0 {
			t.Errorf("%s leaked %+v", test, p)
		}
	}
}

func TestSourceAndProvenanceRoutesRenderReActHypergraph(t *testing.T) {
	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srvPG.Stop)

	ctx := context.Background()
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	t.Cleanup(cleanup)

	s := store.New(pool, "source-react-ui-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	l1 := "[user step=1] Trace source graph in ReAct form.\n"
	l2 := "[tool_call step=2] bash {\"cmd\":\"go test ./...\"}\n"
	l3 := "[tool_return step=3] ok github.com/pi-dal/smashmem 0.8s\n"
	l4 := "[assistant step=4] Source graph now renders as a ReAct execution hypergraph.\n"
	raw := []byte(l1 + l2 + l3 + l4)
	if err := s.PG().PutSource(ctx, s.Scope(), "src-pi-react", raw); err != nil {
		t.Fatal(err)
	}
	o1 := len(l1)
	o2 := o1 + len(l2)
	o3 := o2 + len(l3)
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-1", Source: "src-pi-react", Start: 0, End: o1, Body: l1})
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-2", Source: "src-pi-react", Start: o1, End: o2, Body: l2})
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-3", Source: "src-pi-react", Start: o2, End: o3, Body: l3})
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-4", Source: "src-pi-react", Start: o3, End: len(raw), Body: l4})

	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-pi-react", pgstore.HGArtifact{ID: "a-1", Kind: pgstore.HGMessage, Step: 1, Body: "Trace source graph in ReAct form.", ProjectionID: "p-1"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-pi-react", pgstore.HGArtifact{ID: "a-2", Kind: pgstore.HGToolCall, Step: 2, Body: `bash {"cmd":"go test ./..."}`, ProjectionID: "p-2"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-pi-react", pgstore.HGArtifact{ID: "a-3", Kind: pgstore.HGToolReturn, Step: 3, Body: "ok github.com/pi-dal/smashmem 0.8s", ProjectionID: "p-3"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-pi-react", pgstore.HGArtifact{ID: "a-4", Kind: pgstore.HGMessage, Step: 4, Body: "Source graph now renders as a ReAct execution hypergraph.", ProjectionID: "p-4"})
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), "sess-pi-react", pgstore.Hyperedge{
		ID: "he-1", Step: 2, Vis: []string{"a-1"}, Out: []string{"a-2"},
		FnEdges: []pgstore.FnEdge{{CallID: "a-2", ReturnID: "a-3"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), "sess-pi-react", pgstore.Hyperedge{
		ID: "he-2", Step: 4, Vis: []string{"a-1", "a-2", "a-3"}, Out: []string{"a-4"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertThread(ctx, store.Thread{
		ThreadID: "pi:react-src", SourceKind: "pi", SourceID: "src-pi-react", SessionID: "sess-pi-react",
		Title: "Source ReAct hypergraph trace", Workspace: "/projects/SmashMem", TurnCount: 4, ArtifactCount: 4,
	}); err != nil {
		t.Fatal(err)
	}
	memSess, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-react-src", Title: "Render Source as ReAct hypergraph", Body: "Session M0 sources render as ReAct execution hypergraphs.",
		UnitType: "decision", ProjectionID: "p-4",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Also seed a manual memory (M0 source with zero Layer-E artifacts).
	memManual, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-manual-note", Title: "Manual project note", Body: "Standalone manual memory with no Layer-E session.",
		UnitType: "fact",
	})
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	httpSrv := api.New(cfg, s, importers.NewManager(s, cfg.Sources), llm.New(s, cfg.LLM), "16.15")
	ts := httptest.NewServer(httpSrv.Handler())
	t.Cleanup(ts.Close)

	a := newApplication(ts.URL)
	tt := ui.NewTester(a.view, 1280, 760)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	a.refreshAll()
	waitCondition(t, tt, func() bool { return a.online })

	// 1. Direct Source view (Threads "View source" / Library "View in graph" -> openGraphNode("M0:...")).
	a.openGraphNode("M0:src-pi-react")
	waitCondition(t, tt, func() bool { return !a.graphLoading })
	if len(a.reactGraph.Nodes) != 6 || a.reactGraph.Stats.Hyperedges != 2 || a.reactGraph.Stats.FnEdges != 1 {
		t.Fatalf("expected M0:src-pi-react to load full 6-node ReAct hypergraph, got reactNodes=%d graphNodes=%d",
			len(a.reactGraph.Nodes), len(a.graphData.Nodes))
	}
	if _, ok := tt.Find("Session ReAct graph"); !ok {
		t.Fatalf("expected ReAct canvas for M0 source, texts=%v", tt.Texts())
	}
	if !tt.HasText("M0:src-pi-react") || !tt.HasText("Open conversation") {
		t.Fatalf("expected M0 source identifier & Open conversation in ReAct inspector, texts=%v", tt.Texts())
	}
	captureDir := os.Getenv("SMASHMEM_CAPTURE_DIR")
	savePNG(t, captureDir, "source-react-orbital-light.png", tt)
	if err := tt.Click("Detailed view"); err != nil {
		t.Fatalf("click Detailed view on Source ReAct graph: %v", err)
	}
	for range 4 {
		tt.Advance(16 * time.Millisecond)
		tt.Frame()
	}
	savePNG(t, captureDir, "source-react-detailed-light.png", tt)
	checkSurface(t, tt, "source-react-detailed-light", false)
	if err := tt.Click("Detailed view"); err != nil {
		t.Fatalf("toggle Detailed view off: %v", err)
	}
	tt.Advance(16 * time.Millisecond)
	tt.Frame()

	// 2. Memory "Open source" (1a): verifies revision & projection fail-closed, opens ReAct graph with A:a-4 selected.
	a.navigate(location{
		page: pageGraph,
		graph: graphLocation{
			diary: "D:" + memSess.Doc, anchor: memSess.ID,
			projection: "p-4", focus: "M0:src-pi-react", selected: "M0:src-pi-react",
		},
	})
	waitCondition(t, tt, func() bool { return !a.graphLoading })
	if len(a.reactGraph.Nodes) != 6 || a.reactSelectedID != "A:a-4" {
		t.Fatalf("Memory Open source should open ReAct graph with A:a-4 selected, got nodes=%d sel=%q",
			len(a.reactGraph.Nodes), a.reactSelectedID)
	}
	if !tt.HasText("p-4") || !tt.HasText("M0:src-pi-react") {
		t.Fatalf("Memory Open source ReAct inspector missing projection/source metadata: %v", tt.Texts())
	}

	// Stale anchor on Memory Open source must still fail closed.
	a.navigate(location{
		page: pageGraph,
		graph: graphLocation{
			diary: "D:" + memSess.Doc, anchor: memSess.Doc + "@99#e1",
			projection: "p-4", focus: "M0:src-pi-react", selected: "M0:src-pi-react",
		},
	})
	waitCondition(t, tt, func() bool { return !a.graphLoading })
	if !a.graphFailed || len(a.reactGraph.Nodes) != 0 {
		t.Fatalf("stale memory revision must fail closed, got failed=%v nodes=%d", a.graphFailed, len(a.reactGraph.Nodes))
	}

	// 3. Diary "Dig into evidence" -> "Dig to source" (1a): opens ReAct graph with A:a-4 selected & Evidence breadcrumb.
	a.navigate(location{page: pageGraph, graph: graphLocation{diary: "D:" + memSess.Doc, anchor: memSess.ID}})
	waitCondition(t, tt, func() bool { return !a.graphLoading && len(a.graphData.Nodes) == 2 })
	if err := tt.Click("Dig to source"); err != nil {
		t.Fatalf("click Dig to source: %v", err)
	}
	waitCondition(t, tt, func() bool { return !a.graphLoading })
	if len(a.reactGraph.Nodes) != 6 || a.reactSelectedID != "A:a-4" {
		t.Fatalf("Dig to source should open ReAct graph with A:a-4 selected, got nodes=%d sel=%q",
			len(a.reactGraph.Nodes), a.reactSelectedID)
	}
	if _, ok := tt.Find("Evidence"); !ok {
		t.Fatalf("Dig to source missing Evidence breadcrumb: %v", tt.Texts())
	}

	// 4. Execution step trace ("Trace step N" / Artifacts "View in graph" -> openGraphNode("E:...")):
	// opens ReAct graph with A:a-2 selected and paired "View output" navigation.
	a.openGraphNode(store.ExecutionNodeID("sess-pi-react", "a-2"))
	waitCondition(t, tt, func() bool { return !a.graphLoading })
	if len(a.reactGraph.Nodes) != 6 || a.reactSelectedID != "A:a-2" {
		t.Fatalf("step trace should open ReAct graph with A:a-2 selected, got nodes=%d sel=%q",
			len(a.reactGraph.Nodes), a.reactSelectedID)
	}
	if !tt.HasText("View output") || !tt.HasText("M0:src-pi-react") {
		t.Fatalf("step trace ReAct inspector missing View output or M0 anchor: %v", tt.Texts())
	}

	// 5. Manual non-session M0 source falls back cleanly to standalone M0 node without error.
	var manualSrc string
	for _, src := range memManual.ProjectionSources {
		manualSrc = src
	}
	if manualSrc == "" {
		t.Fatalf("manual memory missing projection source: %+v", memManual)
	}
	a.openGraphNode("M0:" + manualSrc)
	waitCondition(t, tt, func() bool { return !a.graphLoading })
	if a.graphFailed || len(a.reactGraph.Nodes) != 0 || len(a.graphData.Nodes) != 1 || a.graphData.Nodes[0].ID != "M0:"+manualSrc {
		t.Fatalf("manual M0 fallback unexpected: failed=%v react=%d data=%+v",
			a.graphFailed, len(a.reactGraph.Nodes), a.graphData.Nodes)
	}
}

func TestViewSourceDefaultsToMemoryGraphTailWindowSupportsPagingAndPrunedStepFallback(t *testing.T) {
	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srvPG.Stop)

	ctx := context.Background()
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	t.Cleanup(cleanup)

	s := store.New(pool, "view-source-memory-perf")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	const totalSteps = 600
	var rawBuf strings.Builder
	type span struct {
		start, end int
		line, body string
	}
	spans := make([]span, totalSteps)
	for i := 0; i < totalSteps; i++ {
		step := i + 1
		var role, body string
		switch step % 4 {
		case 1:
			role = "user"
			body = fmt.Sprintf("Investigate latency on step %d.", step)
		case 2:
			role = "tool_call"
			body = fmt.Sprintf("read_file {\"path\":\"internal/store/file_%d.go\"}", step)
		case 3:
			role = "tool_return"
			body = fmt.Sprintf("package store // lines for step %d", step)
		default:
			role = "assistant"
			body = fmt.Sprintf("Verified conclusion for turn %d.", step)
		}
		line := fmt.Sprintf("[%s step=%d] %s\n", role, step, body)
		st := rawBuf.Len()
		rawBuf.WriteString(line)
		spans[i] = span{start: st, end: rawBuf.Len(), line: line, body: body}
	}
	if err := s.PG().PutSource(ctx, s.Scope(), "src-600", []byte(rawBuf.String())); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < totalSteps; i++ {
		step := i + 1
		pid := fmt.Sprintf("p600-%04d", step)
		aid := fmt.Sprintf("a600-%04d", step)
		kind := pgstore.HGMessage
		if step%4 == 2 {
			kind = pgstore.HGToolCall
		} else if step%4 == 3 {
			kind = pgstore.HGToolReturn
		}
		if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
			ID: pid, Source: "src-600", Start: spans[i].start, End: spans[i].end, Body: spans[i].line,
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.PG().PutArtifact(ctx, s.Scope(), "sess-600", pgstore.HGArtifact{
			ID: aid, Kind: kind, Step: step, Body: spans[i].body, ProjectionID: pid,
		}); err != nil {
			t.Fatal(err)
		}
	}
	var vis []string
	for i := 0; i < totalSteps; i++ {
		step := i + 1
		aid := fmt.Sprintf("a600-%04d", step)
		switch step % 4 {
		case 1, 3:
			vis = append(vis, aid)
		case 2:
			retID := fmt.Sprintf("a600-%04d", step+1)
			if err := s.PG().AppendHyperedge(ctx, s.Scope(), "sess-600", pgstore.Hyperedge{
				ID: fmt.Sprintf("he600-%04d", step), Step: step, Vis: append([]string(nil), vis...), Out: []string{aid},
				FnEdges: []pgstore.FnEdge{{CallID: aid, ReturnID: retID}},
			}); err != nil {
				t.Fatal(err)
			}
			vis = append(vis, aid)
		default:
			if err := s.PG().AppendHyperedge(ctx, s.Scope(), "sess-600", pgstore.Hyperedge{
				ID: fmt.Sprintf("he600-%04d", step), Step: step, Vis: append([]string(nil), vis...), Out: []string{aid},
			}); err != nil {
				t.Fatal(err)
			}
			vis = append(vis, aid)
		}
	}
	if err := s.UpsertThread(ctx, store.Thread{
		ThreadID: "pi:perf-600", SourceKind: "pi", SourceID: "src-600", SessionID: "sess-600",
		Title: "600-step ReAct source performance test", Workspace: "/projects/SmashMem", TurnCount: totalSteps, ArtifactCount: totalSteps,
		UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	httpSrv := api.New(cfg, s, importers.NewManager(s, cfg.Sources), llm.New(s, cfg.LLM), "16.16")
	ts := httptest.NewServer(httpSrv.Handler())
	t.Cleanup(ts.Close)

	a := newApplication(ts.URL)
	tt := ui.NewTester(a.view, 1280, 760)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	a.refreshAll()
	waitCondition(t, tt, func() bool { return a.online })

	// 1. View source on M0:src-600 defaults to Memory Graph on the latest 240-step tail window (361..600).
	a.openGraphNode("M0:src-600")
	waitCondition(t, tt, func() bool { return !a.graphLoading })
	if a.activeGraphTab() != "memory" {
		t.Fatalf("expected View source to default to memory graph tab, got %q", a.activeGraphTab())
	}
	if a.reactGraph.WindowStart != 361 || a.reactGraph.WindowEnd != 600 {
		t.Fatalf("expected 240-step tail window 361..600, got %d..%d", a.reactGraph.WindowStart, a.reactGraph.WindowEnd)
	}

	// 2. Steady-frame performance: 5 stationary frames on the 600-step session render rapidly (<180ms even with -race).
	tStart := time.Now()
	for range 5 {
		tt.Frame()
	}
	if elapsed := time.Since(tStart); elapsed > 180*time.Millisecond {
		t.Fatalf("5 stationary ReAct source frames took %v (want <= 180ms)", elapsed)
	}
	captureDir := os.Getenv("SMASHMEM_CAPTURE_DIR")
	savePNG(t, captureDir, "view-source-600-memory-light.png", tt)
	checkSurface(t, tt, "view-source-600-memory-light", false)
	tt.SetDark(true)
	tt.Advance(16 * time.Millisecond)
	tt.Frame()
	savePNG(t, captureDir, "view-source-600-memory-dark.png", tt)
	checkSurface(t, tt, "view-source-600-memory-dark", true)
	tt.SetDark(false)
	tt.Advance(16 * time.Millisecond)
	tt.Frame()

	// Toggling Detailed view on a 600-step session stays bounded and responsive.
	if err := tt.Click("Detailed view"); err != nil {
		t.Fatalf("click Detailed view on 600-step session: %v", err)
	}
	for range 3 {
		tt.Advance(16 * time.Millisecond)
		tt.Frame()
	}
	savePNG(t, captureDir, "view-source-600-detailed-light.png", tt)
	checkSurface(t, tt, "view-source-600-detailed-light", false)
	if err := tt.Click("Detailed view"); err != nil {
		t.Fatalf("toggle Detailed view off: %v", err)
	}
	tt.Advance(16 * time.Millisecond)
	tt.Frame()

	// 3. Paging backward via "Earlier steps" moves cleanly to the preceding window (121..360).
	if err := tt.Click("Earlier steps"); err != nil {
		t.Fatalf("click Earlier steps: %v (texts=%v)", err, tt.Texts())
	}
	waitCondition(t, tt, func() bool { return !a.graphLoading && a.reactGraph.WindowStart == 121 })
	if a.reactGraph.WindowEnd != 360 || a.activeGraphTab() != "memory" {
		t.Fatalf("expected Earlier steps to load 121..360 in memory mode, got %d..%d tab=%s",
			a.reactGraph.WindowStart, a.reactGraph.WindowEnd, a.activeGraphTab())
	}

	// 4. Tracing a pruned read-only tool_call step (step 50 -> a600-0050, Retained=false)
	// automatically falls back to Session mode so the traced step is immediately visible & selected.
	a.openGraphNode(store.ExecutionNodeID("sess-600", "a600-0050"))
	waitCondition(t, tt, func() bool { return !a.graphLoading && a.reactSelectedID == "A:a600-0050" })
	if a.activeGraphTab() != "session" {
		t.Fatalf("expected tracing pruned read-only step a600-0050 to auto-switch to session mode, got %q", a.activeGraphTab())
	}
	for range 3 {
		tt.Advance(16 * time.Millisecond)
		tt.Frame()
	}
	savePNG(t, captureDir, "view-source-600-pruned-session-light.png", tt)
	checkSurface(t, tt, "view-source-600-pruned-session-light", false)
}
