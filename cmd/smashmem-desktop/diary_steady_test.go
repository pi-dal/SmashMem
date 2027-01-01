package main

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components/gesture"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestDiaryGraphInPlaceAndSameLengthMutationsInvalidateState(t *testing.T) {
	a := newApplication("")
	a.page = pageGraph
	a.history[a.historyIndex].graph = graphLocation{scope: "diary"}

	a.graphData = store.ThreeLayerGraph{
		Layers: []string{"D"},
		Counts: map[string]int{"D": 6},
		Nodes: []store.GraphNode{
			{ID: "D:hub-a", RawID: "hub-a", Layer: "D", SubKind: "decision", Label: "Initial Hub Alpha", Subtitle: "rev 1", Status: "visible", Properties: map[string]any{"anchor": "hub-a@1#e1"}},
			{ID: "D:a-1", RawID: "a-1", Layer: "D", SubKind: "fact", Label: "Alpha Leaf 1", Status: "visible"},
			{ID: "D:a-2", RawID: "a-2", Layer: "D", SubKind: "fact", Label: "Alpha Leaf 2", Status: "visible"},
			{ID: "D:hub-b", RawID: "hub-b", Layer: "D", SubKind: "insight", Label: "初始簇 Beta", Subtitle: "rev 1", Status: "visible", Properties: map[string]any{"anchor": "hub-b@1#e1"}},
			{ID: "D:b-1", RawID: "b-1", Layer: "D", SubKind: "fact", Label: "Beta 子节点 1", Status: "visible"},
			{ID: "D:b-2", RawID: "b-2", Layer: "D", SubKind: "fact", Label: "Beta 子节点 2", Status: "visible"},
		},
		Edges: []store.GraphEdge{
			{Source: "D:a-1", Target: "D:hub-a", Kind: "supplements", Origin: "authored"},
			{Source: "D:a-2", Target: "D:hub-a", Kind: "supplements", Origin: "authored"},
			{Source: "D:b-1", Target: "D:hub-b", Kind: "supplements", Origin: "authored"},
			{Source: "D:b-2", Target: "D:hub-b", Kind: "supplements", Origin: "authored"},
		},
	}

	tt := ui.NewTester(a.view, 1040, 680)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	tt.Advance(16 * time.Millisecond)
	tt.Frame()

	if a.diaryState.ClusterCount() != 2 {
		t.Fatalf("expected 2 initial clusters, got %d", a.diaryState.ClusterCount())
	}
	if tt.HasText("--- inferred") {
		t.Fatalf("did not expect inferred legend before inferred edge exists")
	}

	// 1. In-place content mutation (Label + Subtitle, mixed Chinese/English) on same backing array.
	a.graphData.Nodes[0].Label = "混合语言架构决策 · Bilingual Hub"
	a.graphData.Nodes[0].Subtitle = "rev 2 原地更新"
	tt.Advance(16 * time.Millisecond)
	tt.Frame()

	idxA, ok := a.diaryState.nodeIndex["D:hub-a"]
	if !ok {
		t.Fatal("missing D:hub-a in nodeIndex")
	}
	if got := a.diaryState.nodes[idxA].label; got != "混合语言架构决策 · Bilingual Hub" {
		t.Fatalf("in-place Label mutation not reflected in simNode: got %q", got)
	}
	foundUpdatedCluster := false
	for _, cl := range a.diaryState.Clusters() {
		if cl.HubID == "D:hub-a" && cl.Label == "混合语言架构决策 · Bilingual Hub" {
			foundUpdatedCluster = true
		}
	}
	if !foundUpdatedCluster {
		t.Fatalf("in-place hub Label mutation not reflected in cluster summary: %+v", a.diaryState.Clusters())
	}
	if !tt.HasText("混合语言架构决策 · Bilingual Hub") {
		t.Fatalf("in-place Label mutation missing from rendered UI texts: %v", tt.Texts())
	}

	// 2. In-place edge metadata (Origin + PropagatesClosure) and node cluster_key mutation.
	a.graphData.Edges[0].Origin = "inferred"
	a.graphData.Edges[0].PropagatesClosure = true
	tt.Advance(16 * time.Millisecond)
	tt.Frame()

	if a.diaryState.edges[0].origin != "inferred" || !a.diaryState.edges[0].propagatesClosure {
		t.Fatalf("in-place edge Origin/PropagatesClosure mutation not reflected: %+v", a.diaryState.edges[0])
	}
	if !tt.HasText("--- inferred") {
		t.Fatalf("expected '--- inferred' legend after in-place Origin mutation: %v", tt.Texts())
	}

	for i := range a.graphData.Nodes {
		a.graphData.Nodes[i].Properties = map[string]any{
			"cluster_key": []string{"SMASH 核心", "Sunbeam 桌面", "Benchmarks"}[i%3],
		}
	}
	tt.Advance(16 * time.Millisecond)
	tt.Frame()
	if got := a.diaryState.ClusterCount(); got != 3 {
		t.Fatalf("in-place cluster_key mutation did not recluster to 3 groups: got %d", got)
	}

	// 3. Same-length slice replacement with distinct IDs and degree distribution.
	a.graphData.Nodes = []store.GraphNode{
		{ID: "D:new-root", RawID: "new-root", Layer: "D", SubKind: "decision", Label: "New Root 节点", Status: "visible"},
		{ID: "D:new-1", RawID: "new-1", Layer: "D", SubKind: "fact", Label: "New Leaf 1", Status: "visible"},
		{ID: "D:new-2", RawID: "new-2", Layer: "D", SubKind: "fact", Label: "New Leaf 2", Status: "visible"},
		{ID: "D:new-3", RawID: "new-3", Layer: "D", SubKind: "fact", Label: "New Leaf 3", Status: "visible"},
		{ID: "D:new-4", RawID: "new-4", Layer: "D", SubKind: "fact", Label: "New Leaf 4", Status: "visible"},
		{ID: "D:new-iso", RawID: "new-iso", Layer: "D", SubKind: "fact", Label: "孤立节点 Solo", Status: "visible"},
	}
	a.graphData.Edges = []store.GraphEdge{
		{Source: "D:new-1", Target: "D:new-root", Kind: "requires", Origin: "authored", PropagatesClosure: true},
		{Source: "D:new-2", Target: "D:new-root", Kind: "requires", Origin: "authored", PropagatesClosure: true},
		{Source: "D:new-3", Target: "D:new-root", Kind: "requires", Origin: "authored", PropagatesClosure: true},
		{Source: "D:new-4", Target: "D:new-root", Kind: "requires", Origin: "authored", PropagatesClosure: true},
	}
	tt.Advance(16 * time.Millisecond)
	tt.Frame()

	if _, stale := a.diaryState.nodeIndex["D:hub-a"]; stale {
		t.Fatal("same-length replacement retained stale D:hub-a in nodeIndex")
	}
	newRootIdx, ok := a.diaryState.nodeIndex["D:new-root"]
	if !ok || a.diaryState.nodes[newRootIdx].degree != 4 {
		t.Fatalf("same-length replacement did not rebuild D:new-root degree=4: ok=%v node=%+v", ok, a.diaryState.nodes)
	}
	if !tt.HasText("4\u00A0links") {
		t.Fatalf("inspector row did not reflect updated 4 links degree: %v", tt.Texts())
	}
}

func TestDiaryGraphViewportCameraMotionThemeAndHitTestInvariants(t *testing.T) {
	a := newApplication("")
	a.page = pageGraph
	a.history[a.historyIndex].graph = graphLocation{scope: "diary"}

	// Mixed Chinese/English clustered network (>10 nodes so zoom/pan/3D/drag/spotlight all engage).
	titles := []string{
		"SMASH 闭包验证 Closure", "Write Guard 写入守卫", "Sunbeam 主题配色",
		"M0 原始字节锚点", "E 执行超图轨迹", "D 跨会话记忆条目",
		"PostgreSQL 快照隔离", "窄窗口自适应布局", "中英混排排版回退",
		"离线工作台保证", "增量图谱二阶段加载", "三维星座透视投影",
	}
	for i, title := range titles {
		id := fmt.Sprintf("D:n%02d", i)
		a.graphData.Nodes = append(a.graphData.Nodes, store.GraphNode{
			ID: id, RawID: fmt.Sprintf("n%02d", i), Layer: "D",
			SubKind: []string{"decision", "fact", "procedure", "insight"}[i%4],
			Label:   title, Subtitle: "rev 1 · 合成夹具", Status: "visible",
			Properties: map[string]any{"anchor": fmt.Sprintf("n%02d@1#e1", i)},
		})
		if i > 0 && i != 6 {
			hub := 0
			if i > 6 {
				hub = 6
			}
			a.graphData.Edges = append(a.graphData.Edges, store.GraphEdge{
				Source: id, Target: fmt.Sprintf("D:n%02d", hub),
				Kind: "requires", Origin: "authored", PropagatesClosure: true,
			})
		}
	}
	a.graphData.Counts = map[string]int{"D": len(a.graphData.Nodes)}

	// Start at minimum supported narrow window 1040x680.
	captureDir := os.Getenv("SMASHMEM_CAPTURE_DIR")
	tt := ui.NewTester(a.view, 1040, 680)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	tt.Advance(16 * time.Millisecond)
	tt.Frame()
	checkSurface(t, tt, "steady-narrow-light", false)
	savePNG(t, captureDir, "narrow-1040x680-bilingual-2d-light.png", tt)

	// Consecutive steady frames must render byte-for-byte identical output.
	snap1 := bytes.Clone(tt.Image().Pix)
	tt.Advance(16 * time.Millisecond)
	tt.Frame()
	snap2 := bytes.Clone(tt.Image().Pix)
	if !bytes.Equal(snap1, snap2) {
		t.Fatal("steady frames altered rendered pixel output when nothing changed")
	}

	// 1. Theme switch (Light <-> Dark) invalidates node/cluster/edge palette and passes surface check.
	s := &a.diaryState.clusterGraphState
	lightFill := s.nodes[0].fillColor
	tt.SetDark(true)
	tt.Frame()
	checkSurface(t, tt, "steady-narrow-dark", true)
	savePNG(t, captureDir, "narrow-1040x680-bilingual-2d-dark.png", tt)
	if s.nodes[0].fillColor == lightFill && s.nodes[0].labelColor == desktopPalette(false).Ink {
		t.Fatal("dark theme toggle did not update graph node styling")
	}
	if bytes.Equal(snap1, tt.Image().Pix) {
		t.Fatal("dark theme toggle did not change rendered frame")
	}
	tt.SetDark(false)
	tt.Frame()

	// 2. Selection & analyzer spotlight highlighting + inspector connections.
	a.inspectNode("D:n00")
	tt.Frame()
	if !s.nodes[0].selected || !s.nodes[1].highlighted || !s.nodes[6].dimmed {
		t.Fatalf("selection spotlight mismatch: n0.sel=%v n1.hl=%v n6.dim=%v",
			s.nodes[0].selected, s.nodes[1].highlighted, s.nodes[6].dimmed)
	}
	if !tt.HasText("Connections (5)") {
		t.Fatalf("inspector missing selected node connections count: %v", tt.Texts())
	}
	a.analysisResult = &store.AnalysisResult{
		Analyzer:       "backtrace",
		Summary:        "Verified provenance chain",
		HighlightNodes: []string{"D:n00", "D:n06"},
	}
	tt.Frame()
	if !s.nodes[6].highlighted || s.nodes[1].highlighted || !tt.HasText("Backtrace") {
		t.Fatalf("backtrace highlight override failed: n6.hl=%v n1.hl=%v", s.nodes[6].highlighted, s.nodes[1].highlighted)
	}
	a.analysisResult = nil
	a.inspectNode("")
	tt.Frame()

	// 3. Zoom & immediate hitTest accuracy.
	// Pick an outer node away from canvas center so zoom & pan move its screen coordinates significantly.
	targetIdx := 5
	origPt := s.screenPts[targetIdx]
	s.ZoomBy(1.45)
	expectedZoomPt := s.projectPoint(s.nodes[targetIdx].x, s.nodes[targetIdx].y, s.nodes[targetIdx].z)
	if hit := s.hitTest(expectedZoomPt.sx, expectedZoomPt.sy); hit != targetIdx {
		t.Fatalf("hitTest immediately after ZoomBy missed target %d at (%.1f,%.1f): got %d",
			targetIdx, expectedZoomPt.sx, expectedZoomPt.sy, hit)
	}
	tt.Advance(16 * time.Millisecond)
	tt.Frame()
	if math.Hypot(s.screenPts[targetIdx].sx-origPt.sx, s.screenPts[targetIdx].sy-origPt.sy) < 2.0 {
		t.Fatalf("ZoomBy did not move outer node screenPts: before=%+v after=%+v", origPt, s.screenPts[targetIdx])
	}

	// 4. Pan via gesture.Navigation & immediate hover/hitTest update.
	beforePanPt := s.screenPts[targetIdx]
	panDX, panDY := float32(96), float32(-54)
	newX := float32(beforePanPt.sx) + panDX
	newY := float32(beforePanPt.sy) + panDY
	s.handleNavigate(gesture.Event{
		Kind: gesture.Pan,
		DX:   panDX,
		DY:   panDY,
		X:    newX,
		Y:    newY,
	})
	if gotHover := s.Hovered(); gotHover != s.nodes[targetIdx].id {
		t.Fatalf("handleNavigate(Pan) did not immediately hitTest panned node: got %q, want %q",
			gotHover, s.nodes[targetIdx].id)
	}
	tt.Advance(16 * time.Millisecond)
	tt.Frame()

	// 5. Canvas resize (1040x680 -> 1280x760) updates viewport dimensions, screenPts, and hitTest.
	prevW := s.width
	ttWide := ui.NewTester(a.view, 1280, 760)
	ttWide.SetPreferences(ui.Preferences{ReduceMotion: false})
	ttWide.Advance(16 * time.Millisecond)
	ttWide.Frame()
	if s.width <= prevW {
		t.Fatalf("expected wider canvas after resize to 1280x760: prevW=%.1f now=%.1f", prevW, s.width)
	}
	resizedPt := s.screenPts[targetIdx]
	if hit := s.hitTest(resizedPt.sx, resizedPt.sy); hit != targetIdx {
		t.Fatalf("hitTest after canvas resize missed target %d: got %d", targetIdx, hit)
	}

	// 6. 2D Node drag + post-drag layout simulation motion updates positions & screenPts.
	dragIdx := 1
	startScreen := s.screenPts[dragIdx]
	destSX, destSY := startScreen.sx+110, startScreen.sy+75
	s.handleInput(ui.InputEvent{Kind: ui.InputPointerDown, Button: 0, Clicks: 1, X: float32(startScreen.sx), Y: float32(startScreen.sy)}, a.inspectNode, a.dig)
	s.handleInput(ui.InputEvent{Kind: ui.InputPointerMove, X: float32(destSX), Y: float32(destSY)}, a.inspectNode, a.dig)
	if !s.nodes[dragIdx].pinned || s.settled {
		t.Fatalf("dragging node should pin it and un-settle simulation: pinned=%v settled=%v", s.nodes[dragIdx].pinned, s.settled)
	}
	if hit := s.hitTest(destSX, destSY); hit != dragIdx {
		t.Fatalf("hitTest during node drag missed dragged node at (%.1f,%.1f): got %d", destSX, destSY, hit)
	}
	draggedWorldX, draggedWorldY := s.nodes[dragIdx].x, s.nodes[dragIdx].y
	s.handleInput(ui.InputEvent{Kind: ui.InputPointerUp, Button: 0, Clicks: 1, X: float32(destSX), Y: float32(destSY)}, a.inspectNode, a.dig)
	if s.nodes[dragIdx].pinned {
		t.Fatal("pointer up after drag did not unpin node")
	}
	// Advance frames with ReduceMotion=false: spring force pulls unpinned dragged leaf back toward hub,
	// and screenPts must track the layout motion.
	for range 4 {
		ttWide.Advance(16 * time.Millisecond)
		ttWide.Frame()
	}
	if math.Hypot(s.nodes[dragIdx].x-draggedWorldX, s.nodes[dragIdx].y-draggedWorldY) < 0.5 {
		t.Fatalf("expected active force simulation motion after drag release: world stayed at (%.2f,%.2f)", s.nodes[dragIdx].x, s.nodes[dragIdx].y)
	}
	expectedMovedPt := s.projectPoint(s.nodes[dragIdx].x, s.nodes[dragIdx].y, s.nodes[dragIdx].z)
	if math.Hypot(s.screenPts[dragIdx].sx-expectedMovedPt.sx, s.screenPts[dragIdx].sy-expectedMovedPt.sy) > 1e-6 {
		t.Fatalf("screenPts out of sync with layout motion: got %+v want %+v", s.screenPts[dragIdx], expectedMovedPt)
	}

	// 7. 2D -> 3D switch & 3D orbit rotation invalidates projection and depth hitTest.
	ttWide.SetPreferences(ui.Preferences{ReduceMotion: true})
	if err := ttWide.Click("3D"); err != nil {
		t.Fatalf("click 3D: %v", err)
	}
	ttWide.Advance(16 * time.Millisecond)
	ttWide.Frame()
	if !a.graph3D || !s.is3D {
		t.Fatal("3D toggle did not activate 3D state")
	}
	checkSurface(t, ttWide, "steady-wide-3d-light", false)
	savePNG(t, captureDir, "wide-1280x760-bilingual-3d-light.png", ttWide)
	ttWide.SetDark(true)
	ttWide.Frame()
	checkSurface(t, ttWide, "steady-wide-3d-dark", true)
	savePNG(t, captureDir, "wide-1280x760-bilingual-3d-dark.png", ttWide)

	yawBefore := s.yaw
	ptBeforeOrbit := s.screenPts[0]
	// Drag on empty corner (8, 8) to orbit in 3D.
	s.handleInput(ui.InputEvent{Kind: ui.InputPointerDown, Button: 0, Clicks: 1, X: 8, Y: 8}, a.inspectNode, a.dig)
	s.handleInput(ui.InputEvent{Kind: ui.InputPointerMove, X: 88, Y: 48}, a.inspectNode, a.dig)
	s.handleInput(ui.InputEvent{Kind: ui.InputPointerUp, Button: 0, Clicks: 1, X: 88, Y: 48}, a.inspectNode, a.dig)
	ttWide.Advance(16 * time.Millisecond)
	ttWide.Frame()
	if s.yaw == yawBefore {
		t.Fatalf("3D orbit drag did not change yaw: stayed at %.4f", s.yaw)
	}
	if s.screenPts[0] == ptBeforeOrbit {
		t.Fatalf("3D orbit drag did not update screenPts[0]: stayed at %+v", ptBeforeOrbit)
	}
	// Front-most node at screenPts[0] must be hit by 3D hitTest, and when zoomed out
	// so cluster neighbors overlap within hit radius in 3D, hitTest picks the front-most camZ node.
	hit3D := s.hitTest(s.screenPts[0].sx, s.screenPts[0].sy)
	if hit3D < 0 {
		t.Fatalf("3D hitTest after orbit missed node at screenPts[0] %+v", s.screenPts[0])
	}
	s.ZoomBy(0.25)
	ttWide.Advance(16 * time.Millisecond)
	ttWide.Frame()
	p0, p1 := s.screenPts[0], s.screenPts[1]
	if math.Hypot(p0.sx-p1.sx, p0.sy-p1.sy) < 10.0 && math.Abs(p0.camZ-p1.camZ) > 2.0 {
		mx, my := (p0.sx+p1.sx)/2, (p0.sy+p1.sy)/2
		gotHit := s.hitTest(mx, my)
		if gotHit < 0 || s.screenPts[gotHit].camZ > min(p0.camZ, p1.camZ)+1.0 {
			t.Fatalf("3D overlapping hitTest picked deeper node %d (camZ=%.1f) over front (%.1f, %.1f)",
				gotHit, s.screenPts[max(0, gotHit)].camZ, p0.camZ, p1.camZ)
		}
	}

	if err := ttWide.Click("2D"); err != nil {
		t.Fatalf("click 2D: %v", err)
	}
	ttWide.Advance(16 * time.Millisecond)
	ttWide.Frame()
	if a.graph3D || s.is3D || s.screenPts[0].camZ != 0 {
		t.Fatalf("switching back to 2D left 3D projection active: is3D=%v camZ=%.2f", s.is3D, s.screenPts[0].camZ)
	}
}

func TestDiaryGraphLayerCacheMatchesDirectPaintAt1xAndRetina2x(t *testing.T) {
	buildFixture := func() store.ThreeLayerGraph {
		return store.ThreeLayerGraph{
			Layers: []string{"D"},
			Counts: map[string]int{"D": 10},
			Nodes: []store.GraphNode{
				{ID: "D:h0", RawID: "h0", Layer: "D", SubKind: "decision", Label: "SMASH 闭包内核 Kernel", Status: "visible"},
				{ID: "D:a1", RawID: "a1", Layer: "D", SubKind: "fact", Label: "REPEATABLE READ 快照", Status: "visible"},
				{ID: "D:a2", RawID: "a2", Layer: "D", SubKind: "procedure", Label: "Write Guard 边界检查", Status: "visible"},
				{ID: "D:a3", RawID: "a3", Layer: "D", SubKind: "insight", Label: "M0 字节偏移溯源", Status: "visible"},
				{ID: "D:a4", RawID: "a4", Layer: "D", SubKind: "fact", Label: "E 执行超图节点", Status: "visible"},
				{ID: "D:h1", RawID: "h1", Layer: "D", SubKind: "decision", Label: "Sunbeam 桌面视觉", Status: "visible"},
				{ID: "D:b1", RawID: "b1", Layer: "D", SubKind: "fact", Label: "Fraunces 标题排版", Status: "visible"},
				{ID: "D:b2", RawID: "b2", Layer: "D", SubKind: "fact", Label: "IBM Plex Sans 正文", Status: "visible"},
				{ID: "D:b3", RawID: "b3", Layer: "D", SubKind: "insight", Label: "中英混排脚本回退", Status: "visible"},
				{ID: "D:iso", RawID: "iso", Layer: "D", SubKind: "fact", Label: "独立观察记录 Solo", Status: "visible"},
			},
			Edges: []store.GraphEdge{
				{Source: "D:a1", Target: "D:h0", Kind: "requires", Origin: "authored", PropagatesClosure: true},
				{Source: "D:a2", Target: "D:h0", Kind: "requires", Origin: "authored", PropagatesClosure: true},
				{Source: "D:a3", Target: "D:h0", Kind: "supplements", Origin: "inferred"},
				{Source: "D:a4", Target: "D:h0", Kind: "supplements", Origin: "inferred"},
				{Source: "D:b1", Target: "D:h1", Kind: "supplements", Origin: "authored"},
				{Source: "D:b2", Target: "D:h1", Kind: "supplements", Origin: "authored"},
				{Source: "D:b3", Target: "D:h1", Kind: "supplements", Origin: "inferred"},
				{Source: "D:h0", Target: "D:h1", Kind: "related", Origin: "inferred"},
			},
		}
	}

	for _, scale := range []float32{1, 2} {
		for _, dark := range []bool{false, true} {
			for _, is3D := range []bool{false, true} {
				name := fmt.Sprintf("scale=%.0fx/dark=%v/3d=%v", scale, dark, is3D)
				t.Run(name, func(t *testing.T) {
					g := buildFixture()
					route := graphLocation{scope: "diary"}
					highlights := map[string]bool{"D:h0": true, "D:a1": true, "D:h1": true}

					var cachedState, directState clusterGraphState
					ttCached := ui.NewTester(func(c *ui.Context) {
						p := desktopPalette(c.Theme().Dark)
						cachedState.sync(c, p, route, g, "D:h0", highlights, is3D, c.Theme().Dark, false)
						cachedState.hovered = 5
						styleGraphStage(ui.Box(c).Fill(), p, is3D).Children(func() {
							ui.Box(c).Fill().Draw(func(pt *ui.Painter, r ui.Rect) {
								cachedState.draw(pt, r, p)
							})
						})
					}, 680, 520)
					ttDirect := ui.NewTester(func(c *ui.Context) {
						p := desktopPalette(c.Theme().Dark)
						directState.sync(c, p, route, g, "D:h0", highlights, is3D, c.Theme().Dark, false)
						directState.hovered = 5
						styleGraphStage(ui.Box(c).Fill(), p, is3D).Children(func() {
							ui.Box(c).Fill().Draw(func(pt *ui.Painter, r ui.Rect) {
								directState.drawDirect(pt, r, p)
							})
						})
					}, 680, 520)

					for _, tt := range []*ui.Tester{ttCached, ttDirect} {
						tt.SetPreferences(ui.Preferences{ReduceMotion: true})
						tt.SetDark(dark)
						tt.SetScale(scale)
						tt.Advance(16 * time.Millisecond)
						tt.Frame()
						// Second frame exercises cached layer blit path on ttCached.
						tt.Advance(16 * time.Millisecond)
						tt.Frame()
					}

					imCached := ttCached.Image()
					imDirect := ttDirect.Image()
					if imCached.Bounds() != imDirect.Bounds() {
						t.Fatalf("bounds mismatch: cached=%v direct=%v", imCached.Bounds(), imDirect.Bounds())
					}
					// Compositing a retained layer rounds premultiplied 8-bit channels once more (<=2 LSB).
					maxDiff := 0
					outlierPixels := 0
					firstAt := ""
					w := imCached.Bounds().Dx()
					for i := 0; i < len(imCached.Pix); i += 4 {
						pixelOut := false
						for ch := 0; ch < 4; ch++ {
							d := int(imCached.Pix[i+ch]) - int(imDirect.Pix[i+ch])
							if d < 0 {
								d = -d
							}
							if d > maxDiff {
								maxDiff = d
							}
							if d > 2 {
								pixelOut = true
							}
						}
						if pixelOut {
							if outlierPixels < 5 {
								px := i / 4
								firstAt += fmt.Sprintf(" (%d,%d):cached=%v!=direct=%v", px%w, px/w, imCached.Pix[i:i+4], imDirect.Pix[i:i+4])
							}
							outlierPixels++
						}
					}
					maxAllowedOutliers := 0
					maxAllowedChannelDiff := 2
					if scale > 1 {
						// At 2x Retina, transformed RichText skips JoinsGlyphs merging on
						// adjacent glyph edges, differing by <=12/255 on at most a couple pixels out of 1.4M.
						maxAllowedOutliers = 4
						maxAllowedChannelDiff = 12
					}
					if outlierPixels > maxAllowedOutliers || maxDiff > maxAllowedChannelDiff {
						t.Fatalf("%s: cached layer diverged from direct paint on %d pixels (max channel diff=%d)%s",
							name, outlierPixels, maxDiff, firstAt)
					}
				})
			}
		}
	}
}

func TestDiaryGraph8500SteadyStateAvoidsRedundantRecomputationAndAllocs(t *testing.T) {
	a := newApplication("")
	a.page = pageGraph
	a.history[a.historyIndex].graph = graphLocation{scope: "diary"}

	const clusters = 40
	const perCluster = 140
	const isolated = 2900
	for c := 0; c < clusters; c++ {
		hub := fmt.Sprintf("D:h%d", c)
		a.graphData.Nodes = append(a.graphData.Nodes, store.GraphNode{
			ID: hub, RawID: fmt.Sprintf("h%d", c), Layer: "D", SubKind: "fact", Label: fmt.Sprintf("Cluster %d", c), Status: "visible",
		})
		for m := 1; m < perCluster; m++ {
			id := fmt.Sprintf("D:c%d-%d", c, m)
			a.graphData.Nodes = append(a.graphData.Nodes, store.GraphNode{
				ID: id, RawID: fmt.Sprintf("c%d-%d", c, m), Layer: "D", SubKind: "fact", Label: fmt.Sprintf("Note %d.%d", c, m), Status: "visible",
			})
			a.graphData.Edges = append(a.graphData.Edges, store.GraphEdge{Source: id, Target: hub, Kind: "supplements", Origin: "inferred"})
		}
	}
	for i := 0; i < isolated; i++ {
		a.graphData.Nodes = append(a.graphData.Nodes, store.GraphNode{
			ID: fmt.Sprintf("D:u%d", i), RawID: fmt.Sprintf("u%d", i), Layer: "D", SubKind: "fact", Label: fmt.Sprintf("Solo %d", i), Status: "visible",
		})
	}
	a.graphData.Counts = map[string]int{"D": len(a.graphData.Nodes)}

	var ms0, ms1, ms2 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&ms0)
	t0 := time.Now()
	tt := ui.NewTester(a.view, 1280, 760)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	tt.Advance(16 * time.Millisecond)
	tt.Frame()
	firstDur := time.Since(t0)
	runtime.ReadMemStats(&ms1)

	projGenAfterFirst := a.diaryState.projGen
	layerKeyAfterFirst := a.diaryState.layerKey

	t1 := time.Now()
	for i := 0; i < 5; i++ {
		tt.Advance(16 * time.Millisecond)
		tt.Frame()
	}
	steadyDur := time.Since(t1)
	runtime.ReadMemStats(&ms2)

	firstMallocs := ms1.Mallocs - ms0.Mallocs
	firstBytes := ms1.TotalAlloc - ms0.TotalAlloc
	steadyMallocs := ms2.Mallocs - ms1.Mallocs
	steadyBytes := ms2.TotalAlloc - ms1.TotalAlloc
	t.Logf("8500-node metrics: firstFrame=%v (mallocs=%d bytes=%d) steady5=%v (mallocs=%d bytes=%d)",
		firstDur, firstMallocs, firstBytes, steadyDur, steadyMallocs, steadyBytes)

	if a.diaryState.projGen != projGenAfterFirst {
		t.Fatalf("stationary steady frames recomputed 8500 screenPts: projGen %d -> %d", projGenAfterFirst, a.diaryState.projGen)
	}
	if a.diaryState.layerKey != layerKeyAfterFirst {
		t.Fatalf("stationary steady frames invalidated layerKey unexpectedly")
	}
	// Baseline steady5 allocated ~50,176 objects / ~13.63 MB; steady5 must stay well under 1 MB.
	if steadyBytes > 1024*1024 {
		t.Fatalf("steady5 allocated too much memory (%d bytes, %d mallocs); expected < 1 MiB", steadyBytes, steadyMallocs)
	}

	// Mutating camera immediately advances projGen and invalidates layerKey on next frame.
	a.diaryState.ZoomBy(0.8)
	tt.Advance(16 * time.Millisecond)
	tt.Frame()
	if a.diaryState.projGen == projGenAfterFirst || a.diaryState.layerKey == layerKeyAfterFirst {
		t.Fatalf("ZoomBy did not invalidate projection/layer cache: projGen=%d", a.diaryState.projGen)
	}
}
