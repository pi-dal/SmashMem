package tui_test

import (
	"context"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/pi-dal/smashmem/internal/api"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
	"github.com/pi-dal/smashmem/internal/tui"
)

func setupMarkdownTUIServer(t *testing.T) *httptest.Server {
	t.Helper()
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

	s := store.New(pool, "tui-md-hover-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	mdBody := strings.Join([]string{
		"# SmashMem 架构总览",
		"",
		"这是一个包含 **粗体重点**、`inline_code` 与 [文档链接](https://smashmem.dev) 的记忆条目。",
		"",
		"## 核心约束",
		"- 支持 **中英文混排** 自动折行",
		"- [x] 严格校验 `Cl_T` 闭包",
		"> 引用块：永远保留从 Layer-D 到 M0 的完整溯源链。",
		"",
		"```go",
		"func VerifyClosure(doc string) error {",
		"    return nil",
		"}",
		"```",
		"",
		"---",
		"结束段落。",
	}, "\n")

	for _, id := range []string{"mem-md-1", "mem-md-2", "mem-md-3"} {
		_, err := s.AddMemory(ctx, store.AddMemoryInput{
			Doc:      id,
			Title:    "Markdown 渲染验证 " + id,
			Body:     mdBody,
			UnitType: "decision",
			Labels:   []string{"markdown", "tui"},
		})
		if err != nil {
			t.Fatalf("AddMemory: %v", err)
		}
	}

	_, _ = s.PutWorkingMemory(ctx, "2026-04-16", mdBody, "feynman")

	l1 := "[user step=1] 请给我一段 Markdown 示例\n"
	l2 := "[assistant step=2] " + strings.ReplaceAll(mdBody, "\n", " ") + "\n"
	raw := []byte(l1 + l2)
	_ = s.PG().PutSource(ctx, s.Scope(), "src-md-th", raw)
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-md-1", Source: "src-md-th", Start: 0, End: len(l1), Body: l1})
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-md-2", Source: "src-md-th", Start: len(l1), End: len(raw), Body: l2})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-md-th", pgstore.HGArtifact{ID: "a-md-1", Kind: pgstore.HGMessage, Step: 1, Body: "请给我一段 Markdown 示例", ProjectionID: "p-md-1"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-md-th", pgstore.HGArtifact{ID: "a-md-2", Kind: pgstore.HGMessage, Step: 2, Body: mdBody, ProjectionID: "p-md-2"})
	_ = s.UpsertThread(ctx, store.Thread{
		ThreadID: "pi:md-1", SourceKind: "pi", SourceID: "src-md-th", SessionID: "sess-md-th",
		Title: "Markdown 对话渲染测试", Workspace: "/Users/pi-dal/Developer/SmashMem", TurnCount: 2, ArtifactCount: 2,
	})

	cfg := config.Default()
	imp := importers.NewManager(s, cfg.Sources)
	llmSvc := llm.New(s, cfg.LLM)
	httpSrv := api.New(cfg, s, imp, llmSvc, "16.16")
	ts := httptest.NewServer(httpSrv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func TestTUIMarkdownRendering(t *testing.T) {
	ts := setupMarkdownTUIServer(t)

	var m tea.Model = tui.NewModel(ts.URL)
	m = execCmd(m, m.Init())
	m, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 34})

	// Check Home (Working Memory), Memories (Detail), and Threads (Assistant)
	for _, tc := range []struct {
		key  rune
		name string
	}{
		{'1', "Home"},
		{'3', "Memories"},
		{'4', "Threads"},
	} {
		var cmd tea.Cmd
		m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{tc.key}})
		m = execCmd(m, cmd)

		v := m.View()
		assertStrictFrameBounds(t, tc.name+" 120x34", v, 120, 34)
		plain := ansi.Strip(v)
		if os.Getenv("TUI_DUMP_MD") == "1" {
			t.Logf("\n=== MD %s ===\n%s", tc.name, plain)
		}

		if strings.Contains(plain, "# SmashMem 架构总览") {
			t.Errorf("[%s] raw '# ' heading syntax was not rendered:\n%s", tc.name, plain)
		}
		if strings.Contains(plain, "**粗体重点**") {
			t.Errorf("[%s] raw '**bold**' syntax was not rendered:\n%s", tc.name, plain)
		}
		if strings.Contains(plain, "```go") {
			t.Errorf("[%s] raw fenced code block delimiter was not rendered:\n%s", tc.name, plain)
		}
		if !strings.Contains(plain, "SmashMem 架构总览") || !strings.Contains(plain, "粗体重点") || !strings.Contains(plain, "inline_code") {
			t.Errorf("[%s] rendered markdown lost expected content:\n%s", tc.name, plain)
		}
		if !strings.Contains(plain, "•") || !strings.Contains(plain, "▎") {
			t.Errorf("[%s] expected rendered bullet (•) and blockquote/heading bar (▎):\n%s", tc.name, plain)
		}
	}

	// Verify narrow 80x24 markdown rendering also respects strict bounds
	m, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	for _, k := range []rune{'1', '3', '4'} {
		var cmd tea.Cmd
		m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{k}})
		m = execCmd(m, cmd)
		assertStrictFrameBounds(t, "md 80x24", m.View(), 80, 24)
	}
}

func TestTUIHoverFeedback(t *testing.T) {
	prevProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(prevProfile) })

	ts := setupMarkdownTUIServer(t)

	var m tea.Model = tui.NewModel(ts.URL)
	m = execCmd(m, m.Init())
	m, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 34})

	baseView := m.View()

	// 1. Hover over inactive tab "3 Memories" changes styling without switching tabs
	tx, ty, ok := findVisualCoords(baseView, "3 Memories")
	if !ok {
		t.Fatalf("could not find '3 Memories' tab")
	}
	m, _ = m.Update(tea.MouseMsg{X: tx, Y: ty, Action: tea.MouseActionMotion})
	hoverTabView := m.View()
	if hoverTabView == baseView {
		t.Fatalf("expected hovering inactive tab '3 Memories' at (%d,%d) to visually highlight it", tx, ty)
	}
	if !strings.Contains(ansi.Strip(hoverTabView), "Three-Layer Graph") {
		t.Fatalf("hovering tab must not switch active tab")
	}

	// 2. Hover over an unselected list row in Graph changes styling without moving selection
	rx, ry, ok := findVisualCoords(baseView, "mem-md-2")
	if !ok {
		t.Fatalf("could not find unselected row 'mem-md-2'")
	}
	m, _ = m.Update(tea.MouseMsg{X: rx, Y: ry, Action: tea.MouseActionMotion})
	hoverRowView := m.View()
	if hoverRowView == baseView {
		t.Fatalf("expected hovering unselected row at (%d,%d) to visually highlight it", rx, ry)
	}

	// 3. Hover over an action chip ("b Backtrace") changes styling
	cx, cy, ok := findVisualCoords(baseView, "b Backtrace")
	if !ok {
		t.Fatalf("could not find 'b Backtrace' chip")
	}
	m, _ = m.Update(tea.MouseMsg{X: cx, Y: cy, Action: tea.MouseActionMotion})
	hoverChipView := m.View()
	if hoverChipView == baseView || hoverChipView == hoverRowView {
		t.Fatalf("expected hovering action chip 'b Backtrace' at (%d,%d) to visually highlight it", cx, cy)
	}

	// 4. Hover over a connected edge in Graph inspector changes styling
	ex, ey, ok := findVisualCoords(baseView, "→ ")
	if ok {
		m, _ = m.Update(tea.MouseMsg{X: ex, Y: ey, Action: tea.MouseActionMotion})
		hoverEdgeView := m.View()
		if hoverEdgeView == baseView || hoverEdgeView == hoverChipView {
			t.Fatalf("expected hovering graph edge at (%d,%d) to visually highlight it", ex, ey)
		}
	}

	assertStrictFrameBounds(t, "hover 120x34", m.View(), 120, 34)
}
