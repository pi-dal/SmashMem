package main

import (
	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components/graph"
)

func (a *application) renderNetwork(c *ui.Context, p deskColors, state *graph.State) {
	data := graph.Data{
		Nodes: make([]graph.Node, 0, len(a.graphData.Nodes)),
		Edges: make([]graph.Edge, 0, len(a.graphData.Edges)),
	}
	// At overview scale label hubs and the active node. Leaf labels
	// reappear on hover or zoom, and full titles stay in the inspector.
	degree := map[string]int{}
	if len(a.graphData.Nodes) > 12 && state.Zoom() < 0.65 {
		for _, e := range a.graphData.Edges {
			degree[e.Source]++
			degree[e.Target]++
		}
	}
	for _, n := range a.graphData.Nodes {
		col, size := diaryNodeStyle(p, n, n.ID == a.selectedNodeID)
		if len(degree) > 0 && degree[n.ID] <= 1 && n.ID != a.selectedNodeID && n.ID != state.Hovered() {
			n.Label = ""
			size = 12
		}
		data.Nodes = append(data.Nodes, graph.Node{
			Size:       size,
			ID:         n.ID,
			Label:      n.Label,
			Group:      n.Layer,
			Color:      col,
			LabelColor: p.Ink,
			Openable:   true,
		})
	}
	for _, e := range a.graphData.Edges {
		edgeCol := p.Muted
		if e.PropagatesClosure {
			edgeCol = p.LayerD
		} else if e.CrossLayer {
			edgeCol = p.LayerE
		}
		data.Edges = append(data.Edges, graph.Edge{
			Source: e.Source,
			Target: e.Target,
			Style:  graph.EdgeStyle{Color: edgeCol, Distance: 115, Width: 1.2, Opacity: 0.45},
		})
	}
	forces := graph.Forces{}
	if len(data.Nodes) > 12 {
		forces = graph.Forces{Repel: -500, Collision: 39}
	}
	frame := ui.Column(c).Fill().Clip().Radius(14).Background(p.GraphCanvas).Border(1, p.Border)
	if len(data.Nodes) <= 3 {
		frame.Padding(48, 32)
	}
	frame.Children(func() {
		canvas := graph.View(c, state, data, graph.Options{
			Label:     "Diary network",
			Forces:    forces,
			EmptyText: "No graph nodes loaded",
			Palette: &graph.Palette{
				Node:          p.LayerM0,
				NodeLabel:     p.Ink,
				Isolated:      p.Tertiary,
				IsolatedLabel: p.Muted,
				EdgeOpacity:   0.35,
				Background:    p.GraphCanvas,
			},
			Open: func(id string) {
				a.inspectNode(id)
				a.dig(id)
			},
		})
		canvas.ObserveInput(func(ev ui.InputEvent) {
			switch ev.Kind {
			case ui.InputPointerDown:
				if ev.Button == 0 {
					a.pressedGraphNode = state.Hovered()
				}
			case ui.InputPointerMove:
				if a.pressedGraphNode != state.Hovered() {
					a.pressedGraphNode = ""
				}
			case ui.InputPointerUp:
				if ev.Button == 0 && a.pressedGraphNode != "" && a.pressedGraphNode == state.Hovered() {
					a.inspectNode(a.pressedGraphNode)
				}
				a.pressedGraphNode = ""
			}
		})
	})
}
