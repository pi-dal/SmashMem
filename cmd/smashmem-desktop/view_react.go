package main

import (
	"fmt"
	"math"
	"sort"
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
	case "control_plane_meta":
		return "Control-plane meta"
	case "rewound_branch":
		return "Rewound branch"
	default:
		return reason
	}
}

func (a *application) activeReActThread(rg store.ReActGraph) store.Thread {
	tid := a.reactFocusedThread
	if tid == "" && a.reactSelectedID != "" {
		for _, nd := range rg.Nodes {
			if nd.ID == a.reactSelectedID && nd.ThreadID != "" {
				tid = nd.ThreadID
				break
			}
		}
	}
	if tid != "" {
		for _, th := range rg.Sessions {
			if th.ThreadID == tid {
				return th
			}
		}
		for _, th := range rg.RecentThreads {
			if th.ThreadID == tid {
				return th
			}
		}
	}
	return rg.Thread
}

func reactStatusSummary(rg store.ReActGraph, focusedThread string, memoryMode bool) string {
	var stats string
	if rg.Merged && rg.Stats.Sessions > 1 && focusedThread == "" {
		if memoryMode {
			stats = fmt.Sprintf("%d\u00A0sessions  ·  %d\u00A0retained  ·  %d\u00A0pruned", rg.Stats.Sessions, rg.Stats.Retained, rg.Stats.Pruned)
		} else {
			stats = fmt.Sprintf("%d\u00A0sessions  ·  %d\u00A0steps  ·  %d\u00A0LLM", rg.Stats.Sessions, rg.Stats.Artifacts, rg.Stats.Hyperedges)
		}
	} else if memoryMode {
		stats = fmt.Sprintf("%d\u00A0retained  ·  %d\u00A0pruned", rg.Stats.Retained, rg.Stats.Pruned)
	} else {
		stats = fmt.Sprintf("%d\u00A0steps  ·  %d\u00A0LLM", rg.Stats.Artifacts, rg.Stats.Hyperedges)
	}
	if rg.Stats.Inactive > 0 {
		stats += fmt.Sprintf("  ·  %d\u00A0rewound", rg.Stats.Inactive)
	}
	if rg.Stats.Delegations > 0 {
		unit := "subagents"
		if rg.Stats.Delegations == 1 {
			unit = "subagent"
		}
		stats += fmt.Sprintf("  ·  %d\u00A0%s", rg.Stats.Delegations, unit)
	}
	smashCalls := 0
	for _, nd := range rg.Nodes {
		if (focusedThread == "" || nd.ThreadID == "" || nd.ThreadID == focusedThread) &&
			nd.Kind == "tool_call" && store.IsSmashMemToolCall(nd.ToolName, nd.Body) {
			smashCalls++
		}
	}
	if smashCalls > 0 {
		stats += fmt.Sprintf("  ·  %d\u00A0SmashMem", smashCalls)
	}
	return stats
}

func (a *application) renderReActCanvas(c *ui.Context, p deskColors) {
	if a.graphDetailed {
		a.renderDetailedReActFlow(c, p)
		return
	}
	rg := a.reactGraph
	memoryMode := a.isMemoryFilterGraph()
	state := &a.reactState
	state.sync(c, p, rg, memoryMode, a.reactShowPruned, a.reactSelectedID, a.reactFocusedThread, a.graph3D, c.Theme().Dark, a.graphPreserveViewport)
	a.graphPreserveViewport = false

	frame := styleGraphStage(ui.Box(c).Fill(), p, a.graph3D)
	frame.Children(func() {
		canvas := ui.Box(c.Key("smashmem.react.canvas")).Fill().Focusable().Role(ui.RoleImage).Label("Session ReAct graph").Cursor(state.cursor())
		if !canvas.Hovered() && state.gesture == geGestureNone {
			state.hovered = -1
		}
		state.nav.Handle(c, canvas, state.handleNavigate, func(ev ui.InputEvent) bool {
			return state.handleInput(ev, func(nodeID, threadID string) {
				a.reactSelectedID = nodeID
				if nodeID == "" {
					a.reactFocusedThread = ""
				} else if threadID != "" && rg.Merged {
					a.reactFocusedThread = threadID
				}
			})
		})
		canvas.Draw(func(pt *ui.Painter, r ui.Rect) {
			state.draw(pt, r, p)
		})

		// Quiet borderless status caption (Sunbeam: say it once, no box clutter).
		stats := reactStatusSummary(rg, a.reactFocusedThread, memoryMode)
		if hid := state.Hovered(); hid != "" {
			for _, nd := range rg.Nodes {
				if nd.ID == hid {
					switch nd.Kind {
					case "tool_call":
						stats = fmt.Sprintf("#%d %s · %s", nd.Step, nd.Title, formatToolSummary(nd.ToolName, nd.Body))
					case "turn_result":
						sum, meta, isErr := summarizeOutput(nd.Body, 44)
						if isErr {
							stats = fmt.Sprintf("#%d Error · %s (%s)", nd.Step, sum, meta)
						} else {
							stats = fmt.Sprintf("#%d Output · %s (%s)", nd.Step, sum, meta)
						}
					case "query", "message":
						stats = fmt.Sprintf("#%d %s · %s", nd.Step, nd.Title, cleanMarkdownPreview(nd.Body, 52))
					default:
						stats = fmt.Sprintf("%s · %s", nd.Title, nd.Subtitle)
					}
					break
				}
			}
		}
		winW, _ := c.Size()
		narrowCanvas := (winW > 0 && winW < 1160) || (state.width > 0 && state.width < 520)
		statsMaxW := float32(320)
		if narrowCanvas {
			statsMaxW = 180
			if memoryMode {
				statsMaxW = 132
			}
		}
		a.graphCanvasProgress(c, p)
		ui.Text(c, stats).Absolute().Bottom(18).Left(18).PassThrough().
			FontSize(12).TextColor(p.Muted).SingleLine().Ellipsis("…").MaxWidth(statsMaxW)

		// Single compact Sunbeam Raised Floating HUD at bottom-right (no pagination).
		hud := ui.Row(c.Key("react-canvas-hud")).Absolute().Bottom(12).Right(12).
			AlignItems(ui.Center).Padding(6).Gap(6)
		sunbeam.PanelSurface(c, hud).Gradient(p.Card, p.Canvas, 180).Border(1, p.Border).Radius(22).TextColor(p.Ink).
			Children(func() {
				sunbeam.Layer(sunbeam.Raised, func() {
					a.graphDimSegmented(c, p)
					if !a.graph3D && len(rg.Nodes) > 2 && !narrowCanvas {
						zoomOutBtn := ui.ButtonBase(c.Key("react-hud-zoom-out")).Size(28, 28).Radius(14).Center().Shrink(0).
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
						zoomInBtn := ui.ButtonBase(c.Key("react-hud-zoom-in")).Size(28, 28).Radius(14).Center().Shrink(0).
							Label("Zoom in").Tooltip("Zoom in").Cursor(ui.CursorPointer).OnClick(func() { state.ZoomBy(1.38) })
						sunbeam.Face(c, zoomInBtn).Children(func() {
							ui.Icon(c, lucide.Plus()).Size(13, 13).TextColor(p.Ink)
						})
					}
					if memoryMode {
						label := "Show pruned"
						if a.reactShowPruned {
							label = "Hide pruned"
						}
						quietButton(c, p, nil, label, func() {
							a.reactShowPruned = !a.reactShowPruned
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
// of the focused (or primary) Session / Memory ReAct hypergraph when Detailed is on.
func (a *application) renderDetailedReActFlow(c *ui.Context, p deskColors) {
	rg := a.reactGraph
	memoryMode := a.isMemoryFilterGraph()
	hidePruned := memoryMode && !a.reactShowPruned

	// When merged across multiple sessions, scope Detailed card flow to the
	// focused session (or newest session) so cards remain crisp and legible.
	targetThread := a.reactFocusedThread
	if targetThread == "" && rg.Merged {
		targetThread = rg.Thread.ThreadID
	}

	const maxDetailedFlowNodes = 24
	candIdx := make([]int, 0, len(rg.Nodes))
	for i := range rg.Nodes {
		nd := &rg.Nodes[i]
		if targetThread != "" && nd.ThreadID != "" && nd.ThreadID != targetThread {
			continue
		}
		if hidePruned && !nd.Retained {
			continue
		}
		candIdx = append(candIdx, i)
	}
	if len(candIdx) > maxDetailedFlowNodes {
		sort.SliceStable(candIdx, func(a, b int) bool {
			return rg.Nodes[candIdx[a]].Step < rg.Nodes[candIdx[b]].Step
		})
		selCandPos := -1
		for pos, idx := range candIdx {
			if rg.Nodes[idx].ID == a.reactSelectedID {
				selCandPos = pos
				break
			}
		}
		start := len(candIdx) - maxDetailedFlowNodes
		if selCandPos >= 0 {
			start = min(max(0, selCandPos-maxDetailedFlowNodes/2), len(candIdx)-maxDetailedFlowNodes)
		}
		candIdx = candIdx[start : start+maxDetailedFlowNodes]
	}

	included := make(map[string]bool, len(candIdx))
	data := flow.Data{
		Nodes: make([]flow.Node, 0, len(candIdx)),
		Edges: make([]flow.Edge, 0, min(len(rg.Edges), len(candIdx)*4)),
	}
	for _, idx := range candIdx {
		included[rg.Nodes[idx].ID] = true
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
		if nd.Kind != "hyperedge" && (nd.BranchState == "inactive" || nd.IsMeta || nd.ChildSessionID != "") {
			h += 22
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
						ui.Text(c, fmt.Sprintf("%d→%d", nd.EffectiveVisCount(), len(nd.OutIDs))).Font("JetBrains Mono").FontSize(12).TextColor(p.Muted).SingleLine()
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
				accent := reactNodeAccent(p, nd.Kind)
				headerMeta := ""
				preview := ""
				isMonoPreview := false
				switch nd.Kind {
				case "tool_call":
					preview = formatToolSummary(nd.ToolName, nd.Body)
					isMonoPreview = true
				case "turn_result":
					sum, meta, isErr := summarizeOutput(nd.Body, 96)
					preview = sum
					headerMeta = meta
					isMonoPreview = true
					if isErr {
						accent = p.Danger
					}
				default:
					preview = cleanMarkdownPreview(nd.Body, 110)
				}
				if preview == "" {
					preview = nd.Subtitle
				}
				ui.Column(c).Fill().Radius(12).Padding(10, 12).Gap(5).Clip().
					Background(bg).Border(1, border).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
						components.Icon(c, reactNodeIcon(nd.Kind)).Size(13, 13).TextColor(accent)
						ui.Text(c, nd.Title).FontSize(12).FontWeight(600).TextColor(p.Ink).SingleLine().Ellipsis("…").MinWidth(0).Grow(1)
						if nd.Kind == "tool_call" && store.IsSmashMemToolCall(nd.ToolName, nd.Body) {
							ui.Row(c).Height(16).Padding(0, 5).Radius(8).Center().Background(p.Selected).Shrink(0).Children(func() {
								ui.Text(c, "SMASH").Font("JetBrains Mono").FontSize(10.5).FontWeight(600).TextColor(p.Ok).SingleLine()
							})
						}
						if len(nd.DiaryDocs) > 0 {
							ui.Row(c).Height(16).Padding(0, 5).Radius(8).Center().Background(p.Selected).Shrink(0).Children(func() {
								ui.Text(c, "D").Font("JetBrains Mono").FontSize(11).FontWeight(600).TextColor(p.Ink).SingleLine()
							})
						}
						if headerMeta != "" {
							ui.Text(c, headerMeta).Font("JetBrains Mono").FontSize(11).TextColor(p.Muted).SingleLine().Shrink(0)
						} else if nd.Step > 0 {
							ui.Text(c, fmt.Sprintf("#%d", nd.Step)).Font("JetBrains Mono").FontSize(12).TextColor(p.Muted).SingleLine().Shrink(0)
						}
					})
					if isMonoPreview {
						ui.Text(c, preview).Font("JetBrains Mono").FontSize(12).LineHeight(1.35).MaxLines(2).Ellipsis("…").TextColor(p.Muted)
					} else {
						ui.Text(c, preview).FontSize(12).LineHeight(1.35).MaxLines(2).Ellipsis("…").TextColor(p.Muted)
					}
					if nd.BranchState == "inactive" || nd.IsMeta || nd.ChildSessionID != "" {
						ui.Row(c).FillWidth().Wrap().AlignItems(ui.Center).Gap(4).Children(func() {
							if nd.BranchState == "inactive" {
								ui.Row(c).Height(16).Padding(0, 6).Radius(8).Center().Background(p.Well).Border(1, p.Warn.Alpha(0.45)).Shrink(0).Children(func() {
									ui.Text(c, "Rewound branch").FontSize(10.5).FontWeight(500).TextColor(p.Warn).SingleLine()
								})
							}
							if nd.IsMeta {
								ui.Row(c).Height(16).Padding(0, 6).Radius(8).Center().Background(p.Well).Border(1, p.Border).Shrink(0).Children(func() {
									ui.Text(c, "Control-plane meta").FontSize(10.5).FontWeight(500).TextColor(p.Muted).SingleLine()
								})
							}
							if nd.ChildSessionID != "" {
								ui.Row(c).Height(16).Padding(0, 6).Radius(8).Center().Background(p.Selected).Shrink(0).Children(func() {
									ui.Text(c, "Subagent").FontSize(10.5).FontWeight(500).TextColor(p.Ink).SingleLine()
								})
							}
						})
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
		case "delegation":
			col, width, dashed = p.Link, 1.7, true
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

		stats := reactStatusSummary(rg, targetThread, memoryMode)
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
	a.reactState.ensureInspectorCache(rg)
	cache := &a.reactState.inspector
	var sel store.ReActNode
	if a.reactSelectedID != "" {
		if idx, ok := cache.byNodeID[a.reactSelectedID]; ok && idx >= 0 && idx < len(rg.Nodes) {
			sel = rg.Nodes[idx]
		}
	}
	pairedReturn := cache.pairedReturn
	pairedCall := cache.pairedCall

	if sel.ID != "" {
		// Group 1: Selected node identity
		ui.Column(c).FillWidth().Gap(6).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				accent := reactNodeAccent(p, sel.Kind)
				kindText := reactKindLabel(sel.Kind)
				if sel.Kind == "turn_result" {
					if _, _, isErr := summarizeOutput(sel.Body, 48); isErr {
						accent = p.Danger
						kindText = "Output · error"
					} else {
						kindText = "Output · ok"
					}
				}
				ui.Row(c).Height(24).Padding(0, 9).Radius(12).AlignItems(ui.Center).Gap(6).Background(p.Well).Shrink(0).Children(func() {
					ui.Box(c).Size(7, 7).Radius(4).Background(accent).Shrink(0)
					ui.Text(c, kindText).FontSize(12).FontWeight(500).TextColor(p.Ink).SingleLine()
				})
				ui.Spacer(c)
				quietButton(c, p, lucide.List(), "All steps", func() { a.reactSelectedID = "" })
			})
			ui.Text(c, sel.Title).FontSize(20).FontWeight(500).LetterSpacing(-0.2).LineHeight(1.25).TextColor(p.Ink).Margin(4, 0, 0, 0)
			if sel.BranchState == "inactive" || sel.IsMeta || sel.ChildSessionID != "" {
				ui.Row(c).FillWidth().Wrap().AlignItems(ui.Center).Gap(6).Children(func() {
					if sel.BranchState == "inactive" {
						softTag(c, p, "warn", "Rewound branch")
					}
					if sel.IsMeta {
						sunbeam.Badge(c, "Control-plane meta").Background(p.Well).TextColor(p.Ink).Shrink(0)
					}
					if sel.ChildSessionID != "" {
						sunbeam.Badge(c, "Subagent").Background(p.Well).TextColor(p.Ink).Shrink(0)
					}
				})
			}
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

		// Group 2: Primary navigation & paired Function jump
		selTh := a.activeReActThread(rg)
		if selTh.ThreadID != "" || pairedReturn[sel.ID] != "" || pairedCall[sel.ID] != "" || sel.ChildSessionID != "" {
			ui.Row(c).FillWidth().Wrap().Gap(8).Children(func() {
				if retID := pairedReturn[sel.ID]; retID != "" {
					primaryButton(c, p, "View output", func() { a.reactSelectedID = retID })
				} else if callID := pairedCall[sel.ID]; callID != "" {
					primaryButton(c, p, "View tool call", func() { a.reactSelectedID = callID })
				} else if selTh.ThreadID != "" {
					primaryButton(c, p, "Open conversation", func() {
						th := selTh
						a.navigate(location{page: pageThreads, thread: &th})
					})
				}
				if sel.ChildSessionID != "" {
					quietButton(c, p, lucide.ArrowUpRight(), "Open subagent session", func() {
						a.openReActSession(a.activeGraphTab(), sel.ChildSessionID, 0)
					})
				}
				if (pairedReturn[sel.ID] != "" || pairedCall[sel.ID] != "") && selTh.ThreadID != "" {
					quietButton(c, p, lucide.MessagesSquare(), "Conversation", func() {
						th := selTh
						a.navigate(location{page: pageThreads, thread: &th})
					})
				}
				if rg.Merged && sel.ArtifactID != "" && selTh.SessionID != "" {
					quietButton(c, p, lucide.GitGraph(), "Trace to M0", func() {
						a.openGraphNode(store.ExecutionNodeID(selTh.SessionID, sel.ArtifactID))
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

		// Group 3: Richly rendered payload / structured args / collapsible output / Vis(m)->Out(m)
		switch {
		case sel.Kind == "hyperedge":
			totalVis := sel.EffectiveVisCount()
			ui.Column(c).FillWidth().Padding(12, 14).Gap(10).Radius(12).Background(p.Well).Children(func() {
				ui.Column(c).FillWidth().Gap(4).Children(func() {
					ui.Text(c, fmt.Sprintf("Visible context Vis(m) · %d", totalVis)).FontSize(12).FontWeight(500).TextColor(p.Muted)
					shownVis := min(12, len(sel.VisIDs))
					for i := 0; i < shownVis; i++ {
						vid := sel.VisIDs[i]
						label := vid
						targetNodeID := "A:" + vid
						if idx, ok := cache.byArtifact[vid]; ok && idx >= 0 && idx < len(rg.Nodes) {
							nd := rg.Nodes[idx]
							label = fmt.Sprintf("#%d %s", nd.Step, reactTraceSnippet(nd))
							targetNodeID = nd.ID
						}
						row := ui.Row(c.Key("vis-"+vid)).FillWidth().Padding(4, 6).Radius(6).Cursor(ui.CursorPointer).OnClick(func() {
							a.reactSelectedID = targetNodeID
						})
						if row.Hovered() {
							row.Background(p.CardHover)
						}
						row.Children(func() {
							ui.Text(c, label).Font("JetBrains Mono").FontSize(12).TextColor(p.Ink).SingleLine().Ellipsis("…")
						})
					}
					if totalVis > shownVis {
						ui.Text(c, fmt.Sprintf("+%d earlier context items", totalVis-shownVis)).FontSize(12).TextColor(p.Muted)
					}
				})
				ui.Column(c).FillWidth().Gap(4).Children(func() {
					ui.Text(c, fmt.Sprintf("Parallel outputs Out(m) · %d", len(sel.OutIDs))).FontSize(12).FontWeight(500).TextColor(p.Muted)
					for _, oid := range sel.OutIDs {
						oid := oid
						label := oid
						targetNodeID := "A:" + oid
						if idx, ok := cache.byArtifact[oid]; ok && idx >= 0 && idx < len(rg.Nodes) {
							nd := rg.Nodes[idx]
							label = fmt.Sprintf("#%d %s", nd.Step, reactTraceSnippet(nd))
							targetNodeID = nd.ID
						}
						row := ui.Row(c.Key("out-"+oid)).FillWidth().Padding(6, 8).Radius(8).Cursor(ui.CursorPointer).OnClick(func() {
							a.reactSelectedID = targetNodeID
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

		case sel.Kind == "tool_call" && sel.Body != "":
			pairs, parsed := parseToolCallArgs(sel.ToolName, sel.Body)
			expanded := a.expandedTools[sel.ID]
			ui.Column(c).FillWidth().Padding(12, 14).Gap(8).Radius(12).Background(p.Well).Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
					ui.Text(c, "Arguments").FontSize(12).FontWeight(500).TextColor(p.Muted)
					ui.Spacer(c)
					if parsed {
						toggleLbl := "Raw"
						if expanded {
							toggleLbl = "Formatted"
						}
						ui.Text(c, toggleLbl).FontSize(12).TextColor(p.Muted).Cursor(ui.CursorPointer).OnClick(func() {
							a.expandedTools[sel.ID] = !a.expandedTools[sel.ID]
						})
					}
				})
				if parsed && !expanded {
					for _, kv := range pairs {
						ui.Column(c).FillWidth().Gap(4).Children(func() {
							ui.Text(c, kv[0]).Font("JetBrains Mono").FontSize(12).TextColor(p.Muted)
							if kv[0] == "edits" && renderEditDiffs(c, p, kv[1]) {
								return
							}
							val, trunc := previewOutputLines(kv[1], 10, 640)
							if trunc {
								val += "…"
							}
							switch detectOutputFormat(val) {
							case outputJSON, outputDiff, outputMarkdown, outputLog:
								renderRichOutput(c, p, val)
							default:
								ui.Text(c, val).Font("JetBrains Mono").FontSize(12).LineHeight(1.4).TextColor(p.Ink).Selectable()
							}
						})
					}
				} else {
					raw := sel.Body
					if len(raw) > 4000 {
						raw = raw[:4000] + "\n…"
					}
					ui.Text(c, raw).Font("JetBrains Mono").FontSize(12).LineHeight(1.45).TextColor(p.Ink).Selectable()
				}
			})

		case sel.Kind == "turn_result":
			_, meta, isErr := summarizeOutput(sel.Body, 80)
			expanded := a.expandedTools[sel.ID]
			rawMode := a.expandedTools["raw:"+sel.ID]
			shown, truncated := previewOutputLines(sel.Body, 16, 1200)
			if expanded {
				shown = strings.TrimSpace(sel.Body)
				if len(shown) > 16000 {
					shown = shown[:16000] + "\n… (truncated at 16 KiB)"
				}
			}
			fmtBadge := outputFormatBadge(detectOutputFormat(shown))
			ui.Column(c).FillWidth().Padding(12, 14).Gap(8).Radius(12).Background(p.Well).Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
					label := "Output"
					col := p.Muted
					if isErr {
						label = "Error output"
						col = p.Danger
					}
					ui.Text(c, label).FontSize(12).FontWeight(500).TextColor(col)
					if fmtBadge != "" {
						ui.Text(c, fmtBadge).Font("JetBrains Mono").FontSize(11).TextColor(p.Link)
					}
					ui.Spacer(c)
					ui.Text(c, meta).Font("JetBrains Mono").FontSize(12).TextColor(p.Muted)
					if shown != "" {
						ui.Text(c, "·").FontSize(12).TextColor(p.BorderStrong)
						toggleLbl := "Raw"
						if rawMode {
							toggleLbl = "Rich"
						}
						ui.Text(c, toggleLbl).FontSize(12).FontWeight(500).TextColor(p.Muted).Cursor(ui.CursorPointer).OnClick(func() {
							a.expandedTools["raw:"+sel.ID] = !a.expandedTools["raw:"+sel.ID]
						})
					}
				})
				if shown == "" {
					ui.Text(c, "(empty output)").Font("JetBrains Mono").FontSize(12).TextColor(p.Muted)
				} else if rawMode {
					ui.Text(c, shown).Font("JetBrains Mono").FontSize(12).LineHeight(1.45).TextColor(p.Ink).Selectable()
				} else {
					renderRichOutput(c, p, shown)
				}
				if truncated || expanded {
					btnLabel := "Show full output"
					if expanded {
						btnLabel = "Collapse output"
					}
					ui.Row(c).Children(func() {
						quietButton(c, p, nil, btnLabel, func() {
							a.expandedTools[sel.ID] = !a.expandedTools[sel.ID]
						})
					})
				}
			})

		case sel.Body != "":
			expanded := a.expandedTools[sel.ID]
			body, truncated := previewOutputLines(sel.Body, 20, 1200)
			if expanded {
				body = sel.Body
				if len(body) > 12000 {
					body = body[:12000] + "\n…"
				}
			}
			ui.Column(c).FillWidth().Padding(12, 14).Gap(8).Radius(12).Background(p.Well).Children(func() {
				renderRichContent(c, p, body)
				if truncated || expanded {
					btnLabel := "Show full"
					if expanded {
						btnLabel = "Show less"
					}
					ui.Row(c).Children(func() {
						quietButton(c, p, nil, btnLabel, func() {
							a.expandedTools[sel.ID] = !a.expandedTools[sel.ID]
						})
					})
				}
			})
		}

		// Group 4: M0 Provenance anchor
		sourceAnchor := ""
		if selTh.SourceID != "" {
			sourceAnchor = "M0:" + selTh.SourceID
		}
		if sourceAnchor != "" || sel.ProjectionID != "" || sel.ArtifactID != "" || sel.Digest != "" || sel.ChildSessionID != "" || sel.BranchState == "inactive" {
			ui.Column(c).FillWidth().Padding(12, 14).Gap(8).Radius(12).Background(p.Well).Children(func() {
				inspectorMetaRow(c, p, "Source", sourceAnchor)
				inspectorMetaRow(c, p, "Workspace", selTh.Workspace)
				inspectorMetaRow(c, p, "Artifact", sel.ArtifactID)
				inspectorMetaRow(c, p, "Projection", sel.ProjectionID)
				if sel.BranchState == "inactive" {
					inspectorMetaRow(c, p, "Branch state", "inactive (rewound)")
				}
				if sel.ChildSessionID != "" {
					inspectorMetaRow(c, p, "Child session", sel.ChildSessionID)
				}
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

	// Overview: Merged all-sessions atlas OR focused single-session Trace.
	multiMerged := rg.Merged && len(rg.Sessions) > 1
	if multiMerged && a.reactFocusedThread == "" {
		ui.Column(c).FillWidth().Gap(6).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				sectionTitle(c, p, "All sessions")
				ui.Spacer(c)
				ui.Row(c).Height(22).Padding(0, 8).Radius(11).Center().Background(p.Well).Children(func() {
					ui.Text(c, fmt.Sprint(len(rg.Sessions))).Font("JetBrains Mono").FontSize(12).TextColor(p.Muted).SingleLine()
				})
			})
			ui.Text(c, "All recent sessions merged in one graph. Click any session or node to focus it and fade the rest.").FontSize(13).LineHeight(1.5).TextColor(p.Muted)
		})
		ui.Column(c).FillWidth().Gap(3).Children(func() {
			const maxSessionRows = 120
			shown := 0
			for i, th := range rg.Sessions {
				if shown >= maxSessionRows {
					break
				}
				shown++
				th := th
				dotCol := clusterTintColor(p, i)
				row := ui.Row(c.Key("ms-"+th.ThreadID)).FillWidth().AlignItems(ui.Start).Padding(9, 10).Radius(10).Gap(10).
					Focusable().Cursor(ui.CursorPointer).OnClick(func() {
					a.reactFocusedThread = th.ThreadID
					a.reactSelectedID = ""
					a.reactInspectorTab = "trace"
				})
				if row.Hovered() || row.FocusVisible() {
					row.Background(p.Well)
				}
				row.Children(func() {
					ui.Box(c).Size(8, 8).Radius(4).Margin(5, 0, 0, 0).Shrink(0).Background(dotCol)
					ui.Column(c).MinWidth(0).Grow(1).Gap(2).Children(func() {
						ui.Text(c, th.Title).FontSize(13.5).FontWeight(500).LineHeight(1.35).MaxLines(2).Ellipsis("…").TextColor(p.Ink)
						meta := th.SourceKind
						if th.Workspace != "" {
							meta += " · " + shortWorkspaceName(th.Workspace)
						}
						meta += fmt.Sprintf(" · %d\u00A0steps", th.ArtifactCount)
						ui.Text(c, meta).FontSize(12).TextColor(p.Muted).SingleLine().Ellipsis("…")
					})
				})
			}
			if len(rg.Sessions) > shown {
				ui.Text(c, fmt.Sprintf("Showing %d of %d sessions · click canvas to focus any session", shown, len(rg.Sessions))).
					FontSize(12).TextColor(p.Muted).Padding(4, 6)
			}
		})
		return
	}

	activeTh := a.activeReActThread(rg)
	if activeTh.ThreadID != "" {
		ui.Column(c).FillWidth().Gap(6).Children(func() {
			if multiMerged {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
					quietButton(c, p, lucide.ArrowLeft(), "All sessions", func() {
						a.reactFocusedThread = ""
						a.reactSelectedID = ""
					})
				})
			}
			ui.Text(c, activeTh.Title).FontSize(18).FontWeight(500).LineHeight(1.3).TextColor(p.Ink)
			meta := activeTh.SourceKind
			if activeTh.Workspace != "" {
				meta += " · " + shortWorkspaceName(activeTh.Workspace)
			}
			if !multiMerged {
				if memoryMode {
					meta += fmt.Sprintf(" · %d/%d retained", rg.Stats.Retained, rg.Stats.Artifacts)
				} else {
					meta += fmt.Sprintf(" · %d steps", rg.TotalSteps)
				}
			} else {
				meta += fmt.Sprintf(" · %d steps", activeTh.ArtifactCount)
			}
			if rg.Stats.Inactive > 0 {
				meta += fmt.Sprintf(" · %d rewound", rg.Stats.Inactive)
			}
			if rg.Stats.Delegations > 0 {
				unit := "subagents"
				if rg.Stats.Delegations == 1 {
					unit = "subagent"
				}
				meta += fmt.Sprintf(" · %d %s", rg.Stats.Delegations, unit)
			}
			ui.Text(c, meta).FontSize(13).TextColor(p.Muted)
			if activeTh.SourceID != "" {
				ui.Text(c, "M0:"+activeTh.SourceID).Font("JetBrains Mono").FontSize(12).TextColor(p.Tertiary).Selectable()
			}
		})

		ui.Row(c).FillWidth().Wrap().Gap(8).Children(func() {
			primaryButton(c, p, "Open conversation", func() {
				th := activeTh
				a.navigate(location{page: pageThreads, thread: &th})
			})
			quietButton(c, p, lucide.Sparkles(), "Distill", func() {
				a.distillThread(activeTh.ThreadID)
			})
		})
	}

	if !multiMerged && rg.TotalSteps > 0 && (rg.WindowStart > 1 || rg.WindowEnd < rg.TotalSteps) {
		winSpan := max(60, rg.WindowEnd-rg.WindowStart+1)
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(6).Children(func() {
			ui.Text(c, fmt.Sprintf("Steps %d–%d of %d", rg.WindowStart, rg.WindowEnd, rg.TotalSteps)).
				Font("JetBrains Mono").FontSize(12).TextColor(p.Muted).SingleLine().Ellipsis("…").MinWidth(0).Grow(1)
			ui.Row(c).AlignItems(ui.Center).Gap(4).Shrink(0).Children(func() {
				prevBtn := ui.ButtonBase(c.Key("react-win-prev")).Size(28, 28).Radius(14).Center().
					Label("Earlier steps").Tooltip("Earlier steps").Cursor(ui.CursorPointer).
					Disabled(rg.WindowStart <= 1).OnClick(func() { a.shiftReActWindow(-winSpan) })
				sunbeam.Face(c, prevBtn).Children(func() {
					col := p.Ink
					if rg.WindowStart <= 1 {
						col = p.Tertiary
					}
					ui.Icon(c, lucide.ChevronLeft()).Size(14, 14).TextColor(col)
				})
				nextBtn := ui.ButtonBase(c.Key("react-win-next")).Size(28, 28).Radius(14).Center().
					Label("Later steps").Tooltip("Later steps").Cursor(ui.CursorPointer).
					Disabled(rg.WindowEnd >= rg.TotalSteps).OnClick(func() { a.shiftReActWindow(winSpan) })
				sunbeam.Face(c, nextBtn).Children(func() {
					col := p.Ink
					if rg.WindowEnd >= rg.TotalSteps {
						col = p.Tertiary
					}
					ui.Icon(c, lucide.ChevronRight()).Size(14, 14).TextColor(col)
				})
			})
		})
	}

	isRootView := a.graphLocation().root()
	showSessions := isRootView && !multiMerged && (a.reactInspectorTab == "sessions" || len(rg.Nodes) == 0)
	if isRootView && !multiMerged && len(rg.RecentThreads) > 0 {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(4).Children(func() {
			pillTab(c, p, "Trace", !showSessions, func() { a.reactInspectorTab = "trace" })
			pillTab(c, p, fmt.Sprintf("Sessions (%d)", len(rg.RecentThreads)), showSessions, func() { a.reactInspectorTab = "sessions" })
		})
	}

	if !showSessions {
		hidePruned := memoryMode && !a.reactShowPruned
		const maxInspectorTraceRows = 120
		ui.Column(c).FillWidth().Gap(3).Children(func() {
			drawn := 0
			totalMatching := 0
			for _, tr := range cache.traceRows {
				if tr.rawIdx < 0 || tr.rawIdx >= len(rg.Nodes) {
					continue
				}
				nd := rg.Nodes[tr.rawIdx]
				if hidePruned && !nd.Retained {
					continue
				}
				if multiMerged && a.reactFocusedThread != "" && nd.ThreadID != a.reactFocusedThread {
					continue
				}
				totalMatching++
				if drawn >= maxInspectorTraceRows {
					continue
				}
				drawn++
				muted := memoryMode && !nd.Retained
				accent := reactNodeAccent(p, nd.Kind)
				if nd.Kind == "turn_result" && tr.isErr {
					accent = p.Danger
				}
				if muted {
					accent = accent.Alpha(0.35)
				}
				sub := tr.subline
				row := ui.Row(c.Key("tr-"+nd.ID)).FillWidth().AlignItems(ui.Start).Padding(8, 10).Radius(10).Gap(9).
					Focusable().Cursor(ui.CursorPointer).OnClick(func() {
					a.reactSelectedID = nd.ID
					if nd.ThreadID != "" && rg.Merged {
						a.reactFocusedThread = nd.ThreadID
					}
				})
				if row.Hovered() || row.FocusVisible() {
					row.Background(p.Well)
				}
				row.Children(func() {
					ui.Box(c).Size(7, 7).Radius(4).Margin(6, 0, 0, 0).Shrink(0).Background(accent)
					ui.Column(c).MinWidth(0).Grow(1).Gap(2).Children(func() {
						ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
							titleCol := p.Ink
							if muted {
								titleCol = p.Muted
							}
							ui.Text(c, nd.Title).FontSize(13).FontWeight(500).TextColor(titleCol).SingleLine().Ellipsis("…").MinWidth(0).Grow(1)
							if nd.Step > 0 {
								ui.Text(c, fmt.Sprintf("#%d", nd.Step)).Font("JetBrains Mono").FontSize(12).TextColor(p.Muted).Shrink(0)
							}
						})
						if sub != "" {
							ui.Text(c, sub).Font("JetBrains Mono").FontSize(12).TextColor(p.Muted).SingleLine().Ellipsis("…")
						}
					})
				})
			}
			if totalMatching > drawn {
				ui.Text(c, fmt.Sprintf("Showing %d of %d steps in window", drawn, totalMatching)).
					FontSize(12).TextColor(p.Muted).Padding(4, 6)
			}
		})
		return
	}

	if len(rg.RecentThreads) > 0 {
		ui.Column(c).FillWidth().Gap(3).Children(func() {
			const maxRecentRows = 120
			shown := 0
			for _, th := range rg.RecentThreads {
				if shown >= maxRecentRows && th.ThreadID != rg.Thread.ThreadID {
					continue
				}
				shown++
				th := th
				active := th.ThreadID == rg.Thread.ThreadID
				bg := ui.Transparent
				if active {
					bg = p.Selected
				}
				row := ui.Row(c.Key("rt-"+th.ThreadID)).FillWidth().AlignItems(ui.Start).Padding(8, 10).Radius(10).Gap(10).
					Focusable().Cursor(ui.CursorPointer).OnClick(func() {
					a.reactInspectorTab = "trace"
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
			if len(rg.RecentThreads) > shown {
				ui.Text(c, fmt.Sprintf("Showing %d of %d sessions", shown, len(rg.RecentThreads))).
					FontSize(12).TextColor(p.Muted).Padding(4, 6)
			}
		})
	}
}

func reactTraceSnippet(nd store.ReActNode) string {
	switch nd.Kind {
	case "tool_call":
		if arg := formatToolArgShort(nd.ToolName, nd.Body, 28); arg != "" {
			return nd.Title + " · " + arg
		}
		return nd.Title
	case "turn_result":
		sum, _, isErr := summarizeOutput(nd.Body, 32)
		if isErr {
			return "ERR · " + sum
		}
		return "Result · " + sum
	default:
		if sn := cleanMarkdownPreview(nd.Body, 36); sn != "" {
			return nd.Title + " · " + sn
		}
		return nd.Title
	}
}

func reactTraceSubline(nd store.ReActNode) string {
	switch nd.Kind {
	case "tool_call":
		return formatToolSummary(nd.ToolName, nd.Body)
	case "turn_result":
		sum, meta, isErr := summarizeOutput(nd.Body, 48)
		if isErr {
			return "ERR · " + sum + " (" + meta + ")"
		}
		return sum + " · " + meta
	default:
		return cleanMarkdownPreview(nd.Body, 64)
	}
}
