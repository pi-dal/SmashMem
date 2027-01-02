package main

import (
	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components"
	"github.com/oneo-me/onevra/source/icons/lucide"
)

const sidebarWidth = 260

type navSpec struct {
	page string
	icon func() *ui.SVG
}

var knowledgeNav = []navSpec{
	{pageMemories, lucide.Lightbulb},
	{pageThreads, lucide.MessagesSquare},
	{pageArtifacts, lucide.FolderClosed},
	{pageLibrary, lucide.PanelLeft},
	{pageGraph, lucide.GitGraph},
	{pageGuard, lucide.ShieldCheck},
}
var aiNav = []navSpec{
	{pageAI, lucide.MessageCircle},
	{pageSkills, lucide.Puzzle},
	{pageContext, lucide.BookOpen},
	{pageAgents, lucide.IdCard},
}
var systemNav = []string{pageAPI, pageSettings}

// view renders the standalone full window (used by headless tests and captures).
func (a *application) view(c *ui.Context) {
	c.SetTheme(a.frame(c))
	p := desktopPalette(c.Theme().Dark)
	if a.showStageScreen() {
		a.viewStageScreen(c, p)
		return
	}
	ui.Box(c).Fill().Background(p.Canvas).Children(func() {
		ui.Row(c).Fill().AlignItems(ui.Stretch).Children(func() {
			ui.Column(c).Width(sidebarWidth).FillHeight().Background(p.Sidebar).Children(func() {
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

func (a *application) sidebarHistoryArrows(c *ui.Context, p deskColors) {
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
	p := desktopPalette(c.Theme().Dark)
	ui.Column(c).Fill().Padding(10, 12, 12, 12).Gap(3).Children(func() {
		// In standalone/headless view, render < > history arrows at top; in macOS Shell, LeftHeader hosts them inline with traffic lights.
		if !a.inShell {
			ui.Row(c).FillWidth().Padding(0, 4, 16, 4).AlignItems(ui.Center).Justify(ui.End).Children(func() {
				a.sidebarHistoryArrows(c, p)
			})
		}

		if a.page == pageSettings {
			a.settingsNavigation(c, p)
			return
		}
		// Search ⌘K
		ui.Row(c.Key("nav-search")).FillWidth().Height(36).Padding(0, 12).Radius(18).Background(p.Card).Border(1, p.Border).Margin(0, 0, 8, 0).Focusable().
			AlignItems(ui.Center).Justify(ui.SpaceBetween).Cursor(ui.CursorPointer).
			OnClick(func() {
				a.searchOpen = true
				a.runGlobalSearch()
			}).Children(func() {
			ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
				components.Icon(c, lucide.Search()).Size(18, 18).TextColor(p.Muted)
				ui.Text(c, "Search").FontSize(14).TextColor(p.Ink)
			})
			if c.Modifiers()&ui.Cmd == 0 {
				return
			}
			ui.Row(c).Gap(3).Children(func() {
				ui.Row(c).Padding(1, 5).Radius(4).Background(p.Well).Children(func() {
					ui.Text(c, "⌘").FontSize(12).TextColor(p.Tertiary)
				})
				ui.Row(c).Padding(1, 5).Radius(4).Background(p.Well).Children(func() {
					ui.Text(c, "K").FontSize(12).TextColor(p.Tertiary)
				})
			})
		})

		// Main destinations
		a.sidebarItem(c, p, navSpec{pageHome, lucide.House})

		// Quiet "Knowledge" section header
		ui.Text(c, "Knowledge").FontSize(12).TextColor(p.Tertiary).Padding(14, 10, 8, 10)
		for _, item := range knowledgeNav {
			a.sidebarItem(c, p, item)
		}

		ui.Text(c, "AI").FontSize(12).TextColor(p.Tertiary).Padding(16, 10, 8, 10)
		for _, item := range aiNav {
			a.sidebarItem(c, p, item)
		}

		ui.Spacer(c)

		// Keep engine activity accessible above the workspace.
		statusLabel := "smashmemd offline"
		dotCol := p.Warn
		if a.online {
			if a.busy {
				statusLabel = "Refreshing…"
				dotCol = p.Link
			} else {
				statusLabel = "Engine online"
				dotCol = p.Ok
			}
		}
		ui.Row(c.Key("status-pill")).FillWidth().Padding(8, 12).AlignItems(ui.Center).Gap(10).
			Focusable().Cursor(ui.CursorPointer).OnClick(func() { a.jobsOpen = !a.jobsOpen }).Children(func() {
			ui.Box(c).Size(8, 8).Radius(999).Background(dotCol).Shrink(0)
			ui.Text(c, statusLabel).FontSize(13).TextColor(p.Ink).SingleLine().Ellipsis("…")
		})

		// Workspace tools stay accessible without adding a third navigation group.
		ui.Row(c).FillWidth().Padding(10, 8, 2, 8).AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
			trigger := ui.Row(c.Key("workspace-tools")).AlignItems(ui.Center).Gap(10).MinWidth(0).Grow(1).Focusable().Cursor(ui.CursorPointer).Label("Workspace tools").Children(func() {
				ui.Row(c).Size(32, 32).Radius(10).Background(p.Selected).AlignItems(ui.Center).Justify(ui.Center).Shrink(0).Children(func() {
					components.Icon(c, smashBrandSVG).Size(22, 22).TextColor(p.Ink)
				})
				ui.Column(c).MinWidth(0).Gap(1).Children(func() {
					ui.Text(c, "SmashMem").FontSize(14).FontWeight(500).TextColor(p.Ink)
					ui.Text(c, "Workspace tools").FontSize(12).TextColor(p.Muted)
				})
				components.Icon(c, lucide.ChevronsUpDown()).Size(14, 14).TextColor(p.Tertiary)
			})
			components.MenuButton(c, trigger, func(m *components.Menu) {
				for _, page := range systemNav {
					if m.Item(page).Checked(a.page == page).Chosen() {
						a.selectPage(page)
					}
				}
			})
			ui.Box(c.Key("vault-sync")).Padding(5).Radius(6).Cursor(ui.CursorPointer).
				OnClick(func() { a.runImport("all") }).Children(func() {
				components.Icon(c, lucide.Download()).Size(15, 15).TextColor(p.Link)
			})
		})
	})
}

func (a *application) sidebarItem(c *ui.Context, p deskColors, item navSpec) {
	active := a.page == item.page
	bg := ui.Transparent
	iconCol := p.Muted
	textCol := p.Ink
	weight := 400
	if active {
		bg = p.Selected
		iconCol = p.Ink
		weight = 500
	}
	row := ui.Row(c.Key("nav-"+item.page)).FillWidth().Height(34).Padding(0, 10).Radius(10).
		Background(bg).AlignItems(ui.Center).Justify(ui.SpaceBetween).
		Focusable().Cursor(ui.CursorPointer).OnClick(func() { a.selectPage(item.page) })
	if !active && (row.Hovered() || row.FocusVisible()) {
		row.Background(p.CardHover)
	}
	row.Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
			components.Icon(c, item.icon()).Size(18, 18).TextColor(iconCol)
			ui.Text(c, item.page).FontSize(14).FontWeight(weight).TextColor(textCol)
		})
		var layer string
		var color ui.Color
		switch item.page {
		case pageMemories:
			layer, color = "D", p.LayerD
		case pageArtifacts:
			layer, color = "E", p.LayerE
		case pageLibrary:
			layer, color = "M0", p.LayerM0
		}
		if layer != "" {
			ui.Text(c, layer).Font("JetBrains Mono").FontSize(12).FontWeight(500).TextColor(color)
		}

	})
}

func (a *application) settingsNavigation(c *ui.Context, p deskColors) {
	type subItem struct {
		tab   string
		label string
		icon  func() *ui.SVG
	}
	subNav := []subItem{
		{settingsGeneral, "General", lucide.SlidersHorizontal},
		{settingsConnectors, "Connectors", lucide.Plug},
		{settingsAIModels, "AI Models", lucide.Cpu},
		{settingsUsage, "Usage & Limits", lucide.Activity},
		{settingsSync, "Sync", lucide.RefreshCw},
		{settingsExtensions, "Graph Extensions", lucide.Layers},
		{settingsData, "Data", lucide.Database},
		{settingsAPIDocs, "API & Docs", lucide.Terminal},
	}

	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Padding(8, 10, 18, 10).Cursor(ui.CursorPointer).OnClick(a.goBack).Children(func() {
		components.Icon(c, lucide.ArrowLeft()).Size(17, 17).TextColor(p.Muted)
		ui.Text(c, "Settings").FontSize(15).FontWeight(500).TextColor(p.Ink)
	})
	for _, it := range subNav {
		it := it
		active := a.settingsTab == it.tab
		bg := ui.Transparent
		if active {
			bg = p.Selected
		}
		ui.Row(c.Key("set-"+it.tab)).FillWidth().Padding(8, 10).Radius(8).Background(bg).
			AlignItems(ui.Center).Gap(10).Cursor(ui.CursorPointer).OnClick(func() {
			a.settingsTab = it.tab
			if it.tab == settingsUsage {
				a.fetchLLMUsage(a.llmUsagePeriod, false)
			}
		}).Children(func() {
			components.Icon(c, it.icon()).Size(18, 18).TextColor(p.Muted)
			ui.Text(c, it.label).FontSize(14).FontWeight(weightIf(active, 500, 400)).TextColor(p.Ink)
		})
	}
}

func (a *application) workspace(c *ui.Context) {
	if !a.memComposer && !a.searchOpen {
		c.OnWindowShortcut(ui.Cmd, ui.KeyComma, func() { a.selectPage(pageSettings) })
		c.OnWindowShortcut(ui.Cmd, ui.KeyBracketLeft, a.goBack)
		c.OnWindowShortcut(ui.Cmd, ui.KeyBracketRight, a.goForward)
	}
	c.OnWindowShortcut(ui.Cmd, ui.KeyK, func() {
		if a.memComposer {
			return
		}
		a.searchOpen = !a.searchOpen
		if a.searchOpen {
			a.runGlobalSearch()
		}
	})
	if a.searchOpen {
		c.OnWindowShortcut(0, ui.KeyEscape, a.closeGlobalSearch)
	}
	p := desktopPalette(c.Theme().Dark)
	ui.Column(c).Fill().MinWidth(0).MinHeight(0).Background(p.Canvas).Children(func() {
		if a.noticeMsg != "" && a.errMsg == "" {
			ui.Row(c).FillWidth().Padding(8, 22).Gap(12).AlignItems(ui.Center).Background(p.Card).Children(func() {
				ui.Text(c, a.noticeMsg).FontSize(13).TextColor(p.Ink).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				components.IconButton(c, lucide.X(), "Dismiss notice", components.IconButtonPlain).OnClick(func() { a.noticeMsg = "" })
			})
		}
		if a.errMsg != "" {
			ui.Row(c).FillWidth().Padding(10, 24).Gap(12).AlignItems(ui.Center).
				Background(p.Danger.Alpha(0.12)).BorderWidth(0, 0, 0.5, 0).BorderColor(p.Danger.Alpha(0.35)).Children(func() {
				ui.Text(c, a.errMsg).FontSize(12.5).TextColor(p.Danger).Grow(1)
				if !a.online {
					primaryButton(c, p, "Start smashmemd", a.startLocalDaemon)
				}
				quietButton(c, p, nil, "Reload", a.refreshAll)
				components.IconButton(c, lucide.X(), "Dismiss error", components.IconButtonPlain).OnClick(func() { a.errMsg = "" })
			})
		}

		switch a.page {
		case pageHome:
			a.viewHome(c, p)
		case pageAI:
			a.viewAssistant(c, p)
		case pageSkills:
			a.viewSkills(c, p)
		case pageAgents:
			a.viewAgents(c, p)
		case pageContext:
			a.viewContext(c, p)
		case pageArtifacts, pageLibrary:
			a.viewCollection(c, p)
		case pageMemories:
			a.viewMemories(c, p)
		case pageThreads:
			a.viewThreads(c, p)
		case pageGraph:
			a.viewDiaryGraph(c, p)
		case pageGuard:
			a.viewGuard(c, p)
		case pageAPI:
			a.viewAPIInspector(c, p)
		case pageSettings:
			a.viewSettings(c, p)
		}
	})
}

// Job activity floats above the workspace switcher.
func (a *application) renderJobsPopover(c *ui.Context, p deskColors) {
	left := float32(sidebarWidth + 8)
	if a.inShell {
		left = 8
	}
	floatingPanel(c, ui.Column(c.Key("jobs-popover")).Absolute().Left(left).Bottom(56).Width(310).Padding(18).Gap(10), func() {
		ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "Engine activity").FontSize(12.5).FontWeight(500).TextColor(p.Muted)
			ui.Text(c, "Close").FontSize(12).TextColor(p.Tertiary).Cursor(ui.CursorPointer).OnClick(func() { a.jobsOpen = false })
		})
		if len(a.jobs) == 0 {
			ui.Text(c, "No recent import or LLM jobs.").FontSize(12.5).TextColor(p.Muted)
		} else {
			for i, j := range a.jobs {
				if i >= 4 {
					break
				}
				ui.Row(c.Key("job-" + j.JobID)).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Gap(8).Children(func() {
					ui.Text(c, j.Kind+" · "+j.Summary).FontSize(12.5).TextColor(p.Ink).SingleLine().Ellipsis("…").Grow(1)
					ui.Text(c, j.Status).FontSize(12).TextColor(p.Tertiary)
				})
			}
		}
		ui.Row(c).FillWidth().Padding(6, 0, 0, 0).BorderWidth(0.5, 0, 0, 0).BorderColor(p.Border).AlignItems(ui.Center).Gap(8).
			Cursor(ui.CursorPointer).OnClick(func() { a.jobsOpen = false; a.selectPage(pageAPI) }).Children(func() {
			components.Icon(c, lucide.Clock()).Size(14, 14).TextColor(p.Muted)
			ui.Text(c, "View API request log").FontSize(12.5).TextColor(p.Ink)
		})
	})
}

// Keep the search field and tabs fixed while results change.
func (a *application) renderSearchModal(c *ui.Context, p deskColors) {
	ui.Box(c.Key("search-backdrop")).Absolute().Top(0).Right(0).Bottom(0).Left(0).Background(p.Scrim.Alpha(.45)).AlignItems(ui.Center).Justify(ui.Center).OnClick(a.closeGlobalSearch).Children(func() {
		floatingPanel(c, ui.Column(c.Key("search-dialog")).Width(580).Height(434).Padding(18).Gap(12).OnClick(func() {}), func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
				components.TextBox(c, &a.searchQuery, components.TextBoxOptions{LeadingIcon: lucide.Search()}).AutoFocus().Label("Search workspace").Placeholder("Search " + a.searchTab + "…").Height(36).Radius(10).Grow(1).FontSize(15).OnChange(a.runGlobalSearch).OnSubmit(a.runGlobalSearch)
				quietButton(c, p, nil, "Esc", a.closeGlobalSearch)
			})
			ui.Row(c).Gap(6).Children(func() {
				for _, tab := range []string{pageMemories, pageThreads, pageArtifacts, pageLibrary} {
					pillTab(c, p, tab, a.searchTab == tab, func() { a.searchTab = tab; a.runGlobalSearch() })
				}
			})
			components.ScrollView(c, components.ScrollViewOptions{}).MaxHeight(294).FillWidth().Children(func() {
				ui.Column(c).FillWidth().Gap(3).Children(func() {
					if a.searchLoading {
						ui.Text(c, "Searching…").TextColor(p.Muted)
						return
					}
					if a.searchError != "" {
						ui.Text(c, a.searchError).TextColor(p.Danger)
						return
					}
					if len(a.searchResults)+len(a.searchThreads)+len(a.searchNodes) == 0 {
						ui.Text(c, "No results found").FontSize(14).TextColor(p.Muted).Padding(18, 8)
					}
					result := func(id, title, body, kind string, dest location) {
						row := ui.Row(c.Key(id)).FillWidth().Padding(10, 12).Radius(10).AlignItems(ui.Center).Gap(10).Focusable().Cursor(ui.CursorPointer).OnClick(func() { a.navigate(dest) })
						if row.Hovered() || row.FocusVisible() {
							row.Background(p.CardHover)
						}
						row.Children(func() {
							ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
								ui.Text(c, title).FontSize(14).FontWeight(500).TextColor(p.Ink).SingleLine().Ellipsis("…")
								ui.Text(c, body).FontSize(13).TextColor(p.Muted).SingleLine().Ellipsis("…")
							})
							softTag(c, p, "type", kind)
						})
					}
					for _, m := range a.searchResults {
						result(m.Doc, m.Title, m.Body, m.UnitType, location{page: pageMemories, memory: &m})
					}
					for _, node := range a.searchNodes {
						ui.Row(c.Key(node.ID)).FillWidth().Padding(10, 12).AlignItems(ui.Center).Gap(10).Children(func() {
							ui.Text(c, node.Label).FontSize(14).TextColor(p.Ink).MinWidth(0).Grow(1).SingleLine().Ellipsis("…")
							if node.Status == "visible" {
								quietButton(c, p, lucide.GitGraph(), "View in graph", func() { a.openGraphNode(node.ID) })
							} else {
								softTag(c, p, "warn", "Withheld")
							}
						})
					}
					for _, t := range a.searchThreads {
						result(t.ThreadID, t.Title, shortWorkspaceName(t.Workspace), t.SourceKind, location{page: pageThreads, thread: &t})
					}
				})
			})
		})
	})
}
