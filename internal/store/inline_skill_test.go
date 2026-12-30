package store

import (
	"strings"
	"testing"
)

func TestParseInlineSkillsAllAgentFormats(t *testing.T) {
	// 1. Magpie / Pi <inline_skills> wrapper with multiple skills and inner fenced </skill> example.
	magpieBody := "<inline_skills>\n" +
		"The following inline skill contents are already loaded. Do not load them again unless the user asks to inspect the source file.\n\n" +
		"<skill name=\"sunbeam\" location=\"/Users/dev/.config/magpie/library/skills/sunbeam/SKILL.md\">\n" +
		"References are relative to /Users/dev/.config/magpie/library/skills/sunbeam.\n\n" +
		"# Sunbeam\n\n" +
		"```xml\n<skill name=\"example\">\n</skill>\n```\n" +
		"Keep surfaces calm.\n" +
		"</skill>\n\n" +
		"<skill name=\"impeccable\" location=\"/Users/dev/.agents/skills/impeccable/SKILL.md\">\n" +
		"# Impeccable\nVerify contrast.\n" +
		"</skill>\n" +
		"</inline_skills>"

	skills, rem := ParseInlineSkills(magpieBody, "")
	if rem != "" {
		t.Fatalf("expected empty remaining text for pure <inline_skills>, got %q", rem)
	}
	if len(skills) != 2 {
		t.Fatalf("expected 2 skills, got %d: %+v", len(skills), skills)
	}
	if skills[0].Name != "sunbeam" || !strings.HasSuffix(skills[0].Location, "/sunbeam/SKILL.md") {
		t.Fatalf("unexpected skill[0]: %+v", skills[0])
	}
	if !strings.Contains(skills[0].Content, "Keep surfaces calm.") || strings.Contains(skills[0].Content, "References are relative to") {
		t.Fatalf("skill[0] content failed inner fence handling or preamble strip: %q", skills[0].Content)
	}
	if skills[1].Name != "impeccable" {
		t.Fatalf("unexpected skill[1]: %+v", skills[1])
	}

	// 2. Pi combined <skill ...>...</skill> + trailing user message.
	combined := "<skill name=\"shadowrocket-configuration\" location=\"/Users/dev/.agents/skills/shadowrocket-configuration/SKILL.md\">\n" +
		"References are relative to /Users/dev/.agents/skills/shadowrocket-configuration.\n\n" +
		"# Shadowrocket\nRules guide.\n" +
		"</skill>\n\n" +
		"@sr.conf route Apple Music direct and Apple TV via proxy"
	skills, rem = ParseInlineSkills(combined, "")
	if len(skills) != 1 || skills[0].Name != "shadowrocket-configuration" {
		t.Fatalf("expected 1 skill from combined turn, got %+v", skills)
	}
	if rem != "@sr.conf route Apple Music direct and Apple TV via proxy" {
		t.Fatalf("unexpected remaining user prompt: %q", rem)
	}

	// 3. Codex <skill><name>...</name><path>...</path>...</skill>.
	codexBody := "<skill>\n<name>impeccable</name>\n<path>/Users/dev/.agents/skills/impeccable/SKILL.md</path>\n---\nname: impeccable\n---\nCheck dark mode.\n</skill>"
	skills, rem = ParseInlineSkills(codexBody, "")
	if len(skills) != 1 || rem != "" || skills[0].Name != "impeccable" || skills[0].Location != "/Users/dev/.agents/skills/impeccable/SKILL.md" {
		t.Fatalf("unexpected Codex skill parse: skills=%+v rem=%q", skills, rem)
	}

	// 4. Raw M0 custom_message projection with customType="inline-skill" and no XML tags.
	rawJSON := `{"type":"custom_message","id":"m_meta","customType":"inline-skill","display":false,"content":"---\nname: custom-audit\n---\nAudit checklist."}`
	skills, rem = ParseInlineSkills("---\nname: custom-audit\n---\nAudit checklist.", rawJSON)
	if len(skills) != 1 || rem != "" || skills[0].Name != "custom-audit" {
		t.Fatalf("expected raw customType=inline-skill detection, got skills=%+v rem=%q", skills, rem)
	}

	// 5. Truncated legacy thread title cleanup.
	if got := CleanInlineSkillTitle(`<skill name="impeccable" location="/Users/dev/.agents/skills/impeccable…`); got != "/impeccable" {
		t.Fatalf("CleanInlineSkillTitle = %q, want /impeccable", got)
	}
	if got := CleanInlineSkillTitle("Normal thread title"); got != "Normal thread title" {
		t.Fatalf("CleanInlineSkillTitle altered normal title: %q", got)
	}
}
