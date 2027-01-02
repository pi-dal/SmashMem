package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/png"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/egoist/mygo/ui"
	"github.com/pi-dal/smashmem/internal/api"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
)

func waitCondition(t *testing.T, tt *ui.Tester, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for UI condition")
}

func savePNG(t *testing.T, dir, name string, tt *ui.Tester) {
	t.Helper()
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir capture dir: %v", err)
	}
	f, err := os.Create(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("create png: %v", err)
	}
	defer f.Close()
	if err := png.Encode(f, tt.Image()); err != nil {
		t.Fatalf("encode png: %v", err)
	}
}

// Check the rendered content, including custom controls and popovers. A
// 48px square with at least 30 of 36 samples on the opposite ground is a
// panel-sized inversion. Sparse text, icons and yellow actions don't count.
func checkSurface(t *testing.T, tt *ui.Tester, name string, dark bool) {
	t.Helper()
	im := tt.Image()
	for y := 0; y+48 <= im.Bounds().Dy(); y += 48 {
		for x := 0; x+48 <= im.Bounds().Dx(); x += 48 {
			opposite := 0
			for dy := 4; dy < 48; dy += 8 {
				for dx := 4; dx < 48; dx += 8 {
					p := im.RGBAAt(x+dx, y+dy)
					if (dark && min(p.R, p.G, p.B) > 180) || (!dark && max(p.R, p.G, p.B) < 90) {
						opposite++
					}
				}
			}
			if opposite >= 30 {
				t.Errorf("%s: opposite-theme surface at (%d, %d)", name, x, y)
				return
			}
		}
	}
}

func TestDesktopAppAllPagesAndDiaryGraph(t *testing.T) {
	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srvPG.Stop)

	ctx := context.Background()
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	t.Cleanup(cleanup)

	s := store.New(pool, "desktop-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	// Seed realistic 3-layer data: M0 + E (User + ToolCall + ToolReturn + Assistant) + D + Overlay
	line1 := "[user step=1] Show how a decision links back to the original session.\n"
	line2 := "[tool_call step=2] bash {\"cmd\":\"go test -race ./pgstore\"}\n"
	line3 := "[tool_return step=3] ok github.com/buildsense-ai/pledge-mem/pgstore 1.42s (0 leaks / 34 cells)\n"
	line4 := "[assistant step=4] ## Closure Verification\n- Verified **REPEATABLE READ** snapshot isolation on `PostgreSQL 16`.\n- All **34 / 34** cross-track gate cells passed with `0 leaks`.\n\n```bash\nPGSTORE_REQUIRE_PG=1 go test -race ./pgstore\n```\n"
	raw := []byte(line1 + line2 + line3 + line4)
	_ = s.PG().PutSource(ctx, s.Scope(), "src-pi-demo", raw)
	off1 := len(line1)
	off2 := off1 + len(line2)
	off3 := off2 + len(line3)
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "proj-pi-demo-1", Source: "src-pi-demo", Start: 0, End: off1, Body: line1})
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "proj-pi-demo-2", Source: "src-pi-demo", Start: off1, End: off2, Body: line2})
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "proj-pi-demo-3", Source: "src-pi-demo", Start: off2, End: off3, Body: line3})
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "proj-pi-demo-4", Source: "src-pi-demo", Start: off3, End: len(raw), Body: line4})

	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-pi-demo", pgstore.HGArtifact{
		ID: "art-pi-1", Kind: pgstore.HGMessage, Step: 1, Body: "Show how a decision links back to the original session.", ProjectionID: "proj-pi-demo-1",
	})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-pi-demo", pgstore.HGArtifact{
		ID: "art-pi-2", Kind: pgstore.HGToolCall, Step: 2, Body: `bash {"cmd":"go test -race ./pgstore"}`, ProjectionID: "proj-pi-demo-2",
	})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-pi-demo", pgstore.HGArtifact{
		ID: "art-pi-3", Kind: pgstore.HGToolReturn, Step: 3, Body: "ok github.com/buildsense-ai/pledge-mem/pgstore 1.42s (0 leaks / 34 cells)", ProjectionID: "proj-pi-demo-3",
	})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-pi-demo", pgstore.HGArtifact{
		ID: "art-pi-4", Kind: pgstore.HGMessage, Step: 4, Body: "## Closure Verification\n- Verified **REPEATABLE READ** snapshot isolation on `PostgreSQL 16`.\n- All **34 / 34** cross-track gate cells passed with `0 leaks`.\n\n```bash\nPGSTORE_REQUIRE_PG=1 go test -race ./pgstore\n```", ProjectionID: "proj-pi-demo-4",
	})
	_ = s.PG().AppendHyperedge(ctx, s.Scope(), "sess-pi-demo", pgstore.Hyperedge{
		ID: "he-demo-1", Step: 2, Vis: []string{"art-pi-1"}, Out: []string{"art-pi-2"},
		FnEdges: []pgstore.FnEdge{{CallID: "art-pi-2", ReturnID: "art-pi-3"}},
	})
	_ = s.PG().AppendHyperedge(ctx, s.Scope(), "sess-pi-demo", pgstore.Hyperedge{
		ID: "he-demo-2", Step: 4, Vis: []string{"art-pi-1", "art-pi-2", "art-pi-3"}, Out: []string{"art-pi-4"},
	})
	_ = s.UpsertThread(ctx, store.Thread{
		ThreadID: "pi:demo-1", SourceKind: "pi", SourceID: "src-pi-demo", SessionID: "sess-pi-demo",
		Title: "Trace a memory to its source", Workspace: "/projects/SmashMem", TurnCount: 4, ArtifactCount: 4,
	})
	m2, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-rr", Title: "REPEATABLE READ Closure Snapshot", Body: "Run closure reproof inside a single REPEATABLE READ transaction.",
		UnitType: "decision", Labels: []string{"smash", "postgres"}, ProjectionID: "proj-pi-demo-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	m1, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-arch", Title: "Evidence for a Diary entry", Body: "Decouple immutable M0/E/D from pluggable overlays and analyzers.",
		UnitType: "decision", Labels: []string{"smash", "graph"}, ProjectionID: "proj-pi-demo-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.LinkMemories(ctx, m1.Doc, pgstore.Requires, m2.Doc); err != nil {
		t.Fatal(err)
	}
	_ = s.UpsertOverlayNode(ctx, store.OverlayNode{
		OverlayID: "entities", NodeID: "ent-pgstore", Label: "SMASH/pgstore", NodeType: "component", AnchorLayer: "D", AnchorID: m2.Doc,
	})

	cfg := config.Default()
	cfg.HomeDir = "/projects/SmashMem/.smashmem"
	cfg.Sync.DeviceID = "workstation"
	cfg.Sync.FolderPath = "/projects/SmashMem/Sync"
	cfg.Sources.PiDir = "~/.pi/agent/sessions"
	cfg.Sources.ClaudeDir = "~/.claude/projects"
	cfg.Sources.CodexDir = "~/.codex/sessions"
	cfg.Sources.AgyDir = "~/.gemini/antigravity-cli"
	imp := importers.NewManager(s, cfg.Sources)
	llmSvc := llm.New(s, cfg.LLM)
	_, _ = llmSvc.RefreshWorkingMemory(ctx, "")
	httpSrv := api.New(cfg, s, imp, llmSvc, "16.15")
	ts := httptest.NewServer(httpSrv.Handler())
	t.Cleanup(ts.Close)

	a := newApplication(ts.URL)
	a.skillRoot = t.TempDir()
	for _, skill := range []string{"review-code", "search-memory", "summarize-thread"} {
		path := filepath.Join(a.skillRoot, skill)
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "SKILL.md"), []byte("# Example"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	tt := ui.NewTester(a.view, 1280, 760)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	tt.SetDark(true)
	a.refreshAll()

	waitCondition(t, tt, func() bool { return a.online })
	captureDir := os.Getenv("SMASHMEM_CAPTURE_DIR")
	// Walk both appearances and the minimum window even without a capture
	// directory. Finish on the original dark desktop for subsequent clicks.
	checkView := func(name string) {
		t.Helper()
		name = strings.NewReplacer(" ", "-", "&", "and").Replace(strings.ToLower(name))
		for _, theme := range []string{"light", "dark"} {
			tt.SetDark(theme == "dark")
			for _, size := range []struct {
				name string
				w, h int
			}{{"narrow", 1040, 680}, {"wide", 1280, 760}} {
				tt.SetSize(size.w, size.h)
				// The graph camera processes resize events once per timestamp.
				tt.Advance(16 * time.Millisecond)
				tt.Frame()
				if a.page == pageGraph {
					for _, label := range []string{"All layers", "3-Layer", "Force"} {
						if _, ok := tt.Find(label); ok {
							t.Fatalf("obsolete graph mode switch %q", label)
						}
					}
				}
				file := fmt.Sprintf("matrix-%s-%s-%s.png", name, theme, size.name)
				checkSurface(t, tt, file, theme == "dark")
				savePNG(t, captureDir, file, tt)
			}
		}
	}
	click := func(label string) {
		t.Helper()
		if err := tt.Click(label); err != nil {
			t.Fatal(err)
		}
		tt.Frame()
	}
	visible := func(label string) bool { _, ok := tt.Find(label); return ok }
	t.Run("home and context", func(t *testing.T) {
		if visible("⌘") || visible("K") {
			t.Error("search hint should be quiet until Command is held")
		}
		tt.HoldModifiers(ui.Cmd)
		tt.Frame()
		if !visible("⌘") || !visible("K") {
			t.Error("missing search shortcut while holding Command")
		}
		tt.HoldModifiers(0)
		tt.Frame()
		if visible("K") {
			t.Error("search hint stuck after release")
		}
		if !visible("Graph") || !visible("Write Guard") {
			t.Error("missing direct graph or guard navigation")
		}
		if a.page != pageHome {
			t.Errorf("started on %q, expected Home", a.page)
			return
		}
		waitCondition(t, tt, func() bool { return a.wm.Content != "" })
		// The automatic brief omits non-independent decisions. Do not
		// synthesize them from the less restrictive timeline list.
		if !tt.HasText("[decision] REPEATABLE READ Closure Snapshot") || tt.HasText("Layer M0 (Raw Sources)") || tt.HasText("[decision] Evidence for a Diary entry") {
			t.Error("home brief should show the independent decision, not repeat layer statistics or expand dependencies")
		}
		// A positioned image may paint over text even if Find locates it.
		briefLabel := "Today"
		if a.wm.DayKey != "" && a.wm.DayKey != time.Now().Format(time.DateOnly) {
			briefLabel = "Latest focus"
		}
		for _, label := range []string{briefLabel, "Recent activity"} {
			r, ok := tt.Find(label)
			if !ok {
				t.Errorf("missing %s", label)
				continue
			}
			im := tt.Image()
			bright, dark := 0, 0
			for y := int(r.Y); y < int(r.Y+r.H); y++ {
				for x := int(r.X); x < int(r.X+r.W); x++ {
					pixel := im.RGBAAt(x, y)
					if pixel.R > 220 && pixel.G > 220 && pixel.B > 220 {
						bright++
					}
					if pixel.R < 110 && pixel.G < 110 && pixel.B < 110 {
						dark++
					}
				}
			}
			if bright < 10 || dark < 10 {
				t.Errorf("home text obscured: %s: %d light, %d dark pixels", label, bright, dark)
			}
		}
		if !tt.HasText("[pi] Trace a memory to its source") {
			t.Error("recent session missing from short home brief")
		}
		saved := a.wm
		a.wm = store.WorkingMemory{Content: "Keep my first line\n## Active Decisions & Memories\nCustom note", Source: "manual"}
		tt.Frame()
		if !tt.HasText("Keep my first line") {
			t.Error("manual notes were treated as an automatic briefing")
		}
		a.wm = saved
		tt.Frame()
		if err := tt.Click("View details"); err != nil {
			t.Fatal(err)
		}
		tt.Frame()
		if !visible("Edit") {
			t.Error("working memory is not accessible")
		}
		a.goBack()
	})
	a.selectPage(pageGraph)
	waitCondition(t, tt, func() bool { return len(a.graphData.Nodes) > 0 })
	if !visible("Diary graph") || len(a.graphData.Nodes) != 2 || len(a.graphData.Edges) != 1 || a.graphData.Edges[0].Kind != "requires" {
		t.Fatalf("Graph should open on linked Diary entries only, got %v %v %v", a.graphData.Counts, a.graphData.Edges, tt.Texts())
	}
	checkView("diary")
	click("Evidence for a Diary entry")
	checkView("diary-selected")
	click("Dig into evidence")
	waitCondition(t, tt, func() bool { return visible("proj-pi-demo-1") })
	if len(a.graphData.Nodes) != 2 || a.graphData.Counts["E"] != 1 || a.graphData.Counts["M0"] != 0 {
		t.Fatalf("expected only the entry and its projected step, got %v", a.graphData.Counts)
	}
	wideZoom := a.evidenceState.Zoom()
	tt.SetSize(1040, 680)
	tt.Advance(32 * time.Millisecond)
	tt.Frame()
	if a.evidenceState.Zoom() >= wideZoom {
		t.Error("evidence nodes remain outside the smaller viewport")
	}
	checkView("diary-evidence")
	click("Dig to source")
	waitCondition(t, tt, func() bool { return !a.graphLoading && visible("M0:src-pi-demo") })
	if len(a.reactGraph.Nodes) != 6 || a.reactSelectedID != "A:art-pi-1" || !visible("Open conversation") {
		t.Fatalf("expected ReAct source graph with A:art-pi-1 selected, got nodes=%d sel=%q", len(a.reactGraph.Nodes), a.reactSelectedID)
	}
	checkView("diary-source")
	click("Evidence")
	waitCondition(t, tt, func() bool { return visible("proj-pi-demo-1") })
	click("Diary graph")
	waitCondition(t, tt, func() bool { return visible("D:mem-arch") && visible("Dig into evidence") })
	click("Fit graph")
	click("Backtrace")
	waitCondition(t, tt, func() bool { return a.analysisResult != nil && len(a.analysisResult.HighlightNodes) >= 3 })
	checkView("graph-backtrace")
	a.openDiary("mem-arch", "mem-arch@1#e1")
	waitCondition(t, tt, func() bool { return !a.graphLoading })
	if a.selectedNodeID != "" || a.noticeMsg == "" || visible("Dig into evidence") {
		t.Fatalf("pinned graph link silently moved to a different revision: %q %q", a.selectedNodeID, a.noticeMsg)
	}
	checkView("diary-revision-changed")

	// Include a second page and tied timestamps so the directory exercises real offsets.
	for i, title := range []string{
		"Cross-device sync for local workspaces", "中文对话的标题、工作目录和搜索结果应该如何显示？",
		"Preserve source anchors when importing a conversation", "Review the graph layout at small window sizes",
		"Filter memories by label", "Recover a paused import", "Check provider settings", "Compare session formats",
		"Export selected threads", "Add a local model", "Inspect API requests", "Preview markdown tables",
		"Trace memory revisions", "Restore a workspace", "Review agent permissions", "Search the command palette",
		"Inspect model responses", "Test the sync cursor", "Index recent files", "Last saved conversation",
	} {
		id := fmt.Sprintf("fixture-%02d", i)
		if err := s.PG().PutSource(ctx, s.Scope(), id, []byte(title)); err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertThread(ctx, store.Thread{
			ThreadID: id, SourceKind: []string{"codex", "claude", "agy", "pi"}[i%4], SourceID: id, SessionID: id,
			Title: title, Workspace: "/projects/Notes", UpdatedAt: time.Now().Truncate(time.Hour).Add(-time.Hour * time.Duration(i/2+1)),
		}); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("filtered pagination", func(t *testing.T) {
		for _, offset := range []int{4, 5} {
			var result struct {
				Threads []store.Thread
				Total   int
			}
			if err := a.getJSON(fmt.Sprintf("/api/v1/threads?source=pi&q=notes&limit=1&offset=%d", offset), &result); err != nil {
				t.Fatal(err)
			}
			if result.Total != 5 || len(result.Threads) != 5-offset || (offset == 4 && result.Threads[0].ThreadID != "fixture-19") {
				t.Errorf("offset %d: %+v", offset, result)
			}
		}
	})

	// Navigate through all remaining desktop pages (Dark mode)
	pages := []struct {
		name  string
		ready func() bool
		shot  string
	}{
		{pageHome, func() bool { return a.wm.Content != "" }, "04-home-dark.png"},
		{pageMemories, func() bool { return len(a.memories) >= 2 }, "05-memories-dark.png"},
		{pageThreads, func() bool { return len(a.threads) >= 1 }, "06-threads-dark.png"},
		{pageGuard, func() bool { return true }, "07-guard-dark.png"},
		{pageAPI, func() bool { return len(a.endpoints) >= 20 }, "08-api-dark.png"},
		{pageSettings, func() bool { return a.cfgView.APIAddr != "" }, "09-settings-connectors-dark.png"},
	}
	for _, pg := range pages {
		a.selectPage(pg.name)
		waitCondition(t, tt, pg.ready)
		tt.Frame()
		savePNG(t, captureDir, pg.shot, tt)
		if pg.name != pageSettings {
			checkView("page-" + pg.name)
		}
		if pg.name == pageAPI {
			for _, tag := range []struct{ label, key string }{
				{"Memories", "memories"}, {"Threads", "threads"}, {"Graph", "three-layer-graph"}, {"LLM", "llm"},
			} {
				// The sidebar also contains Memories, Threads and Graph.
				a.apiTagFilter = tag.key
				checkView("api-" + tag.label)
			}
			click("All")
			a.apiSearch = "closure"
			checkView("api-search")
			a.apiSearch = ""
		}
		if captureDir != "" {
			tt.SetDark(false)
			tt.Frame()
			savePNG(t, captureDir, "light-"+pg.shot, tt)
			tt.SetSize(1040, 680)
			tt.Frame()
			savePNG(t, captureDir, "narrow-"+pg.shot, tt)
			tt.SetDark(true)
			tt.SetSize(1280, 760)
			tt.Frame()
		}
		if pg.name == pageMemories {
			t.Run("memory list and reader", func(t *testing.T) {
				if visible("Trace in Graph") {
					t.Error("memory directory auto-opened a detail")
					return
				}
				if err := tt.Click("REPEATABLE READ Closure Snapshot"); err != nil {
					t.Fatal(err)
				}
				waitCondition(t, tt, func() bool { return visible("Trace in Graph") && len(a.memHistory) > 0 })
				savePNG(t, captureDir, "05b-detail.png", tt)
				checkView("memory-reader")
				if !visible("Check dependencies") {
					t.Error("memory reader lacks closure check")
				} else {
					click("Check dependencies")
					waitCondition(t, tt, func() bool { return visible("1 verified entry") })
					savePNG(t, captureDir, "memory-verified.png", tt)
					checkView("dependency-preview")
					if !visible("Open source") {
						t.Error("memory projection cannot open M0")
					} else {
						click("Open source")
						waitCondition(t, tt, func() bool { return !a.graphLoading && visible("M0:src-pi-demo") })
						if len(a.reactGraph.Nodes) != 6 || a.reactSelectedID != "A:art-pi-1" || !visible("proj-pi-demo-1") {
							t.Fatalf("memory source lost its ReAct projection: nodes=%d sel=%q texts=%v", len(a.reactGraph.Nodes), a.reactSelectedID, tt.Texts())
						}
						a.goBack()
						waitCondition(t, tt, func() bool { return visible("Trace in Graph") })
					}
					click("Trace in Graph")
					waitCondition(t, tt, func() bool { return visible("D:mem-rr") })
					if !visible("Open memory") {
						t.Error("cannot return to the focused D revision")
					} else {
						savePNG(t, captureDir, "graph-memory.png", tt)
						click("Open memory")
						waitCondition(t, tt, func() bool { return visible("mem-rr@1#e1") && visible("Trace in Graph") })
						a.goBack()
					}
					a.goBack()
					waitCondition(t, tt, func() bool { return visible("Trace in Graph") })
				}
				a.goBack()
				tt.Frame()
				if visible("Trace in Graph") {
					t.Error("back should return to list")
				}
				if err := tt.Click("New Memory"); err != nil {
					t.Fatal(err)
				}
				tt.Frame()
				savePNG(t, captureDir, "05c-compose.png", tt)
				checkView("memory-composer")
				tt.Key(0, ui.KeyEscape)
				tt.Frame()
				if visible("Save Memory") {
					t.Error("Escape did not close composer")
				}
			})
		}
		if pg.name == pageGuard {
			click("Evaluate Write Guard")
			waitCondition(t, tt, func() bool { return a.guardResult != nil })
			checkView("guard-evaluated")
			click("Guard arguments")
			tt.Type("x")
			tt.Frame()
			if a.guardResult != nil || visible("ALLOWED") {
				t.Fatal("editing arguments retained the previous guard verdict")
			}
			a.guardArgInput = "cluster=db1,cluster=db2"
			a.runGuardCheckAction()
			if a.guardResult != nil || a.errMsg == "" || a.guardChecking {
				t.Fatal("invalid arguments reused the previous verdict")
			}
			a.guardArgInput = "cluster=db1"
		}
		if pg.name == pageThreads && captureDir != "" {
			tt.SetSize(1280, 720)
			tt.Frame()
			savePNG(t, captureDir, "same.png", tt)
			tt.SetSize(1280, 760)
			tt.Frame()
		}
		if pg.name == pageThreads {
			if a.selectedThread != nil {
				t.Fatal("opening Threads should leave the conversation closed")
			}
			tt.SetSize(1040, 680)
			tt.SetDark(false)
			tt.Frame()
			savePNG(t, captureDir, "06b-threads-light.png", tt)
			click("Next")
			waitCondition(t, tt, func() bool { return visible("Last saved conversation") && len(a.threads) == 1 })
			click("Back")
			waitCondition(t, tt, func() bool { return visible("Trace a memory to its source") })
			tt.SetSize(1280, 760)
			tt.SetDark(true)
			tt.Frame()
			click("Trace a memory to its source")
			waitCondition(t, tt, func() bool { return len(a.threadSteps) == 4 && visible("Distill") })
			savePNG(t, captureDir, "06c-conversation-dark.png", tt)
			checkView("thread-reader")
			click("Anchors")
			if !visible("Trace step 1") {
				t.Error("missing per-step graph navigation")
			} else {
				savePNG(t, captureDir, "anchors.png", tt)
				checkView("thread-anchors")
				click("Trace step 1")
				waitCondition(t, tt, func() bool { return a.page == pageGraph && !a.graphLoading && visible("M0:src-pi-demo") })
				savePNG(t, captureDir, "step-trace.png", tt)
				checkView("graph-step")
				if len(a.reactGraph.Nodes) != 6 || a.reactSelectedID != "A:art-pi-1" || !visible("proj-pi-demo-1") || visible("Search diary") {
					t.Fatalf("step trace did not open ReAct graph on selected projection: nodes=%d sel=%q", len(a.reactGraph.Nodes), a.reactSelectedID)
				}
				if !visible("All steps") {
					t.Error("missing jump to full ReAct session overview")
				} else {
					click("All steps")
					waitCondition(t, tt, func() bool { return a.reactSelectedID == "" && visible("M0:src-pi-demo") })
					savePNG(t, captureDir, "source-trace.png", tt)
					checkView("graph-source")
				}
				click("Open conversation")
				waitCondition(t, tt, func() bool { return visible("Distill") })
				a.goBack()
				a.goBack()
				tt.Frame()
			}
			click("All threads")
			waitCondition(t, tt, func() bool { return visible("Next") && !visible("Distill") })
			a.goForward()
			waitCondition(t, tt, func() bool { return visible("Distill") && len(a.threadSteps) == 4 })
			a.goBack()
			waitCondition(t, tt, func() bool { return visible("Next") })
			click("All")
			click("Claude Code")
			waitCondition(t, tt, func() bool { return visible("5 total") })
			click("Search threads")
			tt.Type("中文")
			waitCondition(t, tt, func() bool { return visible("1 total") })
			checkView("threads-filtered")
			tt.Type("missing")
			waitCondition(t, tt, func() bool { return visible("Clear filters") })
			checkView("threads-empty")
			click("Clear filters")
			waitCondition(t, tt, func() bool { return visible("21 total") })
			click("Thread actions")
			checkView("thread-menu")
			if !visible("View in graph") || visible("Distill") {
				t.Fatalf("thread menu: %v", tt.Texts())
			}
			click("Open thread")
			waitCondition(t, tt, func() bool { return visible("Distill") })
			a.goBack()
			waitCondition(t, tt, func() bool { return visible("Next") })
		}
	}

	t.Run("settings and search navigation", func(t *testing.T) {
		if visible("Home") {
			t.Error("settings should use its own navigation rail")
		}
		if err := tt.Click("API & Docs"); err != nil {
			t.Fatal(err)
		}
		tt.Frame()
		if !visible("Open API Inspector") {
			t.Error("API & Docs did not show API tools")
		}
		tt.Key(ui.Cmd, ui.KeyK)
		tt.Frame()
		if !a.searchOpen {
			t.Error("Cmd K did not open search")
			return
		}
		tt.Key(0, ui.KeyEscape)
		tt.Frame()
		if a.searchOpen {
			t.Error("Escape did not dismiss search")
		}
	})
	t.Run("library and artifacts", func(t *testing.T) {
		for _, name := range []string{"Artifacts", "Library"} {
			a.selectPage(name)
			tt.Frame()
			if !visible(name) {
				t.Errorf("missing %s entry", name)
				continue
			}
			waitCondition(t, tt, func() bool { return visible("View in graph") })
			savePNG(t, captureDir, name+".png", tt)
			checkView("library-" + strings.ToLower(name))
			click("View in graph")
			waitCondition(t, tt, func() bool { return !a.graphLoading })
			if a.page != pageGraph || a.graphLocation().focus == "" || a.selectedNodeID != a.graphLocation().focus || len(a.reactGraph.Nodes) != 6 || visible("Search diary") {
				t.Fatalf("unexpected %s ReAct graph: %+v react=%d data=%v", name, a.graphLocation(), len(a.reactGraph.Nodes), a.graphData.Counts)
			}
			if name == "Artifacts" && a.reactSelectedID == "" {
				t.Fatalf("Artifacts View in graph should pre-select target step in ReAct graph")
			}
			if name == "Library" && (a.reactSelectedID != "" || !visible("M0:src-pi-demo")) {
				t.Fatalf("Library View in graph should show session ReAct overview anchored to M0: sel=%q", a.reactSelectedID)
			}
			checkView("graph-from-" + strings.ToLower(name))
			click("Diary graph")
			waitCondition(t, tt, func() bool { return !a.graphLoading })
			if !visible("Search diary") || len(a.graphData.Nodes) != 2 || a.graphData.Counts["D"] != 2 {
				t.Fatal("direct link returned to a mixed graph")
			}
			a.goBack()
			waitCondition(t, tt, func() bool { return !a.graphLoading })
			a.goBack()
			waitCondition(t, tt, func() bool { return visible("View in graph") && a.page == name })
		}
	})
	t.Run("AI workspace", func(t *testing.T) {
		if !visible("AI Now") || !visible("Skills") || !visible("Agents") {
			t.Fatal("missing AI navigation")
		}
		click("AI Now")
		checkView("ai-start")
		click("Ask or search")
		tt.Type("Closure")
		click("Search locally")
		waitCondition(t, tt, func() bool { return visible("REPEATABLE READ Closure Snapshot") })
		savePNG(t, captureDir, "11-ai-now.png", tt)
		checkView("ai-search-results")
		click("REPEATABLE READ Closure Snapshot")
		waitCondition(t, tt, func() bool { return !a.memoryLoading })
		click("All memories")
		waitCondition(t, tt, func() bool { return visible("New Memory") })
		a.goBack()
		waitCondition(t, tt, func() bool { return !a.memoryLoading })
		if !visible("Trace in Graph") {
			t.Fatal("back did not restore reader")
		}
		click("Agents")
		if !visible("Session sources") {
			t.Fatal("missing agent profiles")
		}
		savePNG(t, captureDir, "13-identities.png", tt)
		checkView("agents")
		click("Context")
		waitCondition(t, tt, func() bool { return visible("Refresh brief") && visible("Edit") })
		for _, txt := range tt.Texts() {
			if strings.Contains(strings.ToLower(txt), "pending review") || strings.Contains(strings.ToLower(txt), "review proposals") {
				t.Fatalf("unexpected legacy proposal review UI in Context: %q", txt)
			}
		}
		savePNG(t, captureDir, "12-context.png", tt)
		checkView("context")
		click("Edit")
		checkView("working-memory-editor")
		click("Cancel")
		click("Skills")
		waitCondition(t, tt, func() bool { return visible("Search skills") && visible("review-code") })
		savePNG(t, captureDir, "14-skills.png", tt)
		checkView("skills")
		click("Search skills")
		tt.Type("review")
		tt.Frame()
		if visible("search-memory") || !visible("review-code") {
			t.Error("skill filter failed")
		}
		savePNG(t, captureDir, "14-skills-filtered.png", tt)
		checkView("skills-filtered")
		click("Library")
		tt.Frame()
		if !visible("Sources") || !visible("By agent") {
			t.Error("missing library views")
		}
		click("By agent")
		waitCondition(t, tt, func() bool { return visible("pi") && visible("View in graph") })
		savePNG(t, captureDir, "library-agents.png", tt)
		checkView("library-agent-grouping")
		click("Workspace tools")
		savePNG(t, captureDir, "menu.png", tt)
		checkView("workspace-menu")
		tt.Key(0, ui.KeyEscape)
		tt.Frame()
		click("Graph")
		waitCondition(t, tt, func() bool { return visible("Diary graph") })
		waitCondition(t, tt, func() bool { return visible("Search diary") && !a.graphLoading })
	})
	t.Run("keyboard history", func(t *testing.T) {
		tt.Key(ui.Cmd, ui.KeyComma)
		tt.Frame()
		if a.page != pageSettings {
			t.Error("Cmd comma should open settings")
		}
		tt.Key(ui.Cmd, ui.KeyBracketLeft)
		tt.Frame()
		if a.page != pageGraph {
			t.Error("Cmd [ should go back")
		}
		tt.Key(ui.Cmd, ui.KeyBracketRight)
		tt.Frame()
		if a.page != pageSettings {
			t.Error("Cmd ] should go forward")
		}
	})
	a.selectPage(pageSettings)
	waitCondition(t, tt, func() bool { return a.syncMode != "" })
	for _, tab := range []string{settingsGeneral, settingsConnectors, settingsData, settingsExtensions, settingsAPIDocs, settingsSync, settingsAIModels, settingsUsage} {
		click(tab)
		tt.SetDark(false)
		tt.SetSize(1040, 680)
		tt.Frame()
		savePNG(t, captureDir, "settings-"+tab+".png", tt)
		checkView("settings-" + tab)
		switch tab {
		case settingsConnectors:
			for _, label := range []string{"MCP", "API Explorer", "AI Tools"} {
				click(label)
				if label != "AI Tools" {
					checkView("connector-" + label)
				}
			}
		case settingsSync:
			savePNG(t, captureDir, "09c-settings-sync.png", tt)
			click("Remote Peer")
			checkView("sync-remote")
			click("Both")
			checkView("sync-both")
			click("iCloud / Folder")
		case settingsAIModels:
			if !visible("Magpie Gateway") {
				t.Fatal("Magpie capture missing gateway settings")
			}
			savePNG(t, captureDir, "09b-settings-ai-models-magpie.png", tt)
			click("OpenAI-Compatible")
			checkView("models-openai")
			click("Offline")
			checkView("models-offline")
			click("Magpie")
		}
	}
	click("Sync")

	// Capture floating Search ⌘K modal
	a.searchOpen = true
	a.runGlobalSearch()
	waitCondition(t, tt, func() bool { return len(a.searchResults) >= 1 })
	tt.Frame()
	savePNG(t, captureDir, "10-search-modal-dark.png", tt)
	checkView("global-search")
	t.Run("thread search", func(t *testing.T) {
		for _, kind := range []string{"Artifacts", "Library"} {
			if err := tt.Click(kind); err != nil {
				t.Fatal(err)
			}
			tt.Frame()
			waitCondition(t, tt, func() bool { return !a.searchLoading })
			if a.searchTab != kind || !visible("View in graph") {
				t.Fatalf("missing %s search results: %v", kind, tt.Texts())
			}
			savePNG(t, captureDir, "search-"+kind+".png", tt)
			checkView("global-search-" + kind)
		}
		if err := tt.Click("Threads"); err != nil {
			t.Fatal(err)
		}
		tt.Frame()
		if a.searchTab != "Threads" {
			t.Fatalf("tab: %s", a.searchTab)
		}
		waitCondition(t, tt, func() bool { return !a.searchLoading })
		if !visible("Trace a memory to its source") {
			t.Fatalf("thread results: %v %s", tt.Texts(), a.searchError)
		}
		checkView("global-search-threads")
		if err := tt.Click("Trace a memory to its source"); err != nil {
			t.Fatal(err)
		}
		waitCondition(t, tt, func() bool { return !a.searchOpen && visible("Distill") })
	})
	a.searchOpen = false

	t.Run("AI requests require a model action", func(t *testing.T) {
		modelCalls := make(chan struct{}, 2)
		model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			modelCalls <- struct{}{}
			fmt.Fprint(w, `{"choices":[{"message":{"content":"Example answer"}}]}`)
		}))
		defer model.Close()
		llmSvc.UpdateConfig(config.LLMConfig{BaseURL: model.URL, Enabled: true, Provider: "example"})
		defer llmSvc.UpdateConfig(cfg.LLM)
		a.status.LLM = llmSvc.Status()
		a.selectPage(pageAI)
		tt.Frame()
		click("Search locally")
		waitCondition(t, tt, func() bool { return !a.ai.pending })
		if len(modelCalls) != 0 {
			t.Error("local search contacted provider")
		}
		if !visible("Use as context") {
			t.Error("AI is unable to select an explicit seed")
			return
		}
		click("Use as context")
		waitCondition(t, tt, func() bool { return visible("1 verified entry") })
		savePNG(t, captureDir, "ask-preview.png", tt)
		checkView("ai-ask-preview")
		click("Ask model")
		waitCondition(t, tt, func() bool { return !a.ai.pending })
		if len(modelCalls) != 1 || a.ai.answer != "Example answer" {
			t.Fatalf("answer: %+v", a.ai)
		}
		checkView("ai-answer")
		click("Remove context")
		if visible("Example answer") || a.ai.seed != "" || a.closureResult != nil {
			t.Fatal("removed context left a stale response")
		}
		click("Search locally")
		waitCondition(t, tt, func() bool { return visible("Use as context") })
		click("Use as context")
		waitCondition(t, tt, func() bool { return visible("1 verified entry") })
		click("Ask model")
		waitCondition(t, tt, func() bool { return !a.ai.pending })
		a.selectPage(pageMemories)
		a.goBack()
		waitCondition(t, tt, func() bool { return visible("1 verified entry") })
		savePNG(t, captureDir, "ai-return.png", tt)
		if visible("Example answer") || a.ai.answer != "" {
			t.Error("reopened AI page retained a previous model response")
		}
	})
	t.Run("reader rechecks on return", func(t *testing.T) {
		m, err := s.GetMemory(ctx, "mem-arch", 0, "e1")
		if err != nil {
			t.Fatal(err)
		}
		a.navigate(location{page: pageMemories, memory: &m})
		waitCondition(t, tt, func() bool { return !a.memoryLoading })
		click("Check dependencies")
		waitCondition(t, tt, func() bool { return visible("2 verified entries") })
		savePNG(t, captureDir, "dependencies.png", tt)
		click("Ask AI")
		waitCondition(t, tt, func() bool { return visible("2 verified entries") })
		savePNG(t, captureDir, "ask-dependencies.png", tt)
		checkView("ai-closure-preview")
		if err := s.PG().WithdrawSource(ctx, s.Scope(), "src-pi-demo"); err != nil {
			t.Fatal(err)
		}
		modelCalls := make(chan struct{}, 1)
		model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			modelCalls <- struct{}{}
			fmt.Fprint(w, `{"choices":[{"message":{"content":"unexpected"}}]}`)
		}))
		defer model.Close()
		llmSvc.UpdateConfig(config.LLMConfig{BaseURL: model.URL, Enabled: true, Provider: "example"})
		defer llmSvc.UpdateConfig(cfg.LLM)
		a.status.LLM = llmSvc.Status()
		tt.Frame()
		click("Ask or search")
		tt.Type("Explain")
		click("Ask model")
		waitCondition(t, tt, func() bool { return !a.ai.pending && !a.closureChecking })
		if len(modelCalls) != 0 || a.ai.failure == "" {
			t.Error("withdrawal must block the send")
		}
		savePNG(t, captureDir, "ai-denied.png", tt)
		checkView("ai-denied")
		if visible(m.Body) || a.canAsk() {
			t.Error("rejected question retained preview")
		}
		a.goBack()
		waitCondition(t, tt, func() bool { return !a.memoryLoading })
		if visible(m.Title) || visible("Visible") || visible("2 verified entries") {
			t.Error("cached reader leaked withdrawn content")
		}
		savePNG(t, captureDir, "withheld.png", tt)
		checkView("memory-withheld")
		a.goForward()
		waitCondition(t, tt, func() bool { return visible("Context withheld") })
		if visible(m.Body) || a.canAsk() {
			t.Error("stale AI context survived withdrawal")
		}
		savePNG(t, captureDir, "blocked-ask.png", tt)
		checkView("ai-context-withheld")
		a.openGraphNode("E:sess-pi-demo/art-pi-1")
		waitCondition(t, tt, func() bool { return !a.graphLoading })
		if !a.graphFailed || len(a.graphData.Nodes) != 0 || visible("Open source") {
			t.Fatal("withheld step remained accessible")
		}
		click("Dismiss error")
		if !visible("Graph unavailable") || visible("No visible diary entries") {
			t.Fatal("error dismissal presented withdrawal as empty Diary")
		}
		a.navigate(location{page: pageThreads, thread: &store.Thread{ThreadID: "pi:demo-1", Title: "Trace a memory to its source", Workspace: "/projects/SmashMem"}})
		waitCondition(t, tt, func() bool { return !a.threadLoading })
		savePNG(t, captureDir, "withdrawn-thread.png", tt)
		checkView("thread-withheld")
		if visible("Trace a memory to its source") || visible("Distill") || visible("/projects/SmashMem") {
			t.Error("withdrawn thread exposes cached title or actions")
		}
		a.selectPage(pageGraph)
		tt.Frame()
		if visible("Open memory") || visible("Open conversation") {
			t.Error("stale graph actions available before verification")
		}
	})
	// Verify API Inspector live Try-It execution
	a.selectPage(pageAPI)
	a.sendAPIInspectorRequest()
	waitCondition(t, tt, func() bool { return a.apiResponse != "" })
	checkView("api-try-it")

	// Independent manual entries have M0 projections but no execution steps.
	// Use linked, revision-pinned records to exercise a denser Diary network.
	for i, title := range []string{
		"Local workspace", "Daily brief", "Search index", "Session import", "Evidence review",
		"Sync policy", "Shared folder", "Conflict resolution", "Offline edits", "Revision history",
		"Source tracking", "Byte offsets", "Step identity", "Withdrawal", "Closure checks",
		"Reading view", "Keyboard shortcuts", "Search filters", "Pinned decisions", "Graph navigation",
	} {
		in := store.AddMemoryInput{Doc: fmt.Sprintf("note-%d", i), Title: title, Body: title + " · local project notes", UnitType: []string{"decision", "fact", "procedure", "insight"}[i%4]}
		if i > 0 {
			parent := i - i%5
			if i%5 == 0 {
				parent = 0
			}
			in.Links = []pgstore.Link{{Src: "e1", Kind: pgstore.Requires, Dst: pgstore.Anchor{Doc: fmt.Sprintf("note-%d", parent), Revision: 1, EID: "e1"}}}
		}
		if _, err := s.AddMemory(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	a.selectPage(pageGraph)
	waitCondition(t, tt, func() bool { return !a.graphLoading })
	if len(a.graphData.Nodes) != 20 || len(a.graphData.Edges) != 19 || visible("REPEATABLE READ Closure Snapshot") {
		t.Fatalf("missing or withheld Diary entries: %v", a.graphData.Counts)
	}
	checkView("diary-network")
	click("Graph navigation")
	checkView("diary-focus")
	click("Dig into evidence")
	waitCondition(t, tt, func() bool { return !a.graphLoading })
	if a.graphData.Counts["M0"] != 1 || a.graphData.Counts["E"] != 0 || visible("Dig to source") {
		t.Fatalf("manual entry must point directly to its source: %v", a.graphData.Counts)
	}
	if !tt.HasText("proj-mem") {
		t.Error("manual source missing its projection ID")
	}
	checkView("diary-direct")
	source := a.graphData.Nodes[1].RawID
	a.goBack()
	waitCondition(t, tt, func() bool { return !a.graphLoading })
	if err := s.PG().WithdrawSource(ctx, s.Scope(), source); err != nil {
		t.Fatal(err)
	}
	a.goForward()
	waitCondition(t, tt, func() bool { return !a.graphLoading })
	if a.errMsg == "" || len(a.graphData.Nodes) != 0 || visible("Graph navigation") || visible("M0:"+source) {
		t.Fatal("reopened projection did not fail closed")
	}
	if visible("Projection") || visible("Diary entries") {
		t.Error("unavailable projection shows an empty inspector")
	}
	checkView("diary-unavailable")
	a.goBack()
	waitCondition(t, tt, func() bool { return !a.graphLoading })
	click("Search diary")
	tt.Type("Sync policy")
	waitCondition(t, tt, func() bool { return !a.graphLoading && len(a.graphData.Nodes) == 1 && visible("Sync policy") })
	checkView("diary-search")
}

// A page should keep the window's appearance even on top of artwork
// and when a filter is selected. Sample padding, not glyphs.
func TestDesktopSurfaceContinuity(t *testing.T) {
	a := newApplication("")
	tt := ui.NewTester(a.view, 1280, 760)
	for _, dark := range []bool{false, true, false} {
		tt.SetDark(dark)
		tt.Frame()
		im := tt.Image()
		for _, label := range []string{"Today", "Recent activity", "All timeline", "Search"} {
			r, ok := tt.Find(label)
			if !ok {
				t.Fatalf("missing %q", label)
			}
			face := im.RGBAAt(int(r.X)-5, int(r.Y+r.H/2))
			if (face.G < 128) != dark {
				t.Errorf("dark=%v: %s surface inverts the window: %v", dark, label, face)
			}
		}
	}
}

func TestThreadReturnTarget(t *testing.T) {
	a := newApplication("")
	a.selectedThread = &store.Thread{Title: "Loaded conversation"}
	a.threadLoading = true
	tt := ui.NewTester(func(c *ui.Context) { c.SetTheme(smashTheme(c)); a.viewThreads(c, desktopPalette(c.Theme().Dark)) }, 1020, 760)
	target := func() ui.Rect {
		tt.Frame()
		r, ok := tt.Find("All threads")
		if !ok {
			t.Fatal("missing directory link")
		}
		return r
	}
	before := target()
	savePNG(t, os.Getenv("SMASHMEM_CAPTURE_DIR"), "thread-loading.png", tt)
	a.threadLoading, a.threadVerified = false, true
	after := target()
	savePNG(t, os.Getenv("SMASHMEM_CAPTURE_DIR"), "thread-ready.png", tt)
	if before != after {
		t.Errorf("directory link moved when verified: %v → %v", before, after)
	}
}

// Measure actual label ink against the surrounding button face, not just
// theme values: a child label can inherit the wrong foreground.
func TestPrimaryButtonContrast(t *testing.T) {
	linear := func(c uint8) float64 {
		v := float64(c) / 255
		if v <= .04045 {
			return v / 12.92
		}
		return math.Pow((v+.055)/1.055, 2.4)
	}
	for _, dark := range []bool{false, true} {
		tt := ui.NewTester(func(c *ui.Context) {
			c.SetTheme(smashTheme(c))
			p := desktopPalette(c.Theme().Dark)
			ui.Row(c).Fill().Center().Background(p.Canvas).Children(func() {
				primaryButton(c, p, "Add memory", func() {})
			})
		}, 220, 72)
		tt.SetDark(dark)
		tt.Frame()
		r, ok := tt.Find("Add memory")
		if !ok {
			t.Fatal("missing action")
		}
		cx, cy := r.X+r.W/2, r.Y+r.H/2
		for _, state := range []string{"rest", "hover", "press"} {
			switch state {
			case "hover":
				tt.Move(cx, cy)
			case "press":
				tt.Press(cx, cy)
			}
			tt.Frame()
			im := tt.Image()
			lum := func(x, y int) float64 {
				c := im.RGBAAt(x, y)
				return .2126*linear(c.R) + .7152*linear(c.G) + .0722*linear(c.B) + .05
			}
			bg := lum(int(r.X)-5, int(cy))
			var contrast float64
			for y := int(r.Y); y < int(r.Y+r.H); y++ {
				for x := int(r.X); x < int(r.X+r.W); x++ {
					v := lum(x, y)
					contrast = max(contrast, v/bg, bg/v)
				}
			}
			t.Logf("dark=%v %s %.2f:1", dark, state, contrast)
			if contrast < 4.5 {
				t.Errorf("dark=%v %s: insufficient label contrast", dark, state)
			}
		}
	}
}

func TestProposalFailureIsVisible(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			http.Error(w, "model unavailable", http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, "{}")
	}))
	t.Cleanup(ts.Close)
	a := newApplication(ts.URL)
	a.online = true
	a.navigate(location{page: pageThreads, thread: &store.Thread{ThreadID: "test", Title: "Test"}})
	tt := ui.NewTester(a.view, 1040, 680)
	waitCondition(t, tt, func() bool { return a.threadVerified })
	if err := tt.Click("Distill"); err != nil {
		t.Fatal(err)
	}
	waitCondition(t, tt, func() bool { return a.errMsg != "" || a.noticeMsg != "" })
	if a.errMsg == "" || !slices.Contains(tt.Texts(), a.errMsg) {
		t.Fatalf("missing error, notice=%q", a.noticeMsg)
	}
}

func TestDirectDistillAndSuggestLinksCommitWithoutPendingReviews(t *testing.T) {
	var distillCalled, linksCalled bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/v1/llm/distill/th-direct":
			distillCalled = true
			_, _ = w.Write([]byte(`{"committed":2,"proposals":[{"proposal_id":"p1","status":"approved","result_doc":"mem-1"},{"proposal_id":"p2","status":"approved","result_doc":"mem-2"}]}`))
		case r.Method == "POST" && r.URL.Path == "/api/v1/llm/suggest-links/mem-1":
			linksCalled = true
			_, _ = w.Write([]byte(`{"links_added":1,"head_id":"mem-1@2#e1","proposals":[{"proposal_id":"pl1","kind":"link","link_kind":"related","status":"approved","result_doc":"mem-1"}]}`))
		case r.URL.Path == "/api/v1/proposals":
			_, _ = w.Write([]byte(`{"proposals":[{"proposal_id":"legacy","status":"pending","title":"mem-a --supplements--> mem-b"}]}`))
		case r.URL.Path == "/api/v1/working-memory":
			_, _ = w.Write([]byte(`{"day_key":"2027-01-01","source":"deterministic_brief","content":"## Focus\n- Direct commit enabled"}`))
		case r.URL.Path == "/api/v1/memories/mem-1/history":
			if linksCalled {
				_, _ = w.Write([]byte(`{"revisions":[{"id":"mem-1@2#e1","doc":"mem-1","revision":2,"eid":"e1","title":"Direct memory","body":"Grounded decision","status":"active","unit_type":"decision","visible":true},{"id":"mem-1@1#e1","doc":"mem-1","revision":1,"eid":"e1","title":"Direct memory","body":"Grounded decision","status":"active","unit_type":"decision","visible":true}]}`))
			} else {
				_, _ = w.Write([]byte(`{"revisions":[{"id":"mem-1@1#e1","doc":"mem-1","revision":1,"eid":"e1","title":"Direct memory","body":"Grounded decision","status":"active","unit_type":"decision","visible":true}]}`))
			}
		case r.URL.Path == "/api/v1/memories":
			_, _ = w.Write([]byte(`{"memories":[{"id":"mem-1@1#e1","doc":"mem-1","revision":1,"eid":"e1","title":"Direct memory","body":"Grounded decision","status":"active","unit_type":"decision","visible":true}]}`))
		case r.URL.Path == "/api/v1/threads/th-direct/steps":
			_, _ = w.Write([]byte(`{"verified":true,"total_steps":1,"filtered_steps":1,"steps":[{"artifact_id":"a1","kind":"message","role":"user","step":1,"body":"Hello"}]}`))
		case r.URL.Path == "/api/v1/threads":
			_, _ = w.Write([]byte(`{"threads":[{"thread_id":"th-direct","title":"Direct thread"}],"total":1}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(ts.Close)

	a := newApplication(ts.URL)
	a.online = true
	tt := ui.NewTester(a.view, 1280, 760)
	a.selectPage(pageHome)
	waitCondition(t, tt, func() bool { return a.wm.DayKey == "2027-01-01" })
	for _, txt := range tt.Texts() {
		if strings.Contains(strings.ToLower(txt), "review proposals") || strings.Contains(strings.ToLower(txt), "pending review") {
			t.Fatalf("Home rendered legacy proposal review banner: %q", txt)
		}
	}

	a.navigate(location{page: pageThreads, thread: &store.Thread{ThreadID: "th-direct", Title: "Direct thread"}})
	waitCondition(t, tt, func() bool { return a.threadVerified })
	if err := tt.Click("Distill"); err != nil {
		t.Fatal(err)
	}
	waitCondition(t, tt, func() bool { return distillCalled && a.noticeMsg != "" })
	if strings.Contains(strings.ToLower(a.noticeMsg), "review") || !strings.Contains(a.noticeMsg, "2 memories") {
		t.Fatalf("expected direct-commit Distill notice, got %q", a.noticeMsg)
	}

	mem := store.Memory{ID: "mem-1@1#e1", Doc: "mem-1", Revision: 1, EID: "e1", Title: "Direct memory", Body: "Grounded decision", Status: "active", UnitType: "decision", Visible: true}
	a.navigate(location{page: pageMemories, memory: &mem})
	waitCondition(t, tt, func() bool { return !a.memoryLoading && tt.HasText("Suggest links") })
	a.noticeMsg = ""
	if err := tt.Click("Suggest links"); err != nil {
		t.Fatal(err)
	}
	waitCondition(t, tt, func() bool { return linksCalled && a.noticeMsg != "" && !a.memoryLoading })
	if strings.Contains(strings.ToLower(a.noticeMsg), "review") || !strings.Contains(a.noticeMsg, "1 related memory") {
		t.Fatalf("expected direct-commit Suggest links notice, got %q", a.noticeMsg)
	}
	if a.selectedMemory == nil || a.selectedMemory.ID != "mem-1@2#e1" {
		t.Fatalf("expected selectedMemory to advance to new head revision mem-1@2#e1, got %+v", a.selectedMemory)
	}
}

func TestInstalledSkillDirectory(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"plain", "sample"} {
		if err := os.Mkdir(filepath.Join(root, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "sample", "SKILL.md"), []byte("# Test"), 0600); err != nil {
		t.Fatal(err)
	}
	if names, err := installedSkills(root); err != nil || !slices.Equal(names, []string{"sample"}) {
		t.Fatalf("skills: %v %v", names, err)
	}
}

func TestThreadDirectoryWithOlderRunningEngine(t *testing.T) {
	// The desktop attaches to a running engine, which may predate offset support.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		threads := make([]store.Thread, min(limit, 58))
		for i := range threads {
			threads[i].ThreadID = fmt.Sprintf("old-%d", i)
			threads[i].Title = fmt.Sprintf("Session %d", i+1)
		}
		json.NewEncoder(w).Encode(map[string]any{"threads": threads, "total": len(threads)})
	}))
	defer ts.Close()
	a := newApplication(ts.URL)
	tt := ui.NewTester(a.view, 1280, 720)
	a.selectPage(pageThreads)
	waitCondition(t, tt, func() bool { return len(a.threads) > 0 })
	if !slices.Contains(tt.Texts(), "58 total") {
		t.Fatalf("unexpected page: %v", tt.Texts())
	}
	if err := tt.Click("Next"); err != nil {
		t.Fatal(err)
	}
	waitCondition(t, tt, func() bool { return slices.Contains(tt.Texts(), "Session 21") })
}

func TestThreadPagerLargeDirectory(t *testing.T) {
	a := newApplication("")
	a.threadTotal = 3709
	tt := ui.NewTester(func(c *ui.Context) { a.threadPager(c, desktopPalette(true)) }, 716, 100)
	tt.Frame()
	for _, label := range []string{"8", "186", "Next"} {
		if r, ok := tt.Find(label); !ok || r.X+r.W > 716 {
			t.Errorf("unreachable %q in %v", label, tt.Texts())
		}
	}
	a.threadPage = 91
	tt.Frame()
	for _, label := range []string{"1", "91", "92", "93", "186", "Next"} {
		if r, ok := tt.Find(label); !ok || r.X+r.W > 716 {
			t.Errorf("unreachable %q in %v", label, tt.Texts())
		}
	}
}

func TestBespokeIconsAndEmbeddedDesktopEngineLifecycle(t *testing.T) {
	// 1. Verify tray template PNG (44x44) and Dock PNG (512x512) decode with real non-zero alpha pixels.
	for _, tc := range []struct {
		name string
		data []byte
		w, h int
	}{
		{"tray-icon.png", trayTemplateIconPNG(), 44, 44},
		{"dock-icon.png", dockIconPNG(), 512, 512},
	} {
		img, err := png.Decode(bytes.NewReader(tc.data))
		if err != nil {
			t.Fatalf("decode %s: %v", tc.name, err)
		}
		if img.Bounds().Dx() != tc.w || img.Bounds().Dy() != tc.h {
			t.Fatalf("%s size = %dx%d, want %dx%d", tc.name, img.Bounds().Dx(), img.Bounds().Dy(), tc.w, tc.h)
		}
		nonEmpty := 0
		for y := 0; y < tc.h; y++ {
			for x := 0; x < tc.w; x++ {
				_, _, _, a := img.At(x, y).RGBA()
				if a > 0 {
					nonEmpty++
				}
			}
		}
		if nonEmpty < 20 {
			t.Fatalf("%s appears blank (%d opaque pixels)", tc.name, nonEmpty)
		}
		if dir := os.Getenv("SMASHMEM_CAPTURE_DIR"); dir != "" {
			_ = os.MkdirAll(dir, 0o755)
			_ = os.WriteFile(filepath.Join(dir, tc.name), tc.data, 0o644)
		}
	}

	// 2. Verify bootOrAttach boots the embedded in-process engine standalone (no separate daemon needed) and shuts down cleanly.
	cfg := config.Default()
	cfg.HomeDir = t.TempDir()
	cfg.APIAddr = "127.0.0.1:0"
	cfg.PGPort = 15491
	cfg.Sources.WatchEnabled = false

	a := newApplication("http://127.0.0.1:1") // unreachable so it boots in-process
	tt := ui.NewTester(a.view, 1024, 700)
	a.bootOrAttach(cfg)
	tt.Frame()
	if !a.showBootScreen() {
		t.Fatal("expected boot loading screen while embedded kernel is starting")
	}
	waitCondition(t, tt, func() bool {
		if a.errMsg != "" {
			t.Fatalf("bootOrAttach error: %s", a.errMsg)
		}
		return a.online && a.embeddedMode && a.status.Status == "ok" && !a.showBootScreen()
	})
	a.shutdown()
}

func TestBootLoadingScreenLifecycle(t *testing.T) {
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/status":
			<-release
			_ = json.NewEncoder(w).Encode(statusPayload{
				Status: "ok",
				Stats:  store.Stats{MemoriesD: 12, HGArtifactsE: 40, SourcesM0: 8, Threads: 5},
			})
		case "/api/v1/jobs":
			_, _ = w.Write([]byte(`{"jobs":[]}`))
		case "/api/v1/working-memory":
			_ = json.NewEncoder(w).Encode(store.WorkingMemory{
				DayKey:  "2026-12-29",
				Source:  "manual",
				Content: "Ready workspace brief",
			})
		case "/api/v1/proposals":
			_, _ = w.Write([]byte(`{"proposals":[]}`))
		case "/api/v1/memories":
			_, _ = w.Write([]byte(`{"memories":[]}`))
		case "/api/v1/threads":
			_, _ = w.Write([]byte(`{"threads":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)

	a := newApplication(ts.URL)
	var shellShowingBoot []bool
	a.onBootChange = func(show bool) { shellShowingBoot = append(shellShowingBoot, show) }
	tt := ui.NewTester(a.view, 1280, 760)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})

	a.bootOrAttach(config.Default())
	waitCondition(t, tt, func() bool { return a.bootStep == 2 && a.showBootScreen() })
	if _, ok := tt.Find("Add memory"); ok {
		t.Fatal("empty Home workspace rendered before kernel and initial snapshot finished")
	}
	if !tt.HasText("Verifying provenance store…") {
		t.Fatalf("expected verifying status on boot screen, got %v", tt.Texts())
	}

	dir := os.Getenv("SMASHMEM_CAPTURE_DIR")
	tt.SetDark(false)
	tt.Frame()
	checkSurface(t, tt, "boot-light", false)
	savePNG(t, dir, "boot-loading-light.png", tt)

	tt.SetDark(true)
	tt.Frame()
	checkSurface(t, tt, "boot-dark", true)
	savePNG(t, dir, "boot-loading-dark.png", tt)

	close(release)
	waitCondition(t, tt, func() bool { return !a.showBootScreen() })
	if !tt.HasText("Ready workspace brief") || !tt.HasText("Add memory") {
		t.Fatalf("home did not enter with loaded snapshot: %v", tt.Texts())
	}
	if len(shellShowingBoot) < 2 || !shellShowingBoot[0] || shellShowingBoot[len(shellShowingBoot)-1] {
		t.Fatalf("unexpected boot visibility transitions: %v", shellShowingBoot)
	}

	// Verify failure state renders Retry + Continue offline cleanly.
	a.bootError = "postgres exited with status 1"
	tt.SetDark(false)
	tt.Frame()
	checkSurface(t, tt, "boot-error-light", false)
	savePNG(t, dir, "boot-error-light.png", tt)
	if !tt.HasText("Engine failed to start") || !tt.HasText("Retry") || !tt.HasText("Continue offline") {
		t.Fatalf("boot error UI incomplete: %v", tt.Texts())
	}
	if err := tt.Click("Continue offline"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if a.showBootScreen() {
		t.Fatal("Continue offline did not dismiss boot screen")
	}
}

func TestSMASH46DesktopFeatures(t *testing.T) {
	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srvPG.Stop)

	ctx := context.Background()
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	t.Cleanup(cleanup)

	s := store.New(pool, "desktop-s46")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	raw := []byte("[decision] Keep closure SQL read-only via smash_closure_reader.\n")
	if err := s.PG().PutSource(ctx, s.Scope(), "src-atif-demo", raw); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
		ID: "proj-atif-1", Source: "src-atif-demo", Start: 0, End: len(raw), Body: string(raw),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-s46", Title: "Closure SQL Read Only", Body: "Keep closure SQL read-only via smash_closure_reader.",
		UnitType: "decision", Labels: []string{"smash46"}, ProjectionID: "proj-atif-1",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertThread(ctx, store.Thread{
		ThreadID: "atif:parent-1", SourceKind: "atif", SourceID: "src-atif-demo", SessionID: "sess-atif-parent",
		Title: "Harbor ATIF parent trajectory", Workspace: "/projects/SmashMem", TurnCount: 3, ArtifactCount: 3,
	}); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.HomeDir = t.TempDir()
	cfg.Sources.AtifDir = "~/.harbor/trajectories"
	imp := importers.NewManager(s, cfg.Sources)
	llmSvc := llm.New(s, cfg.LLM)
	httpSrv := api.New(cfg, s, imp, llmSvc, "16.15")
	ts := httptest.NewServer(httpSrv.Handler())
	t.Cleanup(ts.Close)

	a := newApplication(ts.URL)
	tt := ui.NewTester(a.view, 1040, 680)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	a.refreshAll()
	waitCondition(t, tt, func() bool { return a.online })

	// 1. ATIF connector & Threads filter render cleanly in light & dark at 1040x680.
	a.selectPage(pageSettings)
	a.settingsTab = settingsConnectors
	a.connectorTab = "AI Tools"
	waitCondition(t, tt, func() bool { return a.cfgView.APIAddr != "" })
	for _, dark := range []bool{false, true} {
		tt.SetDark(dark)
		tt.SetSize(1040, 680)
		tt.Frame()
		checkSurface(t, tt, fmt.Sprintf("s46-connectors-dark=%v", dark), dark)
		if !tt.HasText("Harbor ATIF-v1.8") || !tt.HasText("ATIF JSON / Tree-JSONL") {
			t.Fatalf("dark=%v missing ATIF connector row: %v", dark, tt.Texts())
		}
	}

	a.selectPage(pageThreads)
	waitCondition(t, tt, func() bool { return len(a.threads) >= 1 })
	for _, dark := range []bool{false, true} {
		tt.SetDark(dark)
		tt.SetSize(1040, 680)
		tt.Frame()
		checkSurface(t, tt, fmt.Sprintf("s46-threads-dark=%v", dark), dark)
	}
	if err := tt.Click("All"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("ATIF") {
		t.Fatalf("missing ATIF filter option in Threads menu: %v", tt.Texts())
	}
	if err := tt.Click("ATIF"); err != nil {
		t.Fatal(err)
	}
	waitCondition(t, tt, func() bool { return a.threadFilter == "atif" && !a.threadLoading && len(a.threads) == 1 })
	if !tt.HasText("Harbor ATIF parent trajectory") {
		t.Fatalf("ATIF filter did not show seeded ATIF thread: %v", tt.Texts())
	}

	// 2. ReAct Inspector shows accessible badges and "Open subagent session" jump.
	a.navigate(location{page: pageGraph, graph: graphLocation{scope: "session", reactThread: "atif:parent-1"}})
	a.graphRequest++ // cancel in-flight fetch so synthetic fixture isn't overwritten
	a.graphLoading = false
	a.graphFailed = false
	a.reactGraph = store.ReActGraph{
		Mode: "session",
		Thread: store.Thread{
			ThreadID: "atif:parent-1", SourceKind: "atif", SessionID: "sess-atif-parent",
			Title: "Harbor ATIF parent trajectory", Workspace: "/projects/SmashMem",
		},
		TotalSteps:  3,
		WindowStart: 1,
		WindowEnd:   3,
		Stats:       store.ReActStats{Artifacts: 3, Hyperedges: 1, Inactive: 1, Delegations: 1},
		Nodes: []store.ReActNode{
			{
				ID: "A:meta", ArtifactID: "meta", Kind: "message", Step: 1, Title: "System Preamble",
				Body: "Control plane note", IsMeta: true, Retained: false, RetentionReason: "control_plane_meta",
			},
			{
				ID: "A:rewound", ArtifactID: "rewound", Kind: "tool_call", Step: 2, Title: "bash",
				ToolName: "bash", Body: `{"cmd":"rm -rf tmp"}`, BranchState: "inactive", Retained: false, RetentionReason: "rewound_branch",
			},
			{
				ID: "A:deleg", ArtifactID: "deleg", Kind: "tool_call", Step: 3, Title: "delegate",
				ToolName: "delegate", Body: `{"task":"verify leaf"}`, ChildSessionID: "sess-atif-child", Retained: true, RetentionReason: "action_evidence",
			},
		},
	}
	a.reactSelectedID = "A:rewound"
	for _, dark := range []bool{false, true} {
		tt.SetDark(dark)
		tt.SetSize(1040, 680)
		tt.Frame()
		checkSurface(t, tt, fmt.Sprintf("s46-react-rewound-dark=%v", dark), dark)
		if !tt.HasText("Rewound branch") {
			t.Fatalf("dark=%v missing 'Rewound branch' text badge: %v", dark, tt.Texts())
		}
	}
	a.graphDetailed = true
	tt.Frame()
	if !tt.HasText("Rewound branch") || !tt.HasText("Control-plane meta") || !tt.HasText("Subagent") {
		t.Fatalf("detailed ReAct cards missing provenance text badges: %v", tt.Texts())
	}
	a.graphDetailed = false

	a.reactSelectedID = "A:deleg"
	tt.Frame()
	if !tt.HasText("Subagent") || !tt.HasText("Open subagent session") {
		t.Fatalf("missing subagent badge/button: %v", tt.Texts())
	}
	if err := tt.Click("Open subagent session"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if got := a.graphLocation().reactThread; got != "sess-atif-child" {
		t.Fatalf("Open subagent session navigated to %q, want %q", got, "sess-atif-child")
	}

	// 3. Closure SQL runner executes valid SQL and rejects unsafe comma-join SQL cleanly.
	a.selectPage(pageAPI)
	waitCondition(t, tt, func() bool { return len(a.endpoints) >= 20 })
	a.closureSQLInput = "SELECT doc_id, revision, eid, left(body, 60) AS preview FROM v_active_d LIMIT 5"
	tt.Frame()
	if err := tt.Click("Run SQL"); err != nil {
		t.Fatal(err)
	}
	waitCondition(t, tt, func() bool { return !a.closureSQLRunning && (a.closureSQLOutput != "" || a.closureSQLError != "") })
	if a.closureSQLError != "" {
		t.Fatalf("valid Closure SQL failed: %s", a.closureSQLError)
	}
	if !strings.Contains(a.closureSQLOutput, "mem-s46") || !tt.HasText("Read-only result") || !tt.HasText("REPEATABLE READ READ ONLY · smash_closure_reader") {
		t.Fatalf("unexpected Closure SQL output: %q texts=%v", a.closureSQLOutput, tt.Texts())
	}
	for _, dark := range []bool{false, true} {
		tt.SetDark(dark)
		tt.Frame()
		checkSurface(t, tt, fmt.Sprintf("s46-closure-sql-ok-dark=%v", dark), dark)
	}

	a.closureSQLInput = "SELECT * FROM v_active_d, pm_entries LIMIT 1"
	tt.Frame()
	if err := tt.Click("Run SQL"); err != nil {
		t.Fatal(err)
	}
	waitCondition(t, tt, func() bool { return !a.closureSQLRunning && (a.closureSQLOutput != "" || a.closureSQLError != "") })
	if a.closureSQLError == "" || !strings.Contains(a.closureSQLError, "HTTP 400") || !tt.HasText("Rejected") {
		t.Fatalf("unsafe comma-join SQL should return HTTP 400 rejection, got err=%q out=%q", a.closureSQLError, a.closureSQLOutput)
	}
	for _, dark := range []bool{false, true} {
		tt.SetDark(dark)
		tt.Frame()
		checkSurface(t, tt, fmt.Sprintf("s46-closure-sql-err-dark=%v", dark), dark)
	}
}

func TestInlineSkillsRenderAsToolStrips(t *testing.T) {
	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srvPG.Stop)

	ctx := context.Background()
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	t.Cleanup(cleanup)

	s := store.New(pool, "desktop-inline-skills")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	step1Body := "Redesign the session graph with /sunbeam"
	step2Body := "<inline_skills>\nThe following inline skill contents are already loaded. Do not load them again unless the user asks to inspect the source file.\n\n<skill name=\"sunbeam\" location=\"/Users/dev/.agents/skills/sunbeam/SKILL.md\">\nReferences are relative to /Users/dev/.agents/skills/sunbeam.\n\n# Sunbeam\n\nINLINE_SKILL_BODY_MARKER_SUNBEAM\nWarm ink on a light ground, one yellow.\n</skill>\n</inline_skills>"
	step3Body := "<skill name=\"impeccable\" location=\"/Users/dev/.agents/skills/impeccable/SKILL.md\">\n# Impeccable\n\nINLINE_SKILL_BODY_MARKER_IMPECCABLE\nVerify both themes at 1040x680.\n</skill>\n\nAlso check light and dark contrast."
	step4Body := "<skill>\n<name>codex-review</name>\n<path>/Users/dev/.codex/skills/codex-review/SKILL.md</path>\nINLINE_SKILL_BODY_MARKER_CODEX\n</skill>"
	step5Body := "Updated graph layout and verified both themes."

	line1 := `{"type":"message","id":"u1","message":{"role":"user","content":"Redesign the session graph with /sunbeam"}}` + "\n"
	line2 := `{"type":"custom_message","id":"m2","customType":"inline-skill","display":true,"content":"<inline_skills>sunbeam</inline_skills>"}` + "\n"
	line3 := "[user step=3] " + strings.ReplaceAll(step3Body, "\n", " ") + "\n"
	line4 := "[user step=4] " + strings.ReplaceAll(step4Body, "\n", " ") + "\n"
	line5 := "[assistant step=5] " + step5Body + "\n"
	raw := []byte(line1 + line2 + line3 + line4 + line5)
	if err := s.PG().PutSource(ctx, s.Scope(), "src-inline-demo", raw); err != nil {
		t.Fatal(err)
	}

	lines := []string{line1, line2, line3, line4, line5}
	bodies := []string{step1Body, step2Body, step3Body, step4Body, step5Body}
	isMetas := []bool{false, true, false, true, false}
	off := 0
	for i := range lines {
		next := off + len(lines[i])
		pid := fmt.Sprintf("proj-inline-%d", i+1)
		aid := fmt.Sprintf("art-inline-%d", i+1)
		if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
			ID: pid, Source: "src-inline-demo", Start: off, End: next, Body: lines[i], IsMeta: isMetas[i],
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.PG().PutArtifact(ctx, s.Scope(), "sess-inline-demo", pgstore.HGArtifact{
			ID: aid, Kind: pgstore.HGMessage, Step: i + 1, Body: bodies[i], ProjectionID: pid,
		}); err != nil {
			t.Fatal(err)
		}
		off = next
	}
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), "sess-inline-demo", pgstore.Hyperedge{
		ID: "he-inline-1", Step: 5, Vis: []string{"art-inline-1", "art-inline-3"}, Out: []string{"art-inline-5"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertThread(ctx, store.Thread{
		ThreadID: "pi:inline-demo", SourceKind: "pi", SourceID: "src-inline-demo", SessionID: "sess-inline-demo",
		Title:     `<skill name="impeccable" location="/Users/dev/.agents/skills/impeccable…`,
		Workspace: "/projects/SmashMem", TurnCount: 5, ArtifactCount: 5,
	}); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.HomeDir = t.TempDir()
	imp := importers.NewManager(s, cfg.Sources)
	llmSvc := llm.New(s, cfg.LLM)
	httpSrv := api.New(cfg, s, imp, llmSvc, "16.15")
	ts := httptest.NewServer(httpSrv.Handler())
	t.Cleanup(ts.Close)

	a := newApplication(ts.URL)
	tt := ui.NewTester(a.view, 1180, 740)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	tt.SetDark(false)
	a.refreshAll()
	waitCondition(t, tt, func() bool { return a.online })

	captureDir := os.Getenv("SMASHMEM_CAPTURE_DIR")

	// Open Threads directory and verify legacy `<skill name="impeccable"...` title is cleaned.
	a.selectPage(pageThreads)
	waitCondition(t, tt, func() bool { return len(a.threads) == 1 })
	savePNG(t, captureDir, "inline-skills-threads-list.png", tt)
	if tt.HasText(`<skill name="impeccable"`) {
		t.Errorf("raw <skill XML leaked into thread directory title: %v", tt.Texts())
	}

	// Open the conversation.
	th := a.threads[0]
	a.navigate(location{page: pageThreads, thread: &th})
	waitCondition(t, tt, func() bool { return a.threadVerified && len(a.threadSteps) == 5 })
	tt.SetDark(false)
	tt.Frame()
	savePNG(t, captureDir, "inline-skills-conversation-light.png", tt)
	tt.SetDark(true)
	tt.Frame()
	savePNG(t, captureDir, "inline-skills-conversation-dark.png", tt)
	tt.SetDark(false)
	tt.Frame()

	// 1. Inline skills must NOT render as plain messages or leak collapsed skill bodies / XML tags.
	if tt.HasText("<inline_skills>") || tt.HasText("INLINE_SKILL_BODY_MARKER_SUNBEAM") || tt.HasText("INLINE_SKILL_BODY_MARKER_IMPECCABLE") || tt.HasText("INLINE_SKILL_BODY_MARKER_CODEX") {
		t.Fatalf("inline skill raw XML or body rendered directly as message while collapsed: %v", tt.Texts())
	}
	// Counts: 3 actual messages (step 1 user, step 3 trailing user prompt, step 5 assistant) and 3 inline skills counted as tools.
	if !tt.HasText("3 msgs") || !tt.HasText("3 tools") || !tt.HasText("Tools (3)") {
		t.Fatalf("expected 3 msgs and 3 tools badges, got texts=%v", tt.Texts())
	}
	// User's actual prompt from combined step 3 must still render as a message!
	if !tt.HasText("Also check light and dark contrast.") {
		t.Fatalf("combined step lost user prompt text: %v", tt.Texts())
	}
	// Tool-like strips must show skill label and skill names.
	for _, want := range []string{"skill", "sunbeam", "impeccable", "codex-review"} {
		found := false
		for _, txt := range tt.Texts() {
			if strings.Contains(txt, want) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("missing %q in collapsed inline skill tool strips: %v", want, tt.Texts())
		}
	}

	// 2. Clicking an inline skill tool strip expands its content, and clicking again collapses it.
	var sunbeamRow string
	for _, txt := range tt.Texts() {
		if strings.HasPrefix(txt, "sunbeam · ") {
			sunbeamRow = txt
			break
		}
	}
	if sunbeamRow == "" {
		t.Fatalf("could not find sunbeam skill summary row in %v", tt.Texts())
	}
	if err := tt.Click(sunbeamRow); err != nil {
		t.Fatalf("click sunbeam strip: %v", err)
	}
	tt.Frame()
	savePNG(t, captureDir, "inline-skills-expanded-light.png", tt)
	foundExpanded := false
	for _, txt := range tt.Texts() {
		if strings.Contains(txt, "INLINE_SKILL_BODY_MARKER_SUNBEAM") {
			foundExpanded = true
			break
		}
	}
	if !foundExpanded {
		t.Fatalf("expanding sunbeam inline skill strip did not reveal skill content: %v", tt.Texts())
	}

	// 3. Toggling Tools hides inline skill strips while preserving real conversation messages.
	if err := tt.Click("Tools (3)"); err != nil {
		t.Fatalf("click Tools toggle: %v", err)
	}
	tt.Frame()
	if !tt.HasText("Tools hidden") {
		t.Fatalf("expected Tools hidden button label: %v", tt.Texts())
	}
	for _, txt := range tt.Texts() {
		if strings.Contains(txt, "INLINE_SKILL_BODY_MARKER_SUNBEAM") || strings.Contains(txt, "codex-review") {
			t.Fatalf("inline skill remained visible when Tools hidden: %q", txt)
		}
	}
	if !tt.HasText("Redesign the session graph with /sunbeam") || !tt.HasText("Also check light and dark contrast.") || !tt.HasText("Updated graph layout and verified both themes.") {
		t.Fatalf("hiding tools hid real user/assistant messages: %v", tt.Texts())
	}

	// 4. Session ReAct Graph classifies pure inline skill nodes as tool_call ("skill"), not "Message".
	a.openReActSession("session", "pi:inline-demo", 0)
	waitCondition(t, tt, func() bool { return !a.graphLoading && len(a.reactGraph.Nodes) >= 5 })
	a.graphDetailed = true
	tt.Frame()
	savePNG(t, captureDir, "inline-skills-react-graph-light.png", tt)
	for _, nd := range a.reactGraph.Nodes {
		if nd.ArtifactID == "art-inline-2" || nd.ArtifactID == "art-inline-4" {
			if nd.Kind != "tool_call" || nd.ToolName != "skill" {
				t.Fatalf("expected inline skill node %s to be Kind=tool_call ToolName=skill, got Kind=%q ToolName=%q Title=%q", nd.ArtifactID, nd.Kind, nd.ToolName, nd.Title)
			}
		}
	}
	for _, dark := range []bool{false, true} {
		tt.SetDark(dark)
		for _, sz := range [][2]int{{1040, 680}, {1280, 760}} {
			tt.SetSize(sz[0], sz[1])
			tt.Frame()
			checkSurface(t, tt, fmt.Sprintf("inline-skills-react-dark=%v-%dx%d", dark, sz[0], sz[1]), dark)
		}
	}
}

func TestLibraryAndArtifactsNamingAndContextualRendering(t *testing.T) {
	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srvPG.Stop)

	ctx := context.Background()
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	t.Cleanup(cleanup)

	s := store.New(pool, "desktop-naming-ui")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	// Seed an agy subagent thread (legacy UUID title + superseded unsuffixed base source)
	// alongside a pi session with tool_call / tool_return / conclusion steps.
	agyUUID := "cb6e2249-a6c9-494a-adfc-30b39181bad2"
	_ = s.PG().PutSource(ctx, s.Scope(), "src-agy-"+agyUUID, []byte("superseded v1"))
	agyHead := "src-agy-" + agyUUID + "-474b44ae"
	agyRaw := []byte("agy subagent transcript")
	if err := s.PG().PutSource(ctx, s.Scope(), agyHead, agyRaw); err != nil {
		t.Fatal(err)
	}
	for i, step := range []struct {
		kind pgstore.HGKind
		body string
	}{
		{pgstore.HGMessage, "Audit closure SQL least-privilege isolation across all 34 gate cells"},
		{pgstore.HGToolCall, `run_command {"CommandLine":"cd /Users/dev/SmashMem && go test -race ./internal/store"}`},
		{pgstore.HGToolReturn, "Command exited with code 0.\n\nCommand output:\nok github.com/pi-dal/smashmem/internal/store 1.4s"},
	} {
		pid := fmt.Sprintf("proj-agy-ui-%d", i+1)
		aid := fmt.Sprintf("art-agy-ui-%d", i+1)
		_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: pid, Source: agyHead, Start: 0, End: len(agyRaw), Body: string(agyRaw)})
		_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-agy-ui", pgstore.HGArtifact{ID: aid, Kind: step.kind, Step: i + 1, Body: step.body, ProjectionID: pid})
	}
	_ = s.PG().AppendHyperedge(ctx, s.Scope(), "sess-agy-ui", pgstore.Hyperedge{
		ID: "he-agy-ui-2", Step: 2, Out: []string{"art-agy-ui-2"},
		FnEdges: []pgstore.FnEdge{{CallID: "art-agy-ui-2", ReturnID: "art-agy-ui-3"}},
	})
	_ = s.UpsertThread(ctx, store.Thread{
		ThreadID: "agy:" + agyUUID, SourceKind: "agy", SourceID: agyHead, SessionID: "sess-agy-ui",
		Title: agyUUID, Workspace: "/Users/dev/SmashMem", TurnCount: 3, ArtifactCount: 3,
		UpdatedAt: time.Now().Add(-2 * time.Minute),
		Metadata:  map[string]any{"agent_name": "verifier"},
	})

	piSrc := "src-pi-ui-demo-99887766"
	piRaw := []byte("pi transcript")
	_ = s.PG().PutSource(ctx, s.Scope(), piSrc, piRaw)
	for i, step := range []struct {
		kind pgstore.HGKind
		body string
	}{
		{pgstore.HGToolCall, `edit_file {"Edits":[{"Replacement":"clean","Target":"raw"}],"Path":"/Users/dev/SmashMem/cmd/smashmem-desktop/view_library.go"}`},
		{pgstore.HGToolReturn, "Applied 2 edits (2 replacements) in /Users/dev/SmashMem/cmd/smashmem-desktop/view_library.go (+14/-3 lines)."},
		{pgstore.HGMessage, "Refined Library and Artifacts labels for multi-agent sessions."},
	} {
		pid := fmt.Sprintf("proj-pi-ui-%d", i+1)
		aid := fmt.Sprintf("art-pi-ui-%d", i+1)
		_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: pid, Source: piSrc, Start: 0, End: len(piRaw), Body: string(piRaw)})
		_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-pi-ui", pgstore.HGArtifact{ID: aid, Kind: step.kind, Step: i + 1, Body: step.body, ProjectionID: pid})
	}
	_ = s.PG().AppendHyperedge(ctx, s.Scope(), "sess-pi-ui", pgstore.Hyperedge{
		ID: "he-pi-ui-1", Step: 1, Out: []string{"art-pi-ui-1"},
		FnEdges: []pgstore.FnEdge{{CallID: "art-pi-ui-1", ReturnID: "art-pi-ui-2"}},
	})
	_ = s.UpsertThread(ctx, store.Thread{
		ThreadID: "pi:ui-1", SourceKind: "pi", SourceID: piSrc, SessionID: "sess-pi-ui",
		Title: "Polish Library & Artifacts naming", Workspace: "/Users/dev/SmashMem", TurnCount: 3, ArtifactCount: 3,
		UpdatedAt: time.Now().Add(-1 * time.Minute),
	})

	cfg := config.Default()
	cfg.HomeDir = t.TempDir()
	imp := importers.NewManager(s, cfg.Sources)
	llmSvc := llm.New(s, cfg.LLM)
	httpSrv := api.New(cfg, s, imp, llmSvc, "16.15")
	ts := httptest.NewServer(httpSrv.Handler())
	t.Cleanup(ts.Close)

	a := newApplication(ts.URL)
	tt := ui.NewTester(a.view, 1220, 760)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	tt.SetDark(false)
	a.refreshAll()
	waitCondition(t, tt, func() bool { return a.online })

	captureDir := os.Getenv("SMASHMEM_CAPTURE_DIR")

	// 1. Library (M0) view: no raw UUIDs, no superseded orphan src-agy-*, rich workspace/@verifier subtitles.
	a.selectPage(pageLibrary)
	waitCondition(t, tt, func() bool { return len(a.collection) == 2 && tt.HasText("View in graph") })
	savePNG(t, captureDir, "naming-library-light.png", tt)
	if tt.HasText(agyUUID) || tt.HasText("src-agy-"+agyUUID) {
		t.Fatalf("Library UI leaked raw UUID or superseded source ID: %v", tt.Texts())
	}
	foundVerifierTitle := false
	for _, txt := range tt.Texts() {
		if strings.Contains(txt, "@verifier") && strings.Contains(txt, "Audit closure SQL") {
			foundVerifierTitle = true
			break
		}
	}
	if !foundVerifierTitle {
		t.Fatalf("Library UI missing @verifier brief title: %v", tt.Texts())
	}
	for _, dark := range []bool{false, true} {
		tt.SetDark(dark)
		tt.SetSize(1040, 680)
		tt.Frame()
		checkSurface(t, tt, fmt.Sprintf("naming-library-dark=%v", dark), dark)
	}
	tt.SetDark(false)
	tt.SetSize(1220, 760)

	// 2. Artifacts (E) view: structured tool targets & clean outputs, zero raw JSON or Command exited boilerplate.
	a.selectPage(pageArtifacts)
	waitCondition(t, tt, func() bool { return len(a.collection) == 6 && tt.HasText("View in graph") })
	tt.Frame()
	savePNG(t, captureDir, "naming-artifacts-light.png", tt)
	tt.SetDark(true)
	tt.Frame()
	savePNG(t, captureDir, "naming-artifacts-dark.png", tt)
	for _, txt := range tt.Texts() {
		if strings.Contains(txt, `{"Edits"`) || strings.Contains(txt, `{"CommandLine"`) || strings.HasPrefix(txt, "Command exited with code 0") {
			t.Fatalf("Artifacts UI leaked raw JSON or Command exited boilerplate: %q", txt)
		}
	}
	for _, dark := range []bool{false, true} {
		tt.SetDark(dark)
		tt.SetSize(1040, 680)
		tt.Frame()
		checkSurface(t, tt, fmt.Sprintf("naming-artifacts-dark=%v", dark), dark)
	}
}

type stagedTestEngine struct {
	started chan func(int, string)
	release chan struct{}
}

func (e *stagedTestEngine) CloseWithProgress(onStage func(step int, stage string)) {
	if onStage != nil {
		onStage(0, "Stopping HTTP/MCP & sync workers…")
	}
	e.started <- onStage
	<-e.release
	if onStage != nil {
		onStage(3, "Engine stopped")
	}
}

func TestShutdownLoadingScreenLifecycle(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/status":
			_ = json.NewEncoder(w).Encode(statusPayload{
				Status: "ok",
				Stats:  store.Stats{MemoriesD: 12, HGArtifactsE: 40, SourcesM0: 8, Threads: 5},
			})
		case "/api/v1/jobs":
			_, _ = w.Write([]byte(`{"jobs":[]}`))
		case "/api/v1/working-memory":
			_ = json.NewEncoder(w).Encode(store.WorkingMemory{
				DayKey:  "2026-12-30",
				Source:  "manual",
				Content: "Ready workspace brief",
			})
		case "/api/v1/proposals":
			_, _ = w.Write([]byte(`{"proposals":[]}`))
		case "/api/v1/memories":
			_, _ = w.Write([]byte(`{"memories":[]}`))
		case "/api/v1/threads":
			_, _ = w.Write([]byte(`{"threads":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)

	a := newApplication(ts.URL)
	a.slowShutdownAfter = 1500 * time.Millisecond
	var stageTransitions []bool
	a.onBootChange = func(show bool) { stageTransitions = append(stageTransitions, show) }

	tt := ui.NewTester(a.view, 1280, 760)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})

	a.bootOrAttach(config.Default())
	waitCondition(t, tt, func() bool { return !a.showStageScreen() && tt.HasText("Ready workspace brief") })

	eng := &stagedTestEngine{
		started: make(chan func(int, string), 1),
		release: make(chan struct{}),
	}
	a.daemonMu.Lock()
	a.embedded = eng
	a.embeddedMode = true
	a.daemonMu.Unlock()

	completed := make(chan struct{}, 1)
	forced := 0
	a.beginShutdown(
		func() { completed <- struct{}{} },
		func() { forced++ },
	)

	var report func(int, string)
	select {
	case report = <-eng.started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for async engine shutdown to start")
	}

	waitCondition(t, tt, func() bool {
		return a.showStageScreen() && tt.HasText("Closing workspace & local engine")
	})
	if _, ok := tt.Find("Add memory"); ok {
		t.Fatal("workspace remained interactive after beginShutdown")
	}
	if len(stageTransitions) == 0 || !stageTransitions[len(stageTransitions)-1] {
		t.Fatalf("expected onBootChange(true) when entering shutdown screen, got %v", stageTransitions)
	}

	// Late boot completion must never dismiss the shutdown screen.
	a.booting = true
	a.finishBoot()
	tt.Frame()
	if !a.showStageScreen() || !stageTransitions[len(stageTransitions)-1] {
		t.Fatal("late finishBoot dismissed active shutdown stage screen")
	}

	// Advance through watcher & PostgreSQL flush stages and verify visual surfaces in Light & Dark.
	report(1, "Stopping session watchers…")
	waitCondition(t, tt, func() bool { return tt.HasText("Stopping session watchers…") })

	report(2, "Flushing PostgreSQL 16 & provenance store…")
	waitCondition(t, tt, func() bool { return tt.HasText("Flushing PostgreSQL 16 & provenance store…") })
	if tt.HasText("Quit immediately") {
		t.Fatal("Quit immediately appeared before slowShutdownAfter threshold elapsed")
	}

	dir := os.Getenv("SMASHMEM_CAPTURE_DIR")
	for _, size := range [][2]int{{1280, 760}, {1040, 680}} {
		tt.SetSize(size[0], size[1])
		tt.SetDark(false)
		tt.Frame()
		checkSurface(t, tt, fmt.Sprintf("shutdown-light-%dx%d", size[0], size[1]), false)
		if size[0] == 1280 {
			savePNG(t, dir, "shutdown-loading-light.png", tt)
		}

		tt.SetDark(true)
		tt.Frame()
		checkSurface(t, tt, fmt.Sprintf("shutdown-dark-%dx%d", size[0], size[1]), true)
		if size[0] == 1280 {
			savePNG(t, dir, "shutdown-loading-dark.png", tt)
		}
	}

	// Slow teardown surfaces calm "Quit immediately" escape hatch without blocking completion.
	waitCondition(t, tt, func() bool { return tt.HasText("Quit immediately") })
	tt.SetSize(1280, 760)
	tt.SetDark(false)
	tt.Frame()
	checkSurface(t, tt, "shutdown-slow-light", false)
	savePNG(t, dir, "shutdown-slow-light.png", tt)
	tt.SetDark(true)
	tt.Frame()
	checkSurface(t, tt, "shutdown-slow-dark", true)
	savePNG(t, dir, "shutdown-slow-dark.png", tt)

	if err := tt.Click("Quit immediately"); err != nil {
		t.Fatalf("Click Quit immediately: %v", err)
	}
	if forced != 1 {
		t.Fatalf("expected Quit immediately to invoke force exit callback once, got %d", forced)
	}

	close(eng.release)
	select {
	case <-completed:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for shutdown completion callback")
	}
	if !a.isShutdownDone() {
		t.Fatal("expected isShutdownDone() == true after engine teardown completes")
	}
}

func TestDesktopAIModelsUsageAndLimits(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SMASHMEM_HOME", home)
	t.Setenv("SMASHMEM_MAGPIE_BIN", "/nonexistent-magpie-bin")

	if v, err := parseTokenLimitShorthand("500k"); err != nil || v != 500_000 {
		t.Fatalf("parseTokenLimitShorthand(500k) = (%d, %v), want 500000", v, err)
	}
	if v, err := parseTokenLimitShorthand("1.5m"); err != nil || v != 1_500_000 {
		t.Fatalf("parseTokenLimitShorthand(1.5m) = (%d, %v), want 1500000", v, err)
	}

	mockMP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{
						"id":             "auto/gpt-5.4-mini",
						"display_name":   "GPT-5.4 mini",
						"owned_by":       "codex",
						"context_window": 272000,
						"pricing": map[string]any{
							"prompt":     "0.000001",
							"completion": "0.000004",
						},
					},
				},
			})
		case "/v1/magpie/usage":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"period":      r.URL.Query().Get("period"),
				"since":       "2027-01-01T00:00:00-08:00",
				"calls":       392,
				"input":       320000,
				"output":      125000,
				"cache_read":  1680000,
				"cache_write": 15000,
				"reasoning":   32000,
				"agents": []map[string]any{
					{
						"id":         "pi",
						"name":       "Pi",
						"calls":      210,
						"input":      100000,
						"output":     50000,
						"cache_read": 1500000,
						"cost":       3.10,
					},
					{
						"id":         "OpenAI",
						"name":       "Codex",
						"calls":      140,
						"input":      100000,
						"output":     30000,
						"cache_read": 150000,
						"cost":       1.20,
					},
					{
						"id":         "SmashMem",
						"name":       "SmashMem",
						"calls":      42,
						"input":      120000,
						"output":     45000,
						"cache_read": 30000,
						"reasoning":  32000,
						"cost":       0.30,
					},
				},
			})
		case "/v1/magpie/quotas":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data": []map[string]any{
					{
						"provider":     "codex",
						"name":         "ChatGPT",
						"kind":         "subscription",
						"plan":         "plus",
						"lastServedAt": "2027-01-01T16:30:00Z",
						"windows": []map[string]any{
							{"name": "5 hours", "used": 64, "remaining": 36, "resetsAt": "2027-01-01T21:00:00Z"},
						},
					},
					{
						"provider": "qoder",
						"name":     "Qoder",
						"kind":     "plan",
						"windows": []map[string]any{
							{"name": "Credits", "used": 100, "remaining": 0},
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(mockMP.Close)

	port := strings.TrimPrefix(mockMP.URL, "http://127.0.0.1:")
	gwPath := filepath.Join(home, "gateway.json")
	if err := os.WriteFile(gwPath, []byte(`{"addr":"[::]:`+port+`","version":"0.1.6649"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SMASHMEM_MAGPIE_GATEWAY", gwPath)

	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srvPG.Stop)
	ctx := context.Background()
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)

	s := store.New(pool, "desktop-usage-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	_ = s.RecordLLMUsage(ctx, store.LLMUsageEntry{
		TaskKind:        "distill",
		Provider:        "magpie",
		Model:           "auto/gpt-5.4-mini",
		Status:          "ok",
		InputTokens:     90000,
		OutputTokens:    30000,
		CacheReadTokens: 27000,
		ReasoningTokens: 22000,
		CostUSD:         0.21,
		Priced:          true,
	})
	_ = s.RecordLLMUsage(ctx, store.LLMUsageEntry{
		TaskKind:        "links",
		Provider:        "magpie",
		Model:           "auto/gpt-5.4-mini",
		Status:          "ok",
		InputTokens:     30000,
		OutputTokens:    15000,
		CacheReadTokens: 3000,
		ReasoningTokens: 10000,
		CostUSD:         0.09,
		Priced:          true,
	})
	_, _ = s.RecordAgentHit(ctx, store.AgentHitInput{
		Agent:        "pi",
		Transport:    "gateway",
		Action:       "smash_recall",
		Outcome:      "empty",
		PayloadBytes: 0,
	})
	_, _ = s.RecordAgentHit(ctx, store.AgentHitInput{
		Agent:        "claude",
		Transport:    "gateway",
		Action:       "smash_recall",
		Outcome:      "empty",
		PayloadBytes: 0,
	})
	_, _ = s.RecordAgentHit(ctx, store.AgentHitInput{
		Agent:        "codex",
		Transport:    "gateway",
		Action:       "smash_recall",
		Outcome:      "hit",
		MatchedDocs:  []string{"mem-1"},
		PayloadBytes: 420,
	})

	cfg := config.Default()
	cfg.HomeDir = home
	cfg.LLM = config.LLMConfig{
		Enabled:  true,
		Provider: "magpie",
		BaseURL:  mockMP.URL + "/v1",
		APIKey:   "magpie",
		Model:    "auto/gpt-5.4-mini",
	}
	imp := importers.NewManager(s, cfg.Sources)
	llmSvc := llm.New(s, cfg.LLM)
	httpSrv := api.New(cfg, s, imp, llmSvc, "16.16")
	ts := httptest.NewServer(httpSrv.Handler())
	t.Cleanup(ts.Close)

	a := newApplication(ts.URL)
	a.skillRoot = t.TempDir()
	tt := ui.NewTester(a.view, 1040, 680)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	a.refreshAll()
	waitCondition(t, tt, func() bool { return a.online })

	a.settingsTab = settingsAIModels
	a.selectPage(pageSettings)
	// AI Models is now clean and uncluttered, offering a 1-click jump into Settings > Usage & Limits.
	waitCondition(t, tt, func() bool {
		return tt.HasText("Magpie Gateway") && tt.HasText("Usage & Limits") && !tt.HasText("CACHE READ")
	})
	captureDir := os.Getenv("SMASHMEM_CAPTURE_DIR")
	tt.SetDark(false)
	tt.SetSize(1280, 800)
	tt.Frame()
	savePNG(t, captureDir, "ai-models-slim-light.png", tt)

	if err := tt.Click("Usage & Limits"); err != nil {
		t.Fatalf("Click Usage & Limits from AI Models: %v", err)
	}
	if a.settingsTab != settingsUsage {
		t.Fatalf("expected navigation to settingsUsage, got %q", a.settingsTab)
	}
	waitCondition(t, tt, func() bool {
		return tt.HasText("Usage & Limits") &&
			tt.HasText("TOKENS") &&
			tt.HasText("CACHE READ") &&
			tt.HasText("REASONING") &&
			tt.HasText("CALLS") &&
			tt.HasText("ChatGPT") &&
			tt.HasText("Pi") &&
			tt.HasText("Distill")
	})
	if tt.HasText("Qoder") {
		t.Fatalf("unrelated subscription Qoder must NOT be displayed when active model owned_by=codex")
	}

	// Check both light & dark themes at standard 1280x800 and minimum 1040x680 viewports on dedicated Usage & Limits tab.
	for _, dark := range []bool{false, true} {
		tt.SetDark(dark)
		tt.SetSize(1280, 800)
		tt.Frame()
		checkSurface(t, tt, fmt.Sprintf("usage-tab-1280-dark-%v", dark), dark)
		if dark {
			savePNG(t, captureDir, "usage-tab-magpie-dark.png", tt)
		} else {
			savePNG(t, captureDir, "usage-tab-magpie-light.png", tt)
		}
		tt.SetSize(1040, 680)
		tt.Frame()
		checkSurface(t, tt, fmt.Sprintf("usage-tab-1040-dark-%v", dark), dark)
	}
	tt.SetDark(false)

	// Switch view period to 5h and back to Today.
	if err := tt.Click("5h"); err != nil {
		t.Fatalf("Click 5h: %v", err)
	}
	waitCondition(t, tt, func() bool { return a.llmUsagePeriod == "5h" && a.llmUsage.Period == "5h" })
	if err := tt.Click("Today"); err != nil {
		t.Fatalf("Click Today: %v", err)
	}
	waitCondition(t, tt, func() bool { return a.llmUsagePeriod == "today" && a.llmUsage.Period == "today" })

	// Open inline budget editor on SmashMem Budget card, set daily 100k token limit + 80% stop-loss, and save.
	if err := tt.Click("Edit limit"); err != nil {
		t.Fatalf("Click Edit limit: %v", err)
	}
	tt.Frame()
	if err := tt.Click("Daily"); err != nil {
		t.Fatalf("Click Daily: %v", err)
	}
	a.llmLimitTokensIn = "100k"
	a.llmLimitCostIn = "1.50"
	a.llmLimitStopPctIn = "80"
	tt.Frame()
	if err := tt.Click("Save Limits"); err != nil {
		t.Fatalf("Click Save Limits: %v", err)
	}
	waitCondition(t, tt, func() bool {
		return a.llmUsage.Budget.Tripped && tt.HasText("Auto-memory paused")
	})
	if a.cfgView.LLM.Limits.MaxTokens != 100_000 || a.cfgView.LLM.Limits.StopAtWindowPct != 80 {
		t.Fatalf("saved limits mismatch: %+v", a.cfgView.LLM.Limits)
	}
	tt.Frame()
	savePNG(t, captureDir, "usage-tab-paused-compact-light.png", tt)

	// Switch provider to unpriced OpenAI-Compatible: subscription card disappears and inline editor shows Token limit only.
	a.llmProvider = "openai"
	a.llmBaseInput = "http://127.0.0.1:11434/v1"
	a.llmUsage.Quotas = nil
	a.llmUsage.Budget.PricedAvailable = false
	a.llmLimitEditOpen = true
	tt.SetSize(1280, 800)
	tt.Frame()
	if tt.HasText("ChatGPT") {
		t.Fatalf("subscription card must be hidden when provider has no matched subscription")
	}
	if !tt.HasText("Token limit only (unpriced endpoint)") {
		t.Fatalf("expected unpriced USD limit hint on Usage & Limits tab, texts=%v", tt.Texts())
	}
	checkSurface(t, tt, "usage-tab-openai-unpriced-light", false)
	savePNG(t, captureDir, "usage-tab-openai-unpriced-light.png", tt)
}

func TestReviewFix10DesktopOffSkipsHiddenDraftValidationAndTabSync(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SMASHMEM_HOME", home)
	t.Setenv("SMASHMEM_MAGPIE_BIN", "/nonexistent-magpie-bin")

	if _, err := parseTokenLimitShorthand("NaN"); err == nil {
		t.Fatal("expected parseTokenLimitShorthand(NaN) to error")
	}
	if _, err := parseTokenLimitShorthand("Inf"); err == nil {
		t.Fatal("expected parseTokenLimitShorthand(Inf) to error")
	}

	unpricedSrv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(unpricedSrv.Close)

	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srvPG.Stop)
	ctx := context.Background()
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	s := store.New(pool, "fix10-desktop")
	_ = s.Migrate(ctx)

	cfg := config.Default()
	cfg.HomeDir = home
	cfg.LLM = config.LLMConfig{
		Enabled:  true,
		Provider: "openai",
		BaseURL:  unpricedSrv.URL + "/v1",
		APIKey:   "sk-direct",
		Model:    "qwen2.5:14b",
		Limits:   config.LLMLimitsConfig{Enabled: true, Window: "day", MaxTokens: 50000},
	}
	httpSrv := api.New(cfg, s, importers.NewManager(s, cfg.Sources), llm.New(s, cfg.LLM), "16.16")
	ts := httptest.NewServer(httpSrv.Handler())
	t.Cleanup(ts.Close)

	a := newApplication(ts.URL)
	a.skillRoot = t.TempDir()
	tt := ui.NewTester(a.view, 1040, 680)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	a.refreshAll()
	waitCondition(t, tt, func() bool { return a.online })

	a.settingsTab = settingsAIModels
	a.selectPage(pageSettings)
	// 1. Entering Settings when OpenAI-Compatible is active should automatically select the OpenAI-Compatible tab!
	waitCondition(t, tt, func() bool {
		return a.aiModelTab == "OpenAI-Compatible" && tt.HasText("Usage & Limits")
	})

	// 2. Navigate to dedicated Usage & Limits tab, open Edit limit, put invalid draft text in Token limit,
	// click "Off" and click "Save Limits": hidden draft input must NOT block turning Periodic cap Off!
	a.settingsTab = settingsUsage
	a.llmLimitEditOpen = true
	a.llmLimitTokensIn = "not-a-number"
	tt.Frame()
	if err := tt.Click("Off"); err != nil {
		t.Fatalf("Click Off: %v", err)
	}
	if err := tt.Click("Save Limits"); err != nil {
		t.Fatalf("Click Save Limits: %v", err)
	}
	waitCondition(t, tt, func() bool {
		return !a.cfgView.LLM.Limits.PeriodicActive() && a.llmLimitErr == ""
	})
}
