package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/pi-dal/smashmem/internal/api"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/daemon"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/store"
)

type tabID int

const (
	tabHome tabID = iota
	tabGraph
	tabMemories
	tabThreads
	tabGuard
	tabAPI
)

var tabNames = []string{"Home", "Graph", "Memories", "Threads", "Guard", "API"}

var (
	colInk      = lipgloss.Color("#F3F4F6")
	colMuted    = lipgloss.Color("#A1A1AA")
	colDim      = lipgloss.Color("#71717A")
	colBorder   = lipgloss.Color("#333338")
	colPillBG   = lipgloss.Color("#F3F4F6")
	colPillFG   = lipgloss.Color("#111111")
	colLayerD   = lipgloss.Color("#93A8F8")
	colLayerE   = lipgloss.Color("#5BC0CE")
	colLayerM0  = lipgloss.Color("#9CA3AF")
	colLayerOV  = lipgloss.Color("#BFA8F6")
	colOk       = lipgloss.Color("#2BB6A3")
	colWarn     = lipgloss.Color("#E59938")
	colDanger   = lipgloss.Color("#F07F7F")

	stTabActive   = lipgloss.NewStyle().Background(colPillBG).Foreground(colPillFG).Bold(true).Padding(0, 2)
	stTabInactive = lipgloss.NewStyle().Foreground(colMuted).Padding(0, 2)
	stBorderBox   = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(colBorder).Padding(0, 1)
	stTitle       = lipgloss.NewStyle().Foreground(colInk).Bold(true)
	stMuted       = lipgloss.NewStyle().Foreground(colMuted)
	stDim         = lipgloss.NewStyle().Foreground(colDim)
	stSelected    = lipgloss.NewStyle().Background(lipgloss.Color("#2C2C32")).Foreground(colInk).Bold(true)
	stOk          = lipgloss.NewStyle().Foreground(colOk).Bold(true)
	stWarn        = lipgloss.NewStyle().Foreground(colWarn).Bold(true)
	stDanger      = lipgloss.NewStyle().Foreground(colDanger).Bold(true)
)

type statusData struct {
	Status          string      `json:"status"`
	PostgresVersion string      `json:"postgres_version"`
	Stats           store.Stats `json:"stats"`
}

// Model is the Bubble Tea state for `smashmem tui`.
type Model struct {
	apiURL string
	client *http.Client
	width  int
	height int

	tab       tabID
	cursor    int
	notice    string
	errMsg    string
	busy      bool
	searching bool
	addingMem bool
	input     textinput.Model

	status     statusData
	wm         store.WorkingMemory
	proposals  []store.Proposal
	graph      store.ThreeLayerGraph
	highlight  map[string]bool
	analysis   *store.AnalysisResult
	closure    *pgstore.Delivery
	memories     []store.Memory
	memQuery     string
	threads      []store.Thread
	srcFilter    string
	threadArts   []pgstore.HGArtifact
	threadSteps  []store.ThreadStep
	focusPreview bool
	previewOff   int
	showTools    bool
	expandTools  bool
	guardRes     *store.GuardCheckResponse
	guardTool  string
	guardArg   string
	endpoints  []api.EndpointDoc
	auditLogs  []store.APIAuditEntry
}

// NewModel builds a SmashMem TUI Model targeting apiURL.
func NewModel(apiURL string) Model {
	ti := textinput.New()
	ti.CharLimit = 240
	ti.Width = 48
	return Model{
		apiURL:    strings.TrimRight(apiURL, "/"),
		client:    &http.Client{Timeout: 30 * time.Second},
		width:     120,
		height:    36,
		tab:       tabGraph,
		input:     ti,
		highlight: map[string]bool{},
		showTools: true,
		guardTool: "restore_snapshot",
		guardArg:  "cluster=db1",
	}
}

// Run launches `smashmem tui`, attaching to an active smashmemd or booting the embedded engine in-process.
func Run(ctx context.Context, cfg config.Config, apiURLOverride string) error {
	_ = config.EnsureSaved(cfg)
	apiURL := cfg.APIBaseURL()
	if apiURLOverride != "" {
		apiURL = apiURLOverride
	}

	var embedded *daemon.Instance
	probe := &http.Client{Timeout: 400 * time.Millisecond}
	alive := false
	if resp, err := probe.Get(strings.TrimRight(apiURL, "/") + "/health"); err == nil {
		resp.Body.Close()
		alive = resp.StatusCode == 200
	}
	if !alive && apiURLOverride == "" {
		inst, err := daemon.Start(ctx, cfg, cfg.Sources.WatchEnabled)
		if err != nil {
			return fmt.Errorf("boot embedded smashmem engine: %w", err)
		}
		embedded = inst
		apiURL = "http://" + inst.Addr
	}
	if embedded != nil {
		defer embedded.Close()
	}

	m := NewModel(apiURL)
	if embedded != nil {
		m.notice = "Embedded PG16 engine active on " + apiURL
	}
	p := tea.NewProgram(m, tea.WithAltScreen())
	_, err := p.Run()
	return err
}

// Messages
type (
	msgLoaded struct {
		status    statusData
		wm        store.WorkingMemory
		proposals []store.Proposal
		graph     store.ThreeLayerGraph
		memories  []store.Memory
		threads   []store.Thread
		endpoints []api.EndpointDoc
		audits    []store.APIAuditEntry
		err       error
	}
	msgThreadArts struct {
		arts  []pgstore.HGArtifact
		steps []store.ThreadStep
	}
	msgAnalysis struct {
		res store.AnalysisResult
		err error
	}
	msgClosure struct {
		del pgstore.Delivery
		err error
	}
	msgGuard struct {
		res store.GuardCheckResponse
		err error
	}
	msgAction struct {
		notice string
		err    error
		reload bool
	}
)

func (m Model) Init() tea.Cmd {
	return m.cmdReload()
}

func (m Model) cmdReload() tea.Cmd {
	apiURL := m.apiURL
	client := m.client
	memQ := m.memQuery
	srcFilter := m.srcFilter
	return func() tea.Msg {
		var out msgLoaded
		if err := getJSON(client, apiURL+"/status", &out.status); err != nil {
			out.err = err
			return out
		}
		_ = getJSON(client, apiURL+"/api/v1/working-memory", &out.wm)
		var pr struct {
			Proposals []store.Proposal `json:"proposals"`
		}
		_ = getJSON(client, apiURL+"/api/v1/proposals?status=pending", &pr)
		out.proposals = pr.Proposals

		_ = getJSON(client, apiURL+"/api/v1/graph/layers?limit=40", &out.graph)

		mq := "/api/v1/memories?limit=60"
		if strings.TrimSpace(memQ) != "" {
			mq += "&q=" + url.QueryEscape(memQ)
		}
		var mems struct {
			Memories []store.Memory `json:"memories"`
		}
		_ = getJSON(client, apiURL+mq, &mems)
		out.memories = mems.Memories

		tq := "/api/v1/threads?limit=60"
		if srcFilter != "" {
			tq += "&source=" + url.QueryEscape(srcFilter)
		}
		var ths struct {
			Threads []store.Thread `json:"threads"`
		}
		_ = getJSON(client, apiURL+tq, &ths)
		out.threads = ths.Threads

		var eps struct {
			Endpoints []api.EndpointDoc `json:"endpoints"`
		}
		_ = getJSON(client, apiURL+"/api/v1/endpoints", &eps)
		out.endpoints = eps.Endpoints

		var aud struct {
			Requests []store.APIAuditEntry `json:"requests"`
		}
		_ = getJSON(client, apiURL+"/api/v1/audit/requests?limit=25", &aud)
		out.audits = aud.Requests
		return out
	}
}

func (m Model) cmdLoadThreadArts(threadID string) tea.Cmd {
	apiURL, client := m.apiURL, m.client
	return func() tea.Msg {
		var out struct {
			Artifacts []pgstore.HGArtifact `json:"artifacts"`
			Steps     []store.ThreadStep   `json:"steps"`
		}
		_ = getJSON(client, apiURL+"/api/v1/threads/"+url.PathEscape(threadID), &out)
		return msgThreadArts{arts: out.Artifacts, steps: out.Steps}
	}
}

func (m Model) cmdAnalyze(name, nodeID string) tea.Cmd {
	apiURL, client := m.apiURL, m.client
	return func() tea.Msg {
		var res store.AnalysisResult
		err := postJSON(client, apiURL+"/api/v1/graph/analyzers/"+url.PathEscape(name)+"/run", store.AnalysisRequest{NodeID: nodeID}, &res)
		return msgAnalysis{res: res, err: err}
	}
}

func (m Model) cmdClosure(doc string) tea.Cmd {
	apiURL, client := m.apiURL, m.client
	return func() tea.Msg {
		var del pgstore.Delivery
		err := postJSON(client, apiURL+"/api/v1/graph/closure", map[string]any{"docs": []string{doc}}, &del)
		return msgClosure{del: del, err: err}
	}
}

func (m Model) cmdSync() tea.Cmd {
	apiURL, client := m.apiURL, m.client
	return func() tea.Msg {
		var rep importers.ImportReport
		err := postJSON(client, apiURL+"/api/v1/import", map[string]any{"source": "all", "limit": 25}, &rep)
		if err != nil {
			return msgAction{err: err}
		}
		return msgAction{notice: fmt.Sprintf("Synced %d sessions (%d skipped, %d errors)", rep.Imported, rep.Skipped, rep.Errors), reload: true}
	}
}

func (m Model) cmdGuardCheck() tea.Cmd {
	apiURL, client, tool, argStr := m.apiURL, m.client, m.guardTool, m.guardArg
	return func() tea.Msg {
		callArgs := map[string]any{}
		var idents []string
		for _, pair := range strings.Split(argStr, ",") {
			if k, v, ok := strings.Cut(pair, "="); ok {
				k = strings.TrimSpace(k)
				callArgs[k] = strings.TrimSpace(v)
				idents = append(idents, k)
			}
		}
		var res store.GuardCheckResponse
		err := postJSON(client, apiURL+"/api/v1/guard/check", map[string]any{
			"tools":      map[string]string{tool: "write"},
			"ident_args": idents,
			"calls":      []map[string]any{{"tool": tool, "args": callArgs}},
		}, &res)
		return msgGuard{res: res, err: err}
	}
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = max(80, msg.Width)
		m.height = max(24, msg.Height)
		return m, nil

	case msgLoaded:
		m.busy = false
		if msg.err != nil {
			m.errMsg = msg.err.Error()
			return m, nil
		}
		m.errMsg = ""
		m.status = msg.status
		m.wm = msg.wm
		m.proposals = msg.proposals
		m.graph = msg.graph
		m.memories = msg.memories
		m.threads = msg.threads
		m.endpoints = msg.endpoints
		m.auditLogs = msg.audits
		m.clampCursor()
		if m.tab == tabThreads && len(m.threads) > 0 && m.cursor < len(m.threads) {
			return m, m.cmdLoadThreadArts(m.threads[m.cursor].ThreadID)
		}
		return m, nil

	case msgThreadArts:
		m.threadArts = msg.arts
		m.threadSteps = msg.steps
		m.previewOff = 0
		return m, nil

	case msgAnalysis:
		if msg.err != nil {
			m.errMsg = msg.err.Error()
			return m, nil
		}
		m.analysis = &msg.res
		m.highlight = map[string]bool{}
		for _, id := range msg.res.HighlightNodes {
			m.highlight[id] = true
		}
		m.notice = msg.res.Summary
		return m, nil

	case msgClosure:
		if msg.err != nil {
			m.errMsg = msg.err.Error()
			return m, nil
		}
		m.closure = &msg.del
		m.notice = fmt.Sprintf("Cl_T: %d admitted, %d withheld", len(msg.del.Closure.Nodes), len(msg.del.Withheld))
		return m, nil

	case msgGuard:
		if msg.err != nil {
			m.errMsg = msg.err.Error()
			return m, nil
		}
		m.guardRes = &msg.res
		return m, nil

	case msgAction:
		m.busy = false
		if msg.err != nil {
			m.errMsg = msg.err.Error()
			return m, nil
		}
		m.notice = msg.notice
		if msg.reload {
			return m, m.cmdReload()
		}
		return m, nil

	case tea.KeyMsg:
		if m.searching || m.addingMem {
			return m.handleInputKey(msg)
		}
		switch msg.String() {
		case "ctrl+c", "q":
			return m, tea.Quit
		case "1":
			return m.switchTab(tabHome)
		case "2":
			return m.switchTab(tabGraph)
		case "3":
			return m.switchTab(tabMemories)
		case "4":
			return m.switchTab(tabThreads)
		case "5":
			return m.switchTab(tabGuard)
		case "6":
			return m.switchTab(tabAPI)
		case "tab":
			return m.switchTab(tabID((int(m.tab) + 1) % len(tabNames)))
		case "shift+tab":
			return m.switchTab(tabID((int(m.tab) + len(tabNames) - 1) % len(tabNames)))
		case "j", "down":
			if m.tab == tabThreads && m.focusPreview {
				m.previewOff++
				return m, nil
			}
			m.cursor++
			m.clampCursor()
			if m.tab == tabThreads && len(m.threads) > 0 {
				m.previewOff = 0
				return m, m.cmdLoadThreadArts(m.threads[m.cursor].ThreadID)
			}
			return m, nil
		case "k", "up":
			if m.tab == tabThreads && m.focusPreview {
				if m.previewOff > 0 {
					m.previewOff--
				}
				return m, nil
			}
			m.cursor--
			m.clampCursor()
			if m.tab == tabThreads && len(m.threads) > 0 {
				m.previewOff = 0
				return m, m.cmdLoadThreadArts(m.threads[m.cursor].ThreadID)
			}
			return m, nil
		case "pgdown":
			if m.tab == tabThreads && m.focusPreview {
				m.previewOff += 10
				return m, nil
			}
		case "pgup":
			if m.tab == tabThreads && m.focusPreview {
				m.previewOff = max(0, m.previewOff-10)
				return m, nil
			}
		case "l", "right":
			if m.tab == tabThreads && len(m.threads) > 0 {
				m.focusPreview = true
				return m, nil
			}
		case "h", "left", "esc":
			if m.tab == tabThreads && m.focusPreview {
				m.focusPreview = false
				return m, nil
			}
		case "t":
			if m.tab == tabThreads {
				m.showTools = !m.showTools
				m.previewOff = 0
				return m, nil
			}
		case "e":
			if m.tab == tabThreads {
				m.expandTools = !m.expandTools
				return m, nil
			}
		case "r":
			m.busy = true
			return m, m.cmdReload()
		case "s":
			m.busy = true
			m.notice = "Syncing pi, codex, claude, agy..."
			return m, m.cmdSync()
		case "/":
			m.searching = true
			m.input.SetValue(m.memQuery)
			m.input.Placeholder = "SearchFTS query (Enter to apply, Esc to cancel)"
			m.input.Focus()
			return m, nil
		case "n":
			if m.tab == tabMemories {
				m.addingMem = true
				m.input.SetValue("")
				m.input.Placeholder = "New Layer-D memory body (Enter to save)"
				m.input.Focus()
				return m, nil
			}
		case "b":
			if m.tab == tabGraph && len(m.graph.Nodes) > 0 {
				n := m.graph.Nodes[m.cursor]
				return m, m.cmdAnalyze("backtrace", n.ID)
			}
		case "c":
			if m.tab == tabGraph && len(m.graph.Nodes) > 0 {
				n := m.graph.Nodes[m.cursor]
				if n.Layer == "D" {
					return m, m.cmdClosure(n.RawID)
				}
			}
		case "d":
			if m.tab == tabGraph {
				return m, m.cmdAnalyze("drift_audit", "")
			}
		case "x":
			if m.tab == tabGraph {
				m.highlight = map[string]bool{}
				m.analysis = nil
				m.closure = nil
				return m, nil
			}
		case "f":
			if m.tab == tabThreads {
				order := []string{"", "pi", "codex", "claude", "agy"}
				for i, v := range order {
					if v == m.srcFilter {
						m.srcFilter = order[(i+1)%len(order)]
						break
					}
				}
				m.cursor = 0
				return m, m.cmdReload()
			}
		case "S":
			if m.tab == tabHome {
				apiURL, client := m.apiURL, m.client
				return m, func() tea.Msg {
					err := postJSON(client, apiURL+"/api/v1/sync/now", map[string]any{}, nil)
					return msgAction{notice: "Cross-device memory sync completed", err: err, reload: true}
				}
			}
		case "M":
			if m.tab == tabHome {
				apiURL, client := m.apiURL, m.client
				return m, func() tea.Msg {
					err := postJSON(client, apiURL+"/api/v1/llm/magpie/connect", map[string]any{}, nil)
					return msgAction{notice: "Connected Hybrid LLM to local Magpie gateway", err: err, reload: true}
				}
			}
		case "R":
			if m.tab == tabHome {
				apiURL, client := m.apiURL, m.client
				return m, func() tea.Msg {
					err := postJSON(client, apiURL+"/api/v1/working-memory/refresh", map[string]any{}, nil)
					return msgAction{notice: "Refreshed Working Memory", err: err, reload: true}
				}
			}
		case "enter":
			if m.tab == tabGuard {
				return m, m.cmdGuardCheck()
			}
			if m.tab == tabThreads && len(m.threads) > 0 {
				m.focusPreview = !m.focusPreview
				return m, m.cmdLoadThreadArts(m.threads[m.cursor].ThreadID)
			}
		}
	}
	return m, nil
}

func (m Model) handleInputKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.searching = false
		m.addingMem = false
		m.input.Blur()
		return m, nil
	case "enter":
		val := strings.TrimSpace(m.input.Value())
		wasSearch := m.searching
		m.searching = false
		m.addingMem = false
		m.input.Blur()
		if wasSearch {
			m.memQuery = val
			m.tab = tabMemories
			m.cursor = 0
			return m, m.cmdReload()
		}
		if val != "" {
			apiURL, client := m.apiURL, m.client
			return m, func() tea.Msg {
				err := postJSON(client, apiURL+"/api/v1/memories", store.AddMemoryInput{
					Body: val, UnitType: "decision", Origin: "tui",
				}, nil)
				return msgAction{notice: "Saved Layer-D memory", err: err, reload: true}
			}
		}
		return m, nil
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

func (m Model) switchTab(t tabID) (tea.Model, tea.Cmd) {
	m.tab = t
	m.cursor = 0
	m.focusPreview = false
	m.previewOff = 0
	m.clampCursor()
	if t == tabThreads && len(m.threads) > 0 {
		return m, m.cmdLoadThreadArts(m.threads[0].ThreadID)
	}
	return m, nil
}

func (m *Model) clampCursor() {
	n := m.listLen()
	if n == 0 {
		m.cursor = 0
		return
	}
	if m.cursor < 0 {
		m.cursor = 0
	}
	if m.cursor >= n {
		m.cursor = n - 1
	}
}

func (m Model) listLen() int {
	switch m.tab {
	case tabHome:
		return len(m.proposals)
	case tabGraph:
		return len(m.graph.Nodes)
	case tabMemories:
		return len(m.memories)
	case tabThreads:
		return len(m.threads)
	case tabAPI:
		return len(m.endpoints)
	default:
		return 0
	}
}

func (m Model) View() string {
	var b strings.Builder

	// Top header + tabs
	tabs := make([]string, 0, len(tabNames))
	for i, name := range tabNames {
		lbl := fmt.Sprintf("%d %s", i+1, name)
		if tabID(i) == m.tab {
			tabs = append(tabs, stTabActive.Render(lbl))
		} else {
			tabs = append(tabs, stTabInactive.Render(lbl))
		}
	}
	statsBadge := stMuted.Render(fmt.Sprintf("D:%d  E:%d  M0:%d  OV:%d  PG:%s",
		m.status.Stats.MemoriesD, m.status.Stats.HGArtifactsE, m.status.Stats.SourcesM0, m.status.Stats.OverlayNodes, shortPG(m.status.PostgresVersion)))
	header := lipgloss.JoinHorizontal(lipgloss.Center,
		stTitle.Render("SmashMem TUI"), "  ", strings.Join(tabs, " "), "   ", statsBadge,
	)
	b.WriteString(header + "\n")
	b.WriteString(stDim.Render(strings.Repeat("─", max(40, m.width))) + "\n")

	if m.errMsg != "" {
		b.WriteString(stDanger.Render("Error: "+m.errMsg) + "\n")
	} else if m.notice != "" {
		b.WriteString(stOk.Render("• "+m.notice) + "\n")
	}
	if m.searching || m.addingMem {
		prefix := "SearchFTS: "
		if m.addingMem {
			prefix = "New Memory: "
		}
		b.WriteString(stBorderBox.Width(max(40, m.width-2)).Render(prefix+m.input.View()) + "\n")
	}

	bodyH := max(12, m.height-6)
	switch m.tab {
	case tabHome:
		b.WriteString(m.viewHome(bodyH))
	case tabGraph:
		b.WriteString(m.viewGraph(bodyH))
	case tabMemories:
		b.WriteString(m.viewMemories(bodyH))
	case tabThreads:
		b.WriteString(m.viewThreads(bodyH))
	case tabGuard:
		b.WriteString(m.viewGuard(bodyH))
	case tabAPI:
		b.WriteString(m.viewAPI(bodyH))
	}

	b.WriteString("\n" + stDim.Render("1-6 tabs · j/k move · / search · s import · S cross-device sync · M Magpie · b backtrace · q quit"))
	return b.String()
}

func (m Model) viewHome(h int) string {
	leftW := max(40, m.width*60/100)
	rightW := max(28, m.width-leftW-4)
	wmText := m.wm.Content
	if wmText == "" {
		wmText = "No Working Memory yet. Press Shift+R to synthesize today's briefing."
	}
	left := stBorderBox.Width(leftW).Height(h).Render(
		stTitle.Render("Working Memory · "+m.wm.DayKey) + "\n" + stDim.Render("source: "+m.wm.Source) + "\n\n" + truncateLines(wmText, h-5),
	)
	var pr strings.Builder
	pr.WriteString(stTitle.Render(fmt.Sprintf("Pending Proposals (%d)", len(m.proposals))) + "\n\n")
	if len(m.proposals) == 0 {
		pr.WriteString(stMuted.Render("No pending proposals.\nUse CLI/Desktop/MCP to distill threads."))
	} else {
		for i, p := range m.proposals {
			if i >= h-5 {
				break
			}
			line := fmt.Sprintf("[%s] %s", p.UnitType, clip(p.Title, rightW-12))
			if i == m.cursor {
				pr.WriteString(stSelected.Render("▸ "+line) + "\n")
			} else {
				pr.WriteString("  " + line + "\n")
			}
		}
	}
	right := stBorderBox.Width(rightW).Height(h).Render(pr.String())
	return lipgloss.JoinHorizontal(lipgloss.Top, left, " ", right)
}

func (m Model) viewGraph(h int) string {
	leftW := max(44, m.width*56/100)
	rightW := max(30, m.width-leftW-4)

	var left strings.Builder
	left.WriteString(stTitle.Render(fmt.Sprintf("Three-Layer Graph (%d nodes · %d edges)", len(m.graph.Nodes), len(m.graph.Edges))) + "\n")
	left.WriteString(stDim.Render("Keys: b backtrace · c closure Cl_T · d drift audit · x clear") + "\n\n")

	if len(m.graph.Nodes) == 0 {
		left.WriteString(stMuted.Render("Graph is empty. Press 's' to sync pi/codex/claude/agy sessions."))
	} else {
		start := max(0, m.cursor-(h-7)/2)
		end := min(len(m.graph.Nodes), start+(h-6))
		for i := start; i < end; i++ {
			n := m.graph.Nodes[i]
			tag := layerTag(n.Layer)
			mark := "  "
			if m.highlight[n.ID] {
				mark = stOk.Render("★ ")
			}
			row := fmt.Sprintf("%s %s %s", tag, clip(n.Label, leftW-24), stDim.Render(n.SubKind))
			if i == m.cursor {
				left.WriteString(stSelected.Render("▸ ") + mark + row + "\n")
			} else {
				left.WriteString("  " + mark + row + "\n")
			}
		}
	}

	var right strings.Builder
	right.WriteString(stTitle.Render("Provenance & Lineage Inspector") + "\n\n")
	if len(m.graph.Nodes) > 0 && m.cursor < len(m.graph.Nodes) {
		sel := m.graph.Nodes[m.cursor]
		right.WriteString(layerTag(sel.Layer) + "  " + stTitle.Render(sel.Label) + "\n")
		right.WriteString(stDim.Render(sel.ID+" · "+sel.Subtitle) + "\n")
		if sel.Status == "withheld" {
			right.WriteString(stWarn.Render("WITHHELD: "+sel.Reason) + "\n")
		} else {
			right.WriteString(stOk.Render("Visible_T = true") + "\n")
		}
		right.WriteString("\n" + stMuted.Render("Connected Edges:") + "\n")
		shown := 0
		for _, e := range m.graph.Edges {
			if e.Source == sel.ID || e.Target == sel.ID {
				dir, other := "→", e.Target
				if e.Target == sel.ID {
					dir, other = "←", e.Source
				}
				right.WriteString(fmt.Sprintf("  %s %s [%s]\n", dir, clip(other, rightW-18), e.Kind))
				shown++
				if shown >= 6 {
					break
				}
			}
		}
	}
	if m.analysis != nil {
		right.WriteString("\n" + stOk.Render("Analyzer · "+m.analysis.Analyzer) + "\n")
		right.WriteString(clip(m.analysis.Summary, rightW*2) + "\n")
	}
	if m.closure != nil {
		right.WriteString("\n" + stTitle.Render(fmt.Sprintf("Closure Cl_T: %d admitted / %d withheld",
			len(m.closure.Closure.Nodes), len(m.closure.Withheld))) + "\n")
	}

	return lipgloss.JoinHorizontal(lipgloss.Top,
		stBorderBox.Width(leftW).Height(h).Render(left.String()),
		" ",
		stBorderBox.Width(rightW).Height(h).Render(right.String()),
	)
}

func (m Model) viewMemories(h int) string {
	leftW := max(44, m.width*52/100)
	rightW := max(30, m.width-leftW-4)

	var left strings.Builder
	hdr := fmt.Sprintf("Memories · Layer D (%d)", len(m.memories))
	if m.memQuery != "" {
		hdr += "  [q: " + m.memQuery + "]"
	}
	left.WriteString(stTitle.Render(hdr) + "\n")
	left.WriteString(stDim.Render("Keys: / SearchFTS · n new memory") + "\n\n")
	if len(m.memories) == 0 {
		left.WriteString(stMuted.Render("No memories yet. Press 'n' to add one."))
	} else {
		for i, mem := range m.memories {
			if i >= h-5 {
				break
			}
			line := fmt.Sprintf("[%s] %s", mem.UnitType, clip(mem.Title, leftW-16))
			if i == m.cursor {
				left.WriteString(stSelected.Render("▸ "+line) + "\n")
			} else {
				left.WriteString("  " + line + "\n")
			}
		}
	}

	var right strings.Builder
	if len(m.memories) > 0 && m.cursor < len(m.memories) {
		sel := m.memories[m.cursor]
		right.WriteString(stTitle.Render(sel.Title) + "\n")
		right.WriteString(stDim.Render(fmt.Sprintf("%s · rev %d · %s", sel.Doc, sel.Revision, sel.Origin)) + "\n")
		if len(sel.Labels) > 0 {
			right.WriteString(stMuted.Render("Labels: "+strings.Join(sel.Labels, ", ")) + "\n")
		}
		right.WriteString("\n" + sel.Body + "\n\n")
		right.WriteString(stDim.Render(fmt.Sprintf("M0 Projections (%d): %s", len(sel.Projections), strings.Join(sel.Projections, ", "))))
	} else {
		right.WriteString(stMuted.Render("Select a memory to inspect."))
	}
	return lipgloss.JoinHorizontal(lipgloss.Top,
		stBorderBox.Width(leftW).Height(h).Render(left.String()),
		" ",
		stBorderBox.Width(rightW).Height(h).Render(right.String()),
	)
}

func (m Model) viewThreads(h int) string {
	leftW := max(36, m.width*36/100)
	rightW := max(40, m.width-leftW-4)

	filterLbl := m.srcFilter
	if filterLbl == "" {
		filterLbl = "all"
	}
	var left strings.Builder
	left.WriteString(stTitle.Render(fmt.Sprintf("Threads (%d) [%s]", len(m.threads), filterLbl)) + "\n")
	left.WriteString(stDim.Render("f filter · s sync · l/Enter read") + "\n\n")
	if len(m.threads) == 0 {
		left.WriteString(stMuted.Render("No threads yet. Press 's' to sync."))
	} else {
		start := max(0, m.cursor-(h-6)/2)
		end := min(len(m.threads), start+(h-5))
		for i := start; i < end; i++ {
			t := m.threads[i]
			srcBadge := lipgloss.NewStyle().Foreground(colLayerE).Render("[" + t.SourceKind + "]")
			line := fmt.Sprintf("%s %s %s", srcBadge, clip(t.Title, leftW-18), stDim.Render(fmt.Sprintf("(%d)", t.TurnCount)))
			if i == m.cursor {
				left.WriteString(stSelected.Render("▸ ") + line + "\n")
			} else {
				left.WriteString("  " + line + "\n")
			}
		}
	}

	// Build rich wrapped conversation transcript lines for the right pane
	var lines []string
	innerW := max(28, rightW-4)
	if len(m.threads) > 0 && m.cursor < len(m.threads) {
		t := m.threads[m.cursor]
		toolState := "tools:on"
		if !m.showTools {
			toolState = "tools:off"
		}
		lines = append(lines,
			stTitle.Render(clip(t.Title, innerW)),
			stDim.Render(fmt.Sprintf("%s · %s · %s · t toggle tools · e expand · h back", t.SourceKind, clip(t.Workspace, max(12, innerW-48)), toolState)),
			stDim.Render(strings.Repeat("─", innerW)),
		)
		userHdr := lipgloss.NewStyle().Foreground(colOk).Bold(true)
		asstHdr := lipgloss.NewStyle().Foreground(colLayerD).Bold(true)
		toolHdr := lipgloss.NewStyle().Foreground(colLayerE).Bold(true)

		for _, st := range m.threadSteps {
			isTool := st.Role == "tool_call" || st.Role == "tool_return"
			anchor := fmt.Sprintf("#%d", st.Step)
			if st.ByteEnd > st.ByteStart {
				anchor = fmt.Sprintf("#%d %d..%dB", st.Step, st.ByteStart, st.ByteEnd)
			}
			if len(st.InlineSkills) > 0 {
				if m.showTools {
					for _, sk := range st.InlineSkills {
						summary := sk.Name
						if sk.Location != "" {
							summary += " · " + store.ShortenHomePath(sk.Location)
						}
						if !m.expandTools {
							lines = append(lines, toolHdr.Render("  ⚙ skill")+" "+stMuted.Render(clip(summary, max(10, innerW-19)))+" "+stDim.Render(anchor))
						} else {
							lines = append(lines, toolHdr.Render("  ⚙ skill · "+summary)+"  "+stDim.Render(anchor))
							for _, wl := range wrapText(sk.Content, innerW-4) {
								lines = append(lines, "    "+stMuted.Render(wl))
							}
						}
					}
				}
				if isTool || strings.TrimSpace(st.Body) == "" {
					continue
				}
			} else if isTool && !m.showTools {
				continue
			}
			switch st.Role {
			case "user":
				lines = append(lines, userHdr.Render("● YOU")+"  "+stDim.Render(anchor))
				for _, wl := range wrapText(st.Body, innerW-2) {
					lines = append(lines, "  "+wl)
				}
				lines = append(lines, "")
			case "tool_call", "tool_return":
				lbl := st.Role
				if st.ToolName != "" {
					lbl = st.ToolName
				}
				if !m.expandTools {
					lines = append(lines, toolHdr.Render("  ⚙ "+lbl)+" "+stMuted.Render(clip(st.Body, max(10, innerW-len(lbl)-14)))+" "+stDim.Render(anchor))
				} else {
					lines = append(lines, toolHdr.Render("  ⚙ "+lbl)+"  "+stDim.Render(anchor))
					for _, wl := range wrapText(st.Body, innerW-4) {
						lines = append(lines, "    "+stMuted.Render(wl))
					}
				}
			default:
				lines = append(lines, asstHdr.Render("◆ ASSISTANT")+"  "+stDim.Render(anchor))
				for _, wl := range wrapText(st.Body, innerW-2) {
					lines = append(lines, "  "+wl)
				}
				lines = append(lines, "")
			}
		}
		if len(m.threadSteps) == 0 {
			lines = append(lines, stMuted.Render("No turns loaded."))
		}
	} else {
		lines = append(lines, stMuted.Render("Select a session on the left, or press 's' to sync pi/codex/claude/agy."))
	}

	viewRows := max(6, h-3)
	maxOff := max(0, len(lines)-viewRows)
	off := min(m.previewOff, maxOff)
	endRow := min(len(lines), off+viewRows)
	body := strings.Join(lines[off:endRow], "\n")
	if len(lines) > viewRows {
		body += "\n" + stDim.Render(fmt.Sprintf("lines %d–%d / %d", off+1, endRow, len(lines)))
	}

	leftBox := stBorderBox.Width(leftW).Height(h)
	rightBox := stBorderBox.Width(rightW).Height(h)
	if m.focusPreview {
		rightBox = rightBox.BorderForeground(colLayerD)
	} else {
		leftBox = leftBox.BorderForeground(colLayerD)
	}
	return lipgloss.JoinHorizontal(lipgloss.Top, leftBox.Render(left.String()), " ", rightBox.Render(body))
}

func wrapText(s string, width int) []string {
	if width < 12 {
		width = 12
	}
	var out []string
	for _, para := range strings.Split(strings.TrimSpace(s), "\n") {
		para = strings.TrimRight(para, " \t")
		if para == "" {
			out = append(out, "")
			continue
		}
		rs := []rune(para)
		for len(rs) > width {
			cut := width
			for i := width; i > width/2; i-- {
				if rs[i] == ' ' {
					cut = i
					break
				}
			}
			out = append(out, strings.TrimSpace(string(rs[:cut])))
			rs = []rune(strings.TrimLeft(string(rs[cut:]), " "))
		}
		if len(rs) > 0 {
			out = append(out, string(rs))
		}
	}
	if len(out) == 0 {
		return []string{""}
	}
	return out
}

func (m Model) viewGuard(h int) string {
	var b strings.Builder
	b.WriteString(stTitle.Render("SMASH Tool-Boundary Write Guard (pledge-guard)") + "\n")
	b.WriteString(stDim.Render("Press Enter to evaluate live Layer-D memory state against mutating tool call:") + "\n\n")
	b.WriteString(fmt.Sprintf("  Tool: %s    Args: %s\n\n", stTitle.Render(m.guardTool), stMuted.Render(m.guardArg)))
	if m.guardRes != nil {
		if m.guardRes.Allowed {
			b.WriteString("  Verdict: " + stOk.Render("ALLOWED") + "\n")
		} else {
			b.WriteString("  Verdict: " + stDanger.Render("BLOCKED") + "\n")
		}
		b.WriteString(fmt.Sprintf("  Records checked: %d   Withheld W*: %d   Blocks: %d\n",
			m.guardRes.Checked, len(m.guardRes.Withheld), len(m.guardRes.Blocks)))
		for _, blk := range m.guardRes.Blocks {
			b.WriteString(stDanger.Render(fmt.Sprintf("  - Call #%d triggers: %s\n", blk.Call, strings.Join(blk.Triggers, ", "))))
		}
	}
	return stBorderBox.Width(max(50, m.width-2)).Height(h).Render(b.String())
}

func (m Model) viewAPI(h int) string {
	leftW := max(44, m.width*52/100)
	rightW := max(30, m.width-leftW-4)

	var left strings.Builder
	left.WriteString(stTitle.Render(fmt.Sprintf("OpenAPI 3.1 Routes (%d)", len(m.endpoints))) + "\n")
	left.WriteString(stDim.Render("Docs: "+m.apiURL+"/docs  ·  MCP: "+m.apiURL+"/mcp") + "\n\n")
	for i, ep := range m.endpoints {
		if i >= h-5 {
			break
		}
		line := fmt.Sprintf("%-6s %s", ep.Method, clip(ep.Path, leftW-12))
		if i == m.cursor {
			left.WriteString(stSelected.Render("▸ "+line) + "\n")
		} else {
			left.WriteString("  " + line + "\n")
		}
	}

	var right strings.Builder
	right.WriteString(stTitle.Render(fmt.Sprintf("Live HTTP & MCP Audit (%d)", len(m.auditLogs))) + "\n\n")
	for i, a := range m.auditLogs {
		if i >= h-5 {
			break
		}
		right.WriteString(fmt.Sprintf("[%s] %-4s %-22s %d %.1fms\n", a.Transport, a.Method, clip(a.Path, 22), a.StatusCode, a.DurationMs))
	}
	return lipgloss.JoinHorizontal(lipgloss.Top,
		stBorderBox.Width(leftW).Height(h).Render(left.String()),
		" ",
		stBorderBox.Width(rightW).Height(h).Render(right.String()),
	)
}

func layerTag(layer string) string {
	c := colLayerM0
	switch layer {
	case "D":
		c = colLayerD
	case "E":
		c = colLayerE
	case "OVERLAY":
		c = colLayerOV
	}
	return lipgloss.NewStyle().Foreground(c).Bold(true).Render("[" + layer + "]")
}

func clip(s string, maxRunes int) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
	if maxRunes <= 2 {
		return s
	}
	rs := []rune(s)
	if len(rs) <= maxRunes {
		return s
	}
	return string(rs[:maxRunes-1]) + "…"
}

func truncateLines(s string, maxLines int) string {
	lines := strings.Split(s, "\n")
	if len(lines) <= maxLines {
		return s
	}
	return strings.Join(lines[:maxLines], "\n")
}

func shortPG(v string) string {
	if i := strings.IndexByte(v, ' '); i > 0 {
		return v[:i]
	}
	return v
}

func getJSON(client *http.Client, u string, dst any) error {
	resp, err := client.Get(u)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return json.NewDecoder(resp.Body).Decode(dst)
}

func postJSON(client *http.Client, u string, body any, dst any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	resp, err := api.ClientForJob(client, u).Post(u, "application/json", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if dst == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(dst)
}
