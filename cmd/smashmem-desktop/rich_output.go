package main

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/pi-dal/smashmem/internal/store"
)

type outputFormat int

const (
	outputPlain outputFormat = iota
	outputJSON
	outputDiff
	outputMarkdown
	outputLog
)

// detectOutputFormat classifies a tool output / turn result body so the Graph
// Inspector and Threads reader can render it richly instead of plain raw text.
func detectOutputFormat(raw string) outputFormat {
	s := strings.TrimSpace(raw)
	if s == "" {
		return outputPlain
	}
	if (strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}")) ||
		(strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]")) {
		var js any
		if json.Unmarshal([]byte(s), &js) == nil {
			return outputJSON
		}
	}

	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	diffSignals := 0
	mdSignals := 0
	logSignals := 0
	for i, ln := range lines {
		if i >= 60 {
			break
		}
		t := strings.TrimSpace(ln)
		switch {
		case strings.HasPrefix(ln, "diff --git "), strings.HasPrefix(ln, "@@ "),
			strings.HasPrefix(ln, "+++ "), strings.HasPrefix(ln, "--- "):
			diffSignals += 2
		case (strings.HasPrefix(ln, "+") && !strings.HasPrefix(ln, "+++")) ||
			(strings.HasPrefix(ln, "-") && !strings.HasPrefix(ln, "---") && !strings.HasPrefix(ln, "- ")):
			if diffSignals > 0 {
				diffSignals++
			}
		}
		switch {
		case strings.HasPrefix(t, "# "), strings.HasPrefix(t, "## "), strings.HasPrefix(t, "### "),
			strings.HasPrefix(t, "```"), strings.Contains(t, "**"):
			mdSignals += 2
		case strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ") || strings.HasPrefix(t, "| "):
			mdSignals++
		}
		switch {
		case strings.HasPrefix(t, "=== RUN"), strings.HasPrefix(t, "--- PASS"), strings.HasPrefix(t, "--- FAIL"),
			strings.HasPrefix(t, "PASS"), strings.HasPrefix(t, "FAIL\t"), strings.HasPrefix(t, "ok  \t"),
			strings.HasPrefix(t, "ok \t"), strings.HasPrefix(t, "==>"),
			strings.HasPrefix(ln, " M "), strings.HasPrefix(ln, "?? "), strings.HasPrefix(ln, " A "), strings.HasPrefix(ln, " D "),
			strings.Contains(t, "ERROR:"), strings.Contains(t, "WARN:"):
			logSignals += 2
		}
	}
	if diffSignals >= 3 {
		return outputDiff
	}
	if logSignals >= 2 {
		return outputLog
	}
	if mdSignals >= 3 {
		return outputMarkdown
	}
	return outputPlain
}

func outputFormatBadge(f outputFormat) string {
	switch f {
	case outputJSON:
		return "JSON"
	case outputDiff:
		return "Diff"
	case outputMarkdown:
		return "Markdown"
	case outputLog:
		return "Log"
	default:
		return ""
	}
}

// renderRichContent renders Query, Message, or Checkpoint text with inline-skill
// cleanup and upgraded Markdown formatting.
func renderRichContent(c *ui.Context, p deskColors, raw string) {
	if skills, remainder := store.ParseInlineSkills(raw, ""); len(skills) > 0 {
		ui.Column(c).FillWidth().Gap(8).Children(func() {
			for _, sk := range skills {
				ui.Row(c).FillWidth().Padding(8, 10).Radius(8).Gap(8).AlignItems(ui.Center).
					Background(p.Card).Border(1, p.Border).Children(func() {
					ui.Box(c).Size(6, 6).Radius(3).Background(p.Link).Shrink(0)
					ui.Text(c, "skill · "+sk.Name).Font("JetBrains Mono").FontSize(12).FontWeight(500).TextColor(p.Ink).SingleLine().Ellipsis("…").Grow(1)
				})
			}
			if strings.TrimSpace(remainder) != "" {
				renderMarkdown(c, p, remainder)
			}
		})
		return
	}
	renderMarkdown(c, p, raw)
}

// renderRichOutput automatically formats JSON, unified diffs, Markdown reports,
// test/git logs, and code outputs into readable Sunbeam rich blocks.
func renderRichOutput(c *ui.Context, p deskColors, raw string) {
	if skills, remainder := store.ParseInlineSkills(raw, ""); len(skills) > 0 {
		renderRichContent(c, p, raw)
		_ = remainder
		return
	}
	switch detectOutputFormat(raw) {
	case outputJSON:
		renderRichJSON(c, p, raw)
	case outputDiff:
		renderRichDiff(c, p, raw)
	case outputMarkdown:
		renderMarkdown(c, p, raw)
	case outputLog:
		renderRichLog(c, p, raw)
	default:
		ui.Column(c).FillWidth().Padding(10, 12).Radius(8).Background(p.Card).Border(1, p.Border).Children(func() {
			ui.Text(c, raw).Font("JetBrains Mono").FontSize(12).LineHeight(1.45).TextColor(p.Ink).Selectable()
		})
	}
}

func renderRichJSON(c *ui.Context, p deskColors, raw string) {
	var buf bytes.Buffer
	pretty := strings.TrimSpace(raw)
	if json.Indent(&buf, []byte(pretty), "", "  ") == nil {
		pretty = buf.String()
	}
	lines := strings.Split(pretty, "\n")
	if len(lines) > 160 {
		lines = append(lines[:160], "  …")
	}
	ui.Column(c).FillWidth().Padding(10, 12).Gap(1).Radius(8).Background(p.Card).Border(1, p.Border).Children(func() {
		for _, ln := range lines {
			spans := colorizeJSONLine(ln, p)
			ui.RichText(c, spans...).Font("JetBrains Mono").FontSize(12).LineHeight(1.45).Selectable()
		}
	})
}

func colorizeJSONLine(line string, p deskColors) []ui.Span {
	const sz float32 = 12
	var spans []ui.Span
	i := 0
	n := len(line)
	for i < n {
		ch := line[i]
		if ch == '"' {
			j := i + 1
			for j < n {
				if line[j] == '\\' && j+1 < n {
					j += 2
					continue
				}
				if line[j] == '"' {
					j++
					break
				}
				j++
			}
			tok := line[i:j]
			// Check if followed by ':' -> JSON key, else JSON string value.
			k := j
			for k < n && line[k] == ' ' {
				k++
			}
			col := p.Ok
			weight := 400
			if k < n && line[k] == ':' {
				col = p.Link
				weight = 500
			}
			spans = append(spans, ui.Span{Text: tok, Font: "JetBrains Mono", Size: sz, Weight: weight, Color: col})
			i = j
			continue
		}
		if (ch >= '0' && ch <= '9') || (ch == '-' && i+1 < n && line[i+1] >= '0' && line[i+1] <= '9') {
			j := i + 1
			for j < n && ((line[j] >= '0' && line[j] <= '9') || line[j] == '.' || line[j] == 'e' || line[j] == 'E' || line[j] == '+' || line[j] == '-') {
				j++
			}
			spans = append(spans, ui.Span{Text: line[i:j], Font: "JetBrains Mono", Size: sz, Color: p.Warn})
			i = j
			continue
		}
		if strings.HasPrefix(line[i:], "true") || strings.HasPrefix(line[i:], "false") || strings.HasPrefix(line[i:], "null") {
			wlen := 4
			if strings.HasPrefix(line[i:], "false") {
				wlen = 5
			}
			spans = append(spans, ui.Span{Text: line[i : i+wlen], Font: "JetBrains Mono", Size: sz, Weight: 500, Color: p.Warn})
			i += wlen
			continue
		}
		j := i + 1
		for j < n && line[j] != '"' && !(line[j] >= '0' && line[j] <= '9') && line[j] != '-' && line[j] != 't' && line[j] != 'f' && line[j] != 'n' {
			j++
		}
		spans = append(spans, ui.Span{Text: line[i:j], Font: "JetBrains Mono", Size: sz, Color: p.Muted})
		i = j
	}
	if len(spans) == 0 {
		spans = append(spans, ui.Span{Text: " ", Font: "JetBrains Mono", Size: sz, Color: p.Muted})
	}
	return spans
}

func renderRichDiff(c *ui.Context, p deskColors, raw string) {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	if len(lines) > 160 {
		lines = append(lines[:160], "…")
	}
	ui.Column(c).FillWidth().Padding(8, 0).Gap(1).Radius(8).Background(p.Card).Border(1, p.Border).Clip().Children(func() {
		for _, ln := range lines {
			bg := ui.Transparent
			col := p.Muted
			weight := 400
			switch {
			case strings.HasPrefix(ln, "@@") || strings.HasPrefix(ln, "diff --git "):
				bg = p.Well
				col = p.Link
				weight = 500
			case strings.HasPrefix(ln, "+") && !strings.HasPrefix(ln, "+++"):
				bg = p.Ok.Alpha(0.10)
				col = p.Ok
			case strings.HasPrefix(ln, "-") && !strings.HasPrefix(ln, "---"):
				bg = p.Danger.Alpha(0.10)
				col = p.Danger
			case strings.HasPrefix(ln, "+++") || strings.HasPrefix(ln, "---"):
				col = p.Ink
				weight = 500
			}
			ui.Row(c).FillWidth().Padding(1, 10).Background(bg).Children(func() {
				ui.Text(c, ln).Font("JetBrains Mono").FontSize(12).FontWeight(weight).LineHeight(1.4).TextColor(col).Selectable()
			})
		}
	})
}

func renderRichLog(c *ui.Context, p deskColors, raw string) {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	if len(lines) > 160 {
		lines = append(lines[:160], "…")
	}
	ui.Column(c).FillWidth().Padding(8, 10).Gap(2).Radius(8).Background(p.Card).Border(1, p.Border).Children(func() {
		for _, ln := range lines {
			t := strings.TrimSpace(ln)
			low := strings.ToLower(t)
			col := p.Ink
			bg := ui.Transparent
			weight := 400
			switch {
			case strings.HasPrefix(t, "--- FAIL") || strings.HasPrefix(t, "FAIL") || strings.Contains(low, "error:") || strings.Contains(low, "panic:") || strings.Contains(low, "exit status"):
				col = p.Danger
				bg = p.Danger.Alpha(0.08)
				weight = 500
			case strings.HasPrefix(t, "--- PASS") || t == "PASS" || strings.HasPrefix(t, "ok  ") || strings.HasPrefix(t, "ok\t") || strings.HasPrefix(t, "✔"):
				col = p.Ok
				weight = 500
			case strings.HasPrefix(t, "==>") || strings.HasPrefix(t, "=== RUN"):
				col = p.Link
				weight = 500
			case strings.HasPrefix(ln, " M ") || strings.HasPrefix(ln, "M  "):
				col = p.Warn
			case strings.HasPrefix(ln, "?? ") || strings.HasPrefix(ln, "A  "):
				col = p.Ok
			case strings.HasPrefix(ln, " D ") || strings.HasPrefix(ln, "D  "):
				col = p.Danger
			case strings.Contains(low, "warn"):
				col = p.Warn
			}
			row := ui.Row(c).FillWidth().Radius(4).Padding(1, 4)
			if bg != ui.Transparent {
				row.Background(bg)
			}
			row.Children(func() {
				ui.Text(c, ln).Font("JetBrains Mono").FontSize(12).FontWeight(weight).LineHeight(1.4).TextColor(col).Selectable()
			})
		}
	})
}

// renderEditDiffs renders structured `edit` tool call arrays (`[{"oldText","newText"}]`)
// as crisp Sunbeam before/after diff blocks instead of raw escaped JSON.
func renderEditDiffs(c *ui.Context, p deskColors, editsJSON string) bool {
	var edits []struct {
		OldText string `json:"oldText"`
		NewText string `json:"newText"`
	}
	if err := json.Unmarshal([]byte(editsJSON), &edits); err != nil || len(edits) == 0 {
		return false
	}
	hasAny := false
	for _, ed := range edits {
		if ed.OldText != "" || ed.NewText != "" {
			hasAny = true
			break
		}
	}
	if !hasAny {
		return false
	}
	ui.Column(c).FillWidth().Gap(6).Children(func() {
		for _, ed := range edits {
			var b strings.Builder
			if ed.OldText != "" {
				oldPrev, _ := previewOutputLines(ed.OldText, 6, 320)
				for _, ln := range strings.Split(oldPrev, "\n") {
					b.WriteString("- " + ln + "\n")
				}
			}
			if ed.NewText != "" {
				newPrev, _ := previewOutputLines(ed.NewText, 6, 320)
				for _, ln := range strings.Split(newPrev, "\n") {
					b.WriteString("+ " + ln + "\n")
				}
			}
			renderRichDiff(c, p, strings.TrimRight(b.String(), "\n"))
		}
	})
	return true
}
