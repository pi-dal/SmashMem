package main

import (
	_ "embed"
	"fmt"
	_ "image/jpeg"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components"
	"github.com/oneo-me/onevra/source/icons/lucide"
	"github.com/pi-dal/smashmem/internal/store"
)

// Both still posters are local: no network access or motion behind reading text.
//
//go:embed assets/sunbeam/night-pines.jpg
var forestPoster []byte
var forest, _ = ui.DecodeBitmap(forestPoster)

//go:embed assets/sunbeam/ocean-reed.jpg
var oceanPoster []byte
var ocean, _ = ui.DecodeBitmap(oceanPoster)

// Prefer the brief's own decisions and sessions over the duplicated
// three-layer counts. Never substitute items from the live timeline.
func briefPreview(wm store.WorkingMemory) string {
	brief := wm.Content
	automatic := wm.Source == "deterministic_brief"
	if automatic {
		for _, heading := range []string{"## Active Decisions & Memories\n", "## Recent Agent Sessions\n"} {
			if _, body, found := strings.Cut(brief, heading); found {
				brief = body
				break
			}
		}
	}
	var lines []string
	plain := strings.NewReplacer("**", "", "`", "")
	for line := range strings.SplitSeq(brief, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimLeft(plain.Replace(line), "- ")
		if automatic && strings.HasSuffix(line, ", visible)") {
			if i := strings.LastIndex(line, " ("); i > 0 {
				line = line[:i]
			}
		}
		lines = append(lines, line)
		if len(lines) == 4 {
			break
		}
	}
	if len(lines) == 0 {
		return "Your working memory will appear here. Open Context to write or refresh your brief."
	}
	return strings.Join(lines, "\n")
}

func (a *application) viewHome(c *ui.Context, p deskColors) {
	readingPage(c, func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
			pageTitle(c, p, "Home")
			primaryButton(c, p, "Add memory", func() { a.selectPage(pageMemories); a.memComposer = true })
		})
		ui.Box(c).FillWidth().Height(224).Radius(40).Clip().Background(p.Sidebar).Children(func() {
			if p.Artwork != nil {
				ui.Image(c, p.Artwork).Absolute().Top(0).Left(0).Right(0).Bottom(0).Fit(ui.Cover)
			}
			ui.Row(c).Absolute().Top(0).Left(0).Right(0).Bottom(0).AlignItems(ui.Center).Padding(20).Gap(32).Background(p.ArtVeil).Children(func() {
				ui.Column(c).Grow(1).MinWidth(0).FillHeight().Radius(20).Padding(20, 24).Gap(10).Justify(ui.Center).Background(p.Card).Border(1, p.Border).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(12).Children(func() {
						label := "Today"
						if a.wm.DayKey != "" && a.wm.DayKey != time.Now().Format("2006-01-02") {
							label = "Latest focus"
						}
						ui.Text(c, label).FontSize(20).FontWeight(500).TextColor(p.Ink)
						ui.Text(c, a.wm.DayKey).FontSize(14).TextColor(p.Muted)
					})
					ui.Text(c, briefPreview(a.wm)).MaxLines(4).LineHeight(1.6).FontSize(15).TextColor(p.Ink).Ellipsis("…")
				})
				ui.Column(c).Width(206).Gap(8).Shrink(0).Children(func() {
					ui.Text(c, "Recent activity").FontSize(16).FontWeight(500).TextColor(p.Ink)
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
							col := p.Ink.Alpha(.25)
							if n > 0 {
								col = p.Ink
							}
							ui.Box(c).Width(8).Height(float32(min(46, 5+4*n))).Radius(3).Background(col)
						}
					})

					ui.Text(c, "Last 14 days · recent items").FontSize(13).TextColor(p.Ink)
				})
			})
		})
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Margin(-8, 0, 0, 0).Children(func() {
			quietButton(c, p, lucide.ArrowUpRight(), "View details", func() { a.selectPage(pageContext) })
			ui.Spacer(c)
			quietButton(c, p, lucide.GitGraph(), "Explore graph", func() { a.selectPage(pageGraph) })
			quietButton(c, p, lucide.ShieldCheck(), "Check a write", func() { a.selectPage(pageGuard) })
		})
		st := a.status.Stats
		ui.Column(c).FillWidth().Gap(6).Padding(12, 14, 16, 14).Radius(18).Background(p.Card).Border(1, p.Border).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(12).Children(func() {
				for _, item := range []struct {
					label string
					count int
					page  string
				}{
					{"D · Memories", st.MemoriesD, pageMemories}, {"E · Artifacts", st.HGArtifactsE, pageArtifacts}, {"M0 · Sources", st.SourcesM0, pageLibrary}, {"Threads", st.Threads, pageThreads},
				} {
					cell := ui.Row(c.Key(item.label)).Grow(1).MinWidth(0).Padding(8, 10).Radius(10).Gap(10).AlignItems(ui.Center).Cursor(ui.CursorPointer).Focusable().OnClick(func() { a.selectPage(item.page) })
					if cell.Hovered() || cell.FocusVisible() {
						cell.Background(p.CardHover)
					}
					cell.Children(func() {
						ui.Text(c, fmt.Sprint(item.count)).FontSize(22).FontWeight(500).TextColor(p.Ink).SingleLine()
						ui.Text(c, item.label).FontSize(13).TextColor(p.Muted).MinWidth(0)
					})
				}
			})
			ui.Text(c, fmt.Sprintf("%d projections  ·  %d hyperedges  ·  %d memory links", st.ProjectionsM0, st.HGHyperedgesE, st.LinksD)).FontSize(13).TextColor(p.Muted).Padding(0, 10)
		})
		if len(a.proposals) > 0 {
			quietButton(c, p, lucide.List(), fmt.Sprintf("Review proposals (%d)", len(a.proposals)), func() { a.selectPage(pageContext); a.contextReview = true })
		}
		a.timeline(c, p)
	})
}

func (a *application) timeline(c *ui.Context, p deskColors) {
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(4).Children(func() {
		for _, tab := range []struct{ key, label string }{{"", "All timeline"}, {"memory", "Memories"}, {"activity", "Activity"}} {
			pillTab(c, p, tab.label, a.timelineFilter == tab.key, func() { a.timelineFilter = tab.key })
		}
		ui.Spacer(c)
		components.TextBox(c, &a.timelineQuery, components.TextBoxOptions{LeadingIcon: lucide.Search()}).Label("Search timeline").Placeholder("Search timeline…").Width(200).Radius(16).Height(32)
	})
	type event struct {
		title, kind string
		at          time.Time
		dest        location
		job         *store.Job
	}
	var events []event
	for _, m := range a.homeMemories {
		events = append(events, event{title: m.Title, kind: "Memory", at: m.CreatedAt, dest: location{page: pageMemories, memory: &m}})
	}
	for _, t := range a.homeThreads {
		events = append(events, event{title: t.Title, kind: "Thread", at: t.UpdatedAt, dest: location{page: pageThreads, thread: &t}})
	}
	for _, j := range a.jobs {
		events = append(events, event{title: j.Kind + " · " + j.Summary, kind: "Activity", at: j.UpdatedAt, job: &j})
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
			ui.Row(c).FillWidth().Padding(10, 4).AlignItems(ui.Center).Gap(12).Focusable().Cursor(ui.CursorPointer).OnClick(func() {
				if ev.job != nil {
					if a.expandedJob == ev.job.JobID {
						a.expandedJob = ""
					} else {
						a.expandedJob = ev.job.JobID
					}
					return
				}
				a.navigate(ev.dest)
			}).Children(func() {
				icon := lucide.Clock()
				if ev.kind == "Thread" {
					icon = lucide.MessageCircle()
				} else if ev.kind == "Memory" {
					icon = lucide.Lightbulb()
				}
				components.Icon(c, icon).Size(16, 16).TextColor(p.Muted)
				if ev.job != nil {
					softTag(c, p, "neutral", ev.job.Status)
				}
				ui.Text(c, ev.title).FontSize(14).TextColor(p.Ink).SingleLine().Ellipsis("…").Grow(1).MinWidth(0)
				ui.Text(c, ev.at.Local().Format("15:04")).FontSize(12).TextColor(p.Tertiary).Shrink(0)
			})
			if ev.job != nil && a.expandedJob == ev.job.JobID {
				surface(c, p).Children(func() {
					ui.Text(c, ev.title).FontSize(14).TextColor(p.Ink).Selectable()
					if ev.job.Target != "" {
						ui.Text(c, ev.job.Target).FontSize(13).TextColor(p.Muted).Selectable()
					}
					if ev.job.ErrorText != "" {
						ui.Text(c, ev.job.ErrorText).FontSize(13).TextColor(p.Danger).Selectable()
					}
				})
			}
		}
		if last == "" {
			ui.Text(c, "No matching activity").FontSize(14).TextColor(p.Muted)
		}
	})
}

func (a *application) viewContext(c *ui.Context, p deskColors) {
	readingPage(c, func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
			pageTitle(c, p, "Context")
			ui.Row(c).Gap(8).Children(func() {
				if a.contextReview {
					quietButton(c, p, lucide.RefreshCw(), "Refresh", a.refreshCurrentPage)
				} else if a.wmEditing {
					quietButton(c, p, nil, "Cancel", func() { a.wmEditing = false; a.wmEditor = a.wm.Content })
					primaryButton(c, p, "Save", func() { a.updateBrief(false) })
				} else {
					quietButton(c, p, lucide.RefreshCw(), "Refresh brief", func() { a.updateBrief(true) })
					quietButton(c, p, lucide.Pencil(), "Edit", func() { a.wmEditing = true })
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

func (a *application) reviewProposals(c *ui.Context, p deskColors) {
	ui.Column(c).FillWidth().Gap(10).Children(func() {
		ui.Text(c, fmt.Sprintf("Pending Reviews (%d)", len(a.proposals))).FontSize(14).FontWeight(600).TextColor(p.Ink)
		if len(a.proposals) == 0 {
			surface(c, p).Children(func() {
				ui.Text(c, "Everything is reviewed. Distill a thread or suggest links from a memory to review new proposals.").FontSize(13).TextColor(p.Muted)
			})
			return
		}
		for _, prop := range a.proposals {
			prop := prop
			surface(c, p).Children(func() {
				ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Gap(10).Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
						softTag(c, p, "type", prop.UnitType)
						ui.Text(c, prop.Title).FontSize(14).FontWeight(600).TextColor(p.Ink)
					})
					ui.Row(c).Gap(8).Children(func() {
						quietButton(c, p, nil, "Dismiss", func() {
							a.submitAction("POST", "/api/v1/proposals/"+url.PathEscape(prop.ProposalID)+"/resolve", map[string]any{"approve": false}, nil, a.refreshAll)
						})
						quietButton(c, p, nil, "Approve", func() {
							a.submitAction("POST", "/api/v1/proposals/"+url.PathEscape(prop.ProposalID)+"/resolve", map[string]any{"approve": true}, nil, a.refreshAll)
						})
					})
				})
				ui.Text(c, prop.Body).FontSize(13).TextColor(p.Muted).Selectable()
			})
		}
	})
}
