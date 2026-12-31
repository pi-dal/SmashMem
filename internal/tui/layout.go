package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// Sunbeam-aligned warm graphite palette for SmashMem TUI (Operate mode).
var (
	colPrimary   = lipgloss.Color("#FFCC00") // Sunbeam primary yellow
	colOnPrimary = lipgloss.Color("#14110F") // Ink-900 on primary
	colInk       = lipgloss.Color("#F2F1EB") // Warm foreground ink
	colMuted     = lipgloss.Color("#BBBAB2") // Secondary copy
	colDim       = lipgloss.Color("#7D7C75") // Subtle metadata & rules
	colBorder    = lipgloss.Color("#3E3D39") // Unfocused pane border
	colHoverBdr  = lipgloss.Color("#8A8678") // Lifted unfocused pane border on hover
	colFocusBdr  = lipgloss.Color("#FFCC00") // Focused pane border
	colSelectBG  = lipgloss.Color("#35342E") // Lightly tinted selection row (no harsh inversion)
	colHoverBG   = lipgloss.Color("#292823") // Warm tactile hover row surface
	colChipBG    = lipgloss.Color("#262624") // Subtle control well
	colChipHovBG = lipgloss.Color("#47443A") // High-contrast tactile chip/tab hover well
	colLayerD    = lipgloss.Color("#93A8F8") // Layer D (Diary)
	colLayerE    = lipgloss.Color("#5BC0CE") // Layer E (Execution)
	colLayerM0   = lipgloss.Color("#A8A29E") // Layer M0 (Immutable Source)
	colLayerOV   = lipgloss.Color("#C4B5FD") // Overlay
	colOk        = lipgloss.Color("#34D399") // Allowed / visible / success
	colWarn      = lipgloss.Color("#FBBF24") // Withheld / warning
	colDanger    = lipgloss.Color("#F87171") // Blocked / error

	stBrand           = lipgloss.NewStyle().Foreground(colPrimary).Bold(true)
	stTabActive       = lipgloss.NewStyle().Background(colPrimary).Foreground(colOnPrimary).Bold(true)
	stTabHover        = lipgloss.NewStyle().Background(colChipHovBG).Foreground(colPrimary).Bold(true).Underline(true)
	stTabInactive     = lipgloss.NewStyle().Foreground(colMuted)
	stTitle           = lipgloss.NewStyle().Foreground(colInk).Bold(true)
	stTitleFocus      = lipgloss.NewStyle().Foreground(colPrimary).Bold(true)
	stInk             = lipgloss.NewStyle().Foreground(colInk)
	stMuted           = lipgloss.NewStyle().Foreground(colMuted)
	stDim             = lipgloss.NewStyle().Foreground(colDim)
	stBorder          = lipgloss.NewStyle().Foreground(colBorder)
	stHoverBorder     = lipgloss.NewStyle().Foreground(colHoverBdr)
	stFocusBorder     = lipgloss.NewStyle().Foreground(colFocusBdr)
	stSelectedRow     = lipgloss.NewStyle().Background(colSelectBG).Foreground(lipgloss.Color("#FFFFFF")).Bold(true)
	stCursorMark      = lipgloss.NewStyle().Background(colSelectBG).Foreground(colPrimary).Bold(true)
	stHoverRow        = lipgloss.NewStyle().Background(colHoverBG).Foreground(colInk)
	stHoverMark       = lipgloss.NewStyle().Background(colHoverBG).Foreground(colPrimary).Bold(true)
	stChip            = lipgloss.NewStyle().Background(colChipBG).Foreground(colMuted)
	stChipHover       = lipgloss.NewStyle().Background(colChipHovBG).Foreground(colPrimary).Bold(true).Underline(true)
	stChipActive      = lipgloss.NewStyle().Background(colPrimary).Foreground(colOnPrimary).Bold(true)
	stChipActiveHover = lipgloss.NewStyle().Background(lipgloss.Color("#FFE04D")).Foreground(colOnPrimary).Bold(true).Underline(true)
	stChipDanger      = lipgloss.NewStyle().Background(colChipBG).Foreground(colDanger).Bold(true)
	stChipDangerHover = lipgloss.NewStyle().Background(lipgloss.Color("#4E2427")).Foreground(colDanger).Bold(true).Underline(true)
	stChipOk          = lipgloss.NewStyle().Background(colChipBG).Foreground(colOk).Bold(true)
	stChipOkHover     = lipgloss.NewStyle().Background(lipgloss.Color("#1E463A")).Foreground(colOk).Bold(true).Underline(true)
	stEdgeHover       = lipgloss.NewStyle().Background(colHoverBG).Foreground(colPrimary).Bold(true).Underline(true)
	stFieldHover      = lipgloss.NewStyle().Background(colHoverBG).Foreground(colPrimary).Bold(true)
	stOk              = lipgloss.NewStyle().Foreground(colOk).Bold(true)
	stWarn            = lipgloss.NewStyle().Foreground(colWarn).Bold(true)
	stDanger          = lipgloss.NewStyle().Foreground(colDanger).Bold(true)
	stKeyHint         = lipgloss.NewStyle().Foreground(colPrimary).Bold(true)
)

// hoverState holds the live pointer position for single-pass visual hover feedback.
type hoverState struct {
	Active bool
	X, Y   int
}

func (h hoverState) in(x1, y1, x2, y2 int) bool {
	return h.Active && h.X >= x1 && h.X < x2 && h.Y >= y1 && h.Y < y2
}

type zoneKind int

const (
	zoneTab zoneKind = iota
	zonePaneLeft
	zonePaneRight
	zoneListItem
	zoneAction
	zoneFilterChip
	zoneGraphEdge
	zoneGuardPreset
	zoneOverlayBackdrop
)

// hitZone tracks an exact rendered rectangular screen region in terminal cells [X1, X2) x [Y1, Y2).
type hitZone struct {
	X1, Y1 int
	X2, Y2 int
	Kind   zoneKind
	ID     string
	Index  int
}

func (z hitZone) contains(x, y int) bool {
	return x >= z.X1 && x < z.X2 && y >= z.Y1 && y < z.Y2
}

type renderedFrame struct {
	view          string
	zones         []hitZone
	leftMaxOff    int
	rightMaxOff   int
	leftViewRows  int
	rightViewRows int
}

// cellWidth returns the terminal cell width of an ANSI-styled string, accounting for CJK/emoji graphemes.
func cellWidth(s string) int {
	return ansi.StringWidth(s)
}

// sanitizeSingleLine strips line breaks/tabs into clean single-line text.
func sanitizeSingleLine(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\t", " ")
	return strings.TrimSpace(s)
}

// clip truncates a string cleanly to at most maxCells terminal columns (CJK & ANSI safe).
func clip(s string, maxCells int) string {
	s = sanitizeSingleLine(s)
	if maxCells <= 0 {
		return ""
	}
	if ansi.StringWidth(s) <= maxCells {
		return s
	}
	if maxCells == 1 {
		return "…"
	}
	return ansi.Truncate(s, maxCells, "…")
}

// fitLine ensures an ANSI-styled line is strictly <= width cells and padded on the right to exact width cells.
func fitLine(s string, width int) string {
	if width <= 0 {
		return ""
	}
	s = strings.ReplaceAll(s, "\n", " ")
	w := ansi.StringWidth(s)
	if w > width {
		s = ansi.Truncate(s, width, "…")
		w = ansi.StringWidth(s)
		if w > width {
			s = ansi.Truncate(s, width, "")
			w = ansi.StringWidth(s)
		}
	}
	if w < width {
		s += strings.Repeat(" ", width-w)
	}
	return s
}

// fitSelectedRow renders a full-width highlighted row with exact cell width and warm tinted background.
func fitSelectedRow(prefix, content string, width int) string {
	if width <= 0 {
		return ""
	}
	pw := ansi.StringWidth(prefix)
	rem := max(0, width-pw)
	plain := ansi.Strip(content)
	plain = clip(plain, rem)
	pad := max(0, rem-ansi.StringWidth(plain))
	return stCursorMark.Render(prefix) + stSelectedRow.Render(plain+strings.Repeat(" ", pad))
}

// fitHoverRow renders a full-width softly elevated row when hovered by the pointer.
func fitHoverRow(prefix, content string, width int) string {
	if width <= 0 {
		return ""
	}
	pw := ansi.StringWidth(prefix)
	rem := max(0, width-pw)
	plain := ansi.Strip(content)
	plain = clip(plain, rem)
	pad := max(0, rem-ansi.StringWidth(plain))
	return stHoverMark.Render(prefix) + stHoverRow.Render(plain+strings.Repeat(" ", pad))
}

// wrapText wraps text into terminal-cell-accurate lines (CJK & emoji safe, never exceeding width).
func wrapText(s string, width int) []string {
	if width < 8 {
		width = 8
	}
	raw := strings.ReplaceAll(s, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\t", "  ")
	raw = strings.TrimRight(raw, "\n")
	if strings.TrimSpace(raw) == "" {
		return []string{""}
	}
	var out []string
	for _, para := range strings.Split(raw, "\n") {
		para = strings.TrimRight(para, " ")
		if para == "" {
			out = append(out, "")
			continue
		}
		wrapped := ansi.Wrap(para, width, " /-_.,;:!?，。；：！？")
		for _, wl := range strings.Split(wrapped, "\n") {
			if ansi.StringWidth(wl) > width {
				wl = ansi.Truncate(wl, width, "")
			}
			out = append(out, wl)
		}
	}
	if len(out) == 0 {
		return []string{""}
	}
	return out
}

// computeListWindow calculates a smooth scroll window keeping cursor visible inside viewRows.
func computeListWindow(total, cursor, viewRows, currentOff int) (start, end, maxOff int) {
	if viewRows < 1 {
		viewRows = 1
	}
	if total <= viewRows {
		return 0, total, 0
	}
	maxOff = total - viewRows
	start = currentOff
	if start < 0 {
		start = 0
	}
	if start > maxOff {
		start = maxOff
	}
	if cursor < start {
		start = cursor
	} else if cursor >= start+viewRows {
		start = cursor - viewRows + 1
	}
	if start < 0 {
		start = 0
	}
	if start > maxOff {
		start = maxOff
	}
	end = min(total, start+viewRows)
	return start, end, maxOff
}

// paneSpec configures an exact-dimension rounded terminal pane box.
type paneSpec struct {
	OuterW         int
	OuterH         int
	Title          string
	RightBadge     string
	FooterInfo     string
	Focused        bool
	Hovered        bool
	Lines          []string // Content lines (rendered at exact inner content width)
	ScrollOff      int
	TotalLines     int
	ViewRows       int
	ScrollStartRow int // Content row index where scrollable area begins (pinned headers above have no scrollbar)
}

// renderPaneBox builds an exact OuterW x OuterH rounded box with embedded title,
// optional right scrollbar when content overflows, and exact cell widths on every line.
// Guaranteed: len(lines) == OuterH and ansi.StringWidth(line) == OuterW for every line.
func renderPaneBox(p paneSpec) []string {
	w := max(6, p.OuterW)
	h := max(3, p.OuterH)
	innerW := w - 2 // inside │ ... │
	bdr := stBorder
	ttlSt := stTitle
	if p.Focused {
		bdr = stFocusBorder
		ttlSt = stTitleFocus
	} else if p.Hovered {
		bdr = stHoverBorder
	}

	// Top border: ╭─ Title ───── badge ─╮
	top := buildBorderLine("╭", "╮", innerW, p.Title, p.RightBadge, bdr, ttlSt)

	// Bottom border: ╰───────── footerInfo ─╯
	bot := buildBorderLine("╰", "╯", innerW, "", p.FooterInfo, bdr, stDim)

	// Scrollbar calculation if TotalLines > ViewRows
	contentH := h - 2
	scrollStart := clampInt(p.ScrollStartRow, 0, contentH)
	trackH := max(0, contentH-scrollStart)
	showBar := p.TotalLines > p.ViewRows && p.ViewRows > 0 && innerW >= 6 && trackH > 0
	thumbTop, thumbBot := -1, -1
	if showBar {
		thumbH := max(1, (trackH*p.ViewRows)/max(1, p.TotalLines))
		if thumbH > trackH {
			thumbH = trackH
		}
		maxOff := max(1, p.TotalLines-p.ViewRows)
		clampedOff := min(max(0, p.ScrollOff), maxOff)
		thumbTop = scrollStart + (clampedOff*(trackH-thumbH))/maxOff
		thumbBot = thumbTop + thumbH
	}

	// Content width: 1 space left padding + content + (1 space OR scrollbar) right padding
	textW := max(1, innerW-2)

	out := make([]string, 0, h)
	out = append(out, top)
	for row := 0; row < contentH; row++ {
		var line string
		if row < len(p.Lines) {
			line = p.Lines[row]
		}
		fitted := fitLine(line, textW)
		rightGutter := " "
		if showBar && row >= scrollStart {
			if row >= thumbTop && row < thumbBot {
				if p.Focused {
					rightGutter = stFocusBorder.Render("┃")
				} else {
					rightGutter = stMuted.Render("┃")
				}
			} else {
				rightGutter = stDim.Render("│")
			}
		}
		out = append(out, bdr.Render("│")+" "+fitted+rightGutter+bdr.Render("│"))
	}
	out = append(out, bot)
	return out
}

func buildBorderLine(leftCorner, rightCorner string, innerW int, leftLabel, rightLabel string, bdrStyle, labelStyle lipgloss.Style) string {
	if innerW <= 0 {
		return bdrStyle.Render(leftCorner + rightCorner)
	}
	var leftSeg, rightSeg string
	leftW, rightW := 0, 0

	if rightLabel != "" && innerW >= 8 {
		maxR := min(innerW/2, innerW-4)
		rl := clip(rightLabel, max(1, maxR-2))
		if rl != "" {
			rightSeg = " " + rl + " "
			rightW = ansi.StringWidth(rightSeg)
		}
	}
	if leftLabel != "" && innerW-rightW >= 6 {
		maxL := innerW - rightW - 3
		ll := clip(leftLabel, max(1, maxL-2))
		if ll != "" {
			leftSeg = " " + ll + " "
			leftW = ansi.StringWidth(leftSeg)
		}
	}

	fill := innerW - leftW - rightW
	if fill < 0 {
		leftSeg, rightSeg = "", ""
		leftW, rightW = 0, 0
		fill = innerW
	}

	var b strings.Builder
	b.WriteString(bdrStyle.Render(leftCorner))
	if leftW > 0 {
		if fill >= 1 {
			b.WriteString(bdrStyle.Render("─"))
			fill--
		}
		b.WriteString(labelStyle.Render(leftSeg))
	}
	if rightW > 0 {
		midFill := fill
		tailDash := 0
		if midFill >= 1 {
			tailDash = 1
			midFill--
		}
		if midFill > 0 {
			b.WriteString(bdrStyle.Render(strings.Repeat("─", midFill)))
		}
		b.WriteString(stDim.Render(rightSeg))
		if tailDash > 0 {
			b.WriteString(bdrStyle.Render("─"))
		}
	} else if fill > 0 {
		b.WriteString(bdrStyle.Render(strings.Repeat("─", fill)))
	}
	b.WriteString(bdrStyle.Render(rightCorner))
	return b.String()
}

// joinPaneColumns joins two same-height pane line slices with a 1-cell space separator.
func joinPaneColumns(left, right []string) []string {
	h := max(len(left), len(right))
	out := make([]string, h)
	leftW := 0
	if len(left) > 0 {
		leftW = ansi.StringWidth(left[0])
	}
	rightW := 0
	if len(right) > 0 {
		rightW = ansi.StringWidth(right[0])
	}
	blankL := strings.Repeat(" ", leftW)
	blankR := strings.Repeat(" ", rightW)
	for i := 0; i < h; i++ {
		l := blankL
		if i < len(left) {
			l = left[i]
		}
		r := blankR
		if i < len(right) {
			r = right[i]
		}
		out[i] = l + " " + r
	}
	return out
}

// chipItem describes a clickable horizontal pill/button rendered on a toolbar row.
type chipItem struct {
	Label  string
	Kind   zoneKind
	ID     string
	Index  int
	Active bool
	Tone   string // "", "ok", "danger"
	Style  lipgloss.Style
}

// renderChipRow lays out clickable chips inside [baseX, baseX+maxW) on screen line screenY,
// returning the rendered string (guaranteed <= maxW cells) and appending exact hitZones.
func renderChipRow(chips []chipItem, baseX, screenY, maxW int, hover hoverState, zones *[]hitZone) string {
	if maxW <= 0 || len(chips) == 0 {
		return ""
	}
	// Decide whether padded (" Label ") fits for all chips; if not, switch uniformly to compact ("Label")
	paddedTotal := 0
	for i, c := range chips {
		if i > 0 {
			paddedTotal++
		}
		paddedTotal += ansi.StringWidth(c.Label) + 2
	}
	padChip := paddedTotal <= maxW

	var b strings.Builder
	curX := baseX
	used := 0
	for i, c := range chips {
		lbl := c.Label
		if padChip {
			lbl = " " + c.Label + " "
		}
		w := ansi.StringWidth(lbl)
		sep := 0
		if i > 0 {
			sep = 1
		}
		if used+sep+w > maxW {
			lbl = c.Label
			w = ansi.StringWidth(lbl)
			if used+sep+w > maxW {
				break
			}
		}
		if sep > 0 {
			b.WriteByte(' ')
			curX++
			used++
		}
		hovered := hover.in(curX, screenY, curX+w, screenY+1)
		st := c.Style
		switch {
		case c.Active && hovered:
			st = stChipActiveHover
		case c.Active:
			st = stChipActive
		case c.Tone == "ok" && hovered:
			st = stChipOkHover
		case c.Tone == "ok":
			st = stChipOk
		case c.Tone == "danger" && hovered:
			st = stChipDangerHover
		case c.Tone == "danger":
			st = stChipDanger
		case hovered:
			st = stChipHover
		case st.Value() == "" && st.GetForeground() == (lipgloss.NoColor{}) && st.GetBackground() == (lipgloss.NoColor{}):
			st = stChip
		}
		b.WriteString(st.Render(lbl))
		if zones != nil {
			*zones = append(*zones, hitZone{
				X1: curX, Y1: screenY,
				X2: curX + w, Y2: screenY + 1,
				Kind:  c.Kind,
				ID:    c.ID,
				Index: c.Index,
			})
		}
		curX += w
		used += w
	}
	return b.String()
}

// overlayCenteredBox composites a centered modal box over an existing frame's lines without exceeding width/height.
func overlayCenteredBox(baseLines []string, modalLines []string, width, height int) []string {
	if len(modalLines) == 0 || len(baseLines) == 0 {
		return baseLines
	}
	mw := ansi.StringWidth(modalLines[0])
	mh := len(modalLines)
	startY := max(0, (height-mh)/2)
	startX := max(0, (width-mw)/2)

	out := make([]string, len(baseLines))
	copy(out, baseLines)
	for i, ml := range modalLines {
		y := startY + i
		if y < 0 || y >= len(out) {
			continue
		}
		bg := ansi.Strip(out[y])
		leftPart := ansi.Truncate(bg, startX, "")
		lw := ansi.StringWidth(leftPart)
		if lw < startX {
			leftPart += strings.Repeat(" ", startX-lw)
		}
		rightStart := startX + mw
		rightPart := ""
		if rightStart < width {
			rightPart = sliceCellsFrom(bg, rightStart)
			rightPart = fitLine(rightPart, width-rightStart)
		}
		out[y] = stDim.Render(leftPart) + ml + stDim.Render(rightPart)
	}
	return out
}

// sliceCellsFrom returns the suffix of plain text starting at visual cell column startCol.
func sliceCellsFrom(plain string, startCol int) string {
	if startCol <= 0 {
		return plain
	}
	col := 0
	for idx, r := range plain {
		if col >= startCol {
			return plain[idx:]
		}
		col += ansi.StringWidth(string(r))
	}
	return ""
}

func scrollFooterText(off, shown, total int) string {
	if total <= 0 {
		return "0/0"
	}
	if shown >= total {
		return fmt.Sprintf("%d", total)
	}
	end := min(total, off+shown)
	return fmt.Sprintf("%d–%d/%d", off+1, end, total)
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

func methodTag(method string) string {
	c := colMuted
	switch strings.ToUpper(method) {
	case "GET":
		c = colLayerE
	case "POST":
		c = colPrimary
	case "PUT", "PATCH":
		c = colLayerD
	case "DELETE":
		c = colDanger
	}
	return lipgloss.NewStyle().Foreground(c).Bold(true).Render(fmt.Sprintf("%-6s", strings.ToUpper(method)))
}

func shortPG(v string) string {
	if i := strings.IndexByte(v, ' '); i > 0 {
		return v[:i]
	}
	return v
}
