package main

import (
	"fmt"
	"strings"

	"github.com/AstraFoundry/design/packages/mygo/sunbeam"
	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components"
	"github.com/oneo-me/onevra/source/icons/lucide"
	"github.com/pi-dal/smashmem/internal/store"
)

type diaryCamera struct {
	clusterGraphState
	w, h  float32
	focus string
}

func (a *application) dig(id string) {
	route := a.graphLocation()
	for _, n := range a.graphData.Nodes {
		if n.ID != id || n.Status != "visible" {
			continue
		}
		if route.focus != "" && n.Layer == "E" {
			if src, _ := n.Properties["source_id"].(string); src != "" {
				a.openGraphNode("M0:" + src)
			}
		} else if route.root() && n.Layer == "D" {
			if anchor, _ := n.Properties["anchor"].(string); anchor != "" {
				a.navigate(location{page: pageGraph, graph: graphLocation{diary: id, anchor: anchor}})
			}
		} else if route.root() && n.Layer == "M0" {
			if tid, _ := n.Properties["thread_id"].(string); tid != "" {
				a.openReActSession("session", tid, 0)
			} else {
				a.openGraphNode(id)
			}
		} else if route.diary != "" && route.step == "" && n.Layer == "E" {
			a.navigate(location{page: pageGraph, graph: graphLocation{diary: route.diary, anchor: route.anchor, step: id}})
		}
		return
	}
}

func diaryKindColor(p deskColors, layer, subKind string) ui.Color {
	switch layer {
	case "E":
		return p.LayerE
	case "M0":
		switch subKind {
		case "pi":
			return p.Link
		case "claude":
			return p.Warn
		case "codex":
			return p.Ok
		case "agy":
			return p.LayerE.Mix(p.Ok, 0.45)
		case "atif":
			return p.Danger.Mix(p.LayerE, 0.35)
		default:
			return p.Ok
		}
	}
	switch subKind {
	case "decision":
		return p.Link
	case "insight":
		return p.Ok
	case "procedure":
		return p.Warn
	default:
		return p.Muted.Mix(p.Canvas, 0.22)
	}
}

func projectionLayerColor(p deskColors, layer string) ui.Color {
	switch layer {
	case "D":
		return p.Warn
	case "E":
		return p.LayerE
	case "M0":
		return p.Ok
	default:
		return p.Muted.Mix(p.Canvas, 0.22)
	}
}

func diaryNodeStyleForRoute(p deskColors, route graphLocation, n store.GraphNode, selected bool) (ui.Color, float32) {
	if selected {
		return p.Ink, 20
	}
	if !route.root() {
		return projectionLayerColor(p, n.Layer), 17
	}
	return diaryNodeStyle(p, n, false)
}

func diaryNodeStyle(p deskColors, n store.GraphNode, selected bool) (ui.Color, float32) {
	if selected {
		return p.Ink, 20
	}
	switch n.Layer {
	case "E", "M0":
		return diaryKindColor(p, n.Layer, n.SubKind), 16
	}
	switch n.SubKind {
	case "decision", "insight", "procedure":
		return diaryKindColor(p, n.Layer, n.SubKind), 16
	default:
		return diaryKindColor(p, n.Layer, n.SubKind), 15
	}
}

func (a *application) viewDiaryGraph(c *ui.Context, p deskColors) {
	route := a.graphLocation()
	state := &a.diaryState
	if route.step != "" || route.focus != "" {
		state = &a.sourceState
	} else if route.diary != "" {
		state = &a.evidenceState
	}
	// Fit against the new viewport. Each depth keeps its camera while
	// navigating up and down at the same window size.
	w, h := c.Size()
	focus := route.scope + "|" + route.reactThread + "|" + fmt.Sprint(route.reactOffset) + "|" + route.focus + "|" + route.diary + "|" + route.step + "|" + a.graphSearch
	if state.w != w || state.h != h || state.focus != focus {
		*state = diaryCamera{w: w, h: h, focus: focus}
	}
	if a.graphFailed {
		ui.Column(c).Fill().Center().Padding(32).Children(func() {
			ui.Column(c).MaxWidth(400).Padding(28, 32).Gap(18).Radius(sunbeam.Radius3XL).
				Background(p.Card).Border(1, p.Border).Children(func() {
				ui.Box(c).Size(36, 36).Radius(10).Center().Background(p.Well).Children(func() {
					components.Icon(c, lucide.ShieldAlert()).Size(18, 18).TextColor(p.Warn)
				})
				ui.Column(c).FillWidth().Gap(6).Children(func() {
					sectionTitle(c, p, "Graph unavailable")
					ui.Text(c, "This projection could not be verified. Retry or return to the diary graph.").FontSize(14).LineHeight(1.5).TextColor(p.Muted)
				})
				ui.Row(c).Wrap().Gap(8).Children(func() {
					quietButton(c, p, lucide.RefreshCw(), "Retry", a.refreshGraph)
					quietButton(c, p, lucide.ArrowLeft(), "Diary graph", func() { a.selectPage(pageGraph) })
				})
			})
		})
		return
	}

	narrow := w > 0 && w < 1160
	inspectorW := float32(332)
	searchW := float32(196)
	titleSize := float32(32)
	if narrow {
		inspectorW = 300
		titleSize = 30
	}

	tab := a.activeGraphTab()
	reactMode := tab == "session" || tab == "memory"

	ui.Row(c).Fill().MinWidth(0).MinHeight(0).Children(func() {
		ui.Column(c).Grow(1).MinWidth(0).FillHeight().Padding(24, 20, 20, 20).Gap(14).Children(func() {
			if route.root() {
				titleText := "Diary graph"
				switch tab {
				case "session":
					titleText = "Session graph"
				case "memory":
					titleText = "Memory graph"
				}
				scopePills := func() {
					ui.Row(c).AlignItems(ui.Center).Gap(2).Children(func() {
						pillTab(c, p, "Session", tab == "session", func() { a.setGraphScope("session") })
						pillTab(c, p, "Memory", tab == "memory", func() { a.setGraphScope("memory") })
						pillTab(c, p, "Diary", tab == "diary", func() { a.setGraphScope("diary") })
					})
				}
				searchBox := func(fill bool) {
					tb := components.TextBox(c, &a.graphSearch, components.TextBoxOptions{LeadingIcon: lucide.Search()}).
						Label("Search diary").Placeholder("Search diary…").
						Height(34).Radius(17).OnChange(func() {
						a.inspectNode("")
						a.refreshGraph()
					})
					if fill {
						tb.FillWidth()
					} else {
						tb.Width(searchW)
					}
				}
				detailedSwitch := func() {
					ui.Row(c).AlignItems(ui.Center).Gap(8).Shrink(0).Children(func() {
						ui.Text(c, "Detailed").FontSize(13).TextColor(p.Muted).SingleLine()
						sw := sunbeam.Switch(c, &a.graphDetailed).Label("Detailed view")
						if sw.Clicked() {
							a.detailCameraKey = ""
						}
					})
				}
				if narrow {
					ui.Column(c).FillWidth().Gap(10).Children(func() {
						ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
							pageTitle(c, p, titleText).FontSize(titleSize).LetterSpacing(-0.6).SingleLine().Shrink(0)
							ui.Spacer(c)
							scopePills()
						})
						if !reactMode {
							searchBox(true)
						} else {
							ui.Row(c).FillWidth().Justify(ui.End).Children(detailedSwitch)
						}
					})
				} else {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(12).Children(func() {
						pageTitle(c, p, titleText).FontSize(titleSize).LetterSpacing(-0.64).SingleLine().Shrink(0)
						ui.Box(c).Margin(2, 0, 0, 2).Children(scopePills)
						ui.Spacer(c)
						if !reactMode {
							searchBox(false)
						} else {
							detailedSwitch()
						}
					})
				}
			} else {
				ui.Column(c).FillWidth().Gap(6).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
						quietButton(c, p, lucide.ArrowLeft(), "Diary graph", func() {
							if route.focus != "" {
								a.selectPage(pageGraph)
								return
							}
							index := a.historyIndex - 1
							if route.step != "" {
								index--
							}
							a.moveTo(index)
						})
						if route.step != "" {
							components.Icon(c, lucide.ChevronRight()).Size(14, 14).TextColor(p.Muted)
							quietButton(c, p, nil, "Evidence", a.goBack)
						}
						components.Icon(c, lucide.ChevronRight()).Size(14, 14).TextColor(p.Muted)
						if reactMode || route.step != "" || (route.focus != "" && (strings.HasPrefix(route.focus, "M0:") || strings.HasPrefix(a.selectedNodeID, "M0:"))) {
							sectionTitle(c, p, "Source")
						} else {
							sectionTitle(c, p, "Evidence")
						}
						ui.Spacer(c)
						if reactMode || len(a.graphData.Nodes) > 0 {
							ui.Row(c).AlignItems(ui.Center).Gap(8).Shrink(0).Children(func() {
								ui.Text(c, "Detailed").FontSize(13).TextColor(p.Muted).SingleLine()
								sw := sunbeam.Switch(c, &a.graphDetailed).Label("Detailed view")
								if sw.Clicked() {
									a.detailCameraKey = ""
								}
							})
						} else {
							components.IconButton(c, lucide.RefreshCw(), "Refresh graph", components.IconButtonPlain).OnClick(a.refreshGraph)
						}
					})
					if reactMode && len(a.reactGraph.Nodes) > 0 {
						th := a.activeReActThread(a.reactGraph)
						subLabel := th.Title
						if subLabel == "" && th.SourceID != "" {
							subLabel = "M0:" + th.SourceID
						}
						ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Padding(0, 2).Children(func() {
							ui.Text(c, "M0 · E").Font("JetBrains Mono").FontSize(12).FontWeight(500).TextColor(p.Muted).SingleLine().Shrink(0)
							if subLabel != "" {
								ui.Text(c, "·").FontSize(12).TextColor(p.Muted).Shrink(0)
								ui.Text(c, subLabel).FontWeight(500).FontSize(13).TextColor(p.Muted).SingleLine().Ellipsis("…").MinWidth(0).Grow(1)
							} else {
								ui.Spacer(c)
							}
							ui.Row(c).AlignItems(ui.Center).Gap(2).Shrink(0).Children(func() {
								pillTab(c, p, "Session", tab == "session", func() { a.setFocusedReActMode("session") })
								pillTab(c, p, "Memory", tab == "memory", func() { a.setFocusedReActMode("memory") })
							})
						})
					} else if len(a.graphData.Nodes) > 0 {
						rootNode := a.graphData.Nodes[0]
						ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Padding(0, 2).Children(func() {
							ui.Text(c, rootNode.Layer).Font("JetBrains Mono").FontSize(12).FontWeight(500).TextColor(p.Muted).SingleLine()
							ui.Text(c, "·").FontSize(12).TextColor(p.Muted)
							ui.Text(c, rootNode.Label).FontWeight(500).FontSize(13).TextColor(p.Muted).SingleLine().Ellipsis("…").MinWidth(0).Grow(1)
						})
					}
				})
			}

			ui.Box(c).Grow(1).FillWidth().MinHeight(0).Children(func() {
				if reactMode {
					if len(a.reactGraph.Nodes) != 0 {
						a.renderReActCanvas(c, p)
						return
					}
				} else if len(a.graphData.Nodes) != 0 {
					if !route.root() && a.graphDetailed {
						a.renderDetailedProjectionFlow(c, p, route)
						return
					}
					a.renderNetwork(c, p, route, &state.clusterGraphState)
					return
				}
				styleGraphStage(ui.Box(c).Fill(), p, a.graph3D).Children(func() {
					ui.Column(c).Fill().Center().Padding(24).Children(func() {
						switch {
						case a.graphLoading:
							ui.Row(c).AlignItems(ui.Center).Gap(10).Padding(12, 18).Radius(14).
								Background(p.Card).Border(1, p.Border).Children(func() {
								sunbeam.Spinner(c).Label("Loading graph")
								ui.Text(c, "Loading graph…").FontSize(14).TextColor(p.Muted)
							})
						case a.graphSearch != "":
							ui.Column(c).MaxWidth(340).Padding(24, 28).Gap(14).Radius(20).
								Background(p.Card).Border(1, p.Border).Children(func() {
								ui.Column(c).FillWidth().Gap(4).Children(func() {
									sectionTitle(c, p, "No matching entries")
									ui.Text(c, "Try another keyword or clear the search filter.").FontSize(13).LineHeight(1.5).TextColor(p.Muted)
								})
								ui.Row(c).Gap(8).Children(func() {
									quietButton(c, p, nil, "Clear search", func() { a.graphSearch = ""; a.refreshGraph() })
								})
							})
						default:
							ui.Column(c).MaxWidth(360).Padding(24, 28).Gap(14).Radius(20).
								Background(p.Card).Border(1, p.Border).Children(func() {
								ui.Column(c).FillWidth().Gap(4).Children(func() {
									sectionTitle(c, p, "No visible diary entries")
									ui.Text(c, "Create or distill a memory to see its provenance network here.").FontSize(13).LineHeight(1.5).TextColor(p.Muted)
								})
								ui.Row(c).Wrap().Gap(8).Children(func() {
									quietButton(c, p, lucide.BookOpen(), "Open memories", func() { a.selectPage(pageMemories) })
									quietButton(c, p, lucide.RefreshCw(), "Refresh", a.refreshGraph)
								})
							})
						}
					})
				})
			})
		})

		ui.Column(c).Width(inspectorW).FillHeight().Shrink(0).Background(p.Card).BorderWidth(0, 0, 0, 1).BorderColor(p.Border).Children(func() {
			scrollKey := "diary-inspector-" + a.selectedNodeID
			if reactMode {
				scrollKey = "react-inspector-" + a.reactSelectedID
			}
			components.ScrollView(c.Key(scrollKey), components.ScrollViewOptions{}).Fill().Children(func() {
				ui.Column(c).FillWidth().Padding(24, 20, 28, 20).Gap(20).Children(func() {
					if reactMode {
						a.reactInspector(c, p)
						return
					}
					a.diaryInspector(c, p, route, &state.clusterGraphState)
				})
			})
		})
	})
}

func inspectorMetaRow(c *ui.Context, p deskColors, label, value string) {
	if value == "" {
		return
	}
	ui.Column(c).FillWidth().Gap(2).Children(func() {
		ui.Text(c, label).FontSize(12).TextColor(p.Muted)
		ui.Text(c, value).Font("JetBrains Mono").FontSize(12).LineHeight(1.45).TextColor(p.Ink).Selectable()
	})
}

func (a *application) diaryInspector(c *ui.Context, p deskColors, route graphLocation, state *clusterGraphState) {
	if a.graphLoading {
		ui.Row(c).AlignItems(ui.Center).Gap(10).Children(func() {
			sunbeam.Spinner(c).Label("Checking visibility")
			ui.Text(c, "Checking visibility…").FontSize(14).TextColor(p.Muted)
		})
		return
	}
	useSyncedState := (route.root() || !a.graphDetailed) && state.isSyncedWith(a.graphData)
	var sel store.GraphNode
	if a.selectedNodeID != "" {
		if useSyncedState {
			sel, _ = state.lookupRawNode(a.graphData.Nodes, a.selectedNodeID)
		} else {
			for i := range a.graphData.Nodes {
				if a.graphData.Nodes[i].ID == a.selectedNodeID {
					sel = a.graphData.Nodes[i]
				}
			}
		}
	}

	var fallbackDegree map[string]int
	nodeDegree := func(id string) int {
		if useSyncedState {
			return state.rawDegree(id)
		}
		if fallbackDegree == nil {
			fallbackDegree = make(map[string]int, len(a.graphData.Nodes))
			for i := range a.graphData.Edges {
				e := &a.graphData.Edges[i]
				fallbackDegree[e.Source]++
				fallbackDegree[e.Target]++
			}
		}
		return fallbackDegree[id]
	}

	if sel.ID == "" {
		if route.root() {
			ui.Column(c).FillWidth().Gap(6).Children(func() {
				heading := "Diary entries"
				if a.isSessionGraph() {
					heading = "Session clusters"
				}
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
					sectionTitle(c, p, heading)
					ui.Spacer(c)
					if len(a.graphData.Nodes) > 0 {
						ui.Row(c).Height(22).Padding(0, 8).Radius(11).Center().Background(p.Well).Children(func() {
							ui.Text(c, fmt.Sprint(len(a.graphData.Nodes))).Font("JetBrains Mono").FontSize(12).TextColor(p.Muted).SingleLine()
						})
					}
				})
				if len(a.graphData.Nodes) > 0 {
					hint := "Select an entry to see its links. Double-click to explore the evidence."
					if a.isSessionGraph() {
						hint = "SMASH $0 session directory grouped by workspace. Double-click a session to explore its execution graph."
					} else if a.graph3D {
						hint = "Drag to orbit in 3D. Select an entry or double-click to explore evidence."
					}
					ui.Text(c, hint).FontSize(13).LineHeight(1.5).TextColor(p.Muted)
				}
			})
		}
	} else {
		// Group 1: Node identity
		ui.Column(c).FillWidth().Gap(6).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				kindColor, _ := diaryNodeStyleForRoute(p, route, sel, false)
				ui.Row(c).Height(24).Padding(0, 9).Radius(12).AlignItems(ui.Center).Gap(6).Background(p.Well).Shrink(0).Children(func() {
					ui.Box(c).Size(7, 7).Radius(4).Background(kindColor).Shrink(0)
					ui.Text(c, sel.Layer+" · "+sel.SubKind).FontSize(12).FontWeight(500).TextColor(p.Ink).SingleLine()
				})
				ui.Spacer(c)
				if route.root() {
					quietButton(c, p, lucide.List(), "Entries", func() { a.inspectNode("") })
				}
			})
			ui.Text(c, sel.Label).FontSize(20).FontWeight(500).LetterSpacing(-0.2).LineHeight(1.25).TextColor(p.Ink).Margin(4, 0, 0, 0)
			if strings.TrimSpace(sel.Subtitle) != "" {
				ui.Text(c, sel.Subtitle).FontSize(13).LineHeight(1.45).TextColor(p.Muted)
			}
		})

		// Group 2: Primary navigation actions (always natural pill widths)
		anchor, _ := sel.Properties["anchor"].(string)
		thread, _ := sel.Properties["thread_id"].(string)
		hasNavActions := (route.root() && (anchor != "" || sel.Layer == "M0")) ||
			(!route.root() && ((route.focus != "" && sel.Layer == "E") || (sel.Layer == "E" && route.step == "") || thread != ""))
		if hasNavActions {
			ui.Row(c).FillWidth().Wrap().Gap(8).Children(func() {
				if route.root() {
					if anchor != "" {
						primaryButton(c, p, "Dig into evidence", func() {
							a.dig(sel.ID)
						})
						quietButton(c, p, lucide.BookOpen(), "Open memory", func() {
							a.navigate(location{page: pageMemories, memory: &store.Memory{Doc: sel.RawID, ID: anchor}})
						})
					} else if sel.Layer == "M0" {
						primaryButton(c, p, "Explore execution", func() {
							a.dig(sel.ID)
						})
						if thread != "" {
							quietButton(c, p, lucide.MessagesSquare(), "Open conversation", func() {
								a.navigate(location{page: pageThreads, thread: &store.Thread{ThreadID: thread, Title: sel.Label}})
							})
							quietButton(c, p, lucide.Sparkles(), "Distill", func() {
								a.distillThread(thread)
							})
						}
					}
				} else {
					if route.focus != "" && sel.Layer == "E" {
						primaryButton(c, p, "Open source", func() { a.dig(sel.ID) })
					} else if sel.Layer == "E" && route.step == "" {
						primaryButton(c, p, "Dig to source", func() {
							a.dig(sel.ID)
						})
					}
					if thread != "" {
						quietButton(c, p, lucide.MessagesSquare(), "Open conversation", func() {
							a.navigate(location{page: pageThreads, thread: &store.Thread{ThreadID: thread, Title: sel.Label}})
						})
					}
				}
			})
		}

		// Group 3: Provenance record well
		ui.Column(c).FillWidth().Padding(12, 14).Gap(8).Radius(12).Background(p.Well).Children(func() {
			inspectorMetaRow(c, p, "Identifier", sel.ID)
			if sel.Layer == "D" && anchor != "" {
				inspectorMetaRow(c, p, "Anchor", anchor)
			}
			if ws, _ := sel.Properties["workspace"].(string); ws != "" {
				inspectorMetaRow(c, p, "Workspace", ws)
			}
			if turns, ok := sel.Properties["turn_count"].(float64); ok && turns > 0 {
				arts, _ := sel.Properties["artifact_count"].(float64)
				inspectorMetaRow(c, p, "Execution", fmt.Sprintf("%.0f turns · %.0f E-artifacts", turns, arts))
			}
			if !route.root() {
				if ids, ok := sel.Properties["projection_ids"].([]string); ok {
					for _, id := range ids {
						inspectorMetaRow(c, p, "Projection", id)
					}
				}
				for _, n := range a.graphData.Nodes {
					if n.Layer == "E" && (n.ID == sel.ID || n.ID == route.step || (sel.Layer == "M0" && n.ID == route.focus)) {
						inspectorMetaRow(c, p, "Projection", fmt.Sprint(n.Properties["projection_id"]))
						inspectorMetaRow(c, p, "Byte span", fmt.Sprintf("Bytes %v–%v", n.Properties["byte_start"], n.Properties["byte_end"]))
						if digest, _ := n.Properties["digest"].(string); len(digest) >= 12 {
							inspectorMetaRow(c, p, "Digest", "SHA-256  "+digest[:12]+"…")
						}
					}
				}
			}
		})

		// Group 4: Verification & analysis tools
		ui.Column(c).FillWidth().Gap(8).Children(func() {
			ui.Text(c, "Verification").FontSize(12).FontWeight(500).TextColor(p.Muted)
			ui.Row(c).FillWidth().Wrap().Gap(8).Children(func() {
				if sel.Layer == "D" && anchor != "" {
					quietButton(c, p, lucide.ShieldCheck(), "Check dependencies", func() { a.runClosureCheck(anchor) })
					quietButton(c, p, lucide.GitBranch(), "Backtrace", func() { a.runAnalyzer("backtrace", "D:"+anchor) })
				}
				quietButton(c, p, lucide.Activity(), "Check impact", func() { a.runAnalyzer("blast_radius", sel.ID) })
			})
			if sel.Layer == "D" && anchor != "" {
				a.dependencySummary(c, p)
			}
			if a.analysisResult != nil {
				title := "Analysis"
				switch a.analysisResult.Analyzer {
				case "backtrace":
					title = "Backtrace"
				case "blast_radius":
					title = "Impact"
				case "rewound_contrasts":
					title = "Contrasts"
				}
				ui.Column(c).FillWidth().Padding(12, 14).Gap(6).Radius(12).Background(p.Well).Border(1, p.Border).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
						ui.Text(c, title).FontSize(12).FontWeight(500).TextColor(p.Ink)
						if n := len(a.analysisResult.HighlightNodes); n > 0 {
							ui.Text(c, fmt.Sprintf("%d\u00A0nodes", n)).Font("JetBrains Mono").FontSize(12).TextColor(p.Muted)
						}
						ui.Spacer(c)
						ui.Text(c, "Clear").FontSize(12).TextColor(p.Muted).Cursor(ui.CursorPointer).OnClick(func() { a.analysisResult = nil })
					})
					ui.Text(c, a.analysisResult.Summary).FontSize(13).LineHeight(1.5).TextColor(p.Ink).Selectable()
				})
			}
		})
	}

	// Group 5: Connections / Projection / Clustered Diary entries list
	var links map[string][]string
	if sel.ID != "" {
		links = map[string][]string{}
		for i := range a.graphData.Edges {
			e := &a.graphData.Edges[i]
			other, dir := "", ""
			switch sel.ID {
			case e.Source:
				other, dir = e.Target, "→ "
			case e.Target:
				other, dir = e.Source, "← "
			default:
				continue
			}
			label := dir + strings.ReplaceAll(e.Kind, "_", " ")
			if e.Origin == "inferred" {
				label += " · inferred"
			}
			if e.TargetAnchor != "" {
				label += " · " + e.TargetAnchor
			}
			links[other] = append(links[other], label)
		}
	}

	renderEntryRow := func(n store.GraphNode, relations []string) {
		bg := ui.Transparent
		if n.ID == sel.ID {
			bg = p.Selected
		}
		row := ui.Row(c.Key(n.ID)).FillWidth().AlignItems(ui.Start).Padding(9, 10).Radius(10).Gap(10).
			Focusable().Cursor(ui.CursorPointer).OnClick(func() { a.inspectNode(n.ID) })
		if n.ID != sel.ID && (row.Hovered() || row.FocusVisible()) {
			bg = p.Well
		}
		row.Background(bg).Children(func() {
			color, _ := diaryNodeStyleForRoute(p, route, n, n.ID == sel.ID)
			if n.ID != sel.ID {
				if cc, ok := state.NodeColor(n.ID); ok {
					color = cc
				}
			}
			ui.Box(c).Size(8, 8).Radius(4).Margin(5, 0, 0, 0).Shrink(0).Background(color)
			ui.Column(c).MinWidth(0).Grow(1).Gap(2).Children(func() {
				ui.Text(c, n.Label).FontSize(14).FontWeight(500).LineHeight(1.35).TextColor(p.Ink)
				detail := n.Layer + " · " + n.SubKind
				if sel.ID == "" {
					if deg := nodeDegree(n.ID); deg > 0 {
						unit := "links"
						if deg == 1 {
							unit = "link"
						}
						detail += fmt.Sprintf("  ·  %d\u00A0%s", deg, unit)
					}
				}
				ui.Text(c, detail).FontSize(12).TextColor(p.Muted)
				for _, relation := range relations {
					ui.Text(c, relation).Font("JetBrains Mono").FontSize(12).LineHeight(1.4).TextColor(p.Muted)
				}
			})
		})
	}

	// Overview on clustered Diary graph: group entries by detected cluster.
	// Cap visible sidebar rows on large graphs so 8K-node constellations never
	// materialize tens of thousands of off-screen rows per frame.
	if route.root() && sel.ID == "" && state.ClusterCount() > 1 {
		var fallbackNodeByID map[string]store.GraphNode
		if !useSyncedState {
			fallbackNodeByID = make(map[string]store.GraphNode, len(a.graphData.Nodes))
			for i := range a.graphData.Nodes {
				fallbackNodeByID[a.graphData.Nodes[i].ID] = a.graphData.Nodes[i]
			}
		}
		const maxClustersShown = 32
		const maxMembersPerCluster = 8
		const maxTotalRows = 120
		ui.Column(c).FillWidth().Gap(16).Children(func() {
			totalRows := 0
			shownClusters := 0
			for ci := range state.clusters {
				if shownClusters >= maxClustersShown || totalRows >= maxTotalRows {
					break
				}
				cl := &state.clusters[ci]
				clCount := len(cl.members)
				shownClusters++
				ui.Column(c.Key(fmt.Sprintf("cluster-%d", cl.id))).FillWidth().Gap(4).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Padding(0, 4, 2, 4).Children(func() {
						ui.Box(c).Size(6, 6).Radius(3).Background(cl.color).Shrink(0)
						ui.Text(c, cl.label).FontSize(12).FontWeight(500).TextColor(p.Muted).SingleLine().Ellipsis("…").MinWidth(0).Grow(1)
						ui.Text(c, fmt.Sprint(clCount)).Font("JetBrains Mono").FontSize(12).TextColor(p.Tertiary).SingleLine()
					})
					memberLimit := maxMembersPerCluster
					if len(a.graphData.Nodes) <= 120 {
						memberLimit = clCount
					}
					drawnInCluster := 0
					for _, memberIdx := range cl.members {
						if drawnInCluster >= memberLimit || totalRows >= maxTotalRows {
							break
						}
						if memberIdx < 0 || memberIdx >= len(state.nodes) {
							continue
						}
						var (
							n  store.GraphNode
							ok bool
						)
						if useSyncedState {
							rawIdx := state.nodes[memberIdx].rawIdx
							if rawIdx >= 0 && rawIdx < len(a.graphData.Nodes) {
								n, ok = a.graphData.Nodes[rawIdx], true
							}
						} else {
							n, ok = fallbackNodeByID[state.nodes[memberIdx].id]
						}
						if ok {
							renderEntryRow(n, nil)
							drawnInCluster++
							totalRows++
						}
					}
					if remaining := clCount - drawnInCluster; remaining > 0 {
						ui.Text(c, fmt.Sprintf("+%d more in cluster · click canvas or search", remaining)).
							FontSize(11).TextColor(p.Tertiary).Padding(2, 8)
					}
				})
			}
			if len(state.clusters) > shownClusters {
				ui.Text(c, fmt.Sprintf("+%d more clusters · click canvas or search to inspect", len(state.clusters)-shownClusters)).
					FontSize(12).TextColor(p.Muted)
			}
		})
		return
	}

	ui.Column(c).FillWidth().Gap(8).Children(func() {
		if !route.root() {
			if len(a.graphData.Nodes) == 1 {
				ui.Text(c, "No related steps in this view.").FontSize(13).TextColor(p.Muted)
			} else {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
					sectionTitle(c, p, "Projection").FontSize(17)
					ui.Spacer(c)
					ui.Row(c).Height(22).Padding(0, 8).Radius(11).Center().Background(p.Well).Children(func() {
						ui.Text(c, fmt.Sprint(len(a.graphData.Nodes))).Font("JetBrains Mono").FontSize(12).TextColor(p.Muted).SingleLine()
					})
				})
			}
		} else if sel.ID != "" {
			sectionTitle(c, p, fmt.Sprintf("Connections (%d)", len(links))).FontSize(17)
		}

		ui.Column(c).FillWidth().Gap(4).Children(func() {
			const maxSidebarRows = 120
			shown := 0
			totalMatching := 0
			for i := range a.graphData.Nodes {
				n := &a.graphData.Nodes[i]
				relations := links[n.ID]
				if sel.ID != "" && (len(a.graphData.Nodes) == 1 || (route.root() && len(relations) == 0)) {
					continue
				}
				totalMatching++
				if shown < maxSidebarRows || n.ID == sel.ID {
					renderEntryRow(*n, relations)
					shown++
				}
			}
			if totalMatching > shown {
				ui.Text(c, fmt.Sprintf("Showing %d of %d entries · click canvas or search to inspect any node", shown, totalMatching)).
					FontSize(12).TextColor(p.Muted)
			}
		})
	})
}
