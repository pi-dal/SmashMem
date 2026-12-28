package main

import (
	"fmt"

	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/icons/lucide"
)

func (a *application) canAsk() bool {
	del := a.closureResult
	if del == nil || len(del.Withheld) > 0 || len(del.Closure.Seeds) != 1 || del.Closure.Seeds[0].String() != a.ai.seed || len(del.Closure.Nodes) == 0 {
		return false
	}
	return a.dependencyBytes() <= 32*1024
}

func (a *application) dependencyBytes() int {
	size := 0
	for _, n := range a.closureResult.Closure.Nodes {
		size += len(n.Body)
	}
	return size
}

// Use the kernel's pinned delivery, never infer closure from the visible graph.
func (a *application) dependencySummary(c *ui.Context, p deskColors) {
	if a.closureChecking {
		ui.Text(c, "Checking dependencies…").FontSize(13).TextColor(p.Muted)
		return
	}
	del := a.closureResult
	if del == nil {
		return
	}
	surface(c, p).Children(func() {
		if len(del.Withheld) > 0 || len(del.Closure.Nodes) == 0 {
			ui.Text(c, "Context withheld").FontSize(14).FontWeight(600).TextColor(p.Warn)
			for _, seed := range del.Withheld {
				ui.Text(c, seed.Seed.String()).FontSize(13).TextColor(p.Ink).Selectable()
				for _, w := range seed.Withheld {
					ui.Text(c, fmt.Sprintf("%s@%d · %s", w.Doc, w.Revision, w.Reason)).FontSize(13).TextColor(p.Warn)
				}
			}
			return
		}
		label := fmt.Sprintf("%d verified entries", len(del.Closure.Nodes))
		if len(del.Closure.Nodes) == 1 {
			label = "1 verified entry"
		}
		ui.Row(c).FillWidth().Wrap().AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Text(c, label).FontSize(14).FontWeight(600).TextColor(p.Ok)
			links := fmt.Sprintf("%d links", len(del.Closure.Edges))
			if len(del.Closure.Edges) == 1 {
				links = "1 link"
			}
			ui.Text(c, fmt.Sprintf("%s · %d bytes", links, a.dependencyBytes())).FontSize(12).TextColor(p.Muted)
		})
		if a.page == pageAI && a.dependencyBytes() > 32*1024 {
			ui.Text(c, "This dependency set exceeds the 32 KiB limit. Choose a smaller memory.").FontSize(13).TextColor(p.Warn)
		}
		for _, node := range del.Closure.Nodes {
			ui.Column(c.Key(node.Anchor.String())).FillWidth().Gap(4).Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
					ui.Text(c, node.Anchor.String()).FontSize(13).TextColor(p.Ink).Grow(1).MinWidth(0).Selectable()
					if a.page != pageGraph {
						quietButton(c, p, lucide.GitGraph(), "Graph", func() { a.openDiary(node.Anchor.Doc, node.Anchor.String()) })
					}
				})
				if a.page == pageAI {
					ui.Text(c, node.Body).FontSize(13).TextColor(p.Muted).Selectable()
				}
			})
		}
		for _, e := range del.Closure.Edges {
			ui.Text(c, e.Src.String()+"  →  "+e.Kind+"  →  "+e.Dst.String()).FontSize(12).TextColor(p.Muted).Selectable()
		}
	})
}
