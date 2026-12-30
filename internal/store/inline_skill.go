package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// InlineSkill represents one harness-injected inline skill payload parsed from
// a turn body (e.g. <inline_skills>, <skill name="..." location="...">, Codex
// <skill><name>...</name><path>...</path>...</skill>, or customType="inline-skill").
type InlineSkill struct {
	Name     string `json:"name"`
	Location string `json:"location,omitempty"`
	Content  string `json:"content"`
}

const inlineSkillsPreamble = "The following inline skill contents are already loaded. Do not load them again unless the user asks to inspect the source file."

// ParseInlineSkills extracts structured inline skill blocks from a step body
// (and optional raw M0 projection body) and returns any non-skill user/assistant
// message text that remains outside the inline skill wrapper(s).
func ParseInlineSkills(body, rawProjBody string) (skills []InlineSkill, remaining string) {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return nil, ""
	}
	low := strings.ToLower(trimmed)
	hasXMLHint := strings.Contains(low, "<inline_skill") ||
		strings.Contains(low, "<inline-skill") ||
		strings.Contains(low, "<skill>") ||
		strings.Contains(low, "<skill ") ||
		strings.Contains(low, "<skill\t") ||
		strings.Contains(low, "<skill\n") ||
		strings.Contains(low, "<skill\r")
	rawIsInline := isInlineSkillRawProjection(rawProjBody)
	if !hasXMLHint && !rawIsInline {
		return nil, trimmed
	}

	work := trimmed
	if hasXMLHint {
		var extracted []InlineSkill
		work, extracted = extractOuterInlineSkillWrappers(work)
		skills = append(skills, extracted...)

		var direct []InlineSkill
		work, direct = extractTopLevelSkillBlocks(work)
		skills = append(skills, direct...)
	}

	if len(skills) == 0 && rawIsInline {
		clean := stripInlineSkillsPreamble(trimmed)
		skills = append(skills, InlineSkill{
			Name:    inferInlineSkillName(clean, ""),
			Content: clean,
		})
		return skills, ""
	}
	if len(skills) == 0 {
		return nil, trimmed
	}
	return skills, strings.TrimSpace(work)
}

// IsPureInlineSkill reports whether a step body (with optional raw projection)
// consists solely of one or more inline skills with no remaining message text.
func IsPureInlineSkill(body, rawProjBody string) bool {
	skills, rem := ParseInlineSkills(body, rawProjBody)
	return len(skills) > 0 && rem == ""
}

// CleanInlineSkillTitle converts legacy or truncated thread titles that leaked
// raw `<skill ...>` / `<inline_skills>` XML into either the trailing user prompt
// or a clean `/<skill-name>` label.
func CleanInlineSkillTitle(title string) string {
	t := strings.TrimSpace(title)
	if t == "" {
		return ""
	}
	low := strings.ToLower(t)
	if !strings.HasPrefix(low, "<skill") && !strings.HasPrefix(low, "<inline_skill") && !strings.HasPrefix(low, "<inline-skill") {
		return t
	}
	if skills, rem := ParseInlineSkills(t, ""); len(skills) > 0 {
		if rem != "" {
			return rem
		}
		if skills[0].Name != "" {
			return "/" + skills[0].Name
		}
	}
	if name := extractXMLAttrValue(t, "name"); name != "" {
		return "/" + name
	}
	if name, ok := extractSimpleChildTag(t, "name"); ok && name != "" {
		return "/" + name
	}
	if loc := extractXMLAttrValue(t, "location"); loc != "" {
		if n := skillNameFromLocation(loc); n != "" {
			return "/" + n
		}
	}
	return "/skill"
}

// ShortenHomePath replaces a leading user home directory (`/Users/<name>/` or
// `/home/<name>/` or os.UserHomeDir) with `~/` for scannable display.
func ShortenHomePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		home = strings.TrimRight(home, "/")
		if p == home {
			return "~"
		}
		if strings.HasPrefix(p, home+"/") {
			return "~/" + strings.TrimPrefix(p, home+"/")
		}
	}
	for _, root := range []string{"/Users/", "/home/"} {
		if strings.HasPrefix(p, root) {
			rest := p[len(root):]
			if slash := strings.IndexByte(rest, '/'); slash > 0 {
				return "~/" + rest[slash+1:]
			}
		}
	}
	return p
}

func isInlineSkillRawProjection(rawProjBody string) bool {
	s := strings.TrimSpace(rawProjBody)
	if !strings.HasPrefix(s, "{") {
		return false
	}
	low := strings.ToLower(s)
	if !strings.Contains(low, "inline-skill") && !strings.Contains(low, "inline_skill") {
		return false
	}
	var env struct {
		CustomType string `json:"customType"`
		Message    struct {
			CustomType string `json:"customType"`
		} `json:"message"`
	}
	if json.Unmarshal([]byte(s), &env) != nil {
		return false
	}
	ct := strings.ToLower(strings.TrimSpace(env.CustomType))
	if ct == "" {
		ct = strings.ToLower(strings.TrimSpace(env.Message.CustomType))
	}
	return ct == "inline-skill" || ct == "inline_skills" || ct == "inline_skill" || ct == "inline-skills"
}

func extractOuterInlineSkillWrappers(s string) (string, []InlineSkill) {
	var skills []InlineSkill
	tags := [][2]string{
		{"<inline_skills>", "</inline_skills>"},
		{"<inline-skills>", "</inline-skills>"},
		{"<inline_skill>", "</inline_skill>"},
		{"<inline-skill>", "</inline-skill>"},
	}
	work := s
	for {
		low := strings.ToLower(work)
		bestIdx := -1
		var openTag, closeTag string
		for _, pair := range tags {
			idx := findLineAnchoredTag(low, pair[0])
			if idx >= 0 && (bestIdx < 0 || idx < bestIdx) {
				bestIdx = idx
				openTag, closeTag = pair[0], pair[1]
			}
		}
		if bestIdx < 0 {
			break
		}
		innerStart := bestIdx + len(openTag)
		// Find matching close tag outside fenced code blocks; fall back to last index or end of text.
		closeRel := findClosingTagOutsideFences(work[innerStart:], closeTag, true)
		var inner string
		var spanEnd int
		if closeRel >= 0 {
			inner = work[innerStart : innerStart+closeRel]
			spanEnd = innerStart + closeRel + len(closeTag)
		} else {
			inner = work[innerStart:]
			spanEnd = len(work)
		}
		remInner, innerSkills := extractTopLevelSkillBlocks(inner)
		if len(innerSkills) > 0 {
			skills = append(skills, innerSkills...)
		} else {
			clean := stripInlineSkillsPreamble(remInner)
			if clean != "" {
				skills = append(skills, InlineSkill{
					Name:    inferInlineSkillName(clean, ""),
					Content: clean,
				})
			}
		}
		work = strings.TrimSpace(work[:bestIdx] + "\n" + work[spanEnd:])
	}
	return work, skills
}

func extractTopLevelSkillBlocks(s string) (string, []InlineSkill) {
	if strings.TrimSpace(s) == "" {
		return s, nil
	}
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	var keptLines []string
	var skills []InlineSkill
	inOuterFence := false

	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmedLine := strings.TrimSpace(line)
		if isFenceToggle(trimmedLine) {
			inOuterFence = !inOuterFence
			keptLines = append(keptLines, line)
			continue
		}
		if inOuterFence {
			keptLines = append(keptLines, line)
			continue
		}

		// Handle single-line `<skill ...>...</skill>` if compacted onto one line.
		if sk, after, ok := parseSingleLineSkillBlock(trimmedLine); ok {
			skills = append(skills, sk)
			if after != "" {
				keptLines = append(keptLines, after)
			}
			continue
		}

		nameAttr, locAttr, isAttrOpen := parseSkillOpeningLine(trimmedLine)
		isBareOpen := strings.EqualFold(trimmedLine, "<skill>")
		if !isAttrOpen && !isBareOpen {
			keptLines = append(keptLines, line)
			continue
		}

		// Scan forward for standalone `</skill>` outside inner markdown code fences.
		inSkillFence := false
		closeIdx := -1
		for j := i + 1; j < len(lines); j++ {
			jt := strings.TrimSpace(lines[j])
			if isFenceToggle(jt) {
				inSkillFence = !inSkillFence
				continue
			}
			if !inSkillFence && strings.EqualFold(jt, "</skill>") {
				closeIdx = j
				break
			}
		}
		if closeIdx < 0 {
			// Fallback: if unclosed bare `<skill>` without `<name>`, treat as ordinary text.
			if isBareOpen && (i+1 >= len(lines) || !strings.HasPrefix(strings.ToLower(strings.TrimSpace(lines[i+1])), "<name>")) {
				keptLines = append(keptLines, line)
				continue
			}
			closeIdx = len(lines)
		}

		bodyLines := lines[i+1 : closeIdx]
		inner := strings.Join(bodyLines, "\n")
		name, loc := nameAttr, locAttr
		if isBareOpen {
			var rest string
			var hasStructuredChild bool
			name, loc, rest, hasStructuredChild = parseCodexSkillHeader(inner)
			if !hasStructuredChild {
				// Avoid misclassifying casual `<skill>\n...\n</skill>` prose with no metadata.
				keptLines = append(keptLines, lines[i:min(closeIdx+1, len(lines))]...)
				i = closeIdx
				continue
			}
			inner = rest
		}
		inner = cleanSkillInnerContent(inner)
		if name == "" {
			name = inferInlineSkillName(inner, loc)
		}
		skills = append(skills, InlineSkill{
			Name:     name,
			Location: loc,
			Content:  inner,
		})
		i = closeIdx
	}

	rem := strings.TrimSpace(stripInlineSkillsPreamble(strings.Join(keptLines, "\n")))
	return rem, skills
}

func parseSingleLineSkillBlock(trimmedLine string) (InlineSkill, string, bool) {
	low := strings.ToLower(trimmedLine)
	if !strings.HasPrefix(low, "<skill ") && !strings.HasPrefix(low, "<skill>") {
		return InlineSkill{}, "", false
	}
	closePos := strings.Index(low, "</skill>")
	if closePos < 0 {
		return InlineSkill{}, "", false
	}
	gt := strings.IndexByte(trimmedLine, '>')
	if gt < 0 || gt >= closePos {
		return InlineSkill{}, "", false
	}
	openTag := trimmedLine[:gt+1]
	inner := trimmedLine[gt+1 : closePos]
	after := strings.TrimSpace(trimmedLine[closePos+len("</skill>"):])

	if strings.EqualFold(openTag, "<skill>") {
		name, loc, rest, ok := parseCodexSkillHeader(inner)
		if !ok {
			return InlineSkill{}, "", false
		}
		clean := cleanSkillInnerContent(rest)
		if name == "" {
			name = inferInlineSkillName(clean, loc)
		}
		return InlineSkill{Name: name, Location: loc, Content: clean}, after, true
	}
	name, loc, ok := parseSkillOpeningLine(openTag)
	if !ok {
		return InlineSkill{}, "", false
	}
	clean := cleanSkillInnerContent(inner)
	if name == "" {
		name = inferInlineSkillName(clean, loc)
	}
	return InlineSkill{Name: name, Location: loc, Content: clean}, after, true
}

func parseSkillOpeningLine(trimmedLine string) (name, loc string, ok bool) {
	low := strings.ToLower(trimmedLine)
	if !strings.HasPrefix(low, "<skill ") && !strings.HasPrefix(low, "<skill\t") {
		return "", "", false
	}
	if !strings.HasSuffix(trimmedLine, ">") || strings.HasSuffix(trimmedLine, "/>") {
		return "", "", false
	}
	name = extractXMLAttrValue(trimmedLine, "name")
	loc = extractXMLAttrValue(trimmedLine, "location")
	if loc == "" {
		loc = extractXMLAttrValue(trimmedLine, "path")
	}
	if loc == "" {
		loc = extractXMLAttrValue(trimmedLine, "file")
	}
	if name == "" && loc == "" {
		return "", "", false
	}
	return name, loc, true
}

func parseCodexSkillHeader(inner string) (name, loc, rest string, ok bool) {
	work := strings.TrimSpace(inner)
	found := false
	for {
		if v, rem, matched := consumeLeadingChildTag(work, "name"); matched {
			name = v
			work = rem
			found = true
			continue
		}
		if v, rem, matched := consumeLeadingChildTag(work, "path"); matched {
			loc = v
			work = rem
			found = true
			continue
		}
		if v, rem, matched := consumeLeadingChildTag(work, "location"); matched {
			loc = v
			work = rem
			found = true
			continue
		}
		break
	}
	return name, loc, strings.TrimSpace(work), found
}

func consumeLeadingChildTag(s, tag string) (val, rest string, ok bool) {
	trimmed := strings.TrimLeft(s, " \t\r\n")
	open := "<" + tag + ">"
	close := "</" + tag + ">"
	low := strings.ToLower(trimmed)
	if !strings.HasPrefix(low, open) {
		return "", s, false
	}
	end := strings.Index(low[len(open):], close)
	if end < 0 {
		return "", s, false
	}
	val = strings.TrimSpace(trimmed[len(open) : len(open)+end])
	rest = trimmed[len(open)+end+len(close):]
	return val, rest, true
}

func extractSimpleChildTag(s, tag string) (string, bool) {
	low := strings.ToLower(s)
	open := "<" + tag + ">"
	close := "</" + tag + ">"
	i := strings.Index(low, open)
	if i < 0 {
		return "", false
	}
	rest := s[i+len(open):]
	j := strings.Index(strings.ToLower(rest), close)
	if j < 0 {
		return strings.TrimSpace(rest), true
	}
	return strings.TrimSpace(rest[:j]), true
}

func extractXMLAttrValue(tag, attr string) string {
	low := strings.ToLower(tag)
	needle := strings.ToLower(attr) + "="
	idx := 0
	for idx < len(low) {
		pos := strings.Index(low[idx:], needle)
		if pos < 0 {
			return ""
		}
		abs := idx + pos
		if abs > 0 {
			prev := low[abs-1]
			if prev != ' ' && prev != '\t' && prev != '\n' && prev != '\r' {
				idx = abs + len(needle)
				continue
			}
		}
		valStart := abs + len(needle)
		if valStart >= len(tag) {
			return ""
		}
		quote := tag[valStart]
		if quote == '"' || quote == '\'' {
			rest := tag[valStart+1:]
			if end := strings.IndexByte(rest, quote); end >= 0 {
				return strings.TrimSpace(rest[:end])
			}
			// Truncated attribute value (e.g. legacy 72-char thread title).
			return strings.TrimSpace(strings.TrimRight(rest, "…"))
		}
		end := strings.IndexAny(tag[valStart:], " \t\r\n>")
		if end < 0 {
			return strings.TrimSpace(tag[valStart:])
		}
		return strings.TrimSpace(tag[valStart : valStart+end])
	}
	return ""
}

func findLineAnchoredTag(low, tag string) int {
	idx := 0
	for idx < len(low) {
		pos := strings.Index(low[idx:], tag)
		if pos < 0 {
			return -1
		}
		abs := idx + pos
		if abs == 0 || low[abs-1] == '\n' {
			return abs
		}
		// Allow leading horizontal whitespace on the line.
		lineStart := strings.LastIndexByte(low[:abs], '\n') + 1
		if strings.TrimSpace(low[lineStart:abs]) == "" {
			return abs
		}
		idx = abs + len(tag)
	}
	return -1
}

func findClosingTagOutsideFences(s, closeTag string, preferLast bool) int {
	lowClose := strings.ToLower(closeTag)
	inFence := false
	pos := 0
	found := -1
	for _, line := range strings.SplitAfter(s, "\n") {
		trimmed := strings.TrimSpace(line)
		if isFenceToggle(trimmed) {
			inFence = !inFence
		} else if !inFence {
			lowLine := strings.ToLower(line)
			if strings.EqualFold(trimmed, lowClose) {
				if idx := strings.Index(lowLine, lowClose); idx >= 0 {
					found = pos + idx
					if !preferLast {
						return found
					}
				}
			}
		}
		pos += len(line)
	}
	if found >= 0 {
		return found
	}
	low := strings.ToLower(s)
	if preferLast {
		return strings.LastIndex(low, lowClose)
	}
	return strings.Index(low, lowClose)
}

func isFenceToggle(trimmedLine string) bool {
	return strings.HasPrefix(trimmedLine, "```") || strings.HasPrefix(trimmedLine, "~~~")
}

func stripInlineSkillsPreamble(s string) string {
	t := strings.TrimSpace(s)
	if strings.HasPrefix(t, inlineSkillsPreamble) {
		t = strings.TrimSpace(strings.TrimPrefix(t, inlineSkillsPreamble))
	}
	return t
}

func cleanSkillInnerContent(s string) string {
	t := strings.TrimSpace(s)
	if strings.HasPrefix(t, "References are relative to ") {
		if nl := strings.IndexByte(t, '\n'); nl >= 0 {
			t = strings.TrimSpace(t[nl+1:])
		}
	}
	return t
}

func skillNameFromLocation(loc string) string {
	clean := filepath.ToSlash(strings.TrimSpace(strings.TrimRight(loc, "…")))
	if clean == "" {
		return ""
	}
	base := filepath.Base(clean)
	if strings.EqualFold(base, "SKILL.md") {
		dir := filepath.Base(filepath.Dir(clean))
		if dir != "" && dir != "." && dir != "/" {
			return dir
		}
	}
	ext := filepath.Ext(base)
	name := strings.TrimSuffix(base, ext)
	if name != "" && name != "." && name != "/" {
		return name
	}
	return ""
}

func inferInlineSkillName(content, loc string) string {
	if n := skillNameFromLocation(loc); n != "" {
		return n
	}
	// Try YAML frontmatter `name: ...` or leading `# Heading`.
	lines := strings.Split(content, "\n")
	inFrontmatter := len(lines) > 0 && strings.TrimSpace(lines[0]) == "---"
	for i, ln := range lines {
		if i > 24 {
			break
		}
		t := strings.TrimSpace(ln)
		if i > 0 && inFrontmatter && t == "---" {
			inFrontmatter = false
			continue
		}
		if inFrontmatter && strings.HasPrefix(strings.ToLower(t), "name:") {
			v := strings.Trim(strings.TrimSpace(t[len("name:"):]), `"'`)
			if v != "" {
				return v
			}
		}
		if !inFrontmatter && strings.HasPrefix(t, "# ") {
			h := strings.TrimSpace(strings.TrimPrefix(t, "# "))
			if h != "" && len(h) <= 48 {
				return h
			}
		}
	}
	return "inline-skill"
}

// FormatInlineSkillToolBody encodes parsed inline skills into a concise,
// deterministic `skill {...}` payload or returns the raw body when none match.
func FormatInlineSkillSummary(skills []InlineSkill) string {
	if len(skills) == 0 {
		return ""
	}
	if len(skills) == 1 {
		sk := skills[0]
		if sk.Location != "" {
			return sk.Name + " · " + ShortenHomePath(sk.Location)
		}
		return sk.Name
	}
	names := make([]string, 0, len(skills))
	for _, sk := range skills {
		names = append(names, sk.Name)
	}
	return strings.Join(names, ", ")
}
