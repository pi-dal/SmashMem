package main

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components"
	"github.com/oneo-me/onevra/source/icons/lucide"
	"github.com/pi-dal/smashmem/internal/store"
)

func (a *application) refreshMemories() {
	a.memoryRequest++
	req := a.memoryRequest
	a.memoryLoading = true
	a.errMsg = ""
	detail := a.selectedMemory
	path := "/api/v1/memories?limit=200&q=" + url.QueryEscape(strings.TrimSpace(a.memSearch)) + "&unit_type=" + url.QueryEscape(a.memTypeFilter)
	if detail != nil {
		path = "/api/v1/memories/" + url.PathEscape(detail.Doc) + "/history"
	}
	go func() {
		var out struct{ Memories, Revisions []store.Memory }
		err := a.getJSON(path, &out)
		a.post(func() {
			if req != a.memoryRequest {
				return
			}
			a.memoryLoading = false
			if err != nil {
				a.errMsg = err.Error()
				return
			}
			if detail != nil {
				a.memHistory = out.Revisions
			} else {
				a.memories = out.Memories
			}
		})
	}()
}

func (a *application) viewMemories(c *ui.Context, p nmemColors) {
	if a.selectedMemory != nil {
		a.memoryReader(c, p)
		return
	}
	directory(c, p, "Memories", func() {
		ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Children(func() {
			ui.Row(c).Gap(2).Children(func() {
				for _, t := range []struct{ key, label string }{{"", "All"}, {"decision", "Decision"}, {"fact", "Fact"}, {"procedure", "Procedure"}, {"insight", "Insight"}} {
					pillTab(c, p, t.label, a.memTypeFilter == t.key, func() { a.memTypeFilter = t.key; a.refreshMemories() })
				}
			})
			ui.Spacer(c)
			components.TextBox(c, &a.memSearch, components.TextBoxOptions{LeadingIcon: lucide.Search()}).Label("Search memories").Placeholder("Search memories…").Height(32).Width(190).Radius(16).OnChange(a.refreshMemories)
			components.IconButton(c, lucide.RefreshCw(), "Refresh memories", components.IconButtonPlain).OnClick(a.refreshMemories)
			primaryPillBtn(c, p, "New Memory", func() { a.memComposer = true })
		})
	}, func() {
		if a.memoryLoading {
			ui.Text(c, "Loading memories…").TextColor(p.Muted)
			return
		}
		if len(a.memories) == 0 && a.errMsg == "" {
			if a.memTypeFilter != "" || a.memSearch != "" {
				ui.Text(c, "No matching memories").FontSize(15).TextColor(p.Muted)
				ui.Row(c).Children(func() {
					quietPillBtn(c, p, nil, "Clear filters", func() { a.memSearch, a.memTypeFilter = "", ""; a.refreshMemories() })
				})
			} else {
				ui.Text(c, "Create your first memory or distill a conversation from Threads.").TextColor(p.Muted)
			}
		}
		for _, m := range a.memories {
			card := ui.Column(c.Key(m.ID)).FillWidth().Radius(16).Padding(16, 20).Gap(6).Background(p.Canvas).Border(1, p.Border).Focusable().Cursor(ui.CursorPointer).OnClick(func() { a.navigate(location{page: pageMemories, memory: &m}) })
			if card.Hovered() || card.FocusVisible() {
				card.Background(p.CardHover)
			}
			card.Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
					ui.Text(c, m.Title).FontSize(15).FontWeight(600).TextColor(p.Ink).SingleLine().Ellipsis("…").MinWidth(0)
					if m.Importance > 0 {
						components.Icon(c, lucide.Star()).Size(14, 14).TextColor(p.Tertiary)
						ui.Text(c, fmt.Sprintf("%.2g", m.Importance)).FontSize(12).TextColor(p.Tertiary)
					}
					ui.Spacer(c)
					ui.Text(c, relativeTimeShort(m.CreatedAt)).FontSize(12).TextColor(p.Tertiary).Shrink(0)
				})
				ui.Text(c, firstSingleLine(m.Body, 300)).FontSize(14).TextColor(p.Muted).SingleLine().Ellipsis("…")
				ui.Row(c).FillWidth().Wrap().AlignItems(ui.Center).Gap(8).Margin(3, 0, 0, 0).Children(func() {
					if m.Origin != "" {
						softTag(c, p, "source", m.Origin)
					}
					softTag(c, p, "type", m.UnitType)
					for i, label := range m.Labels {
						if i == 4 {
							softTag(c, p, "neutral", fmt.Sprintf("+%d", len(m.Labels)-i))
							break
						}
						softTag(c, p, "label", firstSingleLine(label, 28))
					}
				})
			})
		}
	})
	if a.memComposer {
		a.composeMemory(c, p)
	}
}

func (a *application) composeMemory(c *ui.Context, p nmemColors) {
	c.OnWindowShortcut(0, ui.KeyEscape, func() { a.memComposer = false })
	ui.Box(c.Key("compose")).Absolute().Top(0).Bottom(0).Left(0).Right(0).Background(ui.RGBA(0, 0, 0, .4)).AlignItems(ui.Center).Justify(ui.Center).OnClick(func() { a.memComposer = false }).Children(func() {
		ui.Column(c).Width(650).Padding(26).Radius(20).Gap(16).Background(p.Canvas).Border(1, p.Border).OnClick(func() {}).Children(func() {
			serifSectionTitle(c, p, "New Memory").FontSize(26)
			components.TextBox(c, &a.memTitleInput, components.TextBoxOptions{}).AutoFocus().Label("Title").Placeholder("Title").FillWidth()
			ui.Row(c).Gap(4).Children(func() {
				for _, kind := range []string{"decision", "fact", "procedure", "insight"} {
					pillTab(c, p, kind, a.memoryType == kind, func() { a.memoryType = kind })
				}
			})
			components.TextBox(c, &a.memBodyInput, components.TextBoxOptions{Multiline: true}).Label("Memory content").Placeholder("What do you want to remember?").Height(160).FillWidth()
			components.TextBox(c, &a.memLabelsInput, components.TextBoxOptions{}).Placeholder("Labels, separated by commas").FillWidth()
			if a.errMsg != "" {
				ui.Text(c, a.errMsg).TextColor(p.Danger).MaxLines(2)
			}
			ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Children(func() {
				quietPillBtn(c, p, nil, "Cancel", func() { a.memComposer = false })
				primaryPillBtn(c, p, "Save Memory", a.addMemoryAction).Disabled(strings.TrimSpace(a.memBodyInput) == "")
			})
		})
	})
}

func (a *application) memoryReader(c *ui.Context, p nmemColors) {
	readingPage(c, func() {
		ui.Row(c).Children(func() {
			quietPillBtn(c, p, lucide.ChevronLeft(), "All memories", func() { a.showDirectory(pageMemories) })
		})
		m := a.selectedMemory
		ui.Row(c).Gap(6).Children(func() {
			softTag(c, p, "type", m.UnitType)
			if m.Visible {
				softTag(c, p, "ok", "Visible_T")
			} else {
				softTag(c, p, "warn", m.WithheldWhy)
			}
		})
		serifSectionTitle(c, p, m.Title).FontSize(32)
		ui.Text(c, m.ID).FontSize(12).TextColor(p.Tertiary).Selectable()

		renderMarkdown(c, p, m.Body)

		ui.Row(c).Gap(8).Padding(4, 0, 0, 0).Children(func() {
			primaryPillBtn(c, p, "Trace in Graph", func() {
				a.openGraphNode("D:" + m.Doc)
				a.runAnalyzer("backtrace", "D:"+m.Doc)
			})
			quietPillBtn(c, p, lucide.Sparkles(), "Suggest links", func() {
				a.requestProposals("/api/v1/llm/suggest-links/" + url.PathEscape(m.Doc))
			})
			quietPillBtn(c, p, lucide.Link(), "Link", func() { a.memLinkOpen = !a.memLinkOpen })
		})

		if a.memLinkOpen {
			ui.Row(c).FillWidth().Gap(6).Children(func() {
				components.TextBox(c, &a.memLinkDst, components.TextBoxOptions{}).Placeholder("Target doc ID (requires)").Grow(1)
				primaryPillBtn(c, p, "Add", func() {
					dst := strings.TrimSpace(a.memLinkDst)
					if dst == "" {
						return
					}
					var updated store.Memory
					a.submitAction("POST", "/api/v1/memories/"+url.PathEscape(m.Doc)+"/links", map[string]any{"kind": "requires", "dst_doc": dst}, &updated, func() {
						if a.selectedMemory != m {
							return
						}
						a.selectedMemory = &updated
						a.history[a.historyIndex].memory = &updated
						a.memLinkDst = ""
						a.memLinkOpen = false
						a.refreshCurrentPage()
					})
				})
			})
		}

		ui.Column(c).FillWidth().Gap(8).Padding(14, 0, 0, 0).BorderWidth(0.5, 0, 0, 0).BorderColor(p.Border).Children(func() {
			ui.Text(c, fmt.Sprintf("M0 Byte Projections (%d)", len(m.Projections))).FontSize(12).FontWeight(500).TextColor(p.Muted)
			for _, pid := range m.Projections {
				ui.Row(c).Padding(6, 10).Radius(8).Background(p.Card).Border(0.5, p.Border).
					AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
					ui.Text(c, pid).Font("SF Mono").FontSize(11.5).TextColor(p.Ink).Selectable()
					softTag(c, p, "neutral", "M0")
				})
			}
		})
		if len(a.memHistory) > 0 {
			ui.Column(c).FillWidth().Gap(4).Padding(12, 0, 0, 0).BorderWidth(0.5, 0, 0, 0).BorderColor(p.Border).Children(func() {
				ui.Text(c, fmt.Sprintf("EVOLVES History (%d)", len(a.memHistory))).FontSize(12).FontWeight(500).TextColor(p.Muted)
				for _, rev := range a.memHistory {
					ui.Text(c, fmt.Sprintf("rev %d · %s", rev.Revision, rev.Status)).FontSize(12).TextColor(p.Muted)
				}
			})
		}
	})
}
