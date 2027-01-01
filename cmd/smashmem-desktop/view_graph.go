package main

import (
	"fmt"
	"math"

	"github.com/AstraFoundry/design/packages/mygo/sunbeam"
	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/icons/lucide"
	"github.com/pi-dal/smashmem/internal/store"
)

func (a *application) activeGraphHighlights() (map[string]bool, string) {
	if a.analysisResult != nil && len(a.analysisResult.HighlightNodes) > 0 {
		set := make(map[string]bool, len(a.analysisResult.HighlightNodes)+1)
		for _, id := range a.analysisResult.HighlightNodes {
			set[id] = true
		}
		if a.selectedNodeID != "" {
			set[a.selectedNodeID] = true
		}
		label := "Analysis"
		switch a.analysisResult.Analyzer {
		case "backtrace":
			label = "Backtrace"
		case "blast_radius":
			label = "Impact"
		case "rewound_contrasts":
			label = "Contrasts"
		}
		return set, label
	}
	if a.closureResult != nil && len(a.closureResult.Withheld) == 0 && len(a.closureResult.Closure.Nodes) > 0 {
		set := make(map[string]bool, len(a.closureResult.Closure.Nodes)+1)
		for _, n := range a.closureResult.Closure.Nodes {
			set["D:"+n.Anchor.Doc] = true
		}
		if a.selectedNodeID != "" {
			set[a.selectedNodeID] = true
		}
		return set, "Dependencies"
	}
	if a.selectedNodeID != "" && len(a.graphData.Nodes) > 2 {
		set := map[string]bool{a.selectedNodeID: true}
		for _, e := range a.graphData.Edges {
			if e.Source == a.selectedNodeID {
				set[e.Target] = true
			} else if e.Target == a.selectedNodeID {
				set[e.Source] = true
			}
		}
		return set, ""
	}
	return nil, ""
}

func styleGraphStage(frame ui.Element, p deskColors, is3D bool) ui.Element {
	canvasBg := p.Canvas.Mix(p.Sidebar, 0.55)
	dotCol := p.Canvas.Mix(p.Ink, 0.14)
	return frame.Clip().Radius(sunbeam.Radius3XL).Background(canvasBg).Border(1, p.Border).Draw(func(pt *ui.Painter, r ui.Rect) {
		if is3D {
			// In 3D mode, the perspective ground plane and reference plates provide
			// spatial grounding; keep the outer backdrop calm without competing flat dots.
			return
		}
		const step float32 = 24
		const dot float32 = 2
		for y := r.Y + 12; y < r.Y+r.H-8; y += step {
			for x := r.X + 12; x < r.X+r.W-8; x += step {
				pt.Fill(ui.Rect{X: x - dot/2, Y: y - dot/2, W: dot, H: dot}, dotCol, dot/2)
			}
		}
	})
}

func (a *application) renderNetwork(c *ui.Context, p deskColors, route graphLocation, state *clusterGraphState) {
	highlights, highlightKind := a.activeGraphHighlights()
	matchedHighlights := 0
	if highlightKind != "" && len(highlights) > 0 {
		for i := range a.graphData.Nodes {
			if highlights[a.graphData.Nodes[i].ID] {
				matchedHighlights++
			}
		}
	}

	state.sync(c, p, route, a.graphData, a.selectedNodeID, highlights, a.graph3D, c.Theme().Dark, a.graphPreserveViewport)
	a.graphPreserveViewport = false

	frame := styleGraphStage(ui.Box(c).Fill(), p, a.graph3D)
	frame.Children(func() {
		canvas := ui.Box(c.Key("smashmem.graph.canvas")).Fill().Focusable().Role(ui.RoleImage).Label("Diary network").Cursor(state.cursor())
		if !canvas.Hovered() && state.gesture == geGestureNone {
			state.hovered = -1
		}
		state.nav.Handle(c, canvas, state.handleNavigate, func(ev ui.InputEvent) bool {
			if ev.Kind == ui.InputKeyDown && ev.Mods == 0 {
				switch ev.Key {
				case ui.KeyEqual:
					state.ZoomBy(1.25)
					return true
				case ui.KeyMinus:
					state.ZoomBy(0.8)
					return true
				case ui.Key0:
					state.Fit()
					return true
				case ui.KeyRight, ui.KeyDown:
					if len(a.graphData.Nodes) > 0 {
						idx := 0
						for i, n := range a.graphData.Nodes {
							if n.ID == a.selectedNodeID {
								idx = (i + 1) % len(a.graphData.Nodes)
								break
							}
						}
						a.inspectNode(a.graphData.Nodes[idx].ID)
						return true
					}
				case ui.KeyLeft, ui.KeyUp:
					if len(a.graphData.Nodes) > 0 {
						idx := len(a.graphData.Nodes) - 1
						for i, n := range a.graphData.Nodes {
							if n.ID == a.selectedNodeID {
								idx = (i - 1 + len(a.graphData.Nodes)) % len(a.graphData.Nodes)
								break
							}
						}
						a.inspectNode(a.graphData.Nodes[idx].ID)
						return true
					}
				case ui.KeyEnter:
					if a.selectedNodeID != "" {
						a.dig(a.selectedNodeID)
						return true
					}
				}
			}
			return state.handleInput(ev, func(id string) {
				a.inspectNode(id)
			}, func(id string) {
				a.inspectNode(id)
				a.dig(id)
			})
		})
		canvas.Draw(func(pt *ui.Painter, r ui.Rect) {
			state.draw(pt, r, p)
		})

		a.graphCanvasLegend(c, p, route, state, matchedHighlights, highlightKind)
		a.graphCanvasProgress(c, p)
		a.graphCanvasStatus(c, p, route, state)
		a.graphCanvasHUD(c, p, state)
	})
}

func (a *application) graphCanvasLegend(c *ui.Context, p deskColors, route graphLocation, state *clusterGraphState, matchedHighlights int, highlightKind string) {
	type legendEntry struct {
		label string
		color ui.Color
	}
	var items []legendEntry
	if route.root() {
		if a.isSessionGraph() {
			present := map[string]bool{}
			for _, n := range a.graphData.Nodes {
				present[n.SubKind] = true
			}
			for _, spec := range []struct {
				key, label string
				color      ui.Color
			}{
				{"pi", "Pi", diaryKindColor(p, "M0", "pi")},
				{"claude", "Claude", diaryKindColor(p, "M0", "claude")},
				{"codex", "Codex", diaryKindColor(p, "M0", "codex")},
				{"agy", "Antigravity", diaryKindColor(p, "M0", "agy")},
				{"atif", "ATIF", diaryKindColor(p, "M0", "atif")},
			} {
				if present[spec.key] {
					items = append(items, legendEntry{label: spec.label, color: spec.color})
				}
			}
		} else if state.ClusterCount() > 1 {
			// Community owns node color on clustered Diary graphs: show top
			// cluster tints instead of repeating a single "Fact" subkind.
			maxLegend := 4
			if (a.graphExpanding || a.graphExpandErr != "") && (state.width == 0 || state.width < 680) {
				maxLegend = 2
			}
			for i := range state.clusters {
				cl := &state.clusters[i]
				if cl.layer == "ISOLATED" || len(cl.members) < 2 {
					continue
				}
				items = append(items, legendEntry{
					label: firstSingleLine(cl.label, 14),
					color: cl.color,
				})
				if len(items) == maxLegend {
					break
				}
			}
		} else {
			present := map[string]bool{}
			for _, n := range a.graphData.Nodes {
				kind := n.SubKind
				if kind != "decision" && kind != "insight" && kind != "procedure" {
					kind = "fact"
				}
				present[kind] = true
			}
			for _, spec := range []struct {
				key, label string
				color      ui.Color
			}{
				{"decision", "Decision", diaryKindColor(p, "D", "decision")},
				{"insight", "Insight", diaryKindColor(p, "D", "insight")},
				{"procedure", "Procedure", diaryKindColor(p, "D", "procedure")},
				{"fact", "Fact", diaryKindColor(p, "D", "fact")},
			} {
				if present[spec.key] {
					items = append(items, legendEntry{label: spec.label, color: spec.color})
				}
			}
		}
	} else {
		present := map[string]bool{}
		for _, n := range a.graphData.Nodes {
			present[n.Layer] = true
		}
		for _, spec := range []struct {
			layer, label string
			color        ui.Color
		}{
			{"D", "D · Diary", projectionLayerColor(p, "D")},
			{"E", "E · Step", projectionLayerColor(p, "E")},
			{"M0", "M0 · Source", projectionLayerColor(p, "M0")},
		} {
			if present[spec.layer] {
				items = append(items, legendEntry{label: spec.label, color: spec.color})
			}
		}
	}
	if len(items) == 0 && (highlightKind == "" || matchedHighlights == 0) {
		return
	}
	ui.Row(c).Absolute().Top(12).Left(12).PassThrough().
		AlignItems(ui.Center).Gap(12).Padding(6, 12).Radius(12).
		Background(p.Card.Alpha(0.90)).Border(1, p.Border).Children(func() {
		for _, item := range items {
			ui.Row(c).AlignItems(ui.Center).Gap(5).Children(func() {
				ui.Box(c).Size(7, 7).Radius(4).Background(item.color).Shrink(0)
				ui.Text(c, item.label).FontSize(12).TextColor(p.Muted).SingleLine()
			})
		}
		if highlightKind != "" && matchedHighlights > 0 {
			ui.Box(c).Size(1, 12).Background(p.Border)
			ui.Row(c).AlignItems(ui.Center).Gap(5).Children(func() {
				ui.Text(c, highlightKind).FontSize(12).FontWeight(500).TextColor(p.Ink).SingleLine()
				ui.Text(c, fmt.Sprint(matchedHighlights)).Font("JetBrains Mono").FontSize(12).TextColor(p.Muted).SingleLine()
			})
		}
		if state.hasInferred(a.graphData.Edges) {
			ui.Box(c).Size(1, 12).Background(p.Border)
			ui.Text(c, "--- inferred").Font("JetBrains Mono").FontSize(12).TextColor(p.Muted).SingleLine()
		}
	})
}

func (a *application) graphCanvasProgress(c *ui.Context, p deskColors) {
	if !a.graphExpanding && a.graphExpandErr == "" {
		return
	}
	hasRecovery := a.graphExpandErr != ""
	pill := ui.Row(c.Key("graph-canvas-progress")).Absolute().Top(12).Right(12).
		AlignItems(ui.Center).Gap(8).Padding(5, 10).Radius(12).
		Background(p.Card.Alpha(0.94)).Border(1, p.Border)
	if !hasRecovery {
		pill.PassThrough()
	}
	pill.Children(func() {
		if a.graphExpanding {
			sunbeam.Spinner(c).Label("Loading full graph")
			ui.Text(c, "Loading full graph…").FontSize(12).TextColor(p.Muted).SingleLine()
			return
		}
		ui.Text(c, "Partial graph").FontSize(12).TextColor(p.Warn).SingleLine()
		retryBtn := ui.ButtonBase(c.Key("graph-retry-full")).Height(22).Padding(0, 8).Radius(11).
			Center().Focusable().Cursor(ui.CursorPointer).Label("Retry full").
			OnClick(a.retryGraphFullLoad)
		sunbeam.Face(c, retryBtn).Children(func() {
			ui.Text(c, "Retry full").FontSize(11.5).FontWeight(500).TextColor(p.Ink).SingleLine()
		})
	})
}

func (a *application) graphCanvasStatus(c *ui.Context, p deskColors, route graphLocation, state *clusterGraphState) {
	hoveredID := state.Hovered()
	var hovered *store.GraphNode
	if hoveredID != "" {
		if n, ok := state.lookupRawNode(a.graphData.Nodes, hoveredID); ok {
			hovered = &n
		} else {
			for i := range a.graphData.Nodes {
				if a.graphData.Nodes[i].ID == hoveredID {
					hovered = &a.graphData.Nodes[i]
					break
				}
			}
		}
	}
	ui.Row(c.Key("graph-canvas-status")).Absolute().Bottom(12).Left(12).PassThrough().
		AlignItems(ui.Center).Gap(8).Padding(6, 12).Radius(12).
		Background(p.Card.Alpha(0.92)).Border(1, p.Border).Children(func() {
		if hovered != nil {
			col, _ := diaryNodeStyleForRoute(p, route, *hovered, hovered.ID == a.selectedNodeID)
			ui.Box(c).Size(7, 7).Radius(4).Background(col).Shrink(0)
			ui.Text(c, hovered.Label).FontSize(12).FontWeight(500).TextColor(p.Ink).SingleLine().Ellipsis("…").MaxWidth(220)
			ui.Text(c, hovered.Layer).Font("JetBrains Mono").FontSize(12).TextColor(p.Muted).SingleLine()
			return
		}
		count := len(a.graphData.Nodes)
		unit := "nodes"
		if route.root() {
			if a.isSessionGraph() {
				unit = "sessions"
				if count == 1 {
					unit = "session"
				}
			} else {
				unit = "entries"
				if count == 1 {
					unit = "entry"
				}
			}
		}
		link := "links"
		if len(a.graphData.Edges) == 1 {
			link = "link"
		}
		stats := fmt.Sprintf("%d\u00A0%s  ·  %d\u00A0%s", count, unit, len(a.graphData.Edges), link)
		if route.root() && state.ClusterCount() > 1 {
			if state.width > 0 && state.width < 520 {
				stats = fmt.Sprintf("%d\u00A0%s  ·  %d\u00A0clusters", count, unit, state.ClusterCount())
			} else {
				stats += fmt.Sprintf("  ·  %d\u00A0clusters", state.ClusterCount())
			}
		}
		if a.graphData.Counts["D"] >= 10000 || a.graphData.Counts["E"] >= 2000 || a.graphData.Counts["M0"] >= 2000 {
			stats += "  ·  Limit reached"
		}
		ui.Text(c, stats).FontSize(12).TextColor(p.Muted).SingleLine()
	})
}

// graphDimSegmented renders a compact 32px Sunbeam Well + Raised Thumb
// segmented control for 2D / 3D switching with equal-width segments.
func (a *application) graphDimSegmented(c *ui.Context, p deskColors) {
	selected := 0
	if a.graph3D {
		selected = 1
	}
	const (
		segW  float32 = 36
		segH  float32 = 26
		inset float32 = 3
	)
	track := ui.Row(c.Key("graph-dim-switch")).Padding(inset).Gap(inset).Radius(segH/2 + inset).
		AlignItems(ui.Center).Shrink(0).Label("Graph dimension")
	sunbeam.Well(c, track)
	track.Children(func() {
		x := track.AnimateTo("dim-thumb", float32(selected)*(segW+inset), ui.Animation{
			Spring: ui.SpringOptions{Duration: sunbeam.DurationIndicator, Bounce: 0.2},
		})
		thumb := ui.Box(c).Width(segW).Height(segH).Radius(segH / 2).
			Absolute().Left(inset + x).Top(inset).PassThrough()
		sunbeam.Thumb(c, thumb)

		for i, label := range []string{"2D", "3D"} {
			active := i == selected
			ink := p.Muted
			if active {
				ink = p.Ink
			}
			is3D := i == 1
			ui.ButtonBase(c.Key("dim-" + label)).Width(segW).Height(segH).Radius(segH / 2).
				Center().ZIndex(1).Cursor(ui.CursorPointer).
				OnClick(func() { a.graph3D = is3D }).
				Children(func() {
					ui.Text(c, label).FontSize(12).FontWeight(500).TextColor(ink).SingleLine()
				})
		}
	})
}

// Floating canvas controls use Sunbeam's raised material with concentric
// corners: 32px pills (radius 16) inside a 6px inset give an outer radius of 22.
func (a *application) graphCanvasHUD(c *ui.Context, p deskColors, state *clusterGraphState) {
	hud := ui.Row(c.Key("graph-canvas-hud")).Absolute().Bottom(12).Right(12).
		AlignItems(ui.Center).Padding(6).Gap(6)
	sunbeam.PanelSurface(c, hud).Gradient(p.Card, p.Canvas, 180).Border(1, p.Border).Radius(22).TextColor(p.Ink).
		Children(func() {
			sunbeam.Layer(sunbeam.Raised, func() {
				a.graphDimSegmented(c, p)
				if !a.graph3D && len(a.graphData.Nodes) > 2 && (state.width == 0 || state.width >= 520) {
					zoomOutBtn := ui.ButtonBase(c.Key("graph-hud-zoom-out")).Size(28, 28).Radius(14).Center().Shrink(0).
						Label("Zoom out").Tooltip("Zoom out").Cursor(ui.CursorPointer).OnClick(func() { state.ZoomBy(0.72) })
					sunbeam.Face(c, zoomOutBtn).Children(func() {
						ui.Icon(c, lucide.Minus()).Size(13, 13).TextColor(p.Ink)
					})
					if z := state.Zoom(); z > 0 {
						pct := float64(z) * 100
						label := fmt.Sprintf("%d%%", int(math.Round(pct)))
						if pct < 10 {
							label = fmt.Sprintf("%.1f%%", pct)
						}
						ui.Text(c, label).Font("JetBrains Mono").FontSize(12).TextColor(p.Muted).Padding(0, 2, 0, 2).SingleLine()
					}
					zoomInBtn := ui.ButtonBase(c.Key("graph-hud-zoom-in")).Size(28, 28).Radius(14).Center().Shrink(0).
						Label("Zoom in").Tooltip("Zoom in").Cursor(ui.CursorPointer).OnClick(func() { state.ZoomBy(1.38) })
					sunbeam.Face(c, zoomInBtn).Children(func() {
						ui.Icon(c, lucide.Plus()).Size(13, 13).TextColor(p.Ink)
					})
				}
				quietButton(c, p, lucide.Maximize(), "Fit graph", state.Fit)
				refresh := ui.ButtonBase(c.Key("graph-hud-refresh")).Size(32, 32).Radius(16).Center().Shrink(0).
					Label("Refresh graph").Tooltip("Refresh graph").Cursor(ui.CursorPointer).OnClick(a.refreshGraph)
				sunbeam.Face(c, refresh).Children(func() {
					ui.Icon(c, lucide.RefreshCw()).Size(14, 14).TextColor(p.Ink)
				})
			})
		})
}
