package main

import (
	"fmt"
	"strings"

	"github.com/AstraFoundry/design/packages/mygo/sunbeam"
	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components"
	"github.com/oneo-me/onevra/source/components/graph"
	"github.com/oneo-me/onevra/source/icons/lucide"
	"github.com/pi-dal/smashmem/internal/store"
)

const (
	graphLayered = iota
	graphForce
)

func (a *application) viewThreeLayerGraph(c *ui.Context, p deskColors) {
	if !a.graphLocation().overview {
		a.viewDiaryGraph(c, p)
		return
	}
	ui.Row(c).Fill().MinWidth(0).MinHeight(0).AlignItems(ui.Stretch).Background(p.GraphCanvas).Children(func() {
		// Canvas and inspector share the same semantic palette.
		ui.Column(c).Grow(1).MinWidth(0).FillHeight().MinHeight(0).Background(p.GraphCanvas).Children(func() {
			// Floating calm top pill toolbar
			ui.Row(c).FillWidth().Wrap().Padding(20, 16, 10, 16).AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(10).Children(func() {
				quietButton(c, p, lucide.Network(), "Diary graph", func() { a.selectPage(pageGraph) })
				sunbeam.Segmented(c, &a.graphMode, "3-Layer", "Force").Label("Graph layout").Shrink(0)

				ui.Row(c).AlignItems(ui.Center).Gap(5).Shrink(0).Children(func() {
					a.graphLayerChip(c, p, "D", fmt.Sprintf("D %d", a.graphData.Counts["D"]), p.LayerD, a.showD, func() {
						a.showD = !a.showD
						a.refreshCurrentPage()
					})
					a.graphLayerChip(c, p, "E", fmt.Sprintf("E %d", a.graphData.Counts["E"]), p.LayerE, a.showE, func() {
						a.showE = !a.showE
						a.refreshCurrentPage()
					})
					a.graphLayerChip(c, p, "M0", fmt.Sprintf("M0 %d", a.graphData.Counts["M0"]), p.LayerM0, a.showM0, func() {
						a.showM0 = !a.showM0
						a.refreshCurrentPage()
					})
					a.graphLayerChip(c, p, "OV", fmt.Sprintf("OV %d", a.graphData.Counts["OVERLAY"]), p.LayerOV, a.showOverlays, func() {
						a.showOverlays = !a.showOverlays
						a.refreshCurrentPage()
					})
				})

				ui.Row(c).AlignItems(ui.Center).Gap(6).Shrink(0).Children(func() {
					ui.Row(c).Width(148).Children(func() {
						components.TextBox(c, &a.graphSearch, components.TextBoxOptions{LeadingIcon: lucide.Search()}).
							Placeholder("Filter...").Radius(999).OnSubmit(func() { a.refreshCurrentPage() })
					})
					if a.graphMode == graphForce && len(a.graphData.Nodes) > 0 {
						quietButton(c, p, lucide.Maximize(), "Fit graph", a.forceState.Fit)
					}
					quietButton(c, p, lucide.Shield(), "Audit", func() { a.runAnalyzer("drift_audit", "") })
				})
			})

			// Interactive Stage: Custom Bezier Three-Layer Painter OR Force Network
			ui.Box(c).Grow(1).FillWidth().MinHeight(0).Padding(4, 16, 12, 16).Children(func() {
				if a.graphMode == graphForce {
					a.renderNetwork(c, p, &a.forceState, false)
				} else {
					a.renderBezierThreeLayerCanvas(c, p)
				}
			})

			// Quiet bottom status strip
			ui.Row(c).FillWidth().Wrap().Gap(6).Padding(8, 20, 12, 20).Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
				ui.Text(c, fmt.Sprintf("%d nodes   %d edges   %d edge types   %d overlays",
					len(a.graphData.Nodes), len(a.graphData.Edges), len(a.graphData.EdgeTypes), len(a.graphData.Overlays))).
					FontSize(12).TextColor(p.Tertiary)
				if len(a.highlightNodes) > 0 {
					quietButton(c, p, nil, "Clear Backtrace", func() {
						a.highlightNodes = map[string]bool{}
						a.analysisResult = nil
					})
				}
			})
		})

		// Right Monochrome Provenance & Extensibility Inspector (340px)
		ui.Column(c).Width(310).Shrink(0).FillHeight().MinHeight(0).Background(p.Card).BorderWidth(0, 0, 0, 1).BorderColor(p.Border).Children(func() {
			components.ScrollView(c, components.ScrollViewOptions{}).Fill().Children(func() {
				a.renderGraphInspector(c, p)
			})
		})
	})
}

func (a *application) graphLayerChip(c *ui.Context, p deskColors, key, label string, dotColor ui.Color, active bool, fn func()) {
	bg := p.Card.Alpha(0.5)
	fg := p.Tertiary
	border := p.Border
	if active {
		bg = p.Card
		fg = p.Ink
		border = p.BorderStrong
	}
	ui.Row(c.Key("chip-"+key)).AlignItems(ui.Center).Gap(5).Padding(6, 8).Radius(999).Shrink(0).
		Background(bg).Border(1, border).Cursor(ui.CursorPointer).OnClick(fn).Children(func() {
		dot := dotColor
		if !active {
			dot = p.Tertiary.Alpha(0.4)
		}
		ui.Box(c).Size(6, 6).Radius(999).Background(dot).Shrink(0)
		ui.Text(c, label).FontSize(12).FontWeight(500).TextColor(fg).SingleLine()
	})
}

// renderBezierThreeLayerCanvas paints the real 3-Layer + Overlays graph using MyGo's Painter
// with smooth cubic Bezier cross-layer provenance edges and clickable hit-tested node pills.
func (a *application) renderBezierThreeLayerCanvas(c *ui.Context, p deskColors) {
	if len(a.graphData.Nodes) == 0 {
		ui.Column(c).Fill().AlignItems(ui.Center).Justify(ui.Center).Gap(10).Children(func() {
			sectionTitle(c, p, "Three-Layer Graph")
			ui.Text(c, "Import sessions from pi, codex, claude code, or agy to populate M0, E, and D.").FontSize(13).TextColor(p.Muted)
			primaryButton(c, p, "Sync Agent Sessions", func() { a.runImport("all") })
		})
		return
	}

	board := ui.Box(c.Key("smash-3l-canvas")).Fill().Clip().Radius(14).
		Background(p.GraphCanvas).Border(1, p.Border).Cursor(ui.CursorPointer)

	board.HandleInput(func(e ui.InputEvent) bool {
		switch e.Kind {
		case ui.InputPointerMove:
			hit := a.hitTestCanvas(e.X, e.Y)
			if hit != a.hoveredNodeID {
				a.hoveredNodeID = hit
				return true
			}
		case ui.InputPointerDown:
			if hit := a.hitTestCanvas(e.X, e.Y); hit != "" {
				a.inspectNode(hit)
				return true
			}
		}
		return false
	})

	board.Draw(func(paint *ui.Painter, r ui.Rect) {
		a.paintThreeLayerCanvas(paint, r, p)
	})
}

func (a *application) hitTestCanvas(x, y float32) string {
	for _, hb := range a.hitBoxes {
		if x >= hb.rect.X && x <= hb.rect.X+hb.rect.W && y >= hb.rect.Y && y <= hb.rect.Y+hb.rect.H {
			return hb.id
		}
	}
	return ""
}

func (a *application) paintThreeLayerCanvas(paint *ui.Painter, r ui.Rect, p deskColors) {
	type laneSpec struct {
		key   string
		title string
		color ui.Color
		nodes []store.GraphNode
	}
	order := []laneSpec{
		{key: "D", title: "Memories · D", color: p.LayerD},
		{key: "E", title: "Execution · E", color: p.LayerE},
		{key: "M0", title: "Sources · M0", color: p.LayerM0},
		{key: "OVERLAY", title: "Overlays", color: p.LayerOV},
	}
	var lanes []laneSpec
	for _, ls := range order {
		if (ls.key == "D" && !a.showD) || (ls.key == "E" && !a.showE) || (ls.key == "M0" && !a.showM0) || (ls.key == "OVERLAY" && !a.showOverlays) {
			continue
		}
		for _, n := range a.graphData.Nodes {
			if n.Layer == ls.key {
				ls.nodes = append(ls.nodes, n)
			}
		}
		lanes = append(lanes, ls)
	}
	if len(lanes) == 0 {
		return
	}

	// A fine registration grid belongs to the diagram, never to the reader.
	for y := r.Y + 12; y < r.Y+r.H; y += 24 {
		for x := r.X + 12; x < r.X+r.W; x += 24 {
			paint.Fill(ui.Rect{X: x, Y: y, W: 1.5, H: 1.5}, p.GraphDot, .75)
		}
	}
	// Compute positions for every visible node in its swimlane
	padX := float32(28)
	padY := float32(18)
	usableH := max(float32(200), r.H-padY*2)
	laneH := usableH / float32(len(lanes))
	usableW := max(float32(300), r.W-padX*2)

	nodeRects := map[string]ui.Rect{}
	nodeMap := map[string]store.GraphNode{}
	hitBoxes := make([]canvasHitBox, 0, len(a.graphData.Nodes))

	for li, ls := range lanes {
		ly := r.Y + padY + float32(li)*laneH
		// Subtle horizontal swimlane rule
		if li > 0 {
			paint.Line(r.X+padX, ly, r.X+r.W-padX, ly, 0.5, p.Border)
		}

		nCount := len(ls.nodes)
		if nCount == 0 {
			continue
		}
		visibleN := min(nCount, 5, max(1, int(usableW/132)))
		// Keep the inspected item on the canvas when there are more nodes than slots.
		for i := visibleN; i < nCount; i++ {
			if ls.nodes[i].ID == a.selectedNodeID {
				ls.nodes[visibleN-1], ls.nodes[i] = ls.nodes[i], ls.nodes[visibleN-1]
				break
			}
		}
		gap := float32(14)
		cardW := min(float32(236), (usableW-gap*float32(visibleN-1))/float32(visibleN))
		cardH := min(float32(58), max(float32(46), laneH-46))
		totalW := cardW*float32(visibleN) + gap*float32(visibleN-1)
		startX := r.X + padX + (usableW-totalW)*0.5
		cardY := ly + 30 + (laneH-36-cardH)*0.45

		for ni := 0; ni < visibleN; ni++ {
			n := ls.nodes[ni]
			rect := ui.Rect{
				X: startX + float32(ni)*(cardW+gap),
				Y: cardY,
				W: cardW,
				H: cardH,
			}
			nodeRects[n.ID] = rect
			nodeMap[n.ID] = n
			// Local coordinates relative to board origin for OnInput hit-testing
			hitBoxes = append(hitBoxes, canvasHitBox{
				id:   n.ID,
				rect: ui.Rect{X: rect.X - r.X, Y: rect.Y - r.Y, W: rect.W, H: rect.H},
			})
		}
	}
	a.hitBoxes = hitBoxes

	// 1. Draw smooth cubic Bezier edges FIRST (underneath nodes)
	hasFocus := len(a.highlightNodes) > 0
	for _, e := range a.graphData.Edges {
		sr, ok1 := nodeRects[e.Source]
		dr, ok2 := nodeRects[e.Target]
		if !ok1 || !ok2 {
			continue
		}
		sx, sy := sr.X+sr.W*0.5, sr.Y+sr.H*0.5
		dx, dy := dr.X+dr.W*0.5, dr.Y+dr.H*0.5
		// Anchor on top/bottom edges for cross-layer curves, left/right for same-layer curves
		if sy < dy-10 {
			sy = sr.Y + sr.H
			dy = dr.Y
		} else if sy > dy+10 {
			sy = sr.Y
			dy = dr.Y + dr.H
		} else if sx < dx {
			sx = sr.X + sr.W
			dx = dr.X
		} else {
			sx = sr.X
			dx = dr.X + dr.W
		}

		edgeCol := p.Muted.Alpha(0.32)
		width := float32(1.1)
		if e.PropagatesClosure {
			edgeCol = p.LayerD.Alpha(0.55)
			width = 1.4
		} else if e.CrossLayer {
			edgeCol = p.LayerE.Alpha(0.48)
		}
		relatedToSelected := e.Source == a.selectedNodeID || e.Target == a.selectedNodeID
		inHighlight := a.highlightNodes[e.Source] && a.highlightNodes[e.Target]
		if inHighlight {
			edgeCol = p.Ok
			width = 2.0
		} else if relatedToSelected {
			edgeCol = p.Ink.Alpha(0.85)
			width = 1.7
		} else if hasFocus {
			edgeCol = edgeCol.Alpha(0.14)
		}

		var path ui.Path
		path.MoveTo(sx, sy)
		if sy != dy {
			dySpan := dy - sy
			if dySpan < 0 {
				dySpan = -dySpan
			}
			// Multi-lane skip edges (e.g. OVERLAY -> D) sweep cleanly outside node cards along the outer edge
			if dySpan > laneH*1.5 {
				bowX := r.X + 8
				if sx+dx > r.X*2+r.W {
					bowX = r.X + r.W - 8
				}
				path.CubeTo(bowX, sy+(dy-sy)*0.25, bowX, sy+(dy-sy)*0.75, dx, dy)
			} else {
				midY := (sy + dy) * 0.5
				path.CubeTo(sx, midY, dx, midY, dx, dy)
			}
		} else {
			arcY := sy - 24
			path.QuadTo((sx+dx)*0.5, arcY, dx, dy)
		}
		paint.StrokePath(&path, width, edgeCol)
	}

	// 2. Paint lane captions on top of edges with clean canvas backing so curves never cross text
	for li, ls := range lanes {
		ly := r.Y + padY + float32(li)*laneH
		pillW := float32(len(ls.title))*6.6 + 12
		paint.Fill(ui.Rect{X: r.X + padX - 4, Y: ly + 8, W: pillW, H: 18}, p.GraphCanvas.Alpha(0.92), 4)
		paint.Text(r.X+padX, ly+11, ls.title, 12, ls.color)
		if len(ls.nodes) == 0 {
			paint.Text(r.X+padX, ly+laneH*0.52, "No nodes in this layer", 12, p.Tertiary)
		}
	}

	// 3. Draw crisp rounded Node cards on top of edges
	for _, ls := range lanes {
		for _, n := range ls.nodes {
			rect, ok := nodeRects[n.ID]
			if !ok {
				continue
			}
			selected := n.ID == a.selectedNodeID
			hovered := n.ID == a.hoveredNodeID
			highlighted := a.highlightNodes[n.ID]

			bg := p.GraphNodeBG
			borderCol := p.BorderStrong
			borderW := float32(1)
			if hovered {
				bg = p.CardHover
			}
			if n.Status == "withheld" {
				borderCol = p.Warn
				borderW = 1.2
			}
			if highlighted {
				borderCol = p.Ok
				borderW = 1.6
			}
			if selected {
				borderCol = p.Ink
				borderW = 2
			}
			alpha := float32(1.0)
			if hasFocus && !highlighted && !selected {
				alpha = 0.65
			}

			paint.Fill(rect, bg.Alpha(alpha), 10)
			paint.Stroke(rect, borderCol.Alpha(alpha), 10, borderW)

			// Layer semantic indicator dot
			dotCol := ls.color
			if n.Status == "withheld" {
				dotCol = p.Warn
			}
			paint.Fill(ui.Rect{X: rect.X + 12, Y: rect.Y + 15, W: 7, H: 7}, dotCol.Alpha(alpha), 3.5)

			// Title & quiet subtitle
			paint.Clip(rect, 10, func() {
				for i, line := range []string{n.Label, n.Subtitle} {
					size, ink := float32(12.5), p.Ink
					if i == 1 {
						size, ink = 12, p.Muted
					}
					text := strings.Join(strings.Fields(line), " ")
					runes := []rune(text)
					for len(runes) > 0 {
						w, _ := paint.MeasureText(10000, ui.Span{Text: text, Size: size})
						if w <= rect.W-34 {
							break
						}
						runes = runes[:min(len(runes)-1, int(float32(len(runes))*(rect.W-34)/w))]
						text = string(runes) + "…"
					}
					paint.Text(rect.X+26, rect.Y+12+float32(i*18), text, size, ink.Alpha(alpha))
				}
			})
		}
	}
}

func (a *application) renderNetwork(c *ui.Context, p deskColors, state *graph.State, diary bool) {
	data := graph.Data{
		Nodes: make([]graph.Node, 0, len(a.graphData.Nodes)),
		Edges: make([]graph.Edge, 0, len(a.graphData.Edges)),
	}
	// At overview scale label hubs and the active node. Leaf labels
	// reappear on hover or zoom, and full titles stay in the inspector.
	degree := map[string]int{}
	if diary && len(a.graphData.Nodes) > 12 && state.Zoom() < 0.65 {
		for _, e := range a.graphData.Edges {
			degree[e.Source]++
			degree[e.Target]++
		}
	}
	for _, n := range a.graphData.Nodes {
		col := p.LayerM0
		switch n.Layer {
		case "D":
			col = p.LayerD
		case "E":
			col = p.LayerE
		case "OVERLAY":
			col = p.LayerOV
		}
		if n.Status == "withheld" {
			col = p.Warn
		}
		if a.highlightNodes[n.ID] {
			col = p.Ok
		}
		var size float32
		if diary {
			col, size = diaryNodeStyle(p, n, n.ID == a.selectedNodeID)
			if len(degree) > 0 && degree[n.ID] <= 1 && n.ID != a.selectedNodeID && n.ID != state.Hovered() {
				n.Label = ""
				size = 12
			}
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
	if diary && len(data.Nodes) > 12 {
		forces = graph.Forces{Repel: -500, Collision: 39}
	}
	frame := ui.Column(c).Fill().Clip().Radius(14).Background(p.GraphCanvas).Border(1, p.Border)
	if diary && len(data.Nodes) <= 3 {
		frame.Padding(48, 32)
	}
	frame.Children(func() {
		label := "SmashMem Three-Layer Force Graph"
		if diary {
			label = "Diary network"
		}
		canvas := graph.View(c, state, data, graph.Options{
			Label:     label,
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
				if diary {
					a.dig(id)
				} else if strings.HasPrefix(id, "D:") {
					a.runAnalyzer("backtrace", id)
				}
			},
		})
		if diary {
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
		}
	})
}

func (a *application) renderGraphInspector(c *ui.Context, p deskColors) {
	ui.Column(c).FillWidth().Padding(22, 20).Gap(16).Children(func() {
		var sel *store.GraphNode
		for i := range a.graphData.Nodes {
			if a.graphData.Nodes[i].ID == a.selectedNodeID {
				sel = &a.graphData.Nodes[i]
				break
			}
		}

		if sel != nil {
			ui.Column(c).FillWidth().Gap(8).Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
					softTag(c, p, sel.Layer, sel.Layer+" · "+sel.SubKind)
					if sel.Status == "withheld" {
						softTag(c, p, "warn", "Withheld")
					} else if sel.Layer == "OVERLAY" {
						softTag(c, p, "neutral", "Overlay")
					} else {
						softTag(c, p, "ok", "Visible_T")
					}
				})
				sectionTitle(c, p, sel.Label)
				ui.Text(c, sel.ID).FontSize(12).TextColor(p.Tertiary).Selectable()
				ui.Text(c, sel.Subtitle).FontSize(12.5).TextColor(p.Muted)
				if sel.Status == "withheld" {
					ui.Text(c, sel.Reason).FontSize(12).TextColor(p.Warn)
				}
				if anchor, _ := sel.Properties["anchor"].(string); anchor != "" && sel.Layer == "D" && sel.Status == "visible" {
					ui.Row(c).Children(func() {
						quietButton(c, p, lucide.BookOpen(), "Open memory", func() { a.navigate(location{page: pageMemories, memory: &store.Memory{Doc: sel.RawID, ID: anchor}}) })
					})
				}
				if pid, _ := sel.Properties["projection_id"].(string); pid != "" {
					ui.Text(c, pid).FontSize(12).TextColor(p.Tertiary).Selectable()
					if digest, _ := sel.Properties["digest"].(string); len(digest) >= 12 {
						ui.Text(c, fmt.Sprintf("Bytes %v–%v · SHA-256 %s", sel.Properties["byte_start"], sel.Properties["byte_end"], digest[:12])).FontSize(12).TextColor(p.Muted).Selectable()
					}
				}
				if source, _ := sel.Properties["source_id"].(string); source != "" && sel.Layer == "E" && sel.Status == "visible" {
					ui.Row(c).Children(func() {
						quietButton(c, p, lucide.BookOpen(), "Open source", func() { a.openGraphNode("M0:" + source) })
					})
				}
				if thread, _ := sel.Properties["thread_id"].(string); thread != "" && sel.Status == "visible" {
					ui.Row(c).Children(func() {
						quietButton(c, p, lucide.MessagesSquare(), "Open conversation", func() {
							a.navigate(location{page: pageThreads, thread: &store.Thread{ThreadID: thread, Title: sel.Label}})
						})
					})
				}

				ui.Row(c).FillWidth().Wrap().Gap(6).Padding(6, 0, 0, 0).Children(func() {
					if sel.Layer == "D" {
						primaryButton(c, p, "Backtrace", func() { a.runAnalyzer("backtrace", sel.ID) })
						quietButton(c, p, nil, "Cl_T", func() { a.runClosureCheck(sel.RawID) })
					}
					if sel.Layer != "OVERLAY" {
						quietButton(c, p, nil, "Blast", func() { a.runAnalyzer("blast_radius", sel.ID) })
					}
				})
			})

			// Connected cross-layer lineage edges
			var related []store.GraphEdge
			for _, e := range a.graphData.Edges {
				if e.Source == sel.ID || e.Target == sel.ID {
					related = append(related, e)
				}
			}
			ui.Column(c).FillWidth().Gap(6).Padding(12, 0, 0, 0).BorderWidth(0.5, 0, 0, 0).BorderColor(p.Border).Children(func() {
				ui.Text(c, fmt.Sprintf("Lineage & Connections (%d)", len(related))).FontSize(12).FontWeight(500).TextColor(p.Muted)
				for i, e := range related {
					if i >= 8 {
						break
					}
					other := e.Target
					dir := "→"
					if e.Target == sel.ID {
						other = e.Source
						dir = "←"
					}
					ui.Row(c.Key(e.ID)).FillWidth().Padding(7, 10).Radius(8).Background(p.Card).Border(1, p.Border).
						Justify(ui.SpaceBetween).AlignItems(ui.Center).Gap(6).Cursor(ui.CursorPointer).
						OnClick(func() { a.inspectNode(other) }).Children(func() {
						ui.Text(c, dir+" "+other).FontSize(12).TextColor(p.Ink).SingleLine().Ellipsis("…").Grow(1)
						softTag(c, p, "type", e.Kind)
					})
				}
			})
		} else {
			sectionTitle(c, p, "Graph Inspector")
			ui.Text(c, "Click any node on the Three-Layer canvas to inspect its provenance chain from D through E down to M0.").FontSize(13).TextColor(p.Muted)
		}

		if a.analysisResult != nil {
			surface(c, p).Children(func() {
				ui.Text(c, "Analyzer · "+a.analysisResult.Analyzer).FontSize(12).FontWeight(600).TextColor(p.Ok)
				ui.Text(c, a.analysisResult.Summary).FontSize(12.5).TextColor(p.Ink).Selectable()
			})
		}

		a.dependencySummary(c, p)

		// Quick Graph Extensibility controls
		ui.Column(c).FillWidth().Gap(8).Padding(12, 0, 0, 0).BorderWidth(0.5, 0, 0, 0).BorderColor(p.Border).Children(func() {
			ui.Text(c, "Extend Graph").FontSize(12).FontWeight(500).TextColor(p.Muted)
			ui.Row(c).FillWidth().Gap(6).Children(func() {
				components.TextBox(c, &a.newEdgeName, components.TextBoxOptions{}).Placeholder("New edge type...").Grow(1)
				quietButton(c, p, nil, "Add", func() {
					name := strings.TrimSpace(a.newEdgeName)
					if name == "" {
						return
					}
					a.submitAction("POST", "/api/v1/graph/edge-types", store.EdgeTypeDef{Name: name, Description: "Custom edge", Color: "#93A8F8", Directed: true}, nil, func() {
						a.newEdgeName = ""
						a.noticeMsg = "Added edge type " + name
						a.refreshCurrentPage()
					})
				})
			})
			ui.Row(c).FillWidth().Gap(6).Children(func() {
				components.TextBox(c, &a.newOverlayName, components.TextBoxOptions{}).Placeholder("New overlay...").Grow(1)
				quietButton(c, p, nil, "Add", func() {
					name := strings.TrimSpace(a.newOverlayName)
					if name == "" {
						return
					}
					a.submitAction("POST", "/api/v1/graph/overlays", store.OverlayDef{OverlayID: strings.ToLower(name), Name: name, Kind: "custom", Enabled: true, Color: "#BFA8F6"}, nil, func() {
						a.newOverlayName = ""
						a.noticeMsg = "Created overlay " + name
						a.refreshCurrentPage()
					})
				})
			})
		})
	})
}

func clipRunes(s string, maxLen int) string {
	rs := []rune(s)
	if len(rs) <= maxLen {
		return s
	}
	if maxLen <= 1 {
		return "…"
	}
	return string(rs[:maxLen-1]) + "…"
}
