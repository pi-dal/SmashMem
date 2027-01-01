package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components"
	"github.com/oneo-me/onevra/source/icons/lucide"
	"github.com/pi-dal/smashmem/internal/store"
)

func readingPage(c *ui.Context, build func()) {
	components.ScrollView(c, components.ScrollViewOptions{}).Fill().Children(func() {
		ui.Column(c).FillWidth().Padding(46, 32, 64, 32).AlignItems(ui.Center).Children(func() {
			ui.Column(c).FillWidth().MaxWidth(880).Gap(22).Children(build)
		})
	})
}

// Keep the title and tools stationary while the result list scrolls.
func directory(c *ui.Context, p deskColors, title string, tools, rows func()) {
	ui.Column(c).Fill().MinWidth(0).MinHeight(0).Padding(46, 32, 0, 32).AlignItems(ui.Center).Children(func() {
		ui.Column(c).Fill().MaxWidth(880).MinHeight(0).Children(func() {
			pageTitle(c, p, title).Margin(0, 0, 22, 0)
			tools()
			components.ScrollView(c.Key(title), components.ScrollViewOptions{}).Grow(1).FillWidth().MinHeight(0).Margin(20, 0, 0, 0).Children(func() {
				ui.Column(c).FillWidth().Gap(10).Padding(0, 0, 32, 0).Children(rows)
			})
		})
	})
}

func collectionPath(page, escapedQuery string) string {
	return fmt.Sprintf("/api/v1/graph/layers?limit=200&d=0&e=%s&m0=%s&overlays=none&q=%s", bool01(page == pageArtifacts), bool01(page == pageLibrary), escapedQuery)
}

func (a *application) refreshCollection() {
	a.cancelCollectionRequest()
	a.collectionRequest++
	req := a.collectionRequest
	a.collection = nil
	a.errMsg = ""
	path := collectionPath(a.page, url.QueryEscape(a.collectionQuery))
	reqCtx, cancel := context.WithCancel(context.Background())
	a.collectionCancel = cancel
	go func() {
		var g store.ThreeLayerGraph
		err := a.getJSONCtx(reqCtx, path, &g)
		a.post(func() {
			if req != a.collectionRequest {
				return
			}
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				a.errMsg = err.Error()
				return
			}
			a.collection = append([]store.GraphNode{}, g.Nodes...)
		})
	}()
}

func collectionRowIcon(isArtifacts bool, subKind string) *ui.SVG {
	if isArtifacts {
		switch subKind {
		case "tool_call":
			return lucide.Wrench()
		case "tool_return":
			return lucide.Terminal()
		case "checkpoint", "summary":
			return lucide.Layers()
		case "message":
			return lucide.MessageSquare()
		default:
			return lucide.FileText()
		}
	}
	switch subKind {
	case "pi", "codex", "claude", "agy", "atif":
		return connectorIcon(subKind)
	default:
		return lucide.BookOpen()
	}
}

func (a *application) viewCollection(c *ui.Context, p deskColors) {
	kind := "E · Execution artifacts"
	directory(c, p, a.page, func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(14).Children(func() {
			if a.page == pageLibrary {
				pillTab(c, p, "Sources", !a.libraryByAgent, func() { a.libraryByAgent = false })
				pillTab(c, p, "By agent", a.libraryByAgent, func() { a.libraryByAgent = true })
			} else {
				ui.Text(c, kind).FontSize(14).TextColor(p.Muted)
			}
			ui.Spacer(c)
			components.TextBox(c, &a.collectionQuery, components.TextBoxOptions{LeadingIcon: lucide.Search()}).Placeholder("Search…").Label("Search " + a.page).Width(200).Height(32).Radius(16).OnChange(a.refreshCollection)
			components.IconButton(c, lucide.RefreshCw(), "Refresh", components.IconButtonPlain).OnClick(a.refreshCollection)
		})
	}, func() {
		if a.errMsg != "" {
			return
		}
		if a.collection == nil {
			ui.Text(c, "Loading…").TextColor(p.Muted)
			return
		}
		if len(a.collection) == 0 {
			ui.Text(c, "No matching records.").TextColor(p.Muted)
		}
		nodes := a.collection
		grouped := a.page == pageLibrary && a.libraryByAgent
		if grouped {
			nodes = append([]store.GraphNode(nil), nodes...)
			sort.SliceStable(nodes, func(i, j int) bool { return nodes[i].SubKind < nodes[j].SubKind })
		}
		for i, node := range nodes {
			if grouped && (i == 0 || node.SubKind != nodes[i-1].SubKind) {
				label := node.SubKind
				if label == "" {
					label = "Other"
				}
				ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
					components.Icon(c, connectorIcon(label)).Size(18, 18).TextColor(p.Muted)
					ui.Text(c, label).FontSize(15).FontWeight(500).TextColor(p.Ink)
				})
			}
			ui.Row(c.Key(node.ID)).FillWidth().Padding(14, 18).Gap(14).Radius(14).Background(p.Card).Border(1, p.Border).AlignItems(ui.Center).Children(func() {
				if node.Status == "withheld" {
					components.Icon(c, lucide.Shield()).Size(20, 20).TextColor(p.Warn)
				} else {
					components.Icon(c, collectionRowIcon(a.page == pageArtifacts, node.SubKind)).Size(20, 20).TextColor(p.Muted)
				}
				ui.Column(c).Grow(1).MinWidth(0).Gap(6).Children(func() {
					ui.Text(c, node.Label).FontSize(15).FontWeight(500).TextColor(p.Ink).SingleLine().Ellipsis("…")
					ui.Text(c, strings.TrimSpace(node.Subtitle)).FontSize(14).TextColor(p.Muted).SingleLine().Ellipsis("…")
				})
				if node.Status == "visible" {
					quietButton(c, p, lucide.GitGraph(), "View in graph", func() { a.openGraphNode(node.ID) })
				} else {
					softTag(c, p, "warn", "Withheld")
				}
			})
		}
	})
}
