package main

import (
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components/gesture"
	"github.com/pi-dal/smashmem/internal/store"
)

type reactSimNode struct {
	data        store.ReActNode
	x, y, z     float64
	angle       float64
	orbitR      float64
	rank        int
	muted       bool
	selected    bool
	hovered     bool
	color       ui.Color
	radius      float64
	shortLabel  string
	labelWidth  float32
	measuredFor string
}

type reactSimEdge struct {
	data   store.ReActEdge
	srcIdx int
	dstIdx int
}

type reactCanvasState struct {
	initialized bool
	topoKey     string
	is3D        bool
	dark        bool

	nodes     []reactSimNode
	edges     []reactSimEdge
	screenPts []projectedPoint

	// Orbital arc guide parameters (grows smoothly from a crescent arc into a circle).
	arcStart   float64
	arcSpan    float64
	innerRingR float64
	outerRingR float64

	panX, panY           float64
	zoom, targetZoom     float64
	targetPanX           float64
	targetPanY           float64
	yaw, pitch           float64
	targetYaw            float64
	targetPitch          float64
	width, height        float64
	ready                bool
	userInteracted       bool
	reduceMotion         bool
	lastFrame, lastAdv   time.Time

	hovered     int
	gesture     geGesture
	startX      float64
	startY      float64
	lastX       float64
	lastY       float64
	moved       bool
	pressClicks int
	nav         gesture.Navigation
}

func (s *reactCanvasState) init() {
	if s.initialized {
		return
	}
	s.initialized = true
	s.zoom, s.targetZoom = 1, 1
	s.yaw, s.targetYaw = 0.52, 0.52
	s.pitch, s.targetPitch = 0.42, 0.42
	s.hovered = -1
}

func (s *reactCanvasState) Hovered() string {
	if s.hovered < 0 || s.hovered >= len(s.nodes) {
		return ""
	}
	return s.nodes[s.hovered].data.ID
}

func (s *reactCanvasState) Fit() {
	if s.is3D {
		s.targetYaw, s.targetPitch = 0.52, 0.42
		if s.reduceMotion {
			s.yaw, s.pitch = s.targetYaw, s.targetPitch
		}
	}
	s.fitCamera(false)
}

func (s *reactCanvasState) sync(
	c *ui.Context,
	p deskColors,
	rg store.ReActGraph,
	memoryMode bool,
	showPruned bool,
	selectedID string,
	is3D bool,
	dark bool,
) {
	s.init()
	s.reduceMotion = c.Preferences().ReduceMotion || c.Instant()
	s.dark = dark
	modeChanged := s.is3D != is3D
	s.is3D = is3D

	hidePruned := memoryMode && !showPruned
	key := fmt.Sprintf("%s:%d:%d:%v:%d", rg.Thread.ThreadID, rg.WindowStart, len(rg.Nodes), hidePruned, len(rg.Edges))
	if key != s.topoKey {
		s.rebuild(rg, hidePruned)
		s.topoKey = key
		s.ready = false
		s.userInteracted = false
		s.hovered = -1
	} else if modeChanged {
		s.userInteracted = false
		if s.is3D {
			s.targetYaw, s.targetPitch = 0.52, 0.42
			if s.reduceMotion {
				s.yaw, s.pitch = s.targetYaw, s.targetPitch
			}
		}
		if s.width > 0 && s.height > 0 {
			s.fitCamera(s.reduceMotion)
		}
	}

	for i := range s.nodes {
		nd := &s.nodes[i]
		nd.muted = memoryMode && !nd.data.Retained
		nd.selected = nd.data.ID == selectedID
		nd.hovered = i == s.hovered
		nd.color = reactNodeAccent(p, nd.data.Kind)
		if nd.data.Kind == "turn_result" {
			if _, _, isErr := summarizeOutput(nd.data.Body, 24); isErr {
				nd.color = p.Danger
			}
		}
		switch nd.data.Kind {
		case "hyperedge":
			nd.radius = 6.0
		case "query", "message":
			nd.radius = 11.5
		case "checkpoint":
			nd.radius = 10.5
		default:
			nd.radius = 9.5
		}

		lbl := reactShortCanvasLabel(nd.data)
		if nd.measuredFor != lbl {
			nd.shortLabel, nd.labelWidth = fitGraphLabel(c, lbl, 146, 12, 500)
			nd.measuredFor = lbl
		}
	}
}

func reactShortCanvasLabel(n store.ReActNode) string {
	switch n.Kind {
	case "hyperedge":
		return n.Title
	case "query":
		if sn := cleanMarkdownPreview(n.Body, 18); sn != "" {
			return sn
		}
		return "Query"
	case "tool_call":
		name := n.ToolName
		if name == "" {
			name = "Tool"
		}
		if arg := formatToolArgShort(name, n.Body, 16); arg != "" {
			return name + " " + arg
		}
		return name
	case "turn_result":
		sum, _, isErr := summarizeOutput(n.Body, 18)
		if isErr {
			return "ERR · " + firstSingleLine(sum, 14)
		}
		if sum != "" && sum != "Empty output" {
			return sum
		}
		return "Result"
	case "message":
		if sn := cleanMarkdownPreview(n.Body, 18); sn != "" {
			return sn
		}
		return "Message"
	case "checkpoint":
		return "Checkpoint"
	default:
		return n.Title
	}
}

// rebuild arranges the ReAct execution hypergraph along a growing circular arc
// that naturally closes into a full circle as turns accumulate:
//   - LLM hyperedge junctions ○ sit on the inner concentric orbit.
//   - Business nodes sit on the outer orbit, with parallel siblings fanning
//     radially onto concentric tracks and paired Function results continuing
//     smoothly clockwise along the same track.
//   - Every Vis(m) -> ○ hyperedge sweeps cleanly as an interior chord curve
//     through the hollow center of the arc/circle.
func (s *reactCanvasState) rebuild(rg store.ReActGraph, hidePruned bool) {
	index := map[string]int{}
	nodes := make([]reactSimNode, 0, len(rg.Nodes))
	for _, nd := range rg.Nodes {
		if hidePruned && !nd.Retained {
			continue
		}
		index[nd.ID] = len(nodes)
		nodes = append(nodes, reactSimNode{data: nd})
	}

	edges := make([]reactSimEdge, 0, len(rg.Edges))
	fnParent := make([]int, len(nodes))
	for i := range fnParent {
		fnParent[i] = -1
	}
	for _, e := range rg.Edges {
		si, ok1 := index[e.Source]
		ti, ok2 := index[e.Target]
		if !ok1 || !ok2 || si == ti {
			continue
		}
		edges = append(edges, reactSimEdge{data: e, srcIdx: si, dstIdx: ti})
		if e.Kind == "function" {
			fnParent[ti] = si
		}
	}

	// 1. Chronological topological ranks along the ReAct DAG.
	rank := make([]int, len(nodes))
	for pass := 0; pass < len(nodes)+2; pass++ {
		changed := false
		for _, e := range edges {
			if rank[e.dstIdx] < rank[e.srcIdx]+1 {
				rank[e.dstIdx] = rank[e.srcIdx] + 1
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	maxRank := 0
	for i := range nodes {
		nodes[i].rank = rank[i]
		if rank[i] > maxRank {
			maxRank = rank[i]
		}
	}

	byRank := make([][]int, maxRank+1)
	for i, nd := range nodes {
		byRank[nd.rank] = append(byRank[nd.rank], i)
	}
	for r := range byRank {
		sort.Slice(byRank[r], func(a, b int) bool {
			na, nb := nodes[byRank[r][a]].data, nodes[byRank[r][b]].data
			if na.Step != nb.Step {
				return na.Step < nb.Step
			}
			return na.ID < nb.ID
		})
	}

	// 2. Arc grows progressively from a graceful crescent (~165°) on short
	//    sessions toward an almost-complete open circle (~320°) as steps grow.
	span := clampF(1.75+float64(maxRank)*0.40, 2.35, 5.58)
	start := -math.Pi/2 - span/2
	innerR := clampF(92+float64(maxRank)*7.5, 108, 172)
	outerR := innerR + 58

	s.arcStart = start
	s.arcSpan = span
	s.innerRingR = innerR
	s.outerRingR = outerR

	radialTrack := make([]float64, len(nodes))
	for r := 0; r <= maxRank; r++ {
		row := byRank[r]
		if len(row) == 0 {
			continue
		}
		frac := 0.5
		if maxRank > 0 {
			frac = float64(r) / float64(maxRank)
		}
		theta := start + frac*span

		// Assign concentric radial tracks for parallel siblings; paired Function
		// Turn Results inherit their Tool Call's radial track so Function edges
		// hug the circular orbit cleanly without crossing.
		for j, idx := range row {
			nd := &nodes[idx]
			ang := theta
			rad := outerR
			switch {
			case nd.data.Kind == "hyperedge":
				rad = innerR
			case fnParent[idx] >= 0:
				rad = radialTrack[fnParent[idx]]
			case len(row) > 1:
				offset := (float64(j) - float64(len(row)-1)/2) * 38.0
				rad = outerR + offset
				// Tiny angular stagger keeps labels from colliding radially.
				ang += (float64(j) - float64(len(row)-1)/2) * 0.06
			}
			radialTrack[idx] = rad
			nd.angle = ang
			nd.orbitR = rad
			nd.x = math.Cos(ang) * rad
			nd.y = math.Sin(ang) * rad
			// In 3D mode, the growing circle rises smoothly into an orbital helix.
			roleLift := 0.0
			switch nd.data.Kind {
			case "hyperedge":
				roleLift = -14
			case "checkpoint":
				roleLift = 22
			}
			nd.z = (frac-0.5)*110.0 + roleLift
		}
	}

	s.nodes = nodes
	s.edges = edges
	s.screenPts = make([]projectedPoint, len(nodes))
}

func (s *reactCanvasState) projectPoint(x, y, z float64) projectedPoint {
	cx, cy := s.width/2+s.panX, s.height/2+s.panY
	if !s.is3D {
		return projectedPoint{sx: cx + x*s.zoom, sy: cy + y*s.zoom, scale: s.zoom}
	}
	cosY, sinY := math.Cos(s.yaw), math.Sin(s.yaw)
	cosP, sinP := math.Cos(s.pitch), math.Sin(s.pitch)
	rx := x*cosY - y*sinY
	ry := x*sinY + y*cosY
	camY := ry*sinP + z*cosP
	camZ := ry*cosP - z*sinP
	persp := geFocalLength / math.Max(180, geFocalLength+camZ)
	sc := s.zoom * persp
	return projectedPoint{sx: cx + rx*sc, sy: cy - camY*sc, camZ: camZ, scale: sc}
}

func (s *reactCanvasState) fitCamera(immediate bool) {
	if len(s.nodes) == 0 || s.width <= 0 || s.height <= 0 {
		return
	}
	savedZ, savedPX, savedPY := s.zoom, s.panX, s.panY
	savedYaw, savedPitch := s.yaw, s.pitch
	s.zoom, s.panX, s.panY = 1, 0, 0
	if s.is3D {
		s.yaw, s.pitch = s.targetYaw, s.targetPitch
	}
	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	include := func(x, y, z float64) {
		pt := s.projectPoint(x, y, z)
		px, py := pt.sx-s.width/2, pt.sy-s.height/2
		minX, maxX = min(minX, px), max(maxX, px)
		minY, maxY = min(minY, py), max(maxY, py)
	}
	for _, nd := range s.nodes {
		include(nd.x, nd.y, nd.z)
	}
	// Include center so crescent arcs stay gracefully framed around their orbit center.
	include(0, 0, 0)

	s.zoom, s.panX, s.panY = savedZ, savedPX, savedPY
	s.yaw, s.pitch = savedYaw, savedPitch

	availW := math.Max(120, s.width-184)
	availH := math.Max(120, s.height-164)
	spanW := math.Max(100, maxX-minX)
	spanH := math.Max(100, maxY-minY)
	zoom := clampF(math.Min(availW/spanW, availH/spanH), 0.3, 1.28)
	s.targetZoom = zoom
	s.targetPanX = -(minX + maxX) / 2 * zoom
	s.targetPanY = -(minY+maxY)/2*zoom - 14
	if immediate || s.reduceMotion {
		s.zoom, s.panX, s.panY = s.targetZoom, s.targetPanX, s.targetPanY
	}
}

func (s *reactCanvasState) advance(now time.Time, w, h float64) bool {
	if w <= 0 || h <= 0 {
		return false
	}
	elapsed := 16 * time.Millisecond
	if !s.lastFrame.IsZero() {
		elapsed = min(max(0, now.Sub(s.lastFrame)), 48*time.Millisecond)
	}
	s.lastFrame = now
	resized := s.width != w || s.height != h
	s.width, s.height = w, h

	if !s.ready {
		s.ready = true
		s.fitCamera(true)
	} else if resized && !s.userInteracted {
		s.fitCamera(true)
	}

	moving := false
	if s.reduceMotion {
		s.zoom, s.panX, s.panY = s.targetZoom, s.targetPanX, s.targetPanY
		s.yaw, s.pitch = s.targetYaw, s.targetPitch
	} else {
		k := 1 - math.Exp(-float64(elapsed)/float64(75*time.Millisecond))
		dz := s.targetZoom - s.zoom
		dx := s.targetPanX - s.panX
		dy := s.targetPanY - s.panY
		dyaw := s.targetYaw - s.yaw
		dpitch := s.targetPitch - s.pitch
		if math.Abs(dz) > 1e-4 || math.Abs(dx) > 0.1 || math.Abs(dy) > 0.1 || math.Abs(dyaw) > 1e-3 || math.Abs(dpitch) > 1e-3 {
			s.zoom += dz * k
			s.panX += dx * k
			s.panY += dy * k
			s.yaw += dyaw * k
			s.pitch += dpitch * k
			moving = true
		} else {
			s.zoom, s.panX, s.panY = s.targetZoom, s.targetPanX, s.targetPanY
			s.yaw, s.pitch = s.targetYaw, s.targetPitch
		}
	}

	if len(s.screenPts) != len(s.nodes) {
		s.screenPts = make([]projectedPoint, len(s.nodes))
	}
	for i, nd := range s.nodes {
		s.screenPts[i] = s.projectPoint(nd.x, nd.y, nd.z)
	}
	return moving
}

func (s *reactCanvasState) screenRadius(i int) float64 {
	r := s.nodes[i].radius
	if s.is3D {
		persp := s.screenPts[i].scale / math.Max(0.25, s.zoom)
		r *= clampF(persp, 0.65, 1.4)
	}
	r *= clampF(s.zoom, 0.68, 1.25)
	return math.Max(4.5, r)
}

func (s *reactCanvasState) hitTest(x, y float64) int {
	best := -1
	bestDist := math.Inf(1)
	for i := range s.nodes {
		if i >= len(s.screenPts) {
			break
		}
		pt := s.screenPts[i]
		r := math.Max(13.0, s.screenRadius(i)+5)
		d := math.Hypot(x-pt.sx, y-pt.sy)
		if d <= r && d < bestDist {
			best, bestDist = i, d
		}
	}
	return best
}

func (s *reactCanvasState) cursor() ui.Cursor {
	switch s.gesture {
	case geGesturePan, geGestureOrbit:
		return ui.CursorGrabbing
	default:
		if s.hovered >= 0 {
			return ui.CursorPointer
		}
		return ui.CursorGrab
	}
}

func (s *reactCanvasState) handleNavigate(e gesture.Event) {
	if !s.ready {
		return
	}
	s.userInteracted = true
	switch e.Kind {
	case gesture.Pan:
		s.panX += float64(e.DX)
		s.panY += float64(e.DY)
		s.targetPanX, s.targetPanY = s.panX, s.panY
		s.hovered = s.hitTest(float64(e.X), float64(e.Y))
	case gesture.Zoom:
		s.zoomAt(float64(e.X), float64(e.Y), e.Scale, false)
	}
}

func (s *reactCanvasState) zoomAt(x, y, factor float64, animated bool) {
	fromZoom, fromPX, fromPY := s.zoom, s.panX, s.panY
	if animated {
		fromZoom, fromPX, fromPY = s.targetZoom, s.targetPanX, s.targetPanY
	}
	nextZoom := clampF(fromZoom*factor, 0.2, 4.0)
	ratio := nextZoom / fromZoom
	dx := x - (s.width/2 + fromPX)
	dy := y - (s.height/2 + fromPY)
	s.targetZoom = nextZoom
	s.targetPanX = fromPX + dx*(1-ratio)
	s.targetPanY = fromPY + dy*(1-ratio)
	if !animated || s.reduceMotion {
		s.zoom, s.panX, s.panY = s.targetZoom, s.targetPanX, s.targetPanY
	}
}

func (s *reactCanvasState) handleInput(ev ui.InputEvent, onSelect func(string)) bool {
	x, y := float64(ev.X), float64(ev.Y)
	switch ev.Kind {
	case ui.InputPointerDown:
		if !s.ready {
			return false
		}
		s.pressClicks = ev.Clicks
		hit := s.hitTest(x, y)
		s.hovered = hit
		switch {
		case hit >= 0 && ev.Button == 0:
			s.gesture = geGestureNodePending
		case hit < 0 && ev.Button == 0 && s.is3D && ev.Mods&ui.Shift == 0:
			s.gesture = geGestureOrbit
			s.hovered = -1
		case hit < 0 && (ev.Button == 0 || ev.Button == 2):
			s.gesture = geGesturePan
			s.hovered = -1
		default:
			return false
		}
		s.startX, s.startY, s.lastX, s.lastY = x, y, x, y
		s.moved = false
		s.userInteracted = true
		return true

	case ui.InputPointerMove:
		if s.gesture != geGestureNone && math.Hypot(x-s.startX, y-s.startY) > geClickTolerance {
			s.moved = true
		}
		switch s.gesture {
		case geGestureOrbit:
			s.yaw += (x - s.lastX) * 0.0085
			s.pitch = clampF(s.pitch+(y-s.lastY)*0.0065, -1.25, 1.25)
			s.targetYaw, s.targetPitch = s.yaw, s.pitch
			s.lastX, s.lastY = x, y
			return true
		case geGesturePan:
			s.panX += x - s.lastX
			s.panY += y - s.lastY
			s.targetPanX, s.targetPanY = s.panX, s.panY
			s.lastX, s.lastY = x, y
			return true
		}
		if s.ready {
			s.hovered = s.hitTest(x, y)
		}
		return false

	case ui.InputPointerUp:
		if s.gesture == geGestureNone {
			return false
		}
		dragged := s.moved
		s.gesture = geGestureNone
		if !dragged && ev.Button == 0 {
			hit := s.hitTest(x, y)
			if hit >= 0 && onSelect != nil {
				onSelect(s.nodes[hit].data.ID)
			} else if hit < 0 && s.pressClicks >= 2 {
				s.Fit()
			} else if hit < 0 && onSelect != nil {
				onSelect("")
			}
		}
		s.hovered = s.hitTest(x, y)
		return true
	}
	return false
}

func (s *reactCanvasState) draw(pt *ui.Painter, r ui.Rect, p deskColors) {
	now := pt.Now()
	if now != s.lastAdv {
		s.lastAdv = now
		if s.advance(now, float64(r.W), float64(r.H)) {
			pt.AnimationFrame()
		}
	}
	if len(s.nodes) == 0 || !s.ready {
		return
	}
	pt.Clip(r, 0, func() {
		s.paint(pt, r, p)
	})
}

func (s *reactCanvasState) paint(pt *ui.Painter, r ui.Rect, p deskColors) {
	ox, oy := float64(r.X), float64(r.Y)
	canvasBg := p.Canvas.Mix(p.Sidebar, 0.55)
	centerPt := s.projectPoint(0, 0, 0)
	centerX, centerY := centerPt.sx+ox, centerPt.sy+oy

	// 0. Subtle orbital guide arc (2D) or perspective ground ring + grid (3D).
	if s.is3D {
		minZ := math.Inf(1)
		for _, nd := range s.nodes {
			minZ = min(minZ, nd.z)
		}
		groundZ := minZ - 32.0
		extent := s.outerRingR + 48
		gridCol := p.Border.Alpha(0.35)
		for i := -4; i <= 4; i++ {
			t := float64(i) / 4.0
			a := s.projectPoint(t*extent, -extent, groundZ)
			b := s.projectPoint(t*extent, extent, groundZ)
			drawSegment(pt, a.sx+ox, a.sy+oy, b.sx+ox, b.sy+oy, 0.75, gridCol)
			c := s.projectPoint(-extent, t*extent, groundZ)
			d := s.projectPoint(extent, t*extent, groundZ)
			drawSegment(pt, c.sx+ox, c.sy+oy, d.sx+ox, d.sy+oy, 0.75, gridCol)
		}
		// Projected helical guide trace along the inner LLM orbit.
		guide := new(ui.Path)
		const segs = 48
		for i := 0; i <= segs; i++ {
			f := float64(i) / float64(segs)
			ang := s.arcStart + f*s.arcSpan
			z := (f-0.5)*110.0 - 14
			gp := s.projectPoint(math.Cos(ang)*s.innerRingR, math.Sin(ang)*s.innerRingR, z)
			if i == 0 {
				guide.MoveTo(float32(gp.sx+ox), float32(gp.sy+oy))
			} else {
				guide.LineTo(float32(gp.sx+ox), float32(gp.sy+oy))
			}
		}
		pt.StrokePath(guide, 1.0, p.BorderStrong.Alpha(0.35))
	} else {
		// Delicate hairline circular guide tracing the growing inner & outer orbit.
		for _, spec := range []struct {
			rad   float64
			alpha float32
		}{
			{s.innerRingR, 0.34},
			{s.outerRingR, 0.20},
		} {
			guide := new(ui.Path)
			const segs = 56
			for i := 0; i <= segs; i++ {
				f := float64(i) / float64(segs)
				ang := s.arcStart + f*s.arcSpan
				gp := s.projectPoint(math.Cos(ang)*spec.rad, math.Sin(ang)*spec.rad, 0)
				if i == 0 {
					guide.MoveTo(float32(gp.sx+ox), float32(gp.sy+oy))
				} else {
					guide.LineTo(float32(gp.sx+ox), float32(gp.sy+oy))
				}
			}
			pt.StrokePath(guide, 1.0, p.Border.Alpha(spec.alpha))
		}
	}

	// Determine active spotlight node (selected or hovered).
	focusIdx := -1
	for i, nd := range s.nodes {
		if nd.selected {
			focusIdx = i
			break
		}
	}
	if focusIdx < 0 && s.hovered >= 0 {
		focusIdx = s.hovered
	}
	touchedNode := map[int]bool{}
	if focusIdx >= 0 {
		touchedNode[focusIdx] = true
		for _, e := range s.edges {
			if e.srcIdx == focusIdx || e.dstIdx == focusIdx {
				touchedNode[e.srcIdx] = true
				touchedNode[e.dstIdx] = true
			}
		}
	}

	// 1. Paint orbital chord hyperedges:
	//    - Vis(m) -> ○ LLM_m sweeps cleanly through the open center (Holten chord bundling!)
	//    - ○ LLM_m -> Out(m) fans smoothly outward toward the rim
	//    - Function edges curve concentrically along the outer rim
	for _, e := range s.edges {
		src, dst := s.nodes[e.srcIdx], s.nodes[e.dstIdx]
		spA, spB := s.screenPts[e.srcIdx], s.screenPts[e.dstIdx]
		x0, y0 := spA.sx+ox, spA.sy+oy
		x1, y1 := spB.sx+ox, spB.sy+oy

		isMuted := src.muted || dst.muted
		touchesFocus := focusIdx >= 0 && (e.srcIdx == focusIdx || e.dstIdx == focusIdx)

		var col ui.Color
		var width float32
		switch e.data.Kind {
		case "context_input":
			col = p.LayerE.Alpha(0.22)
			width = 1.05
		case "submitted_input":
			col = p.Ink.Alpha(0.32)
			width = 1.25
		case "generated_output":
			col = p.LayerE.Alpha(0.62)
			width = 1.5
		case "function":
			col = p.Warn.Alpha(0.80)
			width = 1.7
		case "consumes_checkpoint":
			col = p.Ink.Alpha(0.75)
			width = 1.5
		case "history_anchor":
			col = p.Muted.Alpha(0.55)
			width = 1.2
		default:
			col = p.Muted.Alpha(0.35)
			width = 1.2
		}

		if isMuted {
			col = col.Alpha(0.14)
		} else if focusIdx >= 0 {
			if touchesFocus {
				switch e.data.Kind {
				case "context_input", "submitted_input", "generated_output":
					col = p.LayerE.Alpha(0.92)
				case "function":
					col = p.Warn
				default:
					col = p.Ink.Alpha(0.92)
				}
				width = max(width+0.55, 1.95)
			} else {
				col = col.Alpha(0.09)
			}
		}

		path := new(ui.Path)
		path.MoveTo(float32(x0), float32(y0))
		if e.data.Dashed {
			path.Dash(0, 5, 4)
		}

		switch e.data.Kind {
		case "function":
			// Concentric outer rim arc from Tool Call -> Turn Result.
			midAng := (src.angle + dst.angle) / 2
			midR := (src.orbitR + dst.orbitR) / 2
			ctrlPt := s.projectPoint(math.Cos(midAng)*midR*1.04, math.Sin(midAng)*midR*1.04, (src.z+dst.z)/2)
			cx, cy := ctrlPt.sx+ox, ctrlPt.sy+oy
			path.QuadTo(float32(cx), float32(cy), float32(x1), float32(y1))
			pt.StrokePath(path, width, col)

			// Crisp tangent chevron at the Turn Result end.
			tx, ty := x1-cx, y1-cy
			d := math.Hypot(tx, ty)
			if d > 1 {
				ux, uy := tx/d, ty/d
				radB := s.screenRadius(e.dstIdx) + 4
				tipX, tipY := x1-ux*radB, y1-uy*radB
				arrow := new(ui.Path)
				arrow.MoveTo(float32(tipX-ux*6-uy*3.5), float32(tipY-uy*6+ux*3.5))
				arrow.LineTo(float32(tipX), float32(tipY))
				arrow.LineTo(float32(tipX-ux*6+uy*3.5), float32(tipY-uy*6-ux*3.5))
				pt.StrokePath(arrow, width, col)
			}

		case "context_input", "submitted_input":
			// Interior chord bundled smoothly toward the center of the circle.
			pull := 0.30
			if e.data.Kind == "context_input" {
				pull = 0.52
			}
			mx, my := (x0+x1)/2, (y0+y1)/2
			cx := mx + (centerX-mx)*pull
			cy := my + (centerY-my)*pull
			path.QuadTo(float32(cx), float32(cy), float32(x1), float32(y1))
			pt.StrokePath(path, width, col)

		case "generated_output":
			// Smooth outward radial curve from inner ○ LLM_m to outer Out(m) siblings.
			midAng := (src.angle + dst.angle) / 2
			midR := (src.orbitR + dst.orbitR) / 2
			ctrlPt := s.projectPoint(math.Cos(midAng)*midR*0.95, math.Sin(midAng)*midR*0.95, (src.z+dst.z)/2)
			path.QuadTo(float32(ctrlPt.sx+ox), float32(ctrlPt.sy+oy), float32(x1), float32(y1))
			pt.StrokePath(path, width, col)

		default:
			mx, my := (x0+x1)/2, (y0+y1)/2
			cx := mx + (centerX-mx)*0.25
			cy := my + (centerY-my)*0.25
			path.QuadTo(float32(cx), float32(cy), float32(x1), float32(y1))
			pt.StrokePath(path, width, col)
		}
	}

	// 2. Paint nodes (back-to-front in 3D).
	order := make([]int, len(s.nodes))
	for i := range order {
		order[i] = i
	}
	if s.is3D {
		sort.Slice(order, func(a, b int) bool {
			return s.screenPts[order[a]].camZ > s.screenPts[order[b]].camZ
		})
	}
	for _, i := range order {
		nd := s.nodes[i]
		sp := s.screenPts[i]
		cx, cy := sp.sx+ox, sp.sy+oy
		rad := s.screenRadius(i)
		dimmed := nd.muted || (focusIdx >= 0 && !touchedNode[i])

		if nd.data.Kind == "hyperedge" {
			ringCol := p.LayerE
			if nd.selected {
				ringCol = p.Ink
			} else if dimmed {
				ringCol = p.BorderStrong.Alpha(0.45)
			}
			if nd.selected {
				selR := rad + 4.5
				pt.Fill(ui.Rect{X: float32(cx - selR), Y: float32(cy - selR), W: float32(2 * selR), H: float32(2 * selR)}, p.Ink, float32(selR))
				gapR := rad + 2.6
				pt.Fill(ui.Rect{X: float32(cx - gapR), Y: float32(cy - gapR), W: float32(2 * gapR), H: float32(2 * gapR)}, canvasBg, float32(gapR))
			}
			outer := rad + 1.8
			pt.Fill(ui.Rect{X: float32(cx - outer), Y: float32(cy - outer), W: float32(2 * outer), H: float32(2 * outer)}, ringCol, float32(outer))
			inner := max(2.2, rad-0.8)
			pt.Fill(ui.Rect{X: float32(cx - inner), Y: float32(cy - inner), W: float32(2 * inner), H: float32(2 * inner)}, canvasBg, float32(inner))
			continue
		}

		fill := nd.color
		if nd.selected {
			fill = p.Ink
		} else if dimmed {
			fill = fill.Mix(canvasBg, 0.65)
		}
		if len(nd.data.DiaryDocs) > 0 && !nd.selected && !dimmed {
			haloR := rad + 4.0
			pt.Fill(ui.Rect{X: float32(cx - haloR), Y: float32(cy - haloR), W: float32(2 * haloR), H: float32(2 * haloR)}, p.Ink.Alpha(0.24), float32(haloR))
			gapR := rad + 2.4
			pt.Fill(ui.Rect{X: float32(cx - gapR), Y: float32(cy - gapR), W: float32(2 * gapR), H: float32(2 * gapR)}, canvasBg, float32(gapR))
		}
		soften := float32(0)
		if s.is3D && !nd.selected && !nd.hovered {
			soften = float32(clampF((sp.camZ+60)/520.0*0.24, 0, 0.25))
		}
		drawSunbeamNode(pt, cx, cy, rad, fill, p.Ink, canvasBg, nd.selected, nd.hovered, soften)
	}

	// 3. Radially offset, collision-free labels:
	//    - Outer business nodes place their label gently OUTSIDE the circle along
	//      their radial outward vector (so interior chords stay 100% unobstructed!).
	//    - Inner ○ LLM junctions place their quiet label slightly inward.
	placed := make([]ui.Rect, 0, len(s.nodes))
	labelOrder := make([]int, len(s.nodes))
	for i := range labelOrder {
		labelOrder[i] = i
	}
	sort.Slice(labelOrder, func(a, b int) bool {
		na, nb := s.nodes[labelOrder[a]], s.nodes[labelOrder[b]]
		pa, pb := 10, 10
		if na.selected {
			pa = 100
		} else if na.hovered {
			pa = 80
		} else if na.data.Kind == "hyperedge" {
			pa = 3
		}
		if nb.selected {
			pb = 100
		} else if nb.hovered {
			pb = 80
		} else if nb.data.Kind == "hyperedge" {
			pb = 3
		}
		if pa != pb {
			return pa > pb
		}
		return na.data.Step < nb.data.Step
	})

	for _, i := range labelOrder {
		nd := s.nodes[i]
		if nd.shortLabel == "" {
			continue
		}
		sp := s.screenPts[i]
		cx, cy := sp.sx+ox, sp.sy+oy
		rad := s.screenRadius(i)
		dimmed := nd.muted || (focusIdx >= 0 && !touchedNode[i])

		// Radial direction from orbit center to node.
		dx, dy := cx-centerX, cy-centerY
		d := math.Hypot(dx, dy)
		ux, uy := 0.0, 1.0
		if d > 1 {
			ux, uy = dx/d, dy/d
		}
		var lx, ly float32
		if nd.data.Kind == "hyperedge" {
			// Tucked cleanly inward toward the hollow center, well clear of the ○ ring.
			lx = float32(cx-ux*(rad+20)) - nd.labelWidth/2
			ly = float32(cy-uy*(rad+20)) - 6
		} else if math.Abs(ux) > 0.72 && math.Abs(uy) < 0.25 {
			// Pure left or right flank of the circle: align outside the rim.
			if ux > 0 {
				lx = float32(cx + rad + 8)
			} else {
				lx = float32(cx-rad-8) - nd.labelWidth
			}
			ly = float32(cy - 6.5)
		} else {
			// Upper or lower arc: centered neatly above or below the node.
			lx = float32(cx) - nd.labelWidth/2
			if uy < 0 {
				ly = float32(cy - rad - 18)
			} else {
				ly = float32(cy + rad + 7)
			}
		}
		// Keep every thumbnail label comfortably inside the canvas frame.
		minLX := float32(ox + 12)
		maxLX := float32(ox+float64(r.W)-12) - nd.labelWidth
		if maxLX >= minLX {
			lx = max(minLX, min(maxLX, lx))
		}

		box := ui.Rect{X: lx - 4, Y: ly - 2, W: nd.labelWidth + 8, H: 16}
		if !nd.selected && !nd.hovered {
			collides := false
			for _, other := range placed {
				if rectsOverlap(box, other) {
					collides = true
					break
				}
			}
			if collides {
				continue
			}
		}
		placed = append(placed, box)

		col := p.Ink
		weight := 500
		if nd.data.Kind == "hyperedge" {
			col = p.Muted
			weight = 400
			if nd.selected || nd.hovered {
				col = p.Ink
				weight = 500
			}
		}
		if dimmed {
			col = p.Muted.Alpha(0.40)
		}
		pt.RichText(lx, ly, 0, ui.Span{
			Text:   nd.shortLabel,
			Size:   12,
			Weight: weight,
			Color:  col,
		})
	}
}
