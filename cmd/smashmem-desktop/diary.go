package main

import (
	"errors"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/pi-dal/smashmem/internal/store"
)

// Navigation keeps identifiers only. Reopening a projection must recheck both
// the Diary revision and the currently admitted evidence.
type graphLocation struct {
	overview            bool
	selected, query     string
	diary, anchor, step string
}

func (a *application) graphLocation() graphLocation {
	return a.history[a.historyIndex].graph
}

func (a *application) loadDiary(request uint64, route graphLocation) {
	g, err := a.fetchDiary(route)
	a.post(func() {
		if request != a.graphRequest {
			return
		}
		a.graphLoading = false
		if err != nil {
			a.inspectNode("")
			a.errMsg = err.Error()
			return
		}
		a.graphData = g
		for _, n := range g.Nodes {
			if n.ID == route.selected {
				a.inspectNode(n.ID)
				return
			}
		}
		a.inspectNode("")
		if route.diary != "" && len(g.Nodes) > 1 {
			a.inspectNode(g.Nodes[1].ID)
		}
	})
}

func (a *application) fetchDiary(route graphLocation) (store.ThreeLayerGraph, error) {
	var g store.ThreeLayerGraph
	path := "/api/v1/graph/layers?limit=200&overlays=none&d=1"
	if route.diary == "" {
		path += "&e=0&m0=0&q=" + url.QueryEscape(route.query)
		if route.query == "" && route.selected != "" {
			path += "&focus=" + url.QueryEscape(route.selected)
		}
		if err := a.getJSON(path, &g); err != nil {
			return g, err
		}
		return diaryOnly(g), nil
	}
	if err := a.getJSON(path+"&e=1&m0=1&focus="+url.QueryEscape(route.diary), &g); err != nil {
		return g, err
	}
	var m store.Memory
	if err := a.getJSON("/api/v1/memories/"+url.PathEscape(strings.TrimPrefix(route.diary, "D:")), &m); err != nil {
		return store.ThreeLayerGraph{}, err
	}
	return diaryProjection(g, route, m)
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
	unavailable := errors.New("This entry or its evidence is no longer available. Return to the diary graph and select it again.")
	byID := map[string]store.GraphNode{}
	for _, n := range g.Nodes {
		if n.Status == "visible" {
			byID[n.ID] = n
		}
	}
	root := byID[route.diary]
	if root.Layer != "D" || !m.Visible || m.Doc != root.RawID || m.ID == "" || m.ID != route.anchor || root.Properties["anchor"] != route.anchor {
		return out, unavailable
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
		if e.Source != root.ID || !e.CrossLayer {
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
			if e.Source == step.ID && e.Kind == "anchors_to" && e.CrossLayer && e.Target == "M0:"+src && byID[e.Target].Layer == "M0" {
				return store.ThreeLayerGraph{Nodes: []store.GraphNode{step, byID[e.Target]}, Edges: []store.GraphEdge{e}, Layers: []string{"E", "M0"}, Counts: map[string]int{"E": 1, "M0": 1}}, nil
			}
		}
	}
	return store.ThreeLayerGraph{}, unavailable
}
