package main

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components"
	"github.com/oneo-me/onevra/source/components/graph"
	"github.com/pi-dal/smashmem/internal/store"
)

func (a *application) viewThreeLayerGraph(c *ui.Context, p ledgerColors) {
	ui.Column(c).Grow(1).FillWidth().MinHeight(0).Children(func() {
		// Top Layer & Mode Toolbar
		ui.Row(c).FillWidth().Padding(10, 16).Gap(8).AlignItems(ui.Center).
			Background(p.Surface).Border(0.5, p.Border).Children(func() {
			// Mode switch: Layered 3-Tier vs Interactive Force Graph
			if a.graphMode == "layered" {
				primaryBtn(c, "Layered 3-Tier").OnClick(func() { a.graphMode = "layered" })
				outlineBtn(c, "Force Network").OnClick(func() { a.graphMode = "force" })
			} else {
				outlineBtn(c, "Layered 3-Tier").OnClick(func() { a.graphMode = "layered" })
				primaryBtn(c, "Force Network").OnClick(func() { a.graphMode = "force" })
			}

			a.layerToggleBtn(c, p, "D", fmt.Sprintf("D Closure (%d)", a.graphData.Counts["D"]), a.showD, func() {
				a.showD = !a.showD
				a.refreshCurrentPage()
			})
			a.layerToggleBtn(c, p, "E", fmt.Sprintf("E Hypergraph (%d)", a.graphData.Counts["E"]), a.showE, func() {
				a.showE = !a.showE
				a.refreshCurrentPage()
			})
			a.layerToggleBtn(c, p, "M0", fmt.Sprintf("M0 Sources (%d)", a.graphData.Counts["M0"]), a.showM0, func() {
				a.showM0 = !a.showM0
				a.refreshCurrentPage()
			})
			a.layerToggleBtn(c, p, "OVERLAY", fmt.Sprintf("Overlays (%d)", a.graphData.Counts["OVERLAY"]), a.showOverlays, func() {
				a.showOverlays = !a.showOverlays
				a.refreshCurrentPage()
			})

			ui.Spacer(c)

			ui.Row(c).Width(200).Children(func() {
				components.TextBox(c, &a.graphSearch, components.TextBoxOptions{}).Placeholder("Filter nodes...").OnSubmit(func() {
					a.refreshCurrentPage()
				})
			})
			outlineBtn(c, "Drift Audit").OnClick(func() { a.runAnalyzer("drift_audit", "") })
		})

		// Main Split: Graph Stage (left) + Provenance & Extensibility Inspector (right)
		ui.Row(c).Grow(1).FillWidth().MinHeight(0).AlignItems(ui.Stretch).Children(func() {
			// Left Graph Stage
			ui.Column(c).Grow(1).MinWidth(0).FillHeight().MinHeight(0).Padding(14, 16).Gap(10).Children(func() {
				if a.graphMode == "force" {
					a.renderForceGraph(c, p)
				} else {
					a.renderLayeredThreeTier(c, p)
				}
				// Footer metrics bar
				ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
					ui.Text(c, fmt.Sprintf("Nodes: %d  Edges: %d  Edge Vocabulary: %d  Overlays: %d",
						len(a.graphData.Nodes), len(a.graphData.Edges), len(a.graphData.EdgeTypes), len(a.graphData.Overlays))).
						FontSize(12).TextColor(p.Muted)
					if len(a.highlightNodes) > 0 {
						ghostBtn(c, "Clear Highlight").OnClick(func() {
							a.highlightNodes = map[string]bool{}
							a.analysisResult = nil
						})
					}
				})
			})

			// Right Provenance & Extensibility Inspector (340px)
			ui.Column(c).Width(340).FillHeight().MinHeight(0).Background(p.Surface).Border(0.5, p.Border).Children(func() {
				components.ScrollView(c, components.ScrollViewOptions{}).Fill().Children(func() {
					a.renderGraphInspector(c, p)
				})
			})
		})
	})
}

func (a *application) layerToggleBtn(c *ui.Context, p ledgerColors, layer, label string, on bool, fn func()) {
	bg := p.Fill
	fg := p.Muted
	if on {
		switch layer {
		case "D":
			fg, bg = p.LayerD, p.LayerDBG
		case "E":
			fg, bg = p.LayerE, p.LayerEBG
		case "M0":
			fg, bg = p.LayerM0, p.LayerM0BG
		case "OVERLAY":
			fg, bg = p.LayerOV, p.LayerOVBG
		}
	}
	components.Button(c, label, components.ButtonGhost).FontSize(12).
		Background(bg).TextColor(fg).Padding(4, 8).Radius(6).OnClick(fn)
}

func (a *application) renderLayeredThreeTier(c *ui.Context, p ledgerColors) {
	components.ScrollView(c, components.ScrollViewOptions{}).Grow(1).FillWidth().MinHeight(0).Children(func() {
		ui.Column(c).FillWidth().Gap(12).Children(func() {
			if len(a.graphData.Nodes) == 0 {
				cardBox(c, p).Children(func() {
					ui.Text(c, "Three-Layer Graph is empty").FontSize(14).Bold().TextColor(p.Ink)
					ui.Text(c, "Import agent sessions (pi, codex, claude, agy) or add a Layer-D memory to populate M0, E, and D.").FontSize(13).TextColor(p.Muted)
					ui.Row(c).Gap(8).Children(func() {
						primaryBtn(c, "Import 4 Agents").OnClick(func() { a.runImport("all") })
						outlineBtn(c, "Go to Memories").OnClick(func() { a.selectPage(pageMemories) })
					})
				})
				return
			}

			if a.showD {
				a.renderLayerBand(c, p, "D", "LAYER D — Cross-Session Dependency Closure (Cl_T & Typed Links)", p.LayerD, p.LayerDBG)
			}
			if a.showE {
				a.renderLayerBand(c, p, "E", "LAYER E — Session Execution Hypergraph (Vis → Out & Checkpoints)", p.LayerE, p.LayerEBG)
			}
			if a.showM0 {
				a.renderLayerBand(c, p, "M0", "LAYER M0 — Immutable Raw Sources & SHA-256 Byte Projections", p.LayerM0, p.LayerM0BG)
			}
			if a.showOverlays {
				a.renderLayerBand(c, p, "OVERLAY", "EXTENSIBLE OVERLAYS — Entities, Communities, Labels & Custom Plugins", p.LayerOV, p.LayerOVBG)
			}
		})
	})
}

func (a *application) renderLayerBand(c *ui.Context, p ledgerColors, layer, title string, fg, bg ui.Color) {
	var nodes []store.GraphNode
	for _, n := range a.graphData.Nodes {
		if n.Layer == layer {
			nodes = append(nodes, n)
		}
	}
	ui.Column(c.Key("band-"+layer)).FillWidth().Padding(12, 14).Gap(8).Radius(8).
		Background(bg.Alpha(0.45)).Border(0.5, fg.Alpha(0.35)).Children(func() {
		ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
			ui.Text(c, title).FontSize(12).Bold().TextColor(fg)
			ui.Text(c, fmt.Sprintf("%d nodes", len(nodes))).FontSize(12).TextColor(p.Muted)
		})
		if len(nodes) == 0 {
			ui.Text(c, "No nodes in this layer").FontSize(12).TextColor(p.Muted)
			return
		}
		// Render compact wrapped rows of up to 3 node cards per row
		for i := 0; i < len(nodes); i += 3 {
			end := min(i+3, len(nodes))
			ui.Row(c.Key(fmt.Sprintf("row-%s-%d", layer, i))).FillWidth().Gap(8).Children(func() {
				for _, n := range nodes[i:end] {
					n := n
					selected := a.selectedNodeID == n.ID
					highlighted := a.highlightNodes[n.ID]
					borderCol := p.Border
					cardBG := p.Surface
					borderW := float32(0.5)
					if n.Status == "withheld" {
						borderCol = p.Warn
						cardBG = p.WarnBG
						borderW = 1
					}
					if highlighted {
						borderCol = p.Ok
						borderW = 1.5
					}
					if selected {
						borderCol = fg
						borderW = 1.5
					}
					ui.Column(c.Key("node-"+n.ID)).Grow(1).MinWidth(0).Padding(8, 10).Gap(3).Radius(6).
						Background(cardBG).Border(borderW, borderCol).OnClick(func() {
						a.selectedNodeID = n.ID
					}).Children(func() {
						ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Gap(6).Children(func() {
							ui.Text(c, n.Label).FontSize(13).FontWeight(600).TextColor(p.Ink).SingleLine().Ellipsis("…").Grow(1)
							if n.Status == "withheld" {
								layerPill(c, p, "WARN", "WITHHELD")
							} else {
								layerPill(c, p, layer, n.SubKind)
							}
						})
						ui.Text(c, n.Subtitle).FontSize(12).TextColor(p.Muted).SingleLine().Ellipsis("…")
					})
				}
			})
		}
	})
}

func (a *application) renderForceGraph(c *ui.Context, p ledgerColors) {
	data := graph.Data{
		Nodes: make([]graph.Node, 0, len(a.graphData.Nodes)),
		Edges: make([]graph.Edge, 0, len(a.graphData.Edges)),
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
		data.Nodes = append(data.Nodes, graph.Node{
			ID:         n.ID,
			Label:      n.Label,
			Group:      n.Layer,
			Color:      col,
			LabelColor: p.Ink,
			Openable:   true,
		})
	}
	for _, e := range a.graphData.Edges {
		edgeCol := p.Border
		if e.PropagatesClosure {
			edgeCol = p.LayerD
		} else if e.CrossLayer {
			edgeCol = p.LayerE
		}
		data.Edges = append(data.Edges, graph.Edge{
			Source: e.Source,
			Target: e.Target,
			Style:  graph.EdgeStyle{Color: edgeCol, Distance: 110, Width: 1.2, Opacity: 0.55},
		})
	}
	ui.Column(c).Grow(1).FillWidth().MinHeight(380).Radius(8).
		Background(p.Surface).Border(0.5, p.Border).Children(func() {
		graph.View(c, &a.forceState, data, graph.Options{
			Label:     "SmashMem Three-Layer Force Graph",
			EmptyText: "No graph nodes loaded yet",
			Open: func(id string) {
				a.selectedNodeID = id
				if strings.HasPrefix(id, "D:") {
					a.runAnalyzer("backtrace", id)
				}
			},
		})
	})
}

func (a *application) renderGraphInspector(c *ui.Context, p ledgerColors) {
	ui.Column(c).FillWidth().Padding(14, 14).Gap(12).Children(func() {
		ui.Text(c, "Provenance & Extensibility").FontSize(14).Bold().TextColor(p.Ink)

		var sel *store.GraphNode
		for i := range a.graphData.Nodes {
			if a.graphData.Nodes[i].ID == a.selectedNodeID {
				sel = &a.graphData.Nodes[i]
				break
			}
		}

		if sel != nil {
			ui.Column(c).FillWidth().Padding(10, 10).Gap(6).Radius(6).Background(p.Fill).Border(0.5, p.Border).Children(func() {
				ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
					layerPill(c, p, sel.Layer, sel.Layer+" "+sel.SubKind)
					if sel.Status == "withheld" {
						layerPill(c, p, "WARN", sel.Reason)
					} else {
						layerPill(c, p, "OK", "Visible_T")
					}
				})
				ui.Text(c, sel.Label).FontSize(13).Bold().TextColor(p.Ink).Selectable()
				ui.Text(c, sel.ID).FontSize(12).TextColor(p.Muted).Selectable()
				ui.Text(c, sel.Subtitle).FontSize(12).TextColor(p.Muted)

				ui.Row(c).FillWidth().Gap(6).Padding(4, 0, 0, 0).Children(func() {
					if sel.Layer == "D" {
						primaryBtn(c, "Backtrace").OnClick(func() { a.runAnalyzer("backtrace", sel.ID) })
						outlineBtn(c, "Cl_T").OnClick(func() { a.runClosureCheck(sel.RawID) })
					}
					outlineBtn(c, "Blast").OnClick(func() { a.runAnalyzer("blast_radius", sel.ID) })
				})
			})

			// Connected edges for selected node
			var related []store.GraphEdge
			for _, e := range a.graphData.Edges {
				if e.Source == sel.ID || e.Target == sel.ID {
					related = append(related, e)
				}
			}
			ui.Text(c, fmt.Sprintf("Connected Edges (%d)", len(related))).FontSize(12).Bold().TextColor(p.Muted)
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
				ui.Row(c.Key(e.ID)).FillWidth().Padding(5, 8).Radius(4).Background(p.Canvas).Border(0.5, p.Border).
					Justify(ui.SpaceBetween).AlignItems(ui.Center).Gap(6).Children(func() {
					ui.Text(c, dir+" "+other).FontSize(12).TextColor(p.Ink).SingleLine().Ellipsis("…").Grow(1)
					layerPill(c, p, "D", e.Kind)
				})
			}
		} else {
			ui.Text(c, "Click any node in D, E, M0, or Overlays to inspect its cross-layer lineage.").FontSize(12).TextColor(p.Muted)
		}

		if a.analysisResult != nil {
			ui.Column(c).FillWidth().Padding(10, 10).Gap(4).Radius(6).Background(p.OkBG).Border(0.5, p.Ok).Children(func() {
				ui.Text(c, "Analyzer: "+a.analysisResult.Analyzer).FontSize(12).Bold().TextColor(p.Ok)
				ui.Text(c, a.analysisResult.Summary).FontSize(12).TextColor(p.Ink).Selectable()
			})
		}

		if a.closureResult != nil {
			ui.Column(c).FillWidth().Padding(10, 10).Gap(4).Radius(6).Background(p.LayerDBG).Border(0.5, p.LayerD).Children(func() {
				ui.Text(c, fmt.Sprintf("Closure Cl_T: %d admitted, %d withheld",
					len(a.closureResult.Closure.Nodes), len(a.closureResult.Withheld))).FontSize(12).Bold().TextColor(p.LayerD)
				for _, w := range a.closureResult.Withheld {
					ui.Text(c, "Withheld seed "+w.Seed.String()).FontSize(12).TextColor(p.Warn)
				}
			})
		}

		// Extension Panel: Register Custom Edge Type & Overlay right from the UI
		ui.Text(c, "Extend Three-Layer Graph").FontSize(12).Bold().TextColor(p.Muted).Padding(6, 0, 0, 0)
		ui.Column(c).FillWidth().Padding(10, 10).Gap(6).Radius(6).Background(p.Canvas).Border(0.5, p.Border).Children(func() {
			ui.Text(c, "Register Custom Edge Type").FontSize(12).FontWeight(600).TextColor(p.Ink)
			ui.Row(c).FillWidth().Gap(6).Children(func() {
				components.TextBox(c, &a.newEdgeName, components.TextBoxOptions{}).Placeholder("e.g. verifies").Grow(1)
				outlineBtn(c, "Add").OnClick(func() {
					name := strings.TrimSpace(a.newEdgeName)
					if name == "" {
						return
					}
					go func() {
						_ = a.postJSON("/api/v1/graph/edge-types", store.EdgeTypeDef{Name: name, Description: "Custom edge", Color: "#3e63dd", Directed: true}, nil)
						a.post(func() { a.newEdgeName = ""; a.noticeMsg = "Registered edge type " + name })
						a.refreshCurrentPage()
					}()
				})
			})
			ui.Text(c, "Create Custom Graph Overlay").FontSize(12).FontWeight(600).TextColor(p.Ink).Padding(4, 0, 0, 0)
			ui.Row(c).FillWidth().Gap(6).Children(func() {
				components.TextBox(c, &a.newOverlayName, components.TextBoxOptions{}).Placeholder("e.g. architecture").Grow(1)
				outlineBtn(c, "Add").OnClick(func() {
					name := strings.TrimSpace(a.newOverlayName)
					if name == "" {
						return
					}
					go func() {
						_ = a.postJSON("/api/v1/graph/overlays", store.OverlayDef{OverlayID: strings.ToLower(name), Name: name, Kind: "custom", Enabled: true, Color: "#5b3fd6"}, nil)
						a.post(func() { a.newOverlayName = ""; a.noticeMsg = "Created overlay " + name })
						a.refreshCurrentPage()
					}()
				})
			})
		})
	})
}
