package store

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/jackc/pgx/v5"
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
	HasMore   bool           `json:"has_more,omitempty"`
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
	if opt.LimitPerLayer <= 0 {
		opt.LimitPerLayer = 40
	}
	if opt.LimitPerLayer > 10000 {
		opt.LimitPerLayer = 10000
	}
	// Keep Layer E / M0 bounded against massive raw logs while allowing Layer D
	// Diary graphs to load all visible memories without an artificial 200-node cap.
	dLimit := opt.LimitPerLayer
	emLimit := min(opt.LimitPerLayer, 2000)
	res := ThreeLayerGraph{
		Scope:  s.scope,
		Counts: map[string]int{"D": 0, "E": 0, "M0": 0, "OVERLAY": 0},
	}
	if opt.IncludeD {
		res.Layers = append(res.Layers, "D")
	}
	var artTbl string
	if opt.IncludeE || opt.IncludeM0 {
		var err error
		artTbl, err = s.artifactReadTable(ctx)
		if err != nil {
			return res, err
		}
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

	skipOverlays := len(opt.IncludeOverlays) == 1 && opt.IncludeOverlays[0] == "__none__"
	var overlays []OverlayDef
	if !skipOverlays {
		overlays, _ = s.ListOverlays(ctx)
		res.Overlays = overlays
	}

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
	// 1. Layer D: Active head memories in pm_documents + pm_entries.
	// Fetch ordered candidates in bounded batches (for progressive fast stages)
	// without calling per-row PL/pgSQL pm_entry_reason inside SQL, then verify
	// Visible_T in MVCC-cached batches so pre-LIMIT visibility stays fail-closed.
	if opt.IncludeD {
		type rawDRow struct {
			doc, eid, body, title, unitType, origin string
			rev                                     int
		}
		var dBaseQuery string
		var dArgs []any
		if opt.Focus != "" {
			focusDoc := strings.TrimPrefix(opt.Focus, "D:")
			dBaseQuery = `
				WITH focus_entries AS MATERIALIZED (
					SELECT DISTINCT em.doc_id, em.revision, em.eid
					FROM pm_entry_manifest em
					JOIN pm_projections p USING (scope, projection_id)
					WHERE em.scope=$1 AND ('M0:'||p.source_id=$2 OR em.projection_id IN (
						SELECT projection_id FROM pm_hg_artifacts WHERE scope=$1 AND session_id=$3 AND artifact_id=$4
					))
				),
				focus_neighbors AS MATERIALIZED (
					SELECT DISTINCT l.dst_doc AS doc_id
					FROM pm_links l
					JOIN pm_documents d ON d.scope=l.scope AND d.doc_id=l.doc_id AND d.head_revision=l.revision
					WHERE l.scope=$1 AND $5 <> '' AND l.doc_id=$5
					UNION
					SELECT DISTINCT l.doc_id
					FROM pm_links l
					JOIN pm_documents d ON d.scope=l.scope AND d.doc_id=l.doc_id AND d.head_revision=l.revision
					WHERE l.scope=$1 AND $5 <> '' AND l.dst_doc=$5
				)
				SELECT d.doc_id, d.head_revision, e.eid, e.body,
					COALESCE(mm.title, ''), COALESCE(mm.unit_type, 'fact'), COALESCE(mm.origin, 'manual')
				FROM pm_documents d
				JOIN pm_entries e ON e.scope=d.scope AND e.doc_id=d.doc_id AND e.revision=d.head_revision
				LEFT JOIN sm_memory_meta mm ON mm.scope=e.scope AND mm.doc=e.doc_id AND mm.revision=e.revision AND mm.eid=e.eid
				LEFT JOIN focus_entries fe ON fe.doc_id=d.doc_id AND fe.revision=d.head_revision AND fe.eid=e.eid
				LEFT JOIN focus_neighbors fn ON fn.doc_id=d.doc_id
				WHERE d.scope=$1 AND e.status='active'
				ORDER BY ('D:'||d.doc_id=$2) DESC,
					(fn.doc_id IS NOT NULL) DESC,
					(fe.doc_id IS NOT NULL) DESC,
					COALESCE(mm.created_at, now()) DESC, d.doc_id DESC`
			if !strings.HasPrefix(opt.Focus, "D:") {
				focusDoc = ""
			}
			dArgs = []any{s.scope, opt.Focus, focusSession, focusArt, focusDoc}
		} else {
			dBaseQuery = `
				SELECT d.doc_id, d.head_revision, e.eid, e.body,
					COALESCE(mm.title, ''), COALESCE(mm.unit_type, 'fact'), COALESCE(mm.origin, 'manual')
				FROM pm_documents d
				JOIN pm_entries e ON e.scope=d.scope AND e.doc_id=d.doc_id AND e.revision=d.head_revision
				LEFT JOIN sm_memory_meta mm ON mm.scope=e.scope AND mm.doc=e.doc_id AND mm.revision=e.revision AND mm.eid=e.eid
				WHERE d.scope=$1 AND e.status='active'
				ORDER BY COALESCE(mm.created_at, now()) DESC, d.doc_id DESC`
			dArgs = []any{s.scope}
		}

		// When filtering by VisibleDiaryOnly without a text query and with a small stage
		// cap (e.g. progressive Stage 1 limit=80), page through candidates in bounded SQL
		// batches instead of verifying all 10,000 rows up front.
		pagedVisible := qFilter == "" && opt.VisibleDiaryOnly && dLimit < 10000
		addedD := 0
		if pagedVisible {
			batchSize := min(max(dLimit*2, 96), 2000)
			offset := 0
			for {
				q := dBaseQuery + fmt.Sprintf(" LIMIT %d OFFSET %d", batchSize, offset)
				rows, err := s.db.Query(ctx, q, dArgs...)
				if err != nil {
					return res, err
				}
				var batchRows []rawDRow
				var anchors []pgstore.Anchor
				for rows.Next() {
					var r rawDRow
					if err := rows.Scan(&r.doc, &r.rev, &r.eid, &r.body, &r.title, &r.unitType, &r.origin); err != nil {
						rows.Close()
						return res, err
					}
					batchRows = append(batchRows, r)
					anchors = append(anchors, pgstore.Anchor{Doc: r.doc, Revision: r.rev, EID: r.eid})
				}
				rows.Close()
				if err := rows.Err(); err != nil {
					return res, err
				}
				if len(batchRows) == 0 {
					break
				}
				reasons, err := s.entryReasonsBatch(ctx, s.db, anchors)
				if err != nil {
					return res, err
				}
				for i, r := range batchRows {
					if reasons[anchors[i]] != "" {
						continue
					}
					if addedD >= dLimit {
						res.HasMore = true
						break
					}
					title := r.title
					if title == "" {
						title = firstLine(r.body, 48)
					}
					addNode(GraphNode{
						ID:       "D:" + r.doc,
						RawID:    r.doc,
						Layer:    "D",
						SubKind:  r.unitType,
						Label:    title,
						Subtitle: fmt.Sprintf("rev %d %s", r.rev, r.origin),
						Status:   "visible",
						Properties: map[string]any{
							"anchor":   pgstore.Anchor{Doc: r.doc, Revision: r.rev, EID: r.eid}.String(),
							"doc":      r.doc,
							"revision": r.rev,
							"eid":      r.eid,
						},
					})
					addedD++
				}
				if res.HasMore || len(batchRows) < batchSize {
					break
				}
				offset += len(batchRows)
			}
		} else {
			dQuery := dBaseQuery
			if qFilter != "" {
				// Push case-insensitive text prefilter into SQL so non-matching TOAST bodies
				// never cross the wire; withheld entries still undergo fail-closed filtering below.
				qArgIdx := len(dArgs) + 1
				dArgs = append(dArgs, qFilter)
				orderIdx := strings.LastIndex(dQuery, "\n\t\t\t\tORDER BY ")
				if orderIdx > 0 {
					dQuery = dQuery[:orderIdx] + fmt.Sprintf(
						"\n\t\t\t\tAND (strpos(lower(d.doc_id), $%d) > 0 OR strpos(lower(COALESCE(mm.title, '') || ' ' || e.body), $%d) > 0)",
						qArgIdx, qArgIdx) + dQuery[orderIdx:]
				}
			}
			if qFilter == "" && !opt.VisibleDiaryOnly && dLimit < 10000 {
				dQuery += fmt.Sprintf(" LIMIT %d", dLimit+1)
			}
			rows, err := s.db.Query(ctx, dQuery, dArgs...)
			if err != nil {
				return res, err
			}
			var dRows []rawDRow
			var anchors []pgstore.Anchor
			for rows.Next() {
				var r rawDRow
				if err := rows.Scan(&r.doc, &r.rev, &r.eid, &r.body, &r.title, &r.unitType, &r.origin); err != nil {
					rows.Close()
					return res, err
				}
				// Pre-filter text query before proof verification (only doc_id or title+body).
				// Withheld rows will still have title/body matching revoked below after proof check.
				if qFilter != "" {
					if !strings.Contains(strings.ToLower(r.doc), qFilter) &&
						!strings.Contains(strings.ToLower(r.title+" "+r.body), qFilter) {
						continue
					}
				}
				dRows = append(dRows, r)
				anchors = append(anchors, pgstore.Anchor{Doc: r.doc, Revision: r.rev, EID: r.eid})
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return res, err
			}

			reasons, err := s.entryReasonsBatch(ctx, s.db, anchors)
			if err != nil {
				return res, err
			}
			for i, r := range dRows {
				reason := reasons[anchors[i]]
				if opt.VisibleDiaryOnly && reason != "" {
					continue
				}
				if qFilter != "" && reason != "" && !strings.Contains(strings.ToLower(r.doc), qFilter) {
					// Fail-closed: withheld entries must never match search via redacted body/title.
					continue
				}
				if addedD >= dLimit {
					res.HasMore = true
					break
				}
				title := r.title
				body := r.body
				if title == "" {
					title = firstLine(body, 48)
				}
				status := "visible"
				why := ""
				if reason != "" {
					status = "withheld"
					why = reason
					title = "[withheld: " + r.doc + "]"
					body = ""
				}
				addNode(GraphNode{
					ID:       "D:" + r.doc,
					RawID:    r.doc,
					Layer:    "D",
					SubKind:  r.unitType,
					Label:    title,
					Subtitle: fmt.Sprintf("rev %d %s", r.rev, r.origin),
					Status:   status,
					Reason:   why,
					Properties: map[string]any{
						"anchor":   pgstore.Anchor{Doc: r.doc, Revision: r.rev, EID: r.eid}.String(),
						"doc":      r.doc,
						"revision": r.rev,
						"eid":      r.eid,
					},
				})
				addedD++
			}
		}
	}

	// 2. Layer E: Session Execution Hypergraph artifacts (pm_hg_artifacts).
	// Scope candidate scan to top recent sessions (or focused session/source/doc)
	// and defer paired-call + duplicate lookups until AFTER LIMIT so 1.5M-row
	// artifact tables load in tens of milliseconds instead of timing out.
	eProjToArt := map[string][]string{}
	eAliases := map[string]string{}
	if opt.IncludeE {
		diversify := opt.Focus == "" && !opt.IncludeD
		type rawERow struct {
			sess, aid, kind, body, pid, source, thread, srcKind, ws, threadTitle, pairedCall, pairedCallPID, digest string
			step, duplicates, start, end                                                                            int
		}
		var rows pgx.Rows
		var err error
		if qFilter == "" && opt.Focus == "" {
			sessCap := min(max(emLimit/2, 48), 120)
			perSess := min(max((emLimit/max(sessCap/3, 1))+16, 24), 64)
			rows, err = s.db.Query(ctx, `
				WITH thread_sessions AS MATERIALIZED (
					SELECT DISTINCT ON (session_id) session_id, source_id, thread_id, source_kind, workspace, title, updated_at
					FROM sm_threads
					WHERE scope=$1 AND session_id <> ''
					ORDER BY session_id, updated_at DESC
				),
				top_thread_sessions AS MATERIALIZED (
					SELECT session_id, source_id, thread_id, source_kind, workspace, title, updated_at
					FROM thread_sessions
					ORDER BY updated_at DESC, session_id DESC
					LIMIT $3
				),
				fallback_sessions AS MATERIALIZED (
					SELECT DISTINCT a.session_id, ''::text AS source_id, ''::text AS thread_id,
						''::text AS source_kind, ''::text AS workspace, ''::text AS title,
						NULL::timestamptz AS updated_at
					FROM pm_hg_artifacts a
					WHERE a.scope=$1
						AND (SELECT COUNT(*) FROM top_thread_sessions) < $3
						AND NOT EXISTS (SELECT 1 FROM top_thread_sessions ts WHERE ts.session_id=a.session_id)
					ORDER BY a.session_id DESC
					LIMIT $3
				),
				candidate_sessions AS MATERIALIZED (
					SELECT * FROM top_thread_sessions
					UNION ALL
					SELECT * FROM fallback_sessions
				),
				candidate_e AS MATERIALIZED (
					SELECT cs.session_id, a.artifact_id, a.kind, a.step_idx, a.body,
						COALESCE(a.projection_id, '') AS projection_id,
						COALESCE(p.source_id, cs.source_id, '') AS source_id,
						cs.thread_id, cs.source_kind, cs.workspace, cs.title AS thread_title,
						cs.updated_at,
						COALESCE(p.byte_start, 0) AS byte_start,
						COALESCE(p.byte_end, 0) AS byte_end,
						COALESCE(encode(p.digest, 'hex'), '') AS digest,
						CASE
							WHEN a.kind = 'tool_call' AND lower(ltrim(a.body)) ~ '^(read|read_file|view_file|ls|list_dir|find|find_by_name|glob|grep|grep_search|rg|read_board|skill_search|skill_read)([[:space:]\{]|$)' THEN 0
							ELSE 1
						END AS signal_tier
					FROM candidate_sessions cs
					JOIN LATERAL (
						SELECT a.artifact_id, a.kind, a.step_idx, a.body, a.projection_id
						FROM `+artTbl+` a
						WHERE a.scope=$1 AND a.session_id=cs.session_id
						ORDER BY a.step_idx DESC, a.artifact_id ASC
						LIMIT $4
					) a ON true
					LEFT JOIN pm_projections p ON p.scope=$1 AND p.projection_id=a.projection_id
					WHERE COALESCE(p.is_meta, false) = false
				),
				windowed_e AS (
					SELECT c.*,
						ROW_NUMBER() OVER (PARTITION BY c.session_id ORDER BY c.signal_tier DESC, c.step_idx DESC, c.artifact_id ASC) AS sess_rn
					FROM candidate_e c
				),
				page_e AS MATERIALIZED (
					SELECT *
					FROM windowed_e
					ORDER BY
						CASE WHEN $5 THEN ((sess_rn - 1) / 4) ELSE 0 END ASC,
						updated_at DESC NULLS LAST,
						CASE WHEN $5 THEN signal_tier ELSE 0 END DESC,
						session_id DESC, step_idx DESC, artifact_id
					LIMIT $2
				)
				SELECT pe.session_id, pe.artifact_id, pe.kind, pe.step_idx, pe.body, pe.projection_id,
					pe.source_id, pe.thread_id, pe.source_kind, pe.workspace, pe.thread_title,
					COUNT(*) OVER (PARTITION BY pe.artifact_id) AS duplicates,
					pe.byte_start, pe.byte_end, pe.digest,
					COALESCE(ca.body, '') AS paired_call_body,
					COALESCE(ca.projection_id, '') AS paired_call_proj_id
				FROM page_e pe
				LEFT JOIN LATERAL (
					SELECT c.body, c.projection_id
					FROM pm_hg_fn_edges fn
					JOIN `+artTbl+` c ON c.scope=fn.scope AND c.session_id=fn.session_id AND c.artifact_id=fn.call_id
					WHERE fn.scope=$1 AND fn.session_id=pe.session_id AND fn.return_id=pe.artifact_id
					ORDER BY fn.call_id ASC
					LIMIT 1
				) ca ON pe.kind = 'tool_return'
				ORDER BY
					CASE WHEN $5 THEN ((pe.sess_rn - 1) / 4) ELSE 0 END ASC,
					pe.updated_at DESC NULLS LAST,
					CASE WHEN $5 THEN pe.signal_tier ELSE 0 END DESC,
					pe.session_id DESC, pe.step_idx DESC, pe.artifact_id`,
				s.scope, emLimit, sessCap, perSess, diversify)
		} else {
			rows, err = s.db.Query(ctx, `
				WITH focus_projs AS MATERIALIZED (
					SELECT DISTINCT em.projection_id
					FROM pm_entry_manifest em
					JOIN pm_documents d ON d.scope=em.scope AND d.doc_id=em.doc_id AND d.head_revision=em.revision
					WHERE em.scope=$1 AND $6 <> '' AND 'D:'||em.doc_id=$6
				),
				focus_sessions AS MATERIALIZED (
					SELECT session_id FROM (
						SELECT $4::text AS session_id WHERE $4 <> ''
						UNION
						SELECT t.session_id FROM sm_threads t WHERE t.scope=$1 AND $6 <> '' AND 'M0:'||t.source_id=$6 AND t.session_id <> ''
						UNION
						SELECT ts.session_id FROM sm_thread_sources ts WHERE ts.scope=$1 AND $6 <> '' AND 'M0:'||ts.source_id=$6 AND ts.session_id <> ''
						UNION
						SELECT a.session_id FROM pm_hg_artifacts a WHERE a.scope=$1 AND a.projection_id IN (SELECT projection_id FROM focus_projs)
						UNION
						(SELECT t.session_id FROM sm_threads t WHERE t.scope=$1 AND t.session_id <> '' ORDER BY t.updated_at DESC LIMIT 32)
					) fs WHERE session_id <> ''
				),
				ranked_e AS MATERIALIZED (
					SELECT a.session_id, a.artifact_id, a.kind, a.step_idx, a.body,
						COALESCE(a.projection_id, '') AS projection_id,
						COALESCE(p.source_id, '') AS source_id,
						COALESCE(t.thread_id, ts_hist.thread_id, '') AS thread_id,
						COALESCE(t.source_kind, '') AS source_kind,
						COALESCE(NULLIF(t.workspace, ''), ts_hist.workspace, '') AS workspace,
						COALESCE(t.title, '') AS thread_title,
						t.updated_at,
						COALESCE(p.byte_start, 0) AS byte_start,
						COALESCE(p.byte_end, 0) AS byte_end,
						COALESCE(encode(p.digest, 'hex'), '') AS digest,
						(a.projection_id IN (SELECT projection_id FROM focus_projs)) AS in_focus_doc
					FROM `+artTbl+` a
					LEFT JOIN pm_projections p ON p.scope=a.scope AND p.projection_id=a.projection_id
					LEFT JOIN sm_threads t ON t.scope=a.scope AND t.session_id=a.session_id
					LEFT JOIN LATERAL (
						SELECT ts.thread_id, ts.workspace
						FROM sm_thread_sources ts
						WHERE ts.scope=a.scope AND ts.session_id=a.session_id
						ORDER BY ts.created_at DESC
						LIMIT 1
					) ts_hist ON t.session_id IS NULL
					WHERE a.scope=$1
						AND ($3 <> '' OR a.session_id IN (SELECT session_id FROM focus_sessions) OR (SELECT COUNT(*) FROM focus_sessions) = 0)
						AND ($3='' OR strpos(lower(concat_ws(' ',a.artifact_id,a.body,a.session_id,a.kind,COALESCE(NULLIF(t.workspace, ''), ts_hist.workspace, ''),t.title,t.source_kind)),$3)>0)
						AND COALESCE(p.is_meta, false) = false
				),
				page_e AS MATERIALIZED (
					SELECT *
					FROM ranked_e
					ORDER BY (session_id=$4 AND artifact_id=$5) DESC,
						COALESCE('M0:'||source_id=$6, false) DESC,
						in_focus_doc DESC NULLS LAST,
						updated_at DESC NULLS LAST,
						session_id DESC, step_idx DESC, artifact_id
					LIMIT $2
				)
				SELECT pe.session_id, pe.artifact_id, pe.kind, pe.step_idx, pe.body, pe.projection_id,
					pe.source_id, pe.thread_id, pe.source_kind, pe.workspace, pe.thread_title,
					COUNT(*) OVER (PARTITION BY pe.artifact_id) AS duplicates,
					pe.byte_start, pe.byte_end, pe.digest,
					COALESCE(ca.body, '') AS paired_call_body,
					COALESCE(ca.projection_id, '') AS paired_call_proj_id
				FROM page_e pe
				LEFT JOIN LATERAL (
					SELECT c.body, c.projection_id
					FROM pm_hg_fn_edges fn
					JOIN `+artTbl+` c ON c.scope=fn.scope AND c.session_id=fn.session_id AND c.artifact_id=fn.call_id
					WHERE fn.scope=$1 AND fn.session_id=pe.session_id AND fn.return_id=pe.artifact_id
					ORDER BY fn.call_id ASC
					LIMIT 1
				) ca ON pe.kind = 'tool_return'
				ORDER BY (pe.session_id=$4 AND pe.artifact_id=$5) DESC,
					COALESCE('M0:'||pe.source_id=$6, false) DESC,
					pe.in_focus_doc DESC NULLS LAST,
					pe.updated_at DESC NULLS LAST,
					pe.session_id DESC, pe.step_idx DESC, pe.artifact_id`,
				s.scope, emLimit, qFilter, focusSession, focusArt, opt.Focus)
		}
		if err != nil {
			return res, err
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
	// Precompute thread stems and pinned sources once, and defer octet_length(s.body)
	// plus fallback artifact LATERAL until AFTER LIMIT so multi-MB TOAST blobs are
	// only touched for the returned page.
	if opt.IncludeM0 {
		hasChunkSchema, err := s.pg.HasSourceChunkSchema(ctx)
		if err != nil {
			return res, err
		}
		lenExpr := `COALESCE(octet_length(s.body), 0)`
		if hasChunkSchema {
			lenExpr = `CASE WHEN s.storage_mode = 'chunked' THEN COALESCE(s.body_bytes, 0) ELSE COALESCE(s.body_bytes, octet_length(s.body), 0) END`
		}
		rows, err := s.db.Query(ctx, `
			WITH thread_stems AS MATERIALIZED (
				SELECT DISTINCT
					CASE
						WHEN source_id ~ '^src-(pi|codex|claude|agy|atif)-.+-[0-9a-f]{8}$'
						THEN left(source_id, length(source_id) - 9)
						ELSE source_id
					END AS stem
				FROM sm_threads
				WHERE scope=$1 AND source_id <> ''
			),
			pinned_sources AS MATERIALIZED (
				SELECT DISTINCT p.source_id
				FROM pm_entry_manifest em
				JOIN pm_projections p ON p.scope=em.scope AND p.projection_id=em.projection_id
				WHERE em.scope=$1 AND NOT p.is_meta
			),
			focus_sources AS MATERIALIZED (
				SELECT p.source_id FROM pm_projections p
				JOIN pm_hg_artifacts a ON a.scope=p.scope AND a.projection_id=p.projection_id
				WHERE p.scope=$1 AND $5 <> '' AND a.session_id=$5 AND a.artifact_id=$6
				UNION
				SELECT p.source_id FROM pm_projections p
				JOIN pm_entry_manifest em ON em.scope=p.scope AND em.projection_id=p.projection_id
				JOIN pm_documents d ON d.scope=em.scope AND d.doc_id=em.doc_id AND d.head_revision=em.revision
				WHERE em.scope=$1 AND $4 <> '' AND 'D:'||em.doc_id=$4
			),
			sources_with_stem AS (
				SELECT s.source_id, s.withdrawn,
					CASE
						WHEN s.source_id ~ '^src-(pi|codex|claude|agy|atif)-.+-[0-9a-f]{8}$'
						THEN left(s.source_id, length(s.source_id) - 9)
						ELSE s.source_id
					END AS stem
				FROM pm_sources s
				WHERE s.scope=$1
			),
			thread_historical_sources AS MATERIALIZED (
				SELECT DISTINCT ts.source_id
				FROM sm_thread_sources ts
				JOIN sm_threads t ON t.scope=ts.scope AND t.thread_id=ts.thread_id
				WHERE ts.scope=$1 AND ts.source_id <> t.source_id
			),
			page AS MATERIALIZED (
				SELECT s.source_id, s.withdrawn,
					COALESCE(t.source_kind, '') AS source_kind,
					COALESCE(t.title, '') AS title,
					COALESCE(NULLIF(t.workspace, ''), ts_meta.workspace, '') AS workspace,
					COALESCE(t.thread_id, ts_meta.thread_id, '') AS thread_id,
					COALESCE(t.session_id, ts_meta.session_id, '') AS session_id,
					COALESCE(t.metadata->>'agent_name', '') AS agent_name,
					COALESCE(t.turn_count, 0) AS turn_count,
					t.updated_at,
					(t.source_id IS NOT NULL) AS has_thread,
					(fs.source_id IS NOT NULL) AS in_focus
				FROM sources_with_stem s
				LEFT JOIN sm_threads t ON t.scope=$1 AND t.source_id=s.source_id
				LEFT JOIN LATERAL (
					SELECT ts.thread_id, ts.session_id, ts.workspace
					FROM sm_thread_sources ts
					WHERE ts.scope=$1 AND ts.source_id=s.source_id
					ORDER BY ts.created_at DESC
					LIMIT 1
				) ts_meta ON t.source_id IS NULL
				LEFT JOIN pinned_sources ps ON ps.source_id=s.source_id
				LEFT JOIN focus_sources fs ON fs.source_id=s.source_id
				LEFT JOIN thread_stems ts ON ts.stem=s.stem
				LEFT JOIN thread_historical_sources ths ON ths.source_id=s.source_id
				WHERE (
						t.source_id IS NOT NULL
						OR ($4 <> '' AND 'M0:'||s.source_id = $4)
						OR ps.source_id IS NOT NULL
						OR (ts.stem IS NULL AND ths.source_id IS NULL)
					)
					AND ($3='' OR (NOT s.withdrawn AND strpos(lower(concat_ws(' ',t.title,s.source_id,COALESCE(NULLIF(t.workspace, ''), ts_meta.workspace, ''),t.source_kind,t.metadata->>'agent_name')),$3)>0))
				ORDER BY ($4 <> '' AND 'M0:'||s.source_id=$4) DESC,
					(fs.source_id IS NOT NULL) DESC,
					(t.source_id IS NOT NULL) DESC,
					t.updated_at DESC NULLS LAST, s.source_id DESC
				LIMIT $2
			)
			SELECT pg.source_id, `+lenExpr+`, pg.withdrawn,
				pg.source_kind, pg.title, pg.workspace, pg.thread_id,
				pg.agent_name, pg.turn_count,
				COALESCE(fb.projection_id, ''), COALESCE(fb.body, '')
			FROM page pg
			JOIN pm_sources s ON s.scope=$1 AND s.source_id=pg.source_id
			LEFT JOIN LATERAL (
				SELECT COALESCE(a.projection_id, '') AS projection_id, left(a.body, 280) AS body
				FROM `+artTbl+` a
				LEFT JOIN pm_projections p ON p.scope=a.scope AND p.projection_id=a.projection_id
				WHERE pg.session_id <> ''
					AND (btrim(pg.title) = '' OR length(btrim(pg.title)) = 36 OR pg.title LIKE 'src-%')
					AND a.scope=$1 AND a.session_id=pg.session_id
					AND COALESCE(p.is_meta, false) = false
					AND btrim(a.body) <> ''
				ORDER BY (a.kind = 'message') DESC, a.step_idx ASC, a.artifact_id ASC
				LIMIT 1
			) fb ON true
			ORDER BY ($4 <> '' AND 'M0:'||pg.source_id=$4) DESC,
				pg.in_focus DESC,
				pg.has_thread DESC,
				pg.updated_at DESC NULLS LAST, pg.source_id DESC`, s.scope, emLimit, qFilter, opt.Focus, focusSession, focusArt)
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
	if !skipOverlays {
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
	// Scope queries to loaded D doc_ids so bounded stages (e.g. Stage 1 limit=80)
	// never scan links between unloaded documents.
	if opt.IncludeD {
		var dDocs []string
		for _, n := range res.Nodes {
			if n.Layer == "D" {
				dDocs = append(dDocs, n.RawID)
			}
		}
		if len(dDocs) > 0 {
			inferredReason := map[string]string{}
			inferredPairReason := map[string]string{}
			if prows, perr := s.db.Query(ctx, `
				SELECT link_src, link_kind, link_dst, COALESCE(body, '')
				FROM sm_proposals
				WHERE scope=$1 AND kind='link' AND status='approved'
				  AND link_src = ANY($2) AND link_dst = ANY($2)`, s.scope, dDocs); perr == nil {
				for prows.Next() {
					var lsrc, lkind, ldst, lbody string
					if prows.Scan(&lsrc, &lkind, &ldst, &lbody) == nil {
						inferredReason[lsrc+"|"+lkind+"|"+ldst] = lbody
						if _, exists := inferredPairReason[lsrc+"|"+ldst]; !exists {
							inferredPairReason[lsrc+"|"+ldst] = lbody
						}
					}
				}
				prows.Close()
			}
			lrows, lerr := s.db.Query(ctx, `
				SELECT l.doc_id, l.kind, l.dst_doc, l.dst_revision, l.dst_eid
				FROM pm_links l
				JOIN pm_documents d ON d.scope=l.scope AND d.doc_id=l.doc_id AND d.head_revision=l.revision
				WHERE l.scope=$1 AND l.doc_id = ANY($2) AND l.dst_doc = ANY($2)
				ORDER BY l.doc_id ASC, l.src_eid ASC, l.kind ASC, l.dst_doc ASC, l.dst_revision ASC, l.dst_eid ASC`,
				s.scope, dDocs)
			if lerr != nil {
				return res, lerr
			}
			var src, kind string
			var dst pgstore.Anchor
			if _, err := pgx.ForEachRow(lrows, []any{&src, &kind, &dst.Doc, &dst.Revision, &dst.EID}, func() error {
				before := len(res.Edges)
				addEdge("D:"+src, "D:"+dst.Doc, kind, false, edgeTypeClosure[kind], edgeTypeColor[kind])
				if len(res.Edges) > before {
					res.Edges[before].TargetAnchor = dst.String()
					if reason, ok := inferredReason[src+"|"+kind+"|"+dst.Doc]; ok {
						res.Edges[before].Origin = "inferred"
						res.Edges[before].Reason = reason
					} else if kind == pgstore.Related {
						if reason, ok := inferredPairReason[src+"|"+dst.Doc]; ok {
							res.Edges[before].Origin = "inferred"
							res.Edges[before].Reason = reason
						} else {
							res.Edges[before].Origin = "authored"
						}
					} else {
						res.Edges[before].Origin = "authored"
					}
				}
				return nil
			}); err != nil {
				return res, err
			}
		}
	}

	// 6. Intra-E Execution Hyperedges (Vis(m) -> Out(m)) — mechanical execution facts.
	// Resolve via pgstore.HyperedgeVis per session so both compact (pm_hg_vis_specs/deltas)
	// and legacy (pm_hg_vis) storage are covered without scanning hundreds of millions of rows.
	if opt.IncludeE {
		var eRawIDs []string
		eSessSet := map[string]struct{}{}
		eRawBySess := map[string]map[string]struct{}{}
		var eSessions []string
		for _, n := range res.Nodes {
			if n.Layer == "E" {
				eRawIDs = append(eRawIDs, n.RawID)
				if sess, _ := n.Properties["session_id"].(string); sess != "" {
					if _, seen := eSessSet[sess]; !seen {
						eSessSet[sess] = struct{}{}
						eSessions = append(eSessions, sess)
					}
					if eRawBySess[sess] == nil {
						eRawBySess[sess] = map[string]struct{}{}
					}
					eRawBySess[sess][n.RawID] = struct{}{}
				}
			}
		}
		if len(eRawIDs) > 0 && len(eSessions) > 0 {
			type outLink struct {
				edgeID string
				outID  string
			}
			outBySess := map[string][]outLink{}
			edgesBySess := map[string][]string{}
			seenEdge := map[string]map[string]bool{}
			orows, err := s.db.Query(ctx, `
				SELECT session_id, edge_id, artifact_id
				FROM pm_hg_out
				WHERE scope=$1 AND session_id=ANY($3) AND artifact_id=ANY($2)
				ORDER BY session_id, edge_id, artifact_id`, s.scope, eRawIDs, eSessions)
			if err == nil {
				for orows.Next() {
					var sess, eid, outID string
					if orows.Scan(&sess, &eid, &outID) == nil {
						outBySess[sess] = append(outBySess[sess], outLink{edgeID: eid, outID: outID})
						if seenEdge[sess] == nil {
							seenEdge[sess] = map[string]bool{}
						}
						if !seenEdge[sess][eid] {
							seenEdge[sess][eid] = true
							edgesBySess[sess] = append(edgesBySess[sess], eid)
						}
					}
				}
				orows.Close()
			}
			for _, sess := range eSessions {
				eids := edgesBySess[sess]
				if len(eids) == 0 {
					continue
				}
				visMap, verr := s.pg.HyperedgeVis(ctx, s.scope, sess, eids)
				if verr != nil {
					continue
				}
				allowed := eRawBySess[sess]
				for _, ol := range outBySess[sess] {
					for _, visID := range visMap[ol.edgeID] {
						if _, ok := allowed[visID]; !ok {
							continue
						}
						before := len(res.Edges)
						addEdge(ExecutionNodeID(sess, visID), ExecutionNodeID(sess, ol.outID), "vis_to_out", false, false, "#0c6c86")
						if len(res.Edges) > before {
							res.Edges[before].Origin = "execution"
						}
					}
				}
			}
			drows, err := s.db.Query(ctx, `
				SELECT parent_session_id, parent_call_id, parent_return_id, child_session_id, child_terminal_id
				FROM pm_hg_delegations
				WHERE scope=$1 AND (
					(parent_session_id=ANY($3) AND (parent_call_id=ANY($2) OR parent_return_id=ANY($2)))
					OR (child_session_id=ANY($3) AND child_terminal_id=ANY($2))
				)`, s.scope, eRawIDs, eSessions)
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
	if limit > 2000 {
		limit = 2000
	}
	qFilter := strings.ToLower(strings.TrimSpace(query))
	res := ThreeLayerGraph{
		Scope:  s.scope,
		Layers: []string{"M0"},
		Counts: map[string]int{"D": 0, "E": 0, "M0": 0, "OVERLAY": 0},
	}

	hasChunkSchema, err := s.pg.HasSourceChunkSchema(ctx)
	if err != nil {
		return res, err
	}
	artTblSess, err := s.artifactReadTable(ctx)
	if err != nil {
		return res, err
	}
	lenExpr := `COALESCE(octet_length(s.body), 0)`
	if hasChunkSchema {
		lenExpr = `CASE WHEN s.storage_mode = 'chunked' THEN COALESCE(s.body_bytes, 0) ELSE COALESCE(s.body_bytes, octet_length(s.body), 0) END`
	}
	rows, err := s.db.Query(ctx, `
		WITH page AS MATERIALIZED (
			SELECT t.thread_id, t.source_kind, t.source_id, t.session_id, t.title, t.workspace,
				t.turn_count, t.artifact_count, t.updated_at,
				COALESCE(t.metadata->>'agent_name', '') AS agent_name
			FROM sm_threads t
			JOIN pm_sources s ON s.scope=t.scope AND s.source_id=t.source_id
			WHERE t.scope=$1 AND NOT s.withdrawn
				AND ($2='' OR strpos(lower(concat_ws(' ', t.title, t.workspace, t.source_kind, t.thread_id, t.metadata->>'agent_name')), $2) > 0)
			ORDER BY t.updated_at DESC, t.thread_id DESC
			LIMIT $3
		)
		SELECT pg.thread_id, pg.source_kind, pg.source_id, pg.session_id, pg.title, pg.workspace,
			pg.turn_count, pg.artifact_count, `+lenExpr+`,
			pg.agent_name,
			COALESCE(fb.projection_id, ''), COALESCE(fb.body, '')
		FROM page pg
		JOIN pm_sources s ON s.scope=$1 AND s.source_id=pg.source_id
		LEFT JOIN LATERAL (
			SELECT COALESCE(a.projection_id, '') AS projection_id, left(a.body, 280) AS body
			FROM `+artTblSess+` a
			LEFT JOIN pm_projections p ON p.scope=a.scope AND p.projection_id=a.projection_id
			WHERE pg.session_id <> ''
				AND (btrim(COALESCE(pg.title, '')) = '' OR length(btrim(pg.title)) = 36 OR pg.title LIKE 'src-%')
				AND a.scope=$1 AND a.session_id=pg.session_id
				AND COALESCE(p.is_meta, false) = false
				AND btrim(a.body) <> ''
			ORDER BY (a.kind = 'message') DESC, a.step_idx ASC, a.artifact_id ASC
			LIMIT 1
		) fb ON true
		ORDER BY pg.updated_at DESC, pg.thread_id DESC`, s.scope, qFilter, limit)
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
