package tui_test

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/pi-dal/smashmem/internal/api"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
	"github.com/pi-dal/smashmem/internal/tui"
)

func execCmd(m tea.Model, cmd tea.Cmd) tea.Model {
	if cmd == nil {
		return m
	}
	msg := cmd()
	if msg == nil {
		return m
	}
	next, nextCmd := m.Update(msg)
	if nextCmd != nil {
		return execCmd(next, nextCmd)
	}
	return next
}

func TestTUIAllSixTabsBacktraceClosureAndGuard(t *testing.T) {
	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srvPG.Stop)

	ctx := context.Background()
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	t.Cleanup(cleanup)

	s := store.New(pool, "tui-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	_, err = s.AddMemory(ctx, store.AddMemoryInput{
		Doc:      "mem-tui-1",
		Title:    "TUI Three-Layer Decision",
		Body:     "Verify TUI renders D/E/M0 graph, memories, guard, and OpenAPI routes.",
		UnitType: "decision",
		Labels:   []string{"tui", "smash"},
	})
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	imp := importers.NewManager(s, cfg.Sources)
	llmSvc := llm.New(s, cfg.LLM)
	_, _ = llmSvc.RefreshWorkingMemory(ctx, "")
	httpSrv := api.New(cfg, s, imp, llmSvc, "16.16")
	ts := httptest.NewServer(httpSrv.Handler())
	t.Cleanup(ts.Close)

	var m tea.Model = tui.NewModel(ts.URL)
	m = execCmd(m, m.Init())

	// Graph tab (default) renders our 3-layer node and supports Backtrace ('b') + Closure ('c')
	vGraph := m.View()
	if !strings.Contains(vGraph, "TUI Three-Layer Decision") || !strings.Contains(vGraph, "Three-Layer Graph") {
		t.Fatalf("expected Graph tab to render seeded memory, got:\n%s", vGraph)
	}
	m, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'b'}})
	m = execCmd(m, cmd)
	if !strings.Contains(m.View(), "Analyzer") {
		t.Fatalf("expected backtrace analyzer output in Graph tab, got:\n%s", m.View())
	}
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'c'}})
	m = execCmd(m, cmd)
	if !strings.Contains(m.View(), "Closure Cl_T") {
		t.Fatalf("expected Closure Cl_T output in Graph tab, got:\n%s", m.View())
	}

	// Verify all 6 tabs render cleanly
	checks := []struct {
		key  rune
		want string
	}{
		{'1', "Working Memory"},
		{'3', "Memories · Layer D"},
		{'4', "Threads · M0+E"},
		{'5', "Write Guard"},
		{'6', "OpenAPI 3.1 Routes"},
	}
	for _, ck := range checks {
		m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{ck.key}})
		m = execCmd(m, cmd)
		if !strings.Contains(m.View(), ck.want) {
			t.Fatalf("tab %q missing %q:\n%s", string(ck.key), ck.want, m.View())
		}
	}

	// Evaluate Write Guard on tab 5
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'5'}})
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = execCmd(m, cmd)
	if !strings.Contains(m.View(), "ALLOWED") {
		t.Fatalf("expected ALLOWED verdict on Guard tab, got:\n%s", m.View())
	}
}
