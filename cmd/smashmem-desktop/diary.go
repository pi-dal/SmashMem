package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/pi-dal/smashmem/internal/store"
)

const (
	diaryProgressiveStageLimit    = 80
	reactProgressiveStageSessions = 16
	reactFocusedWindowSteps       = 240
)

// Navigation keeps identifiers only. Reopening a projection must recheck both
// the Diary revision and the currently admitted evidence.
type graphLocation struct {
	// focus is a direct link from a conversation, artifact or source list.
	focus, projection   string
	selected, query     string
	diary, anchor, step string
	scope               string // "" (auto: Diary on root, Memory on Source/Step drill-down), "session", "memory", or "diary"
	reactThread         string
	reactOffset         int
	reactOffsetSet      bool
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
	a.cancelGraphRequest()
	a.graphRequest++
	a.clearAnalysis()
	a.graphData = store.ThreeLayerGraph{}
	a.reactGraph = store.ReActGraph{}
	a.reactSelectedID = ""
	a.reactFocusedThread = ""
	a.reactFailed = false
	a.graphLoading, a.graphFailed = true, false
	a.graphExpanding = false
	a.graphExpandErr = ""
	a.graphPreserveViewport = false
	a.errMsg = ""
	a.noticeMsg = ""
	route := a.graphLocation()
	route.query, route.selected = a.graphSearch, a.selectedNodeID
	ctx, cancel := context.WithCancel(context.Background())
	a.graphCancel = cancel
	go a.loadDiary(ctx, a.graphRequest, route)
}

// retryGraphFullLoad retries only the background Stage 2 full-scope expansion
// while keeping the already-visible Stage 1 partial graph, selection, and viewport intact.
func (a *application) retryGraphFullLoad() {
	if a.graphLoading {
		return
	}
	if len(a.graphData.Nodes) == 0 && len(a.reactGraph.Nodes) == 0 {
		a.refreshGraph()
		return
	}
	a.cancelGraphRequest()
	a.graphRequest++
	req := a.graphRequest
	a.graphExpanding = true
	a.graphExpandErr = ""
	route := a.graphLocation()
	route.query, route.selected = a.graphSearch, a.selectedNodeID
	ctx, cancel := context.WithCancel(context.Background())
	a.graphCancel = cancel
	if a.isReActGraph() && strings.TrimSpace(route.reactThread) == "" {
		mode := a.activeGraphTab()
		go a.expandReActFull(ctx, req, mode)
		return
	}
	go a.expandDiaryFull(ctx, req, route)
}

// activeGraphTab returns the canonical 3-layer SMASH / Catslog graph view:
// "session" (ReAct execution hypergraph), "memory" (cleaned filter over Session),
// or "diary" (D-layer document projection graph).
func (a *application) activeGraphTab() string {
	route := a.graphLocation()
	if !route.root() {
		if len(a.reactGraph.Nodes) > 0 {
			if route.scope == "session" {
				return "session"
			}
			return "memory"
		}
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
		scope:          scope,
		reactThread:    threadID,
		reactOffset:    offset,
		reactOffsetSet: threadID != "",
	}})
}

func parseExecutionArtifactID(id string) string {
	if !strings.HasPrefix(id, "E:") {
		return ""
	}
	_, art, ok := strings.Cut(id[2:], "/")
	if !ok {
		return ""
	}
	unesc, err := url.PathUnescape(art)
	if err != nil {
		return ""
	}
	return unesc
}

func isSourceOrStepRoute(route graphLocation) bool {
	if route.root() {
		return false
	}
	return route.step != "" || strings.HasPrefix(route.focus, "M0:") || strings.HasPrefix(route.focus, "E:")
}

func resolveFocusedReActSelection(rg store.ReActGraph, route graphLocation) string {
	targetArt := ""
	switch {
	case route.step != "":
		targetArt = parseExecutionArtifactID(route.step)
	case strings.HasPrefix(route.focus, "E:"):
		targetArt = parseExecutionArtifactID(route.focus)
	}
	if targetArt != "" {
		wantID := "A:" + targetArt
		for _, nd := range rg.Nodes {
			if nd.ID == wantID || nd.ArtifactID == targetArt {
				return nd.ID
			}
		}
	}
	if route.projection != "" {
		for _, nd := range rg.Nodes {
			if nd.ProjectionID == route.projection {
				return nd.ID
			}
		}
	}
	return ""
}

func (a *application) loadFocusedSourceOrStep(ctx context.Context, route graphLocation) (store.ReActGraph, string, string, store.ThreeLayerGraph, error) {
	mode := "memory"
	if route.scope == "session" {
		mode = "session"
	}

	// 1. Enforce fail-closed revision & projection admission when drilling down from a Diary/Memory entry.
	var verifiedFallback store.ThreeLayerGraph
	hasVerifiedFallback := false
	if route.diary != "" {
		if route.focus != "" {
			m, err := a.readDiaryCtx(ctx, route.diary)
			if err != nil {
				return store.ReActGraph{}, "", "", store.ThreeLayerGraph{}, err
			}
			if !m.Visible || m.ID != route.anchor || m.ProjectionSources[route.projection] == "" || "M0:"+m.ProjectionSources[route.projection] != route.focus {
				return store.ReActGraph{}, "", "", store.ThreeLayerGraph{}, errEvidence
			}
		} else if route.step != "" {
			g, err := a.fetchDiaryStage(ctx, route, 200)
			if err != nil {
				return store.ReActGraph{}, "", "", store.ThreeLayerGraph{}, err
			}
			verifiedFallback = g
			hasVerifiedFallback = true
		}
	}

	target := route.focus
	projID := route.projection
	if route.step != "" {
		target = route.step
		projID = ""
	}
	offset := -1
	if route.reactOffsetSet {
		offset = max(0, route.reactOffset)
		projID = ""
	}

	rg, err := a.fetchReActWindowCtx(ctx, mode, target, projID, offset, reactFocusedWindowSteps)
	if err != nil {
		if isWithheldOrMissingErr(err) {
			return store.ReActGraph{}, "", "", store.ThreeLayerGraph{}, errEvidence
		}
		if isRouteNotFoundErr(err) {
			if hasVerifiedFallback {
				return store.ReActGraph{}, "", "", verifiedFallback, nil
			}
			g, ferr := a.fetchDiaryStage(ctx, route, 200)
			return store.ReActGraph{}, "", "", g, ferr
		}
		return store.ReActGraph{}, "", "", store.ThreeLayerGraph{}, err
	}

	if len(rg.Nodes) > 0 {
		selID := ""
		if !route.reactOffsetSet {
			selID = resolveFocusedReActSelection(rg, route)
			if strings.HasPrefix(target, "E:") && selID == "" {
				return store.ReActGraph{}, "", "", store.ThreeLayerGraph{}, errEvidence
			}
		}
		effectiveScope := mode
		if route.scope == "" && selID != "" {
			for _, nd := range rg.Nodes {
				if nd.ID == selID && !nd.Retained {
					effectiveScope = "session"
					rg.Mode = "session"
					break
				}
			}
		}
		return rg, selID, effectiveScope, store.ThreeLayerGraph{}, nil
	}

	// TotalSteps == 0: valid only for non-withdrawn standalone M0 sources without Layer-E execution artifacts.
	if strings.HasPrefix(target, "E:") {
		return store.ReActGraph{}, "", "", store.ThreeLayerGraph{}, errEvidence
	}
	if hasVerifiedFallback {
		return store.ReActGraph{}, "", "", verifiedFallback, nil
	}
	g, ferr := a.fetchDiaryStage(ctx, route, 40)
	return store.ReActGraph{}, "", "", g, ferr
}

func (a *application) loadDiary(ctx context.Context, request uint64, route graphLocation) {
	if isSourceOrStepRoute(route) {
		rg, selReActID, effectiveScope, fallbackGraph, err := a.loadFocusedSourceOrStep(ctx, route)
		a.post(func() {
			if request != a.graphRequest || ctx.Err() != nil {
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
			if len(rg.Nodes) > 0 {
				if a.historyIndex >= 0 && a.historyIndex < len(a.history) && a.history[a.historyIndex].graph.scope == "" {
					a.history[a.historyIndex].graph.scope = effectiveScope
				}
				a.reactGraph = rg
				a.reactState = reactCanvasState{}
				a.reactSelectedID = selReActID
				a.reactFocusedThread = ""
				a.graphExpanding = false
				a.graphExpandErr = ""
				if a.booting && a.page == pageGraph {
					a.finishBoot()
				}
				return
			}
			a.graphData = fallbackGraph
			a.graphExpanding = false
			a.graphExpandErr = ""
			if a.booting && a.page == pageGraph {
				a.finishBoot()
			}
			for _, n := range fallbackGraph.Nodes {
				if n.ID == route.selected {
					a.inspectNode(n.ID)
					return
				}
			}
			if route.focus != "" && len(fallbackGraph.Nodes) > 0 {
				a.inspectNode(route.focus)
			} else if len(fallbackGraph.Nodes) > 1 {
				a.inspectNode(fallbackGraph.Nodes[1].ID)
			}
		})
		return
	}

	if route.root() && (route.scope == "session" || route.scope == "memory") {
		merged := strings.TrimSpace(route.reactThread) == ""
		stage1Sessions := 10000
		if merged {
			stage1Sessions = reactProgressiveStageSessions
		}
		var rg store.ReActGraph
		var err error
		if merged {
			rg, err = a.fetchReActCtx(ctx, route.scope, "", stage1Sessions)
		} else {
			off := -1
			if route.reactOffsetSet {
				off = max(0, route.reactOffset)
			}
			rg, err = a.fetchReActWindowCtx(ctx, route.scope, route.reactThread, "", off, reactFocusedWindowSteps)
		}
		needsFull := err == nil && merged && (rg.HasMore || len(rg.Sessions) >= reactProgressiveStageSessions)
		a.post(func() {
			if request != a.graphRequest || ctx.Err() != nil {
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
			a.graphExpanding = needsFull
			a.graphExpandErr = ""
			if a.booting && a.page == pageGraph {
				a.finishBoot()
			}
		})
		if needsFull {
			a.expandReActFull(ctx, request, route.scope)
		}
		return
	}

	progressiveDiary := route.root() && route.scope != "sessions"
	stage1Limit := 10000
	if progressiveDiary {
		stage1Limit = diaryProgressiveStageLimit
	}
	g, err := a.fetchDiaryStage(ctx, route, stage1Limit)
	var fallbackReAct store.ReActGraph
	fallbackNeedsFull := false
	if err == nil && route.root() && route.scope == "" && route.query == "" && route.selected == "" && len(g.Nodes) == 0 {
		// Align with SMASH §3.1 & Catslog §04-05: when no Diary projections exist
		// yet, open directly on the unified merged Session ReAct Graph progressively.
		if rg, rerr := a.fetchReActCtx(ctx, "session", "", reactProgressiveStageSessions); rerr == nil && len(rg.Nodes) > 0 {
			fallbackReAct = rg
			fallbackNeedsFull = rg.HasMore || len(rg.Sessions) >= reactProgressiveStageSessions
		}
	}
	needsFullDiary := err == nil && progressiveDiary && len(fallbackReAct.Nodes) == 0 &&
		(g.HasMore || len(g.Nodes) >= diaryProgressiveStageLimit)

	a.post(func() {
		if request != a.graphRequest || ctx.Err() != nil {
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
			a.graphExpanding = fallbackNeedsFull
			a.graphExpandErr = ""
			if a.booting && a.page == pageGraph {
				a.finishBoot()
			}
			return
		}
		a.graphData = g
		a.graphExpanding = needsFullDiary
		a.graphExpandErr = ""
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
		if route.selected != "" && !needsFullDiary {
			a.noticeMsg = "The selected revision is unavailable. Choose a current entry."
		}
		if route.focus != "" && len(g.Nodes) > 0 {
			a.inspectNode(route.focus)
		} else if route.diary != "" && len(g.Nodes) > 1 {
			a.inspectNode(g.Nodes[1].ID)
		}
	})

	if fallbackNeedsFull {
		a.expandReActFull(ctx, request, "session")
		return
	}
	if needsFullDiary {
		a.expandDiaryFull(ctx, request, route)
	}
}

func (a *application) expandDiaryFull(ctx context.Context, request uint64, route graphLocation) {
	full, err := a.fetchDiaryStage(ctx, route, 10000)
	a.post(func() {
		if request != a.graphRequest || ctx.Err() != nil {
			return
		}
		a.graphExpanding = false
		if err != nil {
			// Keep the already-usable Stage 1 partial graph visible and offer recovery.
			a.graphExpandErr = err.Error()
			return
		}
		liveSelected := a.selectedNodeID
		a.graphExpandErr = ""
		a.graphPreserveViewport = true
		a.graphData = full

		// Preserve live user selection made while Stage 2 loaded, or resolve deferred route selection.
		if liveSelected != "" {
			for _, n := range full.Nodes {
				if n.ID == liveSelected {
					a.selectedNodeID = liveSelected
					return
				}
			}
		}
		if route.selected != "" {
			for _, n := range full.Nodes {
				if n.ID == route.selected && (!route.root() || route.anchor == "" || n.Properties["anchor"] == route.anchor) {
					a.inspectNode(n.ID)
					return
				}
			}
			a.inspectNode("")
			a.noticeMsg = "The selected revision is unavailable. Choose a current entry."
		}
	})
}

func (a *application) expandReActFull(ctx context.Context, request uint64, mode string) {
	full, err := a.fetchReActCtx(ctx, mode, "", 10000)
	a.post(func() {
		if request != a.graphRequest || ctx.Err() != nil {
			return
		}
		a.graphExpanding = false
		if err != nil {
			a.graphExpandErr = err.Error()
			return
		}
		liveSelected := a.reactSelectedID
		liveFocused := a.reactFocusedThread
		a.graphExpandErr = ""
		a.graphPreserveViewport = true
		a.reactGraph = full
		if liveSelected != "" {
			found := false
			for _, nd := range full.Nodes {
				if nd.ID == liveSelected {
					found = true
					break
				}
			}
			if !found {
				a.reactSelectedID = ""
			}
		}
		a.reactFocusedThread = liveFocused
	})
}

func (a *application) fetchReActCtx(ctx context.Context, mode, threadID string, sessions int) (store.ReActGraph, error) {
	if strings.TrimSpace(threadID) == "" {
		var rg store.ReActGraph
		if sessions <= 0 {
			sessions = 10000
		}
		path := fmt.Sprintf("/api/v1/graph/react?mode=%s&sessions=%d&per_session=12",
			url.QueryEscape(mode), sessions)
		err := a.getJSONCtx(ctx, path, &rg)
		return rg, err
	}
	return a.fetchReActWindowCtx(ctx, mode, threadID, "", -1, reactFocusedWindowSteps)
}

func (a *application) fetchReActWindowCtx(ctx context.Context, mode, threadID, projectionID string, offset, limit int) (store.ReActGraph, error) {
	var rg store.ReActGraph
	if limit <= 0 {
		limit = reactFocusedWindowSteps
	}
	path := fmt.Sprintf("/api/v1/graph/react?mode=%s&offset=%d&limit=%d&thread_id=%s",
		url.QueryEscape(mode), offset, limit, url.QueryEscape(threadID))
	if strings.TrimSpace(projectionID) != "" {
		path += "&projection_id=" + url.QueryEscape(strings.TrimSpace(projectionID))
	}
	err := a.getJSONCtx(ctx, path, &rg)
	return rg, err
}

func (a *application) shiftReActWindow(delta int) {
	rg := a.reactGraph
	if rg.Merged || rg.TotalSteps <= 0 {
		return
	}
	winLen := max(1, rg.WindowEnd-rg.WindowStart+1)
	if winLen < reactFocusedWindowSteps && rg.TotalSteps > reactFocusedWindowSteps {
		winLen = reactFocusedWindowSteps
	}
	curStart := max(0, rg.WindowStart-1)
	maxStart := max(0, rg.TotalSteps-winLen)
	nextStart := min(max(0, curStart+delta), maxStart)
	if nextStart == curStart {
		return
	}
	h := &a.history[a.historyIndex].graph
	h.reactOffset = nextStart
	h.reactOffsetSet = true
	if !h.root() {
		if h.diary == "" && strings.HasPrefix(h.focus, "E:") && rg.Thread.SourceID != "" {
			h.focus = "M0:" + rg.Thread.SourceID
		}
		if h.step != "" && rg.Thread.SourceID != "" && h.focus == "" {
			h.focus = "M0:" + rg.Thread.SourceID
			h.step = ""
		}
	}
	a.refreshGraph()
}

func (a *application) setFocusedReActMode(scope string) {
	if scope != "memory" {
		scope = "session"
	}
	h := &a.history[a.historyIndex].graph
	if h.scope == scope {
		return
	}
	h.scope = scope
	a.reactGraph.Mode = scope
	a.detailCameraKey = ""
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

func (a *application) fetchDiaryStage(ctx context.Context, route graphLocation, rootLimit int) (store.ThreeLayerGraph, error) {
	var g store.ThreeLayerGraph
	limit := rootLimit
	if limit <= 0 {
		limit = 10000
	}
	if route.focus != "" || route.diary != "" {
		limit = 200
	}
	if strings.HasPrefix(route.focus, "M0:") {
		limit = 40
	}
	path := fmt.Sprintf("/api/v1/graph/layers?limit=%d&overlays=none", limit)
	if route.focus != "" {
		if err := a.getJSONCtx(ctx, path+"&d=0&e=1&m0=1&focus="+url.QueryEscape(route.focus), &g); err != nil {
			return store.ThreeLayerGraph{}, err
		}
		if route.diary != "" {
			// An explicit source link from a memory must still refer to the
			// same revision and the same projection on every visit.
			m, err := a.readDiaryCtx(ctx, route.diary)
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
		if err := a.getJSONCtx(ctx, "/api/v1/graph/sessions?limit=64&q="+url.QueryEscape(route.query), &g); err != nil {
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
		if err := a.getJSONCtx(ctx, path, &g); err != nil {
			return g, err
		}
		out := diaryOnly(g)
		out.HasMore = g.HasMore
		return out, nil
	}
	if err := a.getJSONCtx(ctx, path+"&e=1&m0=1&focus="+url.QueryEscape(route.diary), &g); err != nil {
		return g, err
	}
	m, err := a.readDiaryCtx(ctx, route.diary)
	if err != nil {
		return store.ThreeLayerGraph{}, err
	}
	return diaryProjection(g, route, m)
}

func (a *application) readDiaryCtx(ctx context.Context, id string) (store.Memory, error) {
	var m store.Memory
	err := a.getJSONCtx(ctx, "/api/v1/memories/"+url.PathEscape(strings.TrimPrefix(id, "D:")), &m)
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
