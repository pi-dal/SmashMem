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
	right func(*application) string
}

var knowledgeNav = []navSpec{
	{pageMemories, "Memories", lucide.Lightbulb, nil},
	{pageThreads, "Threads", lucide.MessageSquare, nil},
	{pageGraph, "Graph", lucide.GitGraph, nil},
	{pageGuard, "Write Guard", lucide.Shield, nil},
}

var systemNav = []navSpec{
	{pageAPI, "API & MCP", lucide.Terminal, nil},
	{pageSettings, "Settings", lucide.Settings, nil},
}

// view renders the standalone full window (used by headless tests and captures).
func (a *application) view(c *ui.Context) {
	c.SetTheme(a.frame(c))
	p := nmemPalette(c.Theme().Dark)
	ui.Box(c).Fill().Background(p.Canvas).Children(func() {
		ui.Row(c).Fill().AlignItems(ui.Stretch).Children(func() {
			// Exact 216px Nowledge Mem sidebar with quiet 0.5px hairline divider
			ui.Column(c).Width(216).FillHeight().Background(p.Sidebar).BorderWidth(0, 0.5, 0, 0).BorderColor(p.Border).Children(func() {
				a.sidebar(c)
			})
			ui.Column(c).Grow(1).MinWidth(0).FillHeight().MinHeight(0).Background(p.Canvas).Children(func() {
				a.workspace(c)
			})
		})
		if a.jobsOpen {
			a.renderJobsPopover(c, p)
		}
		if a.searchOpen {
			a.renderSearchModal(c, p)
		}
	})
}

func (a *application) sidebarHistoryArrows(c *ui.Context, p nmemColors) {
	backCol := p.Tertiary
	if a.historyIndex > 0 {
		backCol = p.Muted
	}
	fwdCol := p.Tertiary
	if a.historyIndex < len(a.history)-1 {
		fwdCol = p.Muted
	}
	ui.Row(c).AlignItems(ui.Center).Gap(4).Children(func() {
		ui.Box(c.Key("hist-back")).Padding(4).Radius(6).Cursor(ui.CursorPointer).OnClick(a.goBack).Children(func() {
			components.Icon(c, lucide.ChevronLeft()).Size(15, 15).TextColor(backCol)
		})
		ui.Box(c.Key("hist-fwd")).Padding(4).Radius(6).Cursor(ui.CursorPointer).OnClick(a.goForward).Children(func() {
			components.Icon(c, lucide.ChevronRight()).Size(15, 15).TextColor(fwdCol)
		})
	})
}

func (a *application) sidebar(c *ui.Context) {
	p := nmemPalette(c.Theme().Dark)
	topPad := float32(14)
	if a.inShell {
		topPad = 6
	}
	ui.Column(c).Fill().Padding(topPad, 12, 12, 12).Gap(2).Children(func() {
		// In standalone/headless view, render < > history arrows at top; in macOS Shell, LeftHeader hosts them inline with traffic lights.
		if !a.inShell {
			ui.Row(c).FillWidth().Padding(2, 4, 10, 4).AlignItems(ui.Center).Justify(ui.End).Children(func() {
				a.sidebarHistoryArrows(c, p)
			})
		}

		// Search ⌘K row (1:1 Nowledge Mem)
		ui.Row(c.Key("nav-search")).FillWidth().Padding(7, 10).Radius(8).
			AlignItems(ui.Center).Justify(ui.SpaceBetween).Cursor(ui.CursorPointer).
			OnClick(func() {
				a.searchOpen = true
				a.runGlobalSearch()
			}).Children(func() {
			ui.Row(c).AlignItems(ui.Center).Gap(10).Children(func() {
				components.Icon(c, lucide.Search()).Size(15, 15).TextColor(p.Muted)
				ui.Text(c, "Search").FontSize(13.5).TextColor(p.Ink)
			})
			ui.Row(c).Gap(3).Children(func() {
				ui.Row(c).Padding(1, 5).Radius(4).Background(p.PillSelected).Children(func() {
					ui.Text(c, "⌘").FontSize(11).TextColor(p.Tertiary)
				})
				ui.Row(c).Padding(1, 5).Radius(4).Background(p.PillSelected).Children(func() {
					ui.Text(c, "K").FontSize(11).TextColor(p.Tertiary)
				})
			})
		})

		// Home row (1:1 Nowledge Mem)
		a.sidebarItem(c, p, navSpec{pageHome, "Home", lucide.House, nil})

		// Quiet "Knowledge" section header
		ui.Text(c, "Knowledge").FontSize(11.5).FontWeight(500).TextColor(p.Tertiary).Padding(16, 10, 6, 10)
		for _, item := range knowledgeNav {
			a.sidebarItem(c, p, item)
		}

		// Quiet "System" section header (matching Nowledge Mem's "AI" section rhythm)
		ui.Text(c, "System").FontSize(11.5).FontWeight(500).TextColor(p.Tertiary).Padding(16, 10, 6, 10)
		for _, item := range systemNav {
			a.sidebarItem(c, p, item)
		}

		ui.Spacer(c)

		// Floating status pill (1:1 Nowledge Mem "Extracting memories" pill)
		statusLabel := "smashmemd offline"
		dotCol := p.Warn
		if a.online {
			if a.busy {
				statusLabel = "Syncing sessions"
				dotCol = p.LinkBlue
			} else {
				statusLabel = fmt.Sprintf("SMASH · D:%d E:%d M0:%d",
					a.status.Stats.MemoriesD, a.status.Stats.HGArtifactsE, a.status.Stats.SourcesM0)
				dotCol = p.Ok
			}
		}
		ui.Row(c.Key("status-pill")).FillWidth().Padding(8, 10).Radius(10).
			Background(p.Card).Border(0.5, p.Border).AlignItems(ui.Center).Gap(8).
			Cursor(ui.CursorPointer).OnClick(func() { a.jobsOpen = !a.jobsOpen }).Children(func() {
			ui.Box(c).Size(8, 8).Radius(999).Background(dotCol).Shrink(0)
			ui.Text(c, statusLabel).FontSize(12).FontWeight(500).TextColor(p.Ink).SingleLine().Ellipsis("…")
		})

		// Bottom Vault row (1:1 Nowledge Mem "Mem Vault / Local workspace" + bespoke 3-layer icon + sync button)
		ui.Row(c).FillWidth().Padding(10, 8, 2, 8).AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
			ui.Row(c).AlignItems(ui.Center).Gap(10).MinWidth(0).Grow(1).Children(func() {
				ui.Row(c).Size(28, 28).Radius(7).Background(p.Card).Border(0.5, p.Border).
					AlignItems(ui.Center).Justify(ui.Center).Shrink(0).Children(func() {
					components.Icon(c, smashBrandSVG).Size(15, 15).TextColor(p.Ink)
				})
				ui.Column(c).MinWidth(0).Gap(1).Children(func() {
					ui.Text(c, "SmashMem").FontSize(13).FontWeight(500).TextColor(p.Ink).SingleLine().Ellipsis("…")
					sub := "Embedded engine"
					if a.status.PostgresVersion != "" {
						sub = "PostgreSQL " + shortPGVer(a.status.PostgresVersion)
					}
					ui.Text(c, sub).FontSize(11.5).TextColor(p.Tertiary).SingleLine().Ellipsis("…")
				})
			})
			ui.Box(c.Key("vault-sync")).Padding(5).Radius(6).Cursor(ui.CursorPointer).
				OnClick(func() { a.runImport("all") }).Children(func() {
				components.Icon(c, lucide.Download()).Size(15, 15).TextColor(p.LinkBlue)
			})
		})
	})
}

func (a *application) sidebarItem(c *ui.Context, p nmemColors, item navSpec) {
	active := a.page == item.page
	bg := ui.RGBA(0, 0, 0, 0)
	iconCol := p.Muted
	textCol := p.Ink
	weight := 400
	if active {
		bg = p.PillSelected
		iconCol = p.Ink
		weight = 500
	}
	ui.Row(c.Key("nav-"+item.page)).FillWidth().Padding(7, 10).Radius(8).
		Background(bg).AlignItems(ui.Center).Justify(ui.SpaceBetween).
		Cursor(ui.CursorPointer).OnClick(func() { a.selectPage(item.page) }).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(10).Children(func() {
			components.Icon(c, item.icon()).Size(15, 15).TextColor(iconCol)
			ui.Text(c, item.label).FontSize(13.5).FontWeight(weight).TextColor(textCol)
		})
		if item.right != nil {
			if txt := item.right(a); txt != "" {
				ui.Text(c, txt).FontSize(11.5).TextColor(p.Tertiary)
			}
		}
	})
}

func (a *application) workspace(c *ui.Context) {
	p := nmemPalette(c.Theme().Dark)
	ui.Column(c).Fill().MinWidth(0).MinHeight(0).Background(p.Canvas).Children(func() {
		if a.errMsg != "" {
			ui.Row(c).FillWidth().Padding(10, 24).Gap(12).AlignItems(ui.Center).
				Background(p.Danger.Alpha(0.12)).BorderWidth(0, 0, 0.5, 0).BorderColor(p.Danger.Alpha(0.35)).Children(func() {
				ui.Text(c, a.errMsg).FontSize(12.5).TextColor(p.Danger).Grow(1)
				if !a.online {
					primaryPillBtn(c, p, "Start smashmemd", a.startLocalDaemon)
				}
				quietPillBtn(c, p, nil, "Retry", a.refreshAll)
			})
		}

		switch a.page {
		case pageHome:
			a.viewHome(c, p)
		case pageMemories:
			a.viewMemories(c, p)
		case pageThreads:
			a.viewThreads(c, p)
		case pageGraph:
			a.viewThreeLayerGraph(c, p)
		case pageGuard:
			a.viewGuard(c, p)
		case pageAPI:
			a.viewAPIInspector(c, p)
		case pageSettings:
			a.viewSettings(c, p)
		}
	})
}

// Floating Jobs Popover (1:1 Nowledge Mem "Extracting memories" popover above bottom status pill)
func (a *application) renderJobsPopover(c *ui.Context, p nmemColors) {
	ui.Column(c.Key("jobs-popover")).Absolute().Left(224).Bottom(56).Width(300).
		Padding(14, 16).Gap(10).Radius(14).Background(p.Popover).Border(0.5, p.BorderStrong).
		Shadow(0, 12, 32, 0, ui.RGBA(0, 0, 0, 0.42)).Children(func() {
		ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "Background activity").FontSize(12.5).FontWeight(500).TextColor(p.Muted)
			ui.Text(c, "Close").FontSize(12).TextColor(p.Tertiary).Cursor(ui.CursorPointer).OnClick(func() { a.jobsOpen = false })
		})
		if len(a.jobs) == 0 {
			ui.Text(c, "No recent import or LLM jobs.").FontSize(12.5).TextColor(p.Muted)
		} else {
			for i, j := range a.jobs {
				if i >= 4 {
					break
				}
				ui.Row(c.Key("job-"+j.JobID)).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Gap(8).Children(func() {
					ui.Text(c, j.Kind+" · "+j.Summary).FontSize(12.5).TextColor(p.Ink).SingleLine().Ellipsis("…").Grow(1)
					ui.Text(c, j.Status).FontSize(11.5).TextColor(p.Tertiary)
				})
			}
		}
		ui.Row(c).FillWidth().Padding(6, 0, 0, 0).BorderWidth(0.5, 0, 0, 0).BorderColor(p.Border).AlignItems(ui.Center).Gap(8).
			Cursor(ui.CursorPointer).OnClick(func() { a.jobsOpen = false; a.selectPage(pageAPI) }).Children(func() {
			components.Icon(c, lucide.Clock()).Size(14, 14).TextColor(p.Muted)
			ui.Text(c, "Run history & API logs").FontSize(12.5).TextColor(p.Ink)
		})
	})
}

// Floating Memory Search Modal (1:1 Nowledge Mem 550x421 Command Search overlay)
func (a *application) renderSearchModal(c *ui.Context, p nmemColors) {
	ui.Box(c.Key("search-backdrop")).Absolute().Top(0).Right(0).Bottom(0).Left(0).Background(ui.RGBA(0, 0, 0, 0.45)).
		AlignItems(ui.Center).Justify(ui.Center).OnClick(func() { a.searchOpen = false }).Children(func() {
		ui.Column(c.Key("search-dialog")).Width(560).MaxHeight(440).Padding(16, 18).Gap(12).
			Radius(14).Background(p.Popover).Border(0.5, p.BorderStrong).
			Shadow(0, 18, 48, 0, ui.RGBA(0, 0, 0, 0.50)).OnClick(func() {}).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Padding(0, 0, 8, 0).BorderWidth(0, 0, 0.5, 0).BorderColor(p.Border).Children(func() {
				components.Icon(c, lucide.Search()).Size(16, 16).TextColor(p.Muted)
				components.TextBox(c, &a.searchQuery, components.TextBoxOptions{}).
					Placeholder("Search SMASH memories (zero-embedding FTS)...").Grow(1).OnSubmit(a.runGlobalSearch)
				quietPillBtn(c, p, nil, "Search", a.runGlobalSearch)
				quietPillBtn(c, p, nil, "Esc", func() { a.searchOpen = false })
			})
			components.ScrollView(c, components.ScrollViewOptions{}).MaxHeight(320).FillWidth().Children(func() {
				ui.Column(c).FillWidth().Gap(4).Children(func() {
					if len(a.searchResults) == 0 {
						ui.Text(c, "No matching Visible_T memories found.").FontSize(13).TextColor(p.Muted).Padding(12, 4)
						return
					}
					for _, m := range a.searchResults {
						m := m
						ui.Row(c.Key("sr-"+m.Doc)).FillWidth().Padding(8, 10).Radius(8).
							AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(10).Cursor(ui.CursorPointer).
							Background(p.Card).Border(0.5, p.Border).OnClick(func() {
							copyM := m
							a.selectedMemory = &copyM
							a.searchOpen = false
							a.selectPage(pageMemories)
						}).Children(func() {
							ui.Column(c).MinWidth(0).Grow(1).Gap(2).Children(func() {
								ui.Text(c, m.Title).FontSize(13).FontWeight(500).TextColor(p.Ink).SingleLine().Ellipsis("…")
								ui.Text(c, m.Body).FontSize(12).TextColor(p.Muted).SingleLine().Ellipsis("…")
							})
							softTag(c, p, "type", m.UnitType)
						})
					}
				})
			})
		})
	})
}

func shortPGVer(v string) string {
	for i := 0; i < len(v); i++ {
		if v[i] == ' ' {
			return v[:i]
		}
	}
	return v
}
