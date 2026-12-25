package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// GraphNode is a unified node in SmashMem's Three-Layer Extensible Graph (M0 / E / D / OVERLAY).
type GraphNode struct {
	ID         string         `json:"id"`          // Prefixed: "D:<doc>", "E:<session>/<artifact>", "M0:<source>", "OV:<overlay>/<node>"
	RawID      string         `json:"raw_id"`
	Layer      string         `json:"layer"`       // "D" | "E" | "M0" | "OVERLAY"
	SubKind    string         `json:"sub_kind"`    // e.g. decision, tool_call, pi, entities
	Label      string         `json:"label"`
	Subtitle   string         `json:"subtitle"`
	Status     string         `json:"status"`      // "visible" | "withheld" | "active"
	Reason     string         `json:"reason,omitempty"`
	OverlayID  string         `json:"overlay_id,omitempty"`
	Properties map[string]any `json:"properties,omitempty"`
}

// GraphEdge is a directed or undirected relationship within or across layers.
type GraphEdge struct {
	ID                string `json:"id"`
	Source            string `json:"source"`
	Target            string `json:"target"`
	Kind              string `json:"kind"` // requires, corrects, supplements, supersedes, related, vis_to_out, anchors_to, ext, overlay
	CrossLayer        bool   `json:"cross_layer"`
	PropagatesClosure bool   `json:"propagates_closure"`
	Color             string `json:"color,omitempty"`
}

// ThreeLayerGraph is the complete snapshot rendered by SmashMem Desktop, CLI, MCP, and HTTP API.
type ThreeLayerGraph struct {
	Scope      string        `json:"scope"`
	Layers     []string      `json:"layers"`
	Nodes      []GraphNode   `json:"nodes"`
	Edges      []GraphEdge   `json:"edges"`
	Counts     map[string]int `json:"counts"`
	EdgeTypes  []EdgeTypeDef `json:"edge_types"`
	Overlays   []OverlayDef  `json:"overlays"`
}

// GraphQueryOptions filters which layers, overlays, and node caps are included in the 3-layer graph snapshot.
type GraphQueryOptions struct {
	IncludeD        bool
	IncludeE        bool
	IncludeM0       bool
	IncludeOverlays []string // empty means all enabled overlays
	LimitPerLayer   int
	Query           string
}

// DefaultGraphOptions returns all three layers enabled with sensible node limits for interactive viewing.
func DefaultGraphOptions() GraphQueryOptions {
	return GraphQueryOptions{
		IncludeD:      true,
		IncludeE:      true,
		IncludeM0:     true,
		LimitPerLayer: 40,
	}
}

// BuildThreeLayerGraph projects SMASH's immutable M0, E, D tables plus enabled overlays and custom links into one unified graph.
func (s *Store) BuildThreeLayerGraph(ctx context.Context, opt GraphQueryOptions) (ThreeLayerGraph, error) {
	if opt.LimitPerLayer <= 0 || opt.LimitPerLayer > 200 {
		opt.LimitPerLayer = 40
	}
	res := ThreeLayerGraph{
		Scope:  s.scope,
		Counts: map[string]int{"D": 0, "E": 0, "M0": 0, "OVERLAY": 0},
	}
	if opt.IncludeD {
		res.Layers = append(res.Layers, "D")
	}
	if opt.IncludeE {
		res.Layers = append(res.Layers, "E")
	}
	if opt.IncludeM0 {
		res.Layers = append(res.Layers, "M0")
	}

	edgeTypes, _ := s.ListEdgeTypes(ctx)
	res.EdgeTypes = edgeTypes
	edgeTypeColor := map[string]string{}
	edgeTypeClosure := map[string]bool{}
	for _, et := range edgeTypes {
		edgeTypeColor[et.Name] = et.Color
		edgeTypeClosure[et.Name] = et.PropagatesClosure
	}

	overlays, _ := s.ListOverlays(ctx)
	res.Overlays = overlays

	nodeSet := map[string]bool{}
	addNode := func(n GraphNode) {
		if nodeSet[n.ID] {
			return
		}
		nodeSet[n.ID] = true
		res.Nodes = append(res.Nodes, n)
		res.Counts[n.Layer]++
	}
	edgeSeq := 0
	edgeSeen := map[string]bool{}
	addEdge := func(src, dst, kind string, cross, prop bool, color string) {
		if !nodeSet[src] || !nodeSet[dst] || src == dst {
			return
		}
		key := src + "->" + dst + ":" + kind
		if edgeSeen[key] {
			return
		}
		edgeSeen[key] = true
		edgeSeq++
		if color == "" {
			color = edgeTypeColor[kind]
		}
		res.Edges = append(res.Edges, GraphEdge{
			ID:                fmt.Sprintf("ge-%d", edgeSeq),
			Source:            src,
			Target:            dst,
			Kind:              kind,
			CrossLayer:        cross,
			PropagatesClosure: prop,
			Color:             color,
		})
	}

	qFilter := strings.ToLower(strings.TrimSpace(opt.Query))

	// 1. Layer D: Active head memories in pm_documents + pm_entries
	dDocs := map[string]int{} // doc_id -> head_revision
	if opt.IncludeD {
		rows, err := s.db.Query(ctx, `
			SELECT d.doc_id, d.head_revision, e.eid, e.body,
				COALESCE(mm.title, ''), COALESCE(mm.unit_type, 'fact'), COALESCE(mm.origin, 'manual'),
				pm_entry_reason($1, e.doc_id, e.revision, e.eid)
			FROM pm_documents d
			JOIN pm_entries e ON e.scope=d.scope AND e.doc_id=d.doc_id AND e.revision=d.head_revision
			LEFT JOIN sm_memory_meta mm ON mm.scope=e.scope AND mm.doc=e.doc_id AND mm.revision=e.revision AND mm.eid=e.eid
			WHERE d.scope=$1 AND e.status='active'
			ORDER BY COALESCE(mm.created_at, now()) DESC, d.doc_id DESC
			LIMIT $2`, s.scope, opt.LimitPerLayer)
		if err != nil {
			return res, err
		}
		for rows.Next() {
			var doc, eid, body, title, unitType, origin string
			var rev int
			var reason *string
			if err := rows.Scan(&doc, &rev, &eid, &body, &title, &unitType, &origin, &reason); err != nil {
				rows.Close()
				return res, err
			}
			if title == "" {
				title = firstLine(body, 48)
			}
			status := "visible"
			why := ""
			if reason != nil {
				status = "withheld"
				why = *reason
				title = "[withheld: " + doc + "]"
				body = ""
			}
			if qFilter != "" && !strings.Contains(strings.ToLower(title+" "+body+" "+doc), qFilter) {
				continue
			}
			dDocs[doc] = rev
			addNode(GraphNode{
				ID:       "D:" + doc,
				RawID:    doc,
				Layer:    "D",
				SubKind:  unitType,
				Label:    title,
				Subtitle: fmt.Sprintf("rev %d %s", rev, origin),
				Status:   status,
				Reason:   why,
				Properties: map[string]any{
					"doc":      doc,
					"revision": rev,
					"eid":      eid,
				},
			})
		}
		rows.Close()
	}

	// 2. Layer E: Session Execution Hypergraph artifacts (pm_hg_artifacts)
	eProjToArt := map[string]string{} // projection_id -> E node ID
	if opt.IncludeE {
		rows, err := s.db.Query(ctx, `
			SELECT session_id, artifact_id, kind, step_idx, body, COALESCE(projection_id, '')
			FROM pm_hg_artifacts
			WHERE scope=$1
			ORDER BY session_id DESC, step_idx DESC
			LIMIT $2`, s.scope, opt.LimitPerLayer)
		if err != nil {
			return res, err
		}
		for rows.Next() {
			var sess, aid, kind, body, projID string
			var step int
			if err := rows.Scan(&sess, &aid, &kind, &step, &body, &projID); err != nil {
				rows.Close()
				return res, err
			}
			if qFilter != "" && !strings.Contains(strings.ToLower(aid+" "+body+" "+sess), qFilter) {
				continue
			}
			nid := "E:" + aid
			if projID != "" {
				eProjToArt[projID] = nid
			}
			addNode(GraphNode{
				ID:       nid,
				RawID:    aid,
				Layer:    "E",
				SubKind:  kind,
				Label:    firstLine(body, 46),
				Subtitle: fmt.Sprintf("step %d %s", step, kind),
				Status:   "visible",
				Properties: map[string]any{
					"session_id":    sess,
					"artifact_id":   aid,
					"step":          step,
					"projection_id": projID,
				},
			})
		}
		rows.Close()
	}

	// 3. Layer M0: Immutable Raw Sources (pm_sources + sm_threads enrichment)
	if opt.IncludeM0 {
		rows, err := s.db.Query(ctx, `
			SELECT s.source_id, octet_length(s.body), s.withdrawn,
				COALESCE(t.source_kind, 'source'), COALESCE(t.title, s.source_id), COALESCE(t.workspace, '')
			FROM pm_sources s
			LEFT JOIN sm_threads t ON t.scope=s.scope AND t.source_id=s.source_id
			WHERE s.scope=$1
			ORDER BY COALESCE(t.updated_at, now()) DESC, s.source_id DESC
			LIMIT $2`, s.scope, opt.LimitPerLayer)
		if err != nil {
			return res, err
		}
		for rows.Next() {
			var srcID, kind, title, ws string
			var byteLen int
			var withdrawn bool
			if err := rows.Scan(&srcID, &byteLen, &withdrawn, &kind, &title, &ws); err != nil {
				rows.Close()
				return res, err
			}
			if qFilter != "" && !strings.Contains(strings.ToLower(title+" "+srcID+" "+ws+" "+kind), qFilter) {
				continue
			}
			status := "visible"
			why := ""
			if withdrawn {
				status = "withheld"
				why = "source_withdrawn"
			}
			addNode(GraphNode{
				ID:       "M0:" + srcID,
				RawID:    srcID,
				Layer:    "M0",
				SubKind:  kind,
				Label:    firstLine(title, 48),
				Subtitle: fmt.Sprintf("%s %dB", kind, byteLen),
				Status:   status,
				Reason:   why,
				Properties: map[string]any{
					"source_id": srcID,
					"workspace": ws,
					"bytes":     byteLen,
				},
			})
		}
		rows.Close()
	}

	// 4. Pluggable Overlays (sm_overlay_nodes + sm_overlay_edges)
	enabledOverlays := map[string]bool{}
	if len(opt.IncludeOverlays) > 0 {
		for _, id := range opt.IncludeOverlays {
			enabledOverlays[id] = true
		}
	} else {
		for _, ov := range overlays {
			if ov.Enabled {
				enabledOverlays[ov.OverlayID] = true
			}
		}
	}
	if len(enabledOverlays) > 0 {
		ovIDs := make([]string, 0, len(enabledOverlays))
		for id := range enabledOverlays {
			ovIDs = append(ovIDs, id)
		}
		rows, err := s.db.Query(ctx, `
			SELECT overlay_id, node_id, label, node_type, anchor_layer, anchor_id, properties
			FROM sm_overlay_nodes
			WHERE scope=$1 AND overlay_id = ANY($2)
			LIMIT $3`, s.scope, ovIDs, opt.LimitPerLayer)
		if err == nil {
			type pendingAnchor struct {
				ovNodeID    string
				anchorLayer string
				anchorID    string
			}
			var anchors []pendingAnchor
			for rows.Next() {
				var ovID, nid, lbl, ntype, alayer, aid string
				var propsBytes []byte
				if rows.Scan(&ovID, &nid, &lbl, &ntype, &alayer, &aid, &propsBytes) == nil {
					var props map[string]any
					_ = json.Unmarshal(propsBytes, &props)
					fullID := "OV:" + ovID + "/" + nid
					addNode(GraphNode{
						ID:         fullID,
						RawID:      nid,
						Layer:      "OVERLAY",
						SubKind:    ntype,
						Label:      lbl,
						Subtitle:   "overlay " + ovID,
						Status:     "active",
						OverlayID:  ovID,
						Properties: props,
					})
					if aid != "" {
						anchors = append(anchors, pendingAnchor{fullID, alayer, aid})
					}
				}
			}
			rows.Close()
			for _, a := range anchors {
				target := a.anchorLayer + ":" + stripAnchorRevision(a.anchorID)
				addEdge(a.ovNodeID, target, "overlay_anchor", true, false, "#6d4aff")
			}
		}
		erows, err := s.db.Query(ctx, `
			SELECT overlay_id, src_node_id, dst_node_id, relation
			FROM sm_overlay_edges
			WHERE scope=$1 AND overlay_id = ANY($2)`, s.scope, ovIDs)
		if err == nil {
			for erows.Next() {
				var ovID, src, dst, rel string
				if erows.Scan(&ovID, &src, &dst, &rel) == nil {
					addEdge("OV:"+ovID+"/"+src, "OV:"+ovID+"/"+dst, rel, false, false, "#6d4aff")
				}
			}
			erows.Close()
		}
	}

	// 5. Intra-D SMASH Typed Links (pm_links)
	if opt.IncludeD {
		lrows, err := s.db.Query(ctx, `
			SELECT l.doc_id, l.kind, l.dst_doc_id
			FROM pm_links l
			JOIN pm_documents d ON d.scope=l.scope AND d.doc_id=l.doc_id AND d.head_revision=l.revision
			WHERE l.scope=$1`, s.scope)
		if err == nil {
			for lrows.Next() {
				var src, kind, dst string
				if lrows.Scan(&src, &kind, &dst) == nil {
					addEdge("D:"+src, "D:"+dst, kind, false, edgeTypeClosure[kind], edgeTypeColor[kind])
				}
			}
			lrows.Close()
		}
	}

	// 6. Intra-E Execution Hyperedges (pm_hg_vis -> pm_hg_out)
	if opt.IncludeE {
		hrows, err := s.db.Query(ctx, `
			SELECT v.artifact_id, o.artifact_id
			FROM pm_hg_vis v
			JOIN pm_hg_out o ON o.scope=v.scope AND o.session_id=v.session_id AND o.edge_id=v.edge_id
			WHERE v.scope=$1
			LIMIT 200`, s.scope)
		if err == nil {
			for hrows.Next() {
				var visID, outID string
				if hrows.Scan(&visID, &outID) == nil {
					addEdge("E:"+visID, "E:"+outID, "vis_to_out", false, false, "#0c6c86")
				}
			}
			hrows.Close()
		}
	}

	// 7. Cross-Layer Provenance Edges: D -> E -> M0 and D -> M0
	if opt.IncludeD && (opt.IncludeE || opt.IncludeM0) {
		mrows, err := s.db.Query(ctx, `
			SELECT em.doc_id, p.projection_id, p.source_id
			FROM pm_entry_manifest em
			JOIN pm_documents d ON d.scope=em.scope AND d.doc_id=em.doc_id AND d.head_revision=em.revision
			JOIN pm_projections p ON p.scope=em.scope AND p.projection_id=em.projection_id
			WHERE em.scope=$1`, s.scope)
		if err == nil {
			for mrows.Next() {
				var doc, projID, srcID string
				if mrows.Scan(&doc, &projID, &srcID) == nil {
					if eNode, ok := eProjToArt[projID]; ok && opt.IncludeE {
						addEdge("D:"+doc, eNode, "provenance", true, true, "#3451b2")
					} else if opt.IncludeM0 {
						addEdge("D:"+doc, "M0:"+srcID, "anchors_to", true, true, "#3451b2")
					}
				}
			}
			mrows.Close()
		}
	}
	if opt.IncludeE && opt.IncludeM0 {
		erows, err := s.db.Query(ctx, `
			SELECT a.artifact_id, p.source_id
			FROM pm_hg_artifacts a
			JOIN pm_projections p ON p.scope=a.scope AND p.projection_id=a.projection_id
			WHERE a.scope=$1 AND a.projection_id IS NOT NULL`, s.scope)
		if err == nil {
			for erows.Next() {
				var aid, srcID string
				if erows.Scan(&aid, &srcID) == nil {
					addEdge("E:"+aid, "M0:"+srcID, "anchors_to", true, false, "#0c6c86")
				}
			}
			erows.Close()
		}
	}

	// 8. Custom Extension Links (sm_ext_links)
	xrows, err := s.db.Query(ctx, `SELECT src_layer, src_id, dst_layer, dst_id, edge_type FROM sm_ext_links WHERE scope=$1`, s.scope)
	if err == nil {
		for xrows.Next() {
			var sl, sid, dl, did, et string
			if xrows.Scan(&sl, &sid, &dl, &did, &et) == nil {
				src := sl + ":" + stripAnchorRevision(sid)
				dst := dl + ":" + stripAnchorRevision(did)
				addEdge(src, dst, et, sl != dl, edgeTypeClosure[et], edgeTypeColor[et])
			}
		}
		xrows.Close()
	}

	return res, nil
}

func stripAnchorRevision(raw string) string {
	if idx := strings.IndexByte(raw, '@'); idx > 0 {
		return raw[:idx]
	}
	return raw
}
