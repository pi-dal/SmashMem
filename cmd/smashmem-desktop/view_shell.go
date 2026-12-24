package main

import (
	"fmt"

	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components"
	"github.com/oneo-me/onevra/source/icons/lucide"
)

type navSpec struct {
	page  string
	label string
	icon  func() *ui.SVG
	count func(*application) string
}

var primaryNav = []navSpec{
	{pageWorkingMemory, "Working Memory", lucide.Sparkles, func(a *application) string {
		if len(a.wm.DayKey) == 10 {
			return a.wm.DayKey[5:]
		}
		return ""
	}},
	{pageGraph, "Three-Layer Graph", lucide.GitGraph, func(a *application) string { return "3L" }},
	{pageMemories, "Memories (D)", lucide.Database, func(a *application) string { return fmt.Sprintf("%d", a.status.Stats.MemoriesD) }},
	{pageThreads, "Threads (M0+E)", lucide.FileText, func(a *application) string { return fmt.Sprintf("%d", a.status.Stats.Threads) }},
}

var systemNav = []navSpec{
	{pageGuard, "Write Guard", lucide.Shield, func(a *application) string { return "W↑" }},
	{pageAPI, "API Inspector", lucide.Terminal, func(a *application) string { return ":14343" }},
	{pageSettings, "Settings & LLM", lucide.Settings, func(a *application) string { return "" }},
}

// view renders the standalone full window (used by headless tests and captures).
func (a *application) view(c *ui.Context) {
	c.SetTheme(a.frame(c))
	p := ledgerPalette(c.Theme().Dark)
	ui.Row(c).Fill().AlignItems(ui.Stretch).Background(p.Canvas).Children(func() {
		ui.Column(c).Width(232).FillHeight().Background(p.Sidebar).Border(0.5, p.Border).Children(func() {
			a.sidebar(c)
		})
		ui.Column(c).Grow(1).MinWidth(0).FillHeight().MinHeight(0).Children(func() {
			ui.Row(c).Height(44).Shrink(0).FillWidth().Padding(0, 16).AlignItems(ui.Center).
				Background(p.Canvas).Border(0.5, p.Border).Children(func() {
				a.windowTitle(c)
			})
			a.workspace(c)
		})
	})
}

func (a *application) sidebar(c *ui.Context) {
	p := ledgerPalette(c.Theme().Dark)
	ui.Column(c).Fill().Padding(10, 10).Gap(6).Children(func() {
		ui.Row(c).FillWidth().Padding(4, 8).AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
			ui.Text(c, "SmashMem").FontSize(16).Bold().TextColor(p.Ink)
			if a.online {
				layerPill(c, p, "OK", "PG")
			} else {
				layerPill(c, p, "WARN", "OFF")
			}
		})

		ui.Text(c, "WORKSPACE").FontSize(12).FontWeight(600).TextColor(p.Muted).Padding(8, 8, 2, 8)
		for _, item := range primaryNav {
			item := item
			a.navRow(c, p, item)
		}

		ui.Text(c, "SMASH & API").FontSize(12).FontWeight(600).TextColor(p.Muted).Padding(10, 8, 2, 8)
		for _, item := range systemNav {
			item := item
			a.navRow(c, p, item)
		}

		ui.Spacer(c)

		// Daemon & Layer status card (bottom of sidebar, matching Nowledge Mem)
		ui.Column(c).FillWidth().Padding(10, 10).Gap(4).Radius(6).
			Background(p.Surface).Border(0.5, p.Border).Children(func() {
			ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
				stateTxt := "smashmemd offline"
				if a.online {
					stateTxt = "smashmemd online"
				}
				ui.Text(c, stateTxt).FontSize(12).FontWeight(600).TextColor(p.Ink)
				if a.status.PostgresVersion != "" {
					ui.Text(c, "PG "+shortPGVer(a.status.PostgresVersion)).FontSize(12).TextColor(p.Muted)
				}
			})
			ui.Text(c, fmt.Sprintf("D:%d  E:%d  M0:%d",
				a.status.Stats.MemoriesD, a.status.Stats.HGArtifactsE, a.status.Stats.SourcesM0)).
				FontSize(12).TextColor(p.Muted)
			ui.Row(c).FillWidth().Gap(6).Padding(4, 0, 0, 0).Children(func() {
				outlineBtn(c, "Sync").OnClick(func() { a.runImport("all") })
				ghostBtn(c, "Refresh").OnClick(a.refreshAll)
			})
		})
	})
}

func (a *application) navRow(c *ui.Context, p ledgerColors, item navSpec) {
	active := a.page == item.page
	cnt := item.count(a)
	ui.Column(c.Key("nav-"+item.page)).FillWidth().Children(func() {
		components.SidebarItemWithContent(c, item.label, active, nil, func(c *ui.Context) ui.Element {
			fg := p.Ink
			if active {
				fg = p.AccentText
			}
			return ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
					components.Icon(c, item.icon()).Size(14, 14).TextColor(fg)
					ui.Text(c, item.label).FontSize(13).FontWeight(weightIf(active, 600, 400)).TextColor(fg)
				})
				if cnt != "" {
					ui.Text(c, cnt).FontSize(12).TextColor(p.Muted)
				}
			})
		}, nil).Padding(7, 8).OnClick(func() { a.selectPage(item.page) })
	})
}

func (a *application) windowTitle(c *ui.Context) {
	p := ledgerPalette(c.Theme().Dark)
	ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(12).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(10).Children(func() {
			ui.Text(c, a.page).FontSize(16).Bold().TextColor(p.Ink)
			if a.noticeMsg != "" {
				ui.Text(c, a.noticeMsg).FontSize(12).TextColor(p.Muted).SingleLine().Ellipsis("…")
			}
		})
		ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
			if !a.online {
				primaryBtn(c, "Start Local Daemon").OnClick(a.startLocalDaemon)
			}
			outlineBtn(c, "Import 4 Agents").OnClick(func() { a.runImport("all") })
		})
	})
}

func (a *application) workspace(c *ui.Context) {
	p := ledgerPalette(c.Theme().Dark)
	ui.Column(c).Grow(1).MinWidth(0).MinHeight(0).FillWidth().Background(p.Canvas).Children(func() {
		if a.errMsg != "" {
			ui.Row(c).FillWidth().Padding(8, 16).Gap(10).AlignItems(ui.Center).
				Background(p.DangerBG).Border(0.5, p.Danger).Children(func() {
				ui.Text(c, a.errMsg).FontSize(12).TextColor(p.Danger).Grow(1)
				if !a.online {
					primaryBtn(c, "Start Local Daemon").OnClick(a.startLocalDaemon)
				}
				outlineBtn(c, "Retry").OnClick(a.refreshAll)
			})
		}

		switch a.page {
		case pageWorkingMemory:
			a.viewWorkingMemory(c, p)
		case pageGraph:
			a.viewThreeLayerGraph(c, p)
		case pageMemories:
			a.viewMemories(c, p)
		case pageThreads:
			a.viewThreads(c, p)
		case pageGuard:
			a.viewGuard(c, p)
		case pageAPI:
			a.viewAPIInspector(c, p)
		case pageSettings:
			a.viewSettings(c, p)
		}
	})
}

func weightIf(cond bool, a, b int) int {
	if cond {
		return a
	}
	return b
}

func shortPGVer(v string) string {
	for i := 0; i < len(v); i++ {
		if v[i] == ' ' {
			return v[:i]
		}
	}
	return v
}
