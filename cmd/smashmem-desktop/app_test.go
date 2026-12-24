package main

import (
	"bytes"
	"context"
	"image/png"
	"net/http/httptest"
	"os"
	"path/filepath"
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

func TestDesktopAppAllPagesAndThreeLayerGraph(t *testing.T) {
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
	line1 := "[user step=1] Build SmashMem with a three-layer extensible graph and 1:1 Nowledge Mem UI.\n"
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
		ID: "art-pi-1", Kind: pgstore.HGMessage, Step: 1, Body: "Build SmashMem with a three-layer extensible graph and 1:1 Nowledge Mem UI.", ProjectionID: "proj-pi-demo-1",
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
	})
	_ = s.UpsertThread(ctx, store.Thread{
		ThreadID: "pi:demo-1", SourceKind: "pi", SourceID: "src-pi-demo", SessionID: "sess-pi-demo",
		Title: "Build SmashMem 3-Layer Graph", Workspace: "/Users/pi-dal/Developer/SmashMem", TurnCount: 4, ArtifactCount: 4,
	})
	m2, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-rr", Title: "REPEATABLE READ Closure Snapshot", Body: "Run closure reproof inside a single REPEATABLE READ transaction.",
		UnitType: "decision", Labels: []string{"smash", "postgres"}, ProjectionID: "proj-pi-demo-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	m1, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-arch", Title: "SmashMem Three-Layer Extensible Graph", Body: "Decouple immutable M0/E/D from pluggable overlays and analyzers.",
		UnitType: "decision", Labels: []string{"smash", "graph"}, ProjectionID: "proj-pi-demo-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = s.LinkMemories(ctx, m1.Doc, pgstore.Requires, m2.Doc)
	_ = s.UpsertOverlayNode(ctx, store.OverlayNode{
		OverlayID: "entities", NodeID: "ent-pgstore", Label: "SMASH/pgstore", NodeType: "component", AnchorLayer: "D", AnchorID: m2.Doc,
	})

	cfg := config.Default()
	imp := importers.NewManager(s, cfg.Sources)
	llmSvc := llm.New(s, cfg.LLM)
	_, _ = llmSvc.RefreshWorkingMemory(ctx, "")
	httpSrv := api.New(cfg, s, imp, llmSvc, "16.15")
	ts := httptest.NewServer(httpSrv.Handler())
	t.Cleanup(ts.Close)

	a := newApplication(ts.URL)
	tt := ui.NewTester(a.view, 1280, 760)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	tt.SetDark(true)
	a.refreshAll()

	waitCondition(t, tt, func() bool {
		return a.online && len(a.graphData.Nodes) >= 4
	})

	captureDir := os.Getenv("SMASHMEM_CAPTURE_DIR")
	tt.Frame()
	savePNG(t, captureDir, "01-graph-layered-dark.png", tt)

	// Capture Light mode as well
	tt.SetDark(false)
	tt.Frame()
	savePNG(t, captureDir, "01b-graph-layered-light.png", tt)
	tt.SetDark(true)
	tt.Frame()

	// Switch to Force Network view on Three-Layer Graph
	a.graphMode = "force"
	tt.Frame()
	tt.Advance(150 * time.Millisecond)
	tt.Frame()
	savePNG(t, captureDir, "02-graph-force-dark.png", tt)

	// Trigger Backtrace analyzer
	a.graphMode = "layered"
	a.runAnalyzer("backtrace", "D:mem-arch")
	waitCondition(t, tt, func() bool { return a.analysisResult != nil && len(a.highlightNodes) >= 3 })
	tt.Frame()
	savePNG(t, captureDir, "03-graph-backtrace-dark.png", tt)

	// Navigate through all remaining Nowledge Mem 1:1 pages (Dark mode)
	pages := []struct {
		name  string
		ready func() bool
		shot  string
	}{
		{pageHome, func() bool { return a.wm.Content != "" }, "04-home-dark.png"},
		{pageMemories, func() bool { return len(a.memories) >= 2 }, "05-memories-dark.png"},
		{pageThreads, func() bool { return len(a.threads) >= 1 && len(a.threadSteps) >= 4 }, "06-threads-dark.png"},
		{pageGuard, func() bool { return true }, "07-guard-dark.png"},
		{pageAPI, func() bool { return len(a.endpoints) >= 20 }, "08-api-dark.png"},
		{pageSettings, func() bool { return a.cfgView.APIAddr != "" }, "09-settings-connectors-dark.png"},
	}
	for _, pg := range pages {
		a.selectPage(pg.name)
		waitCondition(t, tt, pg.ready)
		tt.Frame()
		savePNG(t, captureDir, pg.shot, tt)
	}

	// Capture Settings > AI Models & Settings > Sync
	a.selectPage(pageSettings)
	a.settingsTab = settingsAIModels
	tt.Frame()
	savePNG(t, captureDir, "09b-settings-ai-models-magpie.png", tt)
	a.settingsTab = settingsSync
	tt.Frame()
	savePNG(t, captureDir, "09c-settings-sync.png", tt)

	// Capture floating Search ⌘K modal
	a.searchOpen = true
	a.runGlobalSearch()
	waitCondition(t, tt, func() bool { return len(a.searchResults) >= 1 })
	tt.Frame()
	savePNG(t, captureDir, "10-search-modal-dark.png", tt)
	a.searchOpen = false

	// Verify API Inspector live Try-It execution
	a.selectPage(pageAPI)
	a.sendAPIInspectorRequest()
	waitCondition(t, tt, func() bool { return a.apiResponse != "" })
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
	waitCondition(t, tt, func() bool {
		if a.errMsg != "" {
			t.Fatalf("bootOrAttach error: %s", a.errMsg)
		}
		return a.online && a.embeddedMode && a.status.Status == "ok"
	})
	a.shutdown()
}
