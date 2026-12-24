package main

import (
	"fmt"
	"net/url"
	"os/exec"
	"runtime"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/store"
)

func (a *application) viewWorkingMemory(c *ui.Context, p ledgerColors) {
	components.ScrollView(c, components.ScrollViewOptions{}).Grow(1).FillWidth().MinHeight(0).Children(func() {
		ui.Column(c).FillWidth().Padding(16, 20).Gap(14).Children(func() {
			cardBox(c, p).Children(func() {
				ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
					ui.Column(c).Gap(2).Children(func() {
						ui.Text(c, "Daily Working Memory — "+a.wm.DayKey).FontSize(16).Bold().TextColor(p.Ink)
						ui.Text(c, "Source: "+a.wm.Source).FontSize(12).TextColor(p.Muted)
					})
					ui.Row(c).Gap(8).Children(func() {
						outlineBtn(c, "Synthesize Brief").OnClick(func() {
							go func() {
								var wm store.WorkingMemory
								if err := a.postJSON("/api/v1/working-memory/refresh", map[string]any{}, &wm); err == nil {
									a.post(func() { a.wm = wm; a.wmEditor = wm.Content; a.noticeMsg = "Refreshed Working Memory" })
								}
							}()
						})
						primaryBtn(c, "Save").OnClick(func() {
							content := a.wmEditor
							go func() {
								var wm store.WorkingMemory
								if err := a.putJSON("/api/v1/working-memory", map[string]any{"day_key": a.wm.DayKey, "content": content}, &wm); err == nil {
									a.post(func() { a.wm = wm; a.noticeMsg = "Saved Working Memory" })
								}
							}()
						})
					})
				})
				components.TextBox(c, &a.wmEditor, components.TextBoxOptions{Multiline: true}).
					Placeholder("Today's focus areas, decisions, and open risks...").FillWidth().Height(260)
			})

			// Pending Hybrid LLM Proposals review inbox
			cardBox(c, p).Children(func() {
				ui.Text(c, fmt.Sprintf("Pending LLM Proposals (%d)", len(a.proposals))).FontSize(14).Bold().TextColor(p.Ink)
				if len(a.proposals) == 0 {
					ui.Text(c, "No pending proposals. Distill a thread or suggest links from Memories.").FontSize(12).TextColor(p.Muted)
					return
				}
				for _, prop := range a.proposals {
					prop := prop
					ui.Row(c.Key("prop-"+prop.ProposalID)).FillWidth().Padding(8, 10).Radius(6).
						Background(p.Canvas).Border(0.5, p.Border).Justify(ui.SpaceBetween).AlignItems(ui.Center).Gap(10).Children(func() {
						ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
							ui.Text(c, prop.Title).FontSize(13).FontWeight(600).TextColor(p.Ink)
							ui.Text(c, prop.Body).FontSize(12).TextColor(p.Muted).SingleLine().Ellipsis("…")
						})
						ui.Row(c).Gap(6).Children(func() {
							primaryBtn(c, "Approve").OnClick(func() {
								go func() {
									_ = a.postJSON("/api/v1/proposals/"+url.PathEscape(prop.ProposalID)+"/resolve", map[string]any{"approve": true}, nil)
									a.refreshAll()
								}()
							})
							outlineBtn(c, "Reject").OnClick(func() {
								go func() {
									_ = a.postJSON("/api/v1/proposals/"+url.PathEscape(prop.ProposalID)+"/resolve", map[string]any{"approve": false}, nil)
									a.refreshAll()
								}()
							})
						})
					})
				}
			})
		})
	})
}

func (a *application) viewMemories(c *ui.Context, p ledgerColors) {
	ui.Row(c).Grow(1).FillWidth().MinHeight(0).AlignItems(ui.Stretch).Children(func() {
		// Left list + SearchFTS + Add form
		ui.Column(c).Grow(1).MinWidth(0).FillHeight().MinHeight(0).Padding(14, 16).Gap(10).Children(func() {
			ui.Row(c).FillWidth().Gap(8).Children(func() {
				components.TextBox(c, &a.memSearch, components.TextBoxOptions{}).
					Placeholder("SearchFTS memories (Visible_T pre-LIMIT)...").Grow(1).OnSubmit(func() { a.refreshCurrentPage() })
				outlineBtn(c, "Search").OnClick(a.refreshCurrentPage)
			})

			cardBox(c, p).Children(func() {
				ui.Text(c, "Add Layer-D Memory (M0-Anchored)").FontSize(13).Bold().TextColor(p.Ink)
				ui.Row(c).FillWidth().Gap(8).Children(func() {
					components.TextBox(c, &a.memTitleInput, components.TextBoxOptions{}).Placeholder("Title").Grow(1)
					components.TextBox(c, &a.memLabelsInput, components.TextBoxOptions{}).Placeholder("labels (comma separated)").Width(200)
				})
				ui.Row(c).FillWidth().Gap(8).Children(func() {
					components.TextBox(c, &a.memBodyInput, components.TextBoxOptions{}).Placeholder("Decision, fact, or procedure body...").Grow(1)
					primaryBtn(c, "Save Memory").OnClick(a.addMemoryAction)
				})
			})

			components.ScrollView(c, components.ScrollViewOptions{}).Grow(1).FillWidth().MinHeight(0).Children(func() {
				ui.Column(c).FillWidth().Gap(6).Children(func() {
					for _, m := range a.memories {
						m := m
						sel := a.selectedMemory != nil && a.selectedMemory.Doc == m.Doc
						bg := p.Surface
						bc := p.Border
						if sel {
							bg = p.Selected
							bc = p.Accent
						}
						ui.Column(c.Key("mem-"+m.Doc)).FillWidth().Padding(10, 12).Gap(4).Radius(6).
							Background(bg).Border(0.5, bc).OnClick(func() {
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
								ui.Text(c, m.Title).FontSize(13).FontWeight(600).TextColor(p.Ink).SingleLine().Ellipsis("…").Grow(1)
								layerPill(c, p, "D", m.UnitType)
								if m.Visible {
									layerPill(c, p, "OK", fmt.Sprintf("rev %d", m.Revision))
								} else {
									layerPill(c, p, "WARN", m.WithheldWhy)
								}
							})
							ui.Text(c, m.Body).FontSize(12).TextColor(p.Muted).SingleLine().Ellipsis("…")
						})
					}
				})
			})
		})

		// Right detail & link/closure inspector
		ui.Column(c).Width(340).FillHeight().MinHeight(0).Background(p.Surface).Border(0.5, p.Border).Padding(14, 14).Gap(10).Children(func() {
			if a.selectedMemory == nil {
				ui.Text(c, "Select a memory to inspect projections, links, and closure.").FontSize(12).TextColor(p.Muted)
				return
			}
			m := a.selectedMemory
			ui.Text(c, m.Title).FontSize(15).Bold().TextColor(p.Ink).Selectable()
			ui.Text(c, m.ID).FontSize(12).TextColor(p.Muted).Selectable()
			ui.Text(c, m.Body).FontSize(13).TextColor(p.Ink).Selectable()

			ui.Row(c).FillWidth().Gap(6).Children(func() {
				primaryBtn(c, "Inspect in Graph").OnClick(func() {
					a.selectedNodeID = "D:" + m.Doc
					a.selectPage(pageGraph)
					a.runAnalyzer("backtrace", "D:"+m.Doc)
				})
				outlineBtn(c, "Suggest Links").OnClick(func() {
					go func() {
						_ = a.postJSON("/api/v1/llm/suggest-links/"+url.PathEscape(m.Doc), map[string]any{}, nil)
						a.post(func() { a.noticeMsg = "Created link proposals in Working Memory inbox" })
					}()
				})
			})

			ui.Text(c, "Link to Memory (requires)").FontSize(12).Bold().TextColor(p.Muted)
			ui.Row(c).FillWidth().Gap(6).Children(func() {
				components.TextBox(c, &a.memLinkDst, components.TextBoxOptions{}).Placeholder("target doc ID").Grow(1)
				outlineBtn(c, "Link").OnClick(func() {
					dst := strings.TrimSpace(a.memLinkDst)
					if dst == "" {
						return
					}
					go func() {
						var updated store.Memory
						if err := a.postJSON("/api/v1/memories/"+url.PathEscape(m.Doc)+"/links", map[string]any{"kind": "requires", "dst_doc": dst}, &updated); err == nil {
							a.post(func() { a.selectedMemory = &updated; a.memLinkDst = ""; a.noticeMsg = "Linked " + m.Doc + " -> " + dst })
							a.refreshCurrentPage()
						}
					}()
				})
			})

			ui.Text(c, fmt.Sprintf("M0 Projections (%d)", len(m.Projections))).FontSize(12).Bold().TextColor(p.Muted)
			for _, pid := range m.Projections {
				ui.Text(c, pid).FontSize(12).TextColor(p.LayerM0).Selectable()
			}
			if len(a.memHistory) > 0 {
				ui.Text(c, fmt.Sprintf("EVOLVES Revisions (%d)", len(a.memHistory))).FontSize(12).Bold().TextColor(p.Muted)
				for _, rev := range a.memHistory {
					ui.Text(c, fmt.Sprintf("rev %d (%s)", rev.Revision, rev.Status)).FontSize(12).TextColor(p.Muted)
				}
			}
		})
	})
}

func (a *application) viewThreads(c *ui.Context, p ledgerColors) {
	ui.Row(c).Grow(1).FillWidth().MinHeight(0).AlignItems(ui.Stretch).Children(func() {
		ui.Column(c).Width(420).FillHeight().MinHeight(0).Padding(14, 14).Gap(10).Border(0.5, p.Border).Children(func() {
			// Source filter bar: All | pi | codex | claude | agy
			ui.Row(c).FillWidth().Gap(4).Children(func() {
				for _, src := range []struct{ k, lbl string }{{"", "All"}, {"pi", "pi"}, {"codex", "codex"}, {"claude", "claude"}, {"agy", "agy"}} {
					src := src
					if a.threadFilter == src.k {
						primaryBtn(c, src.lbl).OnClick(func() { a.threadFilter = src.k; a.refreshCurrentPage() })
					} else {
						outlineBtn(c, src.lbl).OnClick(func() { a.threadFilter = src.k; a.refreshCurrentPage() })
					}
				}
			})
			components.ScrollView(c, components.ScrollViewOptions{}).Grow(1).FillWidth().MinHeight(0).Children(func() {
				ui.Column(c).FillWidth().Gap(6).Children(func() {
					if len(a.threads) == 0 {
						ui.Text(c, "No threads imported yet. Click 'Import 4 Agents' above.").FontSize(12).TextColor(p.Muted)
						return
					}
					for _, t := range a.threads {
						t := t
						sel := a.selectedThread != nil && a.selectedThread.ThreadID == t.ThreadID
						bg := p.Surface
						bc := p.Border
						if sel {
							bg = p.Selected
							bc = p.Accent
						}
						ui.Column(c.Key("th-"+t.ThreadID)).FillWidth().Padding(9, 10).Gap(3).Radius(6).
							Background(bg).Border(0.5, bc).OnClick(func() { a.selectThread(t) }).Children(func() {
							ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Gap(6).Children(func() {
								ui.Text(c, t.Title).FontSize(13).FontWeight(600).TextColor(p.Ink).SingleLine().Ellipsis("…").Grow(1)
								layerPill(c, p, "E", t.SourceKind)
							})
							ui.Text(c, fmt.Sprintf("%d turns  %s", t.TurnCount, t.Workspace)).FontSize(12).TextColor(p.Muted).SingleLine().Ellipsis("…")
						})
					}
				})
			})
		})

		// Right: Layer-E Execution Artifacts viewer + Distill to Layer D
		ui.Column(c).Grow(1).MinWidth(0).FillHeight().MinHeight(0).Padding(14, 18).Gap(10).Children(func() {
			if a.selectedThread == nil {
				ui.Text(c, "Select an imported session (pi, codex, claude, or agy) to inspect its M0 projections and Layer-E execution hypergraph.").FontSize(13).TextColor(p.Muted)
				return
			}
			t := a.selectedThread
			ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
				ui.Column(c).Gap(2).Children(func() {
					ui.Text(c, t.Title).FontSize(16).Bold().TextColor(p.Ink)
					ui.Text(c, fmt.Sprintf("Source: %s  M0: %s  Workspace: %s", t.SourceKind, t.SourceID, t.Workspace)).FontSize(12).TextColor(p.Muted)
				})
				primaryBtn(c, "Distill to Layer D").OnClick(func() {
					go func() {
						_ = a.postJSON("/api/v1/llm/distill/"+url.PathEscape(t.ThreadID), map[string]any{}, nil)
						a.post(func() { a.noticeMsg = "Distilled proposals queued in Working Memory" })
						a.refreshAll()
					}()
				})
			})

			components.ScrollView(c, components.ScrollViewOptions{}).Grow(1).FillWidth().MinHeight(0).Children(func() {
				ui.Column(c).FillWidth().Gap(6).Children(func() {
					for _, art := range a.threadArtifacts {
						ui.Column(c.Key("art-"+art.ID)).FillWidth().Padding(8, 10).Gap(4).Radius(6).
							Background(p.Surface).Border(0.5, p.Border).Children(func() {
							ui.Row(c).FillWidth().Justify(ui.SpaceBetween).Children(func() {
								layerPill(c, p, "E", fmt.Sprintf("step %d %s", art.Step, art.Kind))
								ui.Text(c, art.ProjectionID).FontSize(12).TextColor(p.Muted)
							})
							ui.Text(c, art.Body).FontSize(12).TextColor(p.Ink).Selectable()
						})
					}
				})
			})
		})
	})
}

func (a *application) viewGuard(c *ui.Context, p ledgerColors) {
	components.ScrollView(c, components.ScrollViewOptions{}).Grow(1).FillWidth().MinHeight(0).Children(func() {
		ui.Column(c).FillWidth().Padding(16, 20).Gap(14).Children(func() {
			cardBox(c, p).Children(func() {
				ui.Text(c, "SMASH Tool-Boundary Write Guard (pledge-guard)").FontSize(16).Bold().TextColor(p.Ink)
				ui.Text(c, "Evaluate whether a mutating tool call is blocked by any withdrawn or drifted dependency closure W* in live Layer-D memory.").FontSize(12).TextColor(p.Muted)
				ui.Row(c).FillWidth().Gap(8).Children(func() {
					components.TextBox(c, &a.guardToolInput, components.TextBoxOptions{}).Placeholder("Tool name (e.g. restore_snapshot)").Grow(1)
					components.TextBox(c, &a.guardArgInput, components.TextBoxOptions{}).Placeholder("Args (k=v,k2=v2)").Grow(1)
					components.TextBox(c, &a.guardIdentInput, components.TextBoxOptions{}).Placeholder("Ident args (cluster)").Width(160)
					primaryBtn(c, "Evaluate Guard").OnClick(a.runGuardCheckAction)
				})
			})

			if a.guardResult != nil {
				res := a.guardResult
				cardBox(c, p).Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(10).Children(func() {
						if res.Allowed {
							layerPill(c, p, "OK", "ALLOWED")
						} else {
							layerPill(c, p, "DANGER", "BLOCKED")
						}
						ui.Text(c, fmt.Sprintf("Checked %d active Layer-D records, %d withheld, %d blocks",
							res.Checked, len(res.Withheld), len(res.Blocks))).FontSize(13).TextColor(p.Ink)
					})
					for _, blk := range res.Blocks {
						ui.Text(c, fmt.Sprintf("Call #%d blocked by triggers: %s", blk.Call, strings.Join(blk.Triggers, ", "))).
							FontSize(12).TextColor(p.Danger).Selectable()
					}
					for _, wid := range res.Withheld {
						ui.Text(c, "Withheld record in W*: "+wid).FontSize(12).TextColor(p.Warn)
					}
				})
			}
		})
	})
}

func (a *application) viewAPIInspector(c *ui.Context, p ledgerColors) {
	ui.Row(c).Grow(1).FillWidth().MinHeight(0).AlignItems(ui.Stretch).Children(func() {
		// Left: OpenAPI 3.1 Endpoints catalog
		ui.Column(c).Width(420).FillHeight().MinHeight(0).Padding(14, 14).Gap(8).Border(0.5, p.Border).Children(func() {
			ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
				ui.Text(c, fmt.Sprintf("OpenAPI 3.1 Routes (%d)", len(a.endpoints))).FontSize(14).Bold().TextColor(p.Ink)
				outlineBtn(c, "Open /docs").OnClick(func() { openURL(a.apiURL + "/docs") })
			})
			components.ScrollView(c, components.ScrollViewOptions{}).Grow(1).FillWidth().MinHeight(0).Children(func() {
				ui.Column(c).FillWidth().Gap(5).Children(func() {
					for _, ep := range a.endpoints {
						ep := ep
						ui.Column(c.Key(ep.Method+"-"+ep.Path)).FillWidth().Padding(7, 9).Gap(2).Radius(6).
							Background(p.Surface).Border(0.5, p.Border).OnClick(func() {
							a.apiMethod = ep.Method
							a.apiPathInput = ep.Path
						}).Children(func() {
							ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
								layerPill(c, p, methodLayerColor(ep.Method), ep.Method)
								ui.Text(c, ep.Path).FontSize(12).FontWeight(600).TextColor(p.Ink).SingleLine().Ellipsis("…")
							})
							ui.Text(c, ep.Summary).FontSize(12).TextColor(p.Muted).SingleLine().Ellipsis("…")
						})
					}
				})
			})
		})

		// Right: Interactive Request Runner + Live Audit Log
		ui.Column(c).Grow(1).MinWidth(0).FillHeight().MinHeight(0).Padding(14, 16).Gap(10).Children(func() {
			cardBox(c, p).Children(func() {
				ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
					for _, m := range []string{"GET", "POST", "PUT", "DELETE"} {
						m := m
						if a.apiMethod == m {
							primaryBtn(c, m).OnClick(func() { a.apiMethod = m })
						} else {
							outlineBtn(c, m).OnClick(func() { a.apiMethod = m })
						}
					}
					components.TextBox(c, &a.apiPathInput, components.TextBoxOptions{}).Placeholder("/status").Grow(1)
					primaryBtn(c, "Send").OnClick(a.sendAPIInspectorRequest)
				})
				components.TextBox(c, &a.apiBodyInput, components.TextBoxOptions{}).Placeholder("Optional JSON request body").FillWidth()
			})

			if a.apiResponse != "" {
				cardBox(c, p).Children(func() {
					ui.Text(c, "Response").FontSize(12).Bold().TextColor(p.Muted)
					ui.Text(c, a.apiResponse).FontSize(12).TextColor(p.Ink).Selectable()
				})
			}

			cardBox(c, p).Children(func() {
				ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
					ui.Text(c, fmt.Sprintf("Live HTTP & MCP Request Audit (%d)", len(a.auditLogs))).FontSize(13).Bold().TextColor(p.Ink)
					ghostBtn(c, "Refresh").OnClick(a.refreshCurrentPage)
				})
				for i, entry := range a.auditLogs {
					if i >= 12 {
						break
					}
					ui.Row(c.Key(fmt.Sprintf("aud-%d", entry.ID))).FillWidth().Justify(ui.SpaceBetween).Children(func() {
						ui.Text(c, fmt.Sprintf("[%s] %s %s", entry.Transport, entry.Method, entry.Path)).FontSize(12).TextColor(p.Ink)
						ui.Text(c, fmt.Sprintf("%d  %.1fms", entry.StatusCode, entry.DurationMs)).FontSize(12).TextColor(p.Muted)
					})
				}
			})
		})
	})
}

func (a *application) viewSettings(c *ui.Context, p ledgerColors) {
	components.ScrollView(c, components.ScrollViewOptions{}).Grow(1).FillWidth().MinHeight(0).Children(func() {
		ui.Column(c).FillWidth().Padding(16, 20).Gap(14).Children(func() {
			cardBox(c, p).Children(func() {
				ui.Text(c, "Hybrid LLM Provider (OpenAI-Compatible)").FontSize(15).Bold().TextColor(p.Ink)
				ui.Text(c, "Optional: leave disabled or blank for pure deterministic SMASH operation.").FontSize(12).TextColor(p.Muted)
				ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
					lbl := "LLM Disabled"
					if a.llmEnabled {
						lbl = "LLM Enabled"
					}
					outlineBtn(c, lbl).OnClick(func() { a.llmEnabled = !a.llmEnabled })
					primaryBtn(c, "Save LLM Config").OnClick(func() {
						in := config.LLMConfig{
							Enabled: a.llmEnabled,
							BaseURL: strings.TrimSpace(a.llmBaseInput),
							Model:   strings.TrimSpace(a.llmModelInput),
							APIKey:  strings.TrimSpace(a.llmKeyInput),
						}
						go func() {
							if err := a.putJSON("/api/v1/config/llm", in, nil); err == nil {
								a.post(func() { a.noticeMsg = "Saved Hybrid LLM configuration" })
								a.refreshAll()
							}
						}()
					})
				})
				components.TextBox(c, &a.llmBaseInput, components.TextBoxOptions{}).Placeholder("Base URL (e.g. https://openrouter.ai/api/v1 or http://127.0.0.1:11434/v1)").FillWidth()
				components.TextBox(c, &a.llmModelInput, components.TextBoxOptions{}).Placeholder("Model (e.g. openai/gpt-4o-mini or qwen2.5:14b)").FillWidth()
				components.TextBox(c, &a.llmKeyInput, components.TextBoxOptions{}).Placeholder("API Key (optional for local Ollama)").FillWidth()
			})

			cardBox(c, p).Children(func() {
				ui.Text(c, "MCP & CLI Integration").FontSize(15).Bold().TextColor(p.Ink)
				ui.Text(c, "Stdio MCP command: smashmem mcp").FontSize(12).TextColor(p.Ink).Selectable()
				ui.Text(c, "Streamable HTTP MCP: "+a.apiURL+"/mcp").FontSize(12).TextColor(p.Ink).Selectable()
				ui.Text(c, "Interactive API Docs: "+a.apiURL+"/docs").FontSize(12).TextColor(p.Ink).Selectable()
				ui.Text(c, "OpenAPI 3.1 JSON: "+a.apiURL+"/openapi.json").FontSize(12).TextColor(p.Ink).Selectable()
			})

			cardBox(c, p).Children(func() {
				ui.Text(c, "Registered Session Importers").FontSize(15).Bold().TextColor(p.Ink)
				for _, ad := range a.status.Adapters {
					ui.Row(c.Key("ad-"+ad.Name)).FillWidth().Justify(ui.SpaceBetween).Children(func() {
						ui.Text(c, ad.DisplayName+" ("+ad.Name+")").FontSize(13).FontWeight(600).TextColor(p.Ink)
						ui.Text(c, ad.DefaultPath).FontSize(12).TextColor(p.Muted).Selectable()
					})
				}
			})
		})
	})
}

func methodLayerColor(m string) string {
	switch m {
	case "GET":
		return "OK"
	case "POST":
		return "D"
	case "PUT":
		return "WARN"
	case "DELETE":
		return "DANGER"
	default:
		return "M0"
	}
}

func openURL(u string) {
	switch runtime.GOOS {
	case "darwin":
		_ = exec.Command("open", u).Start()
	case "linux":
		_ = exec.Command("xdg-open", u).Start()
	}
}
