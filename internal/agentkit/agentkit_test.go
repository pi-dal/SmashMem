package agentkit_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-dal/smashmem/internal/agentkit"
)

func TestZeroHookAgentKit(t *testing.T) {
	// 1. Embedded SKILL.md matches repo skills/smashmem/SKILL.md byte-for-byte and stays concise (< 3000 bytes).
	md := agentkit.SkillMarkdown()
	if len(md) == 0 || len(md) > 3000 {
		t.Fatalf("expected concise SKILL.md (1..3000 bytes), got %d bytes", len(md))
	}
	for _, want := range []string{"name: smashmem", "smash_recall", "smash_raw", "smash_trace", "smash_remember", "workspace"} {
		if !strings.Contains(md, want) {
			t.Fatalf("SKILL.md missing %q", want)
		}
	}
	repoSkill, err := os.ReadFile(filepath.Join("..", "..", "skills", "smashmem", "SKILL.md"))
	if err != nil {
		t.Fatalf("read repo skills/smashmem/SKILL.md: %v", err)
	}
	if string(repoSkill) != md {
		t.Fatalf("embedded SKILL.md drifted from skills/smashmem/SKILL.md")
	}

	// 2. InstallSkill writes ONLY smashmem/SKILL.md (zero hooks.json, zero rules/).
	tmpSkills := t.TempDir()
	installed, err := agentkit.InstallSkill([]string{tmpSkills})
	if err != nil {
		t.Fatalf("InstallSkill: %v", err)
	}
	if len(installed) != 1 {
		t.Fatalf("expected 1 installed skill path, got %v", installed)
	}
	gotBytes, err := os.ReadFile(filepath.Join(tmpSkills, "smashmem", "SKILL.md"))
	if err != nil || string(gotBytes) != md {
		t.Fatalf("installed SKILL.md mismatch: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(tmpSkills, "hooks.json")); !os.IsNotExist(err) {
		t.Fatalf("zero-hook violation: unexpected hooks.json")
	}

	// 3. MCPConfigJSON emits Lite HTTP /mcp by default, /mcp/full when full=true, and stdio when requested.
	httpRaw, err := agentkit.MCPConfigJSON("http://127.0.0.1:14343", "http", "", false)
	if err != nil {
		t.Fatalf("MCPConfigJSON http: %v", err)
	}
	if !strings.Contains(string(httpRaw), `"http://127.0.0.1:14343/mcp"`) {
		t.Fatalf("expected Lite /mcp URL, got %s", string(httpRaw))
	}
	fullRaw, err := agentkit.MCPConfigJSON("http://127.0.0.1:14343", "http", "", true)
	if err != nil || !strings.Contains(string(fullRaw), `"http://127.0.0.1:14343/mcp/full"`) {
		t.Fatalf("expected Full /mcp/full URL, got %s (err=%v)", string(fullRaw), err)
	}
	stdioRaw, err := agentkit.MCPConfigJSON("http://127.0.0.1:14343", "stdio", "/usr/local/bin/smashmem", false)
	if err != nil || !strings.Contains(string(stdioRaw), `"/usr/local/bin/smashmem"`) {
		t.Fatalf("expected stdio command config, got %s (err=%v)", string(stdioRaw), err)
	}

	// 4. MergeMCPConfigFile preserves existing servers & top-level keys while upserting smashmem.
	cfgPath := filepath.Join(t.TempDir(), "mcp_config.json")
	initial := `{"otherTopKey":true,"mcpServers":{"existing":{"url":"http://127.0.0.1:9999/mcp"}}}`
	if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := agentkit.MergeMCPConfigFile(cfgPath, "http://127.0.0.1:14343", false); err != nil {
		t.Fatalf("MergeMCPConfigFile: %v", err)
	}
	mergedBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var merged map[string]any
	if err := json.Unmarshal(mergedBytes, &merged); err != nil {
		t.Fatal(err)
	}
	if merged["otherTopKey"] != true {
		t.Fatalf("lost top-level key in mcp_config.json: %s", string(mergedBytes))
	}
	servers := merged["mcpServers"].(map[string]any)
	if servers["existing"] == nil || servers["smashmem"] == nil {
		t.Fatalf("expected both existing and smashmem servers, got: %s", string(mergedBytes))
	}
}
