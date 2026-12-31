package agentkit

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

//go:embed SKILL.md
var skillMarkdown string

const (
	instructionsBeginMarker = "<!-- smashmem:begin -->"
	instructionsEndMarker   = "<!-- smashmem:end -->"
)

// SkillMarkdown returns the concise SmashMem SKILL.md payload.
func SkillMarkdown() string {
	return skillMarkdown
}

// SeamlessInstructionsBlock returns a bounded, idempotent 6-line behavioral guidance block
// for agent instructions files (AGENTS.md, CLAUDE.md, GEMINI.md, etc.).
func SeamlessInstructionsBlock() string {
	return strings.Join([]string{
		instructionsBeginMarker,
		"## SmashMem (Workspace Memory & Session Provenance)",
		"- If `<smashmem-workspace-brief>` is present, treat those `Cl_T`-verified items as active project constraints; do not re-fetch them unless you need full body/dependencies.",
		"- **Proactive Recall (1 targeted call, skip routine turns)**: When resuming prior work, checking architecture rationale, reviewing releases, or debugging a recurring issue, call `smash_recall` (or `smashmem__recall` in Magpie; pass `workspace`) — or `smash_raw` / `smashmem__raw` for past session transcripts.",
		"- **Proactive Remember (do not wait to be asked)**: When a durable architectural decision, root-cause fix, or user preference/correction is established, `smash_recall` first to avoid duplicates, then `smash_remember` (`add`, or `link` with `corrects`/`supersedes`) 1 atomic memory scoped to `workspace`.",
		instructionsEndMarker,
	}, "\n")
}

// MergeInstructionsText idempotently replaces an existing <!-- smashmem:begin -->...<!-- smashmem:end -->
// block or appends it cleanly at the end of existing without duplicating on repeated runs.
func MergeInstructionsText(existing string) string {
	block := SeamlessInstructionsBlock()
	if strings.TrimSpace(existing) == "" {
		return block + "\n"
	}
	if beginIdx := strings.Index(existing, instructionsBeginMarker); beginIdx >= 0 {
		rest := existing[beginIdx+len(instructionsBeginMarker):]
		if relEnd := strings.Index(rest, instructionsEndMarker); relEnd >= 0 {
			afterIdx := beginIdx + len(instructionsBeginMarker) + relEnd + len(instructionsEndMarker)
			tail := stripExtraInstructionBlocks(existing[afterIdx:])
			out := existing[:beginIdx] + block + tail
			if !strings.HasSuffix(out, "\n") {
				out += "\n"
			}
			return out
		}
		prefix := strings.TrimRight(existing[:beginIdx], " \t\r\n")
		if prefix == "" {
			return block + "\n"
		}
		return prefix + "\n\n" + block + "\n"
	}
	trimmed := strings.TrimRight(existing, " \t\r\n")
	return trimmed + "\n\n" + block + "\n"
}

func stripExtraInstructionBlocks(s string) string {
	for {
		bIdx := strings.Index(s, instructionsBeginMarker)
		if bIdx < 0 {
			return s
		}
		rest := s[bIdx+len(instructionsBeginMarker):]
		relEnd := strings.Index(rest, instructionsEndMarker)
		if relEnd < 0 {
			return s[:bIdx]
		}
		after := bIdx + len(instructionsBeginMarker) + relEnd + len(instructionsEndMarker)
		left := strings.TrimRight(s[:bIdx], " \t\r\n")
		right := s[after:]
		if left == "" {
			s = strings.TrimLeft(right, "\r\n")
			if s != "" {
				s = "\n\n" + s
			}
		} else {
			s = left + right
		}
	}
}

// DefaultSkillDirs returns the standard user-level agent skill roots present on disk
// (defaulting to ~/.agents/skills so Claude Code, Codex, Pi, and Antigravity all discover it once).
func DefaultSkillDirs() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	primary := filepath.Join(home, ".agents", "skills")
	return []string{primary}
}

// InstallSkill writes ONLY <dir>/smashmem/SKILL.md into each directory in dirs
// (creating zero hooks, zero always-on rules, and zero startup injection scripts).
func InstallSkill(dirs []string) ([]string, error) {
	if len(dirs) == 0 {
		dirs = DefaultSkillDirs()
	}
	if len(dirs) == 0 {
		return nil, errors.New("no skill target directory resolved")
	}
	written := make([]string, 0, len(dirs))
	for _, base := range dirs {
		base = strings.TrimSpace(base)
		if base == "" {
			continue
		}
		skillDir := filepath.Join(base, "smashmem")
		if err := os.MkdirAll(skillDir, 0o755); err != nil {
			return nil, fmt.Errorf("mkdir %s: %w", skillDir, err)
		}
		target := filepath.Join(skillDir, "SKILL.md")
		if err := os.WriteFile(target, []byte(skillMarkdown), 0o644); err != nil {
			return nil, fmt.Errorf("write %s: %w", target, err)
		}
		written = append(written, target)
	}
	return written, nil
}

// MCPServerEntry builds the single "smashmem" server entry for mcpServers.
func MCPServerEntry(apiURL, transport, binPath string, full bool) (map[string]any, error) {
	mode := strings.ToLower(strings.TrimSpace(transport))
	if mode == "" {
		mode = "http"
	}
	switch mode {
	case "http":
		base := strings.TrimRight(strings.TrimSpace(apiURL), "/")
		if base == "" {
			base = "http://127.0.0.1:14343"
		}
		url := base + "/mcp"
		if full {
			url = base + "/mcp/full"
		}
		return map[string]any{"url": url}, nil
	case "stdio":
		cmd := strings.TrimSpace(binPath)
		if cmd == "" {
			if exe, err := os.Executable(); err == nil && exe != "" {
				cmd = exe
			} else {
				cmd = "smashmem"
			}
		}
		args := []string{"mcp"}
		if full {
			args = append(args, "--full")
		}
		return map[string]any{
			"command": cmd,
			"args":    args,
		}, nil
	default:
		return nil, fmt.Errorf("unknown MCP transport %q (want http or stdio)", transport)
	}
}

// MCPConfigJSON returns a formatted JSON document with mcpServers.smashmem.
func MCPConfigJSON(apiURL, transport, binPath string, full bool) ([]byte, error) {
	entry, err := MCPServerEntry(apiURL, transport, binPath, full)
	if err != nil {
		return nil, err
	}
	doc := map[string]any{
		"mcpServers": map[string]any{
			"smashmem": entry,
		},
	}
	return json.MarshalIndent(doc, "", "  ")
}

// MergeMCPConfigFile idempotently upserts mcpServers.smashmem into a JSON config file,
// preserving all existing top-level keys and sibling MCP servers.
func MergeMCPConfigFile(path, apiURL string, full bool) error {
	entry, err := MCPServerEntry(apiURL, "http", "", full)
	if err != nil {
		return err
	}
	root := map[string]any{}
	if raw, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &root); err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	servers, ok := root["mcpServers"].(map[string]any)
	if !ok || servers == nil {
		servers = map[string]any{}
	}
	servers["smashmem"] = entry
	root["mcpServers"] = servers

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, out, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
