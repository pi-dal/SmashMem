package tui

import (
	"strings"
	"unicode"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

var (
	stMDH1         = lipgloss.NewStyle().Foreground(colPrimary).Bold(true)
	stMDH1Rule     = lipgloss.NewStyle().Foreground(lipgloss.Color("#6B5B1A"))
	stMDH2         = lipgloss.NewStyle().Foreground(colInk).Bold(true)
	stMDH3         = lipgloss.NewStyle().Foreground(colLayerD).Bold(true)
	stMDAccentBar  = lipgloss.NewStyle().Foreground(colPrimary).Bold(true)
	stMDBold       = lipgloss.NewStyle().Foreground(lipgloss.Color("#FFFFFF")).Bold(true)
	stMDItalic     = lipgloss.NewStyle().Foreground(lipgloss.Color("#E2E0D6")).Italic(true)
	stMDStrike     = lipgloss.NewStyle().Foreground(colDim).Strikethrough(true)
	stMDInlineCode = lipgloss.NewStyle().Foreground(colLayerE).Background(colChipBG)
	stMDLinkLabel  = lipgloss.NewStyle().Foreground(colLayerD).Underline(true)
	stMDLinkURL    = lipgloss.NewStyle().Foreground(colDim)
	stMDBullet     = lipgloss.NewStyle().Foreground(colPrimary).Bold(true)
	stMDCheckDone  = lipgloss.NewStyle().Foreground(colOk).Bold(true)
	stMDCheckTodo  = lipgloss.NewStyle().Foreground(colMuted)
	stMDQuoteBar   = lipgloss.NewStyle().Foreground(colLayerD)
	stMDQuoteText  = lipgloss.NewStyle().Foreground(colMuted).Italic(true)
	stMDCodeBorder = lipgloss.NewStyle().Foreground(colBorder)
	stMDCodeLang   = lipgloss.NewStyle().Foreground(colLayerE).Bold(true)
	stMDCodeLine   = lipgloss.NewStyle().Foreground(lipgloss.Color("#D8E6E8"))
	stMDTableHdr   = lipgloss.NewStyle().Foreground(colPrimary).Bold(true)
	stMDTableRule  = lipgloss.NewStyle().Foreground(colBorder)
)

// renderMarkdown converts Markdown text into terminal-cell-exact styled lines (width >= 8).
// Every returned line is guaranteed to satisfy ansi.StringWidth(line) <= width.
func renderMarkdown(md string, width int) []string {
	if width < 8 {
		width = 8
	}
	raw := strings.ReplaceAll(md, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\t", "  ")
	raw = strings.TrimRight(raw, "\n")
	if strings.TrimSpace(raw) == "" {
		return []string{""}
	}

	srcLines := strings.Split(raw, "\n")
	out := make([]string, 0, len(srcLines)+4)

	inCode := false
	codeLang := ""

	for i := 0; i < len(srcLines); i++ {
		line := srcLines[i]
		trimmed := strings.TrimSpace(line)

		// Fenced code blocks (``` or ~~~)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			if !inCode {
				inCode = true
				fence := trimmed[:3]
				codeLang = strings.TrimSpace(strings.TrimPrefix(trimmed, fence))
				out = append(out, renderCodeBlockTop(codeLang, width))
			} else {
				inCode = false
				codeLang = ""
				out = append(out, renderCodeBlockBottom(width))
			}
			continue
		}
		if inCode {
			codeW := max(4, width-2)
			for _, wl := range wrapCodeLine(line, codeW) {
				out = append(out, stMDCodeBorder.Render("│")+" "+stMDCodeLine.Render(wl))
			}
			continue
		}

		// Blank line
		if trimmed == "" {
			if len(out) > 0 && out[len(out)-1] != "" {
				out = append(out, "")
			}
			continue
		}

		// Horizontal rule (---, ***, ___)
		if isHorizontalRule(trimmed) {
			out = append(out, stDim.Render(strings.Repeat("─", width)))
			continue
		}

		// Headings (#, ##, ###...)
		if level, heading, ok := parseHeading(trimmed); ok {
			out = append(out, renderHeading(level, heading, width)...)
			continue
		}

		// Markdown table block (current line has | and next line is separator |---|---|)
		if strings.Contains(trimmed, "|") && i+1 < len(srcLines) && isTableSeparator(strings.TrimSpace(srcLines[i+1])) {
			var tblRows []string
			tblRows = append(tblRows, trimmed)
			i += 2 // skip separator row
			for i < len(srcLines) && strings.Contains(strings.TrimSpace(srcLines[i]), "|") {
				tblRows = append(tblRows, strings.TrimSpace(srcLines[i]))
				i++
			}
			i-- // outer loop will increment
			out = append(out, renderMarkdownTable(tblRows, width)...)
			continue
		}

		// Blockquote (> ...)
		if strings.HasPrefix(trimmed, ">") {
			qText := strings.TrimSpace(strings.TrimPrefix(trimmed, ">"))
			qStyle := renderInlineMarkdown(qText, stMDQuoteText)
			qPrefix := stMDQuoteBar.Render("▎ ")
			for _, wl := range wrapStyled(qStyle, max(6, width-2)) {
				out = append(out, qPrefix+wl)
			}
			continue
		}

		// Lists (- , * , + , - [x] , - [ ] , 1. )
		if indent, marker, markerPlainW, body, ok := parseListItem(line); ok {
			leadSpaces := min(indent, max(0, width/3))
			pad := strings.Repeat(" ", leadSpaces)
			firstPrefix := pad + marker + " "
			contPrefix := pad + strings.Repeat(" ", markerPlainW+1)
			bodyW := max(6, width-leadSpaces-markerPlainW-1)
			styled := renderInlineMarkdown(body, stInk)
			wrapped := wrapStyled(styled, bodyW)
			for idx, wl := range wrapped {
				if idx == 0 {
					out = append(out, firstPrefix+wl)
				} else {
					out = append(out, contPrefix+wl)
				}
			}
			continue
		}

		// Regular paragraph line
		styled := renderInlineMarkdown(strings.TrimRight(line, " "), stInk)
		out = append(out, wrapStyled(styled, width)...)
	}

	if inCode {
		out = append(out, renderCodeBlockBottom(width))
	}

	// Enforce strict width ceiling on every line
	for idx := range out {
		if ansi.StringWidth(out[idx]) > width {
			out[idx] = ansi.Truncate(out[idx], width, "…")
		}
	}
	if len(out) == 0 {
		return []string{""}
	}
	return out
}

func renderCodeBlockTop(lang string, width int) string {
	if lang != "" && width >= ansi.StringWidth(lang)+6 {
		lbl := " " + lang + " "
		fill := max(1, width-2-ansi.StringWidth(lbl))
		return stMDCodeBorder.Render("╭─") + stMDCodeLang.Render(lbl) + stMDCodeBorder.Render(strings.Repeat("─", fill))
	}
	return stMDCodeBorder.Render("╭" + strings.Repeat("─", max(1, width-1)))
}

func renderCodeBlockBottom(width int) string {
	return stMDCodeBorder.Render("╰" + strings.Repeat("─", max(1, width-1)))
}

func wrapCodeLine(line string, width int) []string {
	if width < 4 {
		width = 4
	}
	if line == "" {
		return []string{""}
	}
	if ansi.StringWidth(line) <= width {
		return []string{line}
	}
	wrapped := ansi.Wrap(line, width, " /.,;:=()[]{}")
	return strings.Split(wrapped, "\n")
}

func isHorizontalRule(trimmed string) bool {
	if len(trimmed) < 3 {
		return false
	}
	ch := trimmed[0]
	if ch != '-' && ch != '*' && ch != '_' {
		return false
	}
	count := 0
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] == ch {
			count++
		} else if trimmed[i] != ' ' {
			return false
		}
	}
	return count >= 3
}

func parseHeading(trimmed string) (level int, text string, ok bool) {
	i := 0
	for i < len(trimmed) && i < 6 && trimmed[i] == '#' {
		i++
	}
	if i == 0 || i >= len(trimmed) || trimmed[i] != ' ' {
		return 0, "", false
	}
	t := strings.TrimSpace(trimmed[i+1:])
	t = strings.TrimRight(t, "# ")
	if t == "" {
		return 0, "", false
	}
	return i, t, true
}

func renderHeading(level int, text string, width int) []string {
	switch level {
	case 1:
		styled := renderInlineMarkdown(text, stMDH1)
		lines := wrapStyled(styled, width)
		ruleW := min(width, max(8, ansi.StringWidth(ansi.Strip(lines[0]))))
		lines = append(lines, stMDH1Rule.Render(strings.Repeat("━", ruleW)))
		return lines
	case 2:
		styled := renderInlineMarkdown(text, stMDH2)
		wrapped := wrapStyled(styled, max(6, width-2))
		out := make([]string, 0, len(wrapped))
		for idx, wl := range wrapped {
			if idx == 0 {
				out = append(out, stMDAccentBar.Render("▎")+" "+wl)
			} else {
				out = append(out, "  "+wl)
			}
		}
		return out
	default:
		styled := renderInlineMarkdown(text, stMDH3)
		return wrapStyled(styled, width)
	}
}

func parseListItem(line string) (indent int, styledMarker string, markerW int, body string, ok bool) {
	i := 0
	for i < len(line) && line[i] == ' ' {
		i++
	}
	rest := line[i:]
	if len(rest) < 2 {
		return 0, "", 0, "", false
	}
	// Task list: - [x] / - [ ] / * [x]
	if (rest[0] == '-' || rest[0] == '*' || rest[0] == '+') && rest[1] == ' ' {
		after := rest[2:]
		if strings.HasPrefix(after, "[x] ") || strings.HasPrefix(after, "[X] ") {
			return i, stMDCheckDone.Render("☑"), 1, strings.TrimSpace(after[4:]), true
		}
		if strings.HasPrefix(after, "[ ] ") {
			return i, stMDCheckTodo.Render("☐"), 1, strings.TrimSpace(after[4:]), true
		}
		return i, stMDBullet.Render("•"), 1, strings.TrimSpace(after), true
	}
	// Ordered list: 1. item
	j := 0
	for j < len(rest) && unicode.IsDigit(rune(rest[j])) {
		j++
	}
	if j > 0 && j+1 < len(rest) && (rest[j] == '.' || rest[j] == ')') && rest[j+1] == ' ' {
		num := rest[:j+1]
		return i, stMDBullet.Render(num), len(num), strings.TrimSpace(rest[j+2:]), true
	}
	return 0, "", 0, "", false
}

func isTableSeparator(trimmed string) bool {
	if !strings.Contains(trimmed, "-") || !strings.Contains(trimmed, "|") {
		return false
	}
	for _, r := range trimmed {
		if r != '|' && r != '-' && r != ':' && r != ' ' {
			return false
		}
	}
	return true
}

func splitTableRow(row string) []string {
	r := strings.TrimSpace(row)
	r = strings.TrimPrefix(r, "|")
	r = strings.TrimSuffix(r, "|")
	parts := strings.Split(r, "|")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

func renderMarkdownTable(rawRows []string, width int) []string {
	if len(rawRows) == 0 {
		return nil
	}
	parsed := make([][]string, len(rawRows))
	cols := 0
	for i, r := range rawRows {
		parsed[i] = splitTableRow(r)
		if len(parsed[i]) > cols {
			cols = len(parsed[i])
		}
	}
	if cols == 0 {
		return nil
	}
	// Compute column widths fitting strictly inside width
	colW := make([]int, cols)
	for _, row := range parsed {
		for c := 0; c < len(row); c++ {
			w := ansi.StringWidth(row[c])
			if w > colW[c] {
				colW[c] = w
			}
		}
	}
	sepW := (cols - 1) * 3 // " │ "
	avail := max(cols*3, width-sepW)
	total := 0
	for _, w := range colW {
		total += w
	}
	if total > avail {
		for c := range colW {
			colW[c] = max(3, (colW[c]*avail)/max(1, total))
		}
	}

	var out []string
	for rIdx, row := range parsed {
		var cells []string
		for c := 0; c < cols; c++ {
			txt := ""
			if c < len(row) {
				txt = row[c]
			}
			clipped := clip(txt, colW[c])
			pad := strings.Repeat(" ", max(0, colW[c]-ansi.StringWidth(clipped)))
			if rIdx == 0 {
				cells = append(cells, stMDTableHdr.Render(clipped)+pad)
			} else {
				cells = append(cells, stInk.Render(clipped)+pad)
			}
		}
		out = append(out, strings.Join(cells, stMDTableRule.Render(" │ ")))
		if rIdx == 0 {
			var rules []string
			for c := 0; c < cols; c++ {
				rules = append(rules, strings.Repeat("─", colW[c]))
			}
			out = append(out, stMDTableRule.Render(strings.Join(rules, "─┼─")))
		}
	}
	return out
}

// renderInlineMarkdown styles `code`, **bold**, __bold__, *italic*, ~~strike~~, and [label](url).
func renderInlineMarkdown(s string, base lipgloss.Style) string {
	var out strings.Builder
	var plain strings.Builder
	flushPlain := func() {
		if plain.Len() > 0 {
			out.WriteString(base.Render(plain.String()))
			plain.Reset()
		}
	}

	n := len(s)
	for i := 0; i < n; {
		// Escaped markdown punctuation (\*, \`, \[, etc.)
		if s[i] == '\\' && i+1 < n && strings.ContainsRune("*_`[]~>#-\\", rune(s[i+1])) {
			plain.WriteByte(s[i+1])
			i += 2
			continue
		}

		// Inline code: `...`
		if s[i] == '`' {
			if end := strings.IndexByte(s[i+1:], '`'); end >= 0 {
				flushPlain()
				code := s[i+1 : i+1+end]
				out.WriteString(stMDInlineCode.Render(" " + code + " "))
				i += end + 2
				continue
			}
		}

		// Link: [label](url)
		if s[i] == '[' {
			if closeBr := strings.IndexByte(s[i+1:], ']'); closeBr >= 0 {
				afterBr := i + 1 + closeBr + 1
				if afterBr < n && s[afterBr] == '(' {
					if closePar := strings.IndexByte(s[afterBr+1:], ')'); closePar >= 0 {
						flushPlain()
						lbl := s[i+1 : i+1+closeBr]
						u := s[afterBr+1 : afterBr+1+closePar]
						out.WriteString(stMDLinkLabel.Render(lbl))
						if u != "" && u != lbl {
							out.WriteString(stMDLinkURL.Render(" (" + u + ")"))
						}
						i = afterBr + 1 + closePar + 1
						continue
					}
				}
			}
		}

		// Bold: **...** or __...__
		if i+1 < n && ((s[i] == '*' && s[i+1] == '*') || (s[i] == '_' && s[i+1] == '_')) {
			delim := s[i : i+2]
			if end := strings.Index(s[i+2:], delim); end > 0 {
				flushPlain()
				out.WriteString(stMDBold.Render(s[i+2 : i+2+end]))
				i += end + 4
				continue
			}
		}

		// Strikethrough: ~~...~~
		if i+1 < n && s[i] == '~' && s[i+1] == '~' {
			if end := strings.Index(s[i+2:], "~~"); end > 0 {
				flushPlain()
				out.WriteString(stMDStrike.Render(s[i+2 : i+2+end]))
				i += end + 4
				continue
			}
		}

		// Italic: *...* (single asterisk, not whitespace-padded)
		if s[i] == '*' && i+1 < n && s[i+1] != ' ' && s[i+1] != '*' {
			if end := strings.IndexByte(s[i+1:], '*'); end > 0 && s[i+end] != ' ' {
				flushPlain()
				out.WriteString(stMDItalic.Render(s[i+1 : i+1+end]))
				i += end + 2
				continue
			}
		}

		plain.WriteByte(s[i])
		i++
	}
	flushPlain()
	return out.String()
}

func wrapStyled(styled string, width int) []string {
	if width < 6 {
		width = 6
	}
	if ansi.StringWidth(styled) <= width {
		return []string{styled}
	}
	wrapped := ansi.Wrap(styled, width, " /-_.,;:!?，。；：！？")
	lines := strings.Split(wrapped, "\n")
	for i := range lines {
		if ansi.StringWidth(lines[i]) > width {
			lines[i] = ansi.Truncate(lines[i], width, "")
		}
	}
	return lines
}
