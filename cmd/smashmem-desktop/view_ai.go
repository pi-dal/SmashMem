package main

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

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

func (a *application) viewAgents(c *ui.Context, p deskColors) {
	readingPage(c, func() {
		pageTitle(c, p, pageAgents)
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(12).Children(func() {
			sectionTitle(c, p, "Session sources")
			ui.Spacer(c)
			quietButton(c, p, lucide.Plug(), "Connections", func() { a.settingsTab = settingsConnectors; a.selectPage(pageSettings) })
		})
		if len(a.status.Adapters) == 0 {
			ui.Text(c, "No agent connectors available.").TextColor(p.Muted)
		}
		for _, agent := range a.status.Adapters {
			ui.Row(c.Key(agent.Name)).FillWidth().Gap(14).AlignItems(ui.Center).Radius(16).Border(1, p.Border).Padding(16, 20).Children(func() {
				components.Icon(c, connectorIcon(agent.Name)).Size(22, 22).TextColor(p.Ink)
				ui.Column(c).Grow(1).MinWidth(0).Gap(6).Children(func() {
					ui.Text(c, agent.DisplayName).FontSize(15).FontWeight(500).TextColor(p.Ink)
					ui.Text(c, fmt.Sprintf("%d threads · %s", a.status.Stats.ThreadsBySource[agent.Name], agent.Format)).FontSize(13).TextColor(p.Muted)
				})
				quietButton(c, p, lucide.MessagesSquare(), "Browse threads", func() {
					a.threadFilter, a.threadListSearch, a.threadPage = agent.Name, "", 0
					a.selectPage(pageThreads)
				})
			})
		}
	})
}
