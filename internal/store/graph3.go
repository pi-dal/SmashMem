package store

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/buildsense-ai/pledge-mem/pgstore"
)

// GraphNode is a unified node in SmashMem's Three-Layer Extensible Graph (M0 / E / D / OVERLAY).
type GraphNode struct {
	ID         string         `json:"id"` // Prefixed: "D:<doc>", "E:<session>/<artifact>", "M0:<source>", "OV:<overlay>/<node>"
	RawID      string         `json:"raw_id"`
	Layer      string         `json:"layer"`    // "D" | "E" | "M0" | "OVERLAY"
	SubKind    string         `json:"sub_kind"` // e.g. decision, tool_call, pi, entities
	Label      string         `json:"label"`
	Subtitle   string         `json:"subtitle"`
	Status     string         `json:"status"` // "visible" | "withheld" | "active"
	Reason     string         `json:"reason,omitempty"`
	OverlayID  string         `json:"overlay_id,omitempty"`
	Properties map[string]any `json:"properties,omitempty"`
}

// GraphEdge is a directed or undirected relationship within or across layers.
// Origin distinguishes observed mechanical execution/provenance facts ("execution"),
// explicitly authored Diary links ("authored"), Feynman/LLM inferred links ("inferred"),
// and custom user extension links ("extension").
type GraphEdge struct {
	ID                string `json:"id"`
	Source            string `json:"source"`
	Target            string `json:"target"`
	TargetAnchor      string `json:"target_anchor,omitempty"`
	Extension         bool   `json:"extension,omitempty"`
	Origin            string `json:"origin,omitempty"` // execution | authored | inferred | extension
	Reason            string `json:"reason,omitempty"`
	Kind              string `json:"kind"` // requires, corrects, supplements, supersedes, related, vis_to_out, anchors_to, ext, overlay
	CrossLayer        bool   `json:"cross_layer"`
	PropagatesClosure bool   `json:"propagates_closure"`
	Color             string `json:"color,omitempty"`
}

// ThreeLayerGraph is the complete snapshot rendered by SmashMem Desktop, CLI, MCP, and HTTP API.
type ThreeLayerGraph struct {
	Scope     string         `json:"scope"`
	Layers    []string       `json:"layers"`
	Nodes     []GraphNode    `json:"nodes"`
	Edges     []GraphEdge    `json:"edges"`
	Counts    map[string]int `json:"counts"`
	EdgeTypes []EdgeTypeDef  `json:"edge_types"`
	Overlays  []OverlayDef   `json:"overlays"`
}

// GraphQueryOptions filters which layers, overlays, and node caps are included in the 3-layer graph snapshot.
type GraphQueryOptions struct {
	IncludeD         bool
	VisibleDiaryOnly bool // Apply the Diary visibility gate before the per-layer cap.
	IncludeE         bool
	IncludeM0        bool
	IncludeOverlays  []string // empty means all enabled overlays
	LimitPerLayer    int
	Query            string
	Focus            string // Fully qualified node to prioritize in the bounded view.
}

// Artifact IDs are unique only inside a session.
func ExecutionNodeID(session, artifact string) string {
	return "E:" + url.PathEscape(session) + "/" + url.PathEscape(artifact)
}

func executionKey(id string) (string, string) {
	if !strings.HasPrefix(id, "E:") {
		return "", ""
	}
	session, artifact, ok := strings.Cut(id[2:], "/")
	if !ok {
		return "", ""
	}
	session, e1 := url.PathUnescape(session)
	artifact, e2 := url.PathUnescape(artifact)
	if e1 != nil || e2 != nil {
		return "", ""
	}
	return session, artifact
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

	focusSession, focusArt := executionKey(opt.Focus)
	// 1. Layer D: Active head memories in pm_documents + pm_entries
	if opt.IncludeD {
		rows, err := s.db.Query(ctx, `
			SELECT d.doc_id, d.head_revision, e.eid, e.body,
				COALESCE(mm.title, ''), COALESCE(mm.unit_type, 'fact'), COALESCE(mm.origin, 'manual'),
				pm_entry_reason($1, e.doc_id, e.revision, e.eid)
			FROM pm_documents d
			JOIN pm_entries e ON e.scope=d.scope AND e.doc_id=d.doc_id AND e.revision=d.head_revision
			LEFT JOIN sm_memory_meta mm ON mm.scope=e.scope AND mm.doc=e.doc_id AND mm.revision=e.revision AND mm.eid=e.eid
			WHERE d.scope=$1 AND e.status='active'
				AND (NOT $7 OR pm_entry_reason($1,e.doc_id,e.revision,e.eid) IS NULL)
				AND ($3='' OR strpos(lower(d.doc_id),$3)>0 OR
					(pm_entry_reason($1,e.doc_id,e.revision,e.eid) IS NULL AND strpos(lower(concat_ws(' ',mm.title,e.body)),$3)>0))
			ORDER BY ('D:'||d.doc_id=$4) DESC,
				((d.doc_id,d.head_revision,e.eid) IN (
				 SELECT em.doc_id,em.revision,em.eid FROM pm_entry_manifest em
				 JOIN pm_projections p USING(scope,projection_id)
				 WHERE em.scope=$1 AND ('M0:'||p.source_id=$4 OR em.projection_id IN (
				   SELECT projection_id FROM pm_hg_artifacts WHERE scope=$1 AND session_id=$5 AND artifact_id=$6
				 )))) DESC,
				COALESCE(mm.created_at, now()) DESC, d.doc_id DESC
			LIMIT $2`, s.scope, opt.LimitPerLayer, qFilter, opt.Focus, focusSession, focusArt, opt.VisibleDiaryOnly)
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
					"anchor":   pgstore.Anchor{Doc: doc, Revision: rev, EID: eid}.String(),
					"doc":      doc,
					"revision": rev,
					"eid":      eid,
				},
			})
		}
		rows.Close()
	}

	// 2. Layer E: Session Execution Hypergraph artifacts (pm_hg_artifacts)
	eProjToArt := map[string][]string{}
	eAliases := map[string]string{}
	if opt.IncludeE {
		diversify := opt.Focus == "" && !opt.IncludeD
		rows, err := s.db.Query(ctx, `
			WITH ranked_e AS (
				SELECT a.session_id, a.artifact_id, a.kind, a.step_idx, a.body,
					COALESCE(a.projection_id, '') AS projection_id,
					COALESCE(p.source_id, '') AS source_id,
					COALESCE(t.thread_id, '') AS thread_id,
					COALESCE(t.source_kind, '') AS source_kind,
					COALESCE(t.workspace, '') AS workspace,
					COALESCE(t.title, '') AS thread_title,
					t.updated_at,
					count(*) OVER (PARTITION BY a.artifact_id) AS duplicates,
					COALESCE(p.byte_start, 0) AS byte_start,
					COALESCE(p.byte_end, 0) AS byte_end,
					COALESCE(encode(p.digest, 'hex'), '') AS digest,
					COALESCE(ca.body, '') AS paired_call_body,
					COALESCE(ca.projection_id, '') AS paired_call_proj_id,
					CASE
						WHEN a.kind = 'tool_call' AND lower(ltrim(a.body)) ~ '^(read|read_file|view_file|ls|list_dir|find|find_by_name|glob|grep|grep_search|rg|read_board|skill_search|skill_read)([[:space:]\{]|$)' THEN 0
						WHEN a.kind = 'tool_return'
							AND COALESCE(ca.body, '') <> ''
							AND lower(ltrim(ca.body)) ~ '^(read|read_file|view_file|ls|list_dir|find|find_by_name|glob|grep|grep_search|rg|read_board|skill_search|skill_read)([[:space:]\{]|$)'
							AND strpos(lower(a.body), 'error') = 0
							AND strpos(lower(a.body), 'fail') = 0 THEN 0
						ELSE 1
					END AS signal_tier
				FROM pm_hg_artifacts a
				LEFT JOIN pm_projections p ON p.scope=a.scope AND p.projection_id=a.projection_id
				LEFT JOIN sm_threads t ON t.scope=a.scope AND t.session_id=a.session_id AND t.source_id=p.source_id
				LEFT JOIN LATERAL (
					SELECT c.body, c.projection_id
					FROM pm_hg_fn_edges fn
					JOIN pm_hg_artifacts c ON c.scope=fn.scope AND c.session_id=fn.session_id AND c.artifact_id=fn.call_id
					WHERE fn.scope=a.scope AND fn.session_id=a.session_id AND fn.return_id=a.artifact_id
					ORDER BY fn.call_id ASC
					LIMIT 1
				) ca ON a.kind = 'tool_return'
				WHERE a.scope=$1
					AND ($3='' OR strpos(lower(concat_ws(' ',a.artifact_id,a.body,a.session_id,a.kind,t.workspace,t.title,t.source_kind)),$3)>0)
					AND COALESCE(p.is_meta, false) = false
			),
			windowed_e AS (
				SELECT r.*,
					ROW_NUMBER() OVER (PARTITION BY r.session_id ORDER BY r.signal_tier DESC, r.step_idx DESC, r.artifact_id ASC) AS sess_rn
				FROM ranked_e r
			)
			SELECT session_id, artifact_id, kind, step_idx, body, projection_id,
				source_id, thread_id, source_kind, workspace, thread_title,
				duplicates, byte_start, byte_end, digest, paired_call_body, paired_call_proj_id
			FROM windowed_e
			ORDER BY (session_id=$4 AND artifact_id=$5) DESC,
				COALESCE('M0:'||source_id=$6, false) DESC,
				(projection_id IN (SELECT em.projection_id FROM pm_entry_manifest em
				 JOIN pm_documents d ON d.scope=em.scope AND d.doc_id=em.doc_id AND d.head_revision=em.revision
				 WHERE em.scope=$1 AND 'D:'||em.doc_id=$6)) DESC NULLS LAST,
				CASE WHEN $7 THEN ((sess_rn - 1) / 4) ELSE 0 END ASC,
				updated_at DESC NULLS LAST,
				CASE WHEN $7 THEN signal_tier ELSE 0 END DESC,
				session_id DESC, step_idx DESC, artifact_id
			LIMIT $2`, s.scope, opt.LimitPerLayer, qFilter, focusSession, focusArt, opt.Focus, diversify)
		if err != nil {
			return res, err
		}
		type rawERow struct {
			sess, aid, kind, body, pid, source, thread, srcKind, ws, threadTitle, pairedCall, pairedCallPID, digest string
			step, duplicates, start, end                                                                            int
		}
		var rawRows []rawERow
		var gateIDs []string
		for rows.Next() {
			var r rawERow
			if err := rows.Scan(&r.sess, &r.aid, &r.kind, &r.step, &r.body, &r.pid, &r.source, &r.thread, &r.srcKind, &r.ws, &r.threadTitle, &r.duplicates, &r.start, &r.end, &r.digest, &r.pairedCall, &r.pairedCallPID); err != nil {
				rows.Close()
				return res, err
			}
			if r.srcKind == "" {
				r.srcKind = inferSourceKindFromID(r.source)
				if r.srcKind == "source" {
					r.srcKind = ""
				}
			}
			id := ExecutionNodeID(r.sess, r.aid)
			if r.duplicates == 1 {
				eAliases["E:"+r.aid] = id
			}
			gateIDs = append(gateIDs, r.pid)
			if r.pairedCallPID != "" {
				gateIDs = append(gateIDs, r.pairedCallPID)
			}
			rawRows = append(rawRows, r)
		}
		if err := rows.Err(); err != nil {
			return res, err
		}
		allowed, err := s.admittedProjections(ctx, gateIDs)
		if err != nil {
			return res, err
		}
		for _, r := range rawRows {
			id := ExecutionNodeID(r.sess, r.aid)
			if !allowed[r.pid] {
				if qFilter != "" {
					continue
				}
				n := GraphNode{
					ID:       id,
					RawID:    r.aid,
					Layer:    "E",
					SubKind:  r.kind,
					Label:    "[withheld]",
					Subtitle: fmt.Sprintf("step %d · %s", r.step, r.kind),
					Status:   "withheld",
					Reason:   "Evidence unavailable or dependency withheld",
				}
				eProjToArt[r.pid] = append(eProjToArt[r.pid], n.ID)
				addNode(n)
				continue
			}
			pairedCall := r.pairedCall
			if r.pairedCallPID != "" && !allowed[r.pairedCallPID] {
				pairedCall = ""
			}
			subKind, label := FormatArtifactELabel(r.kind, r.body, pairedCall, 72)
			subtitle := FormatArtifactESubtitle(r.srcKind, r.ws, CleanInlineSkillTitle(r.threadTitle), r.step, subKind)
			n := GraphNode{
				ID:       id,
				RawID:    r.aid,
				Layer:    "E",
				SubKind:  subKind,
				Label:    label,
				Subtitle: subtitle,
				Status:   "visible",
				Properties: map[string]any{
					"session_id": r.sess, "artifact_id": r.aid, "step": r.step, "projection_id": r.pid,
					"source_id": r.source, "thread_id": r.thread, "workspace": r.ws, "source_kind": r.srcKind,
					"byte_start": r.start, "byte_end": r.end, "digest": r.digest,
				},
			}
			eProjToArt[r.pid] = append(eProjToArt[r.pid], n.ID)
			addNode(n)
		}
	}
	// Resolve old overlay and extension references only when unambiguous.
	resolveNode := func(layer, raw string) string {
		if layer == "D" {
			raw = stripAnchorRevision(raw)
		}
		id := layer + ":" + raw
		if alias, ok := eAliases[id]; ok && !nodeSet[id] {
			return alias
		}
		return id
	}

	// 3. Layer M0: Immutable Raw Sources (pm_sources + sm_threads enrichment).
	// Order head-linked conversations newest-first and omit superseded
	// intermediate watcher snapshots unless focused or pinned by a D manifest.
	if opt.IncludeM0 {
		rows, err := s.db.Query(ctx, `
			SELECT s.source_id, octet_length(s.body), s.withdrawn,
				COALESCE(t.source_kind, ''), COALESCE(t.title, ''), COALESCE(t.workspace, ''), COALESCE(t.thread_id, ''),
				COALESCE(t.metadata->>'agent_name', ''), COALESCE(t.turn_count, 0),
				COALESCE(fb.projection_id, ''), COALESCE(fb.body, '')
			FROM pm_sources s
			LEFT JOIN sm_threads t ON t.scope=s.scope AND t.source_id=s.source_id
			LEFT JOIN LATERAL (
				SELECT COALESCE(a.projection_id, '') AS projection_id, left(a.body, 280) AS body
				FROM pm_hg_artifacts a
				LEFT JOIN pm_projections p ON p.scope=a.scope AND p.projection_id=a.projection_id
				WHERE a.scope=t.scope AND a.session_id=t.session_id
					AND COALESCE(p.is_meta, false) = false
					AND btrim(a.body) <> ''
				ORDER BY (a.kind = 'message') DESC, a.step_idx ASC, a.artifact_id ASC
				LIMIT 1
			) fb ON t.session_id IS NOT NULL AND (btrim(COALESCE(t.title, '')) = '' OR length(btrim(t.title)) = 36 OR t.title LIKE 'src-%')
			WHERE s.scope=$1
				AND (
					t.source_id IS NOT NULL
					OR 'M0:'||s.source_id = $4
					OR EXISTS (
						SELECT 1 FROM pm_projections p
						JOIN pm_entry_manifest em ON em.scope=p.scope AND em.projection_id=p.projection_id
						WHERE p.scope=s.scope AND p.source_id=s.source_id AND NOT p.is_meta
					)
					OR NOT EXISTS (
						SELECT 1 FROM sm_threads t2
						WHERE t2.scope=s.scope AND t2.source_id <> s.source_id
							AND (
								t2.source_id LIKE s.source_id || '-%'
								OR (
									s.source_id ~ '^src-(pi|codex|claude|agy|atif)-.+-[0-9a-f]{8}$'
									AND (
										t2.source_id = left(s.source_id, length(s.source_id)-9)
										OR t2.source_id LIKE left(s.source_id, length(s.source_id)-8) || '%'
									)
								)
							)
					)
				)
				AND ($3='' OR (NOT s.withdrawn AND strpos(lower(concat_ws(' ',t.title,s.source_id,t.workspace,t.source_kind,t.metadata->>'agent_name')),$3)>0))
			ORDER BY ('M0:'||s.source_id=$4) DESC,
			  (s.source_id IN (SELECT p.source_id FROM pm_projections p JOIN pm_hg_artifacts a
			   ON a.scope=p.scope AND a.projection_id=p.projection_id WHERE p.scope=$1 AND a.session_id=$5 AND a.artifact_id=$6)) DESC,
			  (s.source_id IN (SELECT p.source_id FROM pm_projections p JOIN pm_entry_manifest em
			   ON em.scope=p.scope AND em.projection_id=p.projection_id JOIN pm_documents d ON d.scope=em.scope
			   AND d.doc_id=em.doc_id AND d.head_revision=em.revision WHERE em.scope=$1 AND 'D:'||em.doc_id=$4)) DESC,
			  (t.source_id IS NOT NULL) DESC,
			  t.updated_at DESC NULLS LAST, s.source_id DESC
			LIMIT $2`, s.scope, opt.LimitPerLayer, qFilter, opt.Focus, focusSession, focusArt)
		if err != nil {
			return res, err
		}
		type rawM0Row struct {
			srcID, kind, title, ws, thread, agentName, fbPID, fbBody string
			byteLen, turnCount                                       int
			withdrawn                                                bool
		}
		var m0Rows []rawM0Row
		var fbGateIDs []string
		for rows.Next() {
			var r rawM0Row
			if err := rows.Scan(&r.srcID, &r.byteLen, &r.withdrawn, &r.kind, &r.title, &r.ws, &r.thread, &r.agentName, &r.turnCount, &r.fbPID, &r.fbBody); err != nil {
				rows.Close()
				return res, err
			}
			if r.fbPID != "" && !r.withdrawn {
				fbGateIDs = append(fbGateIDs, r.fbPID)
			}
			m0Rows = append(m0Rows, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return res, err
		}
		var fbAllowed map[string]bool
		if len(fbGateIDs) > 0 {
			fbAllowed, err = s.admittedProjections(ctx, fbGateIDs)
			if err != nil {
				return res, err
			}
		}
		for _, r := range m0Rows {
			kind := r.kind
			if kind == "" {
				kind = inferSourceKindFromID(r.srcID)
			}
			fbBody := r.fbBody
			if r.fbPID == "" || !fbAllowed[r.fbPID] {
				fbBody = ""
			}
			var displayTitle string
			if r.thread != "" || r.ws != "" || r.agentName != "" {
				displayTitle = FormatSessionDisplayTitle(r.title, r.ws, kind, r.agentName, fbBody)
			} else if strings.TrimSpace(r.title) != "" {
				displayTitle = CleanInlineSkillTitle(r.title)
			} else if strings.HasPrefix(r.srcID, "src-mem-") {
				displayTitle = "Manual memory source"
			} else {
				displayTitle = r.srcID
			}
			subtitle := FormatLibraryM0Subtitle(kind, r.ws, r.agentName, r.turnCount, r.byteLen)
			status := "visible"
			why := ""
			ws, thread, agentName := r.ws, r.thread, r.agentName
			if r.withdrawn {
				status = "withheld"
				why = "source_withdrawn"
				displayTitle, ws, thread, agentName = "[withheld]", "", "", ""
				subtitle = fmt.Sprintf("%s · %s", kind, FormatHumanBytes(r.byteLen))
			}
			addNode(GraphNode{
				ID:       "M0:" + r.srcID,
				RawID:    r.srcID,
				Layer:    "M0",
				SubKind:  kind,
				Label:    firstLine(displayTitle, 72),
				Subtitle: subtitle,
				Status:   status,
				Reason:   why,
				Properties: map[string]any{
					"source_id":  r.srcID,
					"workspace":  ws,
					"thread_id":  thread,
					"agent_name": agentName,
					"bytes":      r.byteLen,
				},
			})
		}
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
				target := resolveNode(a.anchorLayer, a.anchorID)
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

	// 5. Intra-D SMASH Typed Links (pm_links), distinguishing explicitly authored
	// links from Feynman/LLM inferred links recorded in sm_proposals.
	if opt.IncludeD {
		inferredReason := map[string]string{}
		if prows, perr := s.db.Query(ctx, `
			SELECT link_src, link_kind, link_dst, COALESCE(body, '')
			FROM sm_proposals
			WHERE scope=$1 AND kind='link' AND status='approved'`, s.scope); perr == nil {
			for prows.Next() {
				var lsrc, lkind, ldst, lbody string
				if prows.Scan(&lsrc, &lkind, &ldst, &lbody) == nil {
					inferredReason[lsrc+"|"+lkind+"|"+ldst] = lbody
				}
			}
			prows.Close()
		}
		if err := s.forEachDiaryLink(ctx, func(src, kind string, dst pgstore.Anchor) {
			before := len(res.Edges)
			addEdge("D:"+src, "D:"+dst.Doc, kind, false, edgeTypeClosure[kind], edgeTypeColor[kind])
			if len(res.Edges) > before {
				res.Edges[before].TargetAnchor = dst.String()
				if reason, ok := inferredReason[src+"|"+kind+"|"+dst.Doc]; ok {
					res.Edges[before].Origin = "inferred"
					res.Edges[before].Reason = reason
				} else {
					res.Edges[before].Origin = "authored"
				}
			}
		}); err != nil {
			return res, err
		}
	}

	// 6. Intra-E Execution Hyperedges (pm_hg_vis -> pm_hg_out) — mechanical execution facts.
	if opt.IncludeE {
		var eRawIDs []string
		for _, n := range res.Nodes {
			if n.Layer == "E" {
				eRawIDs = append(eRawIDs, n.RawID)
			}
		}
		hrows, err := s.db.Query(ctx, `
			SELECT v.session_id,v.artifact_id, o.artifact_id
			FROM pm_hg_vis v
			JOIN pm_hg_out o ON o.scope=v.scope AND o.session_id=v.session_id AND o.edge_id=v.edge_id
			WHERE v.scope=$1 AND v.artifact_id=ANY($2) AND o.artifact_id=ANY($2)`, s.scope, eRawIDs)
		if err == nil {
			for hrows.Next() {
				var sess, visID, outID string
				if hrows.Scan(&sess, &visID, &outID) == nil {
					before := len(res.Edges)
					addEdge(ExecutionNodeID(sess, visID), ExecutionNodeID(sess, outID), "vis_to_out", false, false, "#0c6c86")
					if len(res.Edges) > before {
						res.Edges[before].Origin = "execution"
					}
				}
			}
			hrows.Close()
		}
		drows, err := s.db.Query(ctx, `
			SELECT parent_session_id, parent_call_id, parent_return_id, child_session_id, child_terminal_id
			FROM pm_hg_delegations
			WHERE scope=$1 AND (parent_call_id=ANY($2) OR parent_return_id=ANY($2) OR child_terminal_id=ANY($2))`, s.scope, eRawIDs)
		if err == nil {
			for drows.Next() {
				var ps, pc, pr, cs, ct string
				if drows.Scan(&ps, &pc, &pr, &cs, &ct) == nil {
					addEdge(ExecutionNodeID(ps, pc), ExecutionNodeID(cs, ct), "delegation", false, false, "#6d4aff")
					addEdge(ExecutionNodeID(cs, ct), ExecutionNodeID(ps, pr), "delegation", false, false, "#6d4aff")
				}
			}
			drows.Close()
		}
	}

	// 7. Cross-Layer Provenance Edges: D -> E -> M0 and D -> M0
	if opt.IncludeD && (opt.IncludeE || opt.IncludeM0) {
		var docs []string
		for _, n := range res.Nodes {
			if n.Layer == "D" {
				docs = append(docs, n.RawID)
			}
		}
		mrows, err := s.db.Query(ctx, `
			SELECT em.doc_id, p.projection_id, p.source_id,
			       EXISTS (SELECT 1 FROM pm_hg_artifacts a WHERE a.scope=em.scope AND a.projection_id=em.projection_id)
			FROM pm_entry_manifest em
			JOIN pm_documents d ON d.scope=em.scope AND d.doc_id=em.doc_id AND d.head_revision=em.revision
			JOIN pm_projections p ON p.scope=em.scope AND p.projection_id=em.projection_id
			WHERE em.scope=$1 AND em.doc_id=ANY($2)`, s.scope, docs)
		if err != nil {
			return res, err
		}
		for mrows.Next() {
			var doc, projID, srcID string
			var hasStep bool
			if err := mrows.Scan(&doc, &projID, &srcID, &hasStep); err != nil {
				mrows.Close()
				return res, err
			}
			if nodes := eProjToArt[projID]; len(nodes) > 0 {
				for _, node := range nodes {
					before := len(res.Edges)
					addEdge("D:"+doc, node, "provenance", true, false, "#3451b2")
					if len(res.Edges) > before {
						res.Edges[before].Origin = "execution"
					}
				}
			} else if opt.IncludeM0 && (!opt.IncludeE || !hasStep) {
				// A step outside the window is not a manually authored memory.
				before := len(res.Edges)
				addEdge("D:"+doc, "M0:"+srcID, "anchors_to", true, false, "#3451b2")
				if len(res.Edges) > before {
					res.Edges[before].Origin = "execution"
				}
			}
		}
		if err := mrows.Err(); err != nil {
			return res, err
		}
	}
	if opt.IncludeE && opt.IncludeM0 {
		for _, n := range res.Nodes {
			if n.Layer == "E" {
				if src, _ := n.Properties["source_id"].(string); src != "" {
					before := len(res.Edges)
					addEdge(n.ID, "M0:"+src, "anchors_to", true, false, "#0c6c86")
					if len(res.Edges) > before {
						res.Edges[before].Origin = "execution"
					}
				}
			}
		}
	}

	// 8. Custom Extension Links (sm_ext_links)
	xrows, err := s.db.Query(ctx, `SELECT src_layer, src_id, dst_layer, dst_id, edge_type FROM sm_ext_links WHERE scope=$1`, s.scope)
	if err == nil {
		for xrows.Next() {
			var sl, sid, dl, did, et string
			if xrows.Scan(&sl, &sid, &dl, &did, &et) == nil {
				src := resolveNode(sl, sid)
				dst := resolveNode(dl, did)
				// User-defined edges never prove a projection or expand kernel closure.
				before := len(res.Edges)
				addEdge(src, dst, et, sl != dl, false, edgeTypeColor[et])
				if len(res.Edges) > before {
					res.Edges[before].Extension = true
					res.Edges[before].Origin = "extension"
				}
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

func inferSourceKindFromID(srcID string) string {
	switch {
	case strings.HasPrefix(srcID, "src-pi-"):
		return "pi"
	case strings.HasPrefix(srcID, "src-codex-"):
		return "codex"
	case strings.HasPrefix(srcID, "src-claude-"):
		return "claude"
	case strings.HasPrefix(srcID, "src-agy-"):
		return "agy"
	case strings.HasPrefix(srcID, "src-atif-"):
		return "atif"
	case strings.HasPrefix(srcID, "src-mem-"):
		return "memory"
	default:
		return "source"
	}
}

func workspaceClusterName(ws, kind string) string {
	w := strings.TrimSpace(strings.TrimRight(ws, "/\\"))
	if w != "" {
		parts := strings.FieldsFunc(w, func(r rune) bool { return r == '/' || r == '\\' })
		if len(parts) > 0 {
			last := parts[len(parts)-1]
			if last != "" && last != "." && last != "~" {
				return last
			}
		}
	}
	switch kind {
	case "pi":
		return "Pi sessions"
	case "codex":
		return "Codex sessions"
	case "claude":
		return "Claude Code"
	case "agy":
		return "Antigravity"
	case "atif":
		return "Harbor ATIF"
	default:
		return "Workspace"
	}
}

func isRawUUIDTitle(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) != 36 {
		return false
	}
	for i, ch := range s {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if ch != '-' {
				return false
			}
			continue
		}
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')) {
			return false
		}
	}
	return true
}

// SessionDirectoryGraph builds SMASH's $0 deterministic cross-session directory
// graph (D_det): visible, non-withdrawn sessions grouped by L2 workspace cluster
// and linked chronologically via canonical `continues` edges, each anchored to M0.
func (s *Store) SessionDirectoryGraph(ctx context.Context, query string, limit int) (ThreeLayerGraph, error) {
	if limit <= 0 {
		limit = 64
	}
	if limit > 200 {
		limit = 200
	}
	qFilter := strings.ToLower(strings.TrimSpace(query))
	res := ThreeLayerGraph{
		Scope:  s.scope,
		Layers: []string{"M0"},
		Counts: map[string]int{"D": 0, "E": 0, "M0": 0, "OVERLAY": 0},
	}

	rows, err := s.db.Query(ctx, `
		SELECT t.thread_id, t.source_kind, t.source_id, t.session_id, t.title, t.workspace,
		       t.turn_count, t.artifact_count, octet_length(s.body),
		       COALESCE(t.metadata->>'agent_name', ''),
		       COALESCE(fb.projection_id, ''), COALESCE(fb.body, '')
		FROM sm_threads t
		JOIN pm_sources s ON s.scope=t.scope AND s.source_id=t.source_id
		LEFT JOIN LATERAL (
			SELECT COALESCE(a.projection_id, '') AS projection_id, left(a.body, 280) AS body
			FROM pm_hg_artifacts a
			LEFT JOIN pm_projections p ON p.scope=a.scope AND p.projection_id=a.projection_id
			WHERE a.scope=t.scope AND a.session_id=t.session_id
				AND COALESCE(p.is_meta, false) = false
				AND btrim(a.body) <> ''
			ORDER BY (a.kind = 'message') DESC, a.step_idx ASC, a.artifact_id ASC
			LIMIT 1
		) fb ON btrim(COALESCE(t.title, '')) = '' OR length(btrim(t.title)) = 36 OR t.title LIKE 'src-%'
		WHERE t.scope=$1 AND NOT s.withdrawn
			AND ($2='' OR strpos(lower(concat_ws(' ', t.title, t.workspace, t.source_kind, t.thread_id, t.metadata->>'agent_name')), $2) > 0)
		ORDER BY t.updated_at DESC, t.thread_id DESC
		LIMIT $3`, s.scope, qFilter, limit)
	if err != nil {
		return res, err
	}
	defer rows.Close()

	type sessItem struct {
		tid, kind, srcID, sessID, title, ws, agentName, fbPID, fbBody string
		turns, arts, byteLen                                          int
	}
	var items []sessItem
	var sdGateIDs []string
	for rows.Next() {
		var it sessItem
		if err := rows.Scan(&it.tid, &it.kind, &it.srcID, &it.sessID, &it.title, &it.ws, &it.turns, &it.arts, &it.byteLen, &it.agentName, &it.fbPID, &it.fbBody); err != nil {
			return res, err
		}
		if it.fbPID != "" {
			sdGateIDs = append(sdGateIDs, it.fbPID)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return res, err
	}
	var sdAllowed map[string]bool
	if len(sdGateIDs) > 0 {
		sdAllowed, err = s.admittedProjections(ctx, sdGateIDs)
		if err != nil {
			return res, err
		}
	}

	byCluster := map[string][]string{}
	clusterOrder := []string{}
	for _, it := range items {
		tid, kind, srcID, sessID, title, ws, agentName := it.tid, it.kind, it.srcID, it.sessID, it.title, it.ws, it.agentName
		turns, arts, byteLen := it.turns, it.arts, it.byteLen
		fallbackBody := it.fbBody
		if it.fbPID == "" || !sdAllowed[it.fbPID] {
			fallbackBody = ""
		}
		cluster := workspaceClusterName(ws, kind)
		label := FormatSessionDisplayTitle(title, ws, kind, agentName, fallbackBody)
		label = firstLine(label, 52)
		sub := fmt.Sprintf("%s · %d turns", kind, turns)
		if cluster != "" && !strings.EqualFold(cluster, kind) {
			sub = fmt.Sprintf("%s · %s · %d turns", kind, cluster, turns)
		}
		nodeID := "M0:" + srcID
		res.Nodes = append(res.Nodes, GraphNode{
			ID:       nodeID,
			RawID:    srcID,
			Layer:    "M0",
			SubKind:  kind,
			Label:    label,
			Subtitle: sub,
			Status:   "visible",
			Properties: map[string]any{
				"thread_id":      tid,
				"source_id":      srcID,
				"session_id":     sessID,
				"workspace":      ws,
				"cluster_key":    cluster,
				"turn_count":     turns,
				"artifact_count": arts,
				"bytes":          byteLen,
			},
		})
		res.Counts["M0"]++
		if _, seen := byCluster[cluster]; !seen {
			clusterOrder = append(clusterOrder, cluster)
		}
		byCluster[cluster] = append(byCluster[cluster], nodeID)
	}
	if err := rows.Err(); err != nil {
		return res, err
	}

	// Within each workspace L2 cluster, connect sessions in chronological chain
	// (rows arrived newest-first, so index i continues from index i+1).
	edgeSeq := 0
	for _, cluster := range clusterOrder {
		members := byCluster[cluster]
		for i := 0; i+1 < len(members); i++ {
			edgeSeq++
			res.Edges = append(res.Edges, GraphEdge{
				ID:     fmt.Sprintf("se-%d", edgeSeq),
				Source: members[i],
				Target: members[i+1],
				Kind:   "continues",
			})
		}
	}
	return res, nil
}
