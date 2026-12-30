package store

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/buildsense-ai/pledge-mem/pgstore"
)

// IsMeaninglessSessionTitle reports whether a session/source title is empty,
// a raw 36-char UUID, a source-prefixed UUID (`agy:<uuid>`), or a raw `src-*` ID.
func IsMeaninglessSessionTitle(title string) bool {
	t := strings.TrimSpace(title)
	if t == "" {
		return true
	}
	if isRawUUIDTitle(t) || strings.HasPrefix(t, "src-") {
		return true
	}
	if idx := strings.IndexByte(t, ':'); idx > 0 && idx <= 8 {
		if isRawUUIDTitle(t[idx+1:]) {
			return true
		}
	}
	return false
}

// AgentNameFromMetadata extracts an optional subagent / swarm worker name
// (`agent_name`) from thread metadata.
func AgentNameFromMetadata(meta map[string]any) string {
	if len(meta) == 0 {
		return ""
	}
	v, _ := meta["agent_name"].(string)
	return strings.TrimSpace(v)
}

// UnwrapAgyMessageEnvelope strips `[Message] timestamp=... content=` headers
// when raw envelope text is encountered.
func UnwrapAgyMessageEnvelope(s string) string {
	t := strings.TrimSpace(s)
	if strings.HasPrefix(t, "[Message] ") {
		if idx := strings.Index(t, " content="); idx > 0 {
			return strings.TrimSpace(t[idx+len(" content="):])
		}
	}
	return t
}

// SummarizePromptTitle extracts a concise, human-readable title from a user
// prompt or subagent task brief, skipping swarm/hook preambles and markdown clutter.
func SummarizePromptTitle(text, agentName string, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = 72
	}
	t := UnwrapAgyMessageEnvelope(strings.TrimSpace(text))
	if t == "" {
		return ""
	}
	if skills, rem := ParseInlineSkills(t, ""); len(skills) > 0 {
		if rem != "" {
			t = rem
		} else {
			base := CleanInlineSkillTitle(t)
			return prefixNamedAgentRole(base, agentName, maxRunes)
		}
	}

	mdCleaner := strings.NewReplacer("**", "", "__", "", "`", "")
	inFence := false
	var chosen string
	for _, rawLine := range strings.Split(strings.ReplaceAll(t, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if isFenceToggle(line) {
			inFence = !inFence
			continue
		}
		if inFence || line == "" || line == "---" || line == "***" {
			continue
		}
		low := strings.ToLower(line)
		if (strings.HasPrefix(line, "<") && strings.HasSuffix(line, ">")) ||
			strings.HasPrefix(low, "you have just started.") ||
			strings.HasPrefix(low, "your assignment (recorded on the board") ||
			strings.HasPrefix(low, "the following system message was injected") ||
			strings.HasPrefix(low, "[board] ") {
			continue
		}
		line = strings.TrimLeft(line, "#>-* ")
		line = strings.TrimSpace(mdCleaner.Replace(line))
		if line == "" {
			continue
		}
		// Skip generic persona opening if followed by a concrete task sentence.
		lowClean := strings.ToLower(line)
		if strings.HasPrefix(lowClean, "you are a ") || strings.HasPrefix(lowClean, "you are an ") {
			if dot := strings.Index(line, ". "); dot > 0 && dot+2 < len(line) {
				rest := strings.TrimSpace(line[dot+2:])
				if len(rest) >= 12 {
					line = rest
					lowClean = strings.ToLower(line)
				} else {
					continue
				}
			} else {
				continue
			}
		}
		if strings.HasPrefix(lowClean, "you are ") && len(line) > 16 {
			after := strings.TrimSpace(line[len("You are "):])
			// e.g. "You are Worker 1: CL-Bench Optimizer working inside /Users/..."
			if cut := strings.Index(strings.ToLower(after), " working inside "); cut > 10 {
				after = strings.TrimSpace(after[:cut])
			} else if cut := strings.Index(strings.ToLower(after), " working in "); cut > 10 {
				after = strings.TrimSpace(after[:cut])
			}
			line = after
		}
		chosen = shortenEmbeddedPaths(line)
		break
	}
	if chosen == "" {
		chosen = shortenEmbeddedPaths(firstLine(mdCleaner.Replace(t), maxRunes))
	}
	return prefixNamedAgentRole(chosen, agentName, maxRunes)
}

func prefixNamedAgentRole(title, agentName string, maxRunes int) string {
	title = strings.TrimSpace(title)
	ag := strings.TrimLeft(strings.TrimSpace(agentName), "@")
	if ag != "" && !strings.EqualFold(ag, "self") {
		tag := "@" + ag
		if title == "" {
			return tag
		}
		if !strings.Contains(strings.ToLower(title), strings.ToLower(tag)) {
			title = tag + " · " + title
		}
	}
	return truncateRunes(title, maxRunes)
}

// FormatSessionDisplayTitle guarantees a meaningful human-readable session title
// across Library (M0), Threads, and Graph views, gracefully upgrading legacy
// raw-UUID titles using subagent role, fallback artifact body, and workspace.
func FormatSessionDisplayTitle(rawTitle, workspace, sourceKind, agentName, fallbackStepBody string) string {
	cleaned := CleanInlineSkillTitle(strings.TrimSpace(rawTitle))
	if !IsMeaninglessSessionTitle(cleaned) {
		return prefixNamedAgentRole(cleaned, agentName, 76)
	}
	if fb := strings.TrimSpace(fallbackStepBody); fb != "" {
		// If the fallback artifact is a tool call or output, format it via FormatArtifactELabel first.
		var candidate string
		if strings.HasPrefix(fb, "{") || isLikelyToolCallBody(fb) {
			_, candidate = FormatArtifactELabel(string(pgstore.HGToolCall), fb, "", 60)
		} else {
			candidate = SummarizePromptTitle(fb, "", 64)
		}
		if candidate != "" && !IsMeaninglessSessionTitle(candidate) {
			return prefixNamedAgentRole(candidate, agentName, 76)
		}
	}
	cluster := workspaceClusterName(workspace, sourceKind)
	ag := strings.TrimLeft(strings.TrimSpace(agentName), "@")
	switch {
	case ag != "" && !strings.EqualFold(ag, "self"):
		return fmt.Sprintf("@%s · %s", ag, cluster)
	case strings.EqualFold(ag, "self"):
		return fmt.Sprintf("%s · subagent", cluster)
	default:
		if sourceKind != "" && !strings.EqualFold(cluster, sourceKind) {
			return fmt.Sprintf("%s · %s", cluster, sourceKind)
		}
		return cluster
	}
}

// FormatHumanBytes formats byte lengths into crisp IEC units (`840 B`, `72.9 KiB`, `20.2 MiB`).
func FormatHumanBytes(n int) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", max(0, n))
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KiB", float64(n)/1024.0)
	default:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1024.0*1024.0))
	}
}

// FormatLibraryM0Subtitle builds an informative subtitle for Library (M0) rows.
func FormatLibraryM0Subtitle(kind, workspace, agentName string, turnCount, byteLen int) string {
	var parts []string
	if kind != "" {
		parts = append(parts, kind)
	}
	if strings.TrimSpace(workspace) != "" {
		ws := workspaceClusterName(workspace, kind)
		if ws != "" && !strings.EqualFold(ws, kind) {
			parts = append(parts, ws)
		}
	}
	ag := strings.TrimLeft(strings.TrimSpace(agentName), "@")
	if ag != "" {
		parts = append(parts, "@"+ag)
	}
	if turnCount > 0 {
		unit := "steps"
		if turnCount == 1 {
			unit = "step"
		}
		parts = append(parts, fmt.Sprintf("%d %s", turnCount, unit))
	}
	parts = append(parts, FormatHumanBytes(byteLen))
	return strings.Join(parts, " · ")
}

// FormatArtifactESubtitle builds a contextual subtitle for Layer-E Artifact rows.
func FormatArtifactESubtitle(sourceKind, workspace, threadTitle string, step int, subKind string) string {
	var parts []string
	if sourceKind != "" {
		parts = append(parts, sourceKind)
	}
	if strings.TrimSpace(workspace) != "" {
		ws := workspaceClusterName(workspace, sourceKind)
		if ws != "" && !strings.EqualFold(ws, sourceKind) {
			parts = append(parts, ws)
		}
	} else if t := strings.TrimSpace(threadTitle); t != "" && !IsMeaninglessSessionTitle(t) {
		parts = append(parts, truncateRunes(t, 24))
	}
	parts = append(parts, fmt.Sprintf("step %d", step), subKind)
	return strings.Join(parts, " · ")
}

// FormatArtifactELabel turns raw Layer-E execution step payloads into scannable,
// human-meaningful titles instead of raw JSON headers or tool-wrapper boilerplate.
func FormatArtifactELabel(kind, body, pairedCallBody string, maxRunes int) (subKind, label string) {
	if maxRunes <= 0 {
		maxRunes = 56
	}
	subKind = kind
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return subKind, "(" + kind + ")"
	}

	switch kind {
	case string(pgstore.HGToolCall):
		toolName, target := parseToolCallTarget(trimmed)
		if target != "" {
			return subKind, truncateRunes(toolName+" · "+target, maxRunes)
		}
		return subKind, truncateRunes(toolName, maxRunes)

	case string(pgstore.HGToolReturn):
		callTool, callTarget := parseToolCallTarget(pairedCallBody)
		sum := summarizeToolReturnMeaningful(trimmed, callTool, callTarget)
		return subKind, truncateRunes(sum, maxRunes)

	case string(pgstore.HGCheckpoint), "summary":
		preview := cleanArtifactProseLine(trimmed)
		if preview == "" {
			return subKind, "Checkpoint summary"
		}
		return subKind, truncateRunes("Checkpoint · "+preview, maxRunes)

	default:
		if skills, rem := ParseInlineSkills(trimmed, ""); len(skills) > 0 {
			if rem == "" {
				return string(pgstore.HGToolCall), truncateRunes("skill · "+FormatInlineSkillSummary(skills), maxRunes)
			}
			trimmed = rem
		}
		preview := cleanArtifactProseLine(trimmed)
		if preview == "" {
			preview = firstLine(trimmed, maxRunes)
		}
		return subKind, truncateRunes(preview, maxRunes)
	}
}

func isLikelyToolCallBody(body string) bool {
	s := strings.TrimSpace(body)
	sp := strings.IndexByte(s, ' ')
	if sp <= 0 || sp > 36 {
		return false
	}
	rest := strings.TrimSpace(s[sp+1:])
	return strings.HasPrefix(rest, "{")
}

func parseToolCallTarget(body string) (toolName, target string) {
	s := strings.TrimSpace(body)
	if s == "" {
		return "", ""
	}
	if skills, _ := ParseInlineSkills(s, ""); len(skills) > 0 {
		return "skill", FormatInlineSkillSummary(skills)
	}
	toolName = extractToolNameFromBody(s)
	rest := strings.TrimSpace(strings.TrimPrefix(s, toolName))
	if strings.HasPrefix(rest, "{") {
		var m map[string]any
		if json.Unmarshal([]byte(rest), &m) == nil {
			for _, key := range []string{"CommandLine", "command", "cmd"} {
				if v, ok := m[key].(string); ok && strings.TrimSpace(v) != "" {
					return toolName, cleanShellCommandTarget(v)
				}
			}
			for _, key := range []string{"Path", "TargetFile", "AbsolutePath", "path", "file_path", "ScriptPath"} {
				if v, ok := m[key].(string); ok && strings.TrimSpace(v) != "" {
					return toolName, compactFilePath(v)
				}
			}
			for _, key := range []string{"Query", "query", "pattern", "SearchPath", "url", "Role", "Prompt", "toolSummary", "Description", "action", "name", "title"} {
				if v, ok := m[key].(string); ok && strings.TrimSpace(v) != "" {
					return toolName, shortenEmbeddedPaths(singleLineSpace(v))
				}
			}
		} else {
			// JSON was truncated at 350–400 chars by importer (e.g. agy/codex)!
			// Extract key string values directly from partial JSON without falling back to raw `{"Edits":[...`.
			for _, key := range []string{"CommandLine", "command", "cmd"} {
				if v := extractPartialJSONStringField(rest, key); v != "" {
					return toolName, cleanShellCommandTarget(v)
				}
			}
			for _, key := range []string{"Path", "TargetFile", "AbsolutePath", "path", "file_path"} {
				if v := extractPartialJSONStringField(rest, key); v != "" {
					return toolName, compactFilePath(v)
				}
			}
			for _, key := range []string{"Query", "query", "pattern", "Role", "Prompt", "action", "name", "url"} {
				if v := extractPartialJSONStringField(rest, key); v != "" {
					return toolName, shortenEmbeddedPaths(singleLineSpace(v))
				}
			}
			return toolName, ""
		}
	}
	if rest == "" || strings.HasPrefix(rest, "{") {
		return toolName, ""
	}
	return toolName, shortenEmbeddedPaths(singleLineSpace(rest))
}

func extractPartialJSONStringField(rawJSON, key string) string {
	needle := `"` + key + `":`
	idx := strings.Index(rawJSON, needle)
	if idx < 0 {
		return ""
	}
	rest := strings.TrimLeft(rawJSON[idx+len(needle):], " \t\r\n")
	if len(rest) == 0 || rest[0] != '"' {
		return ""
	}
	rest = rest[1:]
	var b strings.Builder
	escaped := false
	for i := 0; i < len(rest); i++ {
		ch := rest[i]
		if escaped {
			switch ch {
			case 'n', 'r', 't':
				b.WriteByte(' ')
			case '"', '\\', '/':
				b.WriteByte(ch)
			default:
				b.WriteByte(ch)
			}
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if ch == '"' {
			break
		}
		b.WriteByte(ch)
	}
	return strings.TrimSpace(b.String())
}

func cleanShellCommandTarget(cmd string) string {
	s := singleLineSpace(cmd)
	// Strip leading `cd <dir> && ` or `cd <dir>; ` boilerplate so the actual command leads.
	for range 2 {
		if strings.HasPrefix(s, "cd ") {
			if andIdx := strings.Index(s, " && "); andIdx > 3 {
				s = strings.TrimSpace(s[andIdx+4:])
				continue
			}
			if semiIdx := strings.Index(s, "; "); semiIdx > 3 {
				s = strings.TrimSpace(s[semiIdx+2:])
				continue
			}
		}
		break
	}
	return shortenEmbeddedPaths(s)
}

func compactFilePath(p string) string {
	s := strings.TrimSpace(strings.Trim(p, `"'`))
	if s == "" {
		return ""
	}
	clean := filepath.ToSlash(strings.TrimRight(s, "/"))
	parts := strings.Split(clean, "/")
	var nonEmpty []string
	for _, pt := range parts {
		if pt != "" && pt != "." {
			nonEmpty = append(nonEmpty, pt)
		}
	}
	if len(nonEmpty) == 0 {
		return s
	}
	if len(nonEmpty) >= 2 {
		parent := nonEmpty[len(nonEmpty)-2]
		base := nonEmpty[len(nonEmpty)-1]
		if parent != "Users" && parent != "home" && parent != "Developer" {
			return parent + "/" + base
		}
		return base
	}
	return nonEmpty[0]
}

func summarizeToolReturnMeaningful(trimmed, callTool, callTarget string) string {
	lines := strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n")
	exitPrefix := ""

	// Compact file-edit / file-write confirmations with shortened filenames.
	firstTrim := strings.TrimSpace(lines[0])
	for _, pfx := range []string{
		"Applied ",
		"Made ",
		"Successfully replaced ",
		"Successfully wrote to ",
		"Created file",
	} {
		if strings.HasPrefix(firstTrim, pfx) {
			return shortenPathsToBasenameInSentence(firstTrim)
		}
	}
	if strings.HasPrefix(firstTrim, "Showing lines ") {
		rangeSpec := strings.TrimSpace(strings.TrimPrefix(firstTrim, "Showing "))
		if callTarget != "" {
			return fmt.Sprintf("Read %s (%s)", callTarget, rangeSpec)
		}
		if callTool != "" {
			return fmt.Sprintf("%s (%s)", callTool, rangeSpec)
		}
	}

	var meaningful string
	for _, rawLn := range lines {
		ln := strings.TrimSpace(rawLn)
		if ln == "" || ln == "{" || ln == "}" || ln == "})" || ln == "[" || ln == "]" || ln == "---" {
			continue
		}
		low := strings.ToLower(ln)
		if strings.HasPrefix(low, "command exited with code ") {
			code := strings.TrimSuffix(strings.TrimSpace(ln[len("Command exited with code "):]), ".")
			if code != "0" && code != "" {
				exitPrefix = "exit " + code + " · "
			}
			continue
		}
		if low == "command output:" ||
			strings.HasPrefix(low, "duration: ") ||
			strings.HasPrefix(low, "the tool's output was truncated") ||
			strings.HasPrefix(low, "you can find the full output in a file") ||
			strings.HasPrefix(low, "here is a preview with the middle") ||
			strings.HasPrefix(low, "<truncated ") ||
			strings.HasPrefix(low, "showing lines ") {
			continue
		}
		// Skip `go test` `[no test files]` lines when real `ok` / `FAIL` lines follow.
		if strings.HasPrefix(ln, "?   \t") && strings.Contains(ln, "[no test files]") {
			if meaningful == "" {
				meaningful = ln
			}
			continue
		}
		// If a read tool returned Go/JS/Python source starting with `package foo`, prefer file target if known.
		if strings.HasPrefix(ln, "package ") && len(strings.Fields(ln)) == 2 && callTarget != "" {
			return fmt.Sprintf("Read %s (%d lines)", callTarget, len(lines))
		}
		meaningful = shortenEmbeddedPaths(singleLineSpace(ln))
		break
	}

	if meaningful == "" {
		if exitPrefix != "" && callTool != "" {
			return callTool + " → " + strings.TrimSuffix(exitPrefix, " · ")
		}
		if callTool != "" && callTarget != "" {
			return callTool + " → " + callTarget
		}
		meaningful = shortenEmbeddedPaths(singleLineSpace(firstTrim))
	}

	out := exitPrefix + meaningful
	if callTool != "" && !strings.HasPrefix(strings.ToLower(out), strings.ToLower(callTool)) &&
		!strings.HasPrefix(out, "Read ") && !strings.HasPrefix(out, "Applied ") && !strings.HasPrefix(out, "Made ") {
		out = callTool + " → " + out
	}
	return out
}

func cleanArtifactProseLine(s string) string {
	replacer := strings.NewReplacer("**", "", "__", "", "`", "", `$\mathcal{D}$`, "D", `$\mathcal{E}$`, "E", `$\mathcal{M}_0$`, "M0")
	inFence := false
	for _, rawLn := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(rawLn)
		if isFenceToggle(t) {
			inFence = !inFence
			continue
		}
		if inFence || t == "" || t == "---" || t == "***" {
			continue
		}
		t = strings.TrimLeft(t, "#>-* ")
		t = strings.TrimSpace(replacer.Replace(t))
		if t != "" {
			return shortenEmbeddedPaths(singleLineSpace(t))
		}
	}
	return ""
}

func shortenEmbeddedPaths(s string) string {
	tokens := strings.Fields(s)
	if len(tokens) == 0 {
		return ""
	}
	for i, tok := range tokens {
		lead, core, trail := splitSurroundingPunct(tok)
		if strings.HasPrefix(core, "/Users/") || strings.HasPrefix(core, "/home/") || strings.HasPrefix(core, "/var/folders/") {
			if strings.HasPrefix(core, "/var/folders/") {
				tokens[i] = lead + compactFilePath(core) + trail
			} else {
				short := ShortenHomePath(core)
				// Further shorten `~/Developer/<Repo>/<subpath>` to `<Repo>/<subpath>` in titles.
				if strings.HasPrefix(short, "~/Developer/") {
					short = strings.TrimPrefix(short, "~/Developer/")
				}
				tokens[i] = lead + short + trail
			}
		}
	}
	return strings.Join(tokens, " ")
}

func shortenPathsToBasenameInSentence(s string) string {
	tokens := strings.Fields(s)
	for i, tok := range tokens {
		lead, core, trail := splitSurroundingPunct(tok)
		if strings.Contains(core, "/") && (strings.HasPrefix(core, "/") || strings.HasPrefix(core, "~/") || strings.Count(core, "/") >= 2) {
			tokens[i] = lead + compactFilePath(core) + trail
		}
	}
	return strings.Join(tokens, " ")
}

func splitSurroundingPunct(tok string) (lead, core, trail string) {
	start := 0
	for start < len(tok) && strings.ContainsRune(`"'([<`, rune(tok[start])) {
		start++
	}
	end := len(tok)
	for end > start && strings.ContainsRune(`"')]>,.:;`, rune(tok[end-1])) {
		end--
	}
	return tok[:start], tok[start:end], tok[end:]
}

func singleLineSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	rs := []rune(s)
	if len(rs) <= maxRunes {
		return s
	}
	if maxRunes <= 1 {
		return string(rs[:maxRunes])
	}
	return strings.TrimSpace(string(rs[:maxRunes-1])) + "…"
}
