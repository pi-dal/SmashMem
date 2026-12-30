package main

import (
	"strings"
	"testing"
)

func TestFormatExecHelpers(t *testing.T) {
	if got := formatToolArgShort("read", `read {"path":"/Users/dev/SmashMem/cmd/smashmem-desktop/view_graph.go"}`, 32); got != "view_graph.go" {
		t.Errorf("formatToolArgShort(read) = %q, want view_graph.go", got)
	}
	if got := formatToolArgShort("bash", `bash {"command":"go test -race ./internal/store"}`, 40); got != "go test -race ./internal/store" {
		t.Errorf("formatToolArgShort(bash) = %q", got)
	}

	pairs, ok := parseToolCallArgs("edit", `edit {"path":"theme.go","edits":[{"oldText":"a","newText":"b"}]}`)
	if !ok || len(pairs) != 2 || pairs[0][0] != "path" || pairs[0][1] != "theme.go" {
		t.Fatalf("parseToolCallArgs unexpected: ok=%v pairs=%v", ok, pairs)
	}

	sum, meta, isErr := summarizeOutput("{\n\n}\nPASS\nok github.com/pi-dal/smashmem 1.2s", 48)
	if isErr || !strings.Contains(sum, "PASS") || !strings.Contains(meta, "5\u00A0lines") {
		t.Errorf("summarizeOutput(ok) = %q / %q / err=%v", sum, meta, isErr)
	}

	errSum, _, isErr := summarizeOutput("running...\nFAIL\tgithub.com/pi-dal/smashmem\nexit status 1", 48)
	if !isErr || !strings.Contains(errSum, "FAIL") {
		t.Errorf("summarizeOutput(err) = %q err=%v", errSum, isErr)
	}

	if got := cleanMarkdownPreview("## Closure Verification\n- Verified **REPEATABLE READ**", 40); got != "Closure Verification" {
		t.Errorf("cleanMarkdownPreview = %q", got)
	}

	skillBody := "<inline_skills>\n<skill name=\"sunbeam\" location=\"/Users/dev/.agents/skills/sunbeam/SKILL.md\">\n# Sunbeam\nTokens and surfaces.\n</skill>\n</inline_skills>"
	if got := formatToolArgShort("skill", skillBody, 24); got != "sunbeam" {
		t.Errorf("formatToolArgShort(skill) = %q, want sunbeam", got)
	}
	if got := formatToolSummary("skill", skillBody); !strings.Contains(got, "sunbeam") || !strings.Contains(got, "~/.agents/skills/sunbeam/SKILL.md") {
		t.Errorf("formatToolSummary(skill) = %q", got)
	}
	if spairs, ok := parseToolCallArgs("skill", skillBody); !ok || len(spairs) < 2 || spairs[0][1] != "sunbeam" {
		t.Errorf("parseToolCallArgs(skill) = ok=%v pairs=%v", ok, spairs)
	}
	if got := cleanMarkdownPreview("<skill name=\"impeccable\" location=\"/x/SKILL.md\">\n# Impeccable\n</skill>\n\nAudit dark mode contrast", 48); got != "Audit dark mode contrast" {
		t.Errorf("cleanMarkdownPreview(combined skill) = %q", got)
	}
}
