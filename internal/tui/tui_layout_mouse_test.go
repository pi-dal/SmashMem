package tui_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/pi-dal/smashmem/internal/api"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
	"github.com/pi-dal/smashmem/internal/tui"
)

func setupRichTUIServer(t *testing.T) (*httptest.Server, *store.Store) {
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

	s := store.New(pool, "tui-ux-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	// Seed 24 memories with mixed CJK + English titles and long multi-paragraph bodies
	for i := 1; i <= 24; i++ {
		title := fmt.Sprintf("Feynman 决策 #%02d — 自动刷新工作记忆与三层图谱对齐策略", i)
		var bodyLines []string
		for p := 1; p <= 28; p++ {
			bodyLines = append(bodyLines, fmt.Sprintf("段落 %02d: 这是关于内存 #%02d 的详细中文与 English 混合说明，用于验证终端折行与滚动窗口不会撑破布局边界。", p, i))
		}
		_, err := s.AddMemory(ctx, store.AddMemoryInput{
			Doc:      fmt.Sprintf("mem-ux-%02d", i),
			Title:    title,
			Body:     strings.Join(bodyLines, "\n"),
			UnitType: "decision",
			Labels:   []string{"tui", "cjk", "alignment"},
		})
		if err != nil {
			t.Fatalf("AddMemory #%d: %v", i, err)
		}
	}

	// Add a pending proposal for Home approval/rejection testing
	_, err = s.AddProposal(ctx, store.Proposal{
		ProposalID: "prop-ux-1",
		Kind:       "memory",
		Status:     "pending",
		Title:      "提议：开启 TUI 鼠标点击与滚轮支持",
		Body:       "在终端界面中启用 Bubble Tea 鼠标事件，允许点击标签、列表、过滤按钮与滚轮分栏滚动。",
		UnitType:   "decision",
		Labels:     []string{"tui", "mouse"},
	})
	if err != nil {
		t.Fatalf("AddProposal: %v", err)
	}

	// Seed multi-turn threads (pi and codex) with CJK + long text
	for _, spec := range []struct {
		id, src, title string
	}{
		{"pi:ux-1", "pi", "排查 SmashMem TUI 中文宽字符对齐与溢出问题"},
		{"codex:ux-2", "codex", "Add mouse wheel and clickable chips to terminal workbench"},
	} {
		l1 := "[user step=1] 请帮我优化 smashmem tui 的对齐与交互体验\n"
		l2 := "[tool_call step=2] bash go test -v ./internal/tui/...\n"
		l3 := "[assistant step=3] " + strings.Repeat("已完成宽字符截断与双栏视口裁剪检查。", 12) + "\n"
		raw := []byte(l1 + l2 + l3)
		srcID := "src-" + spec.id
		sessID := "sess-" + spec.id
		_ = s.PG().PutSource(ctx, s.Scope(), srcID, raw)
		_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p1-" + spec.id, Source: srcID, Start: 0, End: len(l1), Body: l1})
		_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p2-" + spec.id, Source: srcID, Start: len(l1), End: len(l1) + len(l2), Body: l2})
		_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p3-" + spec.id, Source: srcID, Start: len(l1) + len(l2), End: len(raw), Body: l3})
		_ = s.PG().PutArtifact(ctx, s.Scope(), sessID, pgstore.HGArtifact{ID: "a1-" + spec.id, Kind: pgstore.HGMessage, Step: 1, Body: "请帮我优化 smashmem tui 的对齐与交互体验", ProjectionID: "p1-" + spec.id})
		_ = s.PG().PutArtifact(ctx, s.Scope(), sessID, pgstore.HGArtifact{ID: "a2-" + spec.id, Kind: pgstore.HGToolCall, Step: 2, Body: "bash go test -v ./internal/tui/...", ProjectionID: "p2-" + spec.id})
		_ = s.PG().PutArtifact(ctx, s.Scope(), sessID, pgstore.HGArtifact{ID: "a3-" + spec.id, Kind: pgstore.HGMessage, Step: 3, Body: strings.Repeat("已完成宽字符截断与双栏视口裁剪检查。", 12), ProjectionID: "p3-" + spec.id})
		_ = s.UpsertThread(ctx, store.Thread{
			ThreadID: spec.id, SourceKind: spec.src, SourceID: srcID, SessionID: sessID,
			Title: spec.title, Workspace: "/Users/pi-dal/Developer/SmashMem", TurnCount: 3, ArtifactCount: 3,
		})
	}

	// Seed long Working Memory with CJK lines
	var wmLines []string
	for i := 1; i <= 40; i++ {
		wmLines = append(wmLines, fmt.Sprintf("- 简报条目 %02d: SmashMem 保持 D -> E -> M0 闭包可验证链，所有面板支持独立滚动。", i))
	}
	_, _ = s.PutWorkingMemory(ctx, "2026-04-16", strings.Join(wmLines, "\n"), "test-fixture")

	cfg := config.Default()
	imp := importers.NewManager(s, cfg.Sources)
	llmSvc := llm.New(s, cfg.LLM)
	httpSrv := api.New(cfg, s, imp, llmSvc, "16.16")
	ts := httptest.NewServer(httpSrv.Handler())
	t.Cleanup(ts.Close)
	return ts, s
}

// findVisualCoords locates the first visual (cellX, lineY) of needle in ANSI-rendered view.
func findVisualCoords(view, needle string) (x, y int, ok bool) {
	lines := strings.Split(view, "\n")
	for row, line := range lines {
		plain := ansi.Strip(line)
		idx := strings.Index(plain, needle)
		if idx >= 0 {
			prefix := plain[:idx]
			return ansi.StringWidth(prefix) + 1, row, true
		}
	}
	return 0, 0, false
}

func assertStrictFrameBounds(t *testing.T, label, view string, width, height int) {
	t.Helper()
	lines := strings.Split(view, "\n")
	if len(lines) > height {
		t.Errorf("[%s] rendered height %d exceeds terminal height %d", label, len(lines), height)
	}
	for i, line := range lines {
		w := ansi.StringWidth(line)
		if w > width {
			t.Errorf("[%s] line %d width %d exceeds terminal width %d: %q", label, i, w, width, ansi.Strip(line))
			break
		}
	}
}

func TestTUILayoutStrictBoundsAndCJKAlignment(t *testing.T) {
	ts, _ := setupRichTUIServer(t)

	var m tea.Model = tui.NewModel(ts.URL)
	m = execCmd(m, m.Init())

	sizes := []struct{ w, h int }{
		{80, 24},
		{100, 30},
		{120, 36},
	}
	tabKeys := []rune{'1', '2', '3', '4', '5', '6'}

	for _, sz := range sizes {
		m, _ = m.Update(tea.WindowSizeMsg{Width: sz.w, Height: sz.h})
		for _, k := range tabKeys {
			var cmd tea.Cmd
			m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{k}})
			m = execCmd(m, cmd)
			v := m.View()
			assertStrictFrameBounds(t, fmt.Sprintf("%dx%d tab=%c", sz.w, sz.h, k), v, sz.w, sz.h)
			if os.Getenv("TUI_DUMP_FRAMES") == "1" && (sz.w == 80 || sz.w == 120) {
				t.Logf("\n=== %dx%d tab=%c ===\n%s", sz.w, sz.h, k, ansi.Strip(v))
			}
		}
	}

	// Also verify bounds while search bar and help overlay are open at narrow 80x24
	m, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'/'}})
	assertStrictFrameBounds(t, "80x24 search-open", m.View(), 80, 24)
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
	assertStrictFrameBounds(t, "80x24 help-open", m.View(), 80, 24)
}

func TestTUIMouseNavigationClickAndWheel(t *testing.T) {
	ts, _ := setupRichTUIServer(t)

	var m tea.Model = tui.NewModel(ts.URL)
	m = execCmd(m, m.Init())
	m, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 34})

	// 1. Click "3 Memories" tab in header
	x, y, ok := findVisualCoords(m.View(), "3 Memories")
	if !ok {
		t.Fatalf("could not find '3 Memories' tab in view:\n%s", ansi.Strip(m.View()))
	}
	var cmd tea.Cmd
	m, cmd = m.Update(tea.MouseMsg{X: x, Y: y, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	m = execCmd(m, cmd)
	if !strings.Contains(ansi.Strip(m.View()), "Memories · Layer D") {
		t.Fatalf("clicking '3 Memories' at (%d,%d) did not switch to Memories tab", x, y)
	}

	// 2. Click on a visible memory row below cursor (e.g. #03)
	rx, ry, ok := findVisualCoords(m.View(), "#03")
	if !ok {
		t.Fatalf("could not find '#03' memory row in Memories tab")
	}
	m, cmd = m.Update(tea.MouseMsg{X: rx, Y: ry, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	m = execCmd(m, cmd)
	if !strings.Contains(ansi.Strip(m.View()), "mem-ux-03") {
		t.Fatalf("clicking memory row '#03' at (%d,%d) did not select mem-ux-03", rx, ry)
	}

	// 3. Mouse wheel down over right detail pane scrolls the memory body
	beforeRight := ansi.Strip(m.View())
	m, cmd = m.Update(tea.MouseMsg{X: 95, Y: 14, Action: tea.MouseActionPress, Button: tea.MouseButtonWheelDown})
	m = execCmd(m, cmd)
	m, cmd = m.Update(tea.MouseMsg{X: 95, Y: 14, Action: tea.MouseActionPress, Button: tea.MouseButtonWheelDown})
	m = execCmd(m, cmd)
	afterRight := ansi.Strip(m.View())
	if beforeRight == afterRight {
		t.Fatalf("mouse wheel down over right detail pane did not scroll content")
	}

	// 4. Click "4 Threads" tab and click source filter chip "codex"
	tx, ty, ok := findVisualCoords(m.View(), "4 Threads")
	if !ok {
		t.Fatalf("could not find '4 Threads' tab")
	}
	m, cmd = m.Update(tea.MouseMsg{X: tx, Y: ty, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	m = execCmd(m, cmd)
	fx, fy, ok := findVisualCoords(m.View(), "codex")
	if !ok {
		t.Fatalf("could not find 'codex' filter chip in Threads tab:\n%s", ansi.Strip(m.View()))
	}
	m, cmd = m.Update(tea.MouseMsg{X: fx, Y: fy, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	m = execCmd(m, cmd)
	plainTh := ansi.Strip(m.View())
	if !strings.Contains(plainTh, "[codex]") || strings.Contains(plainTh, "排查 SmashMem TUI") {
		t.Fatalf("clicking 'codex' chip did not filter threads to codex only:\n%s", plainTh)
	}
}

func TestTUIInteractivityAllTabs(t *testing.T) {
	ts, _ := setupRichTUIServer(t)

	var m tea.Model = tui.NewModel(ts.URL)
	m = execCmd(m, m.Init())
	m, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})

	// 1. Memories list must scroll when moving cursor past visible rows (24 items newest-first: #24..#01)
	var cmd tea.Cmd
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'3'}})
	m = execCmd(m, cmd)
	for i := 0; i < 23; i++ {
		m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
		m = execCmd(m, cmd)
	}
	plainMem := ansi.Strip(m.View())
	if !strings.Contains(plainMem, "mem-ux-01") || !strings.Contains(plainMem, "▸ [decision] Feynman 决策 #01") {
		t.Fatalf("expected scrolling Memories list to keep bottom item #01 visible in list and detail:\n%s", plainMem)
	}

	// 1b. Withdraw memory with confirmation ('d' then 'y')
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'d'}})
	if !strings.Contains(ansi.Strip(m.View()), "Confirm Withdraw") {
		t.Fatalf("expected 'd' on Memories tab to show inline withdraw confirmation")
	}
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	m = execCmd(m, cmd)
	if !strings.Contains(ansi.Strip(m.View()), "Memories · Layer D (23)") {
		t.Fatalf("expected confirming withdraw to drop visible memory count to 23:\n%s", ansi.Strip(m.View()))
	}

	// 2. Home tab: approve pending proposal with 'a', and mouse-wheel scroll Working Memory on left
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'1'}})
	m = execCmd(m, cmd)
	if !strings.Contains(ansi.Strip(m.View()), "Pending Proposals (1)") {
		t.Fatalf("expected 1 pending proposal on Home tab")
	}
	wmBefore := ansi.Strip(m.View())
	m, _ = m.Update(tea.MouseMsg{X: 15, Y: 10, Action: tea.MouseActionPress, Button: tea.MouseButtonWheelDown})
	if ansi.Strip(m.View()) == wmBefore {
		t.Fatalf("expected mouse wheel down on Home left pane to scroll Working Memory")
	}
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	m = execCmd(m, cmd)
	if !strings.Contains(ansi.Strip(m.View()), "Pending Proposals (0)") {
		t.Fatalf("expected 'a' to approve proposal and refresh count to 0:\n%s", ansi.Strip(m.View()))
	}

	// 2b. Graph tab: filter layers with 'f' and click connected edge to jump
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'2'}})
	m = execCmd(m, cmd)
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'f'}})
	plainGraphD := ansi.Strip(m.View())
	if strings.Contains(plainGraphD, "[M0]") && !strings.Contains(plainGraphD, "M0:") {
		t.Fatalf("expected Graph layer filter 'D' to hide M0 rows")
	}
	// Click an edge arrow (→ or ←) in right inspector to jump
	if ex, ey, ok := findVisualCoords(m.View(), "→ "); ok {
		beforeJump := ansi.Strip(m.View())
		m, cmd = m.Update(tea.MouseMsg{X: ex, Y: ey, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
		m = execCmd(m, cmd)
		if ansi.Strip(m.View()) == beforeJump {
			t.Fatalf("expected clicking connected edge in Graph inspector to jump to target node")
		}
	}

	// 2c. Threads tab: verify transcript scroll offset is clamped (cannot run away past maxOff)
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'4'}})
	m = execCmd(m, cmd)
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'l'}})
	for i := 0; i < 60; i++ {
		m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	}
	atBottom := ansi.Strip(m.View())
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'k'}})
	if ansi.Strip(m.View()) == atBottom {
		// Only assert if the transcript actually had overflow to scroll
		if strings.Contains(atBottom, "–") {
			t.Fatalf("expected Threads transcript scroll to stay clamped at maxOff so one 'k' immediately scrolls up")
		}
	}

	// 3. Guard tab: interactive editing of tool & args
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'5'}})
	m = execCmd(m, cmd)
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'i'}})
	m = execCmd(m, cmd)
	// Clear/type custom tool name
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
	for _, r := range "drop_database" {
		m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = execCmd(m, cmd)
	if !strings.Contains(ansi.Strip(m.View()), "drop_database") {
		t.Fatalf("expected Guard tab to allow editing tool name interactively:\n%s", ansi.Strip(m.View()))
	}

	// 4. API tab: selecting an endpoint shows its summary in right pane
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'6'}})
	m = execCmd(m, cmd)
	if !strings.Contains(ansi.Strip(m.View()), "Liveness probe") {
		t.Fatalf("expected API tab to display selected endpoint summary:\n%s", ansi.Strip(m.View()))
	}

	// 5. Help modal toggled with '?'
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
	if !strings.Contains(ansi.Strip(m.View()), "Keyboard & Mouse Shortcuts") {
		t.Fatalf("expected '?' to open help overlay")
	}
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if strings.Contains(ansi.Strip(m.View()), "Keyboard & Mouse Shortcuts") {
		t.Fatalf("expected Esc to close help overlay")
	}
}
