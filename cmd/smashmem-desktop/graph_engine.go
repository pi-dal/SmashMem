package main

import (
	"fmt"
	"hash/fnv"
	"hash/maphash"
	"math"
	"slices"
	"sort"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components/gesture"
	"github.com/pi-dal/smashmem/internal/store"
)

var graphHashSeed = maphash.MakeSeed()

const (
	geMinZoom        = 0.008
	geMaxZoom        = 10.0
	geDefaultYaw     = 0.62
	geDefaultPitch   = 0.44
	geFocalLength    = 780.0
	geFitPadding     = 64.0
	geClickTolerance = 4.0
	geLabelMaxWidth  = 144.0
	geLabelSize      = 11.5
	geLabelGap       = 6.0
	geClusterSize    = 12.0
)

type graphClusterSummary struct {
	ID      int
	Label   string
	HubID   string
	Layer   string
	Count   int
	Members []string
	Color   ui.Color
}

type simNode struct {
	id, label, layer, subKind string
	clusterKey                string
	rawIdx                    int
	x, y, z                   float64
	vx, vy                    float64
	pinned                    bool
	cluster                   int
	degree                    int
	isHub                     bool
	baseColor                 ui.Color
	fillColor                 ui.Color
	labelColor                ui.Color
	diameter                  float32
	highlighted               bool
	selected                  bool
	dimmed                    bool
	fitted                    string
	fittedWidth               float32
	measuredFor               string
}

type simEdge struct {
	source, target    int
	kind              string
	origin            string // execution | authored | inferred | extension
	crossLayer        bool
	propagatesClosure bool
	interCluster      bool
	highlighted       bool
	dimmed            bool
	color             ui.Color
	width             float32
	opacity           float32
}

type simCluster struct {
	id          int
	label       string
	hubIndex    int
	layer       string
	members     []int
	cx, cy, cz  float64
	radius      float64
	color       ui.Color
	fittedLabel string
	labelWidth  float32

	hullProjGen uint64
	hullOX      float64
	hullOY      float64
	hullScale   float32
	hullPath    *ui.Path
	hullTopX    float64
	hullTopY    float64
}

type projectedPoint struct {
	sx, sy float64
	camZ   float64
	scale  float64
}

type projCameraState struct {
	posGen                        uint64
	width, height, panX, panY     float64
	zoom, yaw, pitch, worldRadius float64
	is3D                          bool
}

type graphLayerKey struct {
	topoKey  uint64
	labelKey uint64
	styleKey uint64
	projGen  uint64
	hovered  int
	pw, ph   int
	scale    float32
	rect     ui.Rect
	is3D     bool
	dark     bool
	palette  deskColors
}

type depthEdge struct {
	idx  int
	camZ float64
}

type labelCandidate struct {
	idx      int
	priority float64
	force    bool
}

type geGesture uint8

const (
	geGestureNone geGesture = iota
	geGesturePan
	geGestureOrbit
	geGestureNodePending
	geGestureNode
)

type clusterGraphState struct {
	initialized              bool
	topoKey                  uint64
	labelKey                 uint64
	styleKey                 uint64
	rawNodeCount             int
	rawEdgeCount             int
	isRoot                   bool
	is3D                     bool
	dark                     bool
	hasExplicitCluster       bool
	hasInferredEdge          bool
	hasSpotlight             bool
	hasSelectedOrHighlighted bool

	nodes           []simNode
	nodeIndex       map[string]int
	nodeRawDegree   []int
	denseLabelNodes []int
	edges           []simEdge
	clusters        []simCluster
	adj             [][]int
	paintMask       []uint64

	// World coordinate bounds (updated on layout geometry changes)
	boundsValid            bool
	boundsMinX, boundsMaxX float64
	boundsMinY, boundsMaxY float64
	boundsMinZ             float64

	// 2D & 3D camera state
	panX, panY         float64
	zoom, targetZoom   float64
	fitZoom            float64
	worldRadius        float64
	targetPanX         float64
	targetPanY         float64
	yaw, pitch         float64
	targetYaw          float64
	targetPitch        float64
	width, height      float64
	ready, settled     bool
	simAlpha           float64
	userInteracted     bool
	lastFrame, lastAdv time.Time
	reduceMotion       bool

	// Hover & gesture state
	hovered     int
	gesture     geGesture
	dragIndex   int
	startX      float64
	startY      float64
	lastX       float64
	lastY       float64
	moved       bool
	pressClicks int
	nav         gesture.Navigation

	// Cached screen projections & reusable paint scratch buffers
	posGen        uint64
	projGen       uint64
	projValid     bool
	projCam       projCameraState
	screenPts     []projectedPoint
	hullPtsBuf    []vec2
	placedLabels  []ui.Rect
	clusterTitled []bool
	labelCands    []labelCandidate
	labelPlaced   []ui.Rect
	depthProjGen  uint64
	depthIsRoot   bool
	depthClusters []int
	depthEdges    []depthEdge
	depthNodes    []int

	// Retained offscreen GPU/raster layer invalidated on any data/style/camera/hover/rect change
	buildSeq          uint64
	layerCanvas       *ui.Canvas
	layerValid        bool
	layerKey          graphLayerKey
	layerPaintedBuild uint64
	layerPaintedNow   time.Time
}

func (s *clusterGraphState) init() {
	if s.initialized {
		return
	}
	s.initialized = true
	s.zoom, s.targetZoom = 1, 1
	s.yaw, s.targetYaw = geDefaultYaw, geDefaultYaw
	s.pitch, s.targetPitch = geDefaultPitch, geDefaultPitch
	s.hovered = -1
}

func (s *clusterGraphState) Hovered() string {
	if s.hovered < 0 || s.hovered >= len(s.nodes) {
		return ""
	}
	return s.nodes[s.hovered].id
}

func (s *clusterGraphState) Zoom() float32 {
	return float32(s.zoom)
}

func (s *clusterGraphState) Settled() bool {
	return s.settled
}

func (s *clusterGraphState) ClusterCount() int {
	return len(s.clusters)
}

func (s *clusterGraphState) Clusters() []graphClusterSummary {
	out := make([]graphClusterSummary, 0, len(s.clusters))
	for _, cl := range s.clusters {
		hubID := ""
		if cl.hubIndex >= 0 && cl.hubIndex < len(s.nodes) {
			hubID = s.nodes[cl.hubIndex].id
		}
		members := make([]string, 0, len(cl.members))
		for _, idx := range cl.members {
			members = append(members, s.nodes[idx].id)
		}
		out = append(out, graphClusterSummary{
			ID:      cl.id,
			Label:   cl.label,
			HubID:   hubID,
			Layer:   cl.layer,
			Count:   len(cl.members),
			Members: members,
			Color:   cl.color,
		})
	}
	return out
}

func (s *clusterGraphState) Fit() {
	if s.is3D {
		s.targetYaw = geDefaultYaw
		s.targetPitch = geDefaultPitch
		if s.reduceMotion {
			s.yaw, s.pitch = s.targetYaw, s.targetPitch
		}
	}
	s.fitCamera(false)
}

// NodeColor returns the resolved display color for node id on the canvas.
func (s *clusterGraphState) NodeColor(id string) (ui.Color, bool) {
	if idx, ok := s.nodeIndex[id]; ok && idx >= 0 && idx < len(s.nodes) {
		return s.nodes[idx].baseColor, true
	}
	return ui.Color{}, false
}

func (s *clusterGraphState) isSyncedWith(g store.ThreeLayerGraph) bool {
	return s.initialized && s.rawNodeCount == len(g.Nodes) && s.rawEdgeCount == len(g.Edges)
}

func (s *clusterGraphState) lookupRawNode(rawNodes []store.GraphNode, id string) (store.GraphNode, bool) {
	if idx, ok := s.nodeIndex[id]; ok && idx >= 0 && idx < len(s.nodes) {
		rawIdx := s.nodes[idx].rawIdx
		if rawIdx >= 0 && rawIdx < len(rawNodes) && rawNodes[rawIdx].ID == id {
			return rawNodes[rawIdx], true
		}
	}
	return store.GraphNode{}, false
}

func (s *clusterGraphState) rawDegree(id string) int {
	if idx, ok := s.nodeIndex[id]; ok && idx >= 0 && idx < len(s.nodeRawDegree) {
		return s.nodeRawDegree[idx]
	}
	return 0
}

func (s *clusterGraphState) hasInferred(rawEdges []store.GraphEdge) bool {
	if s.initialized && s.rawEdgeCount == len(rawEdges) {
		return s.hasInferredEdge
	}
	for i := range rawEdges {
		if rawEdges[i].Origin == "inferred" {
			return true
		}
	}
	return false
}

// clusterTintColor returns an 8-tone, Sunbeam warm-ink-harmonized community
// palette derived strictly from active theme tokens so dense graphs remain
// clearly distinguishable even when every node shares the same SubKind.
func clusterTintColor(p deskColors, idx int) ui.Color {
	palette := []ui.Color{
		p.Link,                     // Slate indigo
		p.Ok,                       // Botanical sage
		p.Warn,                     // Warm terracotta
		p.LayerE.Mix(p.Ok, 0.52),   // Mineral teal
		p.Warn.Mix(p.Ok, 0.44),     // Warm ochre-olive
		p.Link.Mix(p.Danger, 0.46), // Plum slate
		p.Danger.Mix(p.Warn, 0.45), // Clay coral
		p.LayerE.Mix(p.Link, 0.50).Mix(p.Ink, 0.15), // Deep steel blue
	}
	return palette[idx%len(palette)]
}

func hashID(s string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	return h.Sum32()
}

func mixHash(acc, v uint64) uint64 {
	acc ^= v
	acc *= 0x9e3779b97f4a7c15
	acc = (acc ^ (acc >> 30)) * 0xbf58476d1ce4e5b9
	return acc ^ (acc >> 27)
}

func topologyAndLabelKeys(nodes []store.GraphNode, edges []store.GraphEdge, isRoot bool) (uint64, uint64) {
	topo := uint64(0x517cc1b727220a95)
	if isRoot {
		topo = mixHash(topo, 1)
	} else {
		topo = mixHash(topo, 0)
	}
	topo = mixHash(topo, uint64(len(nodes)))
	topo = mixHash(topo, uint64(len(edges)))
	labels := mixHash(uint64(0x94d049bb133111eb), uint64(len(nodes)))

	for i := range nodes {
		n := &nodes[i]
		topo = mixHash(topo, maphash.String(graphHashSeed, n.ID))
		topo = mixHash(topo, maphash.String(graphHashSeed, n.Layer))
		topo = mixHash(topo, maphash.String(graphHashSeed, n.SubKind))
		if len(n.Properties) > 0 {
			if ck, _ := n.Properties["cluster_key"].(string); ck != "" {
				topo = mixHash(topo, maphash.String(graphHashSeed, ck))
			} else {
				topo = mixHash(topo, 0)
			}
		} else {
			topo = mixHash(topo, 0)
		}
		labels = mixHash(labels, maphash.String(graphHashSeed, n.Label))
	}
	for i := range edges {
		e := &edges[i]
		topo = mixHash(topo, maphash.String(graphHashSeed, e.Source))
		topo = mixHash(topo, maphash.String(graphHashSeed, e.Target))
		topo = mixHash(topo, maphash.String(graphHashSeed, e.Kind))
		if e.Origin != "" {
			topo = mixHash(topo, maphash.String(graphHashSeed, e.Origin))
		} else {
			topo = mixHash(topo, 0)
		}
		var flags uint64
		if e.CrossLayer {
			flags |= 1
		}
		if e.PropagatesClosure {
			flags |= 2
		}
		if e.Extension {
			flags |= 4
		}
		topo = mixHash(topo, flags)
	}
	if topo == 0 {
		topo = 1
	}
	if labels == 0 {
		labels = 1
	}
	return topo, labels
}

func topologyHash(nodes []store.GraphNode, edges []store.GraphEdge, isRoot bool) uint64 {
	topo, _ := topologyAndLabelKeys(nodes, edges, isRoot)
	return topo
}

// sync reconciles application graph data, clustering, styling, and mode with
// the retained simulation and camera state. When preserveViewport is true and
// the user already adjusted the camera during a progressive Stage 1 -> Stage 2
// upgrade, the camera pan/zoom/orbit is preserved instead of snapping back.
func (s *clusterGraphState) sync(
	c *ui.Context,
	p deskColors,
	route graphLocation,
	g store.ThreeLayerGraph,
	selectedID string,
	highlights map[string]bool,
	is3D bool,
	dark bool,
	preserveViewport bool,
) {
	s.init()
	s.buildSeq++
	s.reduceMotion = c.Preferences().ReduceMotion || c.Instant()
	s.dark = dark
	modeChanged := s.is3D != is3D
	s.is3D = is3D
	isRoot := route.root()

	key, lKey := topologyAndLabelKeys(g.Nodes, g.Edges, isRoot)
	topoChanged := key != s.topoKey || s.rawNodeCount != len(g.Nodes) || s.rawEdgeCount != len(g.Edges) || s.isRoot != isRoot
	if topoChanged {
		keepCamera := preserveViewport && s.ready && s.userInteracted
		s.rebuildTopology(p, route, g)
		s.topoKey = key
		s.labelKey = lKey
		s.isRoot = isRoot
		if !keepCamera {
			s.ready = false
			s.userInteracted = false
		}
		s.lastAdv = time.Time{}
		s.hovered = -1
		s.simAlpha = 1.0
		s.settled = false
		// Run deterministic initial ticks so layout starts clustered immediately.
		ticks := 150
		switch {
		case len(s.nodes) <= 3:
			ticks = 60
		case len(s.nodes) > 2000:
			ticks = 14
		case len(s.nodes) > 800:
			ticks = 36
		case len(s.nodes) > 250:
			ticks = 70
		}
		for range ticks {
			s.stepSimulation()
		}
		s.assign3DZ(isRoot)
		s.simAlpha = 0.08
		// Large graphs (>200 nodes) are already clustered by deterministic initial
		// ticks; mark settled immediately to avoid 100+ post-open GPU frames and save energy.
		if s.reduceMotion || len(s.nodes) <= 3 || len(s.nodes) > 200 {
			s.settled = true
			s.simAlpha = 0
		}
		s.styleKey = 0
	} else {
		if lKey != s.labelKey {
			s.updateLabelsInPlace(g.Nodes, isRoot)
			s.labelKey = lKey
			s.styleKey = 0
		}
		if modeChanged {
			// Refit smoothly when switching between 2D and 3D so the whole
			// constellation stays centered in the viewport.
			s.userInteracted = false
			if s.is3D {
				s.targetYaw, s.targetPitch = geDefaultYaw, geDefaultPitch
				if s.reduceMotion {
					s.yaw, s.pitch = s.targetYaw, s.targetPitch
				}
			}
			if s.width > 0 && s.height > 0 {
				s.fitCamera(s.reduceMotion)
			}
		}
	}

	sk := computeGraphStyleKey(s.topoKey, s.labelKey, selectedID, highlights, dark, isRoot, route.focus, route.diary)
	if sk != s.styleKey {
		s.applyStyling(c, p, route, selectedID, highlights)
		s.styleKey = sk
	}
}

func (s *clusterGraphState) updateLabelsInPlace(rawNodes []store.GraphNode, isRoot bool) {
	for i := range s.nodes {
		nd := &s.nodes[i]
		if nd.rawIdx >= 0 && nd.rawIdx < len(rawNodes) {
			next := rawNodes[nd.rawIdx].Label
			if nd.label != next {
				nd.label = next
				nd.measuredFor = ""
			}
		}
	}
	if isRoot && !s.hasExplicitCluster {
		for ci := range s.clusters {
			cl := &s.clusters[ci]
			if cl.layer == "ISOLATED" || cl.hubIndex < 0 || cl.hubIndex >= len(s.nodes) {
				continue
			}
			hubLabel := s.nodes[cl.hubIndex].label
			if cl.label != hubLabel {
				cl.label = hubLabel
				cl.fittedLabel = ""
				cl.labelWidth = 0
			}
		}
	}
}

func computeGraphStyleKey(topo, labelKey uint64, selectedID string, highlights map[string]bool, dark, isRoot bool, focus, diary string) uint64 {
	acc := mixHash(0x243f6a8885a308d3, topo)
	acc = mixHash(acc, labelKey)
	acc = mixHash(acc, maphash.String(graphHashSeed, selectedID))
	acc = mixHash(acc, maphash.String(graphHashSeed, focus))
	acc = mixHash(acc, maphash.String(graphHashSeed, diary))
	var flags uint64
	if dark {
		flags |= 1
	}
	if isRoot {
		flags |= 2
	}
	acc = mixHash(acc, flags)
	// Order-independent XOR/sum/count accumulator for highlight map.
	var hx, hs, hc uint64
	for id, on := range highlights {
		if !on {
			continue
		}
		v := maphash.String(graphHashSeed, id)
		hx ^= v
		hs += v
		hc++
	}
	acc = mixHash(acc, hx)
	acc = mixHash(acc, hs)
	acc = mixHash(acc, hc)
	if acc == 0 {
		acc = 1
	}
	return acc
}

func (s *clusterGraphState) rebuildTopology(p deskColors, route graphLocation, g store.ThreeLayerGraph) {
	nCount := len(g.Nodes)
	index := make(map[string]int, nCount)
	nodes := make([]simNode, 0, nCount)
	hasExplicit := false
	for rawI := range g.Nodes {
		n := &g.Nodes[rawI]
		if n.ID == "" {
			continue
		}
		if prev, dup := index[n.ID]; dup {
			nodes[prev].rawIdx = rawI
			continue
		}
		index[n.ID] = len(nodes)
		var ck string
		if len(n.Properties) > 0 {
			ck, _ = n.Properties["cluster_key"].(string)
		}
		if ck != "" {
			hasExplicit = true
		}
		nodes = append(nodes, simNode{
			id:         n.ID,
			label:      n.Label,
			layer:      n.Layer,
			subKind:    n.SubKind,
			clusterKey: ck,
			rawIdx:     rawI,
		})
	}
	adj := make([][]int, len(nodes))
	rawDeg := make([]int, len(nodes))
	edges := make([]simEdge, 0, len(g.Edges))
	hasInferred := false
	for i := range g.Edges {
		e := &g.Edges[i]
		if e.Origin == "inferred" {
			hasInferred = true
		}
		si, ok1 := index[e.Source]
		ti, ok2 := index[e.Target]
		if ok1 {
			rawDeg[si]++
		}
		if ok2 {
			rawDeg[ti]++
		}
		if !ok1 || !ok2 || si == ti {
			continue
		}
		edges = append(edges, simEdge{
			source:            si,
			target:            ti,
			kind:              e.Kind,
			origin:            e.Origin,
			crossLayer:        e.CrossLayer,
			propagatesClosure: e.PropagatesClosure,
		})
		adj[si] = append(adj[si], ti)
		adj[ti] = append(adj[ti], si)
		nodes[si].degree++
		nodes[ti].degree++
	}

	s.rawNodeCount = len(g.Nodes)
	s.rawEdgeCount = len(g.Edges)
	s.hasExplicitCluster = hasExplicit
	s.hasInferredEdge = hasInferred
	s.nodes = nodes
	s.nodeIndex = index
	s.nodeRawDegree = rawDeg
	s.edges = edges
	s.adj = adj
	s.clusters = detectClusters(p, route.root(), nodes, edges)

	for i := range s.edges {
		e := &s.edges[i]
		e.interCluster = s.nodes[e.source].cluster != s.nodes[e.target].cluster
	}
	for _, cl := range s.clusters {
		if cl.hubIndex >= 0 && cl.hubIndex < len(s.nodes) {
			s.nodes[cl.hubIndex].isHub = true
		}
	}

	s.seedPositions(route.root())
	s.updateClusterGeometry()
	s.projValid = false
	if cap(s.screenPts) < len(s.nodes) {
		s.screenPts = make([]projectedPoint, len(s.nodes))
	} else {
		s.screenPts = s.screenPts[:len(s.nodes)]
	}
}

// detectClusters partitions nodes into cohesive, deterministic communities.
// Projection views group by SMASH layer (D / E / M0); the Diary network uses
// greedy modularity optimization so hub-and-leaf neighborhoods form readable
// constellations instead of a uniform hairball.
func detectClusters(p deskColors, isRoot bool, nodes []simNode, edges []simEdge) []simCluster {
	n := len(nodes)
	if n == 0 {
		return nil
	}

	if !isRoot {
		byLayer := map[string][]int{}
		for i, nd := range nodes {
			byLayer[nd.layer] = append(byLayer[nd.layer], i)
		}
		var clusters []simCluster
		for _, spec := range []struct{ layer, label string }{
			{"D", "D · Diary"},
			{"E", "E · Step"},
			{"M0", "M0 · Source"},
		} {
			members := byLayer[spec.layer]
			if len(members) == 0 {
				continue
			}
			cid := len(clusters)
			hub := members[0]
			for _, idx := range members {
				nodes[idx].cluster = cid
				if nodes[idx].degree > nodes[hub].degree {
					hub = idx
				}
			}
			clusters = append(clusters, simCluster{
				id:       cid,
				label:    spec.label,
				hubIndex: hub,
				layer:    spec.layer,
				members:  members,
				color:    projectionLayerColor(p, spec.layer),
			})
		}
		return clusters
	}

	// When nodes carry explicit SMASH L2 workspace cluster keys (e.g. $0 D_det
	// session directory), cluster directly by workspace so each project forms a
	// clear, human-named constellation in both 2D and 3D.
	hasExplicitCluster := false
	for _, nd := range nodes {
		if nd.clusterKey != "" {
			hasExplicitCluster = true
			break
		}
	}
	if hasExplicitCluster {
		byKey := map[string][]int{}
		for i, nd := range nodes {
			k := nd.clusterKey
			if k == "" {
				k = "Workspace"
			}
			byKey[k] = append(byKey[k], i)
		}
		clusters := make([]simCluster, 0, len(byKey))
		for label, members := range byKey {
			sort.Ints(members)
			hub := members[0]
			for _, idx := range members {
				if nodes[idx].degree > nodes[hub].degree {
					hub = idx
				}
			}
			clusters = append(clusters, simCluster{
				label:    label,
				hubIndex: hub,
				layer:    nodes[hub].layer,
				members:  members,
			})
		}
		sort.Slice(clusters, func(i, j int) bool {
			mi, mj := len(clusters[i].members) > 1, len(clusters[j].members) > 1
			if mi != mj {
				return mi
			}
			if len(clusters[i].members) != len(clusters[j].members) {
				return len(clusters[i].members) > len(clusters[j].members)
			}
			return clusters[i].members[0] < clusters[j].members[0]
		})
		for cid := range clusters {
			clusters[cid].id = cid
			clusters[cid].color = clusterTintColor(p, cid)
			for _, idx := range clusters[cid].members {
				nodes[idx].cluster = cid
			}
		}
		return clusters
	}

	// Build weighted undirected adjacency for modularity clustering.
	type wEdge struct {
		to int
		w  float64
	}
	wAdj := make([][]wEdge, n)
	kWeight := make([]float64, n)
	totalW := 0.0
	for _, e := range edges {
		w := 1.0
		if e.propagatesClosure {
			w = 1.5
		}
		wAdj[e.source] = append(wAdj[e.source], wEdge{to: e.target, w: w})
		wAdj[e.target] = append(wAdj[e.target], wEdge{to: e.source, w: w})
		kWeight[e.source] += w
		kWeight[e.target] += w
		totalW += w
	}

	// Connected components first.
	comp := make([]int, n)
	for i := range comp {
		comp[i] = -1
	}
	var components [][]int
	for i := 0; i < n; i++ {
		if comp[i] >= 0 {
			continue
		}
		cid := len(components)
		queue := []int{i}
		comp[i] = cid
		var members []int
		for head := 0; head < len(queue); head++ {
			u := queue[head]
			members = append(members, u)
			for _, nb := range wAdj[u] {
				if comp[nb.to] < 0 {
					comp[nb.to] = cid
					queue = append(queue, nb.to)
				}
			}
		}
		components = append(components, members)
	}

	comm := make([]int, n)
	for i := range comm {
		comm[i] = i
	}

	// Group isolated nodes into a single quiet peripheral cluster (never mixed
	// into the core connected clusters).
	var isolatedNodes []int
	for _, members := range components {
		if len(members) == 1 {
			isolatedNodes = append(isolatedNodes, members[0])
			continue
		}
		if len(members) <= 5 {
			root := members[0]
			for _, u := range members {
				comm[u] = root
			}
			continue
		}

		// Louvain-style 1-level greedy modularity optimization within large components.
		compTotalW := 0.0
		for _, u := range members {
			compTotalW += kWeight[u]
		}
		m2 := compTotalW // 2*m
		if m2 <= 0 {
			continue
		}
		const gamma = 1.15
		sigmaTot := map[int]float64{}
		for _, u := range members {
			comm[u] = u
			sigmaTot[u] = kWeight[u]
		}

		// Deterministic processing order: lower-degree leaves first, hubs last.
		order := slices.Clone(members)
		sort.Slice(order, func(a, b int) bool {
			if nodes[order[a]].degree != nodes[order[b]].degree {
				return nodes[order[a]].degree < nodes[order[b]].degree
			}
			return nodes[order[a]].id < nodes[order[b]].id
		})

		for pass := 0; pass < 16; pass++ {
			moved := false
			for _, u := range order {
				cur := comm[u]
				ku := kWeight[u]
				sigmaTot[cur] -= ku

				neighborWeight := map[int]float64{}
				for _, nb := range wAdj[u] {
					neighborWeight[comm[nb.to]] += nb.w
				}

				bestComm := cur
				bestGain := 0.0
				curIn := neighborWeight[cur]
				curScore := curIn - gamma*(ku*sigmaTot[cur])/m2

				// Deterministic neighbor community order.
				candIDs := make([]int, 0, len(neighborWeight))
				for cid := range neighborWeight {
					candIDs = append(candIDs, cid)
				}
				sort.Ints(candIDs)
				for _, cid := range candIDs {
					if cid == cur {
						continue
					}
					score := neighborWeight[cid] - gamma*(ku*sigmaTot[cid])/m2
					gain := score - curScore
					if gain > bestGain+1e-9 {
						bestGain = gain
						bestComm = cid
					}
				}
				comm[u] = bestComm
				sigmaTot[bestComm] += ku
				if bestComm != cur {
					moved = true
				}
			}
			if !moved {
				break
			}
		}

		// Absorb any singleton splits back into their strongest neighbor's community.
		counts := map[int]int{}
		for _, u := range members {
			counts[comm[u]]++
		}
		for _, u := range order {
			if counts[comm[u]] == 1 && len(wAdj[u]) > 0 {
				bestC := comm[wAdj[u][0].to]
				bestW := -1.0
				for _, nb := range wAdj[u] {
					if nb.w > bestW {
						bestW = nb.w
						bestC = comm[nb.to]
					}
				}
				counts[comm[u]]--
				comm[u] = bestC
				counts[bestC]++
			}
		}
	}

	// Assign isolated nodes to one quiet peripheral group marked layer="ISOLATED".
	isolatedAnchor := -1
	if len(isolatedNodes) > 0 {
		isolatedAnchor = isolatedNodes[0]
		for _, u := range isolatedNodes {
			comm[u] = isolatedAnchor
		}
	}

	// Collect final clusters sorted deterministically (connected multi-node clusters
	// first, quiet isolated peripheral group last).
	grouped := map[int][]int{}
	for i := 0; i < n; i++ {
		grouped[comm[i]] = append(grouped[comm[i]], i)
	}
	clusters := make([]simCluster, 0, len(grouped))
	for cidKey, members := range grouped {
		sort.Ints(members)
		isIso := cidKey == isolatedAnchor && nodes[members[0]].degree == 0
		hub := members[0]
		for _, idx := range members {
			if nodes[idx].degree > nodes[hub].degree ||
				(nodes[idx].degree == nodes[hub].degree && nodes[idx].id < nodes[hub].id) {
				hub = idx
			}
		}
		label := nodes[hub].label
		layerTag := "D"
		if isIso {
			label = "Unlinked"
			layerTag = "ISOLATED"
		}
		clusters = append(clusters, simCluster{
			label:    label,
			hubIndex: hub,
			layer:    layerTag,
			members:  members,
		})
	}
	sort.Slice(clusters, func(i, j int) bool {
		// Isolated group always last.
		isoI, isoJ := clusters[i].layer == "ISOLATED", clusters[j].layer == "ISOLATED"
		if isoI != isoJ {
			return !isoI
		}
		// Keep multi-node clusters before singletons, then preserve API recency
		// order (lowest node index first) so recent entries stay at the top.
		mi, mj := len(clusters[i].members) > 1, len(clusters[j].members) > 1
		if mi != mj {
			return mi
		}
		if len(clusters) > 8 && len(clusters[i].members) != len(clusters[j].members) {
			return len(clusters[i].members) > len(clusters[j].members)
		}
		if clusters[i].members[0] != clusters[j].members[0] {
			return clusters[i].members[0] < clusters[j].members[0]
		}
		return nodes[clusters[i].hubIndex].id < nodes[clusters[j].hubIndex].id
	})
	for cid := range clusters {
		clusters[cid].id = cid
		if clusters[cid].layer == "ISOLATED" {
			clusters[cid].color = p.Muted.Mix(p.Canvas, 0.35)
		} else {
			clusters[cid].color = clusterTintColor(p, cid)
		}
		for _, idx := range clusters[cid].members {
			nodes[idx].cluster = cid
		}
	}
	return clusters
}

func stringsTitle(s string) string {
	if s == "" {
		return ""
	}
	r := []rune(s)
	if r[0] >= 'a' && r[0] <= 'z' {
		r[0] -= 'a' - 'A'
	}
	return string(r)
}

func (s *clusterGraphState) seedPositions(isRoot bool) {
	n := len(s.nodes)
	if n == 0 {
		return
	}
	if n == 1 {
		s.nodes[0].x, s.nodes[0].y, s.nodes[0].z = 0, 0, 0
		return
	}
	if !isRoot {
		// Projection views: arrange cleanly left-to-right by layer so 2D reads
		// as a crisp flow and 3D stratifies vertically with clear horizontal separation.
		k := len(s.clusters)
		span := float64(max(1, k-1)) * 150.0
		for ci, cl := range s.clusters {
			baseX := -span/2 + float64(ci)*150.0
			if k == 1 {
				baseX = 0
			}
			m := len(cl.members)
			for j, idx := range cl.members {
				y := (float64(j) - float64(m-1)/2) * 78.0
				s.nodes[idx].x = baseX
				s.nodes[idx].y = y
			}
		}
		return
	}

	var connectedClusters []int
	isoCluster := -1
	for ci, cl := range s.clusters {
		if cl.layer == "ISOLATED" {
			isoCluster = ci
		} else {
			connectedClusters = append(connectedClusters, ci)
		}
	}

	k := len(connectedClusters)
	dense := n > 40
	ringR := 0.0
	if k > 1 {
		if dense {
			var sumClusterR float64
			for _, ci := range connectedClusters {
				m := len(s.clusters[ci].members)
				sumClusterR += 28.0 + 16.0*math.Sqrt(float64(max(1, m)))
			}
			avgR := sumClusterR / float64(k)
			ringR = math.Max(260, math.Max(140, avgR*1.35)*math.Sqrt(float64(k))+70)
		} else {
			ringR = math.Max(110, 72*math.Sqrt(float64(k))+24)
		}
	}
	const goldenAngle = 2.399963229728653
	maxExtent := ringR + 80
	for orderIdx, ci := range connectedClusters {
		cl := s.clusters[ci]
		var cx, cy float64
		if k <= 6 {
			theta := float64(orderIdx)/float64(max(1, k))*2*math.Pi - math.Pi/2
			cx = math.Cos(theta) * ringR
			cy = math.Sin(theta) * ringR
		} else {
			// Phyllotaxis spiral spreads many clusters evenly across 2D space
			// instead of jamming them all onto one crowded circle perimeter.
			rad := ringR * math.Sqrt(float64(orderIdx+1)/float64(k)) * 1.18
			theta := float64(orderIdx) * goldenAngle
			cx = math.Cos(theta) * rad
			cy = math.Sin(theta) * rad
			estR := 36.0 + 18.0*math.Sqrt(float64(max(1, len(cl.members))))
			if rad+estR > maxExtent {
				maxExtent = rad + estR
			}
		}
		localStep := 0
		for _, idx := range cl.members {
			if idx == cl.hubIndex {
				s.nodes[idx].x = cx
				s.nodes[idx].y = cy
				continue
			}
			localStep++
			ang := float64(localStep)*goldenAngle + float64(hashID(s.nodes[idx].id)&0xff)/255.0*0.4
			r := 36.0 + 18.0*math.Sqrt(float64(localStep))
			if dense {
				r = 28.0 + 16.0*math.Sqrt(float64(localStep))
			}
			s.nodes[idx].x = cx + math.Cos(ang)*r
			s.nodes[idx].y = cy + math.Sin(ang)*r
		}
	}

	// Place unlinked/isolated nodes neatly along a calm peripheral outer halo
	// right outside the connected clusters without over-expanding the viewport.
	if isoCluster >= 0 {
		cl := s.clusters[isoCluster]
		outerR := maxExtent + 36
		if k == 0 {
			outerR = math.Max(110, 26*math.Sqrt(float64(len(cl.members))))
		}
		bands := 2
		if len(cl.members) > 200 {
			bands = 6
		}
		for j, idx := range cl.members {
			ang := -math.Pi/2 + float64(j)/float64(max(1, len(cl.members)))*2*math.Pi
			r := outerR + float64(j%bands)*18.0
			s.nodes[idx].x = math.Cos(ang) * r
			s.nodes[idx].y = math.Sin(ang) * r
		}
	}
}

func (s *clusterGraphState) updateClusterGeometry() {
	maxWorld := 240.0
	minX, minY, minZ := math.Inf(1), math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	for i := range s.nodes {
		nd := &s.nodes[i]
		minX, maxX = min(minX, nd.x), max(maxX, nd.x)
		minY, maxY = min(minY, nd.y), max(maxY, nd.y)
		minZ = min(minZ, nd.z)
		if wr := math.Hypot(nd.x, nd.y); wr > maxWorld {
			maxWorld = wr
		}
	}
	for ci := range s.clusters {
		cl := &s.clusters[ci]
		if len(cl.members) == 0 {
			continue
		}
		var sx, sy, sz float64
		for _, idx := range cl.members {
			nd := &s.nodes[idx]
			sx += nd.x
			sy += nd.y
			sz += nd.z
		}
		inv := 1.0 / float64(len(cl.members))
		cl.cx, cl.cy, cl.cz = sx*inv, sy*inv, sz*inv
		maxR := 26.0
		for _, idx := range cl.members {
			nd := &s.nodes[idx]
			d := math.Hypot(nd.x-cl.cx, nd.y-cl.cy) + 18
			if d > maxR {
				maxR = d
			}
		}
		cl.radius = maxR
	}
	s.worldRadius = maxWorld
	s.boundsMinX, s.boundsMaxX = minX, maxX
	s.boundsMinY, s.boundsMaxY = minY, maxY
	s.boundsMinZ = minZ
	s.boundsValid = len(s.nodes) > 0
	s.posGen++
}

// stepSimulation advances the clustered force-directed layout by one step:
// community gravity + inter-cluster separation + link springs + charge repulsion + collision.
func (s *clusterGraphState) stepSimulation() {
	n := len(s.nodes)
	if n <= 1 || s.simAlpha <= 0.002 {
		s.settled = true
		s.simAlpha = 0
		return
	}
	alpha := s.simAlpha
	dense := n > 40
	s.updateClusterGeometry()

	// 1. Link springs: tight inside a cluster, looser across clusters.
	for _, e := range s.edges {
		a := &s.nodes[e.source]
		b := &s.nodes[e.target]
		dx, dy := b.x-a.x, b.y-a.y
		dist := math.Hypot(dx, dy)
		if dist < 1e-4 {
			dx, dy, dist = 0.1, 0.1, 0.1414
		}
		target := 60.0
		strength := 0.24
		if dense {
			target = 74.0
			strength = 0.20
		}
		if !s.isRoot {
			target = 150.0
			strength = 0.18
		} else if e.interCluster {
			target = 165.0
			strength = 0.065
			if dense {
				target = 220.0
				strength = 0.045
			}
		}
		force := (dist - target) / dist * strength * alpha
		fx, fy := dx*force, dy*force
		if !a.pinned {
			a.vx += fx
			a.vy += fy
		}
		if !b.pinned {
			b.vx -= fx
			b.vy -= fy
		}
	}

	// 2. Community cohesion force (pulls connected cluster members gently toward cluster centroid).
	if s.isRoot && len(s.clusters) > 1 {
		for ci := range s.clusters {
			cl := &s.clusters[ci]
			if len(cl.members) <= 1 || cl.layer == "ISOLATED" {
				continue
			}
			for _, idx := range cl.members {
				nd := &s.nodes[idx]
				if nd.pinned {
					continue
				}
				k := 0.085
				if nd.isHub {
					k = 0.065
				}
				nd.vx += (cl.cx - nd.x) * k * alpha
				nd.vy += (cl.cy - nd.y) * k * alpha
			}
		}

		// 3. Inter-cluster separation keeps distinct connected cluster envelopes non-overlapping.
		// Accumulate and clamp per-cluster impulses so many overlapping clusters
		// can never numerically overshoot into huge coordinates.
		sepPad := 54.0
		if dense {
			sepPad = 92.0
		}
		cPushX := make([]float64, len(s.clusters))
		cPushY := make([]float64, len(s.clusters))
		for i := 0; i < len(s.clusters); i++ {
			if s.clusters[i].layer == "ISOLATED" {
				continue
			}
			for j := i + 1; j < len(s.clusters); j++ {
				if s.clusters[j].layer == "ISOLATED" {
					continue
				}
				ca := &s.clusters[i]
				cb := &s.clusters[j]
				dx, dy := cb.cx-ca.cx, cb.cy-ca.cy
				dist := math.Hypot(dx, dy)
				minSep := ca.radius + cb.radius + sepPad
				if dist >= minSep {
					continue
				}
				if dist < 1e-3 {
					dx, dy, dist = 1, 0, 1
				}
				push := math.Min(42.0, (minSep-dist)*0.085*alpha)
				px, py := (dx/dist)*push, (dy/dist)*push
				cPushX[i] -= px
				cPushY[i] -= py
				cPushX[j] += px
				cPushY[j] += py
			}
		}
		for ci := range s.clusters {
			px, py := cPushX[ci], cPushY[ci]
			if mag := math.Hypot(px, py); mag > 28.0 {
				s := 28.0 / mag
				px *= s
				py *= s
			}
			if px == 0 && py == 0 {
				continue
			}
			for _, idx := range s.clusters[ci].members {
				if !s.nodes[idx].pinned {
					s.nodes[idx].vx += px
					s.nodes[idx].vy += py
				}
			}
		}
	}

	// 4. Node charge repulsion & soft collision (O(N) bounded spatial hash grid when N > 120).
	charge := 260.0
	maxDist := 360.0
	minR := 34.0
	if !s.isRoot {
		charge = 320.0
	} else if n > 1500 {
		charge = 280.0
		maxDist = 140.0
		minR = 24.0
	} else if dense {
		charge = 380.0
		maxDist = 480.0
		minR = 28.0
	}
	maxDist2 := maxDist * maxDist
	applyPair := func(i, j int) {
		a := &s.nodes[i]
		b := &s.nodes[j]
		dx, dy := b.x-a.x, b.y-a.y
		d2 := dx*dx + dy*dy
		if d2 > maxDist2 {
			return
		}
		dist := math.Sqrt(d2 + 16.0)
		ux, uy := dx/dist, dy/dist
		f := (charge / (d2 + 48.0)) * alpha * 10.0
		if a.cluster != b.cluster {
			f *= 1.18
		}
		if dist < minR {
			f += (minR - dist) * 0.28 * alpha
		}
		fx, fy := ux*f, uy*f
		if !a.pinned {
			a.vx -= fx
			a.vy -= fy
		}
		if !b.pinned {
			b.vx += fx
			b.vy += fy
		}
	}
	if n <= 120 {
		for i := 0; i < n; i++ {
			for j := i + 1; j < n; j++ {
				applyPair(i, j)
			}
		}
	} else {
		type cellKey struct{ gx, gy int }
		cellSize := maxDist
		if n > 600 && cellSize > 120.0 {
			cellSize = 120.0
		}
		maxChecks := 0
		if n > 1000 {
			maxChecks = 24
		}
		grid := make(map[cellKey][]int, n)
		cells := make([]cellKey, n)
		for i := range s.nodes {
			ck := cellKey{
				gx: int(math.Floor(s.nodes[i].x / cellSize)),
				gy: int(math.Floor(s.nodes[i].y / cellSize)),
			}
			cells[i] = ck
			grid[ck] = append(grid[ck], i)
		}
		for i := 0; i < n; i++ {
			c0 := cells[i]
			checks := 0
			for dy := -1; dy <= 1 && (maxChecks == 0 || checks < maxChecks); dy++ {
				for dx := -1; dx <= 1 && (maxChecks == 0 || checks < maxChecks); dx++ {
					for _, j := range grid[cellKey{c0.gx + dx, c0.gy + dy}] {
						if j > i {
							applyPair(i, j)
							checks++
							if maxChecks > 0 && checks >= maxChecks {
								break
							}
						}
					}
				}
			}
		}
	}

	// 5. Gentle centering gravity + damped velocity integration.
	const damping = 0.72
	for i := range s.nodes {
		nd := &s.nodes[i]
		if nd.pinned {
			nd.vx, nd.vy = 0, 0
			continue
		}
		grav := 0.022
		if dense && nd.degree == 0 {
			grav = 0.008 // Keep isolated nodes gently on the outer halo
		}
		nd.vx += -nd.x * grav * alpha
		nd.vy += -nd.y * grav * alpha
		nd.vx *= damping
		nd.vy *= damping
		if v := math.Hypot(nd.vx, nd.vy); v > 36.0 {
			scale := 36.0 / v
			nd.vx *= scale
			nd.vy *= scale
		}
		nd.x += nd.vx
		nd.y += nd.vy
	}

	s.simAlpha *= 0.968
	s.updateClusterGeometry()
}

// assign3DZ computes calm, meaningful 3D Z-coordinates:
//   - Projection views stratify SMASH layers (D top, E middle, M0 foundation).
//   - Diary network clusters separate into balanced elevation constellations with
//     harmonic smoothing along edges (similar to Nowledge Mem's Constellation scene).
func (s *clusterGraphState) assign3DZ(isRoot bool) {
	n := len(s.nodes)
	if n == 0 {
		return
	}
	if !isRoot {
		k := len(s.clusters)
		for ci, cl := range s.clusters {
			var z float64
			switch {
			case k == 1:
				z = 0
			case k == 2:
				if ci == 0 {
					z = 64
				} else {
					z = -64
				}
			default:
				z = 88 - float64(ci)*88
			}
			for _, idx := range cl.members {
				s.nodes[idx].z = z
			}
		}
		s.updateClusterGeometry()
		return
	}

	k := len(s.clusters)
	zSpread := 82.0
	if n > 40 {
		zSpread = 148.0
	}
	seed := make([]float64, n)
	for ci, cl := range s.clusters {
		// Alternate elevation tiers so adjacent clusters contrast cleanly in 3D depth.
		tier := 0.0
		if k > 1 {
			frac := float64(ci)/float64(k-1)*2.0 - 1.0 // -1 .. +1
			if ci%2 == 1 {
				frac = -frac * 0.72
			}
			tier = frac * zSpread
		}
		for _, idx := range cl.members {
			jitter := (float64(hashID("z:"+s.nodes[idx].id)&0xffff)/65535.0*2.0 - 1.0) * 18.0
			hubLift := 0.0
			if s.nodes[idx].isHub {
				hubLift = 16.0
			}
			seed[idx] = tier + jitter + hubLift
		}
	}

	// 4 passes of harmonic neighbor smoothing so linked nodes flow naturally in depth.
	cur := slices.Clone(seed)
	next := make([]float64, n)
	for pass := 0; pass < 4; pass++ {
		for i := 0; i < n; i++ {
			if len(s.adj[i]) == 0 {
				next[i] = seed[i]
				continue
			}
			sum := 0.0
			for _, nb := range s.adj[i] {
				sum += cur[nb]
			}
			avg := sum / float64(len(s.adj[i]))
			next[i] = seed[i]*0.44 + avg*0.56
		}
		copy(cur, next)
	}
	for i := 0; i < n; i++ {
		s.nodes[i].z = clampF(cur[i], -165, 165)
	}
	s.updateClusterGeometry()
}

func (s *clusterGraphState) applyStyling(
	c *ui.Context,
	p deskColors,
	route graphLocation,
	selectedID string,
	highlights map[string]bool,
) {
	hasSpotlight := len(highlights) > 0
	s.hasSpotlight = hasSpotlight
	s.hasSelectedOrHighlighted = false
	s.denseLabelNodes = s.denseLabelNodes[:0]
	// Refresh cluster tint colors for current light/dark mode.
	for ci := range s.clusters {
		cl := &s.clusters[ci]
		if route.root() {
			if cl.layer == "ISOLATED" {
				cl.color = p.Muted.Mix(p.Canvas, 0.35)
			} else {
				cl.color = clusterTintColor(p, ci)
			}
		} else {
			cl.color = projectionLayerColor(p, cl.layer)
		}
	}

	// On clustered Diary graphs, community owns node color so topic clusters
	// stay vividly distinguishable even when every node shares SubKind="fact".
	colorByCluster := route.root() && len(s.clusters) > 1
	dense := len(s.nodes) > 40

	for i := range s.nodes {
		nd := &s.nodes[i]
		nd.selected = nd.id == selectedID
		nd.highlighted = highlights[nd.id]
		nd.dimmed = hasSpotlight && !nd.selected && !nd.highlighted

		baseCol, baseSize := diaryNodeStyleForRoute(p, route, store.GraphNode{
			ID: nd.id, Layer: nd.layer, SubKind: nd.subKind,
		}, false)
		if colorByCluster && nd.cluster >= 0 && nd.cluster < len(s.clusters) {
			cl := s.clusters[nd.cluster]
			if cl.layer == "ISOLATED" {
				baseCol = p.Muted.Mix(p.Canvas, 0.38)
			} else if nd.isHub || nd.degree >= 4 {
				baseCol = cl.color
			} else {
				baseCol = cl.color.Mix(p.Canvas, 0.14)
			}
		}
		nd.baseColor = baseCol

		size := baseSize
		if dense {
			switch {
			case nd.degree == 0:
				size = 7.5
			case nd.degree >= 6:
				size = 19
			case nd.degree >= 4:
				size = 15.5
			case nd.degree >= 2:
				size = 11.5
			default:
				size = 9.0
			}
		} else if len(s.nodes) > 3 {
			switch {
			case nd.degree >= 4:
				size = 19
			case nd.degree >= 2:
				size = 16
			default:
				size = 13.5
			}
		} else {
			size = 17
		}

		fill := baseCol
		labelCol := p.Ink
		if nd.selected {
			fill = p.Ink
			size = max(size+3, 18)
		} else if nd.dimmed {
			fill = baseCol.Mix(p.Canvas, 0.62)
			size = max(6.5, size*0.78)
			labelCol = p.Muted.Alpha(0.55)
		} else if nd.highlighted {
			size = max(size, 15)
		}

		nd.fillColor = fill
		nd.labelColor = labelCol
		nd.diameter = size
		if nd.selected || nd.highlighted {
			s.hasSelectedOrHighlighted = true
		}
		if nd.label != "" && (nd.degree >= 4 || nd.selected || nd.highlighted) {
			s.denseLabelNodes = append(s.denseLabelNodes, i)
		}

		// Measure labels eagerly only for small graphs or hubs/selected nodes;
		// large graphs measure lazily inside paintDeclutteredLabels to avoid
		// shaping thousands of off-screen strings on first frame.
		if (len(s.nodes) <= 250 || nd.isHub || nd.selected || nd.highlighted) && nd.measuredFor != nd.label {
			nd.fitted, nd.fittedWidth = fitGraphLabel(c, nd.label, geLabelMaxWidth, geLabelSize, 500)
			nd.measuredFor = nd.label
		}
	}

	for ci := range s.clusters {
		cl := &s.clusters[ci]
		label := cl.label
		if route.root() && len(cl.members) > 1 {
			label = fmt.Sprintf("%s  %d", cl.label, len(cl.members))
		}
		if cl.fittedLabel == "" || cl.labelWidth == 0 {
			cl.fittedLabel, cl.labelWidth = fitGraphLabel(c, label, 168, geClusterSize, 500)
		}
	}

	for i := range s.edges {
		e := &s.edges[i]
		src := &s.nodes[e.source]
		dst := &s.nodes[e.target]
		e.highlighted = hasSpotlight && (highlights[src.id] && highlights[dst.id])
		e.dimmed = hasSpotlight && !e.highlighted

		col := p.Muted
		width := float32(1.2)
		opacity := float32(0.36)
		if dense {
			width = 1.0
			opacity = 0.24
		}
		if e.propagatesClosure {
			col = p.LayerD
			width = 1.35
			opacity = 0.44
			if dense {
				width = 1.1
				opacity = 0.28
			}
		} else if e.crossLayer {
			col = p.LayerE
			width = 1.45
			opacity = 0.55
		} else if !e.interCluster && route.root() && src.cluster >= 0 && src.cluster < len(s.clusters) {
			col = s.clusters[src.cluster].color.Mix(p.Muted, 0.30)
			opacity = 0.42
			if dense {
				opacity = 0.28
			}
		} else if e.interCluster && dense {
			opacity = 0.16
		}

		if e.highlighted {
			width = 2.0
			opacity = 0.86
			if e.propagatesClosure || src.selected || dst.selected {
				col = p.Ink
			}
		} else if e.dimmed {
			width = 0.9
			opacity = 0.08
		} else if len(s.nodes) <= 2 {
			width = 1.5
			opacity = 0.58
		}
		e.color = col
		e.width = width
		e.opacity = opacity
	}
}

func fitGraphLabel(c *ui.Context, text string, maxW, size float32, weight int) (string, float32) {
	measure := func(s string) float32 {
		w, _ := c.MeasureText(0, ui.Span{Text: s, Size: size, Weight: weight})
		return w
	}
	if w := measure(text); w <= maxW {
		return text, w
	}
	const ell = "…"
	runes := []rune(text)
	lo, hi := 0, len(runes)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if measure(string(runes[:mid])+ell) <= maxW {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	out := string(runes[:lo]) + ell
	return out, measure(out)
}

func (s *clusterGraphState) projectPoint(x, y, z float64) projectedPoint {
	cx, cy := s.width/2+s.panX, s.height/2+s.panY
	if !s.is3D {
		return projectedPoint{
			sx:    cx + x*s.zoom,
			sy:    cy + y*s.zoom,
			camZ:  0,
			scale: s.zoom,
		}
	}
	cosY, sinY := math.Cos(s.yaw), math.Sin(s.yaw)
	cosP, sinP := math.Cos(s.pitch), math.Sin(s.pitch)

	rx := x*cosY - y*sinY
	ry := x*sinY + y*cosY
	camY := ry*sinP + z*cosP
	camZ := ry*cosP - z*sinP

	focal := math.Max(geFocalLength, s.worldRadius*2.2)
	persp := focal / math.Max(focal*0.22, focal+camZ)
	sc := s.zoom * persp
	return projectedPoint{
		sx:    cx + rx*sc,
		sy:    cy - camY*sc,
		camZ:  camZ,
		scale: sc,
	}
}

func (s *clusterGraphState) minAllowedZoom() float64 {
	lo := geMinZoom
	if s.fitZoom > 0 && s.fitZoom*0.35 < lo {
		lo = s.fitZoom * 0.35
	}
	return math.Max(0.002, lo)
}

func (s *clusterGraphState) ZoomBy(factor float64) {
	if !s.ready || s.width <= 0 || s.height <= 0 {
		return
	}
	s.userInteracted = true
	s.zoomAt(s.width/2, s.height/2, factor, true)
}

func (s *clusterGraphState) fitCamera(immediate bool) {
	if len(s.nodes) == 0 || s.width <= 0 || s.height <= 0 {
		return
	}
	if len(s.nodes) == 1 {
		s.targetZoom = 1.0
		s.targetPanX, s.targetPanY = 0, 0
		if immediate || s.reduceMotion {
			s.zoom, s.panX, s.panY = s.targetZoom, s.targetPanX, s.targetPanY
		}
		return
	}

	// Measure projected extents at unit zoom around origin.
	savedZoom, savedPX, savedPY := s.zoom, s.panX, s.panY
	savedYaw, savedPitch := s.yaw, s.pitch
	s.zoom, s.panX, s.panY = 1, 0, 0
	if s.is3D {
		s.yaw, s.pitch = s.targetYaw, s.targetPitch
	}
	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	include := func(x, y, z float64) {
		pt := s.projectPoint(x, y, z)
		px := pt.sx - s.width/2
		py := pt.sy - s.height/2
		minX, maxX = min(minX, px), max(maxX, px)
		minY, maxY = min(minY, py), max(maxY, py)
	}
	for _, nd := range s.nodes {
		include(nd.x, nd.y, nd.z)
	}
	if s.is3D && !s.isRoot {
		hx, hy, mx, my := s.projectionPlateBounds()
		for _, cl := range s.clusters {
			include(mx-hx, my-hy, cl.cz)
			include(mx+hx, my-hy, cl.cz)
			include(mx+hx, my+hy, cl.cz)
			include(mx-hx, my+hy, cl.cz)
		}
	}
	s.zoom, s.panX, s.panY = savedZoom, savedPX, savedPY
	s.yaw, s.pitch = savedYaw, savedPitch

	padX := geFitPadding + 28
	padY := geFitPadding + 32
	if len(s.nodes) <= 3 {
		padX += 40
		padY += 20
	}
	availW := math.Max(80, s.width-2*padX)
	availH := math.Max(80, s.height-2*padY)
	spanW := math.Max(40, maxX-minX)
	spanH := math.Max(40, maxY-minY)
	zoom := clampF(math.Min(availW/spanW, availH/spanH), 0.002, 2.2)
	s.fitZoom = zoom
	s.targetZoom = zoom
	s.targetPanX = -(minX + maxX) / 2 * zoom
	s.targetPanY = -(minY + maxY) / 2 * zoom
	if immediate || s.reduceMotion {
		s.zoom, s.panX, s.panY = s.targetZoom, s.targetPanX, s.targetPanY
	}
}

func (s *clusterGraphState) advance(now time.Time, w, h float64) bool {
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
	if !s.settled && !s.reduceMotion {
		s.stepSimulation()
		if !s.settled {
			moving = true
		} else if !s.userInteracted {
			s.fitCamera(false)
		}
	}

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
		if math.Abs(dz) > 1e-5 || math.Abs(dx) > 0.1 || math.Abs(dy) > 0.1 || math.Abs(dyaw) > 1e-3 || math.Abs(dpitch) > 1e-3 {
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

	// Update cached screen positions for rendering and hit testing when camera or layout moved.
	s.ensureProjected()
	return moving
}

func (s *clusterGraphState) currentProjCamera() projCameraState {
	return projCameraState{
		posGen:      s.posGen,
		width:       s.width,
		height:      s.height,
		panX:        s.panX,
		panY:        s.panY,
		zoom:        s.zoom,
		yaw:         s.yaw,
		pitch:       s.pitch,
		worldRadius: s.worldRadius,
		is3D:        s.is3D,
	}
}

func (s *clusterGraphState) ensureProjected() {
	n := len(s.nodes)
	cam := s.currentProjCamera()
	if s.projValid && len(s.screenPts) == n && s.projCam == cam {
		return
	}
	if cap(s.screenPts) < n {
		s.screenPts = make([]projectedPoint, n)
	} else {
		s.screenPts = s.screenPts[:n]
	}
	cx, cy := s.width/2+s.panX, s.height/2+s.panY
	zoom := s.zoom
	if !s.is3D {
		for i := range s.nodes {
			nd := &s.nodes[i]
			s.screenPts[i] = projectedPoint{
				sx:    cx + nd.x*zoom,
				sy:    cy + nd.y*zoom,
				camZ:  0,
				scale: zoom,
			}
		}
	} else {
		cosY, sinY := math.Cos(s.yaw), math.Sin(s.yaw)
		cosP, sinP := math.Cos(s.pitch), math.Sin(s.pitch)
		focal := math.Max(geFocalLength, s.worldRadius*2.2)
		minDenom := focal * 0.22
		for i := range s.nodes {
			nd := &s.nodes[i]
			rx := nd.x*cosY - nd.y*sinY
			ry := nd.x*sinY + nd.y*cosY
			camY := ry*sinP + nd.z*cosP
			camZ := ry*cosP - nd.z*sinP
			persp := focal / math.Max(minDenom, focal+camZ)
			sc := zoom * persp
			s.screenPts[i] = projectedPoint{
				sx:    cx + rx*sc,
				sy:    cy - camY*sc,
				camZ:  camZ,
				scale: sc,
			}
		}
	}
	s.projCam = cam
	s.projValid = true
	s.projGen++
}

func (s *clusterGraphState) nodeScreenRadius(i int) float64 {
	nd := &s.nodes[i]
	r := float64(nd.diameter) / 2.0
	if s.is3D {
		pt := s.screenPts[i]
		persp := pt.scale / math.Max(0.002, s.zoom)
		r *= clampF(persp, 0.58, 1.48)
	}
	if s.zoom < 0.28 {
		// Smoothly scale down leaf/isolated dots when viewing a massive galaxy
		// from afar so thousands of nodes stay crisp instead of clumping together.
		t := clampF(s.zoom/0.28, 0.0, 1.0)
		scale := 0.28 + 0.37*t
		r *= scale
		minR := 1.4 + 2.1*t
		if nd.selected || i == s.hovered {
			minR = math.Max(minR, 4.5)
		} else if nd.isHub || nd.degree >= 4 {
			minR = math.Max(minR, 2.4)
		}
		return math.Max(minR, r)
	}
	r *= math.Min(1.15, math.Max(0.65, s.zoom/0.65))
	return math.Max(3.5, r)
}

func (s *clusterGraphState) hitTest(x, y float64) int {
	if s.ready && s.width > 0 && s.height > 0 {
		s.ensureProjected()
	}
	best := -1
	bestZ := math.Inf(1)
	bestDist := math.Inf(1)
	for i := range s.nodes {
		if i >= len(s.screenPts) {
			break
		}
		pt := s.screenPts[i]
		dx := x - pt.sx
		dy := y - pt.sy
		if dx < -36 || dx > 36 || dy < -36 || dy > 36 {
			continue
		}
		r := math.Max(10.0, s.nodeScreenRadius(i)+3)
		d := math.Hypot(dx, dy)
		if d > r {
			continue
		}
		if s.is3D {
			if pt.camZ < bestZ-1 || (math.Abs(pt.camZ-bestZ) <= 1 && d < bestDist) {
				best, bestZ, bestDist = i, pt.camZ, d
			}
		} else if d < bestDist {
			best, bestDist = i, d
		}
	}
	return best
}

func (s *clusterGraphState) cursor() ui.Cursor {
	switch s.gesture {
	case geGesturePan, geGestureOrbit, geGestureNode:
		return ui.CursorGrabbing
	default:
		if s.hovered >= 0 {
			return ui.CursorPointer
		}
		return ui.CursorGrab
	}
}

func (s *clusterGraphState) handleNavigate(e gesture.Event) {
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

func (s *clusterGraphState) zoomAt(x, y, factor float64, animated bool) {
	fromZoom := s.zoom
	fromPX, fromPY := s.panX, s.panY
	if animated {
		fromZoom, fromPX, fromPY = s.targetZoom, s.targetPanX, s.targetPanY
	}
	nextZoom := clampF(fromZoom*factor, s.minAllowedZoom(), geMaxZoom)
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

func (s *clusterGraphState) handleInput(ev ui.InputEvent, onSelect, onOpen func(string)) bool {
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
			s.dragIndex = hit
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
		case geGestureNodePending, geGestureNode:
			if !s.moved {
				return true
			}
			if !s.is3D {
				s.gesture = geGestureNode
				nd := &s.nodes[s.dragIndex]
				nd.pinned = true
				nd.x = (x - s.width/2 - s.panX) / s.zoom
				nd.y = (y - s.height/2 - s.panY) / s.zoom
				s.boundsValid = false
				s.posGen++
				s.simAlpha = max(s.simAlpha, 0.25)
				s.settled = false
			}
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
		dragged := s.gesture == geGestureNode || s.moved
		if s.gesture == geGestureNode && s.dragIndex >= 0 && s.dragIndex < len(s.nodes) {
			s.nodes[s.dragIndex].pinned = false
		}
		s.gesture = geGestureNone
		if !dragged && ev.Button == 0 {
			hit := s.hitTest(x, y)
			if hit >= 0 {
				id := s.nodes[hit].id
				if s.pressClicks >= 2 && onOpen != nil {
					onOpen(id)
				} else if onSelect != nil {
					onSelect(id)
				}
			} else if s.pressClicks >= 2 {
				if s.is3D {
					s.Fit()
				} else {
					factor := 1.8
					if ev.Mods&ui.Shift != 0 {
						factor = 0.55
					}
					s.zoomAt(x, y, factor, true)
				}
			}
		}
		s.hovered = s.hitTest(x, y)
		return true
	}
	return false
}

type scaledPainter struct {
	pt *ui.Painter
	sc float32
}

func (sp scaledPainter) Clip(r ui.Rect, radius float32, fn func()) {
	if sp.sc == 1 {
		sp.pt.Clip(r, radius, fn)
		return
	}
	sp.pt.Clip(ui.Rect{X: r.X * sp.sc, Y: r.Y * sp.sc, W: r.W * sp.sc, H: r.H * sp.sc}, radius*sp.sc, fn)
}

func (sp scaledPainter) Fill(r ui.Rect, c ui.Color, radius float32) {
	if sp.sc == 1 {
		sp.pt.Fill(r, c, radius)
		return
	}
	sp.pt.Fill(ui.Rect{X: r.X * sp.sc, Y: r.Y * sp.sc, W: r.W * sp.sc, H: r.H * sp.sc}, c, radius*sp.sc)
}

func (sp scaledPainter) FillGradient(r ui.Rect, g ui.LinearGradient, radius float32) {
	if sp.sc == 1 {
		sp.pt.FillGradient(r, g, radius)
		return
	}
	sp.pt.FillGradient(ui.Rect{X: r.X * sp.sc, Y: r.Y * sp.sc, W: r.W * sp.sc, H: r.H * sp.sc}, g, radius*sp.sc)
}

func (sp scaledPainter) Transform(t ui.Transform, ox, oy float32, fn func()) {
	if sp.sc == 1 {
		sp.pt.Transform(t, ox, oy, fn)
		return
	}
	sp.pt.Transform(t, ox*sp.sc, oy*sp.sc, fn)
}

func (sp scaledPainter) FillPath(path *ui.Path, c ui.Color) {
	sp.pt.FillPath(path, c)
}

func (sp scaledPainter) StrokePath(path *ui.Path, width float32, c ui.Color) {
	sp.pt.StrokePath(path, width*sp.sc, c)
}

func (sp scaledPainter) RichText(x, y, maxWidth float32, spans ...ui.Span) {
	if sp.sc == 1 {
		sp.pt.RichText(x, y, maxWidth, spans...)
		return
	}
	sp.pt.Transform(ui.Scaling(sp.sc, sp.sc), 0, 0, func() {
		sp.pt.RichText(x, y, maxWidth, spans...)
	})
}

func (s *clusterGraphState) drawDirect(pt *ui.Painter, r ui.Rect, p deskColors) {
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
	sp := scaledPainter{pt: pt, sc: 1}
	sp.Clip(r, 0, func() {
		if s.is3D {
			s.paint3D(sp, r, p)
		} else {
			s.paint2D(sp, r, p)
		}
	})
}

func (s *clusterGraphState) draw(pt *ui.Painter, r ui.Rect, p deskColors) {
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

	key := graphLayerKey{
		topoKey:  s.topoKey,
		labelKey: s.labelKey,
		styleKey: s.styleKey,
		projGen:  s.projGen,
		hovered:  s.hovered,
		pw:       pw,
		ph:       ph,
		scale:    sc,
		rect:     r,
		is3D:     s.is3D,
		dark:     s.dark,
		palette:  p,
	}
	// If mygo's engine.makeRoom enlarged a full glyph/mask atlas and is re-painting
	// the exact same frame pass (same buildSeq and timestamp as when layerCanvas just drew),
	// redraw layerCanvas so masks/glyphs dropped before makeRoom are captured cleanly.
	makeRoomRetry := s.layerValid && s.layerPaintedBuild == s.buildSeq && now.Equal(s.layerPaintedNow)
	if !s.layerValid || s.layerKey != key || makeRoomRetry {
		s.layerCanvas.Draw(pt, func(cp *ui.Painter) {
			cp.Transform(ui.Translation(-float32(x0), -float32(y0)), 0, 0, func() {
				sp := scaledPainter{pt: cp, sc: sc}
				sp.Clip(r, 0, func() {
					if s.is3D {
						s.paint3D(sp, r, p)
					} else {
						s.paint2D(sp, r, p)
					}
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

// paint2D renders organic Sunbeam cluster envelopes, curved inter-cluster
// bridges, shaded node solids with crisp focus rings, and collision-free labels.
func (s *clusterGraphState) paint2D(pt scaledPainter, r ui.Rect, p deskColors) {
	s.ensureProjected()
	ox, oy := float64(r.X), float64(r.Y)
	sc := pt.sc
	canvasBg := p.Canvas.Mix(p.Sidebar, 0.55)

	// 1. Cluster envelopes (major connected communities only; never wrap the isolated outer halo).
	placedLabels := s.placedLabels[:0]
	if cap(s.clusterTitled) < len(s.clusters) {
		s.clusterTitled = make([]bool, len(s.clusters))
	} else {
		s.clusterTitled = s.clusterTitled[:len(s.clusters)]
		clear(s.clusterTitled)
	}
	clusterTitleDrawn := s.clusterTitled
	if s.isRoot && len(s.clusters) > 1 {
		minMembers := 2
		maxHulls := len(s.clusters)
		if len(s.nodes) > 40 {
			minMembers = 4
			maxHulls = 9
		}
		drawnHulls := 0
		hasActiveAny := s.hasSelectedOrHighlighted || s.hovered >= 0
		for ci := range s.clusters {
			cl := &s.clusters[ci]
			if cl.layer == "ISOLATED" || len(cl.members) < minMembers {
				continue
			}
			activeCluster := false
			dimCluster := s.hasSpotlight
			if hasActiveAny {
				dimCluster = true
				for _, idx := range cl.members {
					nd := &s.nodes[idx]
					if nd.selected || idx == s.hovered || nd.highlighted {
						activeCluster = true
					}
					if !nd.dimmed {
						dimCluster = false
					}
				}
			}
			if !activeCluster && drawnHulls >= maxHulls {
				continue
			}
			drawnHulls++
			if cl.hullProjGen != s.projGen || cl.hullOX != ox || cl.hullOY != oy || cl.hullScale != sc {
				pad := clampF(22*s.zoom, 16, 36)
				pts := s.hullPtsBuf[:0]
				for _, idx := range cl.members {
					sp := s.screenPts[idx]
					pts = append(pts, vec2{x: sp.sx + ox, y: sp.sy + oy})
				}
				s.hullPtsBuf = pts
				hull := convexHull2DInPlace(pts)
				cl.hullPath = buildRoundedHullPathScaled(hull, pad, float64(sc))
				if len(hull) > 0 {
					minY := math.Inf(1)
					sumX := 0.0
					for _, v := range hull {
						sumX += v.x
						if v.y < minY {
							minY = v.y
						}
					}
					cl.hullTopX = sumX / float64(len(hull))
					cl.hullTopY = minY - pad - 15
				}
				cl.hullProjGen = s.projGen
				cl.hullOX = ox
				cl.hullOY = oy
				cl.hullScale = sc
			}
			path := cl.hullPath
			if path == nil {
				continue
			}
			fillA := float32(0.055)
			strokeA := float32(0.22)
			if s.dark {
				fillA = 0.085
				strokeA = 0.28
			}
			if activeCluster {
				fillA += 0.045
				strokeA += 0.18
			} else if dimCluster {
				fillA *= 0.4
				strokeA *= 0.45
			}
			pt.FillPath(path, cl.color.Alpha(fillA))
			pt.StrokePath(path, 1, cl.color.Alpha(strokeA))

			// Quiet cluster label centered above the top of the envelope (collision-checked!).
			if cl.fittedLabel != "" && cl.hullTopY > oy+44 {
				lx := float32(cl.hullTopX) - cl.labelWidth/2
				ly := float32(cl.hullTopY)
				box := ui.Rect{X: lx - 8, Y: ly - 4, W: cl.labelWidth + 16, H: geClusterSize + 10}
				collides := false
				if !activeCluster {
					for _, other := range placedLabels {
						if rectsOverlap(box, other) {
							collides = true
							break
						}
					}
				}
				if !collides {
					placedLabels = append(placedLabels, box)
					clusterTitleDrawn[ci] = true
					labelCol := cl.color.Mix(p.Muted, 0.30)
					if dimCluster {
						labelCol = p.Muted.Alpha(0.45)
					}
					pt.RichText(lx, ly, 0, ui.Span{
						Text:   cl.fittedLabel,
						Size:   geClusterSize,
						Weight: 500,
						Color:  labelCol,
					})
				}
			}
		}
	}
	s.placedLabels = placedLabels

	// 2. Edges: frustum-culled; curved/dashed paths when small or zoomed in,
	// crisp GPU segments under massive zoomed-out LOD to sustain 60 FPS.
	vpMinX, vpMaxX := ox-32, ox+float64(r.W)+32
	vpMinY, vpMaxY := oy-32, oy+float64(r.H)+32
	massiveLOD := len(s.nodes) > 1000 && s.zoom < 1.15
	for i := range s.edges {
		e := &s.edges[i]
		a := s.screenPts[e.source]
		b := s.screenPts[e.target]
		x0, y0 := a.sx+ox, a.sy+oy
		x1, y1 := b.sx+ox, b.sy+oy
		if (x0 < vpMinX && x1 < vpMinX) || (x0 > vpMaxX && x1 > vpMaxX) ||
			(y0 < vpMinY && y1 < vpMinY) || (y0 > vpMaxY && y1 > vpMaxY) {
			continue
		}
		isFocusEdge := (s.hovered >= 0 && (e.source == s.hovered || e.target == s.hovered)) ||
			s.nodes[e.source].selected || s.nodes[e.target].selected
		col := e.color.Alpha(e.opacity)
		if s.hovered >= 0 && (e.source == s.hovered || e.target == s.hovered) {
			col = p.Ink.Alpha(0.85)
		}
		if massiveLOD && !isFocusEdge {
			dx, dy := x1-x0, y1-y0
			minLen2 := 6.0
			if s.zoom < 0.35 && !e.interCluster {
				minLen2 = 49.0 // Skip sub-7px interior leaf spokes when viewing whole galaxy
			}
			if dx*dx+dy*dy < minLen2 {
				continue
			}
			drawSegmentScaled(pt, x0, y0, x1, y1, e.width, col)
			continue
		}
		if e.interCluster && s.isRoot && len(s.clusters) > 1 {
			mx, my := (x0+x1)/2, (y0+y1)/2
			dx, dy := x1-x0, y1-y0
			dist := math.Hypot(dx, dy)
			if dist > 1 {
				bow := math.Min(28, dist*0.12)
				cx := mx - dy/dist*bow
				cy := my + dx/dist*bow
				path := new(ui.Path)
				if e.origin == "inferred" {
					path.Dash(0, 5*sc, 4*sc)
				}
				path.MoveTo(float32(x0)*sc, float32(y0)*sc)
				path.QuadTo(float32(cx)*sc, float32(cy)*sc, float32(x1)*sc, float32(y1)*sc)
				pt.StrokePath(path, e.width, col)
				continue
			}
		}
		if e.origin == "inferred" {
			path := new(ui.Path)
			path.Dash(0, 5*sc, 4*sc)
			path.MoveTo(float32(x0)*sc, float32(y0)*sc)
			path.LineTo(float32(x1)*sc, float32(y1)*sc)
			pt.StrokePath(path, e.width, col)
			continue
		}
		drawSegmentScaled(pt, x0, y0, x1, y1, e.width, col)
	}

	// 3. Nodes: frustum-culled Sunbeam shaded solids + crisp concentric focus ring.
	// On zoomed-out massive graphs (>1000 nodes), deduplicate tiny leaf dots landing
	// on the exact same 2x2px screen cell to cut GPU overdraw without visual loss.
	dedupPixels := len(s.nodes) > 1000 && s.zoom < 0.35
	var maskCols int
	if dedupPixels {
		maskCols = int(r.W)/2 + 2
		maskRows := int(r.H)/2 + 2
		words := (maskCols*maskRows + 63) / 64
		if cap(s.paintMask) < words {
			s.paintMask = make([]uint64, words)
		} else {
			s.paintMask = s.paintMask[:words]
			clear(s.paintMask)
		}
	}
	for i := range s.nodes {
		sp := s.screenPts[i]
		cx, cy := sp.sx+ox, sp.sy+oy
		rad := s.nodeScreenRadius(i)
		if cx+rad < vpMinX || cx-rad > vpMaxX || cy+rad < vpMinY || cy-rad > vpMaxY {
			continue
		}
		nd := &s.nodes[i]
		if dedupPixels && !nd.selected && i != s.hovered && !nd.highlighted && !nd.isHub && nd.degree < 4 {
			gx := int(sp.sx) / 2
			gy := int(sp.sy) / 2
			if gx >= 0 && gy >= 0 && gx < maskCols {
				bit := gy*maskCols + gx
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
		drawSunbeamNodeScaled(pt, cx, cy, rad, nd.fillColor, p.Ink, canvasBg, nd.selected, i == s.hovered, 0)
	}

	// 4. Priority-decluttered labels (sharing collision boxes with cluster titles!).
	s.paintDeclutteredLabels(pt, r, p, placedLabels, clusterTitleDrawn)
}

func (s *clusterGraphState) worldBounds() (minX, maxX, minY, maxY, minZ float64) {
	if s.boundsValid {
		return s.boundsMinX, s.boundsMaxX, s.boundsMinY, s.boundsMaxY, s.boundsMinZ
	}
	minX, minY, minZ = math.Inf(1), math.Inf(1), math.Inf(1)
	maxX, maxY = math.Inf(-1), math.Inf(-1)
	for i := range s.nodes {
		nd := &s.nodes[i]
		minX, maxX = min(minX, nd.x), max(maxX, nd.x)
		minY, maxY = min(minY, nd.y), max(maxY, nd.y)
		minZ = min(minZ, nd.z)
	}
	return minX, maxX, minY, maxY, minZ
}

func (s *clusterGraphState) projectionPlateBounds() (halfX, halfY, midX, midY float64) {
	minX, maxX, minY, maxY, _ := s.worldBounds()
	midX, midY = (minX+maxX)/2, (minY+maxY)/2
	halfX = clampF((maxX-minX)*0.5+58, 96, 210)
	halfY = clampF((maxY-minY)*0.5+48, 72, 130)
	return halfX, halfY, midX, midY
}

// paint3D renders the interactive orbital 3D Sunbeam graph with architectural
// reference planes/ground grid, contact halos, depth-sorted edges & shaded
// spheres, and priority-decluttered labels.
func (s *clusterGraphState) paint3D(pt scaledPainter, r ui.Rect, p deskColors) {
	s.ensureProjected()
	ox, oy := float64(r.X), float64(r.Y)
	sc := pt.sc
	canvasBg := p.Canvas.Mix(p.Sidebar, 0.55)

	// World XY bounds for architectural reference planes & ground grid.
	minX, maxX, minY, maxY, minZ := s.worldBounds()
	extent := math.Max(140, math.Max(maxX-minX, maxY-minY)*0.58+54)
	midX, midY := (minX+maxX)/2, (minY+maxY)/2

	needDepthSort := s.depthProjGen != s.projGen || s.depthIsRoot != s.isRoot ||
		len(s.depthEdges) != len(s.edges) || len(s.depthNodes) != len(s.nodes) || len(s.depthClusters) != len(s.clusters)
	if needDepthSort {
		if cap(s.depthClusters) < len(s.clusters) {
			s.depthClusters = make([]int, len(s.clusters))
		} else {
			s.depthClusters = s.depthClusters[:len(s.clusters)]
		}
		for i := range s.depthClusters {
			s.depthClusters[i] = i
		}
		if !s.isRoot {
			_, _, pmx, pmy := s.projectionPlateBounds()
			sort.Slice(s.depthClusters, func(a, b int) bool {
				pa := s.projectPoint(pmx, pmy, s.clusters[s.depthClusters[a]].cz)
				pb := s.projectPoint(pmx, pmy, s.clusters[s.depthClusters[b]].cz)
				return pa.camZ > pb.camZ
			})
		} else {
			sort.Slice(s.depthClusters, func(a, b int) bool {
				ca := &s.clusters[s.depthClusters[a]]
				cb := &s.clusters[s.depthClusters[b]]
				pa := s.projectPoint(ca.cx, ca.cy, ca.cz)
				pb := s.projectPoint(cb.cx, cb.cy, cb.cz)
				return pa.camZ < pb.camZ
			})
		}

		if cap(s.depthEdges) < len(s.edges) {
			s.depthEdges = make([]depthEdge, len(s.edges))
		} else {
			s.depthEdges = s.depthEdges[:len(s.edges)]
		}
		for i := range s.edges {
			e := &s.edges[i]
			za := s.screenPts[e.source].camZ
			zb := s.screenPts[e.target].camZ
			s.depthEdges[i] = depthEdge{idx: i, camZ: (za + zb) / 2}
		}
		sort.Slice(s.depthEdges, func(i, j int) bool { return s.depthEdges[i].camZ > s.depthEdges[j].camZ })

		if cap(s.depthNodes) < len(s.nodes) {
			s.depthNodes = make([]int, len(s.nodes))
		} else {
			s.depthNodes = s.depthNodes[:len(s.nodes)]
		}
		for i := range s.depthNodes {
			s.depthNodes[i] = i
		}
		sort.Slice(s.depthNodes, func(i, j int) bool {
			return s.screenPts[s.depthNodes[i]].camZ > s.screenPts[s.depthNodes[j]].camZ
		})

		s.depthProjGen = s.projGen
		s.depthIsRoot = s.isRoot
	}

	// 1. Sunbeam 3D Reference Geometry:
	placed3DLabels := s.placedLabels[:0]
	if cap(s.clusterTitled) < len(s.clusters) {
		s.clusterTitled = make([]bool, len(s.clusters))
	} else {
		s.clusterTitled = s.clusterTitled[:len(s.clusters)]
		clear(s.clusterTitled)
	}
	drawn3DClusters := s.clusterTitled
	if !s.isRoot {
		// Draw stratified SMASH layer planes (M0 bottom -> E middle -> D top).
		halfX, halfY, pmx, pmy := s.projectionPlateBounds()
		for _, ci := range s.depthClusters {
			cl := &s.clusters[ci]
			z := cl.cz
			c0 := s.projectPoint(pmx-halfX, pmy-halfY, z)
			c1 := s.projectPoint(pmx+halfX, pmy-halfY, z)
			c2 := s.projectPoint(pmx+halfX, pmy+halfY, z)
			c3 := s.projectPoint(pmx-halfX, pmy+halfY, z)

			plate := new(ui.Path)
			plate.MoveTo(float32(c0.sx+ox)*sc, float32(c0.sy+oy)*sc)
			plate.LineTo(float32(c1.sx+ox)*sc, float32(c1.sy+oy)*sc)
			plate.LineTo(float32(c2.sx+ox)*sc, float32(c2.sy+oy)*sc)
			plate.LineTo(float32(c3.sx+ox)*sc, float32(c3.sy+oy)*sc)
			plate.Close()
			fillA := float32(0.055)
			if s.dark {
				fillA = 0.08
			}
			pt.FillPath(plate, cl.color.Alpha(fillA))
			pt.StrokePath(plate, 1, cl.color.Alpha(0.32))

			// Place layer caption neatly beside the rightmost corner like an elevation callout.
			lx := float32(c1.sx+ox) + 10
			ly := float32(c1.sy+oy) - 6
			pt.RichText(lx, ly, 0, ui.Span{
				Text:   cl.fittedLabel,
				Size:   11.5,
				Weight: 500,
				Color:  cl.color.Mix(p.Muted, 0.25),
			})
		}
	} else {
		// Diary Constellation: calm perspective ground plane grid + contact halos + cluster rings.
		groundZ := minZ - 32.0
		const gridN = 4
		gridCol := p.Border.Alpha(0.45)
		if s.dark {
			gridCol = p.Border.Alpha(0.38)
		}
		for i := -gridN; i <= gridN; i++ {
			t := float64(i) / float64(gridN)
			a := s.projectPoint(midX+t*extent, midY-extent, groundZ)
			b := s.projectPoint(midX+t*extent, midY+extent, groundZ)
			drawSegmentScaled(pt, a.sx+ox, a.sy+oy, b.sx+ox, b.sy+oy, 0.8, gridCol)

			c := s.projectPoint(midX-extent, midY+t*extent, groundZ)
			d := s.projectPoint(midX+extent, midY+t*extent, groundZ)
			drawSegmentScaled(pt, c.sx+ox, c.sy+oy, d.sx+ox, d.sy+oy, 0.8, gridCol)
		}

		// Contact shadow halos on ground plane + projected 3D cluster rings + drop stems.
		min3DMembers := 2
		if len(s.nodes) > 40 {
			min3DMembers = 4
		}
		hasActiveAny := s.hasSelectedOrHighlighted || s.hovered >= 0
		for _, ci := range s.depthClusters {
			cl := &s.clusters[ci]
			if cl.layer == "ISOLATED" || len(cl.members) < min3DMembers {
				continue
			}
			activeCluster := false
			dimCluster := s.hasSpotlight
			if hasActiveAny {
				dimCluster = true
				for _, idx := range cl.members {
					nd := &s.nodes[idx]
					if nd.selected || idx == s.hovered || nd.highlighted {
						activeCluster = true
					}
					if !nd.dimmed {
						dimCluster = false
					}
				}
			}

			// Projected cluster ring in its elevation plane.
			ringR := math.Max(34, cl.radius*0.86)
			ring, topX, topY := buildProjectedEllipseScaled(s, ox, oy, cl.cx, cl.cy, cl.cz, ringR, 28, sc)
			fillA := float32(0.055)
			strokeA := float32(0.24)
			if s.dark {
				fillA = 0.085
				strokeA = 0.30
			}
			if activeCluster {
				fillA += 0.04
				strokeA += 0.16
			} else if dimCluster {
				fillA *= 0.45
				strokeA *= 0.45
			}
			pt.FillPath(ring, cl.color.Alpha(fillA))
			pt.StrokePath(ring, 1, cl.color.Alpha(strokeA))

			// Ensure the 3D cluster caption sits cleanly above both the ring and every member node.
			for _, idx := range cl.members {
				ny := s.screenPts[idx].sy + oy - s.nodeScreenRadius(idx) - 4
				if ny < topY {
					topY = ny
				}
			}
			if cl.fittedLabel != "" && topY-16 > oy+44 {
				lx := float32(topX) - cl.labelWidth/2
				ly := float32(topY) - 16
				box := ui.Rect{X: lx - 8, Y: ly - 4, W: cl.labelWidth + 16, H: geClusterSize + 10}
				collides := false
				if !activeCluster {
					for _, other := range placed3DLabels {
						if rectsOverlap(box, other) {
							collides = true
							break
						}
					}
				}
				if !collides {
					placed3DLabels = append(placed3DLabels, box)
					drawn3DClusters[ci] = true
					labelCol := cl.color.Mix(p.Muted, 0.30)
					if dimCluster {
						labelCol = p.Muted.Alpha(0.42)
					}
					pt.RichText(lx, ly, 0, ui.Span{
						Text:   cl.fittedLabel,
						Size:   geClusterSize,
						Weight: 500,
						Color:  labelCol,
					})
				}
			}

			// Sunbeam contact halo on the ground plane beneath the cluster.
			halo, _, _ := buildProjectedEllipseScaled(s, ox, oy, cl.cx, cl.cy, groundZ, ringR*0.72, 24, sc)
			haloAlpha := float32(0.045)
			if s.dark {
				haloAlpha = 0.10
			}
			pt.FillPath(halo, p.Scrim.Alpha(haloAlpha))

			// Subtle vertical drop stem from cluster hub to ground plane.
			hub := &s.nodes[cl.hubIndex]
			topPt := s.projectPoint(hub.x, hub.y, hub.z)
			botPt := s.projectPoint(hub.x, hub.y, groundZ)
			drawSegmentScaled(pt, topPt.sx+ox, topPt.sy+oy, botPt.sx+ox, botPt.sy+oy, 0.85, p.BorderStrong.Alpha(0.35))
		}
	}
	s.placedLabels = placed3DLabels

	// 2. Depth-sorted edges (back-to-front).
	vpMinX3, vpMaxX3 := ox-32, ox+float64(r.W)+32
	vpMinY3, vpMaxY3 := oy-32, oy+float64(r.H)+32
	massiveLOD3 := len(s.nodes) > 1000 && s.zoom < 1.15
	for _, de := range s.depthEdges {
		e := &s.edges[de.idx]
		a := s.screenPts[e.source]
		b := s.screenPts[e.target]
		x0, y0 := a.sx+ox, a.sy+oy
		x1, y1 := b.sx+ox, b.sy+oy
		if (x0 < vpMinX3 && x1 < vpMinX3) || (x0 > vpMaxX3 && x1 > vpMaxX3) ||
			(y0 < vpMinY3 && y1 < vpMinY3) || (y0 > vpMaxY3 && y1 > vpMaxY3) {
			continue
		}
		depthFade := float32(clampF(1.0-(de.camZ+140)/980.0, 0.35, 1.0))
		col := e.color.Alpha(e.opacity * depthFade)
		isFocusEdge := (s.hovered >= 0 && (e.source == s.hovered || e.target == s.hovered)) ||
			s.nodes[e.source].selected || s.nodes[e.target].selected
		if s.hovered >= 0 && (e.source == s.hovered || e.target == s.hovered) {
			col = p.Ink.Alpha(0.88)
		}
		if e.origin == "inferred" && (!massiveLOD3 || isFocusEdge) {
			path := new(ui.Path)
			path.Dash(0, 5*sc, 4*sc)
			path.MoveTo(float32(x0)*sc, float32(y0)*sc)
			path.LineTo(float32(x1)*sc, float32(y1)*sc)
			pt.StrokePath(path, e.width, col)
			continue
		}
		drawSegmentScaled(pt, x0, y0, x1, y1, e.width, col)
	}

	// 3. Depth-sorted nodes (back-to-front, frustum-culled Sunbeam 3D shaded solids).
	for _, i := range s.depthNodes {
		sp := s.screenPts[i]
		cx, cy := sp.sx+ox, sp.sy+oy
		rad := s.nodeScreenRadius(i)
		if cx+rad < vpMinX3 || cx-rad > vpMaxX3 || cy+rad < vpMinY3 || cy-rad > vpMaxY3 {
			continue
		}
		nd := &s.nodes[i]
		soften := float32(clampF((sp.camZ+60)/520.0*0.28, 0, 0.30))
		if nd.selected || i == s.hovered || nd.highlighted {
			soften = 0
		}
		drawSunbeamNodeScaled(pt, cx, cy, rad, nd.fillColor, p.Ink, canvasBg, nd.selected, i == s.hovered, soften)
	}

	// 4. Priority-decluttered labels (foreground nodes win collisions).
	s.paintDeclutteredLabels(pt, r, p, placed3DLabels, drawn3DClusters)
}

// drawSegment draws an arbitrary-angle crisp line segment directly on the GPU
// via a rotated rounded capsule, avoiding axis-aligned restrictions of pt.Line.
func drawSegment(pt *ui.Painter, x0, y0, x1, y1 float64, width float32, c ui.Color) {
	drawSegmentScaled(scaledPainter{pt: pt, sc: 1}, x0, y0, x1, y1, width, c)
}

func drawSegmentScaled(pt scaledPainter, x0, y0, x1, y1 float64, width float32, c ui.Color) {
	length := math.Hypot(x1-x0, y1-y0)
	if length < 0.25 {
		return
	}
	mx, my := float32((x0+x1)/2), float32((y0+y1)/2)
	angle := float32(math.Atan2(y1-y0, x1-x0) * 180 / math.Pi)
	pt.Transform(ui.Rotation(angle), mx, my, func() {
		half := float32(length)/2 + width/2
		pt.Fill(ui.Rect{X: mx - half, Y: my - width/2, W: 2 * half, H: width}, c, width/2)
	})
}

func buildProjectedEllipse(s *clusterGraphState, ox, oy, cx, cy, z, radius float64, segs int) (*ui.Path, float64, float64) {
	return buildProjectedEllipseScaled(s, ox, oy, cx, cy, z, radius, segs, 1)
}

func buildProjectedEllipseScaled(s *clusterGraphState, ox, oy, cx, cy, z, radius float64, segs int, sc float32) (*ui.Path, float64, float64) {
	path := new(ui.Path)
	minY := math.Inf(1)
	topX := cx
	for i := 0; i < segs; i++ {
		ang := float64(i) / float64(segs) * 2 * math.Pi
		pt := s.projectPoint(cx+math.Cos(ang)*radius, cy+math.Sin(ang)*radius, z)
		px, py := pt.sx+ox, pt.sy+oy
		if py < minY {
			minY = py
			topX = px
		}
		if i == 0 {
			path.MoveTo(float32(px)*sc, float32(py)*sc)
		} else {
			path.LineTo(float32(px)*sc, float32(py)*sc)
		}
	}
	path.Close()
	return path, topX, minY
}

func drawSunbeamNode(pt *ui.Painter, cx, cy, rad float64, fill, ink, canvasBg ui.Color, selected, hovered bool, depthSoften float32) {
	drawSunbeamNodeScaled(scaledPainter{pt: pt, sc: 1}, cx, cy, rad, fill, ink, canvasBg, selected, hovered, depthSoften)
}

func drawSunbeamNodeScaled(pt scaledPainter, cx, cy, rad float64, fill, ink, canvasBg ui.Color, selected, hovered bool, depthSoften float32) {
	if depthSoften > 0 {
		fill = fill.Mix(canvasBg, depthSoften)
	}
	if selected {
		// Concentric Sunbeam focus ring: canvas gap + crisp warm-ink ring.
		outerR := rad + 4.5
		pt.Fill(ui.Rect{X: float32(cx - outerR), Y: float32(cy - outerR), W: float32(2 * outerR), H: float32(2 * outerR)}, ink, float32(outerR))
		gapR := rad + 2.5
		pt.Fill(ui.Rect{X: float32(cx - gapR), Y: float32(cy - gapR), W: float32(2 * gapR), H: float32(2 * gapR)}, canvasBg, float32(gapR))
	} else if hovered {
		hoverR := rad + 3.0
		pt.Fill(ui.Rect{X: float32(cx - hoverR), Y: float32(cy - hoverR), W: float32(2 * hoverR), H: float32(2 * hoverR)}, ink.Alpha(0.35), float32(hoverR))
		gapR := rad + 1.5
		pt.Fill(ui.Rect{X: float32(cx - gapR), Y: float32(cy - gapR), W: float32(2 * gapR), H: float32(2 * gapR)}, canvasBg, float32(gapR))
	}

	box := ui.Rect{X: float32(cx - rad), Y: float32(cy - rad), W: float32(2 * rad), H: float32(2 * rad)}
	if rad < 3.8 && !selected && !hovered {
		pt.Fill(box, fill, float32(rad))
		return
	}
	// Warm top-left light shading (Sunbeam §7 solid feel, no neon glow).
	pt.FillGradient(box, ui.LinearGradient{
		From:  fill.Mix(ui.RGB(255, 255, 255), 0.28),
		To:    fill.Mix(ui.RGB(20, 18, 14), 0.20),
		Angle: 135,
	}, float32(rad))
}

func (s *clusterGraphState) paintDeclutteredLabels(pt scaledPainter, r ui.Rect, p deskColors, reserved []ui.Rect, clusterTitled []bool) {
	ox, oy := float64(r.X), float64(r.Y)
	w, h := float64(r.W), float64(r.H)
	denseOverview := len(s.nodes) > 40 && s.zoom < 0.95

	cands := s.labelCands[:0]
	consider := func(i int) {
		sp := s.screenPts[i]
		if sp.sx < -80 || sp.sx > w+80 || sp.sy < 24 || sp.sy > h-24 {
			return
		}
		nd := &s.nodes[i]
		if nd.label == "" {
			return
		}
		force := nd.selected || i == s.hovered
		if denseOverview && !force && !nd.highlighted {
			titled := nd.cluster >= 0 && nd.cluster < len(clusterTitled) && clusterTitled[nd.cluster]
			if nd.degree == 0 || (nd.isHub && titled) || nd.degree < 4 {
				return
			}
		}
		if nd.measuredFor != nd.label {
			// Lightweight approximate width for lazy off-hub nodes without re-shaping 8K strings.
			fitted := nd.label
			if len([]rune(fitted)) > 26 {
				fitted = string([]rune(fitted)[:25]) + "…"
			}
			nd.fitted = fitted
			nd.fittedWidth = float32(len([]rune(fitted))) * geLabelSize * 0.58
			nd.measuredFor = nd.label
		}
		if nd.fitted == "" {
			return
		}
		pri := float64(nd.degree) * 10
		if nd.selected {
			pri += 10000
		} else if i == s.hovered {
			pri += 8000
		} else if nd.highlighted {
			pri += 4000
		} else if nd.isHub {
			pri += 500
		}
		if s.is3D {
			// Closer nodes get higher label priority in 3D.
			pri -= sp.camZ * 0.25
		}
		cands = append(cands, labelCandidate{idx: i, priority: pri, force: force})
	}

	if denseOverview {
		for _, i := range s.denseLabelNodes {
			consider(i)
		}
		if s.hovered >= 0 && s.hovered < len(s.nodes) {
			hnd := &s.nodes[s.hovered]
			if !(hnd.degree >= 4 || hnd.selected || hnd.highlighted) {
				consider(s.hovered)
			}
		}
	} else {
		for i := range s.nodes {
			consider(i)
		}
	}
	s.labelCands = cands

	sort.Slice(cands, func(a, b int) bool {
		if cands[a].priority != cands[b].priority {
			return cands[a].priority > cands[b].priority
		}
		return s.nodes[cands[a].idx].id < s.nodes[cands[b].idx].id
	})

	const maxDrawnLabels = 48
	drawnLabels := 0
	placed := append(s.labelPlaced[:0], reserved...)
	for _, cand := range cands {
		if drawnLabels >= maxDrawnLabels && !cand.force {
			break
		}
		nd := &s.nodes[cand.idx]
		sp := s.screenPts[cand.idx]
		rad := s.nodeScreenRadius(cand.idx)
		lx := float32(sp.sx+ox) - nd.fittedWidth/2
		ly := float32(sp.sy + oy + rad + geLabelGap)
		padX := float32(4)
		padY := float32(2)
		if denseOverview {
			padX = 10
			padY = 6
		}
		box := ui.Rect{X: lx - padX, Y: ly - padY, W: nd.fittedWidth + 2*padX, H: geLabelSize + 2*padY + 4}

		if !cand.force {
			if nd.dimmed && len(s.nodes) > 12 {
				continue
			}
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
		col := nd.labelColor
		if s.is3D && !cand.force && !nd.highlighted {
			alpha := float32(clampF(1.0-(sp.camZ+120)/780.0, 0.32, 1.0))
			col = col.Alpha(alpha)
		}
		weight := 500
		if nd.selected || cand.idx == s.hovered {
			weight = 600
		}
		pt.RichText(lx, ly, 0, ui.Span{
			Text:   nd.fitted,
			Size:   geLabelSize,
			Weight: weight,
			Color:  col,
		})
		drawnLabels++
	}
	s.labelPlaced = placed
}

func rectsOverlap(a, b ui.Rect) bool {
	return a.X < b.X+b.W && a.X+a.W > b.X && a.Y < b.Y+b.H && a.Y+a.H > b.Y
}

// 2D geometry helpers for smooth organic cluster envelopes.

type vec2 struct{ x, y float64 }

func cross2(o, a, b vec2) float64 {
	return (a.x-o.x)*(b.y-o.y) - (a.y-o.y)*(b.x-o.x)
}

func convexHull2D(points []vec2) []vec2 {
	if len(points) <= 2 {
		return slices.Clone(points)
	}
	return convexHull2DInPlace(slices.Clone(points))
}

func convexHull2DInPlace(pts []vec2) []vec2 {
	if len(pts) <= 2 {
		return pts
	}
	sort.Slice(pts, func(i, j int) bool {
		if pts[i].x != pts[j].x {
			return pts[i].x < pts[j].x
		}
		return pts[i].y < pts[j].y
	})
	var lower []vec2
	for _, p := range pts {
		for len(lower) >= 2 && cross2(lower[len(lower)-2], lower[len(lower)-1], p) <= 0 {
			lower = lower[:len(lower)-1]
		}
		lower = append(lower, p)
	}
	var upper []vec2
	for i := len(pts) - 1; i >= 0; i-- {
		p := pts[i]
		for len(upper) >= 2 && cross2(upper[len(upper)-2], upper[len(upper)-1], p) <= 0 {
			upper = upper[:len(upper)-1]
		}
		upper = append(upper, p)
	}
	return append(lower[:len(lower)-1], upper[:len(upper)-1]...)
}

// buildRoundedHullPath expands a 2D convex hull outward by pad and joins its
// corners with smooth quadratic midpoint splines so clusters read as soft
// organic islands instead of sharp polygons.
func buildRoundedHullPath(hull []vec2, pad float64) *ui.Path {
	return buildRoundedHullPathScaled(hull, pad, 1)
}

func buildRoundedHullPathScaled(hull []vec2, pad, sc float64) *ui.Path {
	m := len(hull)
	if m == 0 {
		return nil
	}
	if m == 1 {
		p := new(ui.Path)
		p.Circle(float32(hull[0].x*sc), float32(hull[0].y*sc), float32(pad*sc))
		return p
	}
	if m == 2 {
		// Capsule around 2 points.
		a, b := hull[0], hull[1]
		dx, dy := b.x-a.x, b.y-a.y
		d := math.Hypot(dx, dy)
		if d < 1e-3 {
			p := new(ui.Path)
			p.Circle(float32(a.x*sc), float32(a.y*sc), float32(pad*sc))
			return p
		}
		ux, uy := dx/d, dy/d
		nx, ny := -uy*pad, ux*pad
		ex, ey := ux*pad, uy*pad
		hull = []vec2{
			{a.x - ex + nx*0.65, a.y - ey + ny*0.65},
			{a.x + nx, a.y + ny},
			{b.x + nx, b.y + ny},
			{b.x + ex + nx*0.65, b.y + ey + ny*0.65},
			{b.x + ex - nx*0.65, b.y + ey - ny*0.65},
			{b.x - nx, b.y - ny},
			{a.x - nx, a.y - ny},
			{a.x - ex - nx*0.65, a.y - ey - ny*0.65},
		}
		m = len(hull)
	} else {
		// Expand each hull vertex outward from the hull centroid.
		var cx, cy float64
		for _, v := range hull {
			cx += v.x
			cy += v.y
		}
		cx /= float64(m)
		cy /= float64(m)
		expanded := make([]vec2, m)
		for i, v := range hull {
			dx, dy := v.x-cx, v.y-cy
			d := math.Hypot(dx, dy)
			if d < 1e-3 {
				expanded[i] = vec2{v.x + pad, v.y}
			} else {
				expanded[i] = vec2{v.x + dx/d*pad, v.y + dy/d*pad}
			}
		}
		hull = expanded
	}

	path := new(ui.Path)
	startX := (hull[m-1].x + hull[0].x) / 2
	startY := (hull[m-1].y + hull[0].y) / 2
	path.MoveTo(float32(startX*sc), float32(startY*sc))
	for i := 0; i < m; i++ {
		next := hull[(i+1)%m]
		mx := (hull[i].x + next.x) / 2
		my := (hull[i].y + next.y) / 2
		path.QuadTo(float32(hull[i].x*sc), float32(hull[i].y*sc), float32(mx*sc), float32(my*sc))
	}
	path.Close()
	return path
}

func clampF(v, lo, hi float64) float64 {
	return math.Max(lo, math.Min(hi, v))
}
