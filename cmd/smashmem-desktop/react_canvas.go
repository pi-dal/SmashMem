package main

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components/gesture"
	"github.com/pi-dal/smashmem/internal/store"
)

type reactSimNode struct {
	data        store.ReActNode
	sessionIdx  int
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

type reactSessionOrbit struct {
	threadID    string
	title       string
	fittedTitle string
	titleWidth  float32
	workspace   string
	color       ui.Color
	cx, cy, cz  float64
	arcStart    float64
	arcSpan     float64
	innerRingR  float64
	outerRingR  float64
	members     []int
}

type reactTraceRowMeta struct {
	rawIdx  int
	subline string
	isErr   bool
}

type reactInspectorCache struct {
	key          string
	byArtifact   map[string]int
	byNodeID     map[string]int
	pairedReturn map[string]string
	pairedCall   map[string]string
	traceRows    []reactTraceRowMeta
}

type reactLayerKey struct {
	topoKey  string
	styleKey string
	zoom     float64
	panX     float64
	panY     float64
	yaw      float64
	pitch    float64
	hovered  int
	pw, ph   int
	scale    float32
	rect     ui.Rect
	is3D     bool
	dark     bool
	palette  deskColors
}

type reactCanvasState struct {
	initialized bool
	topoKey     string
	styleKey    string
	is3D        bool
	dark        bool

	nodes         []reactSimNode
	edges         []reactSimEdge
	orbits        []reactSessionOrbit
	screenPts     []projectedPoint
	projCam       projCameraState
	projValid     bool
	paintMask     []uint64
	focusedThread string
	inspector     reactInspectorCache

	buildSeq          uint64
	layerCanvas       *ui.Canvas
	layerValid        bool
	layerKey          reactLayerKey
	layerPaintedBuild uint64
	layerPaintedNow   time.Time

	panX, panY         float64
	zoom, targetZoom   float64
	fitZoom            float64
	targetPanX         float64
	targetPanY         float64
	yaw, pitch         float64
	targetYaw          float64
	targetPitch        float64
	width, height      float64
	ready              bool
	userInteracted     bool
	reduceMotion       bool
	lastFrame, lastAdv time.Time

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
	focusedThread string,
	is3D bool,
	dark bool,
	preserveViewport bool,
) {
	s.init()
	s.buildSeq++
	s.reduceMotion = c.Preferences().ReduceMotion || c.Instant()
	s.dark = dark
	focusChanged := s.focusedThread != focusedThread
	s.focusedThread = focusedThread
	modeChanged := s.is3D != is3D
	s.is3D = is3D

	hidePruned := memoryMode && !showPruned
	key := fmt.Sprintf("%v:%s:%d:%d:%d:%d:%v:%d", rg.Merged, rg.Thread.ThreadID, rg.WindowStart, rg.WindowEnd, len(rg.Sessions), len(rg.Nodes), hidePruned, len(rg.Edges))
	if key != s.topoKey {
		keepCamera := preserveViewport && s.ready && s.userInteracted
		s.rebuild(p, rg, hidePruned)
		s.ensureInspectorCache(rg)
		s.topoKey = key
		s.styleKey = ""
		s.projValid = false
		s.layerValid = false
		if !keepCamera {
			s.ready = false
			s.userInteracted = false
		}
		s.lastAdv = time.Time{}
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
	} else if focusChanged && len(s.orbits) > 1 && s.width > 0 && s.height > 0 {
		if focusedThread != "" {
			s.fitOrbit(focusedThread, s.reduceMotion)
		} else {
			s.fitCamera(s.reduceMotion)
		}
	}

	sk := fmt.Sprintf("%s|%v|%v|%s|%s|%d", s.topoKey, dark, memoryMode, selectedID, focusedThread, s.hovered)
	if sk == s.styleKey {
		return
	}
	s.styleKey = sk

	// Refresh orbit colors & titles for active appearance.
	// On large merged galaxies (>60 orbits), measure orbit titles lazily to avoid
	// shaping thousands of off-screen strings on first frame.
	eagerOrbitMeasure := len(s.orbits) <= 60
	for oi := range s.orbits {
		ob := &s.orbits[oi]
		ob.color = clusterTintColor(p, oi)
		if ob.fittedTitle == "" && ob.title != "" {
			if eagerOrbitMeasure || ob.threadID == focusedThread {
				ob.fittedTitle, ob.titleWidth = fitGraphLabel(c, ob.title, 156, 12, 500)
			} else {
				t := ob.title
				if r := []rune(t); len(r) > 22 {
					t = string(r[:21]) + "…"
				}
				ob.fittedTitle = t
				ob.titleWidth = float32(len([]rune(t))) * 12 * 0.58
			}
		}
	}

	multi := len(s.orbits) > 1
	eagerNodeMeasure := len(s.nodes) <= 120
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
		scale := 1.0
		if multi {
			scale = 0.78
		}
		switch nd.data.Kind {
		case "hyperedge":
			nd.radius = 6.0 * scale
		case "query", "message":
			nd.radius = 11.5 * scale
		case "checkpoint":
			nd.radius = 10.5 * scale
		default:
			nd.radius = 9.5 * scale
		}

		focusedSmallOrbit := multi && focusedThread != "" && nd.data.ThreadID == focusedThread &&
			nd.sessionIdx >= 0 && nd.sessionIdx < len(s.orbits) && len(s.orbits[nd.sessionIdx].members) <= 80
		singleLandmark := !multi && (nd.data.Kind == "query" || nd.data.Kind == "checkpoint" || len(nd.data.DiaryDocs) > 0)
		if eagerNodeMeasure || nd.selected || nd.hovered || focusedSmallOrbit || singleLandmark {
			lbl := reactShortCanvasLabel(nd.data)
			if nd.measuredFor != lbl {
				nd.shortLabel, nd.labelWidth = fitGraphLabel(c, lbl, 140, 12, 500)
				nd.measuredFor = lbl
			}
		}
	}
	s.layerValid = false
}

func (s *reactCanvasState) ensureInspectorCache(rg store.ReActGraph) {
	ikey := fmt.Sprintf("%v:%s:%d:%d:%d:%d", rg.Merged, rg.Thread.ThreadID, rg.WindowStart, rg.WindowEnd, len(rg.Nodes), len(rg.Edges))
	if s.inspector.key == ikey {
		return
	}
	byArt := make(map[string]int, len(rg.Nodes))
	byID := make(map[string]int, len(rg.Nodes))
	rows := make([]reactTraceRowMeta, 0, len(rg.Nodes))
	for i := range rg.Nodes {
		nd := &rg.Nodes[i]
		byID[nd.ID] = i
		if nd.ArtifactID != "" {
			byArt[nd.ArtifactID] = i
		}
		if nd.Kind == "hyperedge" {
			continue
		}
		isErr := false
		if nd.Kind == "turn_result" {
			_, _, isErr = summarizeOutput(nd.Body, 40)
		}
		sub := reactTraceSubline(*nd)
		var flags []string
		if nd.BranchState == "inactive" {
			flags = append(flags, "Rewound branch")
		}
		if nd.IsMeta {
			flags = append(flags, "Control-plane meta")
		}
		if nd.ChildSessionID != "" {
			flags = append(flags, "Subagent")
		}
		if len(flags) > 0 {
			prefix := strings.Join(flags, " · ")
			if sub != "" {
				sub = prefix + " · " + sub
			} else {
				sub = prefix
			}
		}
		rows = append(rows, reactTraceRowMeta{
			rawIdx:  i,
			subline: sub,
			isErr:   isErr,
		})
	}
	pairedRet := make(map[string]string, rg.Stats.FnEdges)
	pairedCall := make(map[string]string, rg.Stats.FnEdges)
	for _, e := range rg.Edges {
		if e.Kind == "function" {
			pairedRet[e.Source] = e.Target
			pairedCall[e.Target] = e.Source
		}
	}
	s.inspector = reactInspectorCache{
		key:          ikey,
		byArtifact:   byArt,
		byNodeID:     byID,
		pairedReturn: pairedRet,
		pairedCall:   pairedCall,
		traceRows:    rows,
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

// rebuild lays out either a single growing orbital arc/circle OR a merged
// multi-session orbital constellation where every session forms its own
// circular ReAct mini-orbit with interior chord hyperedges.
func (s *reactCanvasState) rebuild(p deskColors, rg store.ReActGraph, hidePruned bool) {
	index := map[string]int{}
	nodes := make([]reactSimNode, 0, len(rg.Nodes))
	orbitByThread := map[string]int{}
	var orbits []reactSessionOrbit

	for _, nd := range rg.Nodes {
		if hidePruned && !nd.Retained {
			continue
		}
		tid := nd.ThreadID
		if tid == "" {
			tid = rg.Thread.ThreadID
		}
		oi, exists := orbitByThread[tid]
		if !exists {
			oi = len(orbits)
			orbitByThread[tid] = oi
			title := nd.SessionTitle
			if title == "" {
				title = rg.Thread.Title
			}
			orbits = append(orbits, reactSessionOrbit{
				threadID:  tid,
				title:     title,
				workspace: nd.Workspace,
				color:     clusterTintColor(p, oi),
			})
		}
		ni := len(nodes)
		index[nd.ID] = ni
		nodes = append(nodes, reactSimNode{data: nd, sessionIdx: oi})
		orbits[oi].members = append(orbits[oi].members, ni)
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

	multi := len(orbits) > 1
	// Position each session's orbital center:
	// - Single session: centered at (0, 0, 0).
	// - Small merged set (<=12): grand constellation ring.
	// - Large merged galaxy (>12, up to thousands of sessions): compact Phyllotaxis
	//   golden-angle spiral so all sessions fill 2D space cleanly without overlap.
	if multi {
		count := len(orbits)
		if count <= 12 {
			grandR := clampF(165+float64(count)*26, 210, 460)
			if count == 2 {
				grandR = 178
			}
			for oi := range orbits {
				ang := -math.Pi/2 + float64(oi)/float64(count)*2*math.Pi
				orbits[oi].cx = math.Cos(ang) * grandR
				orbits[oi].cy = math.Sin(ang) * grandR
				tier := 0.0
				if count > 1 {
					frac := float64(oi)/float64(count-1)*2.0 - 1.0
					if oi%2 == 1 {
						frac = -frac * 0.7
					}
					tier = frac * 78.0
				}
				orbits[oi].cz = tier
			}
		} else {
			const goldenAngle = 2.399963229728653
			spacing := 210.0
			if count > 200 {
				spacing = 175.0
			}
			for oi := range orbits {
				rad := spacing * math.Sqrt(float64(oi)+0.65)
				ang := float64(oi) * goldenAngle
				orbits[oi].cx = math.Cos(ang) * rad
				orbits[oi].cy = math.Sin(ang) * rad
				orbits[oi].cz = float64((oi%7)-3) * 32.0
			}
		}
	}

	// Pre-bucket intra-session edges once so ranking is O(E) instead of O(S * E).
	orbitEdges := make([][]int, len(orbits))
	for ei, e := range edges {
		if e.data.Kind == "continues" {
			continue
		}
		oi := nodes[e.srcIdx].sessionIdx
		if oi >= 0 && oi < len(orbits) && nodes[e.dstIdx].sessionIdx == oi {
			orbitEdges[oi] = append(orbitEdges[oi], ei)
		}
	}

	// Lay out each session's internal ReAct nodes along its own growing circular arc.
	for oi := range orbits {
		ob := &orbits[oi]
		memberSet := make(map[int]bool, len(ob.members))
		for _, idx := range ob.members {
			memberSet[idx] = true
		}

		// Local longest-path rank within this session (allow enough passes for long sequential chains).
		localE := orbitEdges[oi]
		maxPasses := min(len(ob.members)+2, 512)
		for pass := 0; pass < maxPasses; pass++ {
			changed := false
			for _, ei := range localE {
				e := edges[ei]
				if nodes[e.dstIdx].rank < nodes[e.srcIdx].rank+1 {
					nodes[e.dstIdx].rank = nodes[e.srcIdx].rank + 1
					changed = true
				}
			}
			if !changed {
				break
			}
		}
		// Pull in-degree-0 prompts (e.g. later user queries) adjacent to the first step they feed
		// so subsequent user turns sit chronologically along the arc instead of clustering at rank 0.
		inDeg := make(map[int]int, len(ob.members))
		minOutRank := make(map[int]int, len(ob.members))
		for _, ei := range localE {
			e := edges[ei]
			inDeg[e.dstIdx]++
			if cur, ok := minOutRank[e.srcIdx]; !ok || nodes[e.dstIdx].rank < cur {
				minOutRank[e.srcIdx] = nodes[e.dstIdx].rank
			}
		}
		for _, idx := range ob.members {
			if inDeg[idx] == 0 {
				if mr, ok := minOutRank[idx]; ok && mr > 1 {
					nodes[idx].rank = mr - 1
				}
			}
		}

		maxRank := 0
		for _, idx := range ob.members {
			if nodes[idx].rank > maxRank {
				maxRank = nodes[idx].rank
			}
		}
		byRank := make([][]int, maxRank+1)
		for _, idx := range ob.members {
			byRank[nodes[idx].rank] = append(byRank[nodes[idx].rank], idx)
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

		var span, innerR, outerR, trackGap float64
		if multi {
			span = clampF(2.1+float64(maxRank)*0.42, 2.5, 5.45)
			innerR = clampF(46+float64(maxRank)*3.8, 52, 76)
			outerR = innerR + 34
			trackGap = 24.0
		} else {
			span = clampF(1.75+float64(maxRank)*0.40, 2.35, 5.58)
			maxInner := clampF(22.0*math.Sqrt(float64(len(ob.members))), 172, 380)
			innerR = clampF(92+float64(maxRank)*7.5, 108, maxInner)
			outerR = innerR + 58
			trackGap = 38.0
		}
		start := -math.Pi/2 - span/2
		ob.arcStart = start
		ob.arcSpan = span
		ob.innerRingR = innerR
		ob.outerRingR = outerR

		radialTrack := make(map[int]float64, len(ob.members))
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
			for j, idx := range row {
				nd := &nodes[idx]
				ang := theta
				rad := outerR
				switch {
				case nd.data.Kind == "hyperedge":
					rad = innerR
				case fnParent[idx] >= 0 && memberSet[fnParent[idx]]:
					rad = radialTrack[fnParent[idx]]
				case len(row) > 1:
					center := float64(j) - float64(len(row)-1)/2
					stepGap := trackGap
					if float64(len(row)-1)*stepGap > 112 {
						stepGap = 112 / float64(len(row)-1)
					}
					rad = outerR + center*stepGap
					angSpan := 0.06
					if float64(len(row)-1)*angSpan > 0.36 {
						angSpan = 0.36 / float64(len(row)-1)
					}
					ang += center * angSpan
				}
				radialTrack[idx] = rad
				nd.angle = ang
				nd.orbitR = rad
				nd.x = ob.cx + math.Cos(ang)*rad
				nd.y = ob.cy + math.Sin(ang)*rad
				if multi {
					roleLift := 0.0
					if nd.data.Kind == "hyperedge" {
						roleLift = -8
					}
					nd.z = ob.cz + (frac-0.5)*36.0 + roleLift
				} else {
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
		}
	}

	s.nodes = nodes
	s.edges = edges
	s.orbits = orbits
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
	if len(s.orbits) == 1 {
		include(0, 0, 0)
	}

	s.zoom, s.panX, s.panY = savedZ, savedPX, savedPY
	s.yaw, s.pitch = savedYaw, savedPitch

	padX := 184.0
	padY := 164.0
	if len(s.orbits) > 1 {
		padX = 110.0
		padY = 132.0
	}
	availW := math.Max(120, s.width-padX)
	availH := math.Max(120, s.height-padY)
	spanW := math.Max(100, maxX-minX)
	spanH := math.Max(100, maxY-minY)
	zoom := clampF(math.Min(availW/spanW, availH/spanH), 0.015, 1.28)
	s.fitZoom = zoom
	s.targetZoom = zoom
	s.targetPanX = -(minX + maxX) / 2 * zoom
	s.targetPanY = -(minY+maxY)/2*zoom - 12
	if immediate || s.reduceMotion {
		s.zoom, s.panX, s.panY = s.targetZoom, s.targetPanX, s.targetPanY
	}
}

// fitOrbit smoothly glides and zooms onto one focused session orbit while
// keeping generous surrounding margin so blurred sibling sessions remain visible.
func (s *reactCanvasState) fitOrbit(threadID string, immediate bool) {
	if s.width <= 0 || s.height <= 0 {
		return
	}
	var target *reactSessionOrbit
	for i := range s.orbits {
		if s.orbits[i].threadID == threadID {
			target = &s.orbits[i]
			break
		}
	}
	if target == nil {
		return
	}
	savedZ, savedPX, savedPY := s.zoom, s.panX, s.panY
	s.zoom, s.panX, s.panY = 1, 0, 0
	center := s.projectPoint(target.cx, target.cy, target.cz)
	cx, cy := center.sx-s.width/2, center.sy-s.height/2
	s.zoom, s.panX, s.panY = savedZ, savedPX, savedPY

	span := (target.outerRingR + 58) * 2
	availW := math.Max(160, s.width*0.62)
	availH := math.Max(160, s.height*0.62)
	zoom := clampF(math.Min(availW/span, availH/span), 0.75, 1.55)
	s.targetZoom = zoom
	s.targetPanX = -cx * zoom
	s.targetPanY = -cy*zoom - 8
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

	s.ensureProjected()
	return moving
}

func (s *reactCanvasState) ensureProjected() {
	cam := projCameraState{
		width:  s.width,
		height: s.height,
		panX:   s.panX,
		panY:   s.panY,
		zoom:   s.zoom,
		yaw:    s.yaw,
		pitch:  s.pitch,
		is3D:   s.is3D,
	}
	if s.projValid && s.projCam == cam && len(s.screenPts) == len(s.nodes) {
		return
	}
	if len(s.screenPts) != len(s.nodes) {
		s.screenPts = make([]projectedPoint, len(s.nodes))
	}
	for i, nd := range s.nodes {
		s.screenPts[i] = s.projectPoint(nd.x, nd.y, nd.z)
	}
	s.projCam = cam
	s.projValid = true
}

func (s *reactCanvasState) screenRadius(i int) float64 {
	r := s.nodes[i].radius
	if s.is3D {
		persp := s.screenPts[i].scale / math.Max(0.005, s.zoom)
		r *= clampF(persp, 0.65, 1.4)
	}
	if s.zoom < 0.28 {
		t := clampF(s.zoom/0.28, 0.0, 1.0)
		r *= 0.25 + 0.35*t
		minR := 1.4 + 2.1*t
		if s.nodes[i].selected || s.nodes[i].hovered {
			minR = math.Max(minR, 4.5)
		}
		return math.Max(minR, r)
	}
	r *= clampF(s.zoom, 0.58, 1.25)
	return math.Max(3.5, r)
}

func (s *reactCanvasState) hitTest(x, y float64) int {
	s.ensureProjected()
	best := -1
	bestDist := math.Inf(1)
	for i := range s.nodes {
		if i >= len(s.screenPts) {
			break
		}
		pt := s.screenPts[i]
		r := math.Max(11.0, s.screenRadius(i)+5)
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

func (s *reactCanvasState) minAllowedZoom() float64 {
	lo := 0.03
	if s.fitZoom > 0 && s.fitZoom*0.35 < lo {
		lo = s.fitZoom * 0.35
	}
	return math.Max(0.005, lo)
}

func (s *reactCanvasState) Zoom() float32 {
	if s.zoom <= 0 {
		return 1
	}
	return float32(s.zoom)
}

func (s *reactCanvasState) ZoomBy(factor float64) {
	if !s.ready || s.width <= 0 || s.height <= 0 {
		return
	}
	s.userInteracted = true
	s.zoomAt(s.width/2, s.height/2, factor, true)
}

func (s *reactCanvasState) zoomAt(x, y, factor float64, animated bool) {
	fromZoom, fromPX, fromPY := s.zoom, s.panX, s.panY
	if animated {
		fromZoom, fromPX, fromPY = s.targetZoom, s.targetPanX, s.targetPanY
	}
	nextZoom := clampF(fromZoom*factor, s.minAllowedZoom(), 8.0)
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

func (s *reactCanvasState) handleInput(ev ui.InputEvent, onSelect func(nodeID, threadID string)) bool {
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
				nd := s.nodes[hit].data
				onSelect(nd.ID, nd.ThreadID)
			} else if hit < 0 && s.pressClicks >= 2 {
				s.Fit()
			} else if hit < 0 && onSelect != nil {
				onSelect("", "")
			}
		}
		s.hovered = s.hitTest(x, y)
		return true
	}
	return false
}

func (s *reactCanvasState) draw(pt *ui.Painter, r ui.Rect, p deskColors) {
	now := pt.Now()
	if now != s.lastAdv || !s.ready || s.width != float64(r.W) || s.height != float64(r.H) {
		s.lastAdv = now
		if s.advance(now, float64(r.W), float64(r.H)) {
			pt.AnimationFrame()
		}
	}
	if len(s.nodes) == 0 || !s.ready {
		return
	}
	s.ensureProjected()

	sc := pt.Scale()
	if sc <= 0 {
		sc = 1
	}
	x0 := math.Round(float64(r.X * sc))
	y0 := math.Round(float64(r.Y * sc))
	x1 := math.Round(float64((r.X + r.W) * sc))
	y1 := math.Round(float64((r.Y + r.H) * sc))
	pw := int(x1 - x0)
	ph := int(y1 - y0)
	if pw <= 0 || ph <= 0 {
		return
	}

	cw, ch := 0, 0
	if s.layerCanvas != nil {
		cw, ch = s.layerCanvas.Size()
	}
	if s.layerCanvas == nil || cw != pw || ch != ph {
		s.layerCanvas = ui.NewCanvas(pw, ph)
		s.layerValid = false
	}

	key := reactLayerKey{
		topoKey:  s.topoKey,
		styleKey: s.styleKey,
		zoom:     s.zoom,
		panX:     s.panX,
		panY:     s.panY,
		yaw:      s.yaw,
		pitch:    s.pitch,
		hovered:  s.hovered,
		pw:       pw,
		ph:       ph,
		scale:    sc,
		rect:     r,
		is3D:     s.is3D,
		dark:     s.dark,
		palette:  p,
	}
	makeRoomRetry := s.layerValid && s.layerPaintedBuild == s.buildSeq && now.Equal(s.layerPaintedNow)
	if !s.layerValid || s.layerKey != key || makeRoomRetry {
		s.layerCanvas.Draw(pt, func(cp *ui.Painter) {
			cp.Transform(ui.Translation(-float32(x0), -float32(y0)), 0, 0, func() {
				sp := scaledPainter{pt: cp, sc: sc}
				sp.Clip(r, 0, func() {
					s.paint(sp, r, p)
				})
			})
		})
		s.layerKey = key
		s.layerValid = true
		s.layerPaintedBuild = s.buildSeq
		s.layerPaintedNow = now
	}
	pt.Image(s.layerCanvas.Bitmap(), r, ui.FillBox)
}

func (s *reactCanvasState) paint(pt scaledPainter, r ui.Rect, p deskColors) {
	ox, oy := float64(r.X), float64(r.Y)
	sc := float64(pt.sc)
	canvasBg := p.Canvas.Mix(p.Sidebar, 0.55)
	multi := len(s.orbits) > 1

	// Determine active session spotlight (blur all other sessions!) and node spotlight.
	focusNode := -1
	activeThread := s.focusedThread
	for i, nd := range s.nodes {
		if nd.selected {
			focusNode = i
			if activeThread == "" {
				activeThread = nd.data.ThreadID
			}
			break
		}
	}
	if focusNode < 0 && s.hovered >= 0 {
		focusNode = s.hovered
		if activeThread == "" && multi {
			activeThread = s.nodes[s.hovered].data.ThreadID
		}
	}
	hasSessionFocus := multi && activeThread != ""
	touchedNode := map[int]bool{}
	if focusNode >= 0 {
		touchedNode[focusNode] = true
		for _, e := range s.edges {
			if e.srcIdx == focusNode || e.dstIdx == focusNode {
				touchedNode[e.srcIdx] = true
				touchedNode[e.dstIdx] = true
			}
		}
	}

	// 0. Reference geometry:
	//    - 3D perspective ground grid
	//    - Soft orbital arc rings & session halos (non-focused sessions blur softly away!)
	if s.is3D {
		minX, minY, minZ := math.Inf(1), math.Inf(1), math.Inf(1)
		maxX, maxY := math.Inf(-1), math.Inf(-1)
		for _, nd := range s.nodes {
			minX, maxX = min(minX, nd.x), max(maxX, nd.x)
			minY, maxY = min(minY, nd.y), max(maxY, nd.y)
			minZ = min(minZ, nd.z)
		}
		extent := math.Max(180, math.Max(maxX-minX, maxY-minY)*0.58+56)
		midX, midY := (minX+maxX)/2, (minY+maxY)/2
		groundZ := minZ - 34.0
		gridCol := p.Border.Alpha(0.32)
		for i := -4; i <= 4; i++ {
			t := float64(i) / 4.0
			a := s.projectPoint(midX+t*extent, midY-extent, groundZ)
			b := s.projectPoint(midX+t*extent, midY+extent, groundZ)
			drawSegmentScaled(pt, a.sx+ox, a.sy+oy, b.sx+ox, b.sy+oy, 0.75, gridCol)
			c := s.projectPoint(midX-extent, midY+t*extent, groundZ)
			d := s.projectPoint(midX+extent, midY+t*extent, groundZ)
			drawSegmentScaled(pt, c.sx+ox, c.sy+oy, d.sx+ox, d.sy+oy, 0.75, gridCol)
		}
	}

	vpMinX, vpMaxX := ox-40, ox+float64(r.W)+40
	vpMinY, vpMaxY := oy-40, oy+float64(r.H)+40
	massiveGalaxy := len(s.orbits) > 60 && s.zoom < 0.55

	orbitTitleBoxes := make([]ui.Rect, 0, min(len(s.orbits), 32))
	const maxOrbitTitles = 24
	for oi := range s.orbits {
		ob := &s.orbits[oi]
		otherBlurred := hasSessionFocus && ob.threadID != activeThread
		isFocusedOrbit := hasSessionFocus && ob.threadID == activeThread

		cPt := s.projectPoint(ob.cx, ob.cy, ob.cz)
		scx, scy := cPt.sx+ox, cPt.sy+oy
		haloR := ob.outerRingR + 24
		screenHaloR := haloR * cPt.scale
		if scx+screenHaloR < vpMinX || scx-screenHaloR > vpMaxX || scy+screenHaloR < vpMinY || scy-screenHaloR > vpMaxY {
			continue
		}

		// Fast GPU circle LOD for distant unfocused mini-orbits in massive galaxies.
		if massiveGalaxy && !isFocusedOrbit {
			fillA := float32(0.08)
			if s.dark {
				fillA = 0.11
			}
			if otherBlurred {
				fillA = 0.02
			}
			rad := math.Max(3.0, screenHaloR)
			pt.Fill(ui.Rect{X: float32(scx - rad), Y: float32(scy - rad), W: float32(2 * rad), H: float32(2 * rad)}, ob.color.Alpha(fillA), float32(rad))
			continue
		}

		if multi {
			// Soft enclosing session halo circle + delicate inner LLM orbit ring.
			halo := new(ui.Path)
			topY := math.Inf(1)
			topX := 0.0
			const segs = 36
			for i := 0; i <= segs; i++ {
				ang := float64(i) / float64(segs) * 2 * math.Pi
				gp := s.projectPoint(ob.cx+math.Cos(ang)*haloR, ob.cy+math.Sin(ang)*haloR, ob.cz)
				px, py := gp.sx+ox, gp.sy+oy
				if py < topY {
					topY = py
					topX = px
				}
				if i == 0 {
					halo.MoveTo(float32(px*sc), float32(py*sc))
				} else {
					halo.LineTo(float32(px*sc), float32(py*sc))
				}
			}
			halo.Close()

			fillA := float32(0.045)
			strokeA := float32(0.20)
			if s.dark {
				fillA = 0.07
				strokeA = 0.25
			}
			if isFocusedOrbit {
				fillA += 0.045
				strokeA += 0.22
			} else if otherBlurred {
				fillA = 0.012
				strokeA = 0.055
			}
			pt.FillPath(halo, ob.color.Alpha(fillA))
			pt.StrokePath(halo, 1, ob.color.Alpha(strokeA))

			// Session title cleanly above its orbital halo (hidden/faded on blurred other sessions).
			if ob.fittedTitle != "" && !otherBlurred && (isFocusedOrbit || len(orbitTitleBoxes) < maxOrbitTitles) {
				lx := float32(topX) - ob.titleWidth/2
				ly := float32(topY) - 22
				minLX := float32(ox + 12)
				maxLX := float32(ox+float64(r.W)-12) - ob.titleWidth
				if maxLX >= minLX {
					lx = max(minLX, min(maxLX, lx))
				}
				box := ui.Rect{X: lx - 6, Y: ly - 4, W: ob.titleWidth + 12, H: 20}
				collides := false
				if !isFocusedOrbit {
					for _, prev := range orbitTitleBoxes {
						if rectsOverlap(box, prev) {
							collides = true
							break
						}
					}
				}
				if !collides {
					col := ob.color.Mix(p.Muted, 0.30)
					if isFocusedOrbit {
						col = p.Ink
					}
					pt.RichText(lx, ly, 0, ui.Span{Text: ob.fittedTitle, Size: 12, Weight: 500, Color: col})
					orbitTitleBoxes = append(orbitTitleBoxes, box)
				}
			}
		}

		// Delicate inner & outer orbital arc traces.
		arcAlpha := float32(0.32)
		if otherBlurred {
			arcAlpha = 0.05
		}
		guide := new(ui.Path)
		const segs = 48
		for i := 0; i <= segs; i++ {
			f := float64(i) / float64(segs)
			ang := ob.arcStart + f*ob.arcSpan
			z := ob.cz
			if !multi && s.is3D {
				z = (f-0.5)*110.0 - 14
			}
			gp := s.projectPoint(ob.cx+math.Cos(ang)*ob.innerRingR, ob.cy+math.Sin(ang)*ob.innerRingR, z)
			if i == 0 {
				guide.MoveTo(float32((gp.sx+ox)*sc), float32((gp.sy+oy)*sc))
			} else {
				guide.LineTo(float32((gp.sx+ox)*sc), float32((gp.sy+oy)*sc))
			}
		}
		pt.StrokePath(guide, 1.0, p.Border.Alpha(arcAlpha))
	}

	// 1. Paint orbital chord hyperedges & Function rim arcs & workspace bridges.
	for _, e := range s.edges {
		src, dst := s.nodes[e.srcIdx], s.nodes[e.dstIdx]
		spA, spB := s.screenPts[e.srcIdx], s.screenPts[e.dstIdx]
		x0, y0 := spA.sx+ox, spA.sy+oy
		x1, y1 := spB.sx+ox, spB.sy+oy
		if (x0 < vpMinX && x1 < vpMinX) || (x0 > vpMaxX && x1 > vpMaxX) ||
			(y0 < vpMinY && y1 < vpMinY) || (y0 > vpMaxY && y1 > vpMaxY) {
			continue
		}

		ob := &s.orbits[src.sessionIdx]
		isMuted := src.muted || dst.muted
		otherSessionBlurred := hasSessionFocus && (src.data.ThreadID != activeThread || dst.data.ThreadID != activeThread)
		touchesFocusNode := focusNode >= 0 && (e.srcIdx == focusNode || e.dstIdx == focusNode)

		if massiveGalaxy && !touchesFocusNode && (!hasSessionFocus || otherSessionBlurred) {
			if e.data.Kind == "continues" {
				continue
			}
			dx, dy := x1-x0, y1-y0
			if dx*dx+dy*dy < 9.0 {
				continue
			}
			col := p.Ink.Alpha(0.18)
			if otherSessionBlurred {
				col = p.Border.Alpha(0.05)
			} else if e.data.Kind == "function" {
				col = p.Warn.Alpha(0.38)
			}
			drawSegmentScaled(pt, x0, y0, x1, y1, 0.9, col)
			continue
		}

		cPt := s.projectPoint(ob.cx, ob.cy, ob.cz)
		centerX, centerY := cPt.sx+ox, cPt.sy+oy

		var col ui.Color
		var width float32
		switch e.data.Kind {
		case "continues":
			col = p.BorderStrong.Alpha(0.28)
			width = 1.0
		case "context_input":
			col = p.LayerE.Alpha(0.22)
			width = 1.0
		case "submitted_input":
			col = p.Ink.Alpha(0.32)
			width = 1.2
		case "generated_output":
			col = p.LayerE.Alpha(0.62)
			width = 1.45
		case "function":
			col = p.Warn.Alpha(0.80)
			width = 1.65
		case "consumes_checkpoint":
			col = p.Ink.Alpha(0.75)
			width = 1.45
		case "history_anchor":
			col = p.Muted.Alpha(0.55)
			width = 1.15
		default:
			col = p.Muted.Alpha(0.35)
			width = 1.15
		}

		if otherSessionBlurred {
			// Softly blur/fade every other session when one session is focused!
			col = col.Alpha(0.05)
			width = 0.85
		} else if isMuted {
			col = col.Alpha(0.14)
		} else if focusNode >= 0 {
			if touchesFocusNode {
				switch e.data.Kind {
				case "context_input", "submitted_input", "generated_output":
					col = p.LayerE.Alpha(0.92)
				case "function":
					col = p.Warn
				default:
					col = p.Ink.Alpha(0.92)
				}
				width = max(width+0.5, 1.9)
			} else if hasSessionFocus {
				// Inside the focused session, non-selected edges stay calmly readable.
				col = col.Alpha(0.38)
			} else {
				col = col.Alpha(0.09)
			}
		}

		path := new(ui.Path)
		path.MoveTo(float32(x0*sc), float32(y0*sc))
		if e.data.Dashed {
			path.Dash(0, float32(5*sc), float32(4*sc))
		}

		switch e.data.Kind {
		case "function":
			midAng := (src.angle + dst.angle) / 2
			midR := (src.orbitR + dst.orbitR) / 2
			ctrlPt := s.projectPoint(ob.cx+math.Cos(midAng)*midR*1.04, ob.cy+math.Sin(midAng)*midR*1.04, (src.z+dst.z)/2)
			cx, cy := ctrlPt.sx+ox, ctrlPt.sy+oy
			path.QuadTo(float32(cx*sc), float32(cy*sc), float32(x1*sc), float32(y1*sc))
			pt.StrokePath(path, width, col)

			if !otherSessionBlurred {
				tx, ty := x1-cx, y1-cy
				d := math.Hypot(tx, ty)
				if d > 1 {
					ux, uy := tx/d, ty/d
					radB := s.screenRadius(e.dstIdx) + 3.5
					tipX, tipY := x1-ux*radB, y1-uy*radB
					arrow := new(ui.Path)
					arrow.MoveTo(float32((tipX-ux*5.5-uy*3)*sc), float32((tipY-uy*5.5+ux*3)*sc))
					arrow.LineTo(float32(tipX*sc), float32(tipY*sc))
					arrow.LineTo(float32((tipX-ux*5.5+uy*3)*sc), float32((tipY-uy*5.5-ux*3)*sc))
					pt.StrokePath(arrow, width, col)
				}
			}

		case "context_input", "submitted_input":
			pull := 0.30
			if e.data.Kind == "context_input" {
				pull = 0.52
			}
			mx, my := (x0+x1)/2, (y0+y1)/2
			cx := mx + (centerX-mx)*pull
			cy := my + (centerY-my)*pull
			path.QuadTo(float32(cx*sc), float32(cy*sc), float32(x1*sc), float32(y1*sc))
			pt.StrokePath(path, width, col)

		case "generated_output":
			midAng := (src.angle + dst.angle) / 2
			midR := (src.orbitR + dst.orbitR) / 2
			ctrlPt := s.projectPoint(ob.cx+math.Cos(midAng)*midR*0.95, ob.cy+math.Sin(midAng)*midR*0.95, (src.z+dst.z)/2)
			path.QuadTo(float32((ctrlPt.sx+ox)*sc), float32((ctrlPt.sy+oy)*sc), float32(x1*sc), float32(y1*sc))
			pt.StrokePath(path, width, col)

		default:
			mx, my := (x0+x1)/2, (y0+y1)/2
			path.QuadTo(float32(mx*sc), float32(my*sc), float32(x1*sc), float32(y1*sc))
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
	dedupNodes := len(s.nodes) > 1000 && s.zoom < 0.35
	var rMaskCols int
	if dedupNodes {
		rMaskCols = int(r.W)/2 + 2
		rMaskRows := int(r.H)/2 + 2
		words := (rMaskCols*rMaskRows + 63) / 64
		if cap(s.paintMask) < words {
			s.paintMask = make([]uint64, words)
		} else {
			s.paintMask = s.paintMask[:words]
			clear(s.paintMask)
		}
	}
	for _, i := range order {
		nd := s.nodes[i]
		sp := s.screenPts[i]
		cx, cy := sp.sx+ox, sp.sy+oy
		rad := s.screenRadius(i)
		if cx+rad < vpMinX || cx-rad > vpMaxX || cy+rad < vpMinY || cy-rad > vpMaxY {
			continue
		}
		otherBlurred := hasSessionFocus && nd.data.ThreadID != activeThread
		if dedupNodes && !nd.selected && !nd.hovered && (!hasSessionFocus || otherBlurred) {
			gx := int(sp.sx) / 2
			gy := int(sp.sy) / 2
			if gx >= 0 && gy >= 0 && gx < rMaskCols {
				bit := gy*rMaskCols + gx
				wIdx := bit >> 6
				if wIdx >= 0 && wIdx < len(s.paintMask) {
					m := uint64(1) << (uint(bit) & 63)
					if s.paintMask[wIdx]&m != 0 {
						continue
					}
					s.paintMask[wIdx] |= m
				}
			}
		}
		dimmed := nd.muted || otherBlurred || (!hasSessionFocus && focusNode >= 0 && !touchedNode[i])

		if nd.data.Kind == "hyperedge" {
			ringCol := p.LayerE
			if nd.selected {
				ringCol = p.Ink
			} else if otherBlurred {
				ringCol = p.Border.Alpha(0.28)
			} else if dimmed {
				ringCol = p.BorderStrong.Alpha(0.45)
			}
			if nd.selected {
				selR := rad + 4.5
				pt.Fill(ui.Rect{X: float32(cx - selR), Y: float32(cy - selR), W: float32(2 * selR), H: float32(2 * selR)}, p.Ink, float32(selR))
				gapR := rad + 2.6
				pt.Fill(ui.Rect{X: float32(cx - gapR), Y: float32(cy - gapR), W: float32(2 * gapR), H: float32(2 * gapR)}, canvasBg, float32(gapR))
			}
			outer := rad + 1.6
			pt.Fill(ui.Rect{X: float32(cx - outer), Y: float32(cy - outer), W: float32(2 * outer), H: float32(2 * outer)}, ringCol, float32(outer))
			inner := max(2.0, rad-0.8)
			pt.Fill(ui.Rect{X: float32(cx - inner), Y: float32(cy - inner), W: float32(2 * inner), H: float32(2 * inner)}, canvasBg, float32(inner))
			continue
		}

		fill := nd.color
		if nd.selected {
			fill = p.Ink
		} else if otherBlurred {
			fill = fill.Mix(canvasBg, 0.80)
		} else if dimmed {
			fill = fill.Mix(canvasBg, 0.65)
		}
		if len(nd.data.DiaryDocs) > 0 && !nd.selected && !dimmed {
			haloR := rad + 3.6
			pt.Fill(ui.Rect{X: float32(cx - haloR), Y: float32(cy - haloR), W: float32(2 * haloR), H: float32(2 * haloR)}, p.Ink.Alpha(0.24), float32(haloR))
			gapR := rad + 2.2
			pt.Fill(ui.Rect{X: float32(cx - gapR), Y: float32(cy - gapR), W: float32(2 * gapR), H: float32(2 * gapR)}, canvasBg, float32(gapR))
		}
		soften := float32(0)
		if s.is3D && !nd.selected && !nd.hovered {
			soften = float32(clampF((sp.camZ+60)/520.0*0.24, 0, 0.25))
		}
		drawSunbeamNodeScaled(pt, cx, cy, rad, fill, p.Ink, canvasBg, nd.selected, nd.hovered, soften)
	}

	// 3. Collision-free node thumbnail labels:
	//    - In merged overview (no session focused): keep the canvas calm by showing
	//      session titles above each halo + hovered node label (node thumbnails
	//      snap into full view the instant you focus/click a session!).
	//    - In single-session OR focused-session view: show crisp thumbnails on
	//      every node of the focused session, while hiding blurred other-session labels!
	if multi && !hasSessionFocus && s.hovered < 0 {
		return
	}

	placed := make([]ui.Rect, 0, len(orbitTitleBoxes)+len(s.nodes)+24)
	placed = append(placed, orbitTitleBoxes...)
	if len(s.nodes) <= 600 {
		for i := range s.nodes {
			if multi && s.nodes[i].data.ThreadID != activeThread {
				continue
			}
			sp := s.screenPts[i]
			rad := float32(s.screenRadius(i)) + 1
			placed = append(placed, ui.Rect{
				X: float32(sp.sx+ox) - rad,
				Y: float32(sp.sy+oy) - rad,
				W: 2 * rad,
				H: 2 * rad,
			})
		}
	}
	maxNodeLabelsDrawn := 48
	if len(s.nodes) > 80 {
		maxNodeLabelsDrawn = 12
	}
	drawnNodeLabels := 0
	labelOrder := make([]int, 0, len(s.nodes))
	for i := range s.nodes {
		if s.nodes[i].shortLabel != "" {
			labelOrder = append(labelOrder, i)
		}
	}
	labelPriority := func(nd reactSimNode) int {
		if nd.selected {
			return 100
		}
		if nd.hovered {
			return 80
		}
		if len(nd.data.DiaryDocs) > 0 || nd.data.Kind == "checkpoint" {
			return 30
		}
		if nd.data.Kind == "query" {
			return 20
		}
		if nd.data.Kind == "hyperedge" {
			return 3
		}
		return 10
	}
	sort.Slice(labelOrder, func(a, b int) bool {
		na, nb := s.nodes[labelOrder[a]], s.nodes[labelOrder[b]]
		pa, pb := labelPriority(na), labelPriority(nb)
		if pa != pb {
			return pa > pb
		}
		return na.data.Step < nb.data.Step
	})
	// Within each equal-priority tier, visit start, end, midpoint, quartiles, etc.
	// so dense orbital rings get evenly distributed milestone labels around all 360°
	// instead of clustering exclusively at the start of the arc.
	spreadKey := func(pos, n int) uint32 {
		if pos == 0 {
			return 0
		}
		if pos == n-1 {
			return 1
		}
		q := uint16(uint64(pos) * 65535 / uint64(max(1, n-1)))
		var rev uint16
		for b := 0; b < 16; b++ {
			rev = (rev << 1) | (q & 1)
			q >>= 1
		}
		return 2 + uint32(rev)
	}
	for start := 0; start < len(labelOrder); {
		p0 := labelPriority(s.nodes[labelOrder[start]])
		end := start + 1
		for end < len(labelOrder) && labelPriority(s.nodes[labelOrder[end]]) == p0 {
			end++
		}
		if tierLen := end - start; tierLen > 4 {
			tier := append([]int(nil), labelOrder[start:end]...)
			type keyed struct {
				idx int
				key uint32
			}
			ks := make([]keyed, tierLen)
			for k, idx := range tier {
				ks[k] = keyed{idx: idx, key: spreadKey(k, tierLen)}
			}
			sort.Slice(ks, func(a, b int) bool { return ks[a].key < ks[b].key })
			for k, item := range ks {
				labelOrder[start+k] = item.idx
			}
		}
		start = end
	}

	for _, i := range labelOrder {
		nd := s.nodes[i]
		if !nd.selected && !nd.hovered && drawnNodeLabels >= maxNodeLabelsDrawn {
			continue
		}
		if multi && nd.data.ThreadID != activeThread && !nd.hovered {
			continue
		}
		ob := &s.orbits[nd.sessionIdx]
		cPt := s.projectPoint(ob.cx, ob.cy, ob.cz)
		centerX, centerY := cPt.sx+ox, cPt.sy+oy

		sp := s.screenPts[i]
		cx, cy := sp.sx+ox, sp.sy+oy
		rad := s.screenRadius(i)
		dimmed := nd.muted || (!hasSessionFocus && focusNode >= 0 && !touchedNode[i])

		dx, dy := cx-centerX, cy-centerY
		d := math.Hypot(dx, dy)
		ux, uy := 0.0, 1.0
		if d > 1 {
			ux, uy = dx/d, dy/d
		}
		var lx, ly float32
		if nd.data.Kind == "hyperedge" {
			lx = float32(cx-ux*(rad+18)) - nd.labelWidth/2
			ly = float32(cy-uy*(rad+18)) - 6
		} else {
			clearR := rad + 10 + max(0, (ob.outerRingR-nd.orbitR)*sp.scale)
			ax := cx + ux*clearR
			ay := cy + uy*clearR
			if ux >= 0.25 {
				lx = float32(ax)
			} else if ux <= -0.25 {
				lx = float32(ax) - nd.labelWidth
			} else {
				lx = float32(ax) - nd.labelWidth/2
			}
			if uy <= -0.18 {
				ly = float32(ay - 13)
			} else if uy >= 0.18 {
				ly = float32(ay)
			} else {
				ly = float32(ay - 6.5)
			}
		}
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
		drawnNodeLabels++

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
