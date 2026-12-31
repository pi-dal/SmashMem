package tui

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/pi-dal/smashmem/internal/api"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/daemon"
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

var memoryUnitTypes = []string{"decision", "preference", "procedure", "lesson", "context"}

// Model is the Bubble Tea state for `smashmem tui`.
type Model struct {
	apiURL string
	client *http.Client
	width  int
	height int

	tab                tabID
	cursor             int
	leftOff            int
	rightOff           int
	wmOff              int
	focusRight         bool
	hoverX             int
	hoverY             int
	hasHover           bool
	notice             string
	errMsg             string
	busy               bool
	showHelp           bool
	searching          bool
	addingMem          bool
	newMemType         string
	confirmWithdrawDoc string
	input              textinput.Model

	status       statusData
	wm           store.WorkingMemory
	proposals    []store.Proposal
	graph        store.ThreeLayerGraph
	graphLayer   string
	highlight    map[string]bool
	analysis     *store.AnalysisResult
	closure      *pgstore.Delivery
	memories     []store.Memory
	memQuery     string
	threads      []store.Thread
	srcFilter    string
	threadArts   []pgstore.HGArtifact
	threadSteps  []store.ThreadStep
	loadedThread string
	showTools    bool
	expandTools  bool

	guardRes       *store.GuardCheckResponse
	guardTool      string
	guardArg       string
	guardEditing   bool
	guardField     int // 0=tool, 1=args
	guardToolInput textinput.Model
	guardArgInput  textinput.Model

	endpoints []api.EndpointDoc
	auditLogs []store.APIAuditEntry
}

// NewModel builds a SmashMem TUI Model targeting apiURL.
func NewModel(apiURL string) Model {
	ti := textinput.New()
	ti.CharLimit = 400
	ti.Width = 48

	gTool := textinput.New()
	gTool.CharLimit = 120
	gTool.Width = 36
	gTool.SetValue("restore_snapshot")

	gArg := textinput.New()
	gArg.CharLimit = 240
	gArg.Width = 36
	gArg.SetValue("cluster=db1")

	return Model{
		apiURL:         strings.TrimRight(apiURL, "/"),
		client:         &http.Client{Timeout: 30 * time.Second},
		width:          120,
		height:         36,
		tab:            tabGraph,
		newMemType:     "decision",
		input:          ti,
		highlight:      map[string]bool{},
		showTools:      true,
		guardTool:      "restore_snapshot",
		guardArg:       "cluster=db1",
		guardToolInput: gTool,
		guardArgInput:  gArg,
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
	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseAllMotion())
	_, err := p.Run()
	return err
}

func (m Model) Init() tea.Cmd {
	return m.cmdReload()
}

func (m Model) View() string {
	return m.buildFrame().view
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = max(40, msg.Width)
		m.height = max(16, msg.Height)
		m.clampAll()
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
		m.clampAll()
		if m.tab == tabThreads && len(m.threads) > 0 && m.cursor < len(m.threads) {
			tid := m.threads[m.cursor].ThreadID
			return m, m.cmdLoadThreadArts(tid)
		}
		return m, nil

	case msgThreadArts:
		m.threadArts = msg.arts
		m.threadSteps = msg.steps
		m.loadedThread = msg.threadID
		m.rightOff = 0
		return m, nil

	case msgAnalysis:
		m.busy = false
		if msg.err != nil {
			m.errMsg = msg.err.Error()
			return m, nil
		}
		m.errMsg = ""
		m.analysis = &msg.res
		m.highlight = map[string]bool{}
		for _, id := range msg.res.HighlightNodes {
			m.highlight[id] = true
		}
		m.notice = msg.res.Summary
		return m, nil

	case msgClosure:
		m.busy = false
		if msg.err != nil {
			m.errMsg = msg.err.Error()
			return m, nil
		}
		m.errMsg = ""
		m.closure = &msg.del
		m.notice = fmt.Sprintf("Cl_T: %d admitted, %d withheld", len(msg.del.Closure.Nodes), len(msg.del.Withheld))
		return m, nil

	case msgGuard:
		m.busy = false
		if msg.err != nil {
			m.errMsg = msg.err.Error()
			return m, nil
		}
		m.errMsg = ""
		m.guardRes = &msg.res
		m.rightOff = 0
		if msg.res.Allowed {
			m.notice = fmt.Sprintf("Guard ALLOWED %s (%d checked)", m.guardTool, msg.res.Checked)
		} else {
			m.notice = fmt.Sprintf("Guard BLOCKED %s (%d blocks)", m.guardTool, len(msg.res.Blocks))
		}
		return m, nil

	case msgAction:
		m.busy = false
		if msg.err != nil {
			m.errMsg = msg.err.Error()
			return m, nil
		}
		m.errMsg = ""
		m.notice = msg.notice
		if msg.reload {
			return m, m.cmdReload()
		}
		return m, nil

	case tea.MouseMsg:
		return m.handleMouse(msg)

	case tea.KeyMsg:
		return m.handleKey(msg)
	}
	return m, nil
}

func (m Model) handleMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	m.hoverX = msg.X
	m.hoverY = msg.Y
	m.hasHover = true

	// Pure pointer motion only updates hover coordinates; View() renders hover highlights in a single pass.
	if msg.Action == tea.MouseActionMotion && msg.Button == tea.MouseButtonNone {
		return m, nil
	}

	frame := m.buildFrame()

	// Mouse wheel scrolling targets whichever pane the cursor is over
	switch msg.Button {
	case tea.MouseButtonWheelUp, tea.MouseButtonWheelDown:
		if m.showHelp {
			return m, nil
		}
		delta := 3
		if msg.Button == tea.MouseButtonWheelUp {
			delta = -3
		}
		hitPane := m.hitPaneAt(frame.zones, msg.X, msg.Y)
		if hitPane == zonePaneRight {
			if m.tab == tabHome {
				// Home right pane is proposals list
				return m.moveCursor(delta/3, frame)
			}
			m.rightOff = clampInt(m.rightOff+delta, 0, frame.rightMaxOff)
			return m, nil
		}
		if hitPane == zonePaneLeft {
			if m.tab == tabHome {
				m.wmOff = clampInt(m.wmOff+delta, 0, frame.leftMaxOff)
				return m, nil
			}
			if m.tab == tabGuard {
				return m, nil
			}
			step := 1
			if delta < 0 {
				step = -1
			}
			return m.moveCursor(step, frame)
		}
		return m, nil
	}

	if msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return m, nil
	}

	// Hit-test in reverse registration order so specific items/chips win over enclosing panes
	for i := len(frame.zones) - 1; i >= 0; i-- {
		z := frame.zones[i]
		if !z.contains(msg.X, msg.Y) {
			continue
		}
		switch z.Kind {
		case zoneOverlayBackdrop:
			m.showHelp = false
			return m, nil

		case zoneTab:
			m.showHelp = false
			m.guardEditing = false
			return m.switchTab(tabID(z.Index))

		case zoneAction:
			return m.runActionID(z.ID)

		case zoneFilterChip:
			return m.applyFilterChip(z.ID)

		case zoneGuardPreset:
			if z.Index >= 0 && z.Index < len(guardPresets) {
				pr := guardPresets[z.Index]
				m.guardTool = pr.Tool
				m.guardArg = pr.Arg
				m.guardToolInput.SetValue(pr.Tool)
				m.guardArgInput.SetValue(pr.Arg)
				m.guardEditing = false
				m.busy = true
				return m, m.cmdGuardCheck()
			}
			return m, nil

		case zoneListItem:
			m.confirmWithdrawDoc = ""
			m.cursor = z.Index
			m.clampCursor()
			if m.tab == tabHome {
				m.focusRight = true
				return m, nil
			}
			m.focusRight = false
			m.rightOff = 0
			if m.tab == tabThreads && m.cursor < len(m.threads) {
				return m, m.cmdLoadThreadArts(m.threads[m.cursor].ThreadID)
			}
			return m, nil

		case zoneGraphEdge:
			return m.jumpToGraphNode(z.ID)

		case zonePaneLeft:
			m.focusRight = false
			return m, nil

		case zonePaneRight:
			m.focusRight = true
			if m.tab == tabGuard && m.guardEditing {
				m.finishGuardEdit()
			}
			return m, nil
		}
	}
	return m, nil
}

func (m Model) hitPaneAt(zones []hitZone, x, y int) zoneKind {
	for i := len(zones) - 1; i >= 0; i-- {
		z := zones[i]
		if (z.Kind == zonePaneLeft || z.Kind == zonePaneRight) && z.contains(x, y) {
			return z.Kind
		}
	}
	return -1
}

func (m Model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// Help overlay intercepts keys
	if m.showHelp {
		switch msg.String() {
		case "ctrl+c":
			return m, tea.Quit
		case "esc", "?", "q":
			m.showHelp = false
			return m, nil
		}
		return m, nil
	}

	// Active modal text input (Search or New Memory)
	if m.searching || m.addingMem {
		return m.handleInputKey(msg)
	}

	// Active Guard field editor
	if m.tab == tabGuard && m.guardEditing {
		return m.handleGuardEditKey(msg)
	}

	// Inline withdraw confirmation on Memories tab
	if m.confirmWithdrawDoc != "" {
		switch msg.String() {
		case "y", "Y", "enter":
			doc := m.confirmWithdrawDoc
			m.confirmWithdrawDoc = ""
			m.busy = true
			return m, m.cmdWithdrawMemory(doc)
		case "n", "N", "esc":
			m.confirmWithdrawDoc = ""
			m.notice = "Withdraw cancelled"
			return m, nil
		case "ctrl+c":
			return m, tea.Quit
		}
	}

	frame := m.buildFrame()

	switch msg.String() {
	case "ctrl+c", "q":
		return m, tea.Quit
	case "?":
		m.showHelp = !m.showHelp
		return m, nil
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
		if m.tab == tabGuard {
			m.guardField = (m.guardField + 1) % 2
			return m, nil
		}
		return m.switchTab(tabID((int(m.tab) + 1) % len(tabNames)))
	case "shift+tab":
		return m.switchTab(tabID((int(m.tab) + len(tabNames) - 1) % len(tabNames)))

	// Focus switching across ALL split tabs
	case "l", "right":
		m.focusRight = true
		return m, nil
	case "h", "left":
		m.focusRight = false
		return m, nil
	case "esc":
		if m.focusRight {
			m.focusRight = false
			return m, nil
		}
		if m.tab == tabMemories && m.memQuery != "" {
			m.memQuery = ""
			m.cursor = 0
			m.leftOff = 0
			return m, m.cmdReload()
		}
		return m, nil

	// Vertical navigation & clamped scrolling
	case "j", "down":
		return m.scrollOrMove(1, frame)
	case "k", "up":
		return m.scrollOrMove(-1, frame)
	case "pgdown", "ctrl+d":
		step := max(5, frame.rightViewRows/2)
		return m.scrollOrMove(step, frame)
	case "pgup", "ctrl+u":
		step := max(5, frame.rightViewRows/2)
		return m.scrollOrMove(-step, frame)
	case "g":
		return m.jumpStartEnd(false, frame)
	case "G":
		return m.jumpStartEnd(true, frame)

	// Global actions
	case "r":
		m.busy = true
		m.notice = "Reloading state…"
		return m, m.cmdReload()
	case "s":
		return m.runActionID("sync")
	case "/":
		return m.runActionID("search")

	// Tab-specific actions
	case "a":
		if m.tab == tabHome {
			return m.runActionID("approve")
		}
	case "x":
		if m.tab == tabHome {
			return m.runActionID("reject")
		}
		if m.tab == tabGraph {
			return m.runActionID("clear_graph")
		}
	case "R":
		if m.tab == tabHome {
			return m.runActionID("refresh_wm")
		}
	case "S":
		if m.tab == tabHome {
			return m.runActionID("cross_sync")
		}
	case "M":
		if m.tab == tabHome {
			return m.runActionID("magpie")
		}
	case "b":
		if m.tab == tabGraph {
			return m.runActionID("backtrace")
		}
	case "c":
		if m.tab == tabGraph {
			return m.runActionID("closure")
		}
		if m.tab == tabMemories && m.memQuery != "" {
			return m.runActionID("clear_search")
		}
	case "d":
		if m.tab == tabGraph {
			return m.runActionID("drift")
		}
		if m.tab == tabMemories {
			return m.runActionID("withdraw_mem")
		}
	case "n":
		if m.tab == tabMemories {
			return m.runActionID("new_mem")
		}
	case "f":
		if m.tab == tabGraph {
			order := []string{"ALL", "D", "E", "M0", "OVERLAY"}
			cur := m.graphLayer
			if cur == "" {
				cur = "ALL"
			}
			for i, v := range order {
				if v == cur {
					return m.applyFilterChip(order[(i+1)%len(order)])
				}
			}
		}
		if m.tab == tabThreads {
			order := []string{"", "pi", "codex", "claude", "agy"}
			for i, v := range order {
				if v == m.srcFilter {
					return m.applyFilterChip(order[(i+1)%len(order)])
				}
			}
		}
	case "t":
		if m.tab == tabThreads {
			return m.runActionID("toggle_tools")
		}
	case "e":
		if m.tab == tabThreads {
			return m.runActionID("expand_tools")
		}
	case "D":
		if m.tab == tabThreads {
			return m.runActionID("distill")
		}
	case "i":
		if m.tab == tabGuard {
			return m.runActionID("guard_toggle_edit")
		}
	case "enter":
		if m.tab == tabGuard {
			return m.runActionID("guard_run")
		}
		if m.tab == tabThreads && len(m.threads) > 0 {
			m.focusRight = !m.focusRight
			if m.loadedThread != m.threads[m.cursor].ThreadID {
				return m, m.cmdLoadThreadArts(m.threads[m.cursor].ThreadID)
			}
			return m, nil
		}
		if m.tab == tabGraph && len(m.visibleGraphNodes()) > 0 {
			m.focusRight = !m.focusRight
			return m, nil
		}
		if m.tab == tabMemories && len(m.memories) > 0 {
			m.focusRight = !m.focusRight
			return m, nil
		}
	}
	return m, nil
}

func (m Model) scrollOrMove(delta int, frame renderedFrame) (tea.Model, tea.Cmd) {
	if m.tab == tabGuard {
		if m.focusRight {
			m.rightOff = clampInt(m.rightOff+delta, 0, frame.rightMaxOff)
			return m, nil
		}
		if delta > 0 {
			m.guardField = 1
		} else {
			m.guardField = 0
		}
		return m, nil
	}
	if m.tab == tabHome {
		if !m.focusRight {
			// Scroll Working Memory
			m.wmOff = clampInt(m.wmOff+delta, 0, frame.leftMaxOff)
			return m, nil
		}
		return m.moveCursor(delta, frame)
	}
	if m.focusRight {
		m.rightOff = clampInt(m.rightOff+delta, 0, frame.rightMaxOff)
		return m, nil
	}
	return m.moveCursor(delta, frame)
}

func (m Model) jumpStartEnd(toEnd bool, frame renderedFrame) (tea.Model, tea.Cmd) {
	if m.tab == tabHome && !m.focusRight {
		if toEnd {
			m.wmOff = frame.leftMaxOff
		} else {
			m.wmOff = 0
		}
		return m, nil
	}
	if m.focusRight && m.tab != tabHome {
		if toEnd {
			m.rightOff = frame.rightMaxOff
		} else {
			m.rightOff = 0
		}
		return m, nil
	}
	n := m.listLen()
	if n == 0 {
		return m, nil
	}
	if toEnd {
		m.cursor = n - 1
	} else {
		m.cursor = 0
	}
	m.syncListOffset(frame)
	m.rightOff = 0
	if m.tab == tabThreads && m.cursor < len(m.threads) {
		return m, m.cmdLoadThreadArts(m.threads[m.cursor].ThreadID)
	}
	return m, nil
}

func (m Model) moveCursor(delta int, frame renderedFrame) (tea.Model, tea.Cmd) {
	n := m.listLen()
	if n == 0 {
		return m, nil
	}
	prev := m.cursor
	m.cursor = clampInt(m.cursor+delta, 0, n-1)
	m.syncListOffset(frame)
	if m.cursor != prev {
		m.rightOff = 0
		m.confirmWithdrawDoc = ""
		if m.tab == tabThreads && m.cursor < len(m.threads) {
			return m, m.cmdLoadThreadArts(m.threads[m.cursor].ThreadID)
		}
	}
	return m, nil
}

func (m *Model) syncListOffset(frame renderedFrame) {
	viewRows := frame.leftViewRows
	if m.tab == tabHome {
		viewRows = frame.rightViewRows
	}
	if viewRows < 1 {
		viewRows = 1
	}
	start, _, _ := computeListWindow(m.listLen(), m.cursor, viewRows, m.leftOff)
	m.leftOff = start
}

func (m Model) runActionID(id string) (tea.Model, tea.Cmd) {
	switch id {
	case "help":
		m.showHelp = !m.showHelp
		return m, nil
	case "close_help":
		m.showHelp = false
		return m, nil
	case "sync":
		m.busy = true
		m.notice = "Syncing pi, codex, claude, agy…"
		return m, m.cmdSync()
	case "cross_sync":
		m.busy = true
		m.notice = "Running cross-device sync…"
		return m, m.cmdCrossSync()
	case "magpie":
		m.busy = true
		m.notice = "Connecting Hybrid LLM to Magpie…"
		return m, m.cmdConnectMagpie()
	case "refresh_wm":
		m.busy = true
		m.notice = "Refreshing Working Memory…"
		return m, m.cmdRefreshWM()
	case "approve":
		if len(m.proposals) > 0 && m.cursor < len(m.proposals) {
			m.busy = true
			return m, m.cmdResolveProposal(m.proposals[m.cursor].ProposalID, true)
		}
		return m, nil
	case "reject":
		if len(m.proposals) > 0 && m.cursor < len(m.proposals) {
			m.busy = true
			return m, m.cmdResolveProposal(m.proposals[m.cursor].ProposalID, false)
		}
		return m, nil
	case "backtrace":
		nodes := m.visibleGraphNodes()
		if len(nodes) > 0 && m.cursor < len(nodes) {
			m.busy = true
			return m, m.cmdAnalyze("backtrace", nodes[m.cursor].ID)
		}
		return m, nil
	case "closure":
		nodes := m.visibleGraphNodes()
		if len(nodes) > 0 && m.cursor < len(nodes) {
			n := nodes[m.cursor]
			if n.Layer == "D" {
				m.busy = true
				return m, m.cmdClosure(n.RawID)
			}
			m.notice = "Closure Cl_T applies to Layer-D memory nodes"
		}
		return m, nil
	case "drift":
		m.busy = true
		return m, m.cmdAnalyze("drift_audit", "")
	case "clear_graph":
		m.highlight = map[string]bool{}
		m.analysis = nil
		m.closure = nil
		m.notice = "Cleared graph analyzer overlays"
		return m, nil
	case "search":
		m.searching = true
		m.addingMem = false
		m.input.SetValue(m.memQuery)
		m.input.Placeholder = "SearchFTS query (Enter to apply, Esc to cancel)"
		m.input.Focus()
		return m, nil
	case "clear_search":
		m.memQuery = ""
		m.cursor = 0
		m.leftOff = 0
		m.rightOff = 0
		return m, m.cmdReload()
	case "new_mem":
		m.addingMem = true
		m.searching = false
		if m.newMemType == "" {
			m.newMemType = "decision"
		}
		m.input.SetValue("")
		m.input.Placeholder = "Title: body  (or just body · Tab changes type)"
		m.input.Focus()
		return m, nil
	case "withdraw_mem":
		if len(m.memories) > 0 && m.cursor < len(m.memories) {
			m.confirmWithdrawDoc = m.memories[m.cursor].Doc
		}
		return m, nil
	case "confirm_withdraw":
		if m.confirmWithdrawDoc != "" {
			doc := m.confirmWithdrawDoc
			m.confirmWithdrawDoc = ""
			m.busy = true
			return m, m.cmdWithdrawMemory(doc)
		}
		return m, nil
	case "cancel_withdraw":
		m.confirmWithdrawDoc = ""
		return m, nil
	case "toggle_tools":
		m.showTools = !m.showTools
		m.rightOff = 0
		return m, nil
	case "expand_tools":
		m.expandTools = !m.expandTools
		return m, nil
	case "distill":
		if len(m.threads) > 0 && m.cursor < len(m.threads) {
			m.busy = true
			m.notice = "Distilling thread " + m.threads[m.cursor].ThreadID + "…"
			return m, m.cmdDistillThread(m.threads[m.cursor].ThreadID)
		}
		return m, nil
	case "guard_run":
		if m.guardEditing {
			m.finishGuardEdit()
		}
		m.busy = true
		return m, m.cmdGuardCheck()
	case "guard_edit_tool":
		m.startGuardEdit(0)
		return m, nil
	case "guard_edit_args":
		m.startGuardEdit(1)
		return m, nil
	case "guard_toggle_edit":
		if m.guardEditing {
			m.finishGuardEdit()
		} else {
			m.startGuardEdit(m.guardField)
		}
		return m, nil
	}
	return m, nil
}

func (m *Model) startGuardEdit(field int) {
	m.guardEditing = true
	m.guardField = field
	m.focusRight = false
	m.guardToolInput.SetValue(m.guardTool)
	m.guardArgInput.SetValue(m.guardArg)
	if field == 0 {
		m.guardToolInput.Focus()
		m.guardToolInput.CursorEnd()
		m.guardArgInput.Blur()
	} else {
		m.guardArgInput.Focus()
		m.guardArgInput.CursorEnd()
		m.guardToolInput.Blur()
	}
}

func (m *Model) finishGuardEdit() {
	m.guardTool = strings.TrimSpace(m.guardToolInput.Value())
	m.guardArg = strings.TrimSpace(m.guardArgInput.Value())
	m.guardEditing = false
	m.guardToolInput.Blur()
	m.guardArgInput.Blur()
}

func (m Model) handleGuardEditKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "esc":
		m.finishGuardEdit()
		return m, nil
	case "tab", "shift+tab":
		m.guardTool = strings.TrimSpace(m.guardToolInput.Value())
		m.guardArg = strings.TrimSpace(m.guardArgInput.Value())
		m.startGuardEdit((m.guardField + 1) % 2)
		return m, nil
	case "enter":
		m.finishGuardEdit()
		m.busy = true
		return m, m.cmdGuardCheck()
	}
	var cmd tea.Cmd
	if m.guardField == 0 {
		m.guardToolInput, cmd = m.guardToolInput.Update(msg)
		m.guardTool = m.guardToolInput.Value()
	} else {
		m.guardArgInput, cmd = m.guardArgInput.Update(msg)
		m.guardArg = m.guardArgInput.Value()
	}
	return m, cmd
}

func (m Model) applyFilterChip(id string) (tea.Model, tea.Cmd) {
	if m.tab == tabGraph {
		if id == "ALL" {
			m.graphLayer = ""
		} else {
			m.graphLayer = id
		}
		m.cursor = 0
		m.leftOff = 0
		m.rightOff = 0
		m.clampCursor()
		return m, nil
	}
	if m.tab == tabThreads {
		m.srcFilter = id
		m.cursor = 0
		m.leftOff = 0
		m.rightOff = 0
		m.busy = true
		return m, m.cmdReload()
	}
	return m, nil
}

func (m Model) jumpToGraphNode(nodeID string) (tea.Model, tea.Cmd) {
	// First search in current visible nodes; if hidden by layer filter, reset filter to ALL
	nodes := m.visibleGraphNodes()
	for i, n := range nodes {
		if n.ID == nodeID {
			m.cursor = i
			m.rightOff = 0
			m.syncListOffset(m.buildFrame())
			m.notice = "Jumped to " + n.Label
			return m, nil
		}
	}
	m.graphLayer = ""
	for i, n := range m.graph.Nodes {
		if n.ID == nodeID {
			m.cursor = i
			m.rightOff = 0
			m.syncListOffset(m.buildFrame())
			m.notice = "Jumped to " + n.Label + " (layer filter reset to All)"
			return m, nil
		}
	}
	return m, nil
}

func (m Model) handleInputKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "esc":
		m.searching = false
		m.addingMem = false
		m.input.Blur()
		return m, nil
	case "tab":
		if m.addingMem {
			for i, t := range memoryUnitTypes {
				if t == m.newMemType {
					m.newMemType = memoryUnitTypes[(i+1)%len(memoryUnitTypes)]
					return m, nil
				}
			}
			m.newMemType = memoryUnitTypes[0]
			return m, nil
		}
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
			m.leftOff = 0
			m.rightOff = 0
			m.focusRight = false
			return m, m.cmdReload()
		}
		if val != "" {
			title, body := "", val
			if t, b, ok := strings.Cut(val, ":"); ok && len(strings.TrimSpace(t)) > 0 && len(strings.TrimSpace(b)) > 0 {
				title = strings.TrimSpace(t)
				body = strings.TrimSpace(b)
			}
			m.busy = true
			return m, m.cmdAddMemory(store.AddMemoryInput{
				Title:    title,
				Body:     body,
				UnitType: m.newMemType,
				Origin:   "tui",
			})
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
	m.leftOff = 0
	m.rightOff = 0
	m.confirmWithdrawDoc = ""
	m.guardEditing = false
	m.focusRight = (t == tabHome && len(m.proposals) > 0)
	m.clampAll()
	if t == tabThreads && len(m.threads) > 0 {
		return m, m.cmdLoadThreadArts(m.threads[0].ThreadID)
	}
	return m, nil
}

func (m *Model) clampAll() {
	m.clampCursor()
	frame := m.buildFrame()
	m.syncListOffset(frame)
	m.rightOff = clampInt(m.rightOff, 0, frame.rightMaxOff)
	if m.tab == tabHome {
		m.wmOff = clampInt(m.wmOff, 0, frame.leftMaxOff)
	}
}

func (m *Model) clampCursor() {
	n := m.listLen()
	if n == 0 {
		m.cursor = 0
		m.leftOff = 0
		return
	}
	m.cursor = clampInt(m.cursor, 0, n-1)
}

func (m Model) listLen() int {
	switch m.tab {
	case tabHome:
		return len(m.proposals)
	case tabGraph:
		return len(m.visibleGraphNodes())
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

func clampInt(v, lo, hi int) int {
	if hi < lo {
		return lo
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
