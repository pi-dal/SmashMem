package main

import (
	"os"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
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

func TestDiaryGraphAutoFallsBackToZeroDollarSessions(t *testing.T) {
	a := newApplication("")
	a.page = pageGraph
	a.graphData = store.ThreeLayerGraph{
		Layers: []string{"M0"},
		Counts: map[string]int{"D": 0, "E": 0, "M0": 4},
		Nodes: []store.GraphNode{
			{ID: "M0:s1", RawID: "s1", Layer: "M0", SubKind: "pi", Label: "Redesign Graph page", Subtitle: "pi · SmashMem · 14 turns", Status: "visible", Properties: map[string]any{"cluster_key": "SmashMem", "thread_id": "pi:1", "workspace": "/Users/dev/SmashMem"}},
			{ID: "M0:s2", RawID: "s2", Layer: "M0", SubKind: "pi", Label: "Add boot splash", Subtitle: "pi · SmashMem · 8 turns", Status: "visible", Properties: map[string]any{"cluster_key": "SmashMem", "thread_id": "pi:2", "workspace": "/Users/dev/SmashMem"}},
			{ID: "M0:s3", RawID: "s3", Layer: "M0", SubKind: "codex", Label: "Lean4 closure proofs", Subtitle: "codex · SMASH · 20 turns", Status: "visible", Properties: map[string]any{"cluster_key": "SMASH", "thread_id": "codex:3", "workspace": "/Users/dev/SMASH"}},
			{ID: "M0:s4", RawID: "s4", Layer: "M0", SubKind: "agy", Label: "Benchmark BEAM 1M", Subtitle: "agy · SMASH · 11 turns", Status: "visible", Properties: map[string]any{"cluster_key": "SMASH", "thread_id": "agy:4", "workspace": "/Users/dev/SMASH"}},
		},
		Edges: []store.GraphEdge{
			{Source: "M0:s1", Target: "M0:s2", Kind: "continues"},
			{Source: "M0:s3", Target: "M0:s4", Kind: "continues"},
		},
	}

	tt := ui.NewTester(a.view, 1280, 760)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	tt.Advance(16 * time.Millisecond)
	tt.Frame()

	if !a.isSessionGraph() {
		t.Fatal("expected session graph mode when D=0 and M0>0")
	}
	if got := a.diaryState.ClusterCount(); got != 2 {
		t.Fatalf("expected 2 workspace clusters (SmashMem, SMASH), got %d", got)
	}
	if !tt.HasText("Session clusters") || !tt.HasText("2\u00A0clusters") {
		t.Fatalf("missing session cluster UI: %v", tt.Texts())
	}
	dir := os.Getenv("SMASHMEM_CAPTURE_DIR")
	savePNG(t, dir, "sessions-2d-light.png", tt)
	checkSurface(t, tt, "sessions-2d-light", false)

	if err := tt.Click("3D"); err != nil {
		t.Fatal(err)
	}
	tt.SetDark(true)
	tt.Advance(16 * time.Millisecond)
	tt.Frame()
	savePNG(t, dir, "sessions-3d-dark.png", tt)
	checkSurface(t, tt, "sessions-3d-dark", true)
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
