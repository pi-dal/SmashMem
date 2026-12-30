package main

import (
	"encoding/json"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/pi-dal/smashmem/internal/store"
)

// renderMarkdown renders headings, bullets, blockquotes, fenced code blocks, bold, italic, and inline code
// natively via MyGo ui.RichText so zero raw Markdown tokens leak into Home, Memories, or Threads.
func renderMarkdown(c *ui.Context, p deskColors, raw string) {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	ui.Column(c).FillWidth().Gap(6).Children(func() {
		inCode := false
		codeLang := ""
		var codeLines []string

		flushCode := func() {
			if len(codeLines) == 0 {
				return
			}
			block := strings.Join(codeLines, "\n")
			lang := codeLang
			ui.Column(c).FillWidth().Padding(10, 12).Gap(4).Radius(8).
				Background(p.ToolSurface).Border(1, p.Border).Children(func() {
				if lang != "" {
					ui.Text(c, lang).FontSize(12).TextColor(p.Tertiary)
				}
				ui.Text(c, block).Font("JetBrains Mono").FontSize(12).TextColor(p.Ink).Selectable()
			})
			codeLines = nil
			codeLang = ""
		}

		for _, line := range lines {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "```") {
				if inCode {
					flushCode()
					inCode = false
				} else {
					inCode = true
					codeLang = strings.TrimSpace(strings.TrimPrefix(trimmed, "```"))
				}
				continue
			}
			if inCode {
				codeLines = append(codeLines, line)
				continue
			}
			if trimmed == "" {
				continue
			}
			if trimmed == "---" || trimmed == "***" {
				ui.Box(c).FillWidth().Height(1).Background(p.Border).Margin(4, 0)
				continue
			}
			if strings.HasPrefix(trimmed, "|") && strings.HasSuffix(trimmed, "|") {
				// Skip separator rows like |---|---|
				cleanSep := strings.NewReplacer("|", "", "-", "", ":", "", " ", "").Replace(trimmed)
				if cleanSep == "" {
					continue
				}
				rawCells := strings.Split(strings.Trim(trimmed, "|"), "|")
				ui.Row(c).FillWidth().Gap(8).Padding(4, 6).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
					for _, cell := range rawCells {
						cell = strings.TrimSpace(cell)
						ui.Column(c).Grow(1).MinWidth(0).Children(func() {
							renderInlineSpans(c, p, cell, 12.5, p.Ink)
						})
					}
				})
				continue
			}

			switch {
			case strings.HasPrefix(trimmed, "### "):
				ui.Text(c, strings.TrimPrefix(trimmed, "### ")).FontSize(13.5).FontWeight(600).TextColor(p.Ink).Padding(6, 0, 0, 0)
			case strings.HasPrefix(trimmed, "## "):
				ui.Text(c, strings.TrimPrefix(trimmed, "## ")).FontSize(15).FontWeight(600).TextColor(p.Ink).Padding(8, 0, 1, 0)
			case strings.HasPrefix(trimmed, "# "):
				ui.Text(c, strings.TrimPrefix(trimmed, "# ")).FontSize(22).FontWeight(500).TextColor(p.Ink).Padding(4, 0, 2, 0)
			case strings.HasPrefix(trimmed, "> "):
				ui.Row(c).FillWidth().Padding(4, 12).BorderWidth(0, 0, 0, 2).BorderColor(p.BorderStrong).Children(func() {
					renderInlineSpans(c, p, strings.TrimPrefix(trimmed, "> "), 13, p.Muted)
				})
			case strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* "):
				item := strings.TrimSpace(trimmed[2:])
				ui.Row(c).FillWidth().AlignItems(ui.Start).Gap(8).Padding(1, 0, 1, 6).Children(func() {
					ui.Text(c, "•").FontSize(13).TextColor(p.Tertiary).Shrink(0)
					ui.Column(c).Grow(1).MinWidth(0).Children(func() {
						renderInlineSpans(c, p, item, 13.5, p.Ink)
					})
				})
			default:
				if num, rest, ok := splitOrderedListPrefix(trimmed); ok {
					ui.Row(c).FillWidth().AlignItems(ui.Start).Gap(8).Padding(1, 0, 1, 4).Children(func() {
						ui.Text(c, num).Font("JetBrains Mono").FontSize(12).TextColor(p.Tertiary).Shrink(0)
						ui.Column(c).Grow(1).MinWidth(0).Children(func() {
							renderInlineSpans(c, p, rest, 13.5, p.Ink)
						})
					})
					continue
				}
				renderInlineSpans(c, p, trimmed, 13.5, p.Ink)
			}
		}
		if inCode {
			flushCode()
		}
	})
}

func renderInlineSpans(c *ui.Context, p deskColors, text string, size float32, baseColor ui.Color) {
	spans := parseInlineSpans(text, p, size, baseColor)
	if len(spans) == 0 {
		return
	}
	ui.RichText(c, spans...).FontSize(size).LineHeight(1.55).TextColor(baseColor).Selectable()
}

func parseInlineSpans(s string, p deskColors, size float32, baseColor ui.Color) []ui.Span {
	var spans []ui.Span
	var buf strings.Builder
	flushPlain := func() {
		if buf.Len() > 0 {
			spans = append(spans, ui.Span{Text: buf.String(), Size: size, Color: baseColor})
			buf.Reset()
		}
	}

	i := 0
	for i < len(s) {
		// Inline code: `...`
		if s[i] == '`' {
			if end := strings.IndexByte(s[i+1:], '`'); end > 0 {
				flushPlain()
				code := s[i+1 : i+1+end]
				spans = append(spans, ui.Span{
					Text:       code,
					Font:       "JetBrains Mono",
					Size:       size - 1.5,
					Color:      p.Ink,
					Background: p.Well,
					Radius:     4,
					PaddingX:   4,
					PaddingY:   1,
				})
				i = i + 1 + end + 1
				continue
			}
		}
		// Markdown link: [text](url)
		if s[i] == '[' {
			if mid := strings.Index(s[i+1:], "]("); mid > 0 {
				if end := strings.IndexByte(s[i+1+mid+2:], ')'); end > 0 {
					flushPlain()
					label := s[i+1 : i+1+mid]
					spans = append(spans, ui.Span{
						Text:   label,
						Size:   size,
						Weight: 500,
						Color:  p.Link,
					})
					i = i + 1 + mid + 2 + end + 1
					continue
				}
			}
		}
		// Bold: **...**
		if i+1 < len(s) && s[i] == '*' && s[i+1] == '*' {
			if end := strings.Index(s[i+2:], "**"); end > 0 {
				flushPlain()
				bold := s[i+2 : i+2+end]
				spans = append(spans, ui.Span{
					Text:   bold,
					Size:   size,
					Weight: 600,
					Color:  p.Ink,
				})
				i = i + 2 + end + 2
				continue
			}
		}
		buf.WriteByte(s[i])
		i++
	}
	flushPlain()
	return spans
}

func splitOrderedListPrefix(s string) (num, rest string, ok bool) {
	dot := strings.IndexByte(s, '.')
	if dot <= 0 || dot > 3 || dot+1 >= len(s) || s[dot+1] != ' ' {
		return "", "", false
	}
	for i := 0; i < dot; i++ {
		if s[i] < '0' || s[i] > '9' {
			return "", "", false
		}
	}
	return s[:dot+1], strings.TrimSpace(s[dot+2:]), true
}

// formatToolSummary converts raw JSON tool arguments (e.g. `bash {"cmd":"go test ./..."}`) into a clean human 1-line summary.
func formatToolSummary(toolName, body string) string {
	if skills, _ := store.ParseInlineSkills(body, ""); len(skills) > 0 {
		return firstSingleLine(store.FormatInlineSkillSummary(skills), 96)
	}
	rest := strings.TrimSpace(body)
	if toolName != "" && strings.HasPrefix(rest, toolName) {
		rest = strings.TrimSpace(strings.TrimPrefix(rest, toolName))
	}
	if strings.HasPrefix(rest, "{") {
		var m map[string]any
		if json.Unmarshal([]byte(rest), &m) == nil {
			for _, key := range []string{"CommandLine", "command", "cmd", "Path", "AbsolutePath", "TargetFile", "path", "file_path", "Query", "query", "SearchPath", "url", "pattern", "prompt", "name"} {
				if v, ok := m[key].(string); ok && strings.TrimSpace(v) != "" {
					return firstSingleLine(v, 96)
				}
			}
		}
	}
	return firstSingleLine(rest, 96)
}
