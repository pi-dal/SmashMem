package main

import (
	"os"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestRichOutputInspectorRendering(t *testing.T) {
	a := newApplication("")
	a.page = pageGraph
	a.history[a.historyIndex].graph = graphLocation{scope: "session", reactThread: "pi:rich"}
	a.reactGraph = store.ReActGraph{
		Mode:   "session",
		Thread: store.Thread{ThreadID: "pi:rich", SourceKind: "pi", Title: "Rich Output Showcase", Workspace: "/Users/dev/SmashMem", ArtifactCount: 4},
		Stats:  store.ReActStats{Sessions: 1, Artifacts: 4, Hyperedges: 1, FnEdges: 2},
		Nodes: []store.ReActNode{
			{ID: "A:json", ArtifactID: "json", Kind: "turn_result", Step: 1, Title: "Turn Result", Body: `{"status":"ok","memories_d":631,"visible":true,"model":"catsco/deepseek-flash"}`, Retained: true},
			{ID: "A:edit", ArtifactID: "edit", Kind: "tool_call", Step: 2, Title: "edit", ToolName: "edit", Body: `edit {"path":"view_react.go","edits":[{"oldText":"ui.Text(c, shown)","newText":"renderRichOutput(c, p, shown)"}]}`, Retained: true},
			{ID: "A:log", ArtifactID: "log", Kind: "turn_result", Step: 3, Title: "Turn Result", Body: "=== RUN   TestGraph\n--- PASS: TestGraph (0.04s)\n M cmd/smashmem-desktop/view_react.go\nPASS\nok  \tgithub.com/pi-dal/smashmem/cmd/smashmem-desktop\t1.2s", Retained: true},
			{ID: "A:md", ArtifactID: "md", Kind: "turn_result", Step: 4, Title: "Turn Result", Body: "## Closure Verification\n- Verified **REPEATABLE READ** isolation\n- All `34 / 34` gate cells passed\n| Layer | Status |\n|---|---|\n| M0 | Verified |\n| D | 631 active |", Retained: true},
		},
	}

	tt := ui.NewTester(a.view, 1280, 760)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	dir := os.Getenv("SMASHMEM_CAPTURE_DIR")

	for _, tc := range []struct {
		id, badge, shot string
	}{
		{"A:json", "JSON", "rich-json.png"},
		{"A:edit", "Arguments", "rich-edit-diff.png"},
		{"A:log", "Log", "rich-log.png"},
		{"A:md", "Markdown", "rich-markdown.png"},
	} {
		a.reactSelectedID = tc.id
		tt.SetDark(false)
		tt.Advance(16 * time.Millisecond)
		tt.Frame()
		if !tt.HasText(tc.badge) {
			t.Errorf("%s: missing expected rich badge %q in %v", tc.id, tc.badge, tt.Texts())
		}
		checkSurface(t, tt, tc.shot+"-light", false)
		savePNG(t, dir, tc.shot, tt)

		tt.SetDark(true)
		tt.Frame()
		checkSurface(t, tt, tc.shot+"-dark", true)
	}
}

func TestDetectOutputFormat(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want outputFormat
	}{
		{"json object", `{"status":"ok","count":42}`, outputJSON},
		{"json array", `[{"id":"a"},{"id":"b"}]`, outputJSON},
		{"unified diff", "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,2 +1,2 @@\n-old\n+new", outputDiff},
		{"go test log", "=== RUN   TestGraph\n--- PASS: TestGraph (0.02s)\nPASS\nok  \tgithub.com/pi-dal/smashmem 1.2s", outputLog},
		{"git status", " M cmd/smashmem-desktop/view_react.go\n?? cmd/smashmem-desktop/rich_output.go", outputLog},
		{"markdown", "## Summary\n- Built **rich** renderer\n- Supports `code` blocks", outputMarkdown},
		{"plain", "just a simple line of text", outputPlain},
	}
	for _, tc := range cases {
		if got := detectOutputFormat(tc.in); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
