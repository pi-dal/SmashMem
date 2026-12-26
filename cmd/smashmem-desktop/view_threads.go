package main

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components"
	"github.com/oneo-me/onevra/source/icons/lucide"
	"github.com/pi-dal/smashmem/internal/store"
)

func (a *application) threadDirectory(c *ui.Context, p nmemColors) {
	ui.Column(c).Fill().MinWidth(0).MinHeight(0).Padding(50, 32, 24, 32).AlignItems(ui.Center).Children(func() {
		ui.Column(c).Fill().MaxWidth(860).MinHeight(0).Children(func() {
			serifPageTitle(c, p, "Thread").Margin(0, 8, 36, 8)
			a.threadToolbar(c, p)
			if a.threadLoading || a.errMsg != "" || len(a.threads) == 0 {
				ui.Column(c).FillWidth().Padding(48, 8).AlignItems(ui.Center).Gap(14).Children(func() {
					switch {
					case a.threadLoading:
						ui.Text(c, "Loading threads…").TextColor(p.Muted)
					case a.errMsg != "": // The workspace shows the error and reload action.
					case a.threadFilter != "" || a.threadListSearch != "":
						ui.Text(c, "No matching threads").FontSize(15).TextColor(p.Ink)
						quietPillBtn(c, p, nil, "Clear filters", func() { a.threadFilter, a.threadListSearch = "", ""; a.showThreadPage(0) })
					default:
						ui.Text(c, "Import sessions from pi, Codex, Claude Code or Antigravity to see them here.").FontSize(14).TextColor(p.Muted)
					}
				})
				return
			}
			components.ScrollView(c.Key(a.threadPage), components.ScrollViewOptions{}).Grow(1).FillWidth().MinHeight(0).Children(func() {
				ui.Column(c).FillWidth().Gap(16).Children(func() {
					for _, thread := range a.threads {
						a.threadRow(c, p, thread)
					}
				})
			})
			a.threadPager(c, p)
		})
	})
}

func (a *application) threadToolbar(c *ui.Context, p nmemColors) {
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(12).Margin(0, 0, 24, 0).Children(func() {
		label := a.threadFilter
		if label == "" {
			label = "All"
		}
		filter := ui.Row(c.Key("thread-source")).Padding(8).Gap(6).AlignItems(ui.Center).Focusable().Cursor(ui.CursorPointer).Children(func() {
			ui.Text(c, label).FontSize(14).FontWeight(500).TextColor(p.Ink)
			components.Icon(c, lucide.ChevronDown()).Size(12, 12).TextColor(p.Muted)
		})
		components.MenuButton(c, filter, func(m *components.Menu) {
			for _, src := range []struct{ key, name string }{{"", "All"}, {"pi", "pi"}, {"codex", "Codex"}, {"claude", "Claude Code"}, {"agy", "Antigravity"}} {
				if m.Item(src.name).Checked(a.threadFilter == src.key).Chosen() {
					a.threadFilter = src.key
					a.showThreadPage(0)
				}
			}
		})
		components.TextBox(c, &a.threadListSearch, components.TextBoxOptions{LeadingIcon: lucide.Search()}).Label("Search threads").Placeholder("Search threads…").Width(200).Height(32).Radius(16).FontSize(14).OnChange(func() { a.showThreadPage(0) })
		ui.Spacer(c)
		if a.busy {
			ui.Text(c, "Syncing…").TextColor(p.Muted).FontSize(13)
		}
		ui.Row(c.Key("import-threads")).Height(32).Padding(0, 12).Gap(6).AlignItems(ui.Center).Radius(8).Background(p.ActionPrimaryBG).Cursor(ui.CursorPointer).Focusable().Disabled(a.busy).OnClick(func() { a.runImport("all") }).Children(func() {
			components.Icon(c, lucide.Import()).Size(15, 15).TextColor(p.ActionPrimaryFG)
			ui.Text(c, "Import").FontSize(14).FontWeight(500).TextColor(p.ActionPrimaryFG)
		})
	})
}

func (a *application) threadRow(c *ui.Context, p nmemColors, t store.Thread) {
	row := ui.Row(c.Key("th-"+t.ThreadID)).FillWidth().Height(82).Shrink(0).AlignItems(ui.Center).Padding(0, 16).Gap(10).Radius(16).Background(p.Card).Border(1, p.Border).Cursor(ui.CursorPointer).Focusable().OnClick(func() { a.navigate(location{page: pageThreads, thread: &t}) })
	if row.Hovered() || row.FocusVisible() {
		row.Background(p.CardHover).Border(1, p.BorderStrong)
	}
	row.Children(func() {
		ui.Row(c).Size(40, 40).Shrink(0).Radius(20).Background(p.PillSelected).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
			color := p.LayerE
			switch t.SourceKind {
			case "claude":
				color = p.Warn
			case "codex":
				color = p.LayerD
			case "agy":
				color = p.LayerOV
			}
			components.Icon(c, connectorIcon(t.SourceKind)).Size(24, 24).TextColor(color)
		})
		ui.Column(c).Grow(1).MinWidth(0).Gap(6).Children(func() {
			ui.Row(c).FillWidth().Gap(7).AlignItems(ui.Center).Children(func() {
				title := strings.TrimSpace(t.Title)
				if title == "" {
					title = t.ThreadID
				}
				ui.Text(c, title).MinWidth(0).FontSize(15).FontWeight(500).TextColor(p.Ink).SingleLine().Ellipsis("…")
				ui.Row(c).Shrink(0).AlignItems(ui.Center).Gap(4).Children(func() {
					components.Icon(c, lucide.MessageCircle()).Size(13, 13).TextColor(p.Tertiary)
					ui.Text(c, strconv.Itoa(t.TurnCount)).FontSize(12).TextColor(p.Tertiary)
				})
			})
			preview, _ := t.Metadata["summary"].(string)
			if strings.TrimSpace(preview) == "" {
				preview = t.SourceKind + " · " + shortWorkspaceName(t.Workspace)
			}
			ui.Text(c, preview).FontSize(14).TextColor(p.Tertiary).SingleLine().Ellipsis("…")
		})
		ui.Text(c, relativeTimeShort(t.UpdatedAt)).Shrink(0).FontSize(12).TextColor(p.Tertiary)
		more := components.IconButton(c, lucide.Ellipsis(), "Thread actions", components.IconButtonPlain)
		components.MenuButton(c, more, func(m *components.Menu) {
			if m.Item("Open thread").Chosen() {
				a.navigate(location{page: pageThreads, thread: &t})
			}
			if m.Item("View in graph").Chosen() {
				a.openGraphNode("M0:" + t.SourceID)
			}
		})
		components.Icon(c, lucide.ChevronRight()).Size(14, 14).TextColor(p.Tertiary).Shrink(0)
	})
}

func (a *application) threadPager(c *ui.Context, p nmemColors) {
	pages := (a.threadTotal + threadPageSize - 1) / threadPageSize
	current := a.threadPage + 1
	ui.Row(c).FillWidth().Margin(40, 0, 0, 0).AlignItems(ui.Center).Gap(6).Children(func() {
		total := fmt.Sprintf("%d total", a.threadTotal)
		if a.threadCapped {
			total = "First 200 · older engine"
		}
		ui.Text(c, total).FontSize(14).TextColor(p.Ink)
		ui.Spacer(c)
		button := func(label string, target int) {
			active := target == current
			disabled := target < 1 || target > pages
			btn := ui.Row(c.Key("page-"+label)).Height(36).MinWidth(36).Padding(0, 8).Gap(5).Radius(8).AlignItems(ui.Center).Justify(ui.Center).Border(1, p.Border).Disabled(disabled)
			color := p.Ink
			if disabled {
				color = p.Tertiary
			} else if active {
				btn.Background(p.PillSelected)
			} else {
				btn.Focusable().Cursor(ui.CursorPointer).OnClick(func() { a.showThreadPage(target - 1) })
				if btn.Hovered() || btn.FocusVisible() {
					btn.Background(p.CardHover)
				}
			}
			btn.Children(func() {
				if label == "Back" {
					components.Icon(c, lucide.ChevronLeft()).Size(15, 15).TextColor(color)
				}
				ui.Text(c, label).FontSize(14).TextColor(color)
				if label == "Next" {
					components.Icon(c, lucide.ChevronRight()).Size(15, 15).TextColor(color)
				}
			})
		}
		button("Back", current-1)
		// Reserve space for both ends and collapse distant page ranges.
		start, end := 1, pages
		if pages > 10 {
			switch {
			case current <= 6:
				end = 8
			case current >= pages-5:
				start = pages - 7
			default:
				start, end = current-2, current+2
			}
		}
		if start > 1 {
			button("1", 1)
			ui.Text(c, "…").Padding(0, 6).TextColor(p.Muted)
		}
		for i := start; i <= end; i++ {
			button(strconv.Itoa(i), i)
		}
		if end < pages {
			ui.Text(c, "…").Padding(0, 6).TextColor(p.Muted)
			button(strconv.Itoa(pages), pages)
		}
		button("Next", current+1)
	})
}
