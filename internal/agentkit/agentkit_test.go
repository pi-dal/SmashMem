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

func TestSeamlessInstructionsAndUpdatedSkill(t *testing.T) {
	// 1. SeamlessInstructionsBlock returns exact 6-line bounded block.
	block := agentkit.SeamlessInstructionsBlock()
	if !strings.HasPrefix(block, "<!-- smashmem:begin -->") || !strings.HasSuffix(block, "<!-- smashmem:end -->") {
		t.Fatalf("expected smashmem markers framing block, got:\n%s", block)
	}
	lines := strings.Split(block, "\n")
	if len(lines) != 6 {
		t.Fatalf("expected 6 concise lines in SeamlessInstructionsBlock, got %d:\n%s", len(lines), block)
	}
	for _, want := range []string{
		"## SmashMem (Workspace Memory & Session Provenance)",
		"<smashmem-workspace-brief>",
		"Cl_T",
		"**Proactive Recall (1 targeted call, skip routine turns)**",
		"smash_recall",
		"smashmem__recall",
		"smash_raw",
		"smashmem__raw",
		"**Proactive Remember (do not wait to be asked)**",
		"smash_remember",
		"corrects",
		"supersedes",
	} {
		if !strings.Contains(block, want) {
			t.Fatalf("SeamlessInstructionsBlock missing %q:\n%s", want, block)
		}
	}

	// 2. MergeInstructionsText handles empty, append, in-place upgrade, and repeated idempotent calls.
	fromEmpty := agentkit.MergeInstructionsText("   \n")
	if fromEmpty != block+"\n" {
		t.Fatalf("unexpected MergeInstructionsText on empty input:\n%q", fromEmpty)
	}
	if again := agentkit.MergeInstructionsText(fromEmpty); again != fromEmpty {
		t.Fatalf("MergeInstructionsText not idempotent from empty:\n%q\nvs\n%q", again, fromEmpty)
	}

	existing := "# User Preferences\n\n- Use pnpm.\n"
	appended := agentkit.MergeInstructionsText(existing)
	if !strings.HasPrefix(appended, "# User Preferences\n\n- Use pnpm.\n\n<!-- smashmem:begin -->") {
		t.Fatalf("expected clean double-newline append, got:\n%q", appended)
	}
	if strings.Count(appended, "<!-- smashmem:begin -->") != 1 || strings.Count(appended, "<!-- smashmem:end -->") != 1 {
		t.Fatalf("expected single marker pair after append, got:\n%s", appended)
	}
	if appendedAgain := agentkit.MergeInstructionsText(appended); appendedAgain != appended {
		t.Fatalf("MergeInstructionsText duplicated or drifted on second run:\n%q\nvs\n%q", appendedAgain, appended)
	}

	withStaleMiddle := "# Header\n\n<!-- smashmem:begin -->\n## Old Stale Guidance\n- outdated line\n<!-- smashmem:end -->\n\n# Footer\nKeep this.\n"
	upgraded := agentkit.MergeInstructionsText(withStaleMiddle)
	if strings.Contains(upgraded, "Old Stale Guidance") {
		t.Fatalf("expected stale block to be replaced, got:\n%s", upgraded)
	}
	if !strings.Contains(upgraded, "# Header\n\n"+block+"\n\n# Footer\nKeep this.\n") {
		t.Fatalf("expected surrounding sections preserved around upgraded block, got:\n%q", upgraded)
	}
	if upgradedAgain := agentkit.MergeInstructionsText(upgraded); upgradedAgain != upgraded {
		t.Fatalf("MergeInstructionsText not idempotent after in-place replacement:\n%q\nvs\n%q", upgradedAgain, upgraded)
	}

	// 3. SKILL.md (both embedded and skills/smashmem/SKILL.md) stays byte-identical and documents both direct smash_* and Magpie smashmem__* plus proactive triggers.
	md := agentkit.SkillMarkdown()
	repoSkill, err := os.ReadFile(filepath.Join("..", "..", "skills", "smashmem", "SKILL.md"))
	if err != nil {
		t.Fatalf("read repo skills/smashmem/SKILL.md: %v", err)
	}
	if string(repoSkill) != md {
		t.Fatalf("embedded SKILL.md drifted from skills/smashmem/SKILL.md")
	}
	for _, want := range []string{
		"smash_recall", "smashmem__recall",
		"smash_raw", "smashmem__raw",
		"smash_trace", "smashmem__trace",
		"smash_remember", "smashmem__remember",
		"<smashmem-workspace-brief>",
		"compact",
		"Proactive Recall",
		"Proactive Remember",
		"corrects",
		"supersedes",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("updated SKILL.md missing %q:\n%s", want, md)
		}
	}
}
