package main

import (
	"fmt"
	"math"
	"net/url"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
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

func (a *application) viewThreads(c *ui.Context, p deskColors) {
	if a.selectedThread == nil {
		a.threadDirectory(c, p)
		return
	}
	ui.Column(c).Fill().MinWidth(0).MinHeight(0).AlignItems(ui.Center).Children(func() {
		ui.Column(c).FillWidth().MaxWidth(928).FillHeight().MinHeight(0).Children(func() {
			// Keep the return target stationary while the server checks evidence.
			ui.Row(c).Padding(24, 34, 10, 34).Children(func() {
				quietButton(c, p, lucide.ChevronLeft(), "All threads", func() { a.showDirectory(pageThreads) })
			})
			if !a.threadVerified {
				ui.Column(c).FillWidth().Padding(10, 34).Children(func() {
					if a.threadLoading {
						ui.Text(c, "Loading conversation…").TextColor(p.Muted)
					} else {
						sectionTitle(c, p, "Conversation unavailable")
					}
				})
				return
			}
			t := a.selectedThread
			msgCount, toolCount, stepSmashCalls := 0, 0, 0
			for _, st := range a.threadSteps {
				if st.Role == "tool_call" && store.IsSmashMemToolCall(st.ToolName, st.Body) {
					stepSmashCalls++
				}
				if len(st.InlineSkills) > 0 {
					toolCount += len(st.InlineSkills)
					if st.Role != "tool_call" && st.Role != "tool_return" && strings.TrimSpace(st.Body) != "" {
						msgCount++
					}
					continue
				}
				if st.Role == "tool_call" || st.Role == "tool_return" {
					toolCount++
				} else {
					msgCount++
				}
			}
			qMsgHeader := strings.TrimSpace(a.threadMsgSearch)
			allLoadedUnfiltered := !a.threadHasMore && qMsgHeader == "" && a.threadShowTools
			if !allLoadedUnfiltered {
				if a.threadMsgCount > msgCount {
					msgCount = a.threadMsgCount
				}
				if a.threadToolCount > toolCount {
					toolCount = a.threadToolCount
				}
			}
			if a.threadSmashStepCount > stepSmashCalls {
				stepSmashCalls = a.threadSmashStepCount
			}
			totalSmashCalls := max(t.SmashCallCount, max(stepSmashCalls, len(a.threadSmashHits)))
			hasWithheldHit := t.LastSmashOutcome == "withheld" || t.LastSmashOutcome == "blocked"
			for _, h := range a.threadSmashHits {
				if h.Outcome == "withheld" || h.Outcome == "blocked" || len(h.WithheldDocs) > 0 {
					hasWithheldHit = true
					break
				}
			}
			m0Anchored := a.threadM0Anchored || (len(a.threadSteps) > 0 && a.threadSteps[0].Digest != "")

			// Serene Conversation Header
			ui.Column(c).FillWidth().Padding(0, 34, 14, 34).Gap(10).
				BorderWidth(0, 0, 0.5, 0).BorderColor(p.Border).Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Start).Justify(ui.SpaceBetween).Gap(12).Children(func() {
					ui.Column(c).Gap(6).MinWidth(0).Grow(1).Children(func() {
						ui.Row(c).Wrap().AlignItems(ui.Center).Gap(8).Children(func() {
							ui.Row(c).Size(22, 22).Radius(6).Background(p.Card).Border(1, p.Border).
								AlignItems(ui.Center).Justify(ui.Center).Shrink(0).Children(func() {
								components.Icon(c, connectorIcon(t.SourceKind)).Size(12, 12).TextColor(p.Ink)
							})
							softTag(c, p, "source", t.SourceKind)
							softTag(c, p, "neutral", fmt.Sprintf("%d msgs", msgCount))
							if toolCount > 0 {
								softTag(c, p, "label", fmt.Sprintf("%d tools", toolCount))
							}
							if m0Anchored {
								softTag(c, p, "ok", "M0 anchored")
							}
							if totalSmashCalls > 0 {
								kind := "ok"
								if hasWithheldHit {
									kind = "warn"
								}
								softTag(c, p, kind, smashCallLabel(totalSmashCalls))
							} else {
								softTag(c, p, "neutral", "No SmashMem calls")
							}
						})
						sectionTitle(c, p, t.Title).SingleLine().Ellipsis("…")
						ui.Text(c, t.Workspace).FontSize(12).TextColor(p.Tertiary).SingleLine().Ellipsis("…").Selectable()
					})

					ui.Row(c).Gap(8).Shrink(0).Children(func() {
						quietButton(c, p, lucide.RefreshCw(), "Refresh trace", a.refreshThreads)
						quietButton(c, p, lucide.GitGraph(), "View source", func() {
							a.openGraphNode("M0:" + t.SourceID)
						})
						primaryButton(c, p, "Distill", func() {
							a.distillThread(t.ThreadID)
						})
					})
				})

				// Live SmashMem Execution Trace Call Strip (Masking-inspired inline call audit)
				if totalSmashCalls > 0 {
					a.renderThreadSmashTraceStrip(c, p, stepSmashCalls)
				}

				// Conversation filter bar: in-thread search + match jump + Tools toggle + optional Provenance toggle
				qMsg := strings.ToLower(strings.TrimSpace(a.threadMsgSearch))
				ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(10).Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
						ui.Row(c).Width(250).Children(func() {
							components.TextBox(c, &a.threadMsgSearch, components.TextBoxOptions{LeadingIcon: lucide.Search()}).
								Placeholder("Search in conversation...").Radius(999).
								OnChange(func() { a.setThreadMsgSearch(a.threadMsgSearch) })
						})
						if qMsg != "" && len(a.threadSteps) > 0 {
							matchTot := max(a.threadFilteredSteps, len(a.threadSteps))
							curPos := max(1, a.threadSelectedRow+1)
							if curPos > len(a.threadSteps) {
								curPos = len(a.threadSteps)
							}
							ui.Text(c, fmt.Sprintf("%d/%d", curPos, matchTot)).Font("JetBrains Mono").FontSize(12).TextColor(p.Muted)
							quietButton(c.Key("match-prev"), p, lucide.ChevronUp(), "", func() { a.jumpThreadSearchMatch(-1) })
							quietButton(c.Key("match-next"), p, lucide.ChevronDown(), "", func() { a.jumpThreadSearchMatch(1) })
						}
					})
					ui.Row(c).Gap(6).Children(func() {
						provLbl := "Anchors"
						if a.threadShowProv {
							provLbl = "Anchors on"
						}
						quietButton(c, p, lucide.Shield(), provLbl, func() {
							a.threadShowProv = !a.threadShowProv
						})
						toolLbl := "Tools hidden"
						if a.threadShowTools {
							toolLbl = fmt.Sprintf("Tools (%d)", toolCount)
						}
						quietButton(c, p, lucide.Terminal(), toolLbl, a.toggleThreadTools)
					})
				})
			})

			qMsg := strings.ToLower(strings.TrimSpace(a.threadMsgSearch))
			type visibleStepRow struct {
				step        store.ThreadStep
				isSmashStep bool
			}
			visibleRows := make([]visibleStepRow, 0, len(a.threadSteps))
			prevWasSmash := false
			for _, st := range a.threadSteps {
				isTool := st.Role == "tool_call" || st.Role == "tool_return"
				isSmashStep := false
				if st.Role == "tool_call" {
					isSmashStep = store.IsSmashMemToolCall(st.ToolName, st.Body)
					prevWasSmash = isSmashStep
				} else if st.Role == "tool_return" {
					isSmashStep = prevWasSmash || strings.HasPrefix(strings.TrimSpace(st.Body), "[smash_")
					prevWasSmash = false
				} else {
					prevWasSmash = false
				}
				hasInlineSkills := len(st.InlineSkills) > 0
				if !hasInlineSkills && isTool && !a.threadShowTools {
					continue
				}
				if hasInlineSkills {
					hasRemainingMsg := !isTool && strings.TrimSpace(st.Body) != ""
					msgMatches := hasRemainingMsg && (qMsg == "" || strings.Contains(strings.ToLower(st.Body+" "+st.Role), qMsg))
					skillMatches := false
					if a.threadShowTools {
						for _, sk := range st.InlineSkills {
							if qMsg == "" || msgMatches || strings.Contains(strings.ToLower("skill "+sk.Name+" "+sk.Location+" "+sk.Content), qMsg) {
								skillMatches = true
								break
							}
						}
					}
					if !msgMatches && !skillMatches {
						continue
					}
				} else if qMsg != "" {
					// Preserve backend matches for truncated tool outputs whose match lies past the preview window.
					if !st.BodyTruncated && !strings.Contains(strings.ToLower(st.Body+" "+st.ToolName+" "+st.Role), qMsg) {
						continue
					}
				}
				visibleRows = append(visibleRows, visibleStepRow{step: st, isSmashStep: isSmashStep})
			}

			if len(visibleRows) == 0 {
				ui.Column(c).FillWidth().Padding(22, 34, 36, 34).Children(func() {
					if a.threadLoading {
						ui.Text(c, "Searching conversation…").FontSize(13).TextColor(p.Muted)
					} else if a.errMsg == "" {
						if qMsg != "" {
							ui.Text(c, "No matching steps in this thread.").FontSize(13).TextColor(p.Muted)
						} else {
							ui.Text(c, "No messages in this thread.").FontSize(13).TextColor(p.Muted)
						}
					}
				})
				return
			}

			if a.threadSelectedRow >= len(visibleRows) {
				a.threadSelectedRow = len(visibleRows) - 1
			}
			totalListRows := len(visibleRows)
			hasPagerTail := a.threadHasMore || a.threadLoadingMore
			if hasPagerTail {
				totalListRows++
			}

			a.threadListState.Key = func(row int) any {
				if row < len(visibleRows) {
					return visibleRows[row].step.ID
				}
				return "__thread-load-more__"
			}
			a.threadListState.Selected = &a.threadSelectedRow
			a.threadListState.SelectionColor = p.Selected
			a.threadListState.SelectionTextColor = p.Ink
			a.threadListState.NearEnd = 10
			a.threadListState.EndReached = func(int) {
				a.loadMoreThreadSteps()
			}

			list := ui.List(c, &a.threadListState, totalListRows, func(i int) {
				if i >= len(visibleRows) {
					shown := len(a.threadSteps)
					total := max(a.threadFilteredSteps, max(a.threadTotalSteps, shown))
					ui.Row(c.Key("thread-more-row")).FillWidth().Padding(8, 2).AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(10).Children(func() {
						ui.Text(c, fmt.Sprintf("Showing %d of %d steps", shown, total)).FontSize(12).TextColor(p.Muted)
						if a.threadLoadingMore {
							ui.Text(c, "Loading more…").FontSize(12).TextColor(p.Muted)
						} else {
							quietButton(c.Key("thread-load-more"), p, lucide.ChevronDown(), "Load more", a.loadMoreThreadSteps)
						}
					})
					return
				}

				row := visibleRows[i]
				st := row.step
				isTool := st.Role == "tool_call" || st.Role == "tool_return"
				isSmashStep := row.isSmashStep
				hasInlineSkills := len(st.InlineSkills) > 0
				anchorMeta := ""
				if a.threadShowProv && st.ByteEnd > st.ByteStart {
					anchorMeta = fmt.Sprintf("#%d · %d..%dB", st.Step, st.ByteStart, st.ByteEnd)
					if st.Digest != "" {
						anchorMeta += " · " + st.Digest
					}
				}

				ui.Column(c.Key("row-" + st.ID)).FillWidth().Gap(8).Children(func() {
					if hasInlineSkills {
						hasRemainingMsg := !isTool && strings.TrimSpace(st.Body) != ""
						msgMatches := hasRemainingMsg && (qMsg == "" || strings.Contains(strings.ToLower(st.Body+" "+st.Role), qMsg))
						renderedAny := false
						if a.threadShowTools {
							for idx, sk := range st.InlineSkills {
								sk := sk
								if qMsg != "" && !msgMatches && !strings.Contains(strings.ToLower("skill "+sk.Name+" "+sk.Location+" "+sk.Content), qMsg) {
									continue
								}
								stripAnchor := ""
								if idx == 0 && !hasRemainingMsg {
									stripAnchor = anchorMeta
								}
								a.renderInlineSkillStrip(c, p, st.ID, idx, sk, stripAnchor)
								renderedAny = true
							}
						}
						if !hasRemainingMsg || !msgMatches {
							if renderedAny && a.threadShowProv && st.ProjectionID != "" {
								ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
									components.Icon(c, lucide.Link()).Size(14, 14).TextColor(p.LayerM0)
									ui.Text(c, st.ProjectionID).FontSize(12).TextColor(p.Muted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…").Selectable()
									quietButton(c, p, lucide.GitGraph(), fmt.Sprintf("Trace step %d", st.Step), func() {
										a.openGraphNode(store.ExecutionNodeID(t.SessionID, st.ID))
									})
								})
							}
							return
						}
					}

					switch st.Role {
					case "user":
						ui.Row(c.Key("step-" + st.ID)).FillWidth().Justify(ui.End).Children(func() {
							ui.Column(c).MaxWidth(600).Padding(12, 18).Gap(6).Radius(18).
								Background(p.UserBubble).Border(1, p.Border).Children(func() {
								ui.Text(c, st.Body).FontSize(13.5).TextColor(p.Ink).Selectable()
								if anchorMeta != "" {
									ui.Text(c, anchorMeta).Font("JetBrains Mono").FontSize(12).TextColor(p.Tertiary)
								}
							})
						})

					case "tool_call", "tool_return":
						// Human-formatted collapsible execution strip with smart summaries,
						// full line/byte metadata, on-demand long output fetching, and structured view.
						expanded := a.expandedTools[st.ID]
						displayBody := st.Body
						if fetched, ok := a.threadStepBodies[st.ID]; ok {
							displayBody = fetched
						}
						roleLabel := "Output"
						dotColor := p.Ok
						summary := ""
						meta := ""
						if st.Role == "tool_call" {
							dotColor = p.Warn
							roleLabel = st.ToolName
							if roleLabel == "" {
								roleLabel = "Tool"
							}
							summary = formatToolSummary(st.ToolName, displayBody)
							if st.BodyTruncated && st.BodyBytes > 0 {
								meta = formatByteCount(st.BodyBytes)
							}
						} else {
							var isErr bool
							summary, meta, isErr = summarizeOutput(displayBody, 86)
							if st.BodyTruncated && st.BodyBytes > 0 {
								lines := max(st.BodyLines, 1)
								unit := "lines"
								if lines == 1 {
									unit = "line"
								}
								meta = fmt.Sprintf("%d\u00A0%s · %s", lines, unit, formatByteCount(st.BodyBytes))
							}
							if isErr {
								dotColor = p.Danger
								roleLabel = "Error"
							}
						}
						chev := lucide.ChevronRight()
						if expanded {
							chev = lucide.ChevronDown()
						}
						stripBorder := p.Border
						if isSmashStep {
							stripBorder = p.BorderStrong
						}
						ui.Column(c.Key("step-"+st.ID)).FillWidth().Padding(8, 12).Gap(6).Radius(10).
							Background(p.ToolSurface).Border(1, stripBorder).Children(func() {
							ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).
								Cursor(ui.CursorPointer).OnClick(func() {
								a.threadSelectedRow = i
								a.toggleThreadToolStep(st)
							}).Children(func() {
								ui.Row(c).AlignItems(ui.Center).Gap(7).MinWidth(0).Grow(1).Children(func() {
									components.Icon(c, chev).Size(13, 13).TextColor(p.Tertiary)
									if isSmashStep {
										softTag(c, p, "ok", "SmashMem")
									} else {
										ui.Box(c).Size(6, 6).Radius(999).Background(dotColor).Shrink(0)
									}
									ui.Text(c, roleLabel).Font("JetBrains Mono").FontSize(12).FontWeight(600).TextColor(p.Ink).Shrink(0)
									if !expanded {
										ui.Text(c, summary).Font("JetBrains Mono").FontSize(12).TextColor(p.Muted).SingleLine().Ellipsis("…").Grow(1)
									}
								})
								if meta != "" {
									ui.Text(c, meta).Font("JetBrains Mono").FontSize(12).TextColor(p.Tertiary).Shrink(0)
								}
								if anchorMeta != "" {
									ui.Text(c, anchorMeta).Font("JetBrains Mono").FontSize(12).TextColor(p.Tertiary).Shrink(0)
								}
							})
							if expanded {
								ui.Column(c).FillWidth().Gap(6).Padding(8, 2, 2, 20).BorderWidth(0.5, 0, 0, 0).BorderColor(p.Border).Children(func() {
									if a.threadStepLoading[st.ID] {
										ui.Text(c, "Loading full output…").FontSize(12).TextColor(p.Muted)
									} else if errTxt := a.threadStepErr[st.ID]; errTxt != "" {
										ui.Text(c, "Unable to load full output: "+errTxt).FontSize(12).TextColor(p.Danger)
									}
									if st.Role == "tool_call" {
										if pairs, ok := parseToolCallArgs(st.ToolName, displayBody); ok {
											for _, kv := range pairs {
												ui.Column(c).FillWidth().Gap(4).Children(func() {
													ui.Text(c, kv[0]).Font("JetBrains Mono").FontSize(12).TextColor(p.Tertiary)
													if kv[0] == "edits" && renderEditDiffs(c, p, kv[1]) {
														return
													}
													val := kv[1]
													if len(val) > 1200 {
														val = val[:1200] + "…"
													}
													switch detectOutputFormat(val) {
													case outputJSON, outputDiff, outputMarkdown, outputLog:
														renderRichOutput(c, p, val)
													default:
														ui.Text(c, val).Font("JetBrains Mono").FontSize(12).LineHeight(1.4).TextColor(p.Ink).Selectable()
													}
												})
											}
											return
										}
									}
									body := displayBody
									if len(body) > 16000 {
										body = body[:16000] + "\n… (truncated at 16 KiB)"
									}
									renderRichOutput(c, p, body)
								})
							}
						})

					default:
						ui.Column(c.Key("step-"+st.ID)).FillWidth().Padding(4, 2, 10, 2).Gap(8).Children(func() {
							ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
								ui.Row(c).AlignItems(ui.Center).Gap(7).Children(func() {
									components.Icon(c, connectorIcon(t.SourceKind)).Size(13, 13).TextColor(p.Muted)
									ui.Text(c, "Assistant").FontSize(12).FontWeight(500).TextColor(p.Muted)
								})
								if anchorMeta != "" {
									ui.Text(c, anchorMeta).Font("JetBrains Mono").FontSize(12).TextColor(p.Tertiary)
								}
							})
							renderMarkdown(c, p, st.Body)
						})
					}
					if a.threadShowProv && st.ProjectionID != "" {
						ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
							components.Icon(c, lucide.Link()).Size(14, 14).TextColor(p.LayerM0)
							ui.Text(c, st.ProjectionID).FontSize(12).TextColor(p.Muted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…").Selectable()
							quietButton(c, p, lucide.GitGraph(), fmt.Sprintf("Trace step %d", st.Step), func() {
								a.openGraphNode(store.ExecutionNodeID(t.SessionID, st.ID))
							})
						})
					}
				})
			}).Grow(1).FillWidth().MinHeight(0).Padding(22, 34, 36, 34).Gap(16)

			if list.Submitted() && a.threadSelectedRow >= 0 && a.threadSelectedRow < len(visibleRows) {
				sel := visibleRows[a.threadSelectedRow].step
				if sel.Role == "tool_call" || sel.Role == "tool_return" {
					a.toggleThreadToolStep(sel)
				}
			}
		})
	})
}

func (a *application) renderInlineSkillStrip(c *ui.Context, p deskColors, stepID string, idx int, sk store.InlineSkill, anchorMeta string) {
	stripKey := fmt.Sprintf("step-%s-skill-%d", stepID, idx)
	expanded := a.expandedTools[stripKey]
	summary, meta := summarizeInlineSkill(sk)
	headerSummary := summary
	if expanded && strings.TrimSpace(sk.Name) != "" {
		headerSummary = strings.TrimSpace(sk.Name)
	}
	chev := lucide.ChevronRight()
	if expanded {
		chev = lucide.ChevronDown()
	}
	ui.Column(c.Key(stripKey)).FillWidth().Padding(8, 12).Gap(6).Radius(10).
		Background(p.ToolSurface).Border(1, p.Border).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).
			Cursor(ui.CursorPointer).OnClick(func() {
			a.expandedTools[stripKey] = !a.expandedTools[stripKey]
		}).Children(func() {
			ui.Row(c).AlignItems(ui.Center).Gap(7).MinWidth(0).Grow(1).Children(func() {
				components.Icon(c, chev).Size(13, 13).TextColor(p.Tertiary)
				ui.Box(c).Size(6, 6).Radius(999).Background(p.LayerE).Shrink(0)
				ui.Text(c, "skill").Font("JetBrains Mono").FontSize(12).FontWeight(600).TextColor(p.Ink).Shrink(0)
				ui.Text(c, headerSummary).Font("JetBrains Mono").FontSize(12).TextColor(p.Muted).SingleLine().Ellipsis("…").Grow(1)
			})
			if meta != "" {
				ui.Text(c, meta).Font("JetBrains Mono").FontSize(12).TextColor(p.Tertiary).Shrink(0)
			}
			if anchorMeta != "" {
				ui.Text(c, anchorMeta).Font("JetBrains Mono").FontSize(12).TextColor(p.Tertiary).Shrink(0)
			}
		})
		if expanded {
			ui.Column(c).FillWidth().Gap(6).Padding(8, 2, 2, 20).BorderWidth(0.5, 0, 0, 0).BorderColor(p.Border).Children(func() {
				name := strings.TrimSpace(sk.Name)
				if name != "" {
					ui.Column(c).FillWidth().Gap(2).Children(func() {
						ui.Text(c, "name").Font("JetBrains Mono").FontSize(12).TextColor(p.Tertiary)
						ui.Text(c, name).Font("JetBrains Mono").FontSize(12).LineHeight(1.4).TextColor(p.Ink).Selectable()
					})
				}
				if loc := store.ShortenHomePath(sk.Location); loc != "" {
					ui.Column(c).FillWidth().Gap(2).Children(func() {
						ui.Text(c, "location").Font("JetBrains Mono").FontSize(12).TextColor(p.Tertiary)
						ui.Text(c, loc).Font("JetBrains Mono").FontSize(12).LineHeight(1.4).TextColor(p.Ink).Selectable()
					})
				}
				body := strings.TrimSpace(sk.Content)
				if body != "" {
					if len(body) > 16000 {
						body = body[:16000] + "\n… (truncated at 16 KiB)"
					}
					ui.Text(c, body).Font("JetBrains Mono").FontSize(12).LineHeight(1.45).TextColor(p.Muted).Selectable()
				}
			})
		}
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
		return "Just now"
	case d < 2*time.Minute:
		return "1 minute ago"
	case d < time.Hour:
		return fmt.Sprintf("%d minutes ago", int(d.Minutes()))
	case d < 2*time.Hour:
		return "1 hour ago"
	case d < 24*time.Hour:
		return fmt.Sprintf("%d hours ago", int(d.Hours()))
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

func (a *application) renderThreadSmashTraceStrip(c *ui.Context, p deskColors, stepSmashCalls int) {
	agentKey := ""
	wsFallback := ""
	if a.selectedThread != nil {
		agentKey = a.selectedThread.SourceKind
		wsFallback = a.selectedThread.Workspace
	}

	ui.Column(c).FillWidth().Padding(12, 16).Gap(10).Radius(14).
		Background(p.Card).Border(1, p.Border).Children(func() {
		// Masking-style Route Header: [Agent] ───▸ [SmashMem Gate]
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(10).Children(func() {
			ui.Row(c).Wrap().AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Row(c).Size(22, 22).Radius(11).Background(p.Well).Border(1, p.Border).Center().Shrink(0).Children(func() {
					components.Icon(c, connectorIcon(agentKey)).Size(12, 12).TextColor(p.Ink)
				})
				if agentKey != "" {
					ui.Text(c, agentKey).FontSize(12.5).FontWeight(600).TextColor(p.Ink)
				}
				ui.Box(c).Width(22).Height(1).Background(p.Ok.Alpha(0.55))
				ui.Row(c).Size(22, 22).Radius(11).Background(p.Card).Border(1, p.Ok.Mix(p.Border, 0.35)).Center().Shrink(0).Children(func() {
					components.Icon(c, smashBrandSVG).Size(12, 12).TextColor(p.Ok)
				})
				ui.Text(c, "SmashMem calls in this trace").FontSize(12.5).FontWeight(600).TextColor(p.Ink)
				if stepSmashCalls > 0 {
					ui.Text(c, fmt.Sprintf("· %d in Layer-E transcript", stepSmashCalls)).FontSize(11.5).TextColor(p.Muted)
				}
			})
			quietButton(c, p, nil, "Open Memory Flow", func() { a.selectPage(pageAgents) })
		})

		// Connected 4-Stage Trace Pipeline Rows
		var rows []store.AgentHit
		if len(a.threadSmashHits) > 0 {
			limit := min(len(a.threadSmashHits), 3)
			rows = a.threadSmashHits[:limit]
		} else {
			for _, st := range a.threadSteps {
				if st.Role == "tool_call" && store.IsSmashMemToolCall(st.ToolName, st.Body) {
					rows = append(rows, store.AgentHit{
						ID:        int64(st.Step),
						Agent:     agentKey,
						Transport: "layer-e",
						Action:    st.ToolName,
						Workspace: wsFallback,
						Query:     formatToolSummary(st.ToolName, st.Body),
						Outcome:   "hit",
						Lane:      "verified",
					})
					if len(rows) >= 3 {
						break
					}
				}
			}
		}

		for idx, h := range rows {
			idx, h := idx, h
			wsText := shortWorkspaceName(h.Workspace)
			if wsText == "" {
				wsText = shortWorkspaceName(wsFallback)
			}
			if wsText == "" {
				wsText = "Workspace scoped"
			}
			callSub := h.Action
			if strings.TrimSpace(h.Query) != "" {
				callSub = h.Action + " · " + h.Query
			}
			timePrefix := ""
			if !h.CreatedAt.IsZero() {
				timePrefix = h.CreatedAt.Local().Format("15:04:05") + " · "
			}
			metricText := "Recorded in E"
			if h.PayloadBytes > 0 || h.DurationMs > 0 {
				metricText = fmt.Sprintf("%s · %.1f ms", formatCompactBytes(h.PayloadBytes), h.DurationMs)
			}

			pipe := ui.Row(c.Key(fmt.Sprintf("th-pipe-%d-%d", idx, h.ID))).FillWidth().AlignItems(ui.Start).Gap(10).
				Padding(10, 2, 2, 2).BorderWidth(1, 0, 0, 0).BorderColor(p.Border)
			pipe.Children(func() {
				// Stage 1: Tool Call
				ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
						ui.Row(c).Size(19, 19).Radius(10).Background(p.Card).Border(1, p.BorderStrong).Center().Shrink(0).Children(func() {
							ui.Text(c, "1").Font("JetBrains Mono").FontSize(10).FontWeight(600).TextColor(p.Ink)
						})
						ui.Box(c).Grow(1).Height(1).Background(p.BorderStrong)
					})
					ui.Text(c, timePrefix+strings.ToUpper(h.Transport)).Font("JetBrains Mono").FontSize(10.5).TextColor(p.Muted).SingleLine().Ellipsis("…")
					ui.Text(c, callSub).Font("JetBrains Mono").FontSize(11.5).FontWeight(600).TextColor(p.Ink).SingleLine().Ellipsis("…")
				})

				// Stage 2: Workspace Gate
				ui.Column(c).Width(156).Shrink(0).Gap(4).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
						ui.Row(c).Size(19, 19).Radius(10).Background(p.Card).Border(1, p.BorderStrong).Center().Shrink(0).Children(func() {
							ui.Text(c, "2").Font("JetBrains Mono").FontSize(10).FontWeight(600).TextColor(p.Ink)
						})
						ui.Box(c).Grow(1).Height(1).Background(p.BorderStrong)
					})
					ui.Text(c, "Workspace Gate").FontSize(11).FontWeight(600).TextColor(p.Ink).SingleLine()
					ui.Text(c, wsText).Font("JetBrains Mono").FontSize(11).TextColor(p.Muted).SingleLine().Ellipsis("…")
				})

				// Stage 3: Cl_T / M0 Gate + Clickable Memory Chips
				gateCol := p.Ok
				if len(h.WithheldDocs) > 0 || h.Outcome == "withheld" || h.Outcome == "blocked" {
					gateCol = p.Danger
				} else if h.Outcome == "empty" {
					gateCol = p.Muted
				}
				gateBorder := gateCol.Alpha(0.6)
				ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
						ui.Row(c).Size(19, 19).Radius(10).Background(p.Card).Border(1, gateBorder).Center().Shrink(0).Children(func() {
							ui.Text(c, "3").Font("JetBrains Mono").FontSize(10).FontWeight(600).TextColor(gateCol)
						})
						ui.Box(c).Grow(1).Height(1).Background(p.BorderStrong)
					})
					ui.Text(c, "Cl_T / M0 Gate").FontSize(11).FontWeight(600).TextColor(p.Ink).SingleLine()
					ui.Row(c).Wrap().AlignItems(ui.Center).Gap(5).Children(func() {
						for _, wd := range h.WithheldDocs {
							softTag(c, p, "danger", "withheld "+wd)
						}
						for _, md := range h.MatchedDocs {
							md := md
							if strings.HasPrefix(md, "mem-") {
								chip := ui.Row(c.Key("jump-"+md)).Height(20).Padding(0, 8).Radius(8).
									Background(p.Selected).Border(1, p.Ok.Alpha(0.4)).AlignItems(ui.Center).Cursor(ui.CursorPointer).
									OnClick(func() { a.openMemoryByDoc(md) })
								chip.Children(func() {
									ui.Text(c, md).Font("JetBrains Mono").FontSize(11).FontWeight(600).TextColor(p.Ink)
								})
							} else {
								softTag(c, p, "ok", md)
							}
						}
						if len(h.WithheldDocs) == 0 && len(h.MatchedDocs) == 0 {
							tagKind := "ok"
							if h.Outcome == "withheld" || h.Outcome == "blocked" {
								tagKind = "danger"
							} else if h.Outcome == "empty" {
								tagKind = "neutral"
							}
							softTag(c, p, tagKind, agentStageShort(h))
						}
					})
				})

				// Stage 4: Delivered Payload & Latency
				ui.Column(c).Width(134).Shrink(0).Gap(4).Children(func() {
					ui.Row(c).Size(19, 19).Radius(10).Background(p.Card).Border(1, p.BorderStrong).Center().Shrink(0).Children(func() {
						ui.Text(c, "4").Font("JetBrains Mono").FontSize(10).FontWeight(600).TextColor(p.Ink)
					})
					ui.Text(c, "Delivered").FontSize(11).FontWeight(600).TextColor(p.Ink).SingleLine()
					ui.Text(c, metricText).Font("JetBrains Mono").FontSize(11).TextColor(p.Muted).SingleLine()
				})
			})
		}
	})
}

// Write Guard — calm editorial SMASH pledge-guard & W↑ posture + labelled verifier.
func (a *application) viewGuard(c *ui.Context, p deskColors) {
	components.ScrollView(c, components.ScrollViewOptions{}).Fill().Children(func() {
		ui.Column(c).FillWidth().Padding(50, 32).AlignItems(ui.Center).Children(func() {
			ui.Column(c).FillWidth().MaxWidth(860).Gap(22).Children(func() {
				ui.Column(c).Gap(6).Children(func() {
					pageTitle(c, p, "Write Guard")
					ui.Text(c, "Simulate a write against current memory dependencies. This check never runs the tool.").FontSize(13.5).TextColor(p.Muted)
				})

				ui.Text(c, fmt.Sprintf("%d active memories · %d with verified dependencies", a.status.Stats.MemoriesD, a.status.Stats.ClosureVisibleD)).FontSize(14).TextColor(p.Muted)
				// Labelled Tool-Call Evaluator Card
				surface(c, p).Padding(22, 24).Gap(14).Children(func() {
					ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
						ui.Text(c, "Tool call").FontSize(14).FontWeight(600).TextColor(p.Ink)
						ui.Row(c).Gap(6).Children(func() {
							quietButton(c, p, nil, "restore_snapshot db1", func() {
								a.guardToolInput = "restore_snapshot"
								a.guardArgInput = "cluster=db1"
								a.guardIdentInput = "cluster"
								a.runGuardCheckAction()
							})
							quietButton(c, p, nil, "deploy_service prod", func() {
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
							components.TextBox(c, &a.guardToolInput, components.TextBoxOptions{}).Placeholder("restore_snapshot").FillWidth().OnChange(a.resetGuard)
						})
						ui.Column(c).Grow(1).Gap(5).Children(func() {
							ui.Text(c, "Arguments (k=v)").FontSize(12).FontWeight(500).TextColor(p.Muted)
							components.TextBox(c, &a.guardArgInput, components.TextBoxOptions{}).Label("Guard arguments").Placeholder("cluster=db1").FillWidth().OnChange(a.resetGuard)
						})
						ui.Column(c).Width(160).Gap(5).Children(func() {
							ui.Text(c, "Identity keys").FontSize(12).FontWeight(500).TextColor(p.Muted)
							components.TextBox(c, &a.guardIdentInput, components.TextBoxOptions{}).Placeholder("cluster").FillWidth().OnChange(a.resetGuard)
						})
					})
					ui.Row(c).FillWidth().Justify(ui.End).Padding(4, 0, 0, 0).Children(func() {
						if a.guardChecking {
							ui.Text(c, "Checking…").TextColor(p.Muted)
						}
						primaryButton(c, p, "Evaluate Write Guard", a.runGuardCheckAction).Disabled(a.guardChecking)
					})
				})

				if a.guardResult != nil {
					res := a.guardResult
					surface(c, p).Padding(20, 22).Children(func() {
						ui.Row(c).AlignItems(ui.Center).Gap(10).Children(func() {
							if res.Allowed {
								softTag(c, p, "ok", "ALLOWED")
							} else {
								softTag(c, p, "danger", "BLOCKED")
							}
							ui.Text(c, fmt.Sprintf("Checked %d active memories · %d withheld · %d blocks",
								res.Checked, len(res.Withheld), len(res.Blocks))).FontSize(13.5).TextColor(p.Ink)
						})
						for _, blk := range res.Blocks {
							ui.Text(c, fmt.Sprintf("Call #%d blocked by triggers: %s", blk.Call, strings.Join(blk.Triggers, ", "))).
								Font("JetBrains Mono").FontSize(12).TextColor(p.Danger).Selectable()
						}
						for _, wid := range res.Withheld {
							ui.Text(c, "Withheld memory · "+wid).Font("JetBrains Mono").FontSize(12).TextColor(p.Warn)
						}
					})
				}
			})
		})
	})
}

// API & MCP Inspector — calm monochrome grouped route list + Try-It + Live Audit.
func (a *application) viewAPIInspector(c *ui.Context, p deskColors) {
	ui.Row(c).Fill().MinWidth(0).MinHeight(0).AlignItems(ui.Stretch).Children(func() {
		// Left grouped OpenAPI 3.1 route directory (matching AI Models & Connectors card craft)
		ui.Column(c).Width(356).FillHeight().MinHeight(0).Padding(50, 16, 16, 20).Gap(12).
			Background(p.Sidebar).BorderWidth(0, 0.5, 0, 0).BorderColor(p.Border).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.End).Justify(ui.SpaceBetween).Children(func() {
				pageTitle(c, p, "API & MCP").FontSize(36)
				quietButton(c, p, lucide.ExternalLink(), "View Docs", func() { openURL(a.apiURL + "/docs") })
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
				ui.Column(c).FillWidth().Radius(14).Background(p.Card).Border(1, p.Border).Children(func() {
					for idx, ep := range filtered {
						ep := ep
						active := a.apiMethod == ep.Method && a.apiPathInput == ep.Path
						rowBG := ui.Transparent
						if active {
							rowBG = p.Selected
						}
						topB := float32(0)
						if idx > 0 {
							topB = 0.5
						}
						ui.Column(c.Key(ep.Method+"-"+ep.Path)).FillWidth().Padding(10, 14).Gap(3).
							Background(rowBG).BorderWidth(topB, 0, 0, 0).BorderColor(p.Border).
							Cursor(ui.CursorPointer).OnClick(func() {
							a.resetAPIResponse()
							a.apiBodyInput = ""
							a.apiMethod = ep.Method
							a.apiPathInput = ep.Path
						}).Children(func() {
							ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
								softTag(c, p, methodTagKind(ep.Method), ep.Method)
								ui.Text(c, ep.Path).Font("JetBrains Mono").FontSize(12).FontWeight(500).TextColor(p.Ink).SingleLine().Ellipsis("…")
							})
							ui.Text(c, ep.Summary).FontSize(12).TextColor(p.Muted).SingleLine().Ellipsis("…")
						})
					}
				})
			})
		})

		// Right Interactive Runner + Live Audit Log
		components.ScrollView(c, components.ScrollViewOptions{}).Grow(1).FillHeight().MinWidth(0).Children(func() {
			ui.Column(c).FillWidth().Padding(50, 20).Gap(16).Children(func() {
				surface(c, p).Padding(18, 20).Gap(12).Children(func() {
					ui.Row(c).FillWidth().Wrap().AlignItems(ui.Center).Gap(6).Children(func() {
						for _, m := range []string{"GET", "POST", "PUT", "DELETE"} {
							m := m
							pillTab(c, p, m, a.apiMethod == m, func() { a.resetAPIResponse(); a.apiMethod = m })
						}
						components.TextBox(c, &a.apiPathInput, components.TextBoxOptions{}).Placeholder("/status").MinWidth(164).Grow(1).OnChange(a.resetAPIResponse)
						primaryButton(c, p, "Send", a.sendAPIInspectorRequest)
					})
					components.TextBox(c, &a.apiBodyInput, components.TextBoxOptions{}).Placeholder("Optional JSON body for POST/PUT").FillWidth().OnChange(a.resetAPIResponse)
				})

				if a.apiResponse != "" {
					ui.Column(c).FillWidth().Padding(14, 16).Gap(6).Radius(12).
						Background(p.ToolSurface).Border(1, p.Border).Children(func() {
						ui.Text(c, "Response").FontSize(12).FontWeight(500).TextColor(p.Muted)
						ui.Text(c, a.apiResponse).Font("JetBrains Mono").FontSize(12).TextColor(p.Ink).Selectable()
					})
				}

				surface(c, p).Padding(18, 20).Gap(12).Children(func() {
					ui.Row(c).FillWidth().Wrap().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
						ui.Row(c).AlignItems(ui.Center).Gap(8).Wrap().Children(func() {
							ui.Text(c, "Closure SQL").FontSize(13.5).FontWeight(600).TextColor(p.Ink)
							softTag(c, p, "neutral", "v_active_d / v_visible_m0")
						})
						ui.Text(c, "REPEATABLE READ READ ONLY · smash_closure_reader").Font("JetBrains Mono").FontSize(11.5).TextColor(p.Tertiary)
					})
					ui.Row(c).FillWidth().Wrap().AlignItems(ui.Center).Gap(8).Children(func() {
						components.TextBox(c, &a.closureSQLInput, components.TextBoxOptions{}).
							Label("Closure SQL query").Placeholder("SELECT ... FROM v_active_d LIMIT 10").MinWidth(220).Grow(1).OnChange(func() {
							if a.closureSQLError != "" {
								a.closureSQLError = ""
							}
						})
						primaryButton(c, p, "Run SQL", a.runClosureSQL).Disabled(a.closureSQLRunning)
					})
					if a.closureSQLRunning {
						ui.Text(c, "Running query…").FontSize(12).TextColor(p.Muted)
					}
					if a.closureSQLError != "" {
						ui.Column(c).FillWidth().Padding(12, 14).Gap(6).Radius(12).
							Background(p.ToolSurface).Border(1, p.Danger.Alpha(0.45)).Children(func() {
							ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
								softTag(c, p, "danger", "Rejected")
								ui.Text(c, "Query blocked by least-privilege closure SQL validator").FontSize(12).TextColor(p.Muted)
							})
							ui.Text(c, a.closureSQLError).Font("JetBrains Mono").FontSize(12).TextColor(p.Danger).Selectable()
						})
					} else if a.closureSQLOutput != "" {
						ui.Column(c).FillWidth().Padding(12, 14).Gap(6).Radius(12).
							Background(p.ToolSurface).Border(1, p.Border).Children(func() {
							ui.Row(c).FillWidth().Wrap().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(6).Children(func() {
								softTag(c, p, "ok", "Read-only result")
								ui.Text(c, "REPEATABLE READ READ ONLY · smash_closure_reader").Font("JetBrains Mono").FontSize(11).TextColor(p.Tertiary)
							})
							ui.Text(c, a.closureSQLOutput).Font("JetBrains Mono").FontSize(12).LineHeight(1.45).TextColor(p.Ink).Selectable()
						})
					}
				})

				ui.Column(c).FillWidth().Radius(14).Background(p.Card).Border(1, p.Border).Children(func() {
					ui.Row(c).FillWidth().Padding(14, 18).Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
						ui.Text(c, fmt.Sprintf("Request history (%d)", len(a.auditLogs))).FontSize(13.5).FontWeight(600).TextColor(p.Ink)
						quietButton(c, p, lucide.RefreshCw(), "Refresh", a.refreshCurrentPage)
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
								ui.Text(c, entry.Path).Font("JetBrains Mono").FontSize(12).TextColor(p.Ink).SingleLine().Ellipsis("…").Grow(1)
							})
							ui.Row(c).AlignItems(ui.Center).Gap(8).Shrink(0).Children(func() {
								softTag(c, p, stKind, fmt.Sprintf("%d", entry.StatusCode))
								ui.Text(c, fmt.Sprintf("%.1f ms", entry.DurationMs)).Font("JetBrains Mono").FontSize(12).TextColor(p.Tertiary)
							})
						})
					}
				})
			})
		})
	})
}

func (a *application) viewSettings(c *ui.Context, p deskColors) {
	readingPage(c.Key(a.settingsTab), func() {
		switch a.settingsTab {
		case settingsConnectors:
			a.renderSettingsConnectors(c, p)
		case settingsAIModels:
			a.renderSettingsAIModels(c, p)
		case settingsUsage:
			a.renderSettingsUsage(c, p)
		case settingsSync:
			a.renderSettingsSync(c, p)
		case settingsExtensions:
			a.renderSettingsExtensions(c, p)
		case settingsData:
			a.renderSettingsData(c, p)
		case settingsAPIDocs:
			pageTitle(c, p, "API & Docs")
			ui.Text(c, a.apiURL+"/openapi.json").TextColor(p.Muted).Selectable()
			ui.Row(c).Gap(8).Children(func() {
				primaryButton(c, p, "Open API Inspector", func() { a.selectPage(pageAPI) })
				quietButton(c, p, lucide.ExternalLink(), "View Docs", func() { openURL(a.apiURL + "/docs") })
			})
		default:
			a.renderSettingsGeneral(c, p)
		}
	})
}

func (a *application) renderSettingsConnectors(c *ui.Context, p deskColors) {
	ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
		ui.Column(c).Gap(6).Children(func() {
			pageTitle(c, p, "Connectors")
			ui.Text(c, "Connect AI tools and import local sessions.").FontSize(13.5).TextColor(p.Muted)
		})
		ui.Row(c).AlignItems(ui.Center).Gap(5).Cursor(ui.CursorPointer).OnClick(func() { openURL(a.apiURL + "/docs") }).Children(func() {
			ui.Text(c, "View Docs").FontSize(13).TextColor(p.Muted)
			components.Icon(c, lucide.ExternalLink()).Size(13, 13).TextColor(p.Muted)
		})
	})

	// Connector filters
	ui.Row(c).Gap(6).Children(func() {
		for _, tab := range []string{"AI Tools", "MCP", "API Explorer"} {
			tab := tab
			pillTab(c, p, tab, a.connectorTab == tab, func() { a.connectorTab = tab })
		}
	})

	if a.connectorTab == "MCP" {
		surface(c, p).Padding(20, 22).Children(func() {
			ui.Text(c, "MCP Server Configuration").FontSize(14).FontWeight(600).TextColor(p.Ink)
			ui.Text(c, "Stdio command: smashmem mcp").FontSize(13).TextColor(p.Ink).Selectable()
			ui.Text(c, "Streamable HTTP endpoint: "+a.apiURL+"/mcp").FontSize(13).TextColor(p.Ink).Selectable()
			ui.Text(c, "Tools include memory_search, graph_closure, guard_check and thread_list.").FontSize(12.5).TextColor(p.Muted)
		})
		return
	}
	if a.connectorTab == "API Explorer" {
		surface(c, p).Padding(20, 22).Children(func() {
			ui.Text(c, "Local REST & OpenAPI 3.1").FontSize(14).FontWeight(600).TextColor(p.Ink)
			ui.Text(c, "Interactive Explorer: "+a.apiURL+"/docs").FontSize(13).TextColor(p.Ink).Selectable()
			ui.Text(c, "OpenAPI 3.1 Schema: "+a.apiURL+"/openapi.json").FontSize(13).TextColor(p.Ink).Selectable()
			ui.Row(c).Gap(8).Padding(6, 0, 0, 0).Children(func() {
				primaryButton(c, p, "Open /docs in Browser", func() { openURL(a.apiURL + "/docs") })
				quietButton(c, p, lucide.Terminal(), "Open API Inspector", func() { a.selectPage(pageAPI) })
			})
		})
		return
	}

	ui.Row(c).Width(240).Children(func() {
		components.TextBox(c, &a.connectorQuery, components.TextBoxOptions{LeadingIcon: lucide.Search()}).
			Placeholder("Search tools").Radius(999)
	})

	ui.Text(c, "Connect on this device").FontSize(14).FontWeight(600).TextColor(p.Ink)

	// Grouped rounded card of all 4 local coding agent connectors (Pi, Codex, Claude Code, Google Antigravity)
	type connRow struct {
		key   string
		name  string
		badge string
		path  string
		count int
	}
	rows := []connRow{
		{"pi", "Pi Coding Agent", "JSONL", a.cfgView.Sources.PiDir, a.status.Stats.ThreadsBySource["pi"]},
		{"codex", "OpenAI Codex", "JSONL + zstd", a.cfgView.Sources.CodexDir, a.status.Stats.ThreadsBySource["codex"]},
		{"claude", "Claude Code", "JSONL", a.cfgView.Sources.ClaudeDir, a.status.Stats.ThreadsBySource["claude"]},
		{"agy", "Google Antigravity (agy)", "SQLite", a.cfgView.Sources.AgyDir, a.status.Stats.ThreadsBySource["agy"]},
		{"atif", "Harbor ATIF-v1.8", "ATIF JSON / Tree-JSONL", a.cfgView.Sources.AtifDir, a.status.Stats.ThreadsBySource["atif"]},
	}
	q := strings.ToLower(strings.TrimSpace(a.connectorQuery))

	ui.Column(c).FillWidth().Radius(14).Background(p.Card).Border(1, p.Border).Children(func() {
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
				ui.Row(c).FillWidth().Wrap().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(10).Wrap().Children(func() {
						ui.Row(c).Size(26, 26).Radius(7).Background(p.Well).Border(1, p.Border).
							AlignItems(ui.Center).Justify(ui.Center).Shrink(0).Children(func() {
							components.Icon(c, connectorIcon(r.key)).Size(15, 15).TextColor(p.Ink)
						})
						ui.Text(c, r.name).FontSize(14).FontWeight(500).TextColor(p.Ink)
						softTag(c, p, "neutral", r.badge)
						softTag(c, p, "ok", fmt.Sprintf("%d synced", r.count))
					})
					ui.Text(c, r.path).FontSize(12).TextColor(p.Tertiary).SingleLine().Ellipsis("…").MinWidth(0)
				})
				ui.Row(c).Gap(8).Children(func() {
					quietButton(c, p, lucide.Download(), "Sync sessions", func() { a.runImport(r.key) })
					quietButton(c, p, lucide.MessageSquare(), "Browse sessions", func() {
						a.threadFilter = r.key
						a.threadPage, a.threadListSearch = 0, ""
						a.selectPage(pageThreads)
					})
				})
			})
		}
	})
}

func (a *application) renderSettingsAIModels(c *ui.Context, p deskColors) {
	ui.Row(c).FillWidth().AlignItems(ui.End).Justify(ui.SpaceBetween).Gap(12).Children(func() {
		ui.Column(c).Gap(6).Children(func() {
			pageTitle(c, p, "AI Models")
			ui.Text(c, "Choose a model for questions, session distillation and link suggestions.").FontSize(13.5).TextColor(p.Muted)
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
		surface(c, p).Padding(22, 24).Gap(12).Children(func() {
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
				primaryButton(c, p, "Use Offline Mode", func() {
					in := config.LLMConfig{Enabled: false, Provider: a.llmProvider, BaseURL: a.llmBaseInput, Model: a.llmModelInput, APIKey: a.llmKeyInput}
					a.submitAction("PUT", "/api/v1/config/llm", in, nil, func() { a.llmEnabled = false; a.noticeMsg = "Offline mode enabled"; a.refreshAll() })
				})
			})
		})
		return

	case "OpenAI-Compatible":
		surface(c, p).Padding(22, 24).Gap(14).Children(func() {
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
				components.TextBox(c, &a.llmKeyInput, components.TextBoxOptions{}).Password().Placeholder("sk-... (optional for localhost)").FillWidth()
			})
			ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Padding(4, 0, 0, 0).Children(func() {
				quietButton(c, p, lucide.RefreshCw(), "Test Connection", a.testLLMConnection)
				primaryButton(c, p, "Save Provider", func() {
					in := config.LLMConfig{
						Enabled:  true,
						Provider: "openai",
						BaseURL:  strings.TrimSpace(a.llmBaseInput),
						Model:    strings.TrimSpace(a.llmModelInput),
						APIKey:   strings.TrimSpace(a.llmKeyInput),
					}
					a.submitAction("PUT", "/api/v1/config/llm", in, nil, func() {
						a.llmEnabled = true
						a.llmProvider = in.Provider
						a.noticeMsg = "Model provider saved"
						a.refreshAll()
					})
				})
			})
		})
		a.renderAIModelsUsageJumpBar(c, p)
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

	ui.Column(c).FillWidth().Radius(14).Background(p.Card).Border(1, p.Border).Children(func() {
		ui.Row(c).FillWidth().Padding(16, 18).AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(10).Children(func() {
			ui.Row(c).AlignItems(ui.Center).Gap(12).MinWidth(0).Grow(1).Children(func() {
				ui.Row(c).Size(32, 32).Radius(8).Background(p.Well).Border(1, p.Border).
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
				quietButton(c, p, lucide.RefreshCw(), "Test", a.testLLMConnection)
				if !activeMagpie {
					primaryButton(c, p, "Enable Magpie", func() { a.selectMagpieModel(curModelID) })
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

	a.renderAIModelsUsageJumpBar(c, p)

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
		ui.Column(c).FillWidth().Radius(14).Background(p.Card).Border(1, p.Border).Children(func() {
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
						rowBG := ui.Transparent
						if selected {
							rowBG = p.Selected
						}
						ui.Row(c.Key("mp-m-"+mm.ID)).FillWidth().Padding(11, 16).Background(rowBG).
							BorderWidth(topB, 0, 0, 0).BorderColor(p.Border).
							AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(12).
							Cursor(ui.CursorPointer).OnClick(func() { a.selectMagpieModel(mm.ID) }).Children(func() {
							ui.Column(c).Gap(2).MinWidth(0).Grow(1).Children(func() {
								ui.Text(c, mm.DisplayName).FontSize(13.5).FontWeight(weightIf(selected, 600, 400)).TextColor(p.Ink).SingleLine().Ellipsis("…")
								ui.Text(c, mm.ID).FontSize(12).TextColor(p.Tertiary).SingleLine().Ellipsis("…")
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
	a.submitAction("POST", "/api/v1/llm/magpie/connect", map[string]any{"model": modelID}, nil, func() {
		a.llmModelInput = modelID
		a.llmEnabled = true
		a.llmProvider = "magpie"
		a.llmBaseInput = a.magpieStatus.BaseURL
		a.noticeMsg = "Model saved · " + modelID
		a.refreshAll()
	})
}

func parseTokenLimitShorthand(raw string) (int64, error) {
	s := strings.ToLower(strings.TrimSpace(strings.ReplaceAll(raw, ",", "")))
	if s == "" || s == "0" || s == "off" || s == "none" {
		return 0, nil
	}
	mult := 1.0
	switch {
	case strings.HasSuffix(s, "k"):
		mult = 1_000
		s = strings.TrimSpace(strings.TrimSuffix(s, "k"))
	case strings.HasSuffix(s, "m"):
		mult = 1_000_000
		s = strings.TrimSpace(strings.TrimSuffix(s, "m"))
	}
	val, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val < 0 || val*mult > float64(math.MaxInt64/2) {
		return 0, fmt.Errorf("enter a positive token count such as 500k or 2000000")
	}
	return int64(val * mult), nil
}

func (a *application) syncLLMLimitInputs(lim config.LLMLimitsConfig) {
	norm := lim.Normalize()
	if !norm.PeriodicActive() {
		a.llmLimitWindow = "off"
	} else {
		a.llmLimitWindow = norm.Window
	}
	if norm.MaxTokens > 0 {
		a.llmLimitTokensIn = strconv.FormatInt(norm.MaxTokens, 10)
	} else {
		a.llmLimitTokensIn = ""
	}
	if norm.MaxCostUSD > 0 {
		a.llmLimitCostIn = strconv.FormatFloat(norm.MaxCostUSD, 'f', -1, 64)
	} else {
		a.llmLimitCostIn = ""
	}
	if norm.StopAtWindowPct > 0 {
		a.llmLimitStopPctIn = strconv.Itoa(norm.StopAtWindowPct)
	} else {
		a.llmLimitStopPctIn = ""
	}
	a.llmLimitErr = ""
}

func (a *application) fetchLLMUsage(period string, refresh bool) {
	if period == "" {
		period = "today"
	}
	a.llmUsagePeriod = period
	q := url.Values{}
	q.Set("period", period)
	if refresh {
		q.Set("refresh", "1")
	}
	path := "/api/v1/llm/usage?" + q.Encode()
	go func() {
		var snap llm.UsageSnapshot
		if err := a.getJSON(path, &snap); err == nil {
			a.post(func() { a.llmUsage = snap })
		}
	}()
}

func (a *application) buildCandidateLLMLimits(isMagpieTab, pricedAvail bool) (config.LLMLimitsConfig, error) {
	win := a.llmLimitWindow
	if win == "" {
		win = "off"
	}
	var tok int64
	var usd float64
	if win != "off" {
		var err error
		tok, err = parseTokenLimitShorthand(a.llmLimitTokensIn)
		if err != nil {
			return config.LLMLimitsConfig{}, err
		}
		if pricedAvail && strings.TrimSpace(a.llmLimitCostIn) != "" {
			cleanCost := strings.TrimPrefix(strings.TrimSpace(a.llmLimitCostIn), "$")
			v, cerr := strconv.ParseFloat(cleanCost, 64)
			if cerr != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
				return config.LLMLimitsConfig{}, fmt.Errorf("enter a non-negative USD amount such as 2.50")
			}
			usd = v
		}
	}
	stopPct := a.cfgView.LLM.Limits.StopAtWindowPct
	if isMagpieTab {
		rawPct := strings.TrimSuffix(strings.TrimSpace(a.llmLimitStopPctIn), "%")
		if rawPct == "" || rawPct == "0" {
			stopPct = 0
		} else {
			v, perr := strconv.Atoi(rawPct)
			if perr != nil || v < 0 || v > 100 {
				return config.LLMLimitsConfig{}, fmt.Errorf("enter a subscription stop percentage between 1 and 100")
			}
			stopPct = v
		}
	}
	lim := config.LLMLimitsConfig{
		Window:          win,
		MaxTokens:       tok,
		MaxCostUSD:      usd,
		StopAtWindowPct: stopPct,
		QuotaProvider:   a.cfgView.LLM.Limits.QuotaProvider,
	}.Normalize()
	lim.Enabled = (lim.Window != "off" && (lim.MaxTokens > 0 || lim.MaxCostUSD > 0)) || lim.StopAtWindowPct > 0
	return lim, nil
}

func (a *application) llmLimitsDirty(isMagpieTab, pricedAvail bool) bool {
	cand, err := a.buildCandidateLLMLimits(isMagpieTab, pricedAvail)
	if err != nil {
		return true
	}
	cur := a.cfgView.LLM.Limits.Normalize()
	curWin := cur.Window
	if !cur.PeriodicActive() {
		curWin = "off"
	}
	candWin := cand.Window
	if !cand.PeriodicActive() {
		candWin = "off"
	}
	return cand.Enabled != cur.Enabled ||
		candWin != curWin ||
		(candWin != "off" && (cand.MaxTokens != cur.MaxTokens || cand.MaxCostUSD != cur.MaxCostUSD)) ||
		cand.StopAtWindowPct != cur.StopAtWindowPct
}

func (a *application) saveLLMLimits(isMagpieTab, pricedAvail bool) {
	lim, err := a.buildCandidateLLMLimits(isMagpieTab, pricedAvail)
	if err != nil {
		a.llmLimitErr = err.Error()
		return
	}
	a.llmLimitErr = ""
	var out llm.UsageSnapshot
	a.submitAction("PUT", "/api/v1/config/llm/limits", lim, &out, func() {
		a.cfgView.LLM.Limits = lim
		a.llmUsage = out
		a.syncLLMLimitInputs(lim)
		a.noticeMsg = "LLM budget limits saved"
		a.fetchLLMUsage(a.llmUsagePeriod, true)
	})
}

func formatUsageInt(n int64) string {
	s := strconv.FormatInt(max(int64(0), n), 10)
	if len(s) <= 3 {
		return s
	}
	var out []byte
	rem := len(s) % 3
	if rem > 0 {
		out = append(out, s[:rem]...)
		if len(s) > rem {
			out = append(out, ',')
		}
	}
	for i := rem; i < len(s); i += 3 {
		out = append(out, s[i:i+3]...)
		if i+3 < len(s) {
			out = append(out, ',')
		}
	}
	return string(out)
}

func formatCompactUsageInt(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	default:
		return strconv.FormatInt(max(int64(0), n), 10)
	}
}

func pausedGuardrailTag(b llm.BudgetStatus) string {
	if !b.ResetsAt.IsZero() {
		return "Auto-memory paused · resets " + b.ResetsAt.In(time.Local).Format("15:04")
	}
	return "Auto-memory paused"
}

func taskDisplayLabel(task string) string {
	switch task {
	case "distill":
		return "Distill"
	case "links":
		return "Links"
	case "brief":
		return "Brief"
	case "ask":
		return "Ask"
	default:
		return task
	}
}

func (a *application) renderAIModelsUsageJumpBar(c *ui.Context, p deskColors) {
	snap := a.llmUsage
	tot := snap.Totals
	b := snap.Budget

	periodLbl := "Today"
	switch a.llmUsagePeriod {
	case "5h":
		periodLbl = "5h"
	case "7d":
		periodLbl = "7d"
	case "30d":
		periodLbl = "30d"
	}

	summary := fmt.Sprintf("%s · %s tok", periodLbl, formatCompactUsageInt(tot.TotalTokens))
	if tot.CacheReadTokens > 0 || tot.CacheHitPct > 0 {
		summary += fmt.Sprintf(" · %.0f%% KV", tot.CacheHitPct)
	}
	if tot.Priced {
		if tot.CostUSD >= 0.10 {
			summary += fmt.Sprintf(" · $%.2f", tot.CostUSD)
		} else {
			summary += fmt.Sprintf(" · $%.4f", tot.CostUSD)
		}
	}

	ui.Row(c.Key("ai-models-usage-jump")).FillWidth().Padding(10, 16).Radius(12).Background(p.Card).Border(1, p.Border).
		AlignItems(ui.Center).Justify(ui.SpaceBetween).Wrap().Gap(10).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Wrap().Gap(8).MinWidth(0).Children(func() {
			switch {
			case b.Tripped:
				softTag(c, p, "warn", pausedGuardrailTag(b))
			case b.Enabled:
				softTag(c, p, "ok", "Within limit")
			default:
				softTag(c, p, "neutral", "No cap")
			}
			ui.Text(c, summary).Font("JetBrains Mono").FontSize(12).TextColor(p.Muted).SingleLine()
		})
		quietButton(c, p, lucide.Activity(), "View usage", func() {
			a.settingsTab = settingsUsage
			a.fetchLLMUsage(a.llmUsagePeriod, false)
		})
	})
}

func budgetBadgeLabel(b llm.BudgetStatus, backendIsMagpie bool) string {
	if !b.Enabled {
		return "No cap"
	}
	win := strings.ToLower(strings.TrimSpace(b.Window))
	if win == "off" || (b.MaxTokens <= 0 && b.MaxCostUSD <= 0) {
		if backendIsMagpie && b.StopAtWindowPct > 0 {
			return fmt.Sprintf("Stop at %d%%", b.StopAtWindowPct)
		}
		return "No cap"
	}
	switch win {
	case "5h":
		return "5h rolling cap"
	case "week", "7d":
		return "Weekly cap"
	case "month", "30d":
		return "Monthly cap"
	default:
		return "Daily cap"
	}
}

func formatCallsCount(n int64) string {
	if n == 1 {
		return "1 call"
	}
	return fmt.Sprintf("%d calls", n)
}

func meterFillColor(p deskColors, pct float64, tripped bool) ui.Color {
	switch {
	case tripped || pct >= 95:
		return p.Danger
	case pct >= 75:
		return p.Warn
	default:
		return p.Ok
	}
}

func formatUSDCompact(cost float64) string {
	if cost == 0 || cost >= 0.01 {
		return fmt.Sprintf("$%.2f", cost)
	}
	return fmt.Sprintf("$%.4f", cost)
}

func (a *application) renderSettingsUsage(c *ui.Context, p deskColors) {
	snap := a.llmUsage
	tot := snap.Totals
	b := snap.Budget
	backendIsMagpie := strings.EqualFold(strings.TrimSpace(a.llmProvider), "magpie") ||
		strings.Contains(strings.ToLower(a.llmBaseInput), ":3425")
	pricedAvail := backendIsMagpie || b.PricedAvailable
	curPeriod := a.llmUsagePeriod
	if curPeriod == "" {
		curPeriod = "today"
	}
	curModel := strings.TrimSpace(a.llmModelInput)
	if curModel == "" {
		curModel = strings.TrimSpace(snap.Model)
	}

	// 1. Magpie-style Usage Header: Title + Guardrail Status + Period Tabs & Tabular Period Spend
	ui.Row(c).FillWidth().AlignItems(ui.End).Justify(ui.SpaceBetween).Wrap().Gap(12).Children(func() {
		ui.Column(c).Gap(6).MinWidth(0).Children(func() {
			pageTitle(c, p, "Usage & Limits")
			ui.Row(c).AlignItems(ui.Center).Wrap().Gap(8).Children(func() {
				switch {
				case b.Tripped:
					softTag(c, p, "warn", pausedGuardrailTag(b))
				case b.Enabled:
					softTag(c, p, "ok", "Within limit")
				default:
					softTag(c, p, "neutral", "No cap")
				}
				if backendIsMagpie && b.MagpieKeyID != "" {
					softTag(c, p, "neutral", "Dedicated key")
				}
				if curModel != "" {
					ui.Text(c, curModel).Font("JetBrains Mono").FontSize(12).TextColor(p.Muted).SingleLine()
				}
			})
		})

		ui.Column(c).AlignItems(ui.End).Gap(2).Shrink(0).Children(func() {
			if tot.Priced && pricedAvail {
				ui.Text(c, formatUSDCompact(tot.CostUSD)).Font("JetBrains Mono").FontSize(22).FontWeight(600).TextColor(p.Ink)
				srcLbl := "metered spend"
				if backendIsMagpie && snap.Source == "magpie+local" {
					srcLbl = "magpie + local"
				}
				ui.Text(c, srcLbl).Font("JetBrains Mono").FontSize(11.5).TextColor(p.Tertiary)
			} else {
				ui.Text(c, "Unpriced").Font("JetBrains Mono").FontSize(16).FontWeight(500).TextColor(p.Muted)
				ui.Text(c, "token ledger").Font("JetBrains Mono").FontSize(11.5).TextColor(p.Tertiary)
			}
		})
	})

	ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Wrap().Gap(8).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Wrap().Gap(4).Children(func() {
			for _, opt := range []struct{ id, label string }{
				{"5h", "5h"},
				{"today", "Today"},
				{"7d", "7 days"},
				{"30d", "30 days"},
			} {
				opt := opt
				pillTab(c, p, opt.label, curPeriod == opt.id, func() {
					a.fetchLLMUsage(opt.id, false)
				})
			}
		})
		quietButton(c, p, lucide.RefreshCw(), "Refresh", func() {
			a.fetchLLMUsage(curPeriod, true)
		})
	})

	// 2. Allowance Progress-Meter Cards: SmashMem Budget + Active Model's Matched Subscription ONLY
	ui.Row(c).FillWidth().Wrap().AlignItems(ui.Stretch).Gap(12).Children(func() {
		// Left Card: SmashMem Budget
		ui.Column(c.Key("usage-budget-card")).MinWidth(300).Grow(1).Basis(0).Radius(12).
			Background(p.Card).Border(1, p.Border).Padding(14, 16).Gap(10).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
					ui.Text(c, "SmashMem Budget").FontSize(13.5).FontWeight(600).TextColor(p.Ink)
					softTag(c, p, "neutral", budgetBadgeLabel(b, backendIsMagpie))
				})
				quietButton(c, p, lucide.SlidersHorizontal(), "Edit limit", func() {
					a.llmLimitEditOpen = !a.llmLimitEditOpen
				})
			})

			hasTokCap := b.Enabled && b.Window != "off" && b.MaxTokens > 0
			hasCostCap := b.Enabled && b.Window != "off" && b.MaxCostUSD > 0 && pricedAvail
			hasStopCap := backendIsMagpie && b.Enabled && b.StopAtWindowPct > 0

			if !hasTokCap && !hasCostCap && !hasStopCap {
				ui.Text(c, fmt.Sprintf("%s tokens used · no active ceiling", formatCompactUsageInt(tot.TotalTokens))).
					Font("JetBrains Mono").FontSize(12).TextColor(p.Muted)
				ui.Row(c).FillWidth().Height(6).Radius(3).Background(p.Well)
			} else {
				if hasTokCap {
					pct := min(100.0, 100.0*float64(b.UsedTokens)/float64(max(int64(1), b.MaxTokens)))
					ui.Column(c).FillWidth().Gap(4).Children(func() {
						ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
							ui.Text(c, fmt.Sprintf("%s / %s tok", formatCompactUsageInt(b.UsedTokens), formatCompactUsageInt(b.MaxTokens))).
								Font("JetBrains Mono").FontSize(12).TextColor(p.Ink)
							meta := fmt.Sprintf("%.0f%%", pct)
							if !b.ResetsAt.IsZero() {
								meta += " · resets " + b.ResetsAt.In(time.Local).Format("15:04")
							}
							ui.Text(c, meta).Font("JetBrains Mono").FontSize(11.5).TextColor(p.Muted)
						})
						ui.Row(c).FillWidth().Height(6).Radius(3).Background(p.Well).Children(func() {
							if pct > 0 {
								ui.Box(c).WidthPercent(float32(max(2.0, pct))).Height(6).Radius(3).
									Background(meterFillColor(p, pct, b.Tripped && b.TripReason == "max_tokens"))
							}
						})
					})
				}
				if hasCostCap {
					pct := min(100.0, 100.0*b.UsedCostUSD/math.Max(0.0001, b.MaxCostUSD))
					ui.Column(c).FillWidth().Gap(4).Children(func() {
						ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
							ui.Text(c, fmt.Sprintf("%s / $%.2f", formatUSDCompact(b.UsedCostUSD), b.MaxCostUSD)).
								Font("JetBrains Mono").FontSize(12).TextColor(p.Ink)
							ui.Text(c, fmt.Sprintf("%.0f%%", pct)).Font("JetBrains Mono").FontSize(11.5).TextColor(p.Muted)
						})
						ui.Row(c).FillWidth().Height(6).Radius(3).Background(p.Well).Children(func() {
							if pct > 0 {
								ui.Box(c).WidthPercent(float32(max(2.0, pct))).Height(6).Radius(3).
									Background(meterFillColor(p, pct, b.Tripped && b.TripReason == "max_cost_usd"))
							}
						})
					})
				}
				if hasStopCap && !hasTokCap && !hasCostCap {
					pct := min(100.0, b.MaxWindowUsedPct)
					ui.Column(c).FillWidth().Gap(4).Children(func() {
						ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
							lbl := fmt.Sprintf("Subscription stop at %d%%", b.StopAtWindowPct)
							if b.ActiveWindowLabel != "" {
								lbl = b.ActiveWindowLabel
							}
							ui.Text(c, lbl).FontSize(12).TextColor(p.Ink)
							ui.Text(c, fmt.Sprintf("%.0f%% / %d%%", pct, b.StopAtWindowPct)).Font("JetBrains Mono").FontSize(11.5).TextColor(p.Muted)
						})
						ui.Row(c).FillWidth().Height(6).Radius(3).Background(p.Well).Children(func() {
							if pct > 0 {
								ui.Box(c).WidthPercent(float32(max(2.0, pct))).Height(6).Radius(3).
									Background(meterFillColor(p, pct, b.Tripped && b.TripReason == "quota_window"))
							}
						})
					})
				}
			}

			if b.Tripped && b.TripMessage != "" {
				ui.Text(c, b.TripMessage).FontSize(12).TextColor(p.Warn)
			}
		})

		// Right Card(s): ONLY the active selected model's matched Magpie subscription card (omitted when none matches)
		if backendIsMagpie && len(snap.Quotas) > 0 {
			for qi, q := range snap.Quotas {
				if qi >= 2 {
					break
				}
				q := q
				ui.Column(c.Key("usage-sub-"+q.Provider+"-"+q.Pin)).MinWidth(270).Grow(1).Basis(0).Radius(12).
					Background(p.Card).Border(1, p.Border).Padding(14, 16).Gap(10).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
						ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
							ui.Text(c, q.Name).FontSize(13.5).FontWeight(600).TextColor(p.Ink)
							if q.Plan != "" {
								softTag(c, p, "neutral", q.Plan)
							} else if q.Provider != "" {
								softTag(c, p, "neutral", q.Provider)
							}
						})
						if b.Enabled && b.StopAtWindowPct > 0 {
							ui.Text(c, fmt.Sprintf("stop %d%%", b.StopAtWindowPct)).Font("JetBrains Mono").FontSize(11.5).TextColor(p.Muted)
						}
					})
					for _, win := range q.Windows {
						pct := max(0.0, min(100.0, win.UsedPct))
						winTripped := b.Enabled && b.StopAtWindowPct > 0 && pct >= float64(b.StopAtWindowPct)
						ui.Column(c.Key("usage-win-" + q.Provider + "-" + win.Name)).FillWidth().Gap(4).Children(func() {
							ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
								ui.Text(c, win.Name).FontSize(12).TextColor(p.Muted)
								meta := fmt.Sprintf("%.0f%% used", pct)
								if !win.ResetsAt.IsZero() {
									meta += " · resets " + win.ResetsAt.In(time.Local).Format("15:04")
								}
								ui.Text(c, meta).Font("JetBrains Mono").FontSize(11.5).TextColor(p.Ink)
							})
							ui.Row(c).FillWidth().Height(6).Radius(3).Background(p.Well).Children(func() {
								if pct > 0 {
									ui.Box(c).WidthPercent(float32(max(2.0, pct))).Height(6).Radius(3).
										Background(meterFillColor(p, pct, winTripped))
								}
							})
						})
					}
				})
			}
		}
	})

	// Collapsible Inline Guardrail Editor (unfolds cleanly when "Edit limit" is toggled)
	if a.llmLimitEditOpen {
		curWin := a.llmLimitWindow
		if curWin == "" {
			curWin = "off"
		}
		ui.Column(c.Key("usage-limit-editor")).FillWidth().Radius(12).Background(p.Card).Border(1, p.Border).
			Padding(14, 16).Gap(10).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Wrap().Gap(8).Children(func() {
				ui.Row(c).AlignItems(ui.Center).Wrap().Gap(4).Children(func() {
					ui.Text(c, "Periodic cap").FontSize(12.5).FontWeight(500).TextColor(p.Ink).Padding(0, 4, 0, 0)
					for _, wopt := range []struct{ id, label string }{
						{"off", "Off"},
						{"5h", "5h cap"},
						{"day", "Daily"},
						{"week", "Weekly"},
						{"month", "Monthly"},
					} {
						wopt := wopt
						pillTab(c, p, wopt.label, curWin == wopt.id, func() {
							a.llmLimitWindow = wopt.id
						})
					}
				})
				if a.llmLimitsDirty(backendIsMagpie, pricedAvail) {
					primaryButton(c, p, "Save Limits", func() { a.saveLLMLimits(backendIsMagpie, pricedAvail) })
				} else {
					quietButton(c, p, nil, "Save Limits", func() { a.saveLLMLimits(backendIsMagpie, pricedAvail) })
				}
			})

			if curWin != "off" || backendIsMagpie {
				ui.Row(c).FillWidth().AlignItems(ui.End).Wrap().Gap(12).Children(func() {
					if curWin != "off" {
						ui.Column(c).Width(168).Gap(4).Children(func() {
							ui.Text(c, "Token limit").FontSize(12).TextColor(p.Muted)
							components.TextBox(c, &a.llmLimitTokensIn, components.TextBoxOptions{}).
								Placeholder("e.g. 500k or 2m").FillWidth()
						})
						if pricedAvail {
							ui.Column(c).Width(152).Gap(4).Children(func() {
								ui.Text(c, "USD limit").FontSize(12).TextColor(p.Muted)
								components.TextBox(c, &a.llmLimitCostIn, components.TextBoxOptions{}).
									Placeholder("e.g. 2.50").FillWidth()
							})
						} else {
							ui.Column(c).Gap(4).Padding(0, 0, 6, 0).Children(func() {
								ui.Text(c, "USD limit").FontSize(12).TextColor(p.Muted)
								ui.Text(c, "Token limit only (unpriced endpoint)").FontSize(12).TextColor(p.Muted)
							})
						}
					}
					if backendIsMagpie {
						ui.Column(c).Width(168).Gap(4).Children(func() {
							ui.Text(c, "Subscription stop %").FontSize(12).TextColor(p.Muted)
							components.TextBox(c, &a.llmLimitStopPctIn, components.TextBoxOptions{}).
								Placeholder("e.g. 80 (0 = off)").FillWidth()
						})
					}
				})
			}

			if a.llmLimitErr != "" {
				ui.Text(c, a.llmLimitErr).FontSize(12).TextColor(p.Danger)
			} else {
				ui.Text(c, "Pauses background distillation and linking without losing queued sessions; manual Ask shows a limit notice.").
					FontSize(12).TextColor(p.Muted)
			}
		})
	}

	// 3. Magpie-native 4-Cell 1px-Hairline KPI Strip (TOKENS | CACHE READ | REASONING | CALLS)
	type kpiCell struct {
		key      string
		val      string
		label    string
		sub      string
		subColor ui.Color
	}
	cacheSub := fmt.Sprintf("hit rate %.1f%%", tot.CacheHitPct)
	if tot.CacheWriteTokens > 0 {
		cacheSub += " · " + formatCompactUsageInt(tot.CacheWriteTokens) + " write"
	}
	cacheSubCol := p.Tertiary
	if tot.CacheReadTokens > 0 && tot.CacheHitPct >= 50 {
		cacheSubCol = p.Ok
	} else if tot.Calls >= 5 && tot.CacheHitPct < 20 && tot.InputTokens > 0 {
		cacheSubCol = p.Danger
	}
	reasonSub := "inside output"
	if tot.OutputTokens > 0 && tot.ReasoningTokens > 0 {
		reasonSub = fmt.Sprintf("inside output (%.0f%%)", min(100.0, 100.0*float64(tot.ReasoningTokens)/float64(tot.OutputTokens)))
	}
	callsSub := fmt.Sprintf("%d failed · %d held", tot.Errors, tot.BudgetBlocked)
	callsSubCol := p.Tertiary
	if tot.Errors > 0 {
		callsSubCol = p.Danger
	} else if tot.BudgetBlocked > 0 {
		callsSubCol = p.Warn
	}

	kpis := []kpiCell{
		{
			key:      "tokens",
			val:      formatCompactUsageInt(tot.TotalTokens),
			label:    "TOKENS",
			sub:      fmt.Sprintf("%s in · %s out", formatCompactUsageInt(tot.InputTokens), formatCompactUsageInt(tot.OutputTokens)),
			subColor: p.Tertiary,
		},
		{
			key:      "cache",
			val:      formatCompactUsageInt(tot.CacheReadTokens),
			label:    "CACHE READ",
			sub:      cacheSub,
			subColor: cacheSubCol,
		},
		{
			key:      "reasoning",
			val:      formatCompactUsageInt(tot.ReasoningTokens),
			label:    "REASONING",
			sub:      reasonSub,
			subColor: p.Tertiary,
		},
		{
			key:      "calls",
			val:      formatUsageInt(tot.Calls),
			label:    "CALLS",
			sub:      callsSub,
			subColor: callsSubCol,
		},
	}

	ui.Row(c.Key("usage-kpi-strip")).FillWidth().Radius(12).Background(p.Card).Border(1, p.Border).Clip().Children(func() {
		for idx, k := range kpis {
			leftB := float32(0)
			if idx > 0 {
				leftB = 0.5
			}
			ui.Column(c.Key("kpi-"+k.key)).Grow(1).Basis(0).MinWidth(130).Padding(14, 16).Gap(3).
				BorderWidth(0, 0, 0, leftB).BorderColor(p.Border).Children(func() {
				ui.Text(c, k.val).Font("JetBrains Mono").FontSize(20).FontWeight(600).TextColor(p.Ink).SingleLine()
				ui.Text(c, k.label).FontSize(11).FontWeight(600).LetterSpacing(0.5).TextColor(p.Muted).SingleLine()
				ui.Text(c, k.sub).Font("JetBrains Mono").FontSize(11.5).TextColor(k.subColor).SingleLine().Ellipsis("…")
			})
		}
	})

	// 4. Stacked Vertical Timeline Bar Chart (Prompt + KV Cache base, Output incl. Reasoning top)
	series := snap.Series
	if len(series) == 0 {
		_, series = store.EmptyLLMUsageSeries(curPeriod, time.Now())
	}
	var peakTok int64
	for _, sb := range series {
		if t := sb.PromptTokens + sb.OutputTokens; t > peakTok {
			peakTok = t
		}
	}

	ui.Column(c.Key("usage-timeline-card")).FillWidth().Radius(12).Background(p.Card).Border(1, p.Border).
		Padding(14, 16).Gap(8).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Wrap().Gap(8).Children(func() {
			ui.Row(c).AlignItems(ui.Center).Gap(12).Children(func() {
				tlTitle := "Token timeline"
				if snap.SeriesScope == "gateway" {
					tlTitle = "Gateway timeline"
				}
				ui.Text(c, tlTitle).FontSize(12.5).FontWeight(600).TextColor(p.Ink)
				ui.Row(c).AlignItems(ui.Center).Gap(5).Children(func() {
					ui.Box(c).Size(8, 8).Radius(2).Background(p.LayerE.Alpha(0.36))
					ui.Text(c, "Prompt + KV").FontSize(11.5).TextColor(p.Muted)
				})
				ui.Row(c).AlignItems(ui.Center).Gap(5).Children(func() {
					ui.Box(c).Size(8, 8).Radius(2).Background(p.LayerE)
					ui.Text(c, "Output").FontSize(11.5).TextColor(p.Muted)
				})
			})
			ui.Text(c, "Peak "+formatCompactUsageInt(peakTok)).Font("JetBrains Mono").FontSize(11.5).TextColor(p.Muted)
		})

		chartSeries := append([]store.LLMUsageBucket(nil), series...)
		maxBar := peakTok
		ui.Box(c.Key("usage-timeline-bars")).FillWidth().Height(72).Draw(func(pt *ui.Painter, r ui.Rect) {
			pt.Fill(ui.Rect{X: r.X, Y: r.Y + r.H - 1, W: r.W, H: 1}, p.Border, 0)
			n := len(chartSeries)
			if n == 0 || r.W <= 0 || r.H <= 4 {
				return
			}
			slotW := r.W / float32(n)
			gap := max(float32(2), min(float32(6), slotW*0.22))
			barW := max(float32(3), min(float32(28), slotW-gap))
			availH := r.H - 4
			for i, sb := range chartSeries {
				bx := r.X + float32(i)*slotW + (slotW-barW)/2
				totB := sb.PromptTokens + sb.OutputTokens
				if totB <= 0 || maxBar <= 0 {
					pt.Fill(ui.Rect{X: bx, Y: r.Y + r.H - 3, W: barW, H: 2}, p.Well, 1)
					continue
				}
				totalH := max(float32(3), availH*float32(totB)/float32(maxBar))
				outH := totalH * float32(sb.OutputTokens) / float32(totB)
				promptH := totalH - outH
				if promptH > 0.5 {
					pt.Fill(ui.Rect{X: bx, Y: r.Y + r.H - 1 - promptH, W: barW, H: promptH}, p.LayerE.Alpha(0.36), 2)
				}
				if outH > 0.5 {
					pt.Fill(ui.Rect{X: bx, Y: r.Y + r.H - 1 - totalH, W: barW, H: outH}, p.LayerE, 2)
				}
			}
		})

		ui.Row(c).FillWidth().Justify(ui.SpaceBetween).Children(func() {
			n := len(series)
			if n <= 7 {
				for _, sb := range series {
					ui.Text(c, sb.Label).Font("JetBrains Mono").FontSize(11).TextColor(p.Tertiary)
				}
				return
			}
			ticks := []int{0, n / 4, n / 2, (3 * n) / 4, n - 1}
			lastIdx := -1
			for _, ti := range ticks {
				if ti == lastIdx || ti < 0 || ti >= n {
					continue
				}
				lastIdx = ti
				ui.Text(c, series[ti].Label).Font("JetBrains Mono").FontSize(11).TextColor(p.Tertiary)
			}
		})
	})

	// 5. Two-Column Magpie .row.stat Breakdown Lists: SmashMem Tasks & Agents / KV Cache
	ui.Row(c).FillWidth().Wrap().AlignItems(ui.Stretch).Gap(12).Children(func() {
		// Left Breakdown: SmashMem Tasks (Distill, Links, Brief, Ask)
		taskRows := snap.ByTask
		if len(taskRows) == 0 {
			for _, tk := range store.CanonicalLLMTasks {
				taskRows = append(taskRows, store.LLMTaskUsage{Task: tk})
			}
		}
		var maxTaskTok int64 = 1
		for _, r := range taskRows {
			if r.TotalTokens > maxTaskTok {
				maxTaskTok = r.TotalTokens
			}
		}

		ui.Column(c.Key("usage-tasks-card")).MinWidth(300).Grow(1).Basis(0).Radius(12).
			Background(p.Card).Border(1, p.Border).Padding(14, 16).Gap(10).Children(func() {
			ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "SmashMem Tasks").FontSize(13).FontWeight(600).TextColor(p.Ink)
				ui.Text(c, "tokens · KV hit").FontSize(11.5).TextColor(p.Tertiary)
			})
			for _, row := range taskRows {
				share := float32(0)
				if row.TotalTokens > 0 {
					share = max(0.04, float32(row.TotalTokens)/float32(maxTaskTok))
				}
				hitCol := p.Tertiary
				if row.Calls >= 5 && row.CacheHitPct < 50 {
					hitCol = p.Danger
				} else if row.CacheReadTokens > 0 && row.CacheHitPct >= 50 {
					hitCol = p.Ok
				}
				subMeta := formatCallsCount(row.Calls)
				if row.AvgLatencyMs > 0 {
					subMeta += fmt.Sprintf(" · %.0fms", row.AvgLatencyMs)
				}
				ui.Row(c.Key("llm-tk-" + row.Task)).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
					ui.Column(c).Width(84).Gap(1).Shrink(0).Children(func() {
						ui.Text(c, taskDisplayLabel(row.Task)).FontSize(12.5).FontWeight(500).TextColor(p.Ink).SingleLine()
						ui.Text(c, subMeta).Font("JetBrains Mono").FontSize(11).TextColor(p.Tertiary).SingleLine()
					})
					ui.Row(c).Grow(1).MinWidth(36).Height(4).Radius(2).Background(p.Well).Children(func() {
						if share > 0 {
							ui.Box(c).WidthPercent(share * 100).Height(4).Radius(2).Background(p.LayerE)
						}
					})
					ui.Column(c).AlignItems(ui.End).Gap(1).Shrink(0).Children(func() {
						ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
							ui.Text(c, formatCompactUsageInt(row.TotalTokens)).Font("JetBrains Mono").FontSize(12).FontWeight(600).TextColor(p.Ink)
							if row.Priced && row.CostUSD > 0 {
								ui.Text(c, formatUSDCompact(row.CostUSD)).Font("JetBrains Mono").FontSize(11.5).TextColor(p.Ok)
							}
						})
						ui.Text(c, fmt.Sprintf("%s · %.0f%% hit", formatCompactUsageInt(row.CacheReadTokens), row.CacheHitPct)).
							Font("JetBrains Mono").FontSize(11).TextColor(hitCol)
					})
				})
			}
		})

		// Right Breakdown: Agents & KV Cache (Magpie peer coding agents + SmashMem 0-byte prefix preservation)
		ui.Column(c.Key("usage-agents-card")).MinWidth(300).Grow(1).Basis(0).Radius(12).
			Background(p.Card).Border(1, p.Border).Padding(14, 16).Gap(10).Children(func() {
			ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Text(c, "Agents & KV Cache").FontSize(13).FontWeight(600).TextColor(p.Ink)
				if snap.AgentImpact != nil && snap.AgentImpact.TotalChecks > 0 {
					softTag(c, p, "ok", fmt.Sprintf("Prefix kept %.0f%%", snap.AgentImpact.PassthroughPct))
				}
			})

			type agentStatRow struct {
				key       string
				name      string
				calls     int64
				totalTok  int64
				cacheRead int64
				hitPct    float64
			}
			var aRows []agentStatRow
			if backendIsMagpie {
				limit := min(len(snap.PeerAgents), 4)
				for i := 0; i < limit; i++ {
					pa := snap.PeerAgents[i]
					aRows = append(aRows, agentStatRow{
						key:       pa.ID,
						name:      pa.Name,
						calls:     pa.Calls,
						totalTok:  pa.InputTokens + pa.CacheReadTokens + pa.CacheWriteTokens + pa.OutputTokens,
						cacheRead: pa.CacheReadTokens,
						hitPct:    pa.CacheHitPct,
					})
				}
			}
			aRows = append(aRows, agentStatRow{
				key:       "smashmem",
				name:      "SmashMem",
				calls:     tot.Calls,
				totalTok:  tot.TotalTokens,
				cacheRead: tot.CacheReadTokens,
				hitPct:    tot.CacheHitPct,
			})

			var maxAgentTok int64 = 1
			for _, ar := range aRows {
				if ar.totalTok > maxAgentTok {
					maxAgentTok = ar.totalTok
				}
			}

			for _, ar := range aRows {
				share := float32(0)
				if ar.totalTok > 0 {
					share = max(0.04, float32(ar.totalTok)/float32(maxAgentTok))
				}
				hitCol := p.Tertiary
				barCol := p.LayerE
				if ar.calls >= 5 && ar.hitPct < 50 {
					hitCol = p.Danger
					barCol = p.Danger
				} else if ar.cacheRead > 0 && ar.hitPct >= 50 {
					hitCol = p.Ok
					barCol = p.Ok
				}
				ui.Row(c.Key("usage-ag-" + ar.key)).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
					ui.Column(c).Width(84).Gap(1).Shrink(0).Children(func() {
						ui.Text(c, ar.name).FontSize(12.5).FontWeight(500).TextColor(p.Ink).SingleLine().Ellipsis("…")
						ui.Text(c, formatCallsCount(ar.calls)).Font("JetBrains Mono").FontSize(11).TextColor(p.Tertiary).SingleLine()
					})
					ui.Row(c).Grow(1).MinWidth(36).Height(4).Radius(2).Background(p.Well).Children(func() {
						if share > 0 {
							ui.Box(c).WidthPercent(share * 100).Height(4).Radius(2).Background(barCol)
						}
					})
					ui.Column(c).AlignItems(ui.End).Gap(1).Shrink(0).Children(func() {
						ui.Text(c, formatCompactUsageInt(ar.totalTok)).Font("JetBrains Mono").FontSize(12).FontWeight(600).TextColor(p.Ink)
						ui.Text(c, fmt.Sprintf("%s · %.0f%% hit", formatCompactUsageInt(ar.cacheRead), ar.hitPct)).
							Font("JetBrains Mono").FontSize(11).TextColor(hitCol)
					})
				})
			}

			if snap.AgentImpact != nil && snap.AgentImpact.TotalChecks > 0 {
				imp := snap.AgentImpact
				ui.Row(c).FillWidth().Padding(6, 0, 0, 0).BorderWidth(0.5, 0, 0, 0).BorderColor(p.Border).
					Justify(ui.SpaceBetween).AlignItems(ui.Center).Wrap().Gap(6).Children(func() {
					ui.Text(c, fmt.Sprintf("0-byte passthrough · %d/%d checks", imp.ZeroBytePassthroughs, imp.TotalChecks)).
						Font("JetBrains Mono").FontSize(11).TextColor(p.Muted)
					if imp.StickyInjections > 0 {
						ui.Text(c, fmt.Sprintf("%d sticky (avg %d B)", imp.StickyInjections, imp.AvgInjectedBytes)).
							Font("JetBrains Mono").FontSize(11).TextColor(p.Tertiary)
					}
				})
			} else if backendIsMagpie && snap.GatewayCache != nil {
				gw := snap.GatewayCache
				ui.Row(c).FillWidth().Padding(6, 0, 0, 0).BorderWidth(0.5, 0, 0, 0).BorderColor(p.Border).
					Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
					ui.Text(c, "Gateway KV total").FontSize(11.5).TextColor(p.Muted)
					ui.Text(c, fmt.Sprintf("%s read · %.1f%% hit", formatCompactUsageInt(gw.CacheReadTokens), gw.CacheHitPct)).
						Font("JetBrains Mono").FontSize(11).TextColor(p.Muted)
				})
			}
		})
	})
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

func (a *application) renderSettingsSync(c *ui.Context, p deskColors) {
	ui.Row(c).FillWidth().AlignItems(ui.End).Justify(ui.SpaceBetween).Gap(12).Children(func() {
		ui.Column(c).Gap(6).Children(func() {
			pageTitle(c, p, "Sync")
			ui.Text(c, "Sync your graph and working memory across devices.").FontSize(13.5).TextColor(p.Muted)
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
	ui.Column(c).FillWidth().Radius(14).Background(p.Card).Border(1, p.Border).Children(func() {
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
				ui.Text(c, fmt.Sprintf("Peer bundles found: %d", len(a.syncStatus.PeerFiles))).FontSize(12).TextColor(p.Muted)
			})
			ui.Row(c).Gap(8).Shrink(0).Children(func() {
				togLbl := "Enable Auto-Sync"
				if a.syncEnabled {
					togLbl = "Pause Auto-Sync"
				}
				quietButton(c, p, nil, togLbl, func() {
					a.syncEnabled = !a.syncEnabled
					a.saveSyncConfigAction()
				})
				quietButton(c, p, nil, "Sync Now", func() {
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
							a.refreshAll()
						})
					}()
				})
			})
		})
	})

	// 2. Folder / iCloud Drive Sync Card
	if a.syncMode == "folder" || a.syncMode == "both" {
		surface(c, p).Padding(20, 22).Gap(12).Children(func() {
			ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
				ui.Column(c).Gap(2).Children(func() {
					ui.Text(c, "Sync Folder (iCloud Drive / Syncthing / Git)").FontSize(14).FontWeight(600).TextColor(p.Ink)
					ui.Text(c, "Each device writes its own compressed bundle (<device_id>.smashsync.json.gz) and merges peers cleanly.").FontSize(12).TextColor(p.Muted)
				})
				quietButton(c, p, nil, "Use iCloud Drive", func() {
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
		surface(c, p).Padding(20, 22).Gap(12).Children(func() {
			ui.Text(c, "Remote SmashMem Peer (Tailscale / LAN / HTTPS)").FontSize(14).FontWeight(600).TextColor(p.Ink)
			ui.Column(c).FillWidth().Gap(5).Children(func() {
				ui.Text(c, "Peer Base URL").FontSize(12).FontWeight(500).TextColor(p.Muted)
				components.TextBox(c, &a.syncRemoteIn, components.TextBoxOptions{}).Placeholder("http://mac-studio.tailnet.ts.net:14343").FillWidth()
			})
			ui.Column(c).FillWidth().Gap(5).Children(func() {
				ui.Text(c, "Bearer Sync Token (optional)").FontSize(12).FontWeight(500).TextColor(p.Muted)
				components.TextBox(c, &a.syncTokenIn, components.TextBoxOptions{}).Password().Placeholder("Shared secret across peers").FillWidth()
			})
		})
	}

	ui.Row(c).FillWidth().Justify(ui.End).Children(func() {
		primaryButton(c, p, "Save Sync Settings", a.saveSyncConfigAction)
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
	var st syncer.Status
	a.submitAction("PUT", "/api/v1/config/sync", in, &st, func() {
		a.syncStatus = st
		a.noticeMsg = "Sync settings saved"
	})
}

func (a *application) renderSettingsExtensions(c *ui.Context, p deskColors) {
	pageTitle(c, p, "Graph Extensions")
	ui.Text(c, "Manage overlays and relationship types. Custom links do not expand verified dependencies.").FontSize(13.5).TextColor(p.Muted)

	ui.Row(c).FillWidth().Wrap().AlignItems(ui.Center).Gap(10).Children(func() {
		quietButton(c, p, lucide.ShieldCheck(), "Audit sources", func() { a.runAnalyzer("drift_audit", "") })
		if a.analysisResult != nil {
			ui.Text(c, a.analysisResult.Summary).FontSize(13).TextColor(p.Muted)
		}
	})
	surface(c, p).Children(func() {
		ui.Text(c, fmt.Sprintf("Registered Overlays (%d)", len(a.registry.Overlays))).FontSize(14).FontWeight(600).TextColor(p.Ink)
		ui.Row(c).FillWidth().Gap(8).Children(func() {
			components.TextBox(c, &a.newOverlayName, components.TextBoxOptions{}).Placeholder("New overlay name").Grow(1)
			quietButton(c, p, nil, "Add overlay", func() {
				name := strings.TrimSpace(a.newOverlayName)
				for _, ov := range a.registry.Overlays {
					if strings.EqualFold(ov.OverlayID, name) {
						a.errMsg = "That overlay already exists."
						return
					}
				}
				a.submitAction("POST", "/api/v1/graph/overlays", store.OverlayDef{OverlayID: strings.ToLower(name), Name: name, Kind: "custom", Enabled: true, Color: "#BFA8F6"}, nil, func() { a.newOverlayName = ""; a.refreshCurrentPage() })
			}).Disabled(strings.TrimSpace(a.newOverlayName) == "")
		})
		for _, ov := range a.registry.Overlays {
			ui.Row(c.Key("set-ov-" + ov.OverlayID)).FillWidth().Justify(ui.SpaceBetween).Children(func() {
				ui.Text(c, ov.Name+" ("+ov.OverlayID+")").FontSize(13).TextColor(p.Ink)
				softTag(c, p, "label", fmt.Sprintf("%d nodes", ov.NodeCount))
			})
		}
	})
	surface(c, p).Children(func() {
		ui.Text(c, fmt.Sprintf("Edge Vocabulary (%d)", len(a.registry.EdgeTypes))).FontSize(14).FontWeight(600).TextColor(p.Ink)
		ui.Row(c).FillWidth().Gap(8).Children(func() {
			components.TextBox(c, &a.newEdgeName, components.TextBoxOptions{}).Placeholder("New relationship type").Grow(1)
			quietButton(c, p, nil, "Add type", func() {
				name := strings.TrimSpace(a.newEdgeName)
				for _, et := range a.registry.EdgeTypes {
					if strings.EqualFold(et.Name, name) {
						a.errMsg = "That relationship type already exists."
						return
					}
				}
				a.submitAction("POST", "/api/v1/graph/edge-types", store.EdgeTypeDef{Name: name, Description: "Custom edge", Color: "#93A8F8", Directed: true}, nil, func() { a.newEdgeName = ""; a.refreshCurrentPage() })
			}).Disabled(strings.TrimSpace(a.newEdgeName) == "")
		})
		for _, et := range a.registry.EdgeTypes {
			ui.Row(c.Key("set-et-" + et.Name)).FillWidth().Justify(ui.SpaceBetween).Children(func() {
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

func (a *application) renderSettingsData(c *ui.Context, p deskColors) {
	pageTitle(c, p, "Data")
	ui.Text(c, "Local storage for memories, execution steps and source projections.").FontSize(13.5).TextColor(p.Muted)
	surface(c, p).Children(func() {
		ui.Text(c, "PostgreSQL: "+a.status.PostgresVersion).FontSize(13).TextColor(p.Ink)
		ui.Text(c, "Home Directory: "+a.cfgView.HomeDir).FontSize(13).TextColor(p.Muted).Selectable()
		ui.Text(c, fmt.Sprintf("Layer M0: %d sources / %d projections", a.status.Stats.SourcesM0, a.status.Stats.ProjectionsM0)).FontSize(13).TextColor(p.Ink)
		ui.Text(c, fmt.Sprintf("Layer E: %d artifacts / %d hyperedges", a.status.Stats.HGArtifactsE, a.status.Stats.HGHyperedgesE)).FontSize(13).TextColor(p.Ink)
		ui.Text(c, fmt.Sprintf("Layer D: %d memories / %d links", a.status.Stats.MemoriesD, a.status.Stats.LinksD)).FontSize(13).TextColor(p.Ink)
	})
}

func (a *application) renderSettingsGeneral(c *ui.Context, p deskColors) {
	pageTitle(c, p, "General")
	ui.Text(c, "SmashMem local runtime, HTTP API address, and OpenAPI documentation.").FontSize(13.5).TextColor(p.Muted)
	surface(c, p).Children(func() {
		ui.Text(c, "Daemon API: "+a.apiURL).FontSize(13).TextColor(p.Ink).Selectable()
		ui.Text(c, "OpenAPI Docs: "+a.apiURL+"/docs").FontSize(13).TextColor(p.Ink).Selectable()
		ui.Text(c, "MCP HTTP: "+a.apiURL+"/mcp").FontSize(13).TextColor(p.Ink).Selectable()
		ui.Row(c).Gap(8).Padding(6, 0, 0, 0).Children(func() {
			primaryButton(c, p, "Open /docs", func() { openURL(a.apiURL + "/docs") })
			quietButton(c, p, lucide.RefreshCw(), "Reconnect", a.refreshAll)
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
