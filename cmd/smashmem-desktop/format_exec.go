package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/pi-dal/smashmem/internal/store"
)

// summarizeInlineSkill formats a scannable 1-line summary and line/byte metadata
// for an inline skill tool strip.
func summarizeInlineSkill(sk store.InlineSkill) (summary, meta string) {
	name := strings.TrimSpace(sk.Name)
	if name == "" {
		name = "inline-skill"
	}
	if sk.Location != "" {
		summary = name + " · " + store.ShortenHomePath(sk.Location)
	} else if preview := cleanMarkdownPreview(sk.Content, 56); preview != "" && !strings.EqualFold(preview, name) {
		summary = name + " · " + preview
	} else {
		summary = name
	}
	content := strings.TrimSpace(sk.Content)
	if content != "" {
		lines := strings.Split(content, "\n")
		unit := "lines"
		if len(lines) == 1 {
			unit = "line"
		}
		meta = fmt.Sprintf("%d\u00A0%s · %s", len(lines), unit, formatByteCount(len(content)))
	}
	return firstSingleLine(summary, 96), meta
}

// formatToolArgShort extracts a concise human-readable target (filename or
// short command) from a tool call body for compact graph labels and trace rows.
func formatToolArgShort(toolName, body string, maxChars int) string {
	if skills, _ := store.ParseInlineSkills(body, ""); len(skills) > 0 {
		if len(skills) == 1 {
			return firstSingleLine(skills[0].Name, maxChars)
		}
		return firstSingleLine(fmt.Sprintf("%s +%d", skills[0].Name, len(skills)-1), maxChars)
	}
	s := formatToolSummary(toolName, body)
	if s == "" {
		return ""
	}
	// Shorten absolute/deep file paths to their basename for scannable thumbnails.
	if strings.Contains(s, "/") && !strings.ContainsAny(s, " \t") {
		base := filepath.Base(strings.TrimRight(s, "/"))
		if base != "" && base != "." && base != "/" {
			s = base
		}
	}
	return firstSingleLine(s, maxChars)
}

// parseToolCallArgs parses structured JSON arguments from a tool call body
// into stable sorted key/value pairs for Inspector and Thread rendering.
func parseToolCallArgs(toolName, body string) ([][2]string, bool) {
	if skills, _ := store.ParseInlineSkills(body, ""); len(skills) > 0 {
		var pairs [][2]string
		for i, sk := range skills {
			keyPrefix := ""
			if len(skills) > 1 {
				keyPrefix = fmt.Sprintf("[%d] ", i+1)
			}
			pairs = append(pairs, [2]string{keyPrefix + "skill", sk.Name})
			if sk.Location != "" {
				pairs = append(pairs, [2]string{keyPrefix + "location", store.ShortenHomePath(sk.Location)})
			}
			if strings.TrimSpace(sk.Content) != "" {
				pairs = append(pairs, [2]string{keyPrefix + "instructions", sk.Content})
			}
		}
		return pairs, len(pairs) > 0
	}
	rest := strings.TrimSpace(body)
	if toolName != "" && strings.HasPrefix(rest, toolName) {
		rest = strings.TrimSpace(strings.TrimPrefix(rest, toolName))
	}
	if !strings.HasPrefix(rest, "{") {
		return nil, false
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(rest), &m); err != nil || len(m) == 0 {
		return nil, false
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	// Prioritize high-signal keys first, then alphabetical.
	prio := map[string]int{
		"command": 1, "CommandLine": 1, "cmd": 1,
		"path": 2, "Path": 2, "file_path": 2, "TargetFile": 2, "AbsolutePath": 2,
		"query": 3, "Query": 3, "pattern": 3,
		"url": 4, "name": 4, "action": 4,
	}
	sort.Slice(keys, func(i, j int) bool {
		pi, pj := prio[keys[i]], prio[keys[j]]
		if pi == 0 {
			pi = 99
		}
		if pj == 0 {
			pj = 99
		}
		if pi != pj {
			return pi < pj
		}
		return keys[i] < keys[j]
	})
	pairs := make([][2]string, 0, len(keys))
	for _, k := range keys {
		v := m[k]
		var formatted string
		switch tv := v.(type) {
		case string:
			formatted = tv
		default:
			if b, err := json.Marshal(tv); err == nil {
				formatted = string(b)
			} else {
				formatted = fmt.Sprint(tv)
			}
		}
		pairs = append(pairs, [2]string{k, formatted})
	}
	return pairs, true
}

func formatByteCount(n int) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d\u00A0B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f\u00A0KiB", float64(n)/1024.0)
	default:
		return fmt.Sprintf("%.1f\u00A0MiB", float64(n)/(1024.0*1024.0))
	}
}

// summarizeOutput extracts a compact 1-line summary, line/byte metadata, and
// error status from a tool output / turn result body.
func summarizeOutput(body string, maxChars int) (summary, meta string, isErr bool) {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return "Empty output", "0\u00A0B", false
	}
	lines := strings.Split(trimmed, "\n")
	lineCount := len(lines)
	lineUnit := "lines"
	if lineCount == 1 {
		lineUnit = "line"
	}
	meta = fmt.Sprintf("%d\u00A0%s · %s", lineCount, lineUnit, formatByteCount(len(body)))

	low := strings.ToLower(trimmed)
	for _, sig := range []string{"error:", "fail\t", "--- fail:", "panic:", "exception:", "exit status", "command exited with code"} {
		if strings.Contains(low, sig) {
			isErr = true
			break
		}
	}

	// Pick the most informative line: error line if failed, else first non-structural line.
	best := ""
	if isErr {
		for _, ln := range lines {
			t := strings.TrimSpace(ln)
			if t == "" {
				continue
			}
			tl := strings.ToLower(t)
			if strings.Contains(tl, "error") || strings.Contains(tl, "fail") || strings.Contains(tl, "panic") || strings.Contains(tl, "exit") {
				best = t
				break
			}
		}
	}
	if best == "" {
		for _, ln := range lines {
			t := strings.TrimSpace(ln)
			if t == "" || t == "{" || t == "}" || t == "[" || t == "]" || t == "---" {
				continue
			}
			best = t
			break
		}
	}
	if best == "" {
		best = trimmed
	}
	summary = firstSingleLine(best, maxChars)
	return summary, meta, isErr
}

// previewOutputLines returns a clean collapsible preview (first maxLines lines
// or maxChars chars) and reports whether the output was truncated.
func previewOutputLines(body string, maxLines, maxChars int) (preview string, truncated bool) {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return "", false
	}
	lines := strings.Split(trimmed, "\n")
	if len(lines) > maxLines {
		trimmed = strings.Join(lines[:maxLines], "\n")
		truncated = true
	}
	runes := []rune(trimmed)
	if len(runes) > maxChars {
		trimmed = string(runes[:maxChars])
		truncated = true
	}
	return trimmed, truncated
}

// cleanMarkdownPreview strips leading markdown decoration for crisp 1-line thumbnails.
func cleanMarkdownPreview(body string, maxChars int) string {
	if skills, rem := store.ParseInlineSkills(body, ""); len(skills) > 0 {
		if rem != "" {
			body = rem
		} else {
			return firstSingleLine("skill · "+store.FormatInlineSkillSummary(skills), maxChars)
		}
	}
	replacer := strings.NewReplacer("**", "", "__", "", "`", "")
	for _, ln := range strings.Split(body, "\n") {
		t := strings.TrimSpace(ln)
		if t == "" || strings.HasPrefix(t, "```") || t == "---" {
			continue
		}
		t = strings.TrimLeft(t, "#>-* ")
		t = strings.TrimSpace(replacer.Replace(t))
		if t != "" {
			return firstSingleLine(t, maxChars)
		}
	}
	return firstSingleLine(body, maxChars)
}
