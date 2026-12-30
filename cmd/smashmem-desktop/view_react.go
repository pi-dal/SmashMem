package main

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/AstraFoundry/design/packages/mygo/sunbeam"
	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components"
	"github.com/oneo-me/onevra/source/components/flow"
	"github.com/oneo-me/onevra/source/icons/lucide"
	"github.com/pi-dal/smashmem/internal/store"
)

func reactNodeIcon(kind string) *ui.SVG {
	switch kind {
	case "query":
		return lucide.MessageSquare()
	case "hyperedge":
		return lucide.Cpu()
	case "tool_call":
		return lucide.Wrench()
	case "turn_result":
		return lucide.Terminal()
	case "message":
		return lucide.Sparkles()
	case "checkpoint":
		return lucide.Layers()
	default:
		return lucide.FileText()
	}
}

func reactNodeAccent(p deskColors, kind string) ui.Color {
	switch kind {
	case "query":
		return p.Ink
	case "hyperedge":
		return p.LayerE
	case "tool_call":
		return p.Warn
	case "turn_result":
		return p.Ok
	case "message":
		return p.Link
	case "checkpoint":
		return p.LayerE.Mix(p.Warn, 0.5)
	default:
		return p.Muted
	}
}

func reactKindLabel(kind string) string {
	switch kind {
	case "query":
		return "Query"
	case "hyperedge":
		return "LLM Hyperedge"
	case "tool_call":
		return "Tool Call"
	case "turn_result":
		return "Turn Result"
	case "message":
		return "Message"
	case "checkpoint":
		return "Checkpoint"
	default:
		return kind
	}
}

func reactRetentionLabel(reason string) string {
	switch reason {
	case "diary_pinned":
		return "Pinned in Diary"
	case "checkpoint":
		return "Checkpoint"
	case "query":
		return "Task query"
	case "conclusion":
		return "Conclusion"
	case "action_evidence":
		return "Action evidence"
	case "error_evidence":
		return "Error evidence"
	case "pruned_read_only":
		return "Pruned · read-only"
	case "pruned_boilerplate":
		return "Pruned · boilerplate"
	default:
		return reason
	}
}

func (a *application) renderReActCanvas(c *ui.Context, p deskColors) {
	if a.graphDetailed {
		a.renderDetailedReActFlow(c, p)
		return
	}
	rg := a.reactGraph
	memoryMode := a.isMemoryFilterGraph()
	state := &a.reactState
	state.sync(c, p, rg, memoryMode, a.reactShowPruned, a.reactSelectedID, a.graph3D, c.Theme().Dark)

	frame := styleGraphStage(ui.Box(c).Fill(), p, a.graph3D)
	frame.Children(func() {
		canvas := ui.Box(c.Key("smashmem.react.canvas")).Fill().Role(ui.RoleImage).Label("Session ReAct graph").Cursor(state.cursor())
		if !canvas.Hovered() && state.gesture == geGestureNone {
			state.hovered = -1
		}
		state.nav.Handle(c, canvas, state.handleNavigate, func(ev ui.InputEvent) bool {
			return state.handleInput(ev, func(id string) {
				a.reactSelectedID = id
			})
		})
		canvas.Draw(func(pt *ui.Painter, r ui.Rect) {
			state.draw(pt, r, p)
		})

		// Quiet borderless status caption (Sunbeam: say it once, no box clutter).
		var stats string
		if memoryMode {
			stats = fmt.Sprintf("%d\u00A0retained  ·  %d\u00A0pruned", rg.Stats.Retained, rg.Stats.Pruned)
		} else {
			stats = fmt.Sprintf("Steps %d–%d of %d  ·  %d\u00A0LLM", rg.WindowStart, rg.WindowEnd, rg.TotalSteps, rg.Stats.Hyperedges)
		}
		if hid := state.Hovered(); hid != "" {
			for _, nd := range rg.Nodes {
				if nd.ID == hid {
					if nd.Body != "" {
						stats = fmt.Sprintf("#%d %s · %s", nd.Step, nd.Title, firstSingleLine(nd.Body, 48))
					} else {
						stats = fmt.Sprintf("%s · %s", nd.Title, nd.Subtitle)
					}
					break
				}
			}
		}
		ui.Text(c, stats).Absolute().Bottom(18).Left(18).PassThrough().
			FontSize(12).TextColor(p.Muted).SingleLine().Ellipsis("…").MaxWidth(320)

		// Single compact Sunbeam Raised Floating HUD at bottom-right.
		hud := ui.Row(c.Key("react-canvas-hud")).Absolute().Bottom(12).Right(12).
			AlignItems(ui.Center).Padding(6).Gap(6)
		sunbeam.PanelSurface(c, hud).Gradient(p.Card, p.Canvas, 180).Border(1, p.Border).Radius(22).TextColor(p.Ink).
			Children(func() {
				sunbeam.Layer(sunbeam.Raised, func() {
					a.graphDimSegmented(c, p)
					if memoryMode {
						label := "Show pruned"
						if a.reactShowPruned {
							label = "Hide pruned"
						}
						quietButton(c, p, nil, label, func() {
							a.reactShowPruned = !a.reactShowPruned
						})
					}
					if rg.WindowStart > 1 {
						quietButton(c, p, lucide.ChevronLeft(), "Prev", func() {
							a.openReActSession(a.activeGraphTab(), rg.Thread.ThreadID, max(0, rg.WindowStart-1-16))
						})
					}
					if rg.HasMore {
						quietButton(c, p, lucide.ChevronRight(), "Next", func() {
							a.openReActSession(a.activeGraphTab(), rg.Thread.ThreadID, rg.WindowEnd)
						})
					}
					quietButton(c, p, lucide.Maximize(), "Fit graph", state.Fit)
					refresh := ui.ButtonBase(c.Key("react-hud-refresh")).Size(32, 32).Radius(16).Center().Shrink(0).
						Label("Refresh graph").Tooltip("Refresh graph").Cursor(ui.CursorPointer).OnClick(a.refreshGraph)
					sunbeam.Face(c, refresh).Children(func() {
						ui.Icon(c, lucide.RefreshCw()).Size(14, 14).TextColor(p.Ink)
					})
				})
			})
	})
}

// renderDetailedReActFlow renders the structured card-based flow.View version
// of the Session / Memory ReAct hypergraph when the Detailed switch is enabled.
func (a *application) renderDetailedReActFlow(c *ui.Context, p deskColors) {
	rg := a.reactGraph
	memoryMode := a.isMemoryFilterGraph()
	hidePruned := memoryMode && !a.reactShowPruned

	included := make(map[string]bool, len(rg.Nodes))
	data := flow.Data{
		Nodes: make([]flow.Node, 0, len(rg.Nodes)),
		Edges: make([]flow.Edge, 0, len(rg.Edges)),
	}
	for _, nd := range rg.Nodes {
		if hidePruned && !nd.Retained {
			continue
		}
		included[nd.ID] = true
	}

	hasSel := a.reactSelectedID != "" && included[a.reactSelectedID]
	for _, nd := range rg.Nodes {
		if !included[nd.ID] {
			continue
		}
		nd := nd
		selected := nd.ID == a.reactSelectedID
		muted := memoryMode && !nd.Retained
		accent := reactNodeAccent(p, nd.Kind)
		var w, h float32
		switch nd.Kind {
		case "hyperedge":
			w, h = 128, 46
		case "checkpoint":
			w, h = 212, 74
		case "message":
			w, h = 224, 92
		default:
			w, h = 216, 86
		}
		data.Nodes = append(data.Nodes, flow.Node{
			ID:     nd.ID,
			Label:  nd.Title,
			Width:  w,
			Height: h,
			Muted:  muted,
			Content: func(c *ui.Context) {
				if nd.Kind == "hyperedge" {
					bg, border := p.Well, p.BorderStrong
					if selected {
						bg, border = p.Selected, p.Ink
					}
					ui.Row(c).Fill().Radius(23).Padding(0, 12).Gap(6).Center().
						Background(bg).Border(1.5, border).Children(func() {
						components.Icon(c, lucide.Cpu()).Size(14, 14).TextColor(accent)
						ui.Text(c, nd.Title).FontSize(12.5).FontWeight(600).TextColor(p.Ink).SingleLine()
						ui.Text(c, fmt.Sprintf("%d→%d", len(nd.VisIDs), len(nd.OutIDs))).Font("JetBrains Mono").FontSize(12).TextColor(p.Muted).SingleLine()
					})
					return
				}
				bg, border := p.Card, p.Border
				if nd.Kind == "checkpoint" {
					bg, border = p.Selected, p.BorderStrong
				}
				if selected {
					bg, border = p.Selected, p.Ink
				}
				ui.Column(c).Fill().Radius(12).Padding(10, 12).Gap(5).Clip().
					Background(bg).Border(1, border).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
						components.Icon(c, reactNodeIcon(nd.Kind)).Size(13, 13).TextColor(accent)
						ui.Text(c, nd.Title).FontSize(12).FontWeight(600).TextColor(p.Ink).SingleLine().Ellipsis("…").MinWidth(0).Grow(1)
						if len(nd.DiaryDocs) > 0 {
							ui.Row(c).Height(16).Padding(0, 5).Radius(8).Center().Background(p.Selected).Shrink(0).Children(func() {
								ui.Text(c, "D").Font("JetBrains Mono").FontSize(11).FontWeight(600).TextColor(p.Ink).SingleLine()
							})
						}
						if nd.Step > 0 {
							ui.Text(c, fmt.Sprintf("#%d", nd.Step)).Font("JetBrains Mono").FontSize(12).TextColor(p.Muted).SingleLine().Shrink(0)
						}
					})
					preview := strings.TrimSpace(nd.Body)
					if preview == "" {
						preview = nd.Subtitle
					}
					if nd.Kind == "tool_call" {
						ui.Text(c, preview).Font("JetBrains Mono").FontSize(12).LineHeight(1.35).MaxLines(2).Ellipsis("…").TextColor(p.Muted)
					} else {
						ui.Text(c, preview).FontSize(12).LineHeight(1.35).MaxLines(2).Ellipsis("…").TextColor(p.Muted)
					}
				})
			},
		})
	}

	for _, e := range rg.Edges {
		if !included[e.Source] || !included[e.Target] {
			continue
		}
		col := p.Ink.Alpha(0.42)
		width := float32(1.4)
		dashed := e.Dashed
		switch e.Kind {
		case "context_input":
			col, width = p.LayerE.Alpha(0.30), 1.15
		case "submitted_input":
			col, width = p.Ink.Alpha(0.46), 1.5
		case "generated_output":
			col, width = p.LayerE.Alpha(0.80), 1.7
		case "function":
			col, width = p.Warn, 1.85
		case "consumes_checkpoint":
			col, width = p.Ink.Alpha(0.82), 1.65
		case "history_anchor":
			col, width, dashed = p.Muted, 1.3, true
		}
		if hasSel {
			if e.Source == a.reactSelectedID || e.Target == a.reactSelectedID {
				if e.Kind == "context_input" || e.Kind == "submitted_input" {
					col = p.LayerE
				}
				width = max(width, 2.0)
			} else {
				col = col.Alpha(0.16)
			}
		}
		data.Edges = append(data.Edges, flow.Edge{
			Source: e.Source, Target: e.Target, Label: e.Label, Dashed: dashed, Color: col, Width: width,
		})
	}

	frame := styleGraphStage(ui.Box(c).Fill(), p, false)
	frame.Children(func() {
		ui.Box(c).Fill().Padding(16, 8, 56, 8).Children(func() {
			viewport := flow.View(c, &a.detailFlow, data, flow.Options{
				Label:     "Detailed ReAct graph",
				Direction: flow.TopToBottom,
				NodeGap:   24,
				RankGap:   48,
				Selected:  a.reactSelectedID,
				Select:    func(id string) { a.reactSelectedID = id },
			})
			if len(data.Nodes) > 0 && a.detailFlow.Ready() {
				b := viewport.LayoutBounds()
				key := fmt.Sprintf("react:%s:%s:%v:%d:%d:%.0fx%.0f", rg.Thread.ThreadID, a.activeGraphTab(), a.reactShowPruned, rg.WindowStart, len(data.Nodes), b.W, b.H)
				if a.detailCameraKey != key && b.W > 0 && b.H > 0 {
					a.detailCameraKey = key
					a.detailFlow.Fit()
					c.AnimationFrame()
				}
			}
		})

		var stats string
		if memoryMode {
			stats = fmt.Sprintf("%d\u00A0retained  ·  %d\u00A0pruned", rg.Stats.Retained, rg.Stats.Pruned)
		} else {
			stats = fmt.Sprintf("Steps %d–%d of %d  ·  %d\u00A0LLM", rg.WindowStart, rg.WindowEnd, rg.TotalSteps, rg.Stats.Hyperedges)
		}
		ui.Text(c, stats).Absolute().Bottom(18).Left(18).PassThrough().FontSize(12).TextColor(p.Muted).SingleLine()

		hud := ui.Row(c.Key("react-detail-hud")).Absolute().Bottom(12).Right(12).AlignItems(ui.Center).Padding(6).Gap(6)
		sunbeam.PanelSurface(c, hud).Gradient(p.Card, p.Canvas, 180).Border(1, p.Border).Radius(22).TextColor(p.Ink).
			Children(func() {
				sunbeam.Layer(sunbeam.Raised, func() {
					if memoryMode {
						label := "Show pruned"
						if a.reactShowPruned {
							label = "Hide pruned"
						}
						quietButton(c, p, nil, label, func() {
							a.reactShowPruned = !a.reactShowPruned
							a.detailCameraKey = ""
						})
					}
					if rg.WindowStart > 1 {
						quietButton(c, p, lucide.ChevronLeft(), "Prev", func() {
							a.openReActSession(a.activeGraphTab(), rg.Thread.ThreadID, max(0, rg.WindowStart-1-16))
						})
					}
					if rg.HasMore {
						quietButton(c, p, lucide.ChevronRight(), "Next", func() {
							a.openReActSession(a.activeGraphTab(), rg.Thread.ThreadID, rg.WindowEnd)
						})
					}
					quietButton(c, p, lucide.Maximize(), "Fit graph", a.detailFlow.Fit)
					refresh := ui.ButtonBase(c.Key("react-detail-refresh")).Size(32, 32).Radius(16).Center().Shrink(0).
						Label("Refresh graph").Tooltip("Refresh graph").Cursor(ui.CursorPointer).OnClick(a.refreshGraph)
					sunbeam.Face(c, refresh).Children(func() {
						ui.Icon(c, lucide.RefreshCw()).Size(14, 14).TextColor(p.Ink)
					})
				})
			})
	})
}

// renderDetailedProjectionFlow renders the structured card-based provenance
// flow for a specific Diary entry projection (D -> E -> M0) when Detailed is on.
func (a *application) renderDetailedProjectionFlow(c *ui.Context, p deskColors, route graphLocation) {
	data := flow.Data{
		Nodes: make([]flow.Node, 0, len(a.graphData.Nodes)),
		Edges: make([]flow.Edge, 0, len(a.graphData.Edges)),
	}
	for _, n := range a.graphData.Nodes {
		n := n
		selected := n.ID == a.selectedNodeID
		accent := projectionLayerColor(p, n.Layer)
		data.Nodes = append(data.Nodes, flow.Node{
			ID:     n.ID,
			Label:  n.Label,
			Width:  244,
			Height: 108,
			Content: func(c *ui.Context) {
				bg, border := p.Card, p.Border
				if selected {
					bg, border = p.Selected, p.Ink
				}
				ui.Column(c).Fill().Radius(12).Padding(12, 14).Gap(5).Clip().
					Background(bg).Border(1, border).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
						ui.Box(c).Size(7, 7).Radius(4).Background(accent).Shrink(0)
						ui.Text(c, n.Layer+" · "+n.SubKind).FontSize(12).FontWeight(500).TextColor(p.Muted).SingleLine().Grow(1)
					})
					ui.Text(c, n.Label).FontSize(13.5).FontWeight(500).LineHeight(1.3).MaxLines(2).Ellipsis("…").TextColor(p.Ink)
					meta := n.Subtitle
					if anchor, _ := n.Properties["anchor"].(string); anchor != "" {
						meta = anchor
					} else if pid, _ := n.Properties["projection_id"].(string); pid != "" {
						meta = pid
					}
					if meta != "" {
						ui.Text(c, meta).Font("JetBrains Mono").FontSize(12).TextColor(p.Muted).SingleLine().Ellipsis("…")
					}
				})
			},
		})
	}
	for _, e := range a.graphData.Edges {
		col := p.LayerE
		if e.PropagatesClosure {
			col = p.Ink.Alpha(0.75)
		}
		data.Edges = append(data.Edges, flow.Edge{
			Source: e.Source,
			Target: e.Target,
			Label:  strings.ReplaceAll(e.Kind, "_", " "),
			Color:  col,
			Width:  1.6,
		})
	}

	frame := styleGraphStage(ui.Box(c).Fill(), p, false)
	frame.Children(func() {
		ui.Box(c).Fill().Padding(16, 12, 56, 12).Children(func() {
			viewport := flow.View(c, &a.detailFlow, data, flow.Options{
				Label:     "Diary network",
				Direction: flow.TopToBottom,
				NodeGap:   28,
				RankGap:   56,
				Selected:  a.selectedNodeID,
				Select:    func(id string) { a.inspectNode(id) },
				Open: func(id string) {
					a.inspectNode(id)
					a.dig(id)
				},
			})
			if len(data.Nodes) > 0 && a.detailFlow.Ready() {
				b := viewport.LayoutBounds()
				key := fmt.Sprintf("proj:%s:%s:%s:%d:%.0fx%.0f", route.diary, route.step, route.focus, len(data.Nodes), b.W, b.H)
				if a.detailCameraKey != key && b.W > 0 && b.H > 0 {
					a.detailCameraKey = key
					a.detailFlow.Fit()
					c.AnimationFrame()
				}
			}
		})

		linkWord := "links"
		if len(a.graphData.Edges) == 1 {
			linkWord = "link"
		}
		stats := fmt.Sprintf("%d\u00A0nodes  ·  %d\u00A0%s", len(a.graphData.Nodes), len(a.graphData.Edges), linkWord)
		ui.Text(c, stats).Absolute().Bottom(18).Left(18).PassThrough().FontSize(12).TextColor(p.Muted).SingleLine()

		hud := ui.Row(c.Key("proj-detail-hud")).Absolute().Bottom(12).Right(12).AlignItems(ui.Center).Padding(6).Gap(6)
		sunbeam.PanelSurface(c, hud).Gradient(p.Card, p.Canvas, 180).Border(1, p.Border).Radius(22).TextColor(p.Ink).
			Children(func() {
				sunbeam.Layer(sunbeam.Raised, func() {
					quietButton(c, p, lucide.Maximize(), "Fit graph", a.detailFlow.Fit)
					refresh := ui.ButtonBase(c.Key("proj-detail-refresh")).Size(32, 32).Radius(16).Center().Shrink(0).
						Label("Refresh graph").Tooltip("Refresh graph").Cursor(ui.CursorPointer).OnClick(a.refreshGraph)
					sunbeam.Face(c, refresh).Children(func() {
						ui.Icon(c, lucide.RefreshCw()).Size(14, 14).TextColor(p.Ink)
					})
				})
			})
	})
}

func (a *application) reactInspector(c *ui.Context, p deskColors) {
	if a.graphLoading {
		ui.Row(c).AlignItems(ui.Center).Gap(10).Children(func() {
			sunbeam.Spinner(c).Label("Loading session graph")
			ui.Text(c, "Loading session graph…").FontSize(14).TextColor(p.Muted)
		})
		return
	}

	rg := a.reactGraph
	memoryMode := a.isMemoryFilterGraph()
	var sel store.ReActNode
	byArtifact := map[string]store.ReActNode{}
	for _, nd := range rg.Nodes {
		if nd.ArtifactID != "" {
			byArtifact[nd.ArtifactID] = nd
		}
		if nd.ID == a.reactSelectedID {
			sel = nd
		}
	}

	if sel.ID != "" {
		// Group 1: Selected node identity
		ui.Column(c).FillWidth().Gap(6).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				accent := reactNodeAccent(p, sel.Kind)
				ui.Row(c).Height(24).Padding(0, 9).Radius(12).AlignItems(ui.Center).Gap(6).Background(p.Well).Shrink(0).Children(func() {
					ui.Box(c).Size(7, 7).Radius(4).Background(accent).Shrink(0)
					ui.Text(c, reactKindLabel(sel.Kind)).FontSize(12).FontWeight(500).TextColor(p.Ink).SingleLine()
				})
				ui.Spacer(c)
				quietButton(c, p, lucide.List(), "Session", func() { a.reactSelectedID = "" })
			})
			ui.Text(c, sel.Title).FontSize(20).FontWeight(500).LetterSpacing(-0.2).LineHeight(1.25).TextColor(p.Ink).Margin(4, 0, 0, 0)
			sub := sel.Subtitle
			if sel.RetentionReason != "" {
				if sub != "" {
					sub += " · "
				}
				sub += reactRetentionLabel(sel.RetentionReason)
			}
			if sub != "" {
				ui.Text(c, sub).FontSize(13).TextColor(p.Muted)
			}
		})

		// Group 2: Primary navigation
		if rg.Thread.ThreadID != "" {
			ui.Row(c).FillWidth().Wrap().Gap(8).Children(func() {
				primaryButton(c, p, "Open conversation", func() {
					th := rg.Thread
					a.navigate(location{page: pageThreads, thread: &th})
				})
				if sel.ArtifactID != "" && rg.Thread.SessionID != "" {
					quietButton(c, p, lucide.GitGraph(), "Trace to M0", func() {
						a.openGraphNode(store.ExecutionNodeID(rg.Thread.SessionID, sel.ArtifactID))
					})
				}
			})
		}

		// Diary projection links if pinned in Layer D.
		if len(sel.DiaryDocs) > 0 {
			ui.Column(c).FillWidth().Padding(12, 14).Gap(6).Radius(12).Background(p.Well).Children(func() {
				ui.Text(c, "Diary projection").FontSize(12).FontWeight(500).TextColor(p.Muted)
				for _, doc := range sel.DiaryDocs {
					doc := doc
					row := ui.Row(c.Key("ddoc-"+doc)).FillWidth().Padding(6, 8).Radius(8).AlignItems(ui.Center).Gap(8).Cursor(ui.CursorPointer).OnClick(func() {
						a.openDiary(doc, "")
					})
					if row.Hovered() {
						row.Background(p.CardHover)
					}
					row.Children(func() {
						ui.Text(c, "D:"+doc).Font("JetBrains Mono").FontSize(12).TextColor(p.Ink).Grow(1)
						components.Icon(c, lucide.ArrowUpRight()).Size(13, 13).TextColor(p.Muted)
					})
				}
			})
		}

		// Group 3: Payload or Hyperedge Vis(m) -> Out(m)
		if sel.Kind == "hyperedge" {
			ui.Column(c).FillWidth().Padding(12, 14).Gap(10).Radius(12).Background(p.Well).Children(func() {
				ui.Column(c).FillWidth().Gap(4).Children(func() {
					ui.Text(c, fmt.Sprintf("Visible context Vis(m) · %d", len(sel.VisIDs))).FontSize(12).FontWeight(500).TextColor(p.Muted)
					for i, vid := range sel.VisIDs {
						if i >= 12 {
							ui.Text(c, fmt.Sprintf("+%d earlier context items", len(sel.VisIDs)-i)).FontSize(12).TextColor(p.Muted)
							break
						}
						vid := vid
						label := vid
						if nd, ok := byArtifact[vid]; ok {
							label = fmt.Sprintf("#%d %s · %s", nd.Step, nd.Title, firstSingleLine(nd.Body, 36))
						}
						row := ui.Row(c.Key("vis-"+vid)).FillWidth().Padding(4, 6).Radius(6).Cursor(ui.CursorPointer).OnClick(func() {
							a.reactSelectedID = "A:" + vid
						})
						if row.Hovered() {
							row.Background(p.CardHover)
						}
						row.Children(func() {
							ui.Text(c, label).Font("JetBrains Mono").FontSize(12).TextColor(p.Ink).SingleLine().Ellipsis("…")
						})
					}
				})
				ui.Column(c).FillWidth().Gap(4).Children(func() {
					ui.Text(c, fmt.Sprintf("Parallel outputs Out(m) · %d", len(sel.OutIDs))).FontSize(12).FontWeight(500).TextColor(p.Muted)
					for _, oid := range sel.OutIDs {
						oid := oid
						label := oid
						if nd, ok := byArtifact[oid]; ok {
							label = fmt.Sprintf("#%d %s · %s", nd.Step, nd.Title, firstSingleLine(nd.Body, 34))
						}
						row := ui.Row(c.Key("out-"+oid)).FillWidth().Padding(6, 8).Radius(8).Cursor(ui.CursorPointer).OnClick(func() {
							a.reactSelectedID = "A:" + oid
						})
						if row.Hovered() {
							row.Background(p.CardHover)
						}
						row.Children(func() {
							ui.Text(c, label).Font("JetBrains Mono").FontSize(12).TextColor(p.Ink).SingleLine().Ellipsis("…")
						})
					}
				})
			})
		} else if sel.Body != "" {
			ui.Column(c).FillWidth().Padding(12, 14).Gap(6).Radius(12).Background(p.Well).Children(func() {
				body := sel.Body
				if len(body) > 1200 {
					body = body[:1200] + "…"
				}
				if sel.Kind == "tool_call" {
					ui.Text(c, body).Font("JetBrains Mono").FontSize(12).LineHeight(1.45).TextColor(p.Ink).Selectable()
				} else {
					ui.Text(c, body).FontSize(13).LineHeight(1.5).TextColor(p.Ink).Selectable()
				}
			})
		}

		// Group 4: M0 Provenance anchor
		if sel.ProjectionID != "" || sel.ArtifactID != "" || sel.Digest != "" {
			ui.Column(c).FillWidth().Padding(12, 14).Gap(8).Radius(12).Background(p.Well).Children(func() {
				inspectorMetaRow(c, p, "Artifact", sel.ArtifactID)
				inspectorMetaRow(c, p, "Projection", sel.ProjectionID)
				if sel.ByteEnd > sel.ByteStart {
					inspectorMetaRow(c, p, "Byte span", fmt.Sprintf("Bytes %d–%d", sel.ByteStart, sel.ByteEnd))
				}
				if len(sel.Digest) >= 12 {
					inspectorMetaRow(c, p, "Digest", "SHA-256  "+sel.Digest[:12]+"…")
				}
			})
		}
		return
	}

	// Lean, uncluttered overview: current session + recent sessions list.
	if rg.Thread.ThreadID != "" {
		ui.Column(c).FillWidth().Gap(6).Children(func() {
			ui.Text(c, rg.Thread.Title).FontSize(18).FontWeight(500).LineHeight(1.3).TextColor(p.Ink)
			meta := rg.Thread.SourceKind
			if rg.Thread.Workspace != "" {
				meta += " · " + shortWorkspaceName(rg.Thread.Workspace)
			}
			if memoryMode {
				meta += fmt.Sprintf(" · %d/%d retained", rg.Stats.Retained, rg.Stats.Artifacts)
			} else {
				meta += fmt.Sprintf(" · %d steps", rg.TotalSteps)
			}
			ui.Text(c, meta).FontSize(13).TextColor(p.Muted)
		})

		ui.Row(c).FillWidth().Wrap().Gap(8).Children(func() {
			primaryButton(c, p, "Open conversation", func() {
				th := rg.Thread
				a.navigate(location{page: pageThreads, thread: &th})
			})
			quietButton(c, p, lucide.Sparkles(), "Distill", func() {
				a.requestProposals("/api/v1/threads/" + url.PathEscape(rg.Thread.ThreadID) + "/distill")
			})
		})
	}

	if len(rg.RecentThreads) > 0 {
		ui.Column(c).FillWidth().Gap(8).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				sectionTitle(c, p, "Sessions").FontSize(17)
				ui.Spacer(c)
				ui.Text(c, fmt.Sprint(len(rg.RecentThreads))).Font("JetBrains Mono").FontSize(12).TextColor(p.Muted)
			})
			ui.Column(c).FillWidth().Gap(3).Children(func() {
				for _, th := range rg.RecentThreads {
					th := th
					active := th.ThreadID == rg.Thread.ThreadID
					bg := ui.Transparent
					if active {
						bg = p.Selected
					}
					row := ui.Row(c.Key("rt-"+th.ThreadID)).FillWidth().AlignItems(ui.Start).Padding(8, 10).Radius(10).Gap(10).
						Focusable().Cursor(ui.CursorPointer).OnClick(func() {
						a.openReActSession(a.activeGraphTab(), th.ThreadID, 0)
					})
					if !active && (row.Hovered() || row.FocusVisible()) {
						bg = p.Well
					}
					row.Background(bg).Children(func() {
						ui.Box(c).Size(7, 7).Radius(4).Margin(6, 0, 0, 0).Shrink(0).Background(diaryKindColor(p, "M0", th.SourceKind))
						ui.Column(c).MinWidth(0).Grow(1).Gap(2).Children(func() {
							ui.Text(c, th.Title).FontSize(13.5).FontWeight(500).LineHeight(1.35).MaxLines(2).Ellipsis("…").TextColor(p.Ink)
							ui.Text(c, fmt.Sprintf("%s · %d\u00A0steps", th.SourceKind, th.ArtifactCount)).FontSize(12).TextColor(p.Muted)
						})
					})
				}
			})
		})
	}
}
