package main

import (
	_ "embed"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components"
	"github.com/oneo-me/onevra/source/icons/lucide"
	"github.com/pi-dal/smashmem/internal/store"
)

//go:embed assets/focus.png
var focusPaper []byte
var focusArt, _ = ui.DecodeBitmap(focusPaper)

func (a *application) viewHome(c *ui.Context, p nmemColors) {
	readingPage(c, func() {
		ui.Row(c).FillWidth().MinHeight(264).Gap(32).AlignItems(ui.Start).Children(func() {
			ui.Column(c).Grow(1).MinWidth(0).Gap(14).Children(func() {
				serifPageTitle(c, p, "Home").Margin(0, 0, 20, 0)
				ui.Row(c).AlignItems(ui.Center).Gap(14).Children(func() {
					label := "Today"
					if a.wm.DayKey != "" && a.wm.DayKey != time.Now().Format("2006-01-02") {
						label = "Latest focus"
					}
					serifSectionTitle(c, p, label).FontSize(24)
					ui.Text(c, a.wm.DayKey).FontSize(14).TextColor(p.Tertiary)
				})
				var lines []string
				for _, line := range strings.Split(a.wm.Content, "\n") {
					line = strings.TrimSpace(line)
					if line == "" || strings.HasPrefix(line, "#") {
						continue
					}
					lines = append(lines, strings.TrimLeft(strings.NewReplacer("**", "", "`", "").Replace(line), "- "))
					if len(lines) == 4 {
						break
					}
				}
				if len(lines) == 0 {
					lines = append(lines, "Your working memory will appear here. Open Context to write or refresh your brief.")
				}
				ui.Text(c, strings.Join(lines, "\n")).MaxLines(4).LineHeight(1.45).FontSize(14).TextColor(p.Muted).Ellipsis("…")
				ui.Row(c).Gap(10).Children(func() {
					quietPillBtn(c, p, lucide.ArrowUpRight(), "View details", func() { a.selectPage(pageContext) })
					quietPillBtn(c, p, lucide.Plus(), "Add memory", func() { a.selectPage(pageMemories); a.memComposer = true })
				})
			})
			if focusArt != nil {
				ui.Image(c, focusArt).Fit(ui.Contain).Size(211, 264).Shrink(0).Cursor(ui.CursorPointer).OnClick(func() { a.selectPage(pageContext) })
			}
		})
		st := a.status.Stats
		ui.Row(c).FillWidth().Margin(24, 0, 16, 0).Padding(24, 28).Height(156).Gap(14).AlignItems(ui.Center).Radius(20).Border(1, p.Border).Children(func() {
			for _, item := range []struct {
				label string
				count int
				page  string
			}{
				{"M0 · Sources", st.SourcesM0, pageLibrary}, {"E · Artifacts", st.HGArtifactsE, pageArtifacts}, {"D · Memories", st.MemoriesD, pageMemories}, {"Threads", st.Threads, pageThreads},
			} {
				ui.Column(c.Key(item.label)).Grow(1).MinWidth(0).Gap(6).Cursor(ui.CursorPointer).OnClick(func() { a.selectPage(item.page) }).Children(func() {
					serifSectionTitle(c, p, fmt.Sprint(item.count)).FontSize(32)
					ui.Text(c, item.label).FontSize(13).TextColor(p.Muted)
				})
			}
			ui.Column(c).Width(210).Gap(9).Padding(0, 0, 0, 20).BorderWidth(0, 0, 0, 1).BorderColor(p.Border).Children(func() {
				ui.Text(c, "Recent activity").FontSize(13).TextColor(p.Muted)
				// Daily activity in the loaded timeline, oldest day first.
				var days [14]int
				now := time.Now()
				for i := range days {
					day := now.AddDate(0, 0, i-13).Format(time.DateOnly)
					for _, m := range a.homeMemories {
						if m.CreatedAt.Local().Format(time.DateOnly) == day {
							days[i]++
						}
					}
					for _, t := range a.homeThreads {
						if t.UpdatedAt.Local().Format(time.DateOnly) == day {
							days[i]++
						}
					}
				}
				ui.Row(c).Height(46).AlignItems(ui.End).Gap(5).Children(func() {
					for _, n := range days {
						col := p.PillSelected
						if n > 0 {
							col = p.Muted
						}
						ui.Box(c).Width(8).Height(float32(min(46, 5+4*n))).Radius(3).Background(col)
					}
				})
				ui.Text(c, "Last 14 days · recent items").FontSize(12).TextColor(p.Tertiary)
			})
		})
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
			components.Icon(c, lucide.GitGraph()).Size(18, 18).TextColor(p.LayerD)
			ui.Text(c, fmt.Sprintf("%d projections  ·  %d hyperedges  ·  %d memory links", st.ProjectionsM0, st.HGHyperedgesE, st.LinksD)).FontSize(13).TextColor(p.Muted).Grow(1).MinWidth(0)
			quietPillBtn(c, p, lucide.GitGraph(), "Explore graph", func() { a.selectPage(pageGraph) })
			quietPillBtn(c, p, lucide.ShieldCheck(), "Check a write", func() { a.selectPage(pageGuard) })
		})
		if len(a.proposals) > 0 {
			a.reviewProposals(c, p)
		}
		a.timeline(c, p)
	})
}

func (a *application) timeline(c *ui.Context, p nmemColors) {
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(4).Children(func() {
		for _, tab := range []struct{ key, label string }{{"", "All timeline"}, {"memory", "Memories"}, {"activity", "My activity"}} {
			pillTab(c, p, tab.label, a.timelineFilter == tab.key, func() { a.timelineFilter = tab.key })
		}
		ui.Spacer(c)
		components.TextBox(c, &a.timelineQuery, components.TextBoxOptions{LeadingIcon: lucide.Search()}).Label("Search timeline").Placeholder("Search timeline…").Width(200).Radius(16).Height(32)
	})
	type event struct {
		title, kind string
		at          time.Time
		dest        location
	}
	var events []event
	for _, m := range a.homeMemories {
		events = append(events, event{m.Title, "Memory", m.CreatedAt, location{page: pageMemories, memory: &m}})
	}
	for _, t := range a.homeThreads {
		events = append(events, event{t.Title, "Thread", t.UpdatedAt, location{page: pageThreads, thread: &t}})
	}
	for _, j := range a.jobs {
		events = append(events, event{j.Kind + " · " + j.Summary, "Activity", j.UpdatedAt, location{page: pageAPI}})
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].at.After(events[j].at) })
	q := strings.ToLower(strings.TrimSpace(a.timelineQuery))
	ui.Column(c).FillWidth().Gap(8).Children(func() {
		last := ""
		for _, ev := range events {
			if (a.timelineFilter == "memory" && ev.kind != "Memory") || (a.timelineFilter == "activity" && ev.kind == "Memory") || !strings.Contains(strings.ToLower(ev.title), q) {
				continue
			}
			day := ev.at.Local().Format("Monday, January 2")
			if day != last {
				last = day
				ui.Text(c, day).FontSize(13).TextColor(p.Tertiary).Padding(10, 4)
			}
			ui.Row(c).FillWidth().Padding(10, 4).AlignItems(ui.Center).Gap(12).Cursor(ui.CursorPointer).OnClick(func() { a.navigate(ev.dest) }).Children(func() {
				icon := lucide.Clock()
				if ev.kind == "Thread" {
					icon = lucide.MessageCircle()
				} else if ev.kind == "Memory" {
					icon = lucide.Lightbulb()
				}
				components.Icon(c, icon).Size(16, 16).TextColor(p.Muted)
				ui.Text(c, ev.title).FontSize(14).TextColor(p.Ink).SingleLine().Ellipsis("…").Grow(1).MinWidth(0)
				ui.Text(c, ev.at.Local().Format("15:04")).FontSize(12).TextColor(p.Tertiary).Shrink(0)
			})
		}
		if last == "" {
			ui.Text(c, "No matching activity").FontSize(14).TextColor(p.Muted)
		}
	})
}

func (a *application) viewContext(c *ui.Context, p nmemColors) {
	readingPage(c, func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
			serifPageTitle(c, p, "Context")
			ui.Row(c).Gap(8).Children(func() {
				if a.contextReview {
					quietPillBtn(c, p, lucide.RefreshCw(), "Refresh", a.refreshCurrentPage)
				} else if a.wmEditing {
					quietPillBtn(c, p, nil, "Cancel", func() { a.wmEditing = false; a.wmEditor = a.wm.Content })
					primaryPillBtn(c, p, "Save", func() { a.updateBrief(false) })
				} else {
					quietPillBtn(c, p, lucide.RefreshCw(), "Refresh brief", func() { a.updateBrief(true) })
					quietPillBtn(c, p, lucide.Pencil(), "Edit", func() { a.wmEditing = true })
				}
			})
		})
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			pillTab(c, p, "Working memory", !a.contextReview, func() { a.contextReview = false })
			pillTab(c, p, fmt.Sprintf("Pending reviews (%d)", len(a.proposals)), a.contextReview, func() { a.contextReview = true })
			ui.Spacer(c)
			ui.Text(c, a.wm.DayKey).FontSize(14).TextColor(p.Tertiary)
		})
		if a.contextReview {
			a.reviewProposals(c, p)
			return
		}
		if a.wmEditing {
			components.TextBox(c, &a.wmEditor, components.TextBoxOptions{Multiline: true}).FillWidth().Height(360)
		} else {
			renderMarkdown(c, p, a.wm.Content)
		}
	})
}

func (a *application) updateBrief(refresh bool) {
	day, body := a.wm.DayKey, a.wmEditor
	go func() {
		var wm store.WorkingMemory
		var err error
		if refresh {
			err = a.postJSON("/api/v1/working-memory/refresh", map[string]any{}, &wm)
		} else {
			err = a.putJSON("/api/v1/working-memory", map[string]any{"day_key": day, "content": body}, &wm)
		}
		a.post(func() {
			if err != nil {
				a.errMsg = err.Error()
				return
			}
			if a.wmEditor == body {
				a.wm = wm
				a.wmEditor = wm.Content
				a.wmEditing = false
			}
		})
	}()
}

func (a *application) reviewProposals(c *ui.Context, p nmemColors) {
	ui.Column(c).FillWidth().Gap(10).Children(func() {
		ui.Text(c, fmt.Sprintf("Pending Reviews (%d)", len(a.proposals))).FontSize(14).FontWeight(600).TextColor(p.Ink)
		if len(a.proposals) == 0 {
			nmemCard(c, p).Children(func() {
				ui.Text(c, "Everything is reviewed. Distill a thread or suggest links from a memory to review new proposals.").FontSize(13).TextColor(p.Muted)
			})
			return
		}
		for _, prop := range a.proposals {
			prop := prop
			nmemCard(c, p).Children(func() {
				ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Gap(10).Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
						softTag(c, p, "type", prop.UnitType)
						ui.Text(c, prop.Title).FontSize(14).FontWeight(600).TextColor(p.Ink)
					})
					ui.Row(c).Gap(8).Children(func() {
						quietPillBtn(c, p, nil, "Dismiss", func() {
							a.submitAction("POST", "/api/v1/proposals/"+url.PathEscape(prop.ProposalID)+"/resolve", map[string]any{"approve": false}, nil, a.refreshAll)
						})
						primaryPillBtn(c, p, "Approve", func() {
							a.submitAction("POST", "/api/v1/proposals/"+url.PathEscape(prop.ProposalID)+"/resolve", map[string]any{"approve": true}, nil, a.refreshAll)
						})
					})
				})
				ui.Text(c, prop.Body).FontSize(13).TextColor(p.Muted).Selectable()
			})
		}
	})
}
