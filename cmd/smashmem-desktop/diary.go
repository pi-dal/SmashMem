package main

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/pi-dal/smashmem/internal/store"
)

// Navigation keeps identifiers only. Reopening a projection must recheck both
// the Diary revision and the currently admitted evidence.
type graphLocation struct {
	// focus is a direct link from a conversation, artifact or source list.
	focus, projection   string
	selected, query     string
	diary, anchor, step string
	scope               string // "" (auto: Diary, fallback to Session ReAct when Diary empty), "session", "memory", or "diary"
	reactThread         string
	reactOffset         int
}

func (a *application) graphLocation() graphLocation {
	return a.history[a.historyIndex].graph
}

func (r graphLocation) root() bool { return r.diary == "" && r.focus == "" }

func (a *application) openGraphNode(id string) {
	a.navigate(location{page: pageGraph, graph: graphLocation{focus: id, selected: id}})
}

func (a *application) openDiary(doc, anchor string) {
	a.navigate(location{page: pageGraph, graph: graphLocation{selected: "D:" + doc, anchor: anchor}})
}

func (a *application) refreshGraph() {
	a.graphRequest++
	a.clearAnalysis()
	a.graphData = store.ThreeLayerGraph{}
	a.reactGraph = store.ReActGraph{}
	a.reactSelectedID = ""
	a.reactFocusedThread = ""
	a.reactFailed = false
	a.graphLoading, a.graphFailed = true, false
	a.errMsg = ""
	route := a.graphLocation()
	route.query, route.selected = a.graphSearch, a.selectedNodeID
	go a.loadDiary(a.graphRequest, route)
}

// activeGraphTab returns the canonical 3-layer SMASH / Catslog graph view:
// "session" (ReAct execution hypergraph), "memory" (cleaned filter over Session),
// or "diary" (D-layer document projection graph).
func (a *application) activeGraphTab() string {
	route := a.graphLocation()
	if !route.root() {
		return "diary"
	}
	switch route.scope {
	case "session", "memory", "diary":
		return route.scope
	}
	if len(a.graphData.Nodes) == 0 && len(a.reactGraph.Nodes) > 0 {
		return "session"
	}
	return "diary"
}

func (a *application) isSessionGraph() bool {
	return a.activeGraphTab() == "session"
}

func (a *application) isMemoryFilterGraph() bool {
	return a.activeGraphTab() == "memory"
}

func (a *application) isReActGraph() bool {
	tab := a.activeGraphTab()
	return tab == "session" || tab == "memory"
}

func (a *application) openReActSession(scope, threadID string, offset int) {
	if scope != "memory" {
		scope = "session"
	}
	if offset < 0 {
		offset = 0
	}
	a.navigate(location{page: pageGraph, graph: graphLocation{
		scope:       scope,
		reactThread: threadID,
		reactOffset: offset,
	}})
}

func (a *application) loadDiary(request uint64, route graphLocation) {
	if route.root() && (route.scope == "session" || route.scope == "memory") {
		rg, err := a.fetchReAct(route.scope, route.reactThread)
		a.post(func() {
			if request != a.graphRequest {
				return
			}
			a.graphLoading = false
			if err != nil {
				a.reactFailed = true
				a.graphFailed = true
				a.errMsg = err.Error()
				if a.booting && a.page == pageGraph {
					a.finishBoot()
				}
				return
			}
			a.reactGraph = rg
			a.reactState = reactCanvasState{}
			a.reactFocusedThread = route.reactThread
			if a.booting && a.page == pageGraph {
				a.finishBoot()
			}
		})
		return
	}

	g, err := a.fetchDiary(route)
	var fallbackReAct store.ReActGraph
	if err == nil && route.root() && route.scope == "" && route.query == "" && route.selected == "" && len(g.Nodes) == 0 {
		// Align with SMASH §3.1 & Catslog §04-05: when no Diary projections exist
		// yet, open directly on the unified merged Session ReAct Graph (no pagination).
		if rg, rerr := a.fetchReAct("session", ""); rerr == nil && len(rg.Nodes) > 0 {
			fallbackReAct = rg
		}
	}
	a.post(func() {
		if request != a.graphRequest {
			return
		}
		a.graphLoading = false
		if err != nil {
			a.graphFailed = true
			a.errMsg = err.Error()
			if a.booting && a.page == pageGraph {
				a.finishBoot()
			}
			return
		}
		if len(fallbackReAct.Nodes) > 0 {
			a.reactGraph = fallbackReAct
			a.reactState = reactCanvasState{}
			a.reactFocusedThread = ""
			if a.booting && a.page == pageGraph {
				a.finishBoot()
			}
			return
		}
		a.graphData = g
		if a.booting && a.page == pageGraph {
			a.finishBoot()
		}
		for _, n := range g.Nodes {
			if n.ID == route.selected && (!route.root() || route.anchor == "" || n.Properties["anchor"] == route.anchor) {
				a.inspectNode(n.ID)
				return
			}
		}
		a.inspectNode("")
		if route.selected != "" {
			a.noticeMsg = "The selected revision is unavailable. Choose a current entry."
		}
		if route.focus != "" && len(g.Nodes) > 0 {
			a.inspectNode(route.focus)
		} else if route.diary != "" && len(g.Nodes) > 1 {
			a.inspectNode(g.Nodes[1].ID)
		}
	})
}

func (a *application) fetchReAct(mode, threadID string) (store.ReActGraph, error) {
	var rg store.ReActGraph
	var path string
	if strings.TrimSpace(threadID) == "" {
		path = fmt.Sprintf("/api/v1/graph/react?mode=%s&sessions=10000&per_session=12",
			url.QueryEscape(mode))
	} else {
		path = fmt.Sprintf("/api/v1/graph/react?mode=%s&limit=2000&thread_id=%s",
			url.QueryEscape(mode), url.QueryEscape(threadID))
	}
	err := a.getJSON(path, &rg)
	return rg, err
}

func (a *application) setGraphScope(scope string) {
	if scope == "session" || scope == "memory" {
		// Preserve current merged / explicit session scope when switching between
		// Session Graph and its Memory Graph filter.
		cur := a.graphLocation()
		a.openReActSession(scope, cur.reactThread, 0)
		return
	}
	a.navigate(location{page: pageGraph, graph: graphLocation{scope: scope}})
}

func (a *application) fetchDiary(route graphLocation) (store.ThreeLayerGraph, error) {
	var g store.ThreeLayerGraph
	limit := 10000
	if route.focus != "" || route.diary != "" {
		limit = 200
	}
	if strings.HasPrefix(route.focus, "M0:") {
		limit = 40
	}
	path := fmt.Sprintf("/api/v1/graph/layers?limit=%d&overlays=none", limit)
	if route.focus != "" {
		if err := a.getJSON(path+"&d=0&e=1&m0=1&focus="+url.QueryEscape(route.focus), &g); err != nil {
			return store.ThreeLayerGraph{}, err
		}
		if route.diary != "" {
			// An explicit source link from a memory must still refer to the
			// same revision and the same projection on every visit.
			m, err := a.readDiary(route.diary)
			if err != nil {
				return store.ThreeLayerGraph{}, err
			}
			if !m.Visible || m.ID != route.anchor || m.ProjectionSources[route.projection] == "" || "M0:"+m.ProjectionSources[route.projection] != route.focus {
				return store.ThreeLayerGraph{}, errEvidence
			}
		}
		return focusedEvidence(g, route)
	}
	if route.root() && route.scope == "sessions" {
		if err := a.getJSON("/api/v1/graph/sessions?limit=64&q="+url.QueryEscape(route.query), &g); err != nil {
			return store.ThreeLayerGraph{}, err
		}
		return g, nil
	}
	path += "&d=1&visible_d=1"
	if route.root() {
		path += "&e=0&m0=0&q=" + url.QueryEscape(route.query)
		if route.query == "" && route.selected != "" {
			path += "&focus=" + url.QueryEscape(route.selected)
		}
		if err := a.getJSON(path, &g); err != nil {
			return g, err
		}
		out := diaryOnly(g)
		return out, nil
	}
	if err := a.getJSON(path+"&e=1&m0=1&focus="+url.QueryEscape(route.diary), &g); err != nil {
		return g, err
	}
	m, err := a.readDiary(route.diary)
	if err != nil {
		return store.ThreeLayerGraph{}, err
	}
	return diaryProjection(g, route, m)
}

func (a *application) readDiary(id string) (store.Memory, error) {
	var m store.Memory
	err := a.getJSON("/api/v1/memories/"+url.PathEscape(strings.TrimPrefix(id, "D:")), &m)
	return m, err
}

var errEvidence = errors.New("This entry or its evidence is no longer available. Return to the diary graph and select it again.")

// A focus hint affects ordering only. Keep the requested artifact and its
// source, or the requested source and only its admitted execution steps.
func focusedEvidence(g store.ThreeLayerGraph, route graphLocation) (store.ThreeLayerGraph, error) {
	nodes := map[string]store.GraphNode{}
	for _, n := range g.Nodes {
		if n.Status == "visible" {
			nodes[n.ID] = n
		}
	}
	root := nodes[route.focus]
	if root.Layer != "E" && root.Layer != "M0" {
		return store.ThreeLayerGraph{}, errEvidence
	}
	if route.projection != "" {
		root.Properties = maps.Clone(root.Properties)
		if root.Properties == nil {
			root.Properties = map[string]any{}
		}
		root.Properties["projection_ids"] = []string{route.projection}
	}
	out := store.ThreeLayerGraph{Nodes: []store.GraphNode{root}, Layers: []string{root.Layer}, Counts: map[string]int{root.Layer: 1}}
	for _, e := range g.Edges {
		if e.Extension || !e.CrossLayer || e.Kind != "anchors_to" || (e.Source != root.ID && e.Target != root.ID) {
			continue
		}
		step, source := nodes[e.Source], nodes[e.Target]
		pid, _ := step.Properties["projection_id"].(string)
		if step.Layer != "E" || source.Layer != "M0" || pid == "" || source.RawID == "" || step.Properties["source_id"] != source.RawID || (route.projection != "" && pid != route.projection) {
			continue
		}
		other := step
		if root.Layer == "E" {
			other = source
		}
		if out.Counts[other.Layer] == 0 {
			out.Layers = append(out.Layers, other.Layer)
		}
		out.Nodes = append(out.Nodes, other)
		out.Counts[other.Layer]++
		out.Edges = append(out.Edges, e)
	}
	if root.Layer == "E" && len(out.Edges) == 0 {
		return store.ThreeLayerGraph{}, errEvidence
	}
	return out, nil
}

// Filter again on the client when attached to an older local engine.
func diaryOnly(g store.ThreeLayerGraph) store.ThreeLayerGraph {
	out := store.ThreeLayerGraph{Counts: map[string]int{}, Layers: []string{"D"}}
	visible := map[string]bool{}
	for _, n := range g.Nodes {
		if n.Layer == "D" && n.Status == "visible" {
			visible[n.ID] = true
			out.Nodes = append(out.Nodes, n)
			out.Counts["D"]++
		}
	}
	for _, e := range g.Edges {
		if visible[e.Source] && visible[e.Target] {
			out.Edges = append(out.Edges, e)
		}
	}
	return out
}

// Focus prioritizes records within a bounded snapshot. It is not itself a
// provenance filter. Only traverse edges corroborated by the pinned manifest.
func diaryProjection(g store.ThreeLayerGraph, route graphLocation, m store.Memory) (store.ThreeLayerGraph, error) {
	var out store.ThreeLayerGraph
	byID := map[string]store.GraphNode{}
	for _, n := range g.Nodes {
		if n.Status == "visible" {
			byID[n.ID] = n
		}
	}
	root := byID[route.diary]
	if root.Layer != "D" || !m.Visible || m.Doc != root.RawID || m.ID == "" || m.ID != route.anchor || root.Properties["anchor"] != route.anchor {
		return out, errEvidence
	}
	out.Counts = map[string]int{}
	add := func(n store.GraphNode) {
		if out.Counts[n.Layer] == 0 {
			out.Layers = append(out.Layers, n.Layer)
		}
		out.Nodes = append(out.Nodes, n)
		out.Counts[n.Layer]++
	}
	add(root)
	var step store.GraphNode
	for _, e := range g.Edges {
		if e.Extension || e.Source != root.ID || !e.CrossLayer {
			continue
		}
		n := byID[e.Target]
		switch {
		case n.Layer == "E" && e.Kind == "provenance":
			pid, _ := n.Properties["projection_id"].(string)
			src, _ := n.Properties["source_id"].(string)
			if pid == "" || src == "" || m.ProjectionSources[pid] != src {
				continue
			}
			if n.ID == route.step {
				step = n
			}
		case n.Layer == "M0" && e.Kind == "anchors_to":
			// Manually written entries can have a source without an E step.
			var ids []string
			for pid, source := range m.ProjectionSources {
				if source != "" && source == n.RawID {
					ids = append(ids, pid)
				}
			}
			if len(ids) == 0 {
				continue
			}
			slices.Sort(ids)
			n.Properties = maps.Clone(n.Properties)
			if n.Properties == nil {
				n.Properties = map[string]any{}
			}
			n.Properties["projection_ids"] = ids
			if n.Label == n.RawID {
				n.Label = "Original source"
			}
		default:
			continue
		}
		add(n)
		out.Edges = append(out.Edges, e)
	}
	if route.step == "" {
		return out, nil
	}
	if step.ID != "" {
		src, _ := step.Properties["source_id"].(string)
		for _, e := range g.Edges {
			if !e.Extension && e.Source == step.ID && e.Kind == "anchors_to" && e.CrossLayer && e.Target == "M0:"+src && byID[e.Target].Layer == "M0" {
				return store.ThreeLayerGraph{Nodes: []store.GraphNode{step, byID[e.Target]}, Edges: []store.GraphEdge{e}, Layers: []string{"E", "M0"}, Counts: map[string]int{"E": 1, "M0": 1}}, nil
			}
		}
	}
	return store.ThreeLayerGraph{}, errEvidence
}
