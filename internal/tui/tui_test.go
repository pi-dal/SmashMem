package tui_test

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/buildsense-ai/pledge-mem/pgstore"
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

	// Seed a multi-turn thread so TUI Threads rich conversation preview is verified.
	l1 := "[user step=1] Explain SMASH closure reproof\n"
	l2 := "[tool_call step=2] bash go test ./pgstore\n"
	l3 := "[assistant step=3] Closure reproof executes inside one REPEATABLE READ snapshot.\n"
	raw := []byte(l1 + l2 + l3)
	_ = s.PG().PutSource(ctx, s.Scope(), "src-tui-th", raw)
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-tui-1", Source: "src-tui-th", Start: 0, End: len(l1), Body: l1})
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-tui-2", Source: "src-tui-th", Start: len(l1), End: len(l1) + len(l2), Body: l2})
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-tui-3", Source: "src-tui-th", Start: len(l1) + len(l2), End: len(raw), Body: l3})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-tui-th", pgstore.HGArtifact{ID: "a-1", Kind: pgstore.HGMessage, Step: 1, Body: "Explain SMASH closure reproof", ProjectionID: "p-tui-1"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-tui-th", pgstore.HGArtifact{ID: "a-2", Kind: pgstore.HGToolCall, Step: 2, Body: "bash go test ./pgstore", ProjectionID: "p-tui-2"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-tui-th", pgstore.HGArtifact{ID: "a-3", Kind: pgstore.HGMessage, Step: 3, Body: "Closure reproof executes inside one REPEATABLE READ snapshot.", ProjectionID: "p-tui-3"})
	_ = s.UpsertThread(ctx, store.Thread{
		ThreadID: "pi:tui-1", SourceKind: "pi", SourceID: "src-tui-th", SessionID: "sess-tui-th",
		Title: "Explain SMASH closure reproof", Workspace: "/Users/pi-dal/Developer/SMASH", TurnCount: 3, ArtifactCount: 3,
	})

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
		{'4', "● YOU"},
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

	// Verify TUI Threads tab renders Assistant + Tool call + supports hiding tools ('t') and focusing transcript ('l')
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'4'}})
	m = execCmd(m, cmd)
	vTh := m.View()
	if !strings.Contains(vTh, "◆ ASSISTANT") || !strings.Contains(vTh, "⚙ bash") {
		t.Fatalf("expected rich You/Assistant/Tool preview in TUI Threads, got:\n%s", vTh)
	}
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'t'}})
	if strings.Contains(m.View(), "⚙ bash") {
		t.Fatalf("expected 't' to hide tool steps in TUI Threads")
	}

	// Evaluate Write Guard on tab 5
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'5'}})
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = execCmd(m, cmd)
	if !strings.Contains(m.View(), "ALLOWED") {
		t.Fatalf("expected ALLOWED verdict on Guard tab, got:\n%s", m.View())
	}
}

func TestTUIStatusShowsLLMBudgetBadge(t *testing.T) {
	t.Setenv("SMASHMEM_MAGPIE_BIN", "/nonexistent-magpie-bin")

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

	s := store.New(pool, "tui-llm-badge")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if err := s.RecordLLMUsage(ctx, store.LLMUsageEntry{
		TaskKind:     "distill",
		Provider:     "openai",
		Model:        "gpt-4o-mini",
		Status:       "ok",
		InputTokens:  900,
		OutputTokens: 300,
	}); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.LLM = config.LLMConfig{
		Enabled:  true,
		Provider: "openai",
		BaseURL:  "http://127.0.0.1:9/v1",
		APIKey:   "sk-test",
		Model:    "gpt-4o-mini",
		Limits: config.LLMLimitsConfig{
			Enabled:   true,
			Window:    "day",
			MaxTokens: 1000,
		},
	}
	imp := importers.NewManager(s, cfg.Sources)
	llmSvc := llm.New(s, cfg.LLM)
	httpSrv := api.New(cfg, s, imp, llmSvc, "16.16")
	ts := httptest.NewServer(httpSrv.Handler())
	t.Cleanup(ts.Close)

	var m tea.Model = tui.NewModel(ts.URL)
	m = execCmd(m, m.Init())
	m, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'1'}})
	m = execCmd(m, cmd)

	view := m.View()
	if !strings.Contains(view, "Budget paused") {
		t.Fatalf("expected TUI view to surface 'Budget paused' badge when LLM limit is tripped, got:\n%s", view)
	}
}
