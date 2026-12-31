package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/pi-dal/smashmem/internal/store"
)

type guardPreset struct {
	Label string
	Tool  string
	Arg   string
}

var guardPresets = []guardPreset{
	{Label: "restore_snapshot", Tool: "restore_snapshot", Arg: "cluster=db1"},
	{Label: "deploy_prod", Tool: "deploy_prod", Arg: "env=production,service=api"},
	{Label: "drop_table", Tool: "drop_table", Arg: "database=main,table=users"},
}

func (m Model) buildFrame() renderedFrame {
	W := max(60, m.width)
	H := max(16, m.height)
	var zones []hitZone

	// When Help modal is open, background hover is suppressed so only modal controls hover.
	hover := hoverState{Active: m.hasHover && !m.showHelp, X: m.hoverX, Y: m.hoverY}
	modalHover := hoverState{Active: m.hasHover, X: m.hoverX, Y: m.hoverY}

	// ── Row 0: Header Bar (Brand + Clickable Tabs + Stats + [?]) ──────────
	headerLine := m.renderHeader(W, hover, &zones)

	// ── Row 1: Status / Notice / Busy / Error Strip ───────────────────────
	statusLine := m.renderStatusStrip(W, &zones)

	lines := make([]string, 0, H)
	lines = append(lines, headerLine, statusLine)

	// ── Optional Input Bar (SearchFTS or New Memory) ──────────────────────
	if m.searching || m.addingMem {
		inLines := m.renderInputBar(W, len(lines), &zones)
		lines = append(lines, inLines...)
	}

	bodyTop := len(lines)
	bodyH := max(6, H-bodyTop-1)

	var bodyLines []string
	var leftMaxOff, rightMaxOff, leftViewRows, rightViewRows int

	switch m.tab {
	case tabHome:
		bodyLines, leftMaxOff, rightMaxOff, leftViewRows, rightViewRows = m.renderHome(W, bodyTop, bodyH, hover, &zones)
	case tabGraph:
		bodyLines, leftMaxOff, rightMaxOff, leftViewRows, rightViewRows = m.renderGraph(W, bodyTop, bodyH, hover, &zones)
	case tabMemories:
		bodyLines, leftMaxOff, rightMaxOff, leftViewRows, rightViewRows = m.renderMemories(W, bodyTop, bodyH, hover, &zones)
	case tabThreads:
		bodyLines, leftMaxOff, rightMaxOff, leftViewRows, rightViewRows = m.renderThreads(W, bodyTop, bodyH, hover, &zones)
	case tabGuard:
		bodyLines, leftMaxOff, rightMaxOff, leftViewRows, rightViewRows = m.renderGuard(W, bodyTop, bodyH, hover, &zones)
	case tabAPI:
		bodyLines, leftMaxOff, rightMaxOff, leftViewRows, rightViewRows = m.renderAPI(W, bodyTop, bodyH, hover, &zones)
	}

	lines = append(lines, bodyLines...)

	// Pad or trim body strictly so footer lands on row H-1
	for len(lines) < H-1 {
		lines = append(lines, strings.Repeat(" ", W))
	}
	if len(lines) > H-1 {
		lines = lines[:H-1]
	}

	// ── Last Row: Context-Sensitive Footer ────────────────────────────────
	footerLine := m.renderFooter(W, H-1, &zones)
	lines = append(lines, footerLine)

	// ── Optional Help Modal Overlay ───────────────────────────────────────
	if m.showHelp {
		zones = append(zones, hitZone{
			X1: 0, Y1: 0, X2: W, Y2: H,
			Kind: zoneOverlayBackdrop,
		})
		modalLines := m.renderHelpModal(W, H, modalHover, &zones)
		lines = overlayCenteredBox(lines, modalLines, W, H)
	}

	// Final safety guarantee: exact H lines, every line <= W cells
	if len(lines) > H {
		lines = lines[:H]
	}
	for i := range lines {
		if ansi.StringWidth(lines[i]) > W {
			lines[i] = fitLine(lines[i], W)
		}
	}

	return renderedFrame{
		view:          strings.Join(lines, "\n"),
		zones:         zones,
		leftMaxOff:    leftMaxOff,
		rightMaxOff:   rightMaxOff,
		leftViewRows:  leftViewRows,
		rightViewRows: rightViewRows,
	}
}

func (m Model) renderHeader(W int, hover hoverState, zones *[]hitZone) string {
	compact := W < 108

	brandText := " ◆ SmashMem "
	if compact {
		brandText = " ◆ SM "
	}
	brand := stBrand.Render(brandText)

	helpLbl := " ? "
	helpW := ansi.StringWidth(helpLbl)
	helpX := W - helpW - 1
	helpHovered := hover.in(helpX, 0, helpX+helpW, 1)
	helpStyled := stChip.Render(helpLbl)
	switch {
	case m.showHelp && helpHovered:
		helpStyled = stChipActiveHover.Render(helpLbl)
	case m.showHelp:
		helpStyled = stChipActive.Render(helpLbl)
	case helpHovered:
		helpStyled = stChipHover.Render(helpLbl)
	}

	// Build stats badge if space permits
	var statsStr string
	if W >= 116 {
		statsStr = fmt.Sprintf("D:%d E:%d M0:%d OV:%d PG:%s",
			m.status.Stats.MemoriesD, m.status.Stats.HGArtifactsE, m.status.Stats.SourcesM0, m.status.Stats.OverlayNodes, shortPG(m.status.PostgresVersion))
	} else if W >= 96 {
		statsStr = fmt.Sprintf("D:%d E:%d M0:%d",
			m.status.Stats.MemoriesD, m.status.Stats.HGArtifactsE, m.status.Stats.SourcesM0)
	}

	var b strings.Builder
	curX := 0
	b.WriteString(brand)
	curX += ansi.StringWidth(brandText)

	// Reserve space on the right for help chip (+ optional stats)
	rightReserve := helpW + 1
	statsRendered := ""
	statsW := 0
	if statsStr != "" {
		statsRendered = stDim.Render(statsStr)
		statsW = ansi.StringWidth(statsStr)
	}

	tabPad := " "
	if !compact && W >= 112 {
		tabPad = "  "
	}

	for i, name := range tabNames {
		lbl := fmt.Sprintf("%s%d %s%s", tabPad, i+1, name, tabPad)
		if compact {
			lbl = fmt.Sprintf(" %d %s ", i+1, name)
		}
		tw := ansi.StringWidth(lbl)
		if curX+1+tw > W-rightReserve {
			lbl = fmt.Sprintf(" %d ", i+1)
			tw = ansi.StringWidth(lbl)
			if curX+1+tw > W-rightReserve {
				break
			}
		}
		b.WriteByte(' ')
		curX++
		tabHovered := hover.in(curX, 0, curX+tw, 1)
		switch {
		case tabID(i) == m.tab:
			b.WriteString(stTabActive.Render(lbl))
		case tabHovered:
			b.WriteString(stTabHover.Render(lbl))
		default:
			b.WriteString(stTabInactive.Render(lbl))
		}
		*zones = append(*zones, hitZone{
			X1: curX, Y1: 0,
			X2: curX + tw, Y2: 1,
			Kind:  zoneTab,
			Index: i,
		})
		curX += tw
	}

	// Place stats + [?] right-aligned
	remaining := W - curX
	if statsW > 0 && remaining >= statsW+helpW+3 {
		gap := remaining - statsW - helpW - 2
		b.WriteString(strings.Repeat(" ", gap))
		b.WriteString(statsRendered)
		b.WriteByte(' ')
		b.WriteString(helpStyled)
		b.WriteByte(' ')
		*zones = append(*zones, hitZone{
			X1: helpX, Y1: 0, X2: helpX + helpW, Y2: 1,
			Kind: zoneAction, ID: "help",
		})
	} else if remaining >= helpW+1 {
		gap := remaining - helpW - 1
		b.WriteString(strings.Repeat(" ", gap))
		b.WriteString(helpStyled)
		b.WriteByte(' ')
		*zones = append(*zones, hitZone{
			X1: helpX, Y1: 0, X2: helpX + helpW, Y2: 1,
			Kind: zoneAction, ID: "help",
		})
	}

	return fitLine(b.String(), W)
}

func (m Model) renderStatusStrip(W int, zones *[]hitZone) string {
	// Always exactly 1 row so body coordinates never shift when notices appear/disappear.
	if m.errMsg != "" {
		msg := "✕ Error: " + sanitizeSingleLine(m.errMsg)
		return fitLine(" "+stDanger.Render(clip(msg, max(1, W-2))), W)
	}
	if m.busy {
		msg := "⟳ Working: " + sanitizeSingleLine(m.notice)
		if m.notice == "" {
			msg = "⟳ Refreshing SmashMem state…"
		}
		return fitLine(" "+stWarn.Render(clip(msg, max(1, W-2))), W)
	}
	if m.notice != "" {
		msg := "● " + sanitizeSingleLine(m.notice)
		return fitLine(" "+stOk.Render(clip(msg, max(1, W-2))), W)
	}
	// Quiet hairline separator with subtle API endpoint hint on the right
	rightHint := " " + m.apiURL + " "
	rw := ansi.StringWidth(rightHint)
	if W > rw+12 {
		return stDim.Render(strings.Repeat("─", W-rw-1) + rightHint + "─")
	}
	return stDim.Render(strings.Repeat("─", W))
}

func (m Model) renderInputBar(W, topY int, zones *[]hitZone) []string {
	title := "SearchFTS Memories"
	hint := "Enter apply · Esc cancel"
	prefix := "/ "
	if m.addingMem {
		title = fmt.Sprintf("New Layer-D Memory [%s]", m.newMemType)
		hint = "Tab type · Enter save · Esc cancel"
		prefix = "+ "
	}
	innerW := max(10, W-4)
	inp := m.input
	inp.Width = max(10, innerW-ansi.StringWidth(prefix)-2)
	line := stKeyHint.Render(prefix) + inp.View()
	return renderPaneBox(paneSpec{
		OuterW:     W,
		OuterH:     3,
		Title:      title,
		RightBadge: hint,
		Focused:    true,
		Lines:      []string{line},
	})
}

func (m Model) renderFooter(W, rowY int, zones *[]hitZone) string {
	var hints []string
	switch m.tab {
	case tabHome:
		hints = []string{"h/l pane", "j/k scroll/select", "a approve", "x reject", "R refresh WM", "s import", "S sync", "? help", "q quit"}
	case tabGraph:
		hints = []string{"h/l pane", "f layer", "b backtrace", "c closure Cl_T", "d drift", "x clear", "Enter jump", "? help", "q quit"}
	case tabMemories:
		hints = []string{"h/l pane", "j/k scroll", "/ search", "n new", "d withdraw", "r reload", "? help", "q quit"}
	case tabThreads:
		hints = []string{"h/l pane", "f source", "t tools", "e expand", "D distill", "s import", "? help", "q quit"}
	case tabGuard:
		hints = []string{"i edit", "Tab field", "Enter run check", "1-6 tabs", "? help", "q quit"}
	case tabAPI:
		hints = []string{"h/l pane", "j/k scroll", "r reload", "1-6 tabs", "? help", "q quit"}
	}
	text := strings.Join(hints, "  ·  ")
	if ansi.StringWidth(text)+2 > W {
		text = strings.Join(hints, " · ")
	}
	return fitLine(" "+stDim.Render(clip(text, max(1, W-2))), W)
}

func splitWidths(W, leftPct, minLeft, minRight int) (leftW, rightW int) {
	usable := max(20, W-1) // 1 col gap between panes
	leftW = usable * leftPct / 100
	if leftW < minLeft {
		leftW = minLeft
	}
	if usable-leftW < minRight {
		leftW = max(12, usable-minRight)
	}
	rightW = max(12, usable-leftW)
	return leftW, rightW
}

// ── Tab 1: Home (Working Memory + Pending Proposals) ─────────────────────────
func (m Model) renderHome(W, bodyTop, bodyH int, hover hoverState, zones *[]hitZone) ([]string, int, int, int, int) {
	leftW, rightW := splitWidths(W, 56, 30, 26)
	*zones = append(*zones,
		hitZone{X1: 0, Y1: bodyTop, X2: leftW, Y2: bodyTop + bodyH, Kind: zonePaneLeft},
		hitZone{X1: leftW + 1, Y1: bodyTop, X2: W, Y2: bodyTop + bodyH, Kind: zonePaneRight},
	)

	// Left Pane: Working Memory (Markdown rendered!)
	leftTextW := max(10, leftW-4)
	leftContentH := max(2, bodyH-2)
	leftToolbar := renderChipRow([]chipItem{
		{Label: "R Refresh", Kind: zoneAction, ID: "refresh_wm"},
		{Label: "s Import", Kind: zoneAction, ID: "sync"},
		{Label: "S Sync", Kind: zoneAction, ID: "cross_sync"},
		{Label: "M Magpie", Kind: zoneAction, ID: "magpie"},
	}, 2, bodyTop+1, leftTextW, hover, zones)

	wmText := strings.TrimSpace(m.wm.Content)
	var wmRendered []string
	if wmText == "" {
		wmRendered = wrapText("No Working Memory yet. Press Shift+R or click [R Refresh] to synthesize today's briefing.", leftTextW)
		for i := range wmRendered {
			wmRendered[i] = stMuted.Render(wmRendered[i])
		}
	} else {
		wmRendered = renderMarkdown(wmText, leftTextW)
	}
	wmViewRows := max(1, leftContentH-2)
	wmMaxOff := max(0, len(wmRendered)-wmViewRows)
	wmOff := min(max(0, m.wmOff), wmMaxOff)
	wmEnd := min(len(wmRendered), wmOff+wmViewRows)

	leftLines := make([]string, 0, leftContentH)
	leftLines = append(leftLines, leftToolbar, stDim.Render(strings.Repeat("─", leftTextW)))
	leftLines = append(leftLines, wmRendered[wmOff:wmEnd]...)

	wmTitle := "Working Memory"
	if m.wm.DayKey != "" {
		wmTitle += " · " + m.wm.DayKey
	}
	leftBox := renderPaneBox(paneSpec{
		OuterW:         leftW,
		OuterH:         bodyH,
		Title:          wmTitle,
		RightBadge:     m.wm.Source,
		FooterInfo:     scrollFooterText(wmOff, wmViewRows, len(wmRendered)),
		Focused:        !m.focusRight,
		Hovered:        hover.in(0, bodyTop, leftW, bodyTop+bodyH),
		Lines:          leftLines,
		ScrollOff:      wmOff,
		TotalLines:     len(wmRendered),
		ViewRows:       wmViewRows,
		ScrollStartRow: 2,
	})

	// Right Pane: Pending Proposals (List + Selected Markdown Preview + Approve/Reject)
	rightTextW := max(10, rightW-4)
	rightContentH := max(2, bodyH-2)
	rightBaseX := leftW + 1 + 2

	rightLines := make([]string, 0, rightContentH)
	propListRows := max(2, rightContentH/2-1)
	if len(m.proposals) == 0 {
		propListRows = rightContentH
	}
	pStart, pEnd, pMaxOff := computeListWindow(len(m.proposals), m.cursor, propListRows, m.leftOff)

	if len(m.proposals) == 0 {
		rightLines = append(rightLines, stMuted.Render("No pending proposals."), "")
		for _, wl := range wrapText("Use Threads → [D Distill] or MCP/Desktop to propose Layer-D memories.", rightTextW) {
			rightLines = append(rightLines, stDim.Render(wl))
		}
	} else {
		for i := pStart; i < pEnd; i++ {
			p := m.proposals[i]
			rowY := bodyTop + 1 + len(rightLines)
			tag := fmt.Sprintf("[%s]", p.UnitType)
			rowText := tag + " " + clip(p.Title, max(6, rightTextW-ansi.StringWidth(tag)-4))
			rowHovered := hover.in(leftW+2, rowY, W-1, rowY+1)
			switch {
			case i == m.cursor:
				rightLines = append(rightLines, fitSelectedRow("▸ ", rowText, rightTextW))
			case rowHovered:
				rightLines = append(rightLines, fitHoverRow("· ", rowText, rightTextW))
			default:
				rightLines = append(rightLines, "  "+stMuted.Render(tag)+" "+stInk.Render(clip(p.Title, max(6, rightTextW-ansi.StringWidth(tag)-4))))
			}
			*zones = append(*zones, hitZone{
				X1: leftW + 2, Y1: rowY, X2: W - 1, Y2: rowY + 1,
				Kind: zoneListItem, Index: i,
			})
		}

		// Selected Proposal Detail + Approve / Reject chips
		if m.cursor >= 0 && m.cursor < len(m.proposals) && len(rightLines)+3 <= rightContentH {
			sel := m.proposals[m.cursor]
			rightLines = append(rightLines, stDim.Render(strings.Repeat("─", rightTextW)))
			chipY := bodyTop + 1 + len(rightLines)
			actRow := renderChipRow([]chipItem{
				{Label: "a Approve", Kind: zoneAction, ID: "approve", Tone: "ok"},
				{Label: "x Reject", Kind: zoneAction, ID: "reject", Tone: "danger"},
			}, rightBaseX, chipY, rightTextW, hover, zones)
			rightLines = append(rightLines, actRow)
			if len(rightLines) < rightContentH {
				rightLines = append(rightLines, stTitle.Render(clip(sel.Title, rightTextW)))
			}
			for _, wl := range renderMarkdown(sel.Body, rightTextW) {
				if len(rightLines) >= rightContentH {
					break
				}
				rightLines = append(rightLines, wl)
			}
		}
	}

	rightBox := renderPaneBox(paneSpec{
		OuterW:     rightW,
		OuterH:     bodyH,
		Title:      fmt.Sprintf("Pending Proposals (%d)", len(m.proposals)),
		FooterInfo: scrollFooterText(pStart, propListRows, len(m.proposals)),
		Focused:    m.focusRight,
		Hovered:    hover.in(leftW+1, bodyTop, W, bodyTop+bodyH),
		Lines:      rightLines,
		ScrollOff:  pStart,
		TotalLines: len(m.proposals),
		ViewRows:   propListRows,
	})

	return joinPaneColumns(leftBox, rightBox), wmMaxOff, pMaxOff, wmViewRows, propListRows
}

// ── Tab 2: Graph (Three-Layer Graph + Provenance & Lineage Inspector) ────────
func (m Model) visibleGraphNodes() []store.GraphNode {
	if m.graphLayer == "" || m.graphLayer == "ALL" {
		return m.graph.Nodes
	}
	out := make([]store.GraphNode, 0, len(m.graph.Nodes))
	for _, n := range m.graph.Nodes {
		if n.Layer == m.graphLayer {
			out = append(out, n)
		}
	}
	return out
}

func (m Model) renderGraph(W, bodyTop, bodyH int, hover hoverState, zones *[]hitZone) ([]string, int, int, int, int) {
	leftW, rightW := splitWidths(W, 54, 32, 28)
	*zones = append(*zones,
		hitZone{X1: 0, Y1: bodyTop, X2: leftW, Y2: bodyTop + bodyH, Kind: zonePaneLeft},
		hitZone{X1: leftW + 1, Y1: bodyTop, X2: W, Y2: bodyTop + bodyH, Kind: zonePaneRight},
	)

	nodes := m.visibleGraphNodes()
	leftTextW := max(10, leftW-4)
	leftContentH := max(2, bodyH-2)

	// Layer Filter Chips
	curLayer := m.graphLayer
	if curLayer == "" {
		curLayer = "ALL"
	}
	filterChips := []chipItem{
		{Label: "All", Kind: zoneFilterChip, ID: "ALL", Active: curLayer == "ALL"},
		{Label: "D", Kind: zoneFilterChip, ID: "D", Active: curLayer == "D"},
		{Label: "E", Kind: zoneFilterChip, ID: "E", Active: curLayer == "E"},
		{Label: "M0", Kind: zoneFilterChip, ID: "M0", Active: curLayer == "M0"},
		{Label: "OV", Kind: zoneFilterChip, ID: "OVERLAY", Active: curLayer == "OVERLAY"},
	}
	filterRow := renderChipRow(filterChips, 2, bodyTop+1, leftTextW, hover, zones)

	listViewRows := max(1, leftContentH-2)
	start, end, leftMaxOff := computeListWindow(len(nodes), m.cursor, listViewRows, m.leftOff)

	leftLines := make([]string, 0, leftContentH)
	leftLines = append(leftLines, filterRow, stDim.Render(strings.Repeat("─", leftTextW)))

	if len(nodes) == 0 {
		leftLines = append(leftLines, stMuted.Render("No nodes in this layer. Press 's' to sync or 'f' for All."))
	} else {
		for i := start; i < end; i++ {
			n := nodes[i]
			rowY := bodyTop + 1 + len(leftLines)
			tagPlain := "[" + n.Layer + "]"
			subPlain := clip(n.SubKind, 10)
			starPlain := "  "
			if m.highlight[n.ID] {
				starPlain = "★ "
			}
			// Exact fixed column widths so selected, hovered, and idle rows align identically
			fixedW := 2 + ansi.StringWidth(starPlain) + ansi.StringWidth(tagPlain) + 1
			if subPlain != "" {
				fixedW += 1 + ansi.StringWidth(subPlain)
			}
			lblMax := max(6, leftTextW-fixedW)
			lbl := clip(n.Label, lblMax)
			lblPad := max(0, lblMax-ansi.StringWidth(lbl))
			plainRow := tagPlain + " " + lbl + strings.Repeat(" ", lblPad)
			if subPlain != "" {
				plainRow += " " + subPlain
			}

			rowHovered := hover.in(1, rowY, leftW-1, rowY+1)
			switch {
			case i == m.cursor:
				leftLines = append(leftLines, fitSelectedRow("▸ "+starPlain, plainRow, leftTextW))
			case rowHovered:
				leftLines = append(leftLines, fitHoverRow("· "+starPlain, plainRow, leftTextW))
			default:
				star := "  "
				if m.highlight[n.ID] {
					star = stOk.Render("★ ")
				}
				row := "  " + star + layerTag(n.Layer) + " " + stInk.Render(lbl) + strings.Repeat(" ", lblPad)
				if subPlain != "" {
					row += " " + stDim.Render(subPlain)
				}
				leftLines = append(leftLines, row)
			}
			*zones = append(*zones, hitZone{
				X1: 1, Y1: rowY, X2: leftW - 1, Y2: rowY + 1,
				Kind: zoneListItem, Index: i,
			})
		}
	}

	leftBox := renderPaneBox(paneSpec{
		OuterW:         leftW,
		OuterH:         bodyH,
		Title:          fmt.Sprintf("Three-Layer Graph (%d/%d nodes · %d edges)", len(nodes), len(m.graph.Nodes), len(m.graph.Edges)),
		FooterInfo:     scrollFooterText(start, listViewRows, len(nodes)),
		Focused:        !m.focusRight,
		Hovered:        hover.in(0, bodyTop, leftW, bodyTop+bodyH),
		Lines:          leftLines,
		ScrollOff:      start,
		TotalLines:     len(nodes),
		ViewRows:       listViewRows,
		ScrollStartRow: 2,
	})

	// Right Pane: Provenance & Lineage Inspector
	rightTextW := max(10, rightW-4)
	rightContentH := max(2, bodyH-2)
	rightBaseX := leftW + 1 + 2

	actRow := renderChipRow([]chipItem{
		{Label: "b Backtrace", Kind: zoneAction, ID: "backtrace"},
		{Label: "c Closure", Kind: zoneAction, ID: "closure"},
		{Label: "d Drift", Kind: zoneAction, ID: "drift"},
		{Label: "x Clear", Kind: zoneAction, ID: "clear_graph"},
	}, rightBaseX, bodyTop+1, rightTextW, hover, zones)

	type inspectorLine struct {
		text       string
		edgeTarget string
		edgeDir    string
		edgeKind   string
	}
	var allInsp []inspectorLine

	if len(nodes) > 0 && m.cursor >= 0 && m.cursor < len(nodes) {
		sel := nodes[m.cursor]
		tagW := ansi.StringWidth("[" + sel.Layer + "] ")
		indent := strings.Repeat(" ", tagW)
		for idx, wl := range wrapText(sel.Label, max(8, rightTextW-tagW)) {
			if idx == 0 {
				allInsp = append(allInsp, inspectorLine{text: layerTag(sel.Layer) + " " + stTitle.Render(wl)})
			} else {
				allInsp = append(allInsp, inspectorLine{text: indent + stTitle.Render(wl)})
			}
		}
		if sel.ID != "" || sel.Subtitle != "" {
			meta := sel.ID
			if sel.Subtitle != "" {
				meta += " · " + sel.Subtitle
			}
			for _, wl := range wrapText(meta, rightTextW) {
				allInsp = append(allInsp, inspectorLine{text: stDim.Render(wl)})
			}
		}
		if sel.Status == "withheld" {
			for _, wl := range wrapText("WITHHELD: "+sel.Reason, rightTextW) {
				allInsp = append(allInsp, inspectorLine{text: stWarn.Render(wl)})
			}
		} else {
			allInsp = append(allInsp, inspectorLine{text: stOk.Render("● Visible_T = true")})
		}

		// Connected edges (hoverable + clickable to jump to neighbor!)
		var edges []store.GraphEdge
		for _, e := range m.graph.Edges {
			if e.Source == sel.ID || e.Target == sel.ID {
				edges = append(edges, e)
			}
		}
		allInsp = append(allInsp, inspectorLine{text: ""})
		allInsp = append(allInsp, inspectorLine{text: stMuted.Render(fmt.Sprintf("Connected Edges (%d) · click to jump:", len(edges)))})
		if len(edges) == 0 {
			allInsp = append(allInsp, inspectorLine{text: stDim.Render("  (none)")})
		} else {
			for _, e := range edges {
				dir, other := "→", e.Target
				if e.Target == sel.ID {
					dir, other = "←", e.Source
				}
				kindTag := "[" + e.Kind + "]"
				otherMax := max(8, rightTextW-ansi.StringWidth(kindTag)-6)
				line := fmt.Sprintf("  %s %s %s", stKeyHint.Render(dir), stInk.Render(clip(other, otherMax)), stDim.Render(kindTag))
				allInsp = append(allInsp, inspectorLine{
					text:       line,
					edgeTarget: other,
					edgeDir:    dir,
					edgeKind:   kindTag,
				})
			}
		}
	} else {
		allInsp = append(allInsp, inspectorLine{text: stMuted.Render("Select a node to inspect provenance & lineage.")})
	}

	if m.analysis != nil {
		allInsp = append(allInsp, inspectorLine{text: ""})
		allInsp = append(allInsp, inspectorLine{text: stOk.Render("Analyzer · " + m.analysis.Analyzer)})
		for _, wl := range renderMarkdown(m.analysis.Summary, rightTextW) {
			allInsp = append(allInsp, inspectorLine{text: wl})
		}
	}
	if m.closure != nil {
		allInsp = append(allInsp, inspectorLine{text: ""})
		allInsp = append(allInsp, inspectorLine{text: stTitle.Render(fmt.Sprintf("Closure Cl_T: %d admitted / %d withheld",
			len(m.closure.Closure.Nodes), len(m.closure.Withheld)))})
		for _, wh := range m.closure.Withheld {
			reason := ""
			if len(wh.Withheld) > 0 {
				reason = fmt.Sprintf(" (%s)", wh.Withheld[0].Reason)
			}
			for _, wl := range wrapText(fmt.Sprintf("  withheld: %s%s", wh.Seed.Doc, reason), rightTextW) {
				allInsp = append(allInsp, inspectorLine{text: stWarn.Render(wl)})
			}
		}
	}

	inspViewRows := max(1, rightContentH-2)
	rightMaxOff := max(0, len(allInsp)-inspViewRows)
	rightOff := min(max(0, m.rightOff), rightMaxOff)
	inspEnd := min(len(allInsp), rightOff+inspViewRows)

	rightLines := make([]string, 0, rightContentH)
	rightLines = append(rightLines, actRow, stDim.Render(strings.Repeat("─", rightTextW)))
	for _, il := range allInsp[rightOff:inspEnd] {
		rowY := bodyTop + 1 + len(rightLines)
		lineText := il.text
		if il.edgeTarget != "" {
			if hover.in(leftW+2, rowY, W-1, rowY+1) {
				otherMax := max(8, rightTextW-ansi.StringWidth(il.edgeKind)-6)
				plain := fmt.Sprintf("  %s %s %s", il.edgeDir, clip(il.edgeTarget, otherMax), il.edgeKind)
				pad := strings.Repeat(" ", max(0, rightTextW-ansi.StringWidth(plain)))
				lineText = stEdgeHover.Render(plain + pad)
			}
			*zones = append(*zones, hitZone{
				X1: leftW + 2, Y1: rowY, X2: W - 1, Y2: rowY + 1,
				Kind: zoneGraphEdge, ID: il.edgeTarget,
			})
		}
		rightLines = append(rightLines, lineText)
	}

	rightBox := renderPaneBox(paneSpec{
		OuterW:         rightW,
		OuterH:         bodyH,
		Title:          "Provenance & Lineage Inspector",
		FooterInfo:     scrollFooterText(rightOff, inspViewRows, len(allInsp)),
		Focused:        m.focusRight,
		Hovered:        hover.in(leftW+1, bodyTop, W, bodyTop+bodyH),
		Lines:          rightLines,
		ScrollOff:      rightOff,
		TotalLines:     len(allInsp),
		ViewRows:       inspViewRows,
		ScrollStartRow: 2,
	})

	return joinPaneColumns(leftBox, rightBox), leftMaxOff, rightMaxOff, listViewRows, inspViewRows
}

// ── Tab 3: Memories (Layer D List + Full Markdown Scrollable Inspector) ──────
func (m Model) renderMemories(W, bodyTop, bodyH int, hover hoverState, zones *[]hitZone) ([]string, int, int, int, int) {
	leftW, rightW := splitWidths(W, 48, 30, 30)
	*zones = append(*zones,
		hitZone{X1: 0, Y1: bodyTop, X2: leftW, Y2: bodyTop + bodyH, Kind: zonePaneLeft},
		hitZone{X1: leftW + 1, Y1: bodyTop, X2: W, Y2: bodyTop + bodyH, Kind: zonePaneRight},
	)

	leftTextW := max(10, leftW-4)
	leftContentH := max(2, bodyH-2)

	chips := []chipItem{
		{Label: "/ Search", Kind: zoneAction, ID: "search"},
		{Label: "n New", Kind: zoneAction, ID: "new_mem"},
		{Label: "d Withdraw", Kind: zoneAction, ID: "withdraw_mem", Tone: "danger"},
	}
	if m.memQuery != "" {
		chips = append(chips, chipItem{Label: "✕ Clear", Kind: zoneAction, ID: "clear_search", Active: true})
	}
	toolbar := renderChipRow(chips, 2, bodyTop+1, leftTextW, hover, zones)

	listViewRows := max(1, leftContentH-2)
	start, end, leftMaxOff := computeListWindow(len(m.memories), m.cursor, listViewRows, m.leftOff)

	leftLines := make([]string, 0, leftContentH)
	leftLines = append(leftLines, toolbar, stDim.Render(strings.Repeat("─", leftTextW)))

	if len(m.memories) == 0 {
		leftLines = append(leftLines, stMuted.Render("No memories matched. Press 'n' to add or '/' to search."))
	} else {
		for i := start; i < end; i++ {
			mem := m.memories[i]
			rowY := bodyTop + 1 + len(leftLines)
			tag := fmt.Sprintf("[%s]", clip(mem.UnitType, 10))
			titleMax := max(6, leftTextW-ansi.StringWidth(tag)-4)
			title := clip(mem.Title, titleMax)
			rowHovered := hover.in(1, rowY, leftW-1, rowY+1)
			switch {
			case i == m.cursor:
				leftLines = append(leftLines, fitSelectedRow("▸ ", tag+" "+title, leftTextW))
			case rowHovered:
				leftLines = append(leftLines, fitHoverRow("· ", tag+" "+title, leftTextW))
			default:
				leftLines = append(leftLines, "  "+lipgloss.NewStyle().Foreground(colLayerD).Render(tag)+" "+stInk.Render(title))
			}
			*zones = append(*zones, hitZone{
				X1: 1, Y1: rowY, X2: leftW - 1, Y2: rowY + 1,
				Kind: zoneListItem, Index: i,
			})
		}
	}

	leftTitle := fmt.Sprintf("Memories · Layer D (%d)", len(m.memories))
	if m.memQuery != "" {
		leftTitle += " [q:" + clip(m.memQuery, 14) + "]"
	}
	leftBox := renderPaneBox(paneSpec{
		OuterW:         leftW,
		OuterH:         bodyH,
		Title:          leftTitle,
		FooterInfo:     scrollFooterText(start, listViewRows, len(m.memories)),
		Focused:        !m.focusRight,
		Hovered:        hover.in(0, bodyTop, leftW, bodyTop+bodyH),
		Lines:          leftLines,
		ScrollOff:      start,
		TotalLines:     len(m.memories),
		ViewRows:       listViewRows,
		ScrollStartRow: 2,
	})

	// Right Pane: Memory Detail (Markdown Rendered + Scrollable + Withdraw Confirmation)
	rightTextW := max(10, rightW-4)
	rightContentH := max(2, bodyH-2)
	rightBaseX := leftW + 1 + 2

	var detailLines []string
	var confirmRow string
	if m.confirmWithdrawDoc != "" {
		confirmRow = renderChipRow([]chipItem{
			{Label: "y Confirm Withdraw " + clip(m.confirmWithdrawDoc, 16), Kind: zoneAction, ID: "confirm_withdraw", Tone: "danger"},
			{Label: "n Cancel", Kind: zoneAction, ID: "cancel_withdraw"},
		}, rightBaseX, bodyTop+1, rightTextW, hover, zones)
	}

	detailTitle := "Memory Inspector"
	if len(m.memories) > 0 && m.cursor >= 0 && m.cursor < len(m.memories) {
		sel := m.memories[m.cursor]
		detailTitle = sel.Doc
		for _, wl := range wrapText(sel.Title, rightTextW) {
			detailLines = append(detailLines, stTitle.Render(wl))
		}
		meta := fmt.Sprintf("%s · rev %d · %s", sel.Doc, sel.Revision, sel.Origin)
		if sel.Workspace != "" {
			meta += " · " + store.ShortenHomePath(sel.Workspace)
		}
		for _, wl := range wrapText(meta, rightTextW) {
			detailLines = append(detailLines, stDim.Render(wl))
		}
		if sel.Visible || sel.WithheldWhy == "" {
			detailLines = append(detailLines, stOk.Render("● Visible_T = true"))
		} else {
			detailLines = append(detailLines, stWarn.Render("▲ WITHHELD: "+sel.WithheldWhy))
		}
		if len(sel.Labels) > 0 {
			for _, wl := range wrapText("Labels: "+strings.Join(sel.Labels, ", "), rightTextW) {
				detailLines = append(detailLines, stMuted.Render(wl))
			}
		}
		detailLines = append(detailLines, stDim.Render(strings.Repeat("─", rightTextW)))
		detailLines = append(detailLines, renderMarkdown(sel.Body, rightTextW)...)
		detailLines = append(detailLines, "")
		projLine := fmt.Sprintf("M0 Projections (%d): %s", len(sel.Projections), strings.Join(sel.Projections, ", "))
		for _, wl := range wrapText(projLine, rightTextW) {
			detailLines = append(detailLines, stDim.Render(wl))
		}
	} else {
		detailLines = append(detailLines, stMuted.Render("Select a memory on the left to inspect its full body and provenance."))
	}

	headerExtra := 0
	if confirmRow != "" {
		headerExtra = 2
	}
	detailViewRows := max(1, rightContentH-headerExtra)
	rightMaxOff := max(0, len(detailLines)-detailViewRows)
	rightOff := min(max(0, m.rightOff), rightMaxOff)
	detailEnd := min(len(detailLines), rightOff+detailViewRows)

	rightLines := make([]string, 0, rightContentH)
	if confirmRow != "" {
		rightLines = append(rightLines, confirmRow, stDim.Render(strings.Repeat("─", rightTextW)))
	}
	rightLines = append(rightLines, detailLines[rightOff:detailEnd]...)

	rightBox := renderPaneBox(paneSpec{
		OuterW:         rightW,
		OuterH:         bodyH,
		Title:          detailTitle,
		FooterInfo:     scrollFooterText(rightOff, detailViewRows, len(detailLines)),
		Focused:        m.focusRight,
		Hovered:        hover.in(leftW+1, bodyTop, W, bodyTop+bodyH),
		Lines:          rightLines,
		ScrollOff:      rightOff,
		TotalLines:     len(detailLines),
		ViewRows:       detailViewRows,
		ScrollStartRow: headerExtra,
	})

	return joinPaneColumns(leftBox, rightBox), leftMaxOff, rightMaxOff, listViewRows, detailViewRows
}

// ── Tab 4: Threads (Filterable Sessions + Markdown Transcript) ───────────────
func (m Model) renderThreads(W, bodyTop, bodyH int, hover hoverState, zones *[]hitZone) ([]string, int, int, int, int) {
	leftW, rightW := splitWidths(W, 38, 28, 34)
	*zones = append(*zones,
		hitZone{X1: 0, Y1: bodyTop, X2: leftW, Y2: bodyTop + bodyH, Kind: zonePaneLeft},
		hitZone{X1: leftW + 1, Y1: bodyTop, X2: W, Y2: bodyTop + bodyH, Kind: zonePaneRight},
	)

	leftTextW := max(10, leftW-4)
	leftContentH := max(2, bodyH-2)

	srcChips := []chipItem{
		{Label: "all", Kind: zoneFilterChip, ID: "", Active: m.srcFilter == ""},
		{Label: "pi", Kind: zoneFilterChip, ID: "pi", Active: m.srcFilter == "pi"},
		{Label: "codex", Kind: zoneFilterChip, ID: "codex", Active: m.srcFilter == "codex"},
		{Label: "claude", Kind: zoneFilterChip, ID: "claude", Active: m.srcFilter == "claude"},
		{Label: "agy", Kind: zoneFilterChip, ID: "agy", Active: m.srcFilter == "agy"},
	}
	filterRow := renderChipRow(srcChips, 2, bodyTop+1, leftTextW, hover, zones)

	listViewRows := max(1, leftContentH-2)
	start, end, leftMaxOff := computeListWindow(len(m.threads), m.cursor, listViewRows, m.leftOff)

	leftLines := make([]string, 0, leftContentH)
	leftLines = append(leftLines, filterRow, stDim.Render(strings.Repeat("─", leftTextW)))

	if len(m.threads) == 0 {
		leftLines = append(leftLines, stMuted.Render("No threads yet. Press 's' to sync."))
	} else {
		for i := start; i < end; i++ {
			t := m.threads[i]
			rowY := bodyTop + 1 + len(leftLines)
			badge := "[" + t.SourceKind + "]"
			turns := fmt.Sprintf("(%d)", t.TurnCount)
			titleMax := max(6, leftTextW-ansi.StringWidth(badge)-ansi.StringWidth(turns)-5)
			title := clip(t.Title, titleMax)
			pad := max(0, titleMax-ansi.StringWidth(title))
			plainRow := badge + " " + title + strings.Repeat(" ", pad) + " " + turns
			rowHovered := hover.in(1, rowY, leftW-1, rowY+1)
			switch {
			case i == m.cursor:
				leftLines = append(leftLines, fitSelectedRow("▸ ", plainRow, leftTextW))
			case rowHovered:
				leftLines = append(leftLines, fitHoverRow("· ", plainRow, leftTextW))
			default:
				srcStyled := lipgloss.NewStyle().Foreground(colLayerE).Render(badge)
				leftLines = append(leftLines, "  "+srcStyled+" "+stInk.Render(title)+strings.Repeat(" ", pad)+" "+stDim.Render(turns))
			}
			*zones = append(*zones, hitZone{
				X1: 1, Y1: rowY, X2: leftW - 1, Y2: rowY + 1,
				Kind: zoneListItem, Index: i,
			})
		}
	}

	filterLbl := m.srcFilter
	if filterLbl == "" {
		filterLbl = "all"
	}
	leftBox := renderPaneBox(paneSpec{
		OuterW:         leftW,
		OuterH:         bodyH,
		Title:          fmt.Sprintf("Threads (%d) [%s]", len(m.threads), filterLbl),
		FooterInfo:     scrollFooterText(start, listViewRows, len(m.threads)),
		Focused:        !m.focusRight,
		Hovered:        hover.in(0, bodyTop, leftW, bodyTop+bodyH),
		Lines:          leftLines,
		ScrollOff:      start,
		TotalLines:     len(m.threads),
		ViewRows:       listViewRows,
		ScrollStartRow: 2,
	})

	// Right Pane: Conversation Transcript (Markdown rendered for User & Assistant turns!)
	rightTextW := max(10, rightW-4)
	rightContentH := max(2, bodyH-2)
	rightBaseX := leftW + 1 + 2

	toolsLbl := "t Tools:ON"
	if !m.showTools {
		toolsLbl = "t Tools:OFF"
	}
	expLbl := "e Expand:OFF"
	if m.expandTools {
		expLbl = "e Expand:ON"
	}
	toolRow := renderChipRow([]chipItem{
		{Label: toolsLbl, Kind: zoneAction, ID: "toggle_tools", Active: m.showTools},
		{Label: expLbl, Kind: zoneAction, ID: "expand_tools", Active: m.expandTools},
		{Label: "D Distill", Kind: zoneAction, ID: "distill"},
	}, rightBaseX, bodyTop+1, rightTextW, hover, zones)

	var transcript []string
	rightTitle := "Conversation Transcript"
	if len(m.threads) > 0 && m.cursor >= 0 && m.cursor < len(m.threads) {
		t := m.threads[m.cursor]
		rightTitle = clip(t.Title, max(12, rightW-12))
		meta := fmt.Sprintf("%s · %s · %d turns", t.SourceKind, store.ShortenHomePath(t.Workspace), t.TurnCount)
		transcript = append(transcript, stDim.Render(clip(meta, rightTextW)), "")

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
							maxSum := max(8, rightTextW-ansi.StringWidth("  ⚙ skill  "+anchor)-2)
							transcript = append(transcript, toolHdr.Render("  ⚙ skill")+" "+stMuted.Render(clip(summary, maxSum))+" "+stDim.Render(anchor))
						} else {
							transcript = append(transcript, toolHdr.Render("  ⚙ skill · "+clip(summary, max(8, rightTextW-16)))+" "+stDim.Render(anchor))
							for _, wl := range wrapText(sk.Content, max(8, rightTextW-4)) {
								transcript = append(transcript, "    "+stMuted.Render(wl))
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
				transcript = append(transcript, userHdr.Render("● YOU")+"  "+stDim.Render(anchor))
				for _, wl := range renderMarkdown(st.Body, max(8, rightTextW-2)) {
					transcript = append(transcript, "  "+wl)
				}
				transcript = append(transcript, "")
			case "tool_call", "tool_return":
				lbl := st.Role
				if st.ToolName != "" {
					lbl = st.ToolName
				}
				if !m.expandTools {
					maxBody := max(8, rightTextW-ansi.StringWidth("  ⚙ "+lbl+"  "+anchor)-2)
					transcript = append(transcript, toolHdr.Render("  ⚙ "+lbl)+" "+stMuted.Render(clip(st.Body, maxBody))+" "+stDim.Render(anchor))
				} else {
					transcript = append(transcript, toolHdr.Render("  ⚙ "+lbl)+"  "+stDim.Render(anchor))
					for _, wl := range wrapText(st.Body, max(8, rightTextW-4)) {
						transcript = append(transcript, "    "+stMuted.Render(wl))
					}
				}
			default:
				transcript = append(transcript, asstHdr.Render("◆ ASSISTANT")+"  "+stDim.Render(anchor))
				for _, wl := range renderMarkdown(st.Body, max(8, rightTextW-2)) {
					transcript = append(transcript, "  "+wl)
				}
				transcript = append(transcript, "")
			}
		}
		if len(m.threadSteps) == 0 {
			transcript = append(transcript, stMuted.Render("No turns loaded."))
		}
	} else {
		transcript = append(transcript, stMuted.Render("Select a session on the left, or press 's' to sync pi/codex/claude/agy."))
	}

	viewRows := max(1, rightContentH-2)
	rightMaxOff := max(0, len(transcript)-viewRows)
	off := min(max(0, m.rightOff), rightMaxOff)
	endRow := min(len(transcript), off+viewRows)

	rightLines := make([]string, 0, rightContentH)
	rightLines = append(rightLines, toolRow, stDim.Render(strings.Repeat("─", rightTextW)))
	rightLines = append(rightLines, transcript[off:endRow]...)

	rightBox := renderPaneBox(paneSpec{
		OuterW:         rightW,
		OuterH:         bodyH,
		Title:          rightTitle,
		FooterInfo:     scrollFooterText(off, viewRows, len(transcript)),
		Focused:        m.focusRight,
		Hovered:        hover.in(leftW+1, bodyTop, W, bodyTop+bodyH),
		Lines:          rightLines,
		ScrollOff:      off,
		TotalLines:     len(transcript),
		ViewRows:       viewRows,
		ScrollStartRow: 2,
	})

	return joinPaneColumns(leftBox, rightBox), leftMaxOff, rightMaxOff, listViewRows, viewRows
}

// ── Tab 5: Guard (Interactive Write Guard Evaluator + Verdict) ───────────────
func (m Model) renderGuard(W, bodyTop, bodyH int, hover hoverState, zones *[]hitZone) ([]string, int, int, int, int) {
	leftW, rightW := splitWidths(W, 50, 32, 28)
	*zones = append(*zones,
		hitZone{X1: 0, Y1: bodyTop, X2: leftW, Y2: bodyTop + bodyH, Kind: zonePaneLeft},
		hitZone{X1: leftW + 1, Y1: bodyTop, X2: W, Y2: bodyTop + bodyH, Kind: zonePaneRight},
	)

	leftTextW := max(10, leftW-4)
	leftContentH := max(2, bodyH-2)

	// Presets row
	presetChips := make([]chipItem, 0, len(guardPresets))
	for i, pr := range guardPresets {
		presetChips = append(presetChips, chipItem{
			Label:  pr.Label,
			Kind:   zoneGuardPreset,
			Index:  i,
			Active: m.guardTool == pr.Tool && m.guardArg == pr.Arg,
		})
	}
	presetRow := renderChipRow(presetChips, 2, bodyTop+1, leftTextW, hover, zones)

	leftLines := make([]string, 0, leftContentH)
	leftLines = append(leftLines, presetRow, stDim.Render(strings.Repeat("─", leftTextW)))
	for _, wl := range wrapText("Evaluate live Layer-D state against a mutating tool call:", leftTextW) {
		leftLines = append(leftLines, stMuted.Render(wl))
	}
	leftLines = append(leftLines, "")

	// Tool field
	toolRowY := bodyTop + 1 + len(leftLines)
	toolHovered := hover.in(1, toolRowY, leftW-1, toolRowY+1)
	if m.guardEditing && m.guardField == 0 {
		inp := m.guardToolInput
		inp.Width = max(10, leftTextW-12)
		leftLines = append(leftLines, stKeyHint.Render("▸ Tool: ")+inp.View())
	} else if toolHovered {
		plain := "▸ Tool: " + clip(m.guardTool, max(8, leftTextW-9))
		pad := strings.Repeat(" ", max(0, leftTextW-ansi.StringWidth(plain)))
		leftLines = append(leftLines, stFieldHover.Render(plain+pad))
	} else {
		fieldStyle := stInk
		prefix := "  Tool: "
		if m.guardField == 0 && !m.focusRight {
			prefix = "▸ Tool: "
			fieldStyle = stTitle
		}
		leftLines = append(leftLines, stMuted.Render(prefix)+fieldStyle.Render(clip(m.guardTool, max(8, leftTextW-9))))
	}
	*zones = append(*zones, hitZone{
		X1: 1, Y1: toolRowY, X2: leftW - 1, Y2: toolRowY + 1,
		Kind: zoneAction, ID: "guard_edit_tool",
	})

	// Args field
	argsRowY := bodyTop + 1 + len(leftLines)
	argsHovered := hover.in(1, argsRowY, leftW-1, argsRowY+1)
	if m.guardEditing && m.guardField == 1 {
		inp := m.guardArgInput
		inp.Width = max(10, leftTextW-12)
		leftLines = append(leftLines, stKeyHint.Render("▸ Args: ")+inp.View())
	} else if argsHovered {
		plain := "▸ Args: " + clip(m.guardArg, max(8, leftTextW-9))
		pad := strings.Repeat(" ", max(0, leftTextW-ansi.StringWidth(plain)))
		leftLines = append(leftLines, stFieldHover.Render(plain+pad))
	} else {
		fieldStyle := stInk
		prefix := "  Args: "
		if m.guardField == 1 && !m.focusRight {
			prefix = "▸ Args: "
			fieldStyle = stTitle
		}
		leftLines = append(leftLines, stMuted.Render(prefix)+fieldStyle.Render(clip(m.guardArg, max(8, leftTextW-9))))
	}
	*zones = append(*zones, hitZone{
		X1: 1, Y1: argsRowY, X2: leftW - 1, Y2: argsRowY + 1,
		Kind: zoneAction, ID: "guard_edit_args",
	})

	leftLines = append(leftLines, "")
	btnY := bodyTop + 1 + len(leftLines)
	editLbl := "i Edit Fields"
	if m.guardEditing {
		editLbl = "Esc Done Editing"
	}
	btnRow := renderChipRow([]chipItem{
		{Label: "Enter Run Check", Kind: zoneAction, ID: "guard_run", Active: true},
		{Label: editLbl, Kind: zoneAction, ID: "guard_toggle_edit"},
	}, 2, btnY, leftTextW, hover, zones)
	leftLines = append(leftLines, btnRow)
	leftLines = append(leftLines, "")
	for _, wl := range wrapText("Tip: click Tool/Args or press 'i' to edit; use comma-separated key=value pairs (e.g. cluster=db1,env=prod). Press Enter to evaluate.", leftTextW) {
		leftLines = append(leftLines, stDim.Render(wl))
	}

	leftBox := renderPaneBox(paneSpec{
		OuterW:  leftW,
		OuterH:  bodyH,
		Title:   "SMASH Write Guard (pledge-guard)",
		Focused: !m.focusRight,
		Hovered: hover.in(0, bodyTop, leftW, bodyTop+bodyH),
		Lines:   leftLines,
	})

	// Right Pane: Guard Verdict
	rightTextW := max(10, rightW-4)
	rightContentH := max(2, bodyH-2)
	var verdictLines []string
	if m.guardRes == nil {
		verdictLines = append(verdictLines, stMuted.Render("No check run yet."), "")
		for _, wl := range wrapText("Press Enter or click [Enter Run Check] to test write admission.", rightTextW) {
			verdictLines = append(verdictLines, stDim.Render(wl))
		}
	} else {
		if m.guardRes.Allowed {
			verdictLines = append(verdictLines, stOk.Render("● Verdict: ALLOWED"))
		} else {
			verdictLines = append(verdictLines, stDanger.Render("✕ Verdict: BLOCKED"))
		}
		verdictLines = append(verdictLines, "")
		verdictLines = append(verdictLines,
			stInk.Render(fmt.Sprintf("Tool: %s", m.guardTool)),
			stMuted.Render(fmt.Sprintf("Args: %s", m.guardArg)),
			stDim.Render(strings.Repeat("─", rightTextW)),
			stInk.Render(fmt.Sprintf("Records checked: %d", m.guardRes.Checked)),
			stWarn.Render(fmt.Sprintf("Withheld W*:     %d", len(m.guardRes.Withheld))),
			stDanger.Render(fmt.Sprintf("Blocks:          %d", len(m.guardRes.Blocks))),
		)
		if len(m.guardRes.Blocks) > 0 {
			verdictLines = append(verdictLines, "", stDanger.Render("Blocking Triggers:"))
			for _, blk := range m.guardRes.Blocks {
				line := fmt.Sprintf("  - Call #%d triggers: %s", blk.Call, strings.Join(blk.Triggers, ", "))
				for _, wl := range wrapText(line, rightTextW) {
					verdictLines = append(verdictLines, stDanger.Render(wl))
				}
			}
		}
		if len(m.guardRes.Withheld) > 0 {
			verdictLines = append(verdictLines, "", stWarn.Render("Withheld Records:"))
			for _, wh := range m.guardRes.Withheld {
				for _, wl := range wrapText("  - "+wh, rightTextW) {
					verdictLines = append(verdictLines, stWarn.Render(wl))
				}
			}
		}
	}

	vMaxOff := max(0, len(verdictLines)-rightContentH)
	vOff := min(max(0, m.rightOff), vMaxOff)
	vEnd := min(len(verdictLines), vOff+rightContentH)

	rightBox := renderPaneBox(paneSpec{
		OuterW:     rightW,
		OuterH:     bodyH,
		Title:      "Guard Verdict",
		FooterInfo: scrollFooterText(vOff, rightContentH, len(verdictLines)),
		Focused:    m.focusRight,
		Hovered:    hover.in(leftW+1, bodyTop, W, bodyTop+bodyH),
		Lines:      verdictLines[vOff:vEnd],
		ScrollOff:  vOff,
		TotalLines: len(verdictLines),
		ViewRows:   rightContentH,
	})

	return joinPaneColumns(leftBox, rightBox), 0, vMaxOff, leftContentH, rightContentH
}

// ── Tab 6: API (OpenAPI 3.1 Routes + Route Inspector & Live Audit) ───────────
func (m Model) renderAPI(W, bodyTop, bodyH int, hover hoverState, zones *[]hitZone) ([]string, int, int, int, int) {
	leftW, rightW := splitWidths(W, 48, 30, 30)
	*zones = append(*zones,
		hitZone{X1: 0, Y1: bodyTop, X2: leftW, Y2: bodyTop + bodyH, Kind: zonePaneLeft},
		hitZone{X1: leftW + 1, Y1: bodyTop, X2: W, Y2: bodyTop + bodyH, Kind: zonePaneRight},
	)

	leftTextW := max(10, leftW-4)
	leftContentH := max(2, bodyH-2)
	listViewRows := max(1, leftContentH-2)
	start, end, leftMaxOff := computeListWindow(len(m.endpoints), m.cursor, listViewRows, m.leftOff)

	leftLines := make([]string, 0, leftContentH)
	leftLines = append(leftLines, stDim.Render(clip("Docs: "+m.apiURL+"/docs · MCP: "+m.apiURL+"/mcp", leftTextW)))
	leftLines = append(leftLines, stDim.Render(strings.Repeat("─", leftTextW)))

	for i := start; i < end; i++ {
		ep := m.endpoints[i]
		rowY := bodyTop + 1 + len(leftLines)
		pathMax := max(8, leftTextW-10)
		plainRow := fmt.Sprintf("%-6s %s", strings.ToUpper(ep.Method), clip(ep.Path, pathMax))
		rowHovered := hover.in(1, rowY, leftW-1, rowY+1)
		switch {
		case i == m.cursor:
			leftLines = append(leftLines, fitSelectedRow("▸ ", plainRow, leftTextW))
		case rowHovered:
			leftLines = append(leftLines, fitHoverRow("· ", plainRow, leftTextW))
		default:
			leftLines = append(leftLines, "  "+methodTag(ep.Method)+" "+stInk.Render(clip(ep.Path, pathMax)))
		}
		*zones = append(*zones, hitZone{
			X1: 1, Y1: rowY, X2: leftW - 1, Y2: rowY + 1,
			Kind: zoneListItem, Index: i,
		})
	}

	leftBox := renderPaneBox(paneSpec{
		OuterW:         leftW,
		OuterH:         bodyH,
		Title:          fmt.Sprintf("OpenAPI 3.1 Routes (%d)", len(m.endpoints)),
		FooterInfo:     scrollFooterText(start, listViewRows, len(m.endpoints)),
		Focused:        !m.focusRight,
		Hovered:        hover.in(0, bodyTop, leftW, bodyTop+bodyH),
		Lines:          leftLines,
		ScrollOff:      start,
		TotalLines:     len(m.endpoints),
		ViewRows:       listViewRows,
		ScrollStartRow: 2,
	})

	// Right Pane: Selected Endpoint Inspector + Scrollable Live Audit
	rightTextW := max(10, rightW-4)
	rightContentH := max(2, bodyH-2)

	var detailLines []string
	if len(m.endpoints) > 0 && m.cursor >= 0 && m.cursor < len(m.endpoints) {
		ep := m.endpoints[m.cursor]
		detailLines = append(detailLines,
			methodTag(ep.Method)+" "+stTitle.Render(clip(ep.Path, max(8, rightTextW-8))),
			stDim.Render("Tag: "+ep.Tag),
		)
		for _, wl := range wrapText(ep.Summary, rightTextW) {
			detailLines = append(detailLines, stInk.Render(wl))
		}
		detailLines = append(detailLines, stDim.Render(strings.Repeat("─", rightTextW)))
	}
	detailLines = append(detailLines, stTitle.Render(fmt.Sprintf("Live HTTP & MCP Audit (%d)", len(m.auditLogs))))
	if len(m.auditLogs) == 0 {
		detailLines = append(detailLines, stMuted.Render("  No requests recorded yet."))
	} else {
		for _, a := range m.auditLogs {
			prefix := fmt.Sprintf("[%s] %-4s ", clip(a.Transport, 4), clip(a.Method, 4))
			suffix := fmt.Sprintf(" %d %.0fms", a.StatusCode, a.DurationMs)
			pathW := max(8, rightTextW-ansi.StringWidth(prefix)-ansi.StringWidth(suffix))
			p := clip(a.Path, pathW)
			pad := max(0, pathW-ansi.StringWidth(p))
			stCode := stOk
			if a.StatusCode >= 400 {
				stCode = stDanger
			} else if a.StatusCode >= 300 {
				stCode = stWarn
			}
			detailLines = append(detailLines, stDim.Render(prefix)+stInk.Render(p)+strings.Repeat(" ", pad)+stCode.Render(suffix))
		}
	}

	rightMaxOff := max(0, len(detailLines)-rightContentH)
	rightOff := min(max(0, m.rightOff), rightMaxOff)
	endRow := min(len(detailLines), rightOff+rightContentH)

	rightBox := renderPaneBox(paneSpec{
		OuterW:     rightW,
		OuterH:     bodyH,
		Title:      "Route Inspector & Audit",
		FooterInfo: scrollFooterText(rightOff, rightContentH, len(detailLines)),
		Focused:    m.focusRight,
		Hovered:    hover.in(leftW+1, bodyTop, W, bodyTop+bodyH),
		Lines:      detailLines[rightOff:endRow],
		ScrollOff:  rightOff,
		TotalLines: len(detailLines),
		ViewRows:   rightContentH,
	})

	return joinPaneColumns(leftBox, rightBox), leftMaxOff, rightMaxOff, listViewRows, rightContentH
}

func (m Model) renderHelpModal(W, H int, hover hoverState, zones *[]hitZone) []string {
	mw := min(70, max(44, W-8))
	mh := min(20, max(12, H-4))
	innerW := max(12, mw-4)
	startX := max(0, (W-mw)/2)
	startY := max(0, (H-mh)/2)

	rows := []string{
		stTitle.Render("Navigation & Mouse"),
		"  Hover highlights tabs, rows, chips, edges, fields, and panes",
		"  Click tabs, rows, filter pills, action buttons, and graph edges",
		"  Mouse wheel over left or right pane scrolls that pane independently",
		"  1-6 / Tab     Switch tabs          h/l / ←→   Switch pane focus",
		"  j/k / ↑↓      Move / scroll        PgUp/PgDn  Page scroll",
		"  g / G         Top / bottom         ? / Esc    Toggle / close help",
		"",
		stTitle.Render("Actions by Tab"),
		"  Home:      a approve · x reject · R refresh WM · S sync · M Magpie",
		"  Graph:     f layer filter · b backtrace · c closure · d drift · x clear",
		"  Memories:  / search · n new memory · d withdraw · c clear filter",
		"  Threads:   f source filter · t toggle tools · e expand · D distill",
		"  Guard:     i edit tool/args · Tab switch field · Enter run check",
		"  Global:    s import sessions · r reload · q / Ctrl+C quit",
	}

	contentH := mh - 2
	trimmed := make([]string, 0, contentH)
	for i := 0; i < len(rows) && len(trimmed) < contentH-1; i++ {
		trimmed = append(trimmed, fitLine(rows[i], innerW))
	}
	closeY := startY + 1 + len(trimmed)
	closeRow := renderChipRow([]chipItem{
		{Label: "Esc Close Help", Kind: zoneAction, ID: "close_help", Active: true},
	}, startX+2, closeY, innerW, hover, zones)
	trimmed = append(trimmed, closeRow)

	return renderPaneBox(paneSpec{
		OuterW:  mw,
		OuterH:  mh,
		Title:   "Keyboard & Mouse Shortcuts",
		Focused: true,
		Lines:   trimmed,
	})
}
