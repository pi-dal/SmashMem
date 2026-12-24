package main

import (
	"fmt"
	"net/url"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components"
	"github.com/oneo-me/onevra/source/icons/lucide"
	"github.com/pi-dal/smashmem/internal/api"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
	"github.com/pi-dal/smashmem/internal/syncer"
)

// Home — 1:1 Nowledge Mem calm editorial Working Memory (with rich Markdown!) + Pending Proposals.
func (a *application) viewHome(c *ui.Context, p nmemColors) {
	components.ScrollView(c, components.ScrollViewOptions{}).Fill().Children(func() {
		ui.Column(c).FillWidth().MaxWidth(820).Padding(36, 44).Gap(22).Children(func() {
			// Editorial serif header
			ui.Row(c).FillWidth().AlignItems(ui.End).Justify(ui.SpaceBetween).Children(func() {
				ui.Column(c).Gap(6).Children(func() {
					serifPageTitle(c, p, "Home")
					ui.Text(c, fmt.Sprintf("Working Memory · %s · %d memories across %d sessions",
						a.wm.DayKey, a.status.Stats.MemoriesD, a.status.Stats.Threads)).FontSize(13.5).TextColor(p.Muted)
				})
				ui.Row(c).Gap(8).Children(func() {
					quietPillBtn(c, p, lucide.RefreshCw(), "Refresh brief", func() {
						go func() {
							var wm store.WorkingMemory
							if err := a.postJSON("/api/v1/working-memory/refresh", map[string]any{}, &wm); err == nil {
								a.post(func() { a.wm = wm; a.wmEditor = wm.Content })
							}
						}()
					})
					if a.wmEditing {
						primaryPillBtn(c, p, "Save", func() {
							content := a.wmEditor
							go func() {
								var wm store.WorkingMemory
								if err := a.putJSON("/api/v1/working-memory", map[string]any{"day_key": a.wm.DayKey, "content": content}, &wm); err == nil {
									a.post(func() { a.wm = wm; a.wmEditing = false })
								}
							}()
						})
					} else {
						quietPillBtn(c, p, lucide.Pencil(), "Edit", func() { a.wmEditing = true })
					}
				})
			})

			// Calm 3-Layer Overview Strip (single 14px card with hairline vertical dividers)
			ui.Row(c).FillWidth().Radius(14).Background(p.Card).Border(0.5, p.Border).Children(func() {
				type statCell struct {
					k, v  string
					color ui.Color
					page  string
				}
				cells := []statCell{
					{"Layer D · Memories", fmt.Sprintf("%d active", a.status.Stats.MemoriesD), p.LayerD, pageMemories},
					{"Layer E · Hypergraph", fmt.Sprintf("%d artifacts", a.status.Stats.HGArtifactsE), p.LayerE, pageGraph},
					{"Layer M0 · Sources", fmt.Sprintf("%d anchored", a.status.Stats.SourcesM0), p.LayerM0, pageThreads},
				}
				for i, cell := range cells {
					cell := cell
					leftB := float32(0)
					if i > 0 {
						leftB = 0.5
					}
					ui.Column(c.Key("hm-stat-"+cell.k)).Grow(1).MinWidth(0).Padding(14, 18).Gap(4).
						BorderWidth(0, 0, 0, leftB).BorderColor(p.Border).Cursor(ui.CursorPointer).
						OnClick(func() { a.selectPage(cell.page) }).Children(func() {
						ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
							ui.Box(c).Size(6, 6).Radius(999).Background(cell.color)
							ui.Text(c, cell.k).FontSize(12).TextColor(p.Muted)
						})
						ui.Text(c, cell.v).FontSize(15).FontWeight(600).TextColor(p.Ink)
					})
				}
			})

			// Calm Working Memory Editorial Card (TRUE native Markdown rendering!)
			ui.Column(c).FillWidth().Radius(14).Background(p.Card).Border(0.5, p.Border).Children(func() {
				ui.Row(c).FillWidth().Padding(14, 22).BorderWidth(0, 0, 0.5, 0).BorderColor(p.Border).
					Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
					ui.Text(c, "Daily Working Memory").FontSize(13.5).FontWeight(600).TextColor(p.Ink)
					softTag(c, p, "neutral", a.wm.Source)
				})
				ui.Column(c).FillWidth().Padding(18, 22, 22, 22).Children(func() {
					if a.wmEditing {
						components.TextBox(c, &a.wmEditor, components.TextBoxOptions{Multiline: true}).FillWidth().Height(260)
					} else {
						renderMarkdown(c, p, a.wm.Content)
					}
				})
			})

			// Pending LLM Proposals review cards
			ui.Column(c).FillWidth().Gap(10).Children(func() {
				ui.Text(c, fmt.Sprintf("Pending Reviews (%d)", len(a.proposals))).FontSize(14).FontWeight(600).TextColor(p.Ink)
				if len(a.proposals) == 0 {
					nmemCard(c, p).Children(func() {
						ui.Text(c, "Everything is reviewed. Distill a session from Threads or suggest links from Memories to queue grounded proposals.").FontSize(13).TextColor(p.Muted)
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
									go func() {
										_ = a.postJSON("/api/v1/proposals/"+url.PathEscape(prop.ProposalID)+"/resolve", map[string]any{"approve": false}, nil)
										a.refreshAll()
									}()
								})
								primaryPillBtn(c, p, "Approve to D", func() {
									go func() {
										_ = a.postJSON("/api/v1/proposals/"+url.PathEscape(prop.ProposalID)+"/resolve", map[string]any{"approve": true}, nil)
										a.refreshAll()
									}()
								})
							})
						})
						ui.Text(c, prop.Body).FontSize(13).TextColor(p.Muted).Selectable()
					})
				}
			})
		})
	})
}

// Memories — 1:1 Nowledge Mem grouped list + serene Markdown reading pane.
func (a *application) viewMemories(c *ui.Context, p nmemColors) {
	ui.Row(c).Fill().MinWidth(0).MinHeight(0).AlignItems(ui.Stretch).Children(func() {
		// Left reading list
		ui.Column(c).Grow(1).MinWidth(0).FillHeight().MinHeight(0).Padding(28, 32, 16, 32).Gap(16).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.End).Justify(ui.SpaceBetween).Gap(12).Children(func() {
				ui.Column(c).Gap(4).MinWidth(0).Grow(1).Children(func() {
					serifPageTitle(c, p, "Memories")
					ui.Text(c, "Layer-D memories anchored to immutable M0 byte projections.").FontSize(13).TextColor(p.Muted).SingleLine().Ellipsis("…")
				})
				primaryPillBtn(c, p, "+ New Memory", func() { a.memComposer = !a.memComposer })
			})

			// Borderless pill filter tabs + pill search bar
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(10).Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(4).Children(func() {
					for _, tp := range []struct{ k, lbl string }{{"", "All"}, {"decision", "Decision"}, {"fact", "Fact"}, {"procedure", "Procedure"}, {"insight", "Insight"}} {
						tp := tp
						pillTab(c, p, tp.lbl, a.memTypeFilter == tp.k, func() {
							a.memTypeFilter = tp.k
							a.refreshCurrentPage()
						})
					}
				})
				ui.Row(c).Width(220).Children(func() {
					components.TextBox(c, &a.memSearch, components.TextBoxOptions{LeadingIcon: lucide.Search()}).
						Placeholder("Search memories").Radius(999).OnSubmit(func() { a.refreshCurrentPage() })
				})
			})

			if a.memComposer {
				nmemCard(c, p).Children(func() {
					ui.Text(c, "New M0-Anchored Memory").FontSize(13.5).FontWeight(600).TextColor(p.Ink)
					ui.Row(c).FillWidth().Gap(8).Children(func() {
						components.TextBox(c, &a.memTitleInput, components.TextBoxOptions{}).Placeholder("Title").Grow(1)
						components.TextBox(c, &a.memLabelsInput, components.TextBoxOptions{}).Placeholder("labels (comma)").Width(180)
					})
					components.TextBox(c, &a.memBodyInput, components.TextBoxOptions{Multiline: true}).
						Placeholder("Write a concrete decision, fact, or procedure...").FillWidth().Height(84)
					ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Children(func() {
						quietPillBtn(c, p, nil, "Cancel", func() { a.memComposer = false })
						primaryPillBtn(c, p, "Save Memory", a.addMemoryAction)
					})
				})
			}

			// Single grouped 14px rounded card with 0.5px internal hairline dividers (1:1 AI Models / Connectors craft)
			components.ScrollView(c, components.ScrollViewOptions{}).Grow(1).FillWidth().MinHeight(0).Children(func() {
				if len(a.memories) == 0 {
					nmemCard(c, p).Children(func() {
						ui.Text(c, "No Layer-D memories yet. Click '+ New Memory' or distill an imported session.").FontSize(13).TextColor(p.Muted)
					})
					return
				}
				ui.Column(c).FillWidth().Radius(14).Background(p.Card).Border(0.5, p.Border).Children(func() {
					for idx, m := range a.memories {
						m := m
						sel := a.selectedMemory != nil && a.selectedMemory.Doc == m.Doc
						rowBG := ui.RGBA(0, 0, 0, 0)
						if sel {
							rowBG = p.PillSelected
						}
						topB := float32(0)
						if idx > 0 {
							topB = 0.5
						}
						ui.Column(c.Key("mem-"+m.Doc)).FillWidth().Padding(14, 18).Gap(6).
							Background(rowBG).BorderWidth(topB, 0, 0, 0).BorderColor(p.Border).
							Cursor(ui.CursorPointer).OnClick(func() {
							copyM := m
							a.selectedMemory = &copyM
							go func() {
								var h struct {
									Revisions []store.Memory `json:"revisions"`
								}
								if a.getJSON("/api/v1/memories/"+url.PathEscape(m.Doc)+"/history", &h) == nil {
									a.post(func() { a.memHistory = h.Revisions })
								}
							}()
						}).Children(func() {
							ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Gap(8).Children(func() {
								ui.Text(c, m.Title).FontSize(14).FontWeight(weightIf(sel, 600, 500)).TextColor(p.Ink).SingleLine().Ellipsis("…").Grow(1)
								softTag(c, p, "type", m.UnitType)
								if m.Visible {
									softTag(c, p, "ok", fmt.Sprintf("rev %d", m.Revision))
								} else {
									softTag(c, p, "warn", m.WithheldWhy)
								}
							})
							ui.Text(c, firstSingleLine(m.Body, 110)).FontSize(12.5).TextColor(p.Muted).SingleLine().Ellipsis("…")
							if len(m.Labels) > 0 {
								ui.Row(c).Gap(6).Children(func() {
									for _, lbl := range m.Labels {
										softTag(c, p, "label", lbl)
									}
								})
							}
						})
					}
				})
			})
		})

		// Right serene memory reading pane
		ui.Column(c).Width(380).FillHeight().MinHeight(0).Background(p.Sidebar).BorderWidth(0, 0, 0, 0.5).BorderColor(p.Border).Children(func() {
			components.ScrollView(c, components.ScrollViewOptions{}).Fill().Children(func() {
				ui.Column(c).FillWidth().Padding(28, 24).Gap(16).Children(func() {
					if a.selectedMemory == nil {
						ui.Text(c, "Select a memory to inspect its M0 anchors, EVOLVES revisions, and graph closure.").FontSize(13).TextColor(p.Muted)
						return
					}
					m := a.selectedMemory
					ui.Row(c).Gap(6).Children(func() {
						softTag(c, p, "type", m.UnitType)
						if m.Visible {
							softTag(c, p, "ok", "Visible_T")
						} else {
							softTag(c, p, "warn", m.WithheldWhy)
						}
					})
					serifSectionTitle(c, p, m.Title)
					ui.Text(c, m.ID).FontSize(12).TextColor(p.Tertiary).Selectable()

					renderMarkdown(c, p, m.Body)

					ui.Row(c).Gap(8).Padding(4, 0, 0, 0).Children(func() {
						primaryPillBtn(c, p, "Trace in Graph", func() {
							a.selectedNodeID = "D:" + m.Doc
							a.selectPage(pageGraph)
							a.runAnalyzer("backtrace", "D:"+m.Doc)
						})
						quietPillBtn(c, p, lucide.Sparkles(), "Suggest links", func() {
							go func() {
								_ = a.postJSON("/api/v1/llm/suggest-links/"+url.PathEscape(m.Doc), map[string]any{}, nil)
								a.post(func() { a.noticeMsg = "Link proposals added to Home" })
							}()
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
								go func() {
									var updated store.Memory
									if err := a.postJSON("/api/v1/memories/"+url.PathEscape(m.Doc)+"/links", map[string]any{"kind": "requires", "dst_doc": dst}, &updated); err == nil {
										a.post(func() { a.selectedMemory = &updated; a.memLinkDst = ""; a.memLinkOpen = false })
										a.refreshCurrentPage()
									}
								}()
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
			})
		})
	})
}

// Threads — 1:1 Nowledge Mem session list + rich User/Assistant/Tool conversation reader.
func (a *application) viewThreads(c *ui.Context, p nmemColors) {
	ui.Row(c).Fill().MinWidth(0).MinHeight(0).AlignItems(ui.Stretch).Children(func() {
		// Left Thread Directory (360px)
		ui.Column(c).Width(360).FillHeight().MinHeight(0).Padding(24, 18, 16, 22).Gap(12).
			Background(p.Sidebar.Alpha(0.5)).BorderWidth(0, 0.5, 0, 0).BorderColor(p.Border).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.End).Justify(ui.SpaceBetween).Children(func() {
				serifPageTitle(c, p, "Threads")
				quietPillBtn(c, p, lucide.Download(), "Sync", func() { a.runImport("all") })
			})

			// Search threads input
			components.TextBox(c, &a.threadListSearch, components.TextBoxOptions{LeadingIcon: lucide.Search()}).
				Placeholder("Search sessions...").Radius(999).FillWidth().OnSubmit(func() { a.refreshCurrentPage() })

			// Borderless source pills
			ui.Row(c).FillWidth().Gap(2).Children(func() {
				for _, src := range []struct{ k, lbl string }{{"", "All"}, {"pi", "pi"}, {"codex", "codex"}, {"claude", "claude"}, {"agy", "agy"}} {
					src := src
					pillTab(c, p, src.lbl, a.threadFilter == src.k, func() {
						a.threadFilter = src.k
						a.refreshCurrentPage()
					})
				}
			})

			components.ScrollView(c, components.ScrollViewOptions{}).Grow(1).FillWidth().MinHeight(0).Children(func() {
				ui.Column(c).FillWidth().Gap(6).Children(func() {
					if len(a.threads) == 0 {
						nmemCard(c, p).Children(func() {
							ui.Text(c, "No sessions imported yet. Click Sync to scan pi, codex, claude code, and agy.").FontSize(12.5).TextColor(p.Muted)
						})
						return
					}
					for _, t := range a.threads {
						t := t
						sel := a.selectedThread != nil && a.selectedThread.ThreadID == t.ThreadID
						bg := ui.RGBA(0, 0, 0, 0)
						bc := ui.RGBA(0, 0, 0, 0)
						if sel {
							bg = p.PillSelected
							bc = p.BorderStrong
						}
						wsShort := shortWorkspaceName(t.Workspace)
						ui.Column(c.Key("th-"+t.ThreadID)).FillWidth().Padding(10, 12).Gap(5).Radius(10).
							Background(bg).Border(0.5, bc).Cursor(ui.CursorPointer).OnClick(func() { a.selectThread(t) }).Children(func() {
							ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
								ui.Row(c).Size(22, 22).Radius(6).Background(p.Card).Border(0.5, p.Border).
									AlignItems(ui.Center).Justify(ui.Center).Shrink(0).Children(func() {
									components.Icon(c, connectorIcon(t.SourceKind)).Size(12, 12).TextColor(p.Ink)
								})
								ui.Text(c, t.Title).FontSize(13).FontWeight(500).TextColor(p.Ink).SingleLine().Ellipsis("…").Grow(1)
								ui.Text(c, relativeTimeShort(t.UpdatedAt)).FontSize(11).TextColor(p.Tertiary).Shrink(0)
							})
							ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(6).Padding(0, 0, 0, 30).Children(func() {
								ui.Text(c, wsShort).FontSize(11.5).TextColor(p.Muted).SingleLine().Ellipsis("…").Grow(1)
								ui.Text(c, fmt.Sprintf("%d turns", t.TurnCount)).FontSize(11).TextColor(p.Tertiary).Shrink(0)
							})
						})
					}
				})
			})
		})

		// Right Conversation & Hypergraph Reader
		ui.Column(c).Grow(1).MinWidth(0).FillHeight().MinHeight(0).Background(p.Canvas).Children(func() {
			if a.selectedThread == nil {
				ui.Column(c).Fill().AlignItems(ui.Center).Justify(ui.Center).Gap(8).Children(func() {
					components.Icon(c, smashBrandSVG).Size(28, 28).TextColor(p.Tertiary)
					ui.Text(c, "Select a session to read its conversation and M0 byte anchors.").FontSize(13.5).TextColor(p.Muted)
				})
				return
			}
			t := a.selectedThread
			msgCount, toolCount := 0, 0
			for _, st := range a.threadSteps {
				if st.Role == "tool_call" || st.Role == "tool_return" {
					toolCount++
				} else {
					msgCount++
				}
			}

			// Serene Conversation Header
			ui.Column(c).FillWidth().Padding(24, 34, 14, 34).Gap(10).
				BorderWidth(0, 0, 0.5, 0).BorderColor(p.Border).Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Start).Justify(ui.SpaceBetween).Gap(12).Children(func() {
					ui.Column(c).Gap(6).MinWidth(0).Grow(1).Children(func() {
						ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
							ui.Row(c).Size(22, 22).Radius(6).Background(p.Card).Border(0.5, p.Border).
								AlignItems(ui.Center).Justify(ui.Center).Shrink(0).Children(func() {
								components.Icon(c, connectorIcon(t.SourceKind)).Size(12, 12).TextColor(p.Ink)
							})
							softTag(c, p, "source", t.SourceKind)
							softTag(c, p, "neutral", fmt.Sprintf("%d msgs", msgCount))
							if toolCount > 0 {
								softTag(c, p, "label", fmt.Sprintf("%d tools", toolCount))
							}
							softTag(c, p, "ok", "M0 anchored")
						})
						serifSectionTitle(c, p, t.Title)
						ui.Text(c, t.Workspace).FontSize(12).TextColor(p.Tertiary).Selectable()
					})

					ui.Row(c).Gap(8).Shrink(0).Children(func() {
						quietPillBtn(c, p, lucide.GitGraph(), "Graph", func() {
							a.selectedNodeID = "M0:" + t.SourceID
							a.selectPage(pageGraph)
						})
						primaryPillBtn(c, p, "Distill", func() {
							go func() {
								_ = a.postJSON("/api/v1/llm/distill/"+url.PathEscape(t.ThreadID), map[string]any{}, nil)
								a.post(func() { a.noticeMsg = "Distilled proposals added to Home" })
								a.refreshAll()
							}()
						})
					})
				})

				// Conversation filter bar: in-thread search + Tools toggle + optional Provenance toggle
				ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(10).Children(func() {
					ui.Row(c).Width(250).Children(func() {
						components.TextBox(c, &a.threadMsgSearch, components.TextBoxOptions{LeadingIcon: lucide.Search()}).
							Placeholder("Search in conversation...").Radius(999)
					})
					ui.Row(c).Gap(6).Children(func() {
						provLbl := "Anchors"
						if a.threadShowProv {
							provLbl = "Anchors on"
						}
						quietPillBtn(c, p, lucide.Shield(), provLbl, func() {
							a.threadShowProv = !a.threadShowProv
						})
						toolLbl := "Tools hidden"
						if a.threadShowTools {
							toolLbl = fmt.Sprintf("Tools (%d)", toolCount)
						}
						quietPillBtn(c, p, lucide.Terminal(), toolLbl, func() {
							a.threadShowTools = !a.threadShowTools
						})
					})
				})
			})

			// Scrollable Conversation Transcript (1:1 Nowledge Mem chat bubbles + Markdown Assistant + clean tool pills)
			qMsg := strings.ToLower(strings.TrimSpace(a.threadMsgSearch))
			components.ScrollView(c, components.ScrollViewOptions{}).Grow(1).FillWidth().MinHeight(0).Children(func() {
				ui.Column(c).FillWidth().MaxWidth(800).Padding(22, 34, 36, 34).Gap(16).Children(func() {
					if len(a.threadSteps) == 0 {
						ui.Text(c, "Loading conversation turns...").FontSize(13).TextColor(p.Muted)
						return
					}
					for _, st := range a.threadSteps {
						st := st
						isTool := st.Role == "tool_call" || st.Role == "tool_return"
						if isTool && !a.threadShowTools {
							continue
						}
						if qMsg != "" && !strings.Contains(strings.ToLower(st.Body+" "+st.ToolName+" "+st.Role), qMsg) {
							continue
						}
						anchorMeta := ""
						if a.threadShowProv && st.ByteEnd > st.ByteStart {
							anchorMeta = fmt.Sprintf("#%d · %d..%dB", st.Step, st.ByteStart, st.ByteEnd)
							if st.Digest != "" {
								anchorMeta += " · " + st.Digest
							}
						}

						switch st.Role {
						case "user":
							// User message: right-aligned soft Nowledge Mem chat bubble (20px radius, max 78% width)
							ui.Row(c.Key("step-"+st.ID)).FillWidth().Justify(ui.End).Children(func() {
								ui.Column(c).MaxWidth(600).Padding(12, 18).Gap(6).Radius(18).
									Background(p.UserBubble).Border(0.5, p.Border).Children(func() {
									ui.Text(c, st.Body).FontSize(13.5).TextColor(p.Ink).Selectable()
									if anchorMeta != "" {
										ui.Text(c, anchorMeta).Font("SF Mono").FontSize(11).TextColor(p.Tertiary)
									}
								})
							})

						case "tool_call", "tool_return":
							// Human-formatted collapsible tool strip (no ugly raw JSON in collapsed preview!)
							expanded := a.expandedTools[st.ID]
							roleLabel := "Tool Output"
							dotColor := p.LayerM0
							summary := firstSingleLine(st.Body, 86)
							if st.Role == "tool_call" {
								dotColor = p.LayerE
								roleLabel = st.ToolName
								if roleLabel == "" {
									roleLabel = "Tool"
								}
								summary = formatToolSummary(st.ToolName, st.Body)
							}
							chev := lucide.ChevronRight()
							if expanded {
								chev = lucide.ChevronDown()
							}
							ui.Column(c.Key("step-"+st.ID)).FillWidth().Padding(8, 12).Gap(6).Radius(10).
								Background(p.ToolSurface).Border(0.5, p.Border).Children(func() {
								ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).
									Cursor(ui.CursorPointer).OnClick(func() {
									a.expandedTools[st.ID] = !a.expandedTools[st.ID]
								}).Children(func() {
									ui.Row(c).AlignItems(ui.Center).Gap(7).MinWidth(0).Grow(1).Children(func() {
										components.Icon(c, chev).Size(13, 13).TextColor(p.Tertiary)
										ui.Box(c).Size(6, 6).Radius(999).Background(dotColor).Shrink(0)
										ui.Text(c, roleLabel).Font("SF Mono").FontSize(12).FontWeight(600).TextColor(p.Ink).Shrink(0)
										if !expanded {
											ui.Text(c, summary).Font("SF Mono").FontSize(11.5).TextColor(p.Muted).SingleLine().Ellipsis("…").Grow(1)
										}
									})
									if anchorMeta != "" {
										ui.Text(c, anchorMeta).Font("SF Mono").FontSize(11).TextColor(p.Tertiary).Shrink(0)
									}
								})
								if expanded {
									ui.Text(c, st.Body).Font("SF Mono").FontSize(12).TextColor(p.Muted).Selectable().
										Padding(8, 2, 2, 20).BorderWidth(0.5, 0, 0, 0).BorderColor(p.Border)
								}
							})

						default:
							// Assistant message: serene Nowledge Mem editorial Markdown prose
							ui.Column(c.Key("step-"+st.ID)).FillWidth().Padding(4, 2, 10, 2).Gap(8).Children(func() {
								ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
									ui.Row(c).AlignItems(ui.Center).Gap(7).Children(func() {
										components.Icon(c, connectorIcon(t.SourceKind)).Size(13, 13).TextColor(p.Muted)
										ui.Text(c, "Assistant").FontSize(12).FontWeight(500).TextColor(p.Muted)
									})
									if anchorMeta != "" {
										ui.Text(c, anchorMeta).Font("SF Mono").FontSize(11).TextColor(p.Tertiary)
									}
								})
								renderMarkdown(c, p, st.Body)
							})
						}
					}
				})
			})
		})
	})
}

func shortWorkspaceName(ws string) string {
	ws = strings.TrimSpace(ws)
	if ws == "" {
		return "local"
	}
	base := filepath.Base(ws)
	if base == "." || base == "/" || base == "" {
		return ws
	}
	return base
}

func relativeTimeShort(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return t.Format("Jan 2")
	}
}

func firstSingleLine(s string, maxRunes int) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
	rs := []rune(s)
	if len(rs) <= maxRunes {
		return s
	}
	return string(rs[:maxRunes-1]) + "…"
}

// Write Guard — calm editorial SMASH pledge-guard & W↑ posture + labelled verifier.
func (a *application) viewGuard(c *ui.Context, p nmemColors) {
	components.ScrollView(c, components.ScrollViewOptions{}).Fill().Children(func() {
		ui.Column(c).FillWidth().MaxWidth(800).Padding(36, 44).Gap(22).Children(func() {
			ui.Column(c).Gap(6).Children(func() {
				serifPageTitle(c, p, "Write Guard")
				ui.Text(c, "Deterministic tool-boundary verifier (pledge-guard) blocking mutating calls backed by drifted closures W*.").FontSize(13.5).TextColor(p.Muted)
			})

			// Live SMASH Guard Posture Strip
			withheldCount := a.status.Stats.MemoriesD - a.status.Stats.ClosureVisibleD
			if withheldCount < 0 {
				withheldCount = 0
			}
			ui.Row(c).FillWidth().Radius(14).Background(p.Card).Border(0.5, p.Border).Children(func() {
				ui.Column(c).Grow(1).Padding(14, 18).Gap(4).Children(func() {
					ui.Text(c, "Active Layer-D Records").FontSize(12).TextColor(p.Muted)
					ui.Text(c, fmt.Sprintf("%d verified", a.status.Stats.ClosureVisibleD)).FontSize(15).FontWeight(600).TextColor(p.Ink)
				})
				ui.Column(c).Grow(1).Padding(14, 18).Gap(4).BorderWidth(0, 0, 0, 0.5).BorderColor(p.Border).Children(func() {
					ui.Text(c, "Withheld in W*").FontSize(12).TextColor(p.Muted)
					col := p.Ok
					if withheldCount > 0 {
						col = p.Warn
					}
					ui.Text(c, fmt.Sprintf("%d isolated", withheldCount)).FontSize(15).FontWeight(600).TextColor(col)
				})
				ui.Column(c).Grow(1).Padding(14, 18).Gap(4).BorderWidth(0, 0, 0, 0.5).BorderColor(p.Border).Children(func() {
					ui.Text(c, "Guard Scope").FontSize(12).TextColor(p.Muted)
					ui.Text(c, "Task (W* fail-closed)").FontSize(15).FontWeight(600).TextColor(p.Ink)
				})
			})

			// Labelled Tool-Call Evaluator Card
			nmemCard(c, p).Padding(22, 24).Gap(14).Children(func() {
				ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
					ui.Text(c, "Simulate Mutating Tool Call").FontSize(14).FontWeight(600).TextColor(p.Ink)
					ui.Row(c).Gap(6).Children(func() {
						quietPillBtn(c, p, nil, "restore_snapshot db1", func() {
							a.guardToolInput = "restore_snapshot"
							a.guardArgInput = "cluster=db1"
							a.guardIdentInput = "cluster"
							a.runGuardCheckAction()
						})
						quietPillBtn(c, p, nil, "deploy_service prod", func() {
							a.guardToolInput = "deploy_service"
							a.guardArgInput = "env=prod"
							a.guardIdentInput = "env"
							a.runGuardCheckAction()
						})
					})
				})
				ui.Row(c).FillWidth().Gap(12).Children(func() {
					ui.Column(c).Grow(1).Gap(5).Children(func() {
						ui.Text(c, "Tool name").FontSize(12).FontWeight(500).TextColor(p.Muted)
						components.TextBox(c, &a.guardToolInput, components.TextBoxOptions{}).Placeholder("restore_snapshot").FillWidth()
					})
					ui.Column(c).Grow(1).Gap(5).Children(func() {
						ui.Text(c, "Arguments (k=v)").FontSize(12).FontWeight(500).TextColor(p.Muted)
						components.TextBox(c, &a.guardArgInput, components.TextBoxOptions{}).Placeholder("cluster=db1").FillWidth()
					})
					ui.Column(c).Width(160).Gap(5).Children(func() {
						ui.Text(c, "Identity keys").FontSize(12).FontWeight(500).TextColor(p.Muted)
						components.TextBox(c, &a.guardIdentInput, components.TextBoxOptions{}).Placeholder("cluster").FillWidth()
					})
				})
				ui.Row(c).FillWidth().Justify(ui.End).Padding(4, 0, 0, 0).Children(func() {
					primaryPillBtn(c, p, "Evaluate Write Guard", a.runGuardCheckAction)
				})
			})

			if a.guardResult != nil {
				res := a.guardResult
				nmemCard(c, p).Padding(20, 22).Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(10).Children(func() {
						if res.Allowed {
							softTag(c, p, "ok", "ALLOWED")
						} else {
							softTag(c, p, "danger", "BLOCKED")
						}
						ui.Text(c, fmt.Sprintf("Evaluated %d active Layer-D records · %d withheld · %d blocks",
							res.Checked, len(res.Withheld), len(res.Blocks))).FontSize(13.5).TextColor(p.Ink)
					})
					for _, blk := range res.Blocks {
						ui.Text(c, fmt.Sprintf("Call #%d blocked by triggers: %s", blk.Call, strings.Join(blk.Triggers, ", "))).
							Font("SF Mono").FontSize(12).TextColor(p.Danger).Selectable()
					}
					for _, wid := range res.Withheld {
						ui.Text(c, "Withheld in W*: "+wid).Font("SF Mono").FontSize(12).TextColor(p.Warn)
					}
				})
			}
		})
	})
}

// API & MCP Inspector — calm monochrome grouped route list + Try-It + Live Audit.
func (a *application) viewAPIInspector(c *ui.Context, p nmemColors) {
	ui.Row(c).Fill().MinWidth(0).MinHeight(0).AlignItems(ui.Stretch).Children(func() {
		// Left grouped OpenAPI 3.1 route directory (matching AI Models & Connectors card craft)
		ui.Column(c).Width(410).FillHeight().MinHeight(0).Padding(24, 20, 16, 24).Gap(12).
			Background(p.Sidebar.Alpha(0.5)).BorderWidth(0, 0.5, 0, 0).BorderColor(p.Border).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.End).Justify(ui.SpaceBetween).Children(func() {
				serifPageTitle(c, p, "API & MCP")
				quietPillBtn(c, p, lucide.ExternalLink(), "View Docs", func() { openURL(a.apiURL + "/docs") })
			})

			components.TextBox(c, &a.apiSearch, components.TextBoxOptions{LeadingIcon: lucide.Search()}).
				Placeholder(fmt.Sprintf("Search %d endpoints...", len(a.endpoints))).Radius(999).FillWidth()

			ui.Row(c).FillWidth().Gap(2).Children(func() {
				for _, tag := range []struct{ k, lbl string }{{"", "All"}, {"memories", "Memories"}, {"threads", "Threads"}, {"three-layer-graph", "Graph"}, {"llm", "LLM"}} {
					tag := tag
					pillTab(c, p, tag.lbl, a.apiTagFilter == tag.k, func() { a.apiTagFilter = tag.k })
				}
			})

			qAPI := strings.ToLower(strings.TrimSpace(a.apiSearch))
			var filtered []api.EndpointDoc
			for _, ep := range a.endpoints {
				if a.apiTagFilter != "" && ep.Tag != a.apiTagFilter {
					continue
				}
				if qAPI != "" && !strings.Contains(strings.ToLower(ep.Method+" "+ep.Path+" "+ep.Summary), qAPI) {
					continue
				}
				filtered = append(filtered, ep)
			}

			components.ScrollView(c, components.ScrollViewOptions{}).Grow(1).FillWidth().MinHeight(0).Children(func() {
				ui.Column(c).FillWidth().Radius(14).Background(p.Card).Border(0.5, p.Border).Children(func() {
					for idx, ep := range filtered {
						ep := ep
						active := a.apiMethod == ep.Method && a.apiPathInput == ep.Path
						rowBG := ui.RGBA(0, 0, 0, 0)
						if active {
							rowBG = p.PillSelected
						}
						topB := float32(0)
						if idx > 0 {
							topB = 0.5
						}
						ui.Column(c.Key(ep.Method+"-"+ep.Path)).FillWidth().Padding(10, 14).Gap(3).
							Background(rowBG).BorderWidth(topB, 0, 0, 0).BorderColor(p.Border).
							Cursor(ui.CursorPointer).OnClick(func() {
							a.apiMethod = ep.Method
							a.apiPathInput = ep.Path
						}).Children(func() {
							ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
								softTag(c, p, methodTagKind(ep.Method), ep.Method)
								ui.Text(c, ep.Path).Font("SF Mono").FontSize(12).FontWeight(500).TextColor(p.Ink).SingleLine().Ellipsis("…")
							})
							ui.Text(c, ep.Summary).FontSize(11.5).TextColor(p.Muted).SingleLine().Ellipsis("…")
						})
					}
				})
			})
		})

		// Right Interactive Runner + Live Audit Log
		components.ScrollView(c, components.ScrollViewOptions{}).Grow(1).FillHeight().MinWidth(0).Children(func() {
			ui.Column(c).FillWidth().Padding(28, 32).Gap(16).Children(func() {
				nmemCard(c, p).Padding(18, 20).Gap(12).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
						for _, m := range []string{"GET", "POST", "PUT", "DELETE"} {
							m := m
							pillTab(c, p, m, a.apiMethod == m, func() { a.apiMethod = m })
						}
						components.TextBox(c, &a.apiPathInput, components.TextBoxOptions{}).Placeholder("/status").Grow(1)
						primaryPillBtn(c, p, "Send", a.sendAPIInspectorRequest)
					})
					components.TextBox(c, &a.apiBodyInput, components.TextBoxOptions{}).Placeholder("Optional JSON body for POST/PUT").FillWidth()
				})

				if a.apiResponse != "" {
					ui.Column(c).FillWidth().Padding(14, 16).Gap(6).Radius(12).
						Background(p.ToolSurface).Border(0.5, p.Border).Children(func() {
						ui.Text(c, "Response").FontSize(12).FontWeight(500).TextColor(p.Muted)
						ui.Text(c, a.apiResponse).Font("SF Mono").FontSize(12).TextColor(p.Ink).Selectable()
					})
				}

				ui.Column(c).FillWidth().Radius(14).Background(p.Card).Border(0.5, p.Border).Children(func() {
					ui.Row(c).FillWidth().Padding(14, 18).Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
						ui.Text(c, fmt.Sprintf("Live HTTP & MCP Request Audit (%d)", len(a.auditLogs))).FontSize(13.5).FontWeight(600).TextColor(p.Ink)
						quietPillBtn(c, p, lucide.RefreshCw(), "Refresh", a.refreshCurrentPage)
					})
					for i, entry := range a.auditLogs {
						if i >= 12 {
							break
						}
						stKind := "ok"
						if entry.StatusCode >= 400 {
							stKind = "danger"
						}
						ui.Row(c.Key(fmt.Sprintf("aud-%d", entry.ID))).FillWidth().Padding(9, 18).
							BorderWidth(0.5, 0, 0, 0).BorderColor(p.Border).
							AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
							ui.Row(c).AlignItems(ui.Center).Gap(8).MinWidth(0).Grow(1).Children(func() {
								softTag(c, p, "neutral", strings.ToUpper(entry.Transport))
								softTag(c, p, methodTagKind(entry.Method), entry.Method)
								ui.Text(c, entry.Path).Font("SF Mono").FontSize(12).TextColor(p.Ink).SingleLine().Ellipsis("…").Grow(1)
							})
							ui.Row(c).AlignItems(ui.Center).Gap(8).Shrink(0).Children(func() {
								softTag(c, p, stKind, fmt.Sprintf("%d", entry.StatusCode))
								ui.Text(c, fmt.Sprintf("%.1f ms", entry.DurationMs)).Font("SF Mono").FontSize(11.5).TextColor(p.Tertiary)
							})
						})
					}
				})
			})
		})
	})
}

// Settings — LITERAL 1:1 MIRROR OF /tmp/nmem-live.png (2-column Settings rail + Connectors / AI Models / Graph Extensions / Data / API & Docs).
func (a *application) viewSettings(c *ui.Context, p nmemColors) {
	type subItem struct {
		tab   string
		label string
		icon  func() *ui.SVG
	}
	subNav := []subItem{
		{settingsGeneral, "General", lucide.SlidersHorizontal},
		{settingsConnectors, "Connectors", lucide.Plug},
		{settingsAIModels, "AI Models", lucide.Cpu},
		{settingsSync, "Sync", lucide.RefreshCw},
		{settingsExtensions, "Graph Extensions", lucide.Layers},
		{settingsData, "Data", lucide.Database},
		{settingsAPIDocs, "API & Docs", lucide.Terminal},
	}

	ui.Row(c).Fill().MinWidth(0).MinHeight(0).AlignItems(ui.Stretch).Children(func() {
		// Secondary Settings Sidebar (216px, exact match to Nowledge Mem)
		ui.Column(c).Width(216).FillHeight().Padding(20, 12).Gap(3).
			Background(p.SubSidebar).BorderWidth(0, 0.5, 0, 0).BorderColor(p.Border).Children(func() {
			ui.Text(c, "Settings").FontSize(12.5).FontWeight(500).TextColor(p.Muted).Padding(4, 10, 10, 10)
			for _, it := range subNav {
				it := it
				active := a.settingsTab == it.tab
				bg := ui.RGBA(0, 0, 0, 0)
				if active {
					bg = p.PillSelected
				}
				ui.Row(c.Key("set-"+it.tab)).FillWidth().Padding(8, 10).Radius(8).Background(bg).
					AlignItems(ui.Center).Gap(10).Cursor(ui.CursorPointer).OnClick(func() { a.settingsTab = it.tab }).Children(func() {
					components.Icon(c, it.icon()).Size(15, 15).TextColor(p.Muted)
					ui.Text(c, it.label).FontSize(13.5).FontWeight(weightIf(active, 500, 400)).TextColor(p.Ink)
				})
			}
		})

		// Right spacious Settings content column
		components.ScrollView(c, components.ScrollViewOptions{}).Grow(1).FillHeight().MinWidth(0).Children(func() {
			ui.Column(c).FillWidth().MaxWidth(780).Padding(36, 48).Gap(22).Children(func() {
				switch a.settingsTab {
				case settingsConnectors:
					a.renderSettingsConnectors(c, p)
				case settingsAIModels:
					a.renderSettingsAIModels(c, p)
				case settingsSync:
					a.renderSettingsSync(c, p)
				case settingsExtensions:
					a.renderSettingsExtensions(c, p)
				case settingsData:
					a.renderSettingsData(c, p)
				default:
					a.renderSettingsGeneral(c, p)
				}
			})
		})
	})
}

func (a *application) renderSettingsConnectors(c *ui.Context, p nmemColors) {
	ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
		ui.Column(c).Gap(6).Children(func() {
			serifPageTitle(c, p, "Connectors")
			ui.Text(c, "Connect AI tools, MCP clients, and local agent session importers.").FontSize(13.5).TextColor(p.Muted)
		})
		ui.Row(c).AlignItems(ui.Center).Gap(5).Cursor(ui.CursorPointer).OnClick(func() { openURL(a.apiURL + "/docs") }).Children(func() {
			ui.Text(c, "View Docs").FontSize(13).TextColor(p.Muted)
			components.Icon(c, lucide.ExternalLink()).Size(13, 13).TextColor(p.Muted)
		})
	})

	// Exact borderless pill tabs ("AI Tools | MCP | API Explorer")
	ui.Row(c).Gap(6).Children(func() {
		for _, tab := range []string{"AI Tools", "MCP", "API Explorer"} {
			tab := tab
			pillTab(c, p, tab, a.connectorTab == tab, func() { a.connectorTab = tab })
		}
	})

	if a.connectorTab == "MCP" {
		nmemCard(c, p).Padding(20, 22).Children(func() {
			ui.Text(c, "MCP Server Configuration").FontSize(14).FontWeight(600).TextColor(p.Ink)
			ui.Text(c, "Stdio command: smashmem mcp").FontSize(13).TextColor(p.Ink).Selectable()
			ui.Text(c, "Streamable HTTP endpoint: "+a.apiURL+"/mcp").FontSize(13).TextColor(p.Ink).Selectable()
			ui.Text(c, "18 tools exposed: memory_search, memory_add, graph_three_layer, graph_closure, graph_analyze, guard_check, thread_list, import_sessions.").FontSize(12.5).TextColor(p.Muted)
		})
		return
	}
	if a.connectorTab == "API Explorer" {
		nmemCard(c, p).Padding(20, 22).Children(func() {
			ui.Text(c, "Local REST & OpenAPI 3.1").FontSize(14).FontWeight(600).TextColor(p.Ink)
			ui.Text(c, "Interactive Explorer: "+a.apiURL+"/docs").FontSize(13).TextColor(p.Ink).Selectable()
			ui.Text(c, "OpenAPI 3.1 Schema: "+a.apiURL+"/openapi.json").FontSize(13).TextColor(p.Ink).Selectable()
			ui.Row(c).Gap(8).Padding(6, 0, 0, 0).Children(func() {
				primaryPillBtn(c, p, "Open /docs in Browser", func() { openURL(a.apiURL + "/docs") })
				quietPillBtn(c, p, lucide.Terminal(), "Open API Inspector", func() { a.selectPage(pageAPI) })
			})
		})
		return
	}

	// Pill Search Input (exact match to "Search tools" in /tmp/nmem-live.png)
	ui.Row(c).Width(240).Children(func() {
		components.TextBox(c, &a.connectorQuery, components.TextBoxOptions{LeadingIcon: lucide.Search()}).
			Placeholder("Search tools").Radius(999)
	})

	ui.Text(c, "Connect on this device").FontSize(14).FontWeight(600).TextColor(p.Ink)

	// Grouped rounded card of all 4 local coding agent connectors (Pi, Codex, Claude Code, Google Antigravity)
	type connRow struct {
		key    string
		name   string
		badge  string
		path   string
		count  int
	}
	rows := []connRow{
		{"pi", "Pi Coding Agent", "JSONL", a.cfgView.Sources.PiDir, a.status.Stats.ThreadsBySource["pi"]},
		{"codex", "OpenAI Codex", "JSONL + zstd", a.cfgView.Sources.CodexDir, a.status.Stats.ThreadsBySource["codex"]},
		{"claude", "Claude Code", "JSONL", a.cfgView.Sources.ClaudeDir, a.status.Stats.ThreadsBySource["claude"]},
		{"agy", "Google Antigravity (agy)", "SQLite", a.cfgView.Sources.AgyDir, a.status.Stats.ThreadsBySource["agy"]},
	}
	q := strings.ToLower(strings.TrimSpace(a.connectorQuery))

	ui.Column(c).FillWidth().Radius(14).Background(p.Card).Border(0.5, p.Border).Children(func() {
		for idx, r := range rows {
			r := r
			if q != "" && !strings.Contains(strings.ToLower(r.name+" "+r.key), q) {
				continue
			}
			topBorder := float32(0)
			if idx > 0 {
				topBorder = 0.5
			}
			ui.Column(c.Key("conn-"+r.key)).FillWidth().Padding(16, 18).Gap(10).
				BorderWidth(topBorder, 0, 0, 0).BorderColor(p.Border).Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(10).Children(func() {
						ui.Row(c).Size(26, 26).Radius(7).Background(p.PillSelected).Border(0.5, p.Border).
							AlignItems(ui.Center).Justify(ui.Center).Shrink(0).Children(func() {
							components.Icon(c, connectorIcon(r.key)).Size(15, 15).TextColor(p.Ink)
						})
						ui.Text(c, r.name).FontSize(14).FontWeight(500).TextColor(p.Ink)
						softTag(c, p, "neutral", r.badge)
						softTag(c, p, "ok", fmt.Sprintf("%d synced", r.count))
					})
					ui.Text(c, r.path).FontSize(11.5).TextColor(p.Tertiary).SingleLine().Ellipsis("…")
				})
				ui.Row(c).Gap(8).Children(func() {
					quietPillBtn(c, p, lucide.Download(), "Sync sessions", func() { a.runImport(r.key) })
					quietPillBtn(c, p, lucide.MessageSquare(), "Browse sessions", func() {
						a.threadFilter = r.key
						a.selectPage(pageThreads)
					})
				})
			})
		}
	})
}

func (a *application) renderSettingsAIModels(c *ui.Context, p nmemColors) {
	ui.Row(c).FillWidth().AlignItems(ui.End).Justify(ui.SpaceBetween).Gap(12).Children(func() {
		ui.Column(c).Gap(6).Children(func() {
			serifPageTitle(c, p, "AI Models")
			ui.Text(c, "Choose the model for Working Memory briefings, session distillation, and link suggestions.").FontSize(13.5).TextColor(p.Muted)
		})
		if a.llmTestMsg != "" {
			softTag(c, p, "ok", a.llmTestMsg)
		}
	})

	// Clean provider mode pill tabs (matching Connectors' AI Tools | MCP | API Explorer)
	ui.Row(c).Gap(6).Children(func() {
		for _, tab := range []string{"Magpie", "OpenAI-Compatible", "Offline"} {
			tab := tab
			pillTab(c, p, tab, a.aiModelTab == tab, func() { a.aiModelTab = tab })
		}
	})

	switch a.aiModelTab {
	case "Offline":
		nmemCard(c, p).Padding(22, 24).Gap(12).Children(func() {
			ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
				ui.Column(c).Gap(4).MinWidth(0).Grow(1).Children(func() {
					ui.Text(c, "Deterministic Offline Mode").FontSize(14).FontWeight(600).TextColor(p.Ink)
					ui.Text(c, "Zero external network calls and zero token cost. SearchFTS, Cl_T closures, Backtrace, W↑ gate, and write guard all run deterministically.").FontSize(12.5).TextColor(p.Muted)
				})
				if !a.llmEnabled {
					softTag(c, p, "ok", "Active")
				}
			})
			ui.Row(c).Justify(ui.End).Children(func() {
				primaryPillBtn(c, p, "Use Offline Mode", func() {
					go func() {
						in := config.LLMConfig{
							Enabled:  false,
							Provider: "magpie",
							BaseURL:  a.llmBaseInput,
							Model:    a.llmModelInput,
							APIKey:   a.llmKeyInput,
						}
						if err := a.putJSON("/api/v1/config/llm", in, nil); err == nil {
							a.post(func() { a.llmEnabled = false; a.noticeMsg = "Switched to Offline Deterministic mode" })
							a.refreshAll()
						}
					}()
				})
			})
		})
		return

	case "OpenAI-Compatible":
		nmemCard(c, p).Padding(22, 24).Gap(14).Children(func() {
			ui.Column(c).FillWidth().Gap(5).Children(func() {
				ui.Text(c, "Base URL").FontSize(12).FontWeight(500).TextColor(p.Muted)
				components.TextBox(c, &a.llmBaseInput, components.TextBoxOptions{}).Placeholder("https://openrouter.ai/api/v1 or http://127.0.0.1:11434/v1").FillWidth()
			})
			ui.Column(c).FillWidth().Gap(5).Children(func() {
				ui.Text(c, "Model ID").FontSize(12).FontWeight(500).TextColor(p.Muted)
				components.TextBox(c, &a.llmModelInput, components.TextBoxOptions{}).Placeholder("openai/gpt-4o-mini or qwen2.5:14b").FillWidth()
			})
			ui.Column(c).FillWidth().Gap(5).Children(func() {
				ui.Text(c, "API Key").FontSize(12).FontWeight(500).TextColor(p.Muted)
				components.TextBox(c, &a.llmKeyInput, components.TextBoxOptions{}).Placeholder("sk-... (optional for localhost)").FillWidth()
			})
			ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Padding(4, 0, 0, 0).Children(func() {
				quietPillBtn(c, p, lucide.RefreshCw(), "Test Connection", a.testLLMConnection)
				primaryPillBtn(c, p, "Save Provider", func() {
					in := config.LLMConfig{
						Enabled:  true,
						Provider: "openai",
						BaseURL:  strings.TrimSpace(a.llmBaseInput),
						Model:    strings.TrimSpace(a.llmModelInput),
						APIKey:   strings.TrimSpace(a.llmKeyInput),
					}
					go func() {
						if err := a.putJSON("/api/v1/config/llm", in, nil); err == nil {
							a.post(func() { a.llmEnabled = true; a.llmProvider = "openai"; a.noticeMsg = "Saved to ~/.smashmem/config.json" })
							a.refreshAll()
						}
					}()
				})
			})
		})
		return
	}

	// Default Tab: First-Class Magpie Local Gateway & Searchable Model Picker
	activeMagpie := a.llmEnabled && (a.llmProvider == "magpie" || strings.Contains(a.llmBaseInput, ":3425"))
	curModelID := strings.TrimSpace(a.llmModelInput)
	if curModelID == "" {
		curModelID = a.magpieStatus.DefaultModel
	}
	curDisplay, curCtx := curModelID, 0
	for _, mm := range a.magpieStatus.Models {
		if mm.ID == curModelID {
			curDisplay = mm.DisplayName
			curCtx = mm.ContextLength
			break
		}
	}

	// 1. Active Gateway Summary Card (exact Nowledge Mem 2-row grouped card)
	ui.Column(c).FillWidth().Radius(14).Background(p.Card).Border(0.5, p.Border).Children(func() {
		ui.Row(c).FillWidth().Padding(16, 18).AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(10).Children(func() {
			ui.Row(c).AlignItems(ui.Center).Gap(12).MinWidth(0).Grow(1).Children(func() {
				ui.Row(c).Size(32, 32).Radius(8).Background(p.PillSelected).Border(0.5, p.Border).
					AlignItems(ui.Center).Justify(ui.Center).Shrink(0).Children(func() {
					components.Icon(c, iconMagpie).Size(17, 17).TextColor(p.Ink)
				})
				ui.Column(c).Gap(3).MinWidth(0).Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
						ui.Text(c, "Magpie Gateway").FontSize(14).FontWeight(500).TextColor(p.Ink)
						if a.magpieStatus.Reachable {
							softTag(c, p, "ok", fmt.Sprintf("v%s · %d models", a.magpieStatus.Version, a.magpieStatus.ModelCount))
						} else {
							softTag(c, p, "warn", "Offline")
						}
						if activeMagpie {
							softTag(c, p, "type", "Active")
						}
					})
					ui.Text(c, a.magpieStatus.BaseURL+" · No API key required").FontSize(12).TextColor(p.Muted)
				})
			})
			ui.Row(c).Gap(8).Shrink(0).Children(func() {
				quietPillBtn(c, p, lucide.RefreshCw(), "Test", a.testLLMConnection)
				if !activeMagpie {
					primaryPillBtn(c, p, "Enable Magpie", func() { a.selectMagpieModel(curModelID) })
				}
			})
		})

		// Bottom row: Active model details
		ui.Row(c).FillWidth().Padding(12, 18).BorderWidth(0.5, 0, 0, 0).BorderColor(p.Border).
			AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(10).Children(func() {
			ui.Row(c).AlignItems(ui.Center).Gap(8).MinWidth(0).Grow(1).Children(func() {
				ui.Text(c, "Default model").FontSize(12.5).TextColor(p.Muted).Shrink(0)
				ui.Text(c, curDisplay).FontSize(13).FontWeight(600).TextColor(p.Ink).SingleLine().Ellipsis("…")
				ui.Text(c, curModelID).FontSize(12).TextColor(p.Tertiary).SingleLine().Ellipsis("…")
			})
			if curCtx > 0 {
				softTag(c, p, "neutral", formatContextTokens(curCtx))
			}
		})
	})

	// 2. Searchable Grouped Model Picker (clean list rows with 0.5px dividers & checkmarks)
	ui.Column(c).FillWidth().Gap(10).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(10).Children(func() {
			ui.Row(c).AlignItems(ui.Center).Gap(4).Children(func() {
				for _, grp := range []string{"Recommended", "Auto", "Claude", "GPT", "Gemini", "Kimi", "All"} {
					grp := grp
					pillTab(c, p, grp, a.modelGroup == grp, func() { a.modelGroup = grp })
				}
			})
			ui.Row(c).Width(210).Children(func() {
				components.TextBox(c, &a.modelSearch, components.TextBoxOptions{LeadingIcon: lucide.Search()}).
					Placeholder(fmt.Sprintf("Search %d models", a.magpieStatus.ModelCount)).Radius(999)
			})
		})

		filtered := a.filterMagpieModels()
		ui.Column(c).FillWidth().Radius(14).Background(p.Card).Border(0.5, p.Border).Children(func() {
			if len(filtered) == 0 {
				ui.Text(c, "No matching models in Magpie catalog.").FontSize(13).TextColor(p.Muted).Padding(16, 18)
				return
			}
			components.ScrollView(c, components.ScrollViewOptions{}).MaxHeight(310).FillWidth().Children(func() {
				ui.Column(c).FillWidth().Children(func() {
					limit := min(len(filtered), 40)
					for idx := 0; idx < limit; idx++ {
						mm := filtered[idx]
						selected := mm.ID == curModelID
						topB := float32(0)
						if idx > 0 {
							topB = 0.5
						}
						rowBG := ui.RGBA(0, 0, 0, 0)
						if selected {
							rowBG = p.PillSelected
						}
						ui.Row(c.Key("mp-m-"+mm.ID)).FillWidth().Padding(11, 16).Background(rowBG).
							BorderWidth(topB, 0, 0, 0).BorderColor(p.Border).
							AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(12).
							Cursor(ui.CursorPointer).OnClick(func() { a.selectMagpieModel(mm.ID) }).Children(func() {
							ui.Column(c).Gap(2).MinWidth(0).Grow(1).Children(func() {
								ui.Text(c, mm.DisplayName).FontSize(13.5).FontWeight(weightIf(selected, 600, 400)).TextColor(p.Ink).SingleLine().Ellipsis("…")
								ui.Text(c, mm.ID).FontSize(11.5).TextColor(p.Tertiary).SingleLine().Ellipsis("…")
							})
							ui.Row(c).AlignItems(ui.Center).Gap(8).Shrink(0).Children(func() {
								if mm.ContextLength > 0 {
									softTag(c, p, "neutral", formatContextTokens(mm.ContextLength))
								}
								if mm.OwnedBy != "" {
									softTag(c, p, "source", mm.OwnedBy)
								}
								if selected {
									components.Icon(c, lucide.Check()).Size(15, 15).TextColor(p.Ok)
								}
							})
						})
					}
				})
			})
		})
	})
}

func (a *application) selectMagpieModel(modelID string) {
	if modelID == "" {
		return
	}
	a.llmModelInput = modelID
	go func() {
		if err := a.postJSON("/api/v1/llm/magpie/connect", map[string]any{"model": modelID}, nil); err == nil {
			a.post(func() {
				a.llmEnabled = true
				a.llmProvider = "magpie"
				a.llmBaseInput = a.magpieStatus.BaseURL
				a.noticeMsg = "Model saved to ~/.smashmem/config.json: " + modelID
			})
			a.refreshAll()
		}
	}()
}

func (a *application) testLLMConnection() {
	go func() {
		var res struct {
			OK        bool    `json:"ok"`
			LatencyMs float64 `json:"latency_ms"`
			Error     string  `json:"error"`
		}
		if err := a.postJSON("/api/v1/llm/test", map[string]any{}, &res); err == nil {
			a.post(func() {
				if res.OK {
					a.llmTestMsg = fmt.Sprintf("Connected · %.0f ms", res.LatencyMs)
				} else {
					a.llmTestMsg = "Failed: " + res.Error
				}
			})
		}
	}()
}

func (a *application) filterMagpieModels() []llm.MagpieModel {
	q := strings.ToLower(strings.TrimSpace(a.modelSearch))
	source := a.magpieStatus.Models
	if a.modelGroup == "Recommended" && q == "" && len(a.magpieStatus.FeaturedModels) > 0 {
		return a.magpieStatus.FeaturedModels
	}
	if len(source) == 0 {
		source = a.magpieStatus.FeaturedModels
	}
	var out []llm.MagpieModel
	for _, mm := range source {
		lowID := strings.ToLower(mm.ID)
		lowName := strings.ToLower(mm.DisplayName)
		if q != "" && !strings.Contains(lowID+" "+lowName+" "+strings.ToLower(mm.OwnedBy), q) {
			continue
		}
		switch a.modelGroup {
		case "Auto":
			if !strings.HasPrefix(lowID, "auto/") {
				continue
			}
		case "Claude":
			if !strings.Contains(lowID, "claude") {
				continue
			}
		case "GPT":
			if !strings.Contains(lowID, "gpt") {
				continue
			}
		case "Gemini":
			if !strings.Contains(lowID, "gemini") {
				continue
			}
		case "Kimi":
			if !strings.Contains(lowID, "kimi") {
				continue
			}
		}
		out = append(out, mm)
	}
	return out
}

func formatContextTokens(n int) string {
	if n >= 1000000 {
		return fmt.Sprintf("%.1fM ctx", float64(n)/1000000.0)
	}
	if n >= 1000 {
		return fmt.Sprintf("%dK ctx", n/1000)
	}
	return fmt.Sprintf("%d", n)
}

func (a *application) renderSettingsSync(c *ui.Context, p nmemColors) {
	ui.Row(c).FillWidth().AlignItems(ui.End).Justify(ui.SpaceBetween).Gap(12).Children(func() {
		ui.Column(c).Gap(6).Children(func() {
			serifPageTitle(c, p, "Sync")
			ui.Text(c, "Keep your Three-Layer Graph (M0 / E / D) and Working Memory synchronized across devices.").FontSize(13.5).TextColor(p.Muted)
		})
		if a.syncReportMsg != "" {
			softTag(c, p, "ok", a.syncReportMsg)
		}
	})

	// Clean mode pill tabs
	ui.Row(c).Gap(6).Children(func() {
		for _, m := range []struct{ k, lbl string }{{"folder", "iCloud / Folder"}, {"remote", "Remote Peer"}, {"both", "Both"}} {
			m := m
			pillTab(c, p, m.lbl, a.syncMode == m.k, func() { a.syncMode = m.k })
		}
	})

	// 1. Device Identity & Live Sync Status Card
	ui.Column(c).FillWidth().Radius(14).Background(p.Card).Border(0.5, p.Border).Children(func() {
		ui.Row(c).FillWidth().Padding(16, 18).AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(10).Children(func() {
			ui.Column(c).Gap(3).MinWidth(0).Grow(1).Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
					ui.Text(c, "This Device").FontSize(14).FontWeight(500).TextColor(p.Ink)
					softTag(c, p, "neutral", a.syncStatus.DeviceID)
					if a.syncEnabled {
						softTag(c, p, "ok", "Auto-Sync On")
					} else {
						softTag(c, p, "warn", "Manual Only")
					}
				})
				ui.Text(c, fmt.Sprintf("Peer bundles found: %d · Append-only SHA-256 merge (zero duplicates)", len(a.syncStatus.PeerFiles))).FontSize(12).TextColor(p.Muted)
			})
			ui.Row(c).Gap(8).Shrink(0).Children(func() {
				togLbl := "Enable Auto-Sync"
				if a.syncEnabled {
					togLbl = "Pause Auto-Sync"
				}
				quietPillBtn(c, p, nil, togLbl, func() {
					a.syncEnabled = !a.syncEnabled
					a.saveSyncConfigAction()
				})
				primaryPillBtn(c, p, "Sync Now", func() {
					go func() {
						var rep syncer.SyncReport
						err := a.postJSON("/api/v1/sync/now", map[string]any{}, &rep)
						a.post(func() {
							if err != nil {
								a.errMsg = err.Error()
								return
							}
							a.syncReportMsg = fmt.Sprintf("Synced · peers:%d +D:%d +M0:%d (%.0f ms)",
								rep.PeerFiles, rep.Merged.EntriesAdded, rep.Merged.SourcesAdded, rep.DurationMs)
							a.noticeMsg = a.syncReportMsg
						})
						a.refreshAll()
					}()
				})
			})
		})
	})

	// 2. Folder / iCloud Drive Sync Card
	if a.syncMode == "folder" || a.syncMode == "both" {
		nmemCard(c, p).Padding(20, 22).Gap(12).Children(func() {
			ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
				ui.Column(c).Gap(2).Children(func() {
					ui.Text(c, "Sync Folder (iCloud Drive / Syncthing / Git)").FontSize(14).FontWeight(600).TextColor(p.Ink)
					ui.Text(c, "Each device writes its own compressed bundle (<device_id>.smashsync.json.gz) and merges peers cleanly.").FontSize(12).TextColor(p.Muted)
				})
				quietPillBtn(c, p, nil, "Use iCloud Drive", func() {
					if a.syncStatus.ICloudPath != "" {
						a.syncFolderIn = a.syncStatus.ICloudPath
					} else {
						a.syncFolderIn = config.DefaultICloudSyncDir()
					}
				})
			})
			ui.Column(c).FillWidth().Gap(5).Children(func() {
				ui.Text(c, "Folder Path").FontSize(12).FontWeight(500).TextColor(p.Muted)
				components.TextBox(c, &a.syncFolderIn, components.TextBoxOptions{}).Placeholder("~/Library/Mobile Documents/com~apple~CloudDocs/SmashMemSync").FillWidth()
			})
		})
	}

	// 3. Remote Peer HTTP Sync Card
	if a.syncMode == "remote" || a.syncMode == "both" {
		nmemCard(c, p).Padding(20, 22).Gap(12).Children(func() {
			ui.Text(c, "Remote SmashMem Peer (Tailscale / LAN / HTTPS)").FontSize(14).FontWeight(600).TextColor(p.Ink)
			ui.Column(c).FillWidth().Gap(5).Children(func() {
				ui.Text(c, "Peer Base URL").FontSize(12).FontWeight(500).TextColor(p.Muted)
				components.TextBox(c, &a.syncRemoteIn, components.TextBoxOptions{}).Placeholder("http://mac-studio.tailnet.ts.net:14343").FillWidth()
			})
			ui.Column(c).FillWidth().Gap(5).Children(func() {
				ui.Text(c, "Bearer Sync Token (optional)").FontSize(12).FontWeight(500).TextColor(p.Muted)
				components.TextBox(c, &a.syncTokenIn, components.TextBoxOptions{}).Placeholder("Shared secret across peers").FillWidth()
			})
		})
	}

	ui.Row(c).FillWidth().Justify(ui.End).Children(func() {
		primaryPillBtn(c, p, "Save Sync Settings", a.saveSyncConfigAction)
	})
}

func (a *application) saveSyncConfigAction() {
	in := config.SyncConfig{
		Enabled:         a.syncEnabled,
		DeviceID:        a.syncStatus.DeviceID,
		Mode:            a.syncMode,
		FolderPath:      strings.TrimSpace(a.syncFolderIn),
		RemoteURL:       strings.TrimSpace(a.syncRemoteIn),
		RemoteToken:     strings.TrimSpace(a.syncTokenIn),
		AutoIntervalSec: 300,
	}
	go func() {
		var st syncer.Status
		if err := a.putJSON("/api/v1/config/sync", in, &st); err == nil {
			a.post(func() {
				a.syncStatus = st
				a.noticeMsg = "Saved cross-device Sync settings to ~/.smashmem/config.json"
			})
		}
	}()
}

func (a *application) renderSettingsExtensions(c *ui.Context, p nmemColors) {
	serifPageTitle(c, p, "Graph Extensions")
	ui.Text(c, "SMASH Three-Layer Graph extension registries: Overlays, Custom Edge Vocabulary, Source Adapters, and Analyzers.").FontSize(13.5).TextColor(p.Muted)

	nmemCard(c, p).Children(func() {
		ui.Text(c, fmt.Sprintf("Registered Overlays (%d)", len(a.graphData.Overlays))).FontSize(14).FontWeight(600).TextColor(p.Ink)
		for _, ov := range a.graphData.Overlays {
			ui.Row(c.Key("set-ov-"+ov.OverlayID)).FillWidth().Justify(ui.SpaceBetween).Children(func() {
				ui.Text(c, ov.Name+" ("+ov.OverlayID+")").FontSize(13).TextColor(p.Ink)
				softTag(c, p, "label", fmt.Sprintf("%d nodes", ov.NodeCount))
			})
		}
	})
	nmemCard(c, p).Children(func() {
		ui.Text(c, fmt.Sprintf("Edge Vocabulary (%d)", len(a.graphData.EdgeTypes))).FontSize(14).FontWeight(600).TextColor(p.Ink)
		for _, et := range a.graphData.EdgeTypes {
			ui.Row(c.Key("set-et-"+et.Name)).FillWidth().Justify(ui.SpaceBetween).Children(func() {
				ui.Text(c, et.Name+" — "+et.Description).FontSize(12.5).TextColor(p.Ink).SingleLine().Ellipsis("…").Grow(1)
				if et.PropagatesClosure {
					softTag(c, p, "type", "closure")
				} else {
					softTag(c, p, "neutral", "weak")
				}
			})
		}
	})
}

func (a *application) renderSettingsData(c *ui.Context, p nmemColors) {
	serifPageTitle(c, p, "Data")
	ui.Text(c, "Managed local PostgreSQL 16 backing SMASH pm_* immutable tables and sm_* companion extensions.").FontSize(13.5).TextColor(p.Muted)
	nmemCard(c, p).Children(func() {
		ui.Text(c, "PostgreSQL: "+a.status.PostgresVersion).FontSize(13).TextColor(p.Ink)
		ui.Text(c, "Home Directory: "+a.cfgView.HomeDir).FontSize(13).TextColor(p.Muted).Selectable()
		ui.Text(c, fmt.Sprintf("Layer M0: %d sources / %d projections", a.status.Stats.SourcesM0, a.status.Stats.ProjectionsM0)).FontSize(13).TextColor(p.Ink)
		ui.Text(c, fmt.Sprintf("Layer E: %d artifacts / %d hyperedges", a.status.Stats.HGArtifactsE, a.status.Stats.HGHyperedgesE)).FontSize(13).TextColor(p.Ink)
		ui.Text(c, fmt.Sprintf("Layer D: %d memories / %d links", a.status.Stats.MemoriesD, a.status.Stats.LinksD)).FontSize(13).TextColor(p.Ink)
	})
}

func (a *application) renderSettingsGeneral(c *ui.Context, p nmemColors) {
	serifPageTitle(c, p, "General")
	ui.Text(c, "SmashMem local runtime, HTTP API address, and OpenAPI documentation.").FontSize(13.5).TextColor(p.Muted)
	nmemCard(c, p).Children(func() {
		ui.Text(c, "Daemon API: "+a.apiURL).FontSize(13).TextColor(p.Ink).Selectable()
		ui.Text(c, "OpenAPI Docs: "+a.apiURL+"/docs").FontSize(13).TextColor(p.Ink).Selectable()
		ui.Text(c, "MCP HTTP: "+a.apiURL+"/mcp").FontSize(13).TextColor(p.Ink).Selectable()
		ui.Row(c).Gap(8).Padding(6, 0, 0, 0).Children(func() {
			primaryPillBtn(c, p, "Open /docs", func() { openURL(a.apiURL + "/docs") })
			quietPillBtn(c, p, lucide.RefreshCw(), "Reconnect", a.refreshAll)
		})
	})
}

func methodTagKind(m string) string {
	switch m {
	case "GET":
		return "ok"
	case "POST":
		return "type"
	case "PUT":
		return "warn"
	case "DELETE":
		return "danger"
	default:
		return "neutral"
	}
}

func weightIf(cond bool, a, b int) int {
	if cond {
		return a
	}
	return b
}

func openURL(u string) {
	switch runtime.GOOS {
	case "darwin":
		_ = exec.Command("open", u).Start()
	case "linux":
		_ = exec.Command("xdg-open", u).Start()
	}
}
