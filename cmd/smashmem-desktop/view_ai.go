package main

import (
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components"
	"github.com/oneo-me/onevra/source/icons/lucide"
	"github.com/pi-dal/smashmem/internal/store"
)

type assistantState struct {
	query, question, answer, failure, seed string
	pending, asked                         bool
	matches                                []store.Memory
}

func (a *application) submitQuestion(useModel bool) {
	q := strings.TrimSpace(a.ai.query)
	if q == "" || a.ai.pending {
		return
	}
	seed := ""
	if useModel {
		if !a.canAsk() {
			return
		}
		seed = a.ai.seed
	} else {
		a.clearAnalysis()
	}
	a.aiRequest++
	request := a.aiRequest
	a.ai = assistantState{query: q, question: q, pending: true, asked: useModel, seed: seed}
	go func() {
		var out struct {
			Answer   string
			Memories []store.Memory
		}
		var err error
		if useModel {
			err = a.postJSON("/api/v1/llm/ask", map[string]any{"question": q, "anchor": seed, "include_dependencies": true}, &out)
		} else {
			err = a.getJSON("/api/v1/memories?limit=16&q="+url.QueryEscape(q), &out)
		}
		a.post(func() {
			if request != a.aiRequest {
				return
			}
			a.ai.pending = false
			if err != nil {
				if useModel {
					a.runClosureCheck(seed)
				}
				a.ai.failure = err.Error()
				return
			}
			a.ai.answer, a.ai.matches = out.Answer, out.Memories
		})
	}()
}

func (a *application) viewAssistant(c *ui.Context, p deskColors) {
	readingPage(c, func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
			pageTitle(c, p, "AI Now")
			quietButton(c, p, lucide.Settings(), "AI Models", func() { a.settingsTab = settingsAIModels; a.selectPage(pageSettings) })
		})
		ui.Column(c).FillWidth().Padding(16).Gap(14).Radius(24).Border(1, p.Border).Background(p.Card).Children(func() {
			components.TextBox(c, &a.ai.query, components.TextBoxOptions{LeadingIcon: lucide.Search()}).Label("Ask or search").Placeholder("Ask a question or search your memories…").FillWidth().Height(44).Radius(10).OnSubmit(func() { a.submitQuestion(false) })
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(12).Children(func() {
				if a.ai.seed == "" {
					ui.Text(c, "Find a memory locally, then choose one to check its dependencies.").FontSize(13).TextColor(p.Muted).Grow(1).MinWidth(0)
				} else if a.closureResult != nil && len(a.closureResult.Withheld) > 0 {
					ui.Text(c, "This context cannot be sent. Choose another memory.").FontSize(13).TextColor(p.Warn).Grow(1).MinWidth(0)
				} else if ready, _ := a.status.LLM["configured"].(bool); ready {
					ui.Text(c, fmt.Sprintf("Send your question and all verified entries below to %v.", a.status.LLM["provider"])).FontSize(13).TextColor(p.Muted).Grow(1).MinWidth(0)
					quietButton(c, p, lucide.Sparkles(), "Ask model", func() { a.submitQuestion(true) }).Disabled(!a.canAsk() || a.ai.pending || strings.TrimSpace(a.ai.query) == "")
				} else {
					ui.Text(c, "Connect a model in AI Models to ask about these entries.").FontSize(13).TextColor(p.Muted).Grow(1).MinWidth(0)
				}
				primaryButton(c, p, "Search locally", func() { a.submitQuestion(false) }).Disabled(a.ai.pending || strings.TrimSpace(a.ai.query) == "")
			})
		})
		if a.ai.seed != "" {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
				softTag(c, p, "type", "D")
				ui.Text(c, a.ai.seed).FontSize(14).TextColor(p.Ink).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				quietButton(c, p, nil, "Remove context", func() { a.ai = assistantState{query: a.ai.query}; a.clearAnalysis() }).Disabled(a.ai.pending)
			})
			a.dependencySummary(c, p)
		}
		if a.ai.question == "" {
			return
		}
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(12).Children(func() {
			ui.Text(c, a.ai.question).FontSize(18).FontWeight(500).TextColor(p.Ink).Grow(1).MinWidth(0)
			if !a.ai.pending {
				quietButton(c, p, nil, "Clear", func() { a.ai = assistantState{}; a.clearAnalysis() })
			}
		})
		switch {
		case a.ai.pending:
			ui.Text(c, "Working…").TextColor(p.Muted)
		case a.ai.failure != "" && a.ai.asked && a.closureResult != nil && len(a.closureResult.Withheld) > 0:
			ui.Text(c, "The selected evidence is no longer available.").TextColor(p.Warn)
		case a.ai.failure != "":
			ui.Text(c, a.ai.failure).TextColor(p.Danger)
		case a.ai.asked:
			renderMarkdown(c, p, a.ai.answer)
		case len(a.ai.matches) == 0:
			ui.Text(c, "No matching memories").TextColor(p.Muted)
		default:
			for _, m := range a.ai.matches {
				ui.Row(c.Key(m.ID)).FillWidth().Padding(16, 20).Gap(12).AlignItems(ui.Center).Radius(16).Background(p.Card).Border(1, p.Border).Children(func() {
					ui.Column(c).Grow(1).MinWidth(0).Gap(6).Focusable().Cursor(ui.CursorPointer).OnClick(func() { a.navigate(location{page: pageMemories, memory: &m}) }).Children(func() {
						ui.Text(c, m.Title).FontSize(15).FontWeight(600).TextColor(p.Ink).SingleLine().Ellipsis("…")
						ui.Text(c, firstSingleLine(m.Body, 200)).FontSize(14).TextColor(p.Muted).SingleLine().Ellipsis("…")
					})
					quietButton(c, p, lucide.Link(), "Use as context", func() { a.ai.seed = m.ID; a.ai.matches = nil; a.ai.question = ""; a.runClosureCheck(m.ID) })
				})
			}
		}
	})
}

func defaultSkillRoot() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".agents", "skills")
}

// Only enumerate skill manifests. Never load scripts or execute skill instructions.
func installedSkills(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		if f, err := os.Stat(filepath.Join(root, entry.Name(), "SKILL.md")); err == nil && f.Mode().IsRegular() {
			names = append(names, entry.Name())
		}
	}
	return names, nil
}

func (a *application) viewSkills(c *ui.Context, p deskColors) {
	directory(c, p, pageSkills, func() {
		ui.Row(c).FillWidth().Gap(12).AlignItems(ui.Center).Children(func() {
			ui.Text(c, fmt.Sprintf("Installed on this device · %d", len(a.skillNames))).FontSize(14).TextColor(p.Muted)
			ui.Spacer(c)
			components.TextBox(c, &a.skillQuery, components.TextBoxOptions{LeadingIcon: lucide.Search()}).Label("Search skills").Placeholder("Search skills").Width(210).Height(32).Radius(16)
			components.IconButton(c, lucide.RefreshCw(), "Refresh skills", components.IconButtonPlain).OnClick(a.refreshCurrentPage)
		})
	}, func() {
		if !a.skillsLoaded {
			ui.Text(c, "Loading skills…").TextColor(p.Muted)
			return
		}
		if a.skillError != "" {
			ui.Text(c, a.skillError).TextColor(p.Danger)
			return
		}
		q := strings.ToLower(strings.TrimSpace(a.skillQuery))
		count := 0
		for _, name := range a.skillNames {
			if !strings.Contains(strings.ToLower(name), q) {
				continue
			}
			count++
			ui.Row(c.Key(name)).FillWidth().Padding(16, 20).Gap(14).Radius(14).Background(p.Card).Border(1, p.Border).AlignItems(ui.Center).Children(func() {
				components.Icon(c, lucide.Puzzle()).Size(20, 20).TextColor(p.Muted)
				ui.Column(c).MinWidth(0).Grow(1).Gap(5).Children(func() {
					ui.Text(c, name).FontSize(15).FontWeight(500).TextColor(p.Ink).SingleLine().Ellipsis("…")
					ui.Text(c, "~/.agents/skills/"+name+"/SKILL.md").FontSize(13).TextColor(p.Muted).SingleLine().Ellipsis("…").Selectable()
				})
			})
		}
		if count == 0 {
			ui.Text(c, "No matching skills in ~/.agents/skills").TextColor(p.Muted)
		}
	})
}

func smashCallLabel(count int) string {
	if count == 1 {
		return "SmashMem · 1 call"
	}
	return fmt.Sprintf("SmashMem · %d calls", count)
}

func formatCompactBytes(b int) string {
	if b <= 0 {
		return "0 B"
	}
	if b < 1024 {
		return fmt.Sprintf("%d B", b)
	}
	return fmt.Sprintf("%.1f KB", float64(b)/1024.0)
}

type flowRowSpec struct {
	key    string
	count  int
	color  ui.Color
	active bool
	dimmed bool
}

func (a *application) ensureDefaultHitExpanded() {
	if a.agentHitAutoExpanded || len(a.agentHitFeed.Hits) == 0 {
		return
	}
	pick := a.agentHitFeed.Hits[0].ID
	for _, h := range a.agentHitFeed.Hits {
		if h.Lane == "verified" || h.Outcome == "withheld" || len(h.WithheldDocs) > 0 {
			pick = h.ID
			break
		}
	}
	a.agentHitSelected = pick
	a.agentHitAutoExpanded = true
}

func agentHitFacetOf(h store.AgentHit) string {
	if h.Outcome == "withheld" || len(h.WithheldDocs) > 0 {
		return "withheld"
	}
	if h.Lane == "" {
		return "verified"
	}
	return h.Lane
}

func agentStageShort(h store.AgentHit) string {
	switch agentHitFacetOf(h) {
	case "withheld":
		return "Withheld"
	case "trace":
		return "M0 / E"
	case "passthrough":
		return "0-Hit"
	case "write":
		return "Write"
	default:
		return "Cl_T · D"
	}
}

func evalCubicBezier(x0, y0, cx0, cy0, cx1, cy1, x1, y1, t float64) (float64, float64) {
	u := 1.0 - t
	tt := t * t
	uu := u * u
	uuu := uu * u
	ttt := tt * t
	x := uuu*x0 + 3*uu*t*cx0 + 3*u*tt*cx1 + ttt*x1
	y := uuu*y0 + 3*uu*t*cy0 + 3*u*tt*cy1 + ttt*y1
	return x, y
}

func buildBezierPath(x0, y0, x1, y1 float64, steps int) *ui.Path {
	cx := (x0 + x1) * 0.5
	path := new(ui.Path)
	for i := 0; i <= steps; i++ {
		t := float64(i) / float64(steps)
		px, py := evalCubicBezier(x0, y0, cx, y0, cx, y1, x1, y1, t)
		if i == 0 {
			path.MoveTo(float32(px), float32(py))
		} else {
			path.LineTo(float32(px), float32(py))
		}
	}
	return path
}

func drawDaysBarsStrip(pt *ui.Painter, r ui.Rect, p deskColors, days []store.AgentHitDay) {
	if len(days) == 0 || r.W <= 4 || r.H <= 4 {
		return
	}
	maxCalls := 1
	for _, d := range days {
		if d.Calls > maxCalls {
			maxCalls = d.Calls
		}
	}
	n := len(days)
	gap := float32(3.5)
	if n > 14 {
		gap = 2.0
	}
	barW := (r.W - gap*float32(n-1)) / float32(n)
	if barW < 2 {
		barW = 2
	}
	for i, d := range days {
		x := r.X + float32(i)*(barW+gap)
		isToday := i == n-1
		if d.Calls <= 0 {
			pt.Fill(ui.Rect{X: x, Y: r.Y + r.H - 2, W: barW, H: 2}, p.Border, 1)
			continue
		}
		frac := float32(d.Calls) / float32(maxCalls)
		bh := max(float32(5), frac*r.H)
		col := p.Ink.Alpha(0.24)
		if isToday {
			col = p.Ok
		}
		pt.Fill(ui.Rect{X: x, Y: r.Y + r.H - bh, W: barW, H: bh}, col, 1.5)
	}
}

func drawAgentStreamlineRiver(pt *ui.Painter, r ui.Rect, p deskColors, agents []flowRowSpec, stages []flowRowSpec, reduceMotion bool) {
	if r.W <= 20 || r.H <= 20 {
		return
	}
	ox, oy := float64(r.X), float64(r.Y)
	w, h := float64(r.W), float64(r.H)
	midX := ox + w*0.5

	// 1. Subtle 14x14 micro-dot measurement field matching Magpie Masking
	dotCol := p.Ink.Alpha(0.10)
	for dy := 10.0; dy < h-6; dy += 14.0 {
		for dx := 10.0; dx < w-6; dx += 14.0 {
			pt.Fill(ui.Rect{X: float32(ox + dx), Y: float32(oy + dy), W: 1.4, H: 1.4}, dotCol, 0.7)
		}
	}

	phase := 0.0
	if !reduceMotion {
		ms := pt.Now().UnixMilli()
		mod := ((ms % 2400) + 2400) % 2400
		phase = float64(mod) / 2400.0
		pt.AnimationFrame()
	}

	slotCenterY := func(totalRows, idx int) float64 {
		slotH := 36.0
		startY := oy + (h-float64(totalRows)*slotH)*0.5
		return startY + (float64(idx)+0.5)*slotH
	}

	drawBundle := func(rows []flowRowSpec, isOut bool) {
		if len(rows) == 0 {
			return
		}
		maxN := 4
		for _, rw := range rows {
			if rw.count > maxN {
				maxN = rw.count
			}
		}
		counts := make([]int, len(rows))
		totalStrands := 0
		for i, rw := range rows {
			k := 1
			if rw.count > 0 {
				k = max(3, min(11, int(float64(10*rw.count)/float64(maxN)+1.5)))
			}
			counts[i] = k
			totalStrands += k
		}

		cursor := 0
		for idx, rw := range rows {
			k := counts[idx]
			outerY := slotCenterY(len(rows), idx)

			for s := 0; s < k; s++ {
				globalJ := cursor
				cursor++
				gateFrac := 0.5
				if totalStrands > 1 {
					gateFrac = float64(globalJ) / float64(totalStrands-1)
				}
				gateY := oy + h*(0.22+0.56*gateFrac)
				fan := 0.0
				if k > 1 {
					fan = (float64(s)/float64(k-1) - 0.5) * min(9.0, float64(k)*1.25)
				}
				yOuter := outerY + fan

				x0, y0 := ox, yOuter
				x1, y1 := midX, gateY
				if isOut {
					x0, y0 = midX, gateY
					x1, y1 = ox+w, yOuter
				}

				alpha := float32(0.11)
				if rw.count > 0 {
					if isOut {
						alpha = 0.42 + float32(s%3)*0.11
					} else {
						alpha = 0.18 + float32(s%3)*0.08
					}
				}
				if rw.dimmed {
					alpha *= 0.28
				} else if rw.active {
					alpha = min(0.90, alpha+0.20)
				}

				strokeW := float32(0.85)
				if isOut {
					strokeW = 1.05
				}
				path := buildBezierPath(x0, y0, x1, y1, 24)
				pt.StrokePath(path, strokeW, rw.color.Alpha(alpha))

				// Flowing streamline particles (staggered along curve, never vertically stacked)
				isLead := s == k/2
				isTrail := k >= 5 && s == 1
				if rw.count > 0 && !rw.dimmed && (isLead || isTrail) {
					baseT := 0.24 + float64((idx*37+13)%55)/100.0
					if isOut {
						baseT = 0.22 + float64((idx*41+29)%58)/100.0
					}
					if isTrail {
						baseT += 0.37
						if baseT > 0.86 {
							baseT -= 0.64
						}
					}
					tVal := baseT
					if !reduceMotion {
						tVal = baseT + phase
						tVal -= math.Floor(tVal)
					}
					cx := (x0 + x1) * 0.5
					px, py := evalCubicBezier(x0, y0, cx, y0, cx, y1, x1, y1, tVal)
					pCol := rw.color.Alpha(0.88)
					if isOut {
						pt.Fill(ui.Rect{X: float32(px - 1.9), Y: float32(py - 1.9), W: 3.8, H: 3.8}, pCol, 0.9)
					} else {
						pt.Fill(ui.Rect{X: float32(px - 1.7), Y: float32(py - 1.7), W: 3.4, H: 3.4}, pCol, 1.7)
					}
				}
			}
		}
	}

	drawBundle(agents, false)
	drawBundle(stages, true)

	// 2. Center vertical SmashMem Gate spine + measurement ticks
	gateCol := p.Ok.Alpha(0.50)
	pt.Fill(ui.Rect{X: float32(midX - 0.5), Y: float32(oy + 8), W: 1.0, H: float32(h - 16)}, gateCol, 0.5)
	tickCol := p.Ok.Alpha(0.36)
	for ty := oy + 16.0; ty < oy+h-12.0; ty += 16.0 {
		pt.Fill(ui.Rect{X: float32(midX - 3.0), Y: float32(ty), W: 6.0, H: 1.0}, tickCol, 0.5)
	}
}

func (a *application) viewAgents(c *ui.Context, p deskColors) {
	if a.agentHitFacet == "" {
		a.agentHitFacet = "all"
	}
	reduceMotion := c.Preferences().ReduceMotion || c.Instant()

	components.ScrollView(c, components.ScrollViewOptions{}).Fill().Children(func() {
		ui.Column(c).FillWidth().Padding(38, 32, 54, 32).AlignItems(ui.Center).Children(func() {
			ui.Column(c).FillWidth().MaxWidth(1020).Gap(16).Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(12).Children(func() {
					pageTitle(c, p, pageAgents)
					ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
						quietButton(c, p, lucide.RefreshCw(), "Refresh", a.refreshCurrentPage)
						quietButton(c, p, lucide.Plug(), "Connections", func() {
							a.settingsTab = settingsConnectors
							a.selectPage(pageSettings)
						})
					})
				})

				// 1. Masking-aligned Top Streamline Flow Stage Card
				sum := a.agentHitFeed.Summary
				surface(c, p).Padding(16, 20).Gap(12).Clip().Children(func() {
					ui.Row(c).FillWidth().Wrap().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(10).Children(func() {
						ui.Column(c).Gap(2).Grow(1).MinWidth(220).Children(func() {
							ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
								ui.Text(c, "Agent memory flow").FontSize(15).FontWeight(600).TextColor(p.Ink)
								softTag(c, p, "ok", "Live")
							})
							ui.Text(c, "Requests streaming from coding agents through the workspace-isolated SmashMem gate into Cl_T closures, M0/E traces, or 0-token passthroughs.").
								FontSize(12.5).TextColor(p.Muted)
						})
						ui.Row(c).AlignItems(ui.Center).Gap(4).Shrink(0).Children(func() {
							for _, d := range []int{7, 30} {
								d := d
								pillTab(c, p, fmt.Sprintf("%dd", d), a.agentHitDays == d, func() {
									a.agentHitDays = d
									a.refreshCurrentPage()
								})
							}
						})
					})

					// 2-Column Masking Band: Left primary count + 7/30d bars | Right 3-column Bézier Streamline River
					ui.Row(c).FillWidth().Wrap().AlignItems(ui.Center).Gap(16).Children(func() {
						// Left Metrics + Daily Hairline Bars
						ui.Column(c).Width(196).Shrink(0).Gap(8).Children(func() {
							ui.Row(c).AlignItems(ui.Baseline).Gap(8).Children(func() {
								ui.Text(c, fmt.Sprint(sum.VerifiedHits+sum.TraceHits)).
									FontSize(46).FontWeight(600).LetterSpacing(-1.2).TextColor(p.Ink)
								ui.Text(c, "verified & trace hits").FontSize(12.5).TextColor(p.Muted)
							})
							ui.Row(c).Wrap().AlignItems(ui.Center).Gap(8).Children(func() {
								ui.Text(c, fmt.Sprintf("%d calls · %d Cl_T · %d M0/E · %d 0-hit · %d writes",
									sum.Total, sum.VerifiedHits, sum.TraceHits, sum.Passthroughs, sum.Writes)).
									FontSize(11.5).TextColor(p.Muted)
								if sum.Withheld > 0 {
									softTag(c, p, "danger", fmt.Sprintf("%d withheld", sum.Withheld))
								}
							})
							if len(sum.Days) > 0 {
								daysSnap := sum.Days
								ui.Column(c).FillWidth().Gap(4).Padding(2, 0, 0, 0).Children(func() {
									ui.Box(c).FillWidth().Height(34).Draw(func(pt *ui.Painter, r ui.Rect) {
										drawDaysBarsStrip(pt, r, p, daysSnap)
									})
									ui.Row(c).FillWidth().Justify(ui.SpaceBetween).Children(func() {
										startLbl := daysSnap[0].Day
										if len(startLbl) > 5 {
											startLbl = startLbl[5:]
										}
										ui.Text(c, startLbl).Font("JetBrains Mono").FontSize(10.5).TextColor(p.Muted)
										ui.Text(c, "Today").FontSize(10.5).FontWeight(600).TextColor(p.Ok)
									})
								})
							}
						})

						// Right 3-Column Streamline Stage (Agents -> SmashMem Hub -> Memory Outcome Stages)
						sourceAgents := a.agentHitAllAgents
						if len(sourceAgents) == 0 {
							sourceAgents = sum.Agents
						}
						if len(sourceAgents) == 0 {
							sourceAgents = []store.AgentHitActor{
								{Agent: "claude"},
								{Agent: "codex"},
								{Agent: "agy"},
							}
						}
						if len(sourceAgents) > 5 {
							sourceAgents = sourceAgents[:5]
						}

						agentSpecs := make([]flowRowSpec, 0, len(sourceAgents))
						for _, ag := range sourceAgents {
							act := a.agentHitAgent == ag.Agent
							dim := a.agentHitAgent != "" && !act
							agentSpecs = append(agentSpecs, flowRowSpec{
								key: ag.Agent, count: ag.Calls, color: p.Ink, active: act, dimmed: dim,
							})
						}

						stageDefs := []struct {
							key   string
							title string
							count int
							col   ui.Color
						}{
							{"verified", "Cl_T Closure · D", sum.VerifiedHits, p.Ok},
							{"trace", "M0 / E Trace", sum.TraceHits, p.LayerE},
							{"passthrough", "0-Hit / Withheld", sum.Passthroughs + sum.Withheld, p.Warn},
							{"write", "Writes & Capture", sum.Writes, p.Ink},
						}
						stageSpecs := make([]flowRowSpec, 0, len(stageDefs))
						for _, st := range stageDefs {
							act := a.agentHitFacet == st.key || (st.key == "passthrough" && a.agentHitFacet == "withheld")
							dim := a.agentHitFacet != "all" && !act
							stageSpecs = append(stageSpecs, flowRowSpec{
								key: st.key, count: st.count, color: st.col, active: act, dimmed: dim,
							})
						}

						ui.Row(c).Grow(1).MinWidth(0).AlignItems(ui.Center).Gap(8).Children(func() {
							// Left Agent Nodes
							ui.Column(c).Width(130).Shrink(0).Justify(ui.Center).Gap(4).Children(func() {
								for _, ag := range sourceAgents {
									ag := ag
									active := a.agentHitAgent == ag.Agent
									row := ui.Row(c.Key("flow-ag-"+ag.Agent)).FillWidth().Height(32).Padding(0, 8).Gap(7).
										Radius(9).AlignItems(ui.Center).Justify(ui.End).Cursor(ui.CursorPointer).Focusable().
										OnClick(func() {
											if active {
												a.agentHitAgent = ""
											} else {
												a.agentHitAgent = ag.Agent
											}
											a.refreshCurrentPage()
										})
									if active {
										row.Background(p.Selected).Border(1, p.BorderStrong)
									} else if row.Hovered() || row.FocusVisible() {
										row.Background(p.Well)
									}
									row.Children(func() {
										ui.Column(c).MinWidth(0).AlignItems(ui.End).Children(func() {
											ui.Text(c, ag.Agent).FontSize(12).FontWeight(600).TextColor(p.Ink).SingleLine().Ellipsis("…")
											ui.Text(c, fmt.Sprintf("%d → %d", ag.Calls, ag.Hits+ag.Writes)).
												Font("JetBrains Mono").FontSize(10).TextColor(p.Muted).SingleLine()
										})
										ui.Row(c).Size(22, 22).Radius(11).Background(p.Card).Border(1, p.Border).Center().Shrink(0).Children(func() {
											components.Icon(c, connectorIcon(ag.Agent)).Size(12, 12).TextColor(p.Ink)
										})
									})
								}
							})

							// Center Bézier River Canvas + SmashMem Gate Hub Disc
							ui.Box(c).Grow(1).MinWidth(114).Height(180).Center().
								Draw(func(pt *ui.Painter, r ui.Rect) {
									drawAgentStreamlineRiver(pt, r, p, agentSpecs, stageSpecs, reduceMotion)
								}).
								Children(func() {
									ui.Row(c).Size(32, 32).Radius(16).Background(p.Card).
										Border(1, p.Ok.Mix(p.Border, 0.35)).Center().Children(func() {
										components.Icon(c, smashBrandSVG).Size(16, 16).TextColor(p.Ok)
									})
								})

							// Right Memory Stage Nodes
							ui.Column(c).Width(148).Shrink(0).Justify(ui.Center).Gap(4).Children(func() {
								for _, st := range stageDefs {
									st := st
									active := a.agentHitFacet == st.key || (st.key == "passthrough" && a.agentHitFacet == "withheld")
									row := ui.Row(c.Key("flow-st-"+st.key)).FillWidth().Height(32).Padding(0, 8).Gap(7).
										Radius(9).AlignItems(ui.Center).Cursor(ui.CursorPointer).Focusable().
										OnClick(func() {
											if active {
												a.agentHitFacet = "all"
											} else {
												a.agentHitFacet = st.key
											}
										})
									if active {
										row.Background(p.Selected).Border(1, p.BorderStrong)
									} else if row.Hovered() || row.FocusVisible() {
										row.Background(p.Well)
									}
									row.Children(func() {
										ui.Row(c).Size(20, 20).Radius(10).Background(p.Card).Border(1, p.Border).Center().Shrink(0).Children(func() {
											ui.Box(c).Size(7, 7).Radius(4).Background(st.col)
										})
										ui.Column(c).MinWidth(0).Grow(1).Children(func() {
											ui.Text(c, st.title).FontSize(11.5).FontWeight(600).TextColor(p.Ink).SingleLine().Ellipsis("…")
											ui.Text(c, fmt.Sprint(st.count)).Font("JetBrains Mono").FontSize(10).TextColor(p.Muted).SingleLine()
										})
									})
								}
							})
						})
					})
				})

				// 2. Facet Filter Pills + Search + Flowing Call Stream
				ui.Row(c).FillWidth().Wrap().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
					facets := []struct {
						key   string
						label string
						count int
					}{
						{"all", "All", sum.Total},
						{"verified", "Cl_T Verified", sum.VerifiedHits},
						{"trace", "M0 & Trace", sum.TraceHits},
						{"passthrough", "0-Hit", sum.Passthroughs},
					}
					if sum.Withheld > 0 || a.agentHitFacet == "withheld" {
						facets = append(facets, struct {
							key   string
							label string
							count int
						}{"withheld", "Withheld", sum.Withheld})
					}
					facets = append(facets, struct {
						key   string
						label string
						count int
					}{"write", "Writes", sum.Writes})

					ui.Row(c).Wrap().AlignItems(ui.Center).Gap(4).Children(func() {
						for _, fc := range facets {
							fc := fc
							pillTab(c, p, fmt.Sprintf("%s · %d", fc.label, fc.count), a.agentHitFacet == fc.key, func() {
								if a.agentHitFacet == fc.key && fc.key != "all" {
									a.agentHitFacet = "all"
								} else {
									a.agentHitFacet = fc.key
								}
							})
						}
						if a.agentHitAgent != "" || a.agentHitFacet != "all" || strings.TrimSpace(a.agentHitQuery) != "" {
							quietButton(c, p, nil, "Clear filters", func() {
								a.agentHitAgent = ""
								a.agentHitFacet = "all"
								a.agentHitQuery = ""
								a.refreshCurrentPage()
							})
						}
					})
					components.TextBox(c, &a.agentHitQuery, components.TextBoxOptions{LeadingIcon: lucide.Search()}).
						Label("Filter agent hits").Placeholder("Filter hits, IDs or queries…").
						Width(238).Height(30).Radius(15).OnChange(a.refreshCurrentPage)
				})

				var visibleHits []store.AgentHit
				for _, h := range a.agentHitFeed.Hits {
					fk := agentHitFacetOf(h)
					switch a.agentHitFacet {
					case "", "all":
						visibleHits = append(visibleHits, h)
					case "withheld":
						if fk == "withheld" {
							visibleHits = append(visibleHits, h)
						}
					case "passthrough":
						if h.Lane == "passthrough" && fk != "withheld" {
							visibleHits = append(visibleHits, h)
						}
					default:
						if h.Lane == a.agentHitFacet {
							visibleHits = append(visibleHits, h)
						}
					}
				}

				ui.Column(c).FillWidth().Radius(14).Background(p.Card).Border(1, p.Border).Clip().Children(func() {
					if len(visibleHits) == 0 {
						ui.Text(c, "No matching agent memory calls in this window.").
							FontSize(13).TextColor(p.Muted).Padding(18, 18)
						return
					}
					limit := min(len(visibleHits), 12)
					for idx := 0; idx < limit; idx++ {
						h := visibleHits[idx]
						a.renderFlowingAgentCallRow(c, p, h, idx > 0)
					}
				})

				// 3. Session sources directory
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(12).Padding(4, 0, 0, 0).Children(func() {
					sectionTitle(c, p, "Session sources")
					ui.Spacer(c)
				})
				if len(a.status.Adapters) == 0 {
					ui.Text(c, "No agent connectors available.").TextColor(p.Muted)
				}
				for _, agent := range a.status.Adapters {
					ui.Row(c.Key(agent.Name)).FillWidth().Gap(14).AlignItems(ui.Center).Radius(16).Background(p.Card).Border(1, p.Border).Padding(14, 18).Children(func() {
						components.Icon(c, connectorIcon(agent.Name)).Size(20, 20).TextColor(p.Ink)
						ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
							ui.Text(c, agent.DisplayName).FontSize(14.5).FontWeight(500).TextColor(p.Ink)
							ui.Text(c, fmt.Sprintf("%d threads · %s", a.status.Stats.ThreadsBySource[agent.Name], agent.Format)).FontSize(12.5).TextColor(p.Muted)
						})
						quietButton(c, p, lucide.MessagesSquare(), "Browse threads", func() {
							a.threadFilter, a.threadListSearch, a.threadPage = agent.Name, "", 0
							a.selectPage(pageThreads)
						})
					})
				}
			})
		})
	})
}

func formatHitTimestamp(ts time.Time) string {
	loc := ts.Local()
	now := time.Now().Local()
	if loc.Year() == now.Year() && loc.YearDay() == now.YearDay() {
		return loc.Format("15:04:05")
	}
	return loc.Format("01-02 15:04")
}

func (a *application) renderFlowingAgentCallRow(c *ui.Context, p deskColors, h store.AgentHit, withTopBorder bool) {
	expanded := a.agentHitSelected == h.ID
	item := ui.Column(c.Key(fmt.Sprintf("flow-hit-%d", h.ID))).FillWidth()
	if withTopBorder {
		item.BorderWidth(1, 0, 0, 0).BorderColor(p.Border)
	}
	item.Children(func() {
		row := ui.Row(c).FillWidth().Padding(10, 14).Gap(12).AlignItems(ui.Center).
			Cursor(ui.CursorPointer).Focusable().
			OnClick(func() {
				if expanded {
					a.agentHitSelected = 0
				} else {
					a.agentHitSelected = h.ID
				}
			})
		if expanded {
			row.Background(p.Selected)
		} else if row.Hovered() || row.FocusVisible() {
			row.Background(p.CardHover)
		}
		row.Children(func() {
			ui.Text(c, formatHitTimestamp(h.CreatedAt)).
				Font("JetBrains Mono").FontSize(11).TextColor(p.Muted).Width(74).Shrink(0)

			// Agent -> Stage Route
			ui.Row(c).Width(166).Shrink(0).AlignItems(ui.Center).Gap(6).Children(func() {
				ui.Row(c).Size(20, 20).Radius(10).Background(p.Well).Center().Shrink(0).Children(func() {
					components.Icon(c, connectorIcon(h.Agent)).Size(11, 11).TextColor(p.Ink)
				})
				ui.Text(c, h.Agent).FontSize(12.5).FontWeight(600).TextColor(p.Ink).SingleLine().Ellipsis("…").MinWidth(0)
				ui.Text(c, "→").FontSize(11.5).TextColor(p.Muted)
				stageCol := p.Ok
				switch agentHitFacetOf(h) {
				case "withheld":
					stageCol = p.Danger
				case "trace":
					stageCol = p.LayerE
				case "passthrough":
					stageCol = p.Muted
				case "write":
					stageCol = p.Ink
				}
				ui.Text(c, agentStageShort(h)).FontSize(11.5).FontWeight(600).TextColor(stageCol).SingleLine()
			})

			// Action + Query + Workspace
			summaryText := shortWorkspaceName(h.Workspace)
			if strings.TrimSpace(h.Query) != "" {
				summaryText = h.Query + " · " + summaryText
			}
			ui.Row(c).Grow(1).MinWidth(120).AlignItems(ui.Center).Gap(7).Children(func() {
				ui.Text(c, h.Action).Font("JetBrains Mono").FontSize(11.5).FontWeight(500).TextColor(p.Ink).Shrink(0)
				ui.Text(c, summaryText).FontSize(12).TextColor(p.Muted).SingleLine().Ellipsis("…").MinWidth(0)
			})

			// Matched / Withheld / Passthrough pills
			ui.Row(c).AlignItems(ui.Center).Gap(5).Shrink(0).Children(func() {
				for i, wd := range h.WithheldDocs {
					if i >= 2 {
						break
					}
					softTag(c, p, "danger", "withheld "+wd)
				}
				for i, md := range h.MatchedDocs {
					if i >= 2 {
						break
					}
					softTag(c, p, "ok", md)
				}
				if len(h.WithheldDocs) == 0 && len(h.MatchedDocs) == 0 && h.Outcome == "empty" {
					softTag(c, p, "neutral", "0 B passthrough")
				}
			})

			ui.Text(c, fmt.Sprintf("%s · %.1f ms", formatCompactBytes(h.PayloadBytes), h.DurationMs)).
				Font("JetBrains Mono").FontSize(11).TextColor(p.Muted).Width(94).Shrink(0)
		})

		if expanded {
			a.renderConnectedFiveStepPipeline(c, p, h)
		}
	})
}

func (a *application) renderConnectedFiveStepPipeline(c *ui.Context, p deskColors, h store.AgentHit) {
	fk := agentHitFacetOf(h)
	gateVal := agentStageShort(h)
	gateCol := p.Ok
	if len(h.WithheldDocs) > 0 {
		gateVal = "withheld " + strings.Join(h.WithheldDocs, ", ")
		gateCol = p.Danger
	} else if len(h.MatchedDocs) > 0 {
		gateVal = strings.Join(h.MatchedDocs, ", ")
		if fk == "trace" {
			gateCol = p.LayerE
		}
	} else if h.Outcome == "empty" {
		gateVal = "0 B passthrough"
		gateCol = p.Muted
	}

	wsVal := shortWorkspaceName(h.Workspace)
	if strings.TrimSpace(wsVal) == "" {
		wsVal = "All workspaces"
	}
	sessVal := h.ThreadID
	if sessVal == "" {
		sessVal = "Standalone tool call"
	}

	steps := []struct {
		num   string
		title string
		sub   string
		col   ui.Color
	}{
		{"1", "Agent Request", fmt.Sprintf("%s (%s) · %s", h.Agent, strings.ToUpper(h.Transport), h.Action), p.Ink},
		{"2", "Workspace Gate", wsVal, p.Ink},
		{"3", "Cl_T / M0 Gate", gateVal, gateCol},
		{"4", "Payload & Latency", fmt.Sprintf("%s · %.1f ms", formatCompactBytes(h.PayloadBytes), h.DurationMs), p.Ink},
		{"5", "Execution Session", sessVal, p.Muted},
	}

	ui.Column(c).FillWidth().Padding(11, 16, 13, 16).Gap(9).
		Background(p.Well).BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Start).Gap(6).Children(func() {
			for i, st := range steps {
				i, st := i, st
				ui.Column(c).Grow(1).MinWidth(0).Gap(5).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
						ui.Row(c).Size(20, 20).Radius(10).Background(p.Card).Border(1, st.col.Alpha(0.55)).
							Center().Shrink(0).Children(func() {
							ui.Text(c, st.num).Font("JetBrains Mono").FontSize(10.5).FontWeight(600).TextColor(st.col)
						})
						if i < len(steps)-1 {
							ui.Box(c).Grow(1).Height(1).Background(p.BorderStrong)
						}
					})
					ui.Text(c, st.title).FontSize(11.5).FontWeight(600).TextColor(p.Ink).SingleLine().Ellipsis("…")
					ui.Text(c, st.sub).Font("JetBrains Mono").FontSize(10.5).TextColor(st.col).SingleLine().Ellipsis("…")
				})
			}
		})

		if h.ThreadID != "" || (len(h.MatchedDocs) > 0 && strings.HasPrefix(h.MatchedDocs[0], "mem-")) {
			ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Children(func() {
				if len(h.MatchedDocs) > 0 && strings.HasPrefix(h.MatchedDocs[0], "mem-") {
					docID := h.MatchedDocs[0]
					quietButton(c, p, lucide.BookOpen(), "Open "+docID, func() { a.openMemoryByDoc(docID) })
				}
				if h.ThreadID != "" {
					tid := h.ThreadID
					quietButton(c, p, lucide.MessagesSquare(), "Open execution trace", func() { a.openThreadByID(tid) })
				}
			})
		}
	})
}
