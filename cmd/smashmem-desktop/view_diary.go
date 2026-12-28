package main

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components"
	"github.com/oneo-me/onevra/source/components/graph"
	"github.com/oneo-me/onevra/source/icons/lucide"
	"github.com/pi-dal/smashmem/internal/store"
)

type diaryCamera struct {
	graph.State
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
				a.inspectNode("M0:" + src)
				a.refreshGraph()
			}
		} else if route.root() && n.Layer == "D" {
			if anchor, _ := n.Properties["anchor"].(string); anchor != "" {
				a.navigate(location{page: pageGraph, graph: graphLocation{diary: id, anchor: anchor}})
			}
		} else if route.diary != "" && route.step == "" && n.Layer == "E" {
			a.navigate(location{page: pageGraph, graph: graphLocation{diary: route.diary, anchor: route.anchor, step: id}})
		}
		return
	}
}

func diaryNodeStyle(p deskColors, n store.GraphNode, selected bool) (ui.Color, float32) {
	if selected {
		return p.Ink, 19
	}
	switch n.Layer {
	case "E":
		return p.LayerE, 16
	case "M0":
		return p.Ok, 16
	}
	switch n.SubKind {
	case "decision":
		return p.Link, 17
	case "insight":
		return p.Ok, 17
	case "procedure":
		return p.Warn, 17
	default:
		return p.Muted, 15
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
	focus := route.focus + "|" + route.diary + "|" + route.step + "|" + a.graphSearch
	if w, h := c.Size(); state.w != w || state.h != h || state.focus != focus {
		*state = diaryCamera{w: w, h: h, focus: focus}
	}
	if a.graphFailed {
		ui.Column(c).Fill().Center().Gap(16).Children(func() {
			sectionTitle(c, p, "Graph unavailable")
			quietButton(c, p, lucide.RefreshCw(), "Retry", a.refreshGraph)
			quietButton(c, p, lucide.ArrowLeft(), "Diary graph", func() { a.selectPage(pageGraph) })
		})
		return
	}
	ui.Row(c).Fill().MinWidth(0).MinHeight(0).Children(func() {
		ui.Column(c).Grow(1).MinWidth(0).FillHeight().Padding(28, 20, 16, 20).Gap(14).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				if route.root() {
					pageTitle(c, p, "Diary graph").FontSize(34)
				} else {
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
						quietButton(c, p, nil, "Evidence", a.goBack)
					}
					components.Icon(c, lucide.ChevronRight()).Size(14, 14).TextColor(p.Muted)
					if route.step != "" || (route.focus != "" && strings.HasPrefix(a.selectedNodeID, "M0:")) {
						sectionTitle(c, p, "Source")
					} else {
						sectionTitle(c, p, "Evidence")
					}
				}
			})
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				if route.root() {
					components.TextBox(c, &a.graphSearch, components.TextBoxOptions{LeadingIcon: lucide.Search()}).Label("Search diary").Placeholder("Search diary…").Height(32).Radius(16).MinWidth(0).Grow(1).OnChange(func() {
						a.inspectNode("")
						a.refreshGraph()
					})
				} else if len(a.graphData.Nodes) > 0 {
					ui.Text(c, a.graphData.Nodes[0].Label).FontWeight(500).FontSize(14).TextColor(p.Ink).SingleLine().Ellipsis("…").MinWidth(0).Grow(1)
				} else {
					ui.Spacer(c)
				}
				if len(a.graphData.Nodes) > 0 {
					quietButton(c, p, lucide.Maximize(), "Fit graph", state.Fit)
				}
				components.IconButton(c, lucide.RefreshCw(), "Refresh graph", components.IconButtonPlain).OnClick(a.refreshGraph)
			})
			ui.Box(c).Grow(1).FillWidth().MinHeight(0).Children(func() {
				if len(a.graphData.Nodes) != 0 {
					a.renderNetwork(c, p, &state.State)
					return
				}
				ui.Column(c).Fill().Center().Gap(12).Children(func() {
					switch {
					case a.graphLoading:
						ui.Text(c, "Loading graph…").TextColor(p.Muted)
					case a.graphSearch != "":
						sectionTitle(c, p, "No matching entries")
						quietButton(c, p, nil, "Clear search", func() { a.graphSearch = ""; a.refreshGraph() })
					default:
						sectionTitle(c, p, "No visible diary entries")
						quietButton(c, p, lucide.BookOpen(), "Open memories", func() { a.selectPage(pageMemories) })
					}
				})
			})
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				count := len(a.graphData.Nodes)
				unit := "nodes"
				if route.root() {
					unit = "entries"
					if count == 1 {
						unit = "entry"
					}
				}
				link := "links"
				if len(a.graphData.Edges) == 1 {
					link = "link"
				}
				stats := fmt.Sprintf("%d %s  ·  %d %s", count, unit, len(a.graphData.Edges), link)
				if a.graphData.Counts["D"] == 200 || a.graphData.Counts["E"] == 200 || a.graphData.Counts["M0"] == 200 {
					stats += "  ·  Limit reached"
				}
				ui.Text(c, stats).FontSize(12).TextColor(p.Muted)
				ui.Spacer(c)
				hint := "Drag to pan  ·  Scroll to zoom"
				if id := state.Hovered(); id != "" {
					for _, n := range a.graphData.Nodes {
						if n.ID == id {
							hint = n.Label
							break
						}
					}
				}
				ui.Text(c, hint).MinWidth(0).SingleLine().Ellipsis("…").FontSize(12).TextColor(p.Muted)
			})
		})
		ui.Column(c).Width(310).FillHeight().Shrink(0).Background(p.Card).BorderWidth(0, 0, 0, 1).BorderColor(p.Border).Children(func() {
			components.ScrollView(c.Key("diary-inspector-"+a.selectedNodeID), components.ScrollViewOptions{}).Fill().Children(func() {
				ui.Column(c).FillWidth().Padding(32, 18).Gap(14).Children(func() { a.diaryInspector(c, p, route) })
			})
		})
	})
}

func (a *application) diaryInspector(c *ui.Context, p deskColors, route graphLocation) {
	if a.graphLoading {
		ui.Text(c, "Checking visibility…").TextColor(p.Muted)
		return
	}
	var sel store.GraphNode
	for _, n := range a.graphData.Nodes {
		if n.ID == a.selectedNodeID {
			sel = n
			break
		}
	}
	if sel.ID == "" {
		sectionTitle(c, p, "Diary entries")
		if len(a.graphData.Nodes) > 0 {
			ui.Text(c, "Select an entry to see its links. Double-click to explore the evidence.").FontSize(14).TextColor(p.Muted)
		}
	} else {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
			softTag(c, p, "neutral", sel.Layer+" · "+sel.SubKind)
			ui.Spacer(c)
			if route.root() {
				quietButton(c, p, lucide.List(), "Entries", func() { a.inspectNode("") })
			}
		})
		sectionTitle(c, p, sel.Label)
		ui.Text(c, sel.Subtitle).FontSize(13).TextColor(p.Muted)
		if route.root() {
			anchor, _ := sel.Properties["anchor"].(string)
			if anchor != "" {
				ui.Row(c).Wrap().Gap(8).Children(func() {
					primaryButton(c, p, "Dig into evidence", func() {
						a.dig(sel.ID)
					})
					quietButton(c, p, nil, "Open memory", func() {
						a.navigate(location{page: pageMemories, memory: &store.Memory{Doc: sel.RawID, ID: anchor}})
					})
				})
			}
		} else {
			if route.focus != "" && sel.Layer == "E" {
				primaryButton(c, p, "Open source", func() { a.dig(sel.ID) })
			} else if sel.Layer == "E" && route.step == "" {
				primaryButton(c, p, "Dig to source", func() {
					a.dig(sel.ID)
				})
			}
			if thread, _ := sel.Properties["thread_id"].(string); thread != "" {
				quietButton(c, p, lucide.MessagesSquare(), "Open conversation", func() {
					a.navigate(location{page: pageThreads, thread: &store.Thread{ThreadID: thread, Title: sel.Label}})
				})
			}
			if ids, ok := sel.Properties["projection_ids"].([]string); ok {
				for _, id := range ids {
					ui.Text(c, id).FontSize(13).TextColor(p.Ink).Selectable()
				}
			}
			for _, n := range a.graphData.Nodes {
				if n.Layer == "E" && (n.ID == sel.ID || n.ID == route.step || (sel.Layer == "M0" && n.ID == route.focus)) {
					ui.Text(c, fmt.Sprint(n.Properties["projection_id"])).FontSize(13).TextColor(p.Ink).Selectable()
					ui.Text(c, fmt.Sprintf("Bytes %v–%v", n.Properties["byte_start"], n.Properties["byte_end"])).FontSize(12).TextColor(p.Muted)
					if digest, _ := n.Properties["digest"].(string); len(digest) >= 12 {
						ui.Text(c, "SHA-256  "+digest[:12]+"…").FontSize(12).TextColor(p.Muted).Selectable()
					}
				}
			}
		}
		ui.Text(c, sel.ID).FontSize(12).TextColor(p.Tertiary).Selectable()
		if sel.Layer == "D" {
			if anchor, _ := sel.Properties["anchor"].(string); anchor != "" {
				ui.Text(c, anchor).FontSize(12).TextColor(p.Muted).Selectable()
				quietButton(c, p, lucide.ShieldCheck(), "Check dependencies", func() { a.runClosureCheck(anchor) })
				a.dependencySummary(c, p)
			}
		}
	}
	links := map[string][]string{}
	for _, e := range a.graphData.Edges {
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
		if e.TargetAnchor != "" {
			label += " · " + e.TargetAnchor
		}
		links[other] = append(links[other], label)
	}
	if !route.root() {
		if len(a.graphData.Nodes) == 1 {
			ui.Text(c, "No related steps in this view.").TextColor(p.Muted)
		} else {
			sectionTitle(c, p, "Projection")
		}
	} else if sel.ID != "" {
		sectionTitle(c, p, fmt.Sprintf("Connections (%d)", len(links)))
	}
	for _, n := range a.graphData.Nodes {
		relations := links[n.ID]
		if sel.ID != "" && (len(a.graphData.Nodes) == 1 || (route.root() && len(relations) == 0)) {
			continue
		}
		bg := ui.Transparent
		if n.ID == sel.ID {
			bg = p.Selected
		}
		row := ui.Row(c.Key(n.ID)).FillWidth().AlignItems(ui.Center).Padding(10, 8).Radius(10).Gap(10).Focusable().Cursor(ui.CursorPointer).OnClick(func() { a.inspectNode(n.ID) })
		if row.Hovered() || row.FocusVisible() {
			bg = p.Well
		}
		row.Background(bg).Children(func() {
			color, _ := diaryNodeStyle(p, n, n.ID == sel.ID)
			ui.Box(c).Size(9, 9).Radius(5).Shrink(0).Background(color)
			ui.Column(c).MinWidth(0).Grow(1).Gap(5).Children(func() {
				ui.Text(c, n.Label).FontSize(14).FontWeight(500).TextColor(p.Ink)
				detail := n.Layer + " · " + n.SubKind
				ui.Text(c, detail).FontSize(12).TextColor(p.Muted)
				for _, relation := range relations {
					ui.Text(c, relation).FontSize(12).TextColor(p.Muted)
				}
			})
		})
	}
	if sel.ID != "" {
		ui.Row(c).Wrap().Gap(6).Children(func() {
			if anchor, _ := sel.Properties["anchor"].(string); sel.Layer == "D" && anchor != "" {
				quietButton(c, p, nil, "Backtrace", func() { a.runAnalyzer("backtrace", "D:"+anchor) })
			}
			quietButton(c, p, nil, "Check impact", func() { a.runAnalyzer("blast_radius", sel.ID) })
		})
		if a.analysisResult != nil {
			ui.Text(c, a.analysisResult.Summary).FontSize(13).TextColor(p.Ink).Selectable()
		}
	}
}
