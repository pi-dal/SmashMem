package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
)

// Extension Point 1: Pluggable Graph Overlays.
type OverlayDef struct {
	OverlayID   string    `json:"overlay_id"`
	Name        string    `json:"name"`
	Kind        string    `json:"kind"`
	Description string    `json:"description"`
	Enabled     bool      `json:"enabled"`
	Color       string    `json:"color"`
	NodeCount   int       `json:"node_count"`
	CreatedAt   time.Time `json:"created_at,omitempty"`
}

type OverlayNode struct {
	OverlayID   string         `json:"overlay_id"`
	NodeID      string         `json:"node_id"`
	Label       string         `json:"label"`
	NodeType    string         `json:"node_type"`
	AnchorLayer string         `json:"anchor_layer"`
	AnchorID    string         `json:"anchor_id"`
	Properties  map[string]any `json:"properties,omitempty"`
}

type OverlayEdge struct {
	ID         int64          `json:"id,omitempty"`
	OverlayID  string         `json:"overlay_id"`
	SrcNodeID  string         `json:"src_node_id"`
	DstNodeID  string         `json:"dst_node_id"`
	Relation   string         `json:"relation"`
	Properties map[string]any `json:"properties,omitempty"`
}

// Extension Point 2: Extensible Edge Vocabulary.
type EdgeTypeDef struct {
	Name              string `json:"name"`
	Description       string `json:"description"`
	Color             string `json:"color"`
	PropagatesClosure bool   `json:"propagates_closure"`
	Directed          bool   `json:"directed"`
}

type ExtLink struct {
	ID       int64          `json:"id,omitempty"`
	SrcLayer string         `json:"src_layer"`
	SrcID    string         `json:"src_id"`
	DstLayer string         `json:"dst_layer"`
	DstID    string         `json:"dst_id"`
	EdgeType string         `json:"edge_type"`
	Weight   float64        `json:"weight"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

// Extension Point 3: Registered Source Adapters metadata.
type AdapterInfo struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	DefaultPath string `json:"default_path"`
	Format      string `json:"format"`
}

// Extension Point 4: Pluggable Graph Analyzers.
type AnalysisRequest struct {
	NodeID string `json:"node_id,omitempty"`
	Layer  string `json:"layer,omitempty"`
	Depth  int    `json:"depth,omitempty"`
}

type AnalysisResult struct {
	Analyzer       string         `json:"analyzer"`
	Summary        string         `json:"summary"`
	HighlightNodes []string       `json:"highlight_nodes"`
	HighlightEdges []string       `json:"highlight_edges,omitempty"`
	Details        map[string]any `json:"details,omitempty"`
}

type GraphAnalyzer interface {
	Name() string
	Description() string
	Run(ctx context.Context, s *Store, req AnalysisRequest) (AnalysisResult, error)
}

type AnalyzerInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

func (s *Store) RegisterAnalyzer(a GraphAnalyzer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.analyzers[a.Name()] = a
}

func (s *Store) ListAnalyzers() []AnalyzerInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]AnalyzerInfo, 0, len(s.analyzers))
	for _, a := range s.analyzers {
		out = append(out, AnalyzerInfo{Name: a.Name(), Description: a.Description()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (s *Store) RunAnalyzer(ctx context.Context, name string, req AnalysisRequest) (AnalysisResult, error) {
	s.mu.RLock()
	a, ok := s.analyzers[name]
	s.mu.RUnlock()
	if !ok {
		return AnalysisResult{}, fmt.Errorf("unknown analyzer %q", name)
	}
	return a.Run(ctx, s, req)
}

func (s *Store) RegisterAdapterInfo(info AdapterInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.adapters[info.Name] = info
}

func (s *Store) ListAdapterInfo() []AdapterInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]AdapterInfo, 0, len(s.adapters))
	for _, a := range s.adapters {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Overlay CRUD
func (s *Store) ListOverlays(ctx context.Context) ([]OverlayDef, error) {
	rows, err := s.db.Query(ctx, `
		SELECT o.overlay_id, o.name, o.kind, o.description, o.enabled, o.color, o.created_at,
			(SELECT COUNT(*) FROM sm_overlay_nodes n WHERE n.scope=o.scope AND n.overlay_id=o.overlay_id)
		FROM sm_overlays o WHERE o.scope=$1 ORDER BY o.overlay_id ASC`, s.scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OverlayDef
	for rows.Next() {
		var ov OverlayDef
		if err := rows.Scan(&ov.OverlayID, &ov.Name, &ov.Kind, &ov.Description, &ov.Enabled, &ov.Color, &ov.CreatedAt, &ov.NodeCount); err != nil {
			return nil, err
		}
		out = append(out, ov)
	}
	return out, rows.Err()
}

func (s *Store) UpsertOverlay(ctx context.Context, ov OverlayDef) (OverlayDef, error) {
	if strings.TrimSpace(ov.OverlayID) == "" {
		return ov, errors.New("overlay_id is required")
	}
	if ov.Name == "" {
		ov.Name = ov.OverlayID
	}
	if ov.Kind == "" {
		ov.Kind = "custom"
	}
	if ov.Color == "" {
		ov.Color = "#0c6c86"
	}
	_, err := s.db.Exec(ctx, `INSERT INTO sm_overlays (scope, overlay_id, name, kind, description, enabled, color)
		VALUES ($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (scope, overlay_id) DO UPDATE SET
			name=EXCLUDED.name, kind=EXCLUDED.kind, description=EXCLUDED.description,
			enabled=EXCLUDED.enabled, color=EXCLUDED.color`,
		s.scope, ov.OverlayID, ov.Name, ov.Kind, ov.Description, ov.Enabled, ov.Color)
	return ov, err
}

func (s *Store) UpsertOverlayNode(ctx context.Context, n OverlayNode) error {
	if n.OverlayID == "" || n.NodeID == "" {
		return errors.New("overlay_id and node_id are required")
	}
	if n.Label == "" {
		n.Label = n.NodeID
	}
	if n.NodeType == "" {
		n.NodeType = "entity"
	}
	if n.AnchorLayer == "" {
		n.AnchorLayer = "D"
	}
	props, _ := json.Marshal(n.Properties)
	if len(props) == 0 {
		props = []byte("{}")
	}
	_, err := s.db.Exec(ctx, `INSERT INTO sm_overlay_nodes (scope, overlay_id, node_id, label, node_type, anchor_layer, anchor_id, properties)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		ON CONFLICT (scope, overlay_id, node_id) DO UPDATE SET
			label=EXCLUDED.label, node_type=EXCLUDED.node_type, anchor_layer=EXCLUDED.anchor_layer,
			anchor_id=EXCLUDED.anchor_id, properties=EXCLUDED.properties`,
		s.scope, n.OverlayID, n.NodeID, n.Label, n.NodeType, n.AnchorLayer, n.AnchorID, props)
	return err
}

func (s *Store) AddOverlayEdge(ctx context.Context, e OverlayEdge) error {
	if e.OverlayID == "" || e.SrcNodeID == "" || e.DstNodeID == "" {
		return errors.New("overlay_id, src_node_id, and dst_node_id are required")
	}
	if e.Relation == "" {
		e.Relation = "relates_to"
	}
	props, _ := json.Marshal(e.Properties)
	if len(props) == 0 {
		props = []byte("{}")
	}
	_, err := s.db.Exec(ctx, `INSERT INTO sm_overlay_edges (scope, overlay_id, src_node_id, dst_node_id, relation, properties)
		VALUES ($1,$2,$3,$4,$5,$6)`,
		s.scope, e.OverlayID, e.SrcNodeID, e.DstNodeID, e.Relation, props)
	return err
}

// Custom Edge Vocabulary CRUD
func (s *Store) ListEdgeTypes(ctx context.Context) ([]EdgeTypeDef, error) {
	rows, err := s.db.Query(ctx, `SELECT name, description, color, propagates_closure, directed
		FROM sm_ext_edge_types WHERE scope=$1 ORDER BY propagates_closure DESC, name ASC`, s.scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EdgeTypeDef
	for rows.Next() {
		var e EdgeTypeDef
		if err := rows.Scan(&e.Name, &e.Description, &e.Color, &e.PropagatesClosure, &e.Directed); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) UpsertEdgeType(ctx context.Context, e EdgeTypeDef) (EdgeTypeDef, error) {
	e.Name = strings.TrimSpace(strings.ToLower(e.Name))
	if e.Name == "" {
		return e, errors.New("edge type name is required")
	}
	// Reject propagates_closure=true on custom edge types outside SMASH's 4 core closure-propagating kinds
	// until extension links participate in the same transactional Visible_T and budget reproof as pm_links.
	if e.PropagatesClosure {
		switch e.Name {
		case pgstore.Requires, pgstore.Corrects, pgstore.Supplements, pgstore.Supersedes:
		default:
			return e, fmt.Errorf("propagates_closure=true is only supported on SMASH core link kinds (requires, corrects, supplements, supersedes), not custom edge %q", e.Name)
		}
	}
	if e.Color == "" {
		e.Color = "#3e63dd"
	}
	_, err := s.db.Exec(ctx, `INSERT INTO sm_ext_edge_types (scope, name, description, color, propagates_closure, directed)
		VALUES ($1,$2,$3,$4,$5,$6)
		ON CONFLICT (scope, name) DO UPDATE SET
			description=EXCLUDED.description, color=EXCLUDED.color,
			propagates_closure=EXCLUDED.propagates_closure, directed=EXCLUDED.directed`,
		s.scope, e.Name, e.Description, e.Color, e.PropagatesClosure, e.Directed)
	return e, err
}

func (s *Store) AddExtLink(ctx context.Context, l ExtLink) (ExtLink, error) {
	if l.SrcLayer == "" || l.SrcID == "" || l.DstLayer == "" || l.DstID == "" || l.EdgeType == "" {
		return l, errors.New("src_layer, src_id, dst_layer, dst_id, and edge_type are required")
	}
	if l.Weight <= 0 {
		l.Weight = 1.0
	}
	meta, _ := json.Marshal(l.Metadata)
	if len(meta) == 0 {
		meta = []byte("{}")
	}
	err := s.db.QueryRow(ctx, `INSERT INTO sm_ext_links (scope, src_layer, src_id, dst_layer, dst_id, edge_type, weight, metadata)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8) RETURNING id`,
		s.scope, strings.ToUpper(l.SrcLayer), l.SrcID, strings.ToUpper(l.DstLayer), l.DstID, l.EdgeType, l.Weight, meta).Scan(&l.ID)
	return l, err
}

// Built-in Graph Analyzers: backtrace, blast_radius, drift_audit
func (s *Store) registerBuiltinAnalyzers() {
	s.RegisterAnalyzer(backtraceAnalyzer{})
	s.RegisterAnalyzer(blastRadiusAnalyzer{})
	s.RegisterAnalyzer(driftAuditAnalyzer{})
}

type backtraceAnalyzer struct{}

func (backtraceAnalyzer) Name() string { return "backtrace" }
func (backtraceAnalyzer) Description() string {
	return "End-to-end D -> E -> M0 provenance backtrace using SMASH BacktraceFromEntry and closure reproof"
}
func (backtraceAnalyzer) Run(ctx context.Context, s *Store, req AnalysisRequest) (AnalysisResult, error) {
	if req.NodeID == "" {
		return AnalysisResult{}, errors.New("node_id is required for backtrace")
	}
	doc := strings.TrimPrefix(req.NodeID, "D:")
	anchor, err := s.ParseOrResolveAnchor(ctx, doc)
	if err != nil {
		return AnalysisResult{}, err
	}
	highlight := map[string]bool{"D:" + anchor.Doc: true}
	delivery, err := s.ReadDelivery(ctx, []string{anchor.String()})
	if err != nil {
		return AnalysisResult{}, err
	}
	if len(delivery.Withheld) > 0 {
		return AnalysisResult{}, ErrMemoryWithdrawn
	}
	closureAnchors := make([]pgstore.Anchor, 0, len(delivery.Closure.Nodes))
	for _, n := range delivery.Closure.Nodes {
		highlight["D:"+n.Anchor.Doc] = true
		closureAnchors = append(closureAnchors, n.Anchor)
	}
	if len(closureAnchors) == 0 {
		closureAnchors = []pgstore.Anchor{anchor}
	}

	var hgRes []pgstore.BacktraceResult
	projSet := map[string]bool{}
	selected := map[string]map[string]bool{}
	// A single entry may cite several outputs of the same long conversation.
	// BacktraceFromEntry counts all candidates across those outputs before
	// ranking. Bound that work separately from the 64 KiB delivery budget.
	traceLimits := pgstore.DefaultGateLimits()
	traceLimits.MaxCandidates = 4096
	for _, ca := range closureAnchors {
		traces, err := s.pg.BacktraceFromEntry(ctx, s.scope, ca, 64*1024, traceLimits)
		if err != nil {
			return AnalysisResult{}, err
		}
		hgRes = append(hgRes, traces...)
		for _, r := range traces {
			for _, a := range r.Selected {
				if a.ProjectionID == "" {
					continue
				}
				projSet[a.ProjectionID] = true
				if selected[a.ProjectionID] == nil {
					selected[a.ProjectionID] = map[string]bool{}
				}
				selected[a.ProjectionID][a.ID] = true
			}
		}
	}
	// The kernel returns projection and artifact IDs. Resolve both together
	// so a repeated artifact ID cannot highlight a different session.
	artCount := 0
	if len(projSet) > 0 {
		rows, err := s.db.Query(ctx, `SELECT a.session_id,a.artifact_id,a.projection_id,p.source_id
			FROM pm_hg_artifacts a JOIN pm_projections p USING(scope,projection_id)
			WHERE a.scope=$1 AND a.projection_id=ANY($2)`, s.scope, sortedKeys(projSet))
		if err != nil {
			return AnalysisResult{}, err
		}
		for rows.Next() {
			var session, id, proj, source string
			if err := rows.Scan(&session, &id, &proj, &source); err != nil {
				rows.Close()
				return AnalysisResult{}, err
			}
			if selected[proj][id] {
				highlight[ExecutionNodeID(session, id)] = true
				highlight["M0:"+source] = true
				artCount++
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return AnalysisResult{}, err
		}
	}
	// Also include direct M0 projections (and directly anchored E artifacts) from pm_entry_manifest across every closure node.
	for _, ca := range closureAnchors {
		prows, err := s.db.Query(ctx, `SELECT p.source_id, p.projection_id FROM pm_entry_manifest em
			JOIN pm_projections p ON p.scope=em.scope AND p.projection_id=em.projection_id
			WHERE em.scope=$1 AND em.doc_id=$2 AND em.revision=$3 AND em.eid=$4`,
			s.scope, ca.Doc, ca.Revision, ca.EID)
		if err == nil {
			for prows.Next() {
				var srcID, projID string
				if prows.Scan(&srcID, &projID) == nil {
					highlight["M0:"+srcID] = true
					projSet[projID] = true
				}
			}
			prows.Close()
		}
	}
	nodes := sortedKeys(highlight)
	return AnalysisResult{
		Analyzer:       "backtrace",
		Summary:        fmt.Sprintf("Backtraced %s across %d closure nodes, %d E-layer artifacts, %d M0 projections", anchor.String(), len(delivery.Closure.Nodes), artCount, len(projSet)),
		HighlightNodes: nodes,
		Details: map[string]any{
			"anchor":            anchor,
			"closure_nodes":     len(delivery.Closure.Nodes),
			"withheld_seeds":    delivery.Withheld,
			"hypergraph_traces": hgRes,
			"projection_count":  len(projSet),
		},
	}, nil
}

type blastRadiusAnalyzer struct{}

func (blastRadiusAnalyzer) Name() string { return "blast_radius" }
func (blastRadiusAnalyzer) Description() string {
	return "Computes downstream D-layer memories and E-layer artifacts impacted if an M0 source or D memory drifts"
}
func (blastRadiusAnalyzer) Run(ctx context.Context, s *Store, req AnalysisRequest) (AnalysisResult, error) {
	if req.NodeID == "" {
		return AnalysisResult{}, errors.New("node_id is required for blast_radius")
	}
	highlight := map[string]bool{req.NodeID: true}
	cleanID := req.NodeID
	if idx := strings.IndexByte(cleanID, ':'); idx > 0 {
		cleanID = cleanID[idx+1:]
	}
	// Execution IDs are session scoped. Resolve the precise projection.
	execution := strings.HasPrefix(req.NodeID, "E:")
	if execution {
		session, artifact := executionKey(req.NodeID)
		if err := s.db.QueryRow(ctx, `SELECT projection_id FROM pm_hg_artifacts
			WHERE scope=$1 AND session_id=$2 AND artifact_id=$3`, s.scope, session, artifact).Scan(&cleanID); err != nil {
			return AnalysisResult{}, err
		}
	}
	// Find D entries citing this source_id or projection_id.
	rows, err := s.db.Query(ctx, `
		SELECT DISTINCT em.doc_id
		FROM pm_entry_manifest em
		JOIN pm_projections p ON p.scope=em.scope AND p.projection_id=em.projection_id
		JOIN pm_documents d ON d.scope=em.scope AND d.doc_id=em.doc_id AND d.head_revision=em.revision
		WHERE em.scope=$1 AND ((NOT $3 AND p.source_id=$2) OR p.projection_id=$2)`, s.scope, cleanID, execution)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var doc string
			if rows.Scan(&doc) == nil {
				highlight["D:"+doc] = true
			}
		}
	}
	// Find D entries that require/correct/supplement this doc.
	lrows, err := s.db.Query(ctx, `
		SELECT DISTINCT l.doc_id
		FROM pm_links l
		JOIN pm_documents d ON d.scope=l.scope AND d.doc_id=l.doc_id AND d.head_revision=l.revision
		WHERE l.scope=$1 AND l.dst_doc=$2 AND NOT $3`, s.scope, cleanID, execution)
	if err != nil {
		return AnalysisResult{}, err
	}
	defer lrows.Close()
	for lrows.Next() {
		var doc string
		if err := lrows.Scan(&doc); err != nil {
			return AnalysisResult{}, err
		}
		highlight["D:"+doc] = true
	}
	if err := lrows.Err(); err != nil {
		return AnalysisResult{}, err
	}
	nodes := sortedKeys(highlight)
	return AnalysisResult{
		Analyzer:       "blast_radius",
		Summary:        fmt.Sprintf("Blast radius of %s covers %d impacted nodes across layers", req.NodeID, len(nodes)),
		HighlightNodes: nodes,
		Details: map[string]any{
			"seed":           req.NodeID,
			"impacted_count": len(nodes),
		},
	}, nil
}

type driftAuditAnalyzer struct{}

func (driftAuditAnalyzer) Name() string { return "drift_audit" }
func (driftAuditAnalyzer) Description() string {
	return "Audits all active head memories and M0 projections for source drift, withdrawal, or W↑ gating"
}
func (driftAuditAnalyzer) Run(ctx context.Context, s *Store, _ AnalysisRequest) (AnalysisResult, error) {
	rows, err := s.db.Query(ctx, `
		SELECT d.doc_id, d.head_revision, e.eid, pm_entry_reason($1, e.doc_id, e.revision, e.eid)
		FROM pm_documents d
		JOIN pm_entries e ON e.scope=d.scope AND e.doc_id=d.doc_id AND e.revision=d.head_revision
		WHERE d.scope=$1 AND e.status='active'`, s.scope)
	if err != nil {
		return AnalysisResult{}, err
	}
	defer rows.Close()
	var highlight []string
	findings := []map[string]any{}
	total := 0
	for rows.Next() {
		var doc, eid string
		var rev int
		var reason *string
		if err := rows.Scan(&doc, &rev, &eid, &reason); err != nil {
			return AnalysisResult{}, err
		}
		total++
		if reason != nil {
			highlight = append(highlight, "D:"+doc)
			findings = append(findings, map[string]any{
				"doc":      doc,
				"revision": rev,
				"eid":      eid,
				"reason":   *reason,
			})
		}
	}
	sort.Strings(highlight)
	return AnalysisResult{
		Analyzer:       "drift_audit",
		Summary:        fmt.Sprintf("Audited %d active memories: %d withheld/drifted", total, len(findings)),
		HighlightNodes: highlight,
		Details: map[string]any{
			"audited":  total,
			"withheld": findings,
		},
	}, nil
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
