package main

import (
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
