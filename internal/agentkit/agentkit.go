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

// SkillMarkdown returns the concise, zero-hook, pull-only SmashMem SKILL.md payload.
func SkillMarkdown() string {
	return skillMarkdown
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
