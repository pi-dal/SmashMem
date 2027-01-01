package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components"
	"github.com/oneo-me/onevra/source/icons/lucide"
	"github.com/pi-dal/smashmem/internal/store"
)

func (a *application) refreshMemories() {
	a.cancelMemoryRequest()
	a.memoryRequest++
	req := a.memoryRequest
	a.memoryLoading = true
	a.memories = nil
	a.errMsg = ""
	detail := a.selectedMemory
	path := "/api/v1/memories?limit=200&q=" + url.QueryEscape(strings.TrimSpace(a.memSearch)) + "&unit_type=" + url.QueryEscape(a.memTypeFilter)
	if detail != nil {
		a.clearAnalysis()
		a.memHistory = nil
		path = "/api/v1/memories/" + url.PathEscape(detail.Doc) + "/history"
	}
	reqCtx, cancel := context.WithCancel(context.Background())
	a.memoryCancel = cancel
	go func() {
		var out struct{ Memories, Revisions []store.Memory }
		err := a.getJSONCtx(reqCtx, path, &out)
		a.post(func() {
			if req != a.memoryRequest {
				return
			}
			a.memoryLoading = false
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				a.errMsg = err.Error()
				return
			}
			if detail != nil {
				for i := range out.Revisions {
					fresh := &out.Revisions[i]
					if fresh.ID == detail.ID {
						a.memHistory = out.Revisions
						a.selectedMemory = fresh
						a.history[a.historyIndex].memory = fresh
						return
					}
				}
				a.errMsg = "This revision is no longer available."
			} else {
				a.memories = out.Memories
			}
		})
	}()
}

func (a *application) viewMemories(c *ui.Context, p deskColors) {
	if a.selectedMemory != nil {
		a.memoryReader(c, p)
		return
	}
	directory(c, p, "Memories", func() {
		ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Row(c).Gap(2).Children(func() {
				for _, t := range []struct{ key, label string }{{"", "All"}, {"decision", "Decision"}, {"fact", "Fact"}, {"procedure", "Procedure"}, {"insight", "Insight"}} {
					pillTab(c, p, t.label, a.memTypeFilter == t.key, func() { a.memTypeFilter = t.key; a.refreshMemories() })
				}
			})
			ui.Spacer(c)
			components.TextBox(c, &a.memSearch, components.TextBoxOptions{LeadingIcon: lucide.Search()}).Label("Search memories").Placeholder("Search memories…").Height(32).Width(172).Radius(16).OnChange(a.refreshMemories)
			components.IconButton(c, lucide.RefreshCw(), "Refresh memories", components.IconButtonPlain).OnClick(a.refreshMemories)
			primaryButton(c, p, "New Memory", func() { a.memComposer = true })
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
					quietButton(c, p, nil, "Clear filters", func() { a.memSearch, a.memTypeFilter = "", ""; a.refreshMemories() })
				})
			} else {
				ui.Text(c, "Create your first memory or distill a conversation from Threads.").TextColor(p.Muted)
			}
		}
		for _, m := range a.memories {
			card := ui.Column(c.Key(m.ID)).FillWidth().Radius(14).Padding(16, 20).Gap(6).Background(p.Card).Border(1, p.Border).Focusable().Cursor(ui.CursorPointer).OnClick(func() { a.navigate(location{page: pageMemories, memory: &m}) })
			if card.Hovered() || card.FocusVisible() {
				card.Background(p.CardHover)
			}
			card.Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
					ui.Text(c, m.Title).FontSize(17).FontWeight(500).TextColor(p.Ink).SingleLine().Ellipsis("…").MinWidth(0)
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

func (a *application) composeMemory(c *ui.Context, p deskColors) {
	c.OnWindowShortcut(0, ui.KeyEscape, func() { a.memComposer = false })
	ui.Box(c.Key("compose")).Absolute().Top(0).Bottom(0).Left(0).Right(0).Background(p.Scrim.Alpha(.45)).AlignItems(ui.Center).Justify(ui.Center).OnClick(func() { a.memComposer = false }).Children(func() {
		floatingPanel(c, ui.Column(c).Width(640).Padding(24).Gap(16).OnClick(func() {}), func() {
			sectionTitle(c, p, "New Memory").FontSize(26)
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
				quietButton(c, p, nil, "Cancel", func() { a.memComposer = false })
				primaryButton(c, p, "Save Memory", a.addMemoryAction).Disabled(strings.TrimSpace(a.memBodyInput) == "")
			})
		})
	})
}

func (a *application) memoryReader(c *ui.Context, p deskColors) {
	readingPage(c, func() {
		ui.Row(c).Children(func() {
			quietButton(c, p, lucide.ChevronLeft(), "All memories", func() { a.showDirectory(pageMemories) })
		})
		if a.memoryLoading {
			ui.Text(c, "Verifying memory…").TextColor(p.Muted)
			return
		}
		m := a.selectedMemory
		if len(a.memHistory) == 0 {
			sectionTitle(c, p, "Memory unavailable")
			quietButton(c, p, lucide.RefreshCw(), "Retry", a.refreshMemories)
			return
		}
		if !m.Visible {
			sectionTitle(c, p, "Memory withheld")
			ui.Text(c, m.ID+" · "+m.WithheldWhy).FontSize(14).TextColor(p.Warn)
			return
		}
		ui.Row(c).Gap(6).Children(func() {
			softTag(c, p, "type", m.UnitType)
			softTag(c, p, "ok", "Visible")
		})
		pageTitle(c, p, m.Title).FontSize(36)
		ui.Text(c, m.ID).FontSize(12).TextColor(p.Tertiary).Selectable()

		renderMarkdown(c, p, m.Body)

		ui.Row(c).FillWidth().Wrap().Gap(8).Padding(4, 0, 0, 0).Children(func() {
			primaryButton(c, p, "Trace in Graph", func() {
				a.openDiary(m.Doc, m.ID)
			})
			quietButton(c, p, lucide.ShieldCheck(), "Check dependencies", func() { a.runClosureCheck(m.ID) })
			quietButton(c, p, lucide.MessageCircle(), "Ask AI", func() {
				if a.ai.pending {
					return
				}
				a.ai = assistantState{seed: m.ID}
				a.selectPage(pageAI)
			}).Disabled(a.ai.pending)
			quietButton(c, p, lucide.Sparkles(), "Suggest links", func() {
				a.requestProposals("/api/v1/llm/suggest-links/" + url.PathEscape(m.Doc))
			})
			quietButton(c, p, lucide.Link(), "Link", func() { a.memLinkOpen = !a.memLinkOpen })
		})

		a.dependencySummary(c, p)
		if a.memLinkOpen {
			ui.Row(c).FillWidth().Gap(6).Children(func() {
				components.TextBox(c, &a.memLinkDst, components.TextBoxOptions{}).Placeholder("Required memory (document ID)").Grow(1)
				quietButton(c, p, nil, "Add", func() {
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
			ui.Text(c, fmt.Sprintf("Source anchors · M0 (%d)", len(m.Projections))).FontSize(12).FontWeight(500).TextColor(p.Muted)
			for _, pid := range m.Projections {
				ui.Row(c.Key(pid)).FillWidth().Gap(8).Padding(6, 10).Radius(8).Background(p.Card).Border(1, p.Border).
					AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
					ui.Text(c, pid).Font("JetBrains Mono").FontSize(12).TextColor(p.Ink).Grow(1).MinWidth(0).Selectable()
					if source := m.ProjectionSources[pid]; source != "" {
						quietButton(c, p, lucide.BookOpen(), "Open source", func() {
							a.navigate(location{page: pageGraph, graph: graphLocation{diary: "D:" + m.Doc, anchor: m.ID, projection: pid, focus: "M0:" + source, selected: "M0:" + source}})
						})
					} else {
						softTag(c, p, "neutral", "M0")
					}
				})
			}
		})
		if len(a.memHistory) > 0 {
			ui.Column(c).FillWidth().Gap(4).Padding(12, 0, 0, 0).BorderWidth(0.5, 0, 0, 0).BorderColor(p.Border).Children(func() {
				ui.Text(c, fmt.Sprintf("Revision history (%d)", len(a.memHistory))).FontSize(12).FontWeight(500).TextColor(p.Muted)
				for _, rev := range a.memHistory {
					ui.Text(c, fmt.Sprintf("rev %d · %s", rev.Revision, rev.Status)).FontSize(12).TextColor(p.Muted)
				}
			})
		}
	})
}
