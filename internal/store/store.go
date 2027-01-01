package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buildsense-ai/pledge-mem/core/guard"
	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed sm_schema.sql
var smSchemaSQL string

// Store is the unified SmashMem storage layer built directly on SMASH/pgstore (pm_*)
// plus companion SmashMem tables (sm_*) and the four three-layer graph extension registries.
type Store struct {
	db    *pgxpool.Pool
	pg    *pgstore.Store
	scope string

	mu                 sync.RWMutex
	analyzers          map[string]GraphAnalyzer
	adapters           map[string]AdapterInfo
	projCache          *projVerifyCache
	sessVisCache       *sessionVisCache
	lastSessProf       SessionStageProfile
	reuseSchemaPresent atomic.Bool
	chunkSchemaPresent atomic.Bool
}

// New wraps an open pgxpool.Pool with SMASH/pgstore and SmashMem companion capabilities.
func New(db *pgxpool.Pool, scope string) *Store {
	if scope == "" {
		scope = "default"
	}
	s := &Store{
		db:           db,
		pg:           pgstore.New(db),
		scope:        scope,
		analyzers:    map[string]GraphAnalyzer{},
		adapters:     map[string]AdapterInfo{},
		projCache:    newProjVerifyCache(),
		sessVisCache: newSessionVisCache(),
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("SMASHMEM_LEGACY_VIS")), "1") ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("SMASHMEM_LEGACY_VIS")), "true") {
		s.pg.SetCompactVisDisabled(true)
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("SMASHMEM_LEGACY_SOURCES")), "1") ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("SMASHMEM_LEGACY_SOURCES")), "true") {
		s.pg.SetChunkedSourcesDisabled(true)
	}
	s.registerBuiltinAnalyzers()
	return s
}

// PG returns the underlying SMASH pgstore.Store for direct invariant operations.
func (s *Store) PG() *pgstore.Store { return s.pg }

// DB returns the underlying PostgreSQL connection pool.
func (s *Store) DB() *pgxpool.Pool { return s.db }

// Scope returns the active memory scope.
func (s *Store) Scope() string { return s.scope }

// Migrate runs SMASH/pgstore's immutable pm_* schema (idempotently, upgrading pre-#46 schemas in place)
// and SmashMem's sm_* companion schema.
func (s *Store) Migrate(ctx context.Context) error {
	var pmExists bool
	if err := s.db.QueryRow(ctx, `SELECT to_regclass('pm_sources') IS NOT NULL`).Scan(&pmExists); err != nil {
		return fmt.Errorf("check pm_sources: %w", err)
	}
	if !pmExists {
		if err := s.pg.Migrate(ctx); err != nil {
			return fmt.Errorf("migrate pm_* schema: %w", err)
		}
	} else {
		if err := s.upgradePMSchema46(ctx); err != nil {
			return fmt.Errorf("upgrade pm_* schema to #47: %w", err)
		}
		if err := s.pg.UpgradeVisCompactSchema(ctx); err != nil {
			return fmt.Errorf("upgrade pm_* schema for compact vis: %w", err)
		}
		if err := s.pg.UpgradeSourceChunkSchema(ctx); err != nil {
			return fmt.Errorf("upgrade pm_* schema for chunked sources: %w", err)
		}
		if err := s.pg.UpgradeContentReuseSchema(ctx); err != nil {
			return fmt.Errorf("upgrade pm_* schema for content reuse: %w", err)
		}
	}
	if _, err := s.db.Exec(ctx, smSchemaSQL); err != nil {
		return fmt.Errorf("migrate sm_* schema: %w", err)
	}
	if err := s.seedBuiltinExtensions(ctx); err != nil {
		return err
	}
	_, _ = s.BackfillTranscriptAgentHits(ctx, 30)
	return nil
}

const pmUpgrade46SQL = `
ALTER TABLE pm_projections ADD COLUMN IF NOT EXISTS is_meta boolean NOT NULL DEFAULT false;
ALTER TABLE pm_projections ADD COLUMN IF NOT EXISTS branch_state text NOT NULL DEFAULT 'active' CHECK (branch_state IN ('active', 'inactive'));
ALTER TABLE pm_hg_hyperedges ADD COLUMN IF NOT EXISTS branch_state text NOT NULL DEFAULT 'active' CHECK (branch_state IN ('active', 'inactive'));

CREATE TABLE IF NOT EXISTS pm_hg_delegations (
    scope             text NOT NULL,
    parent_session_id text NOT NULL,
    parent_call_id    text NOT NULL,
    parent_return_id  text NOT NULL,
    child_session_id  text NOT NULL,
    child_terminal_id text NOT NULL,
    PRIMARY KEY (scope, parent_session_id, parent_call_id, child_session_id),
    FOREIGN KEY (scope, parent_session_id, parent_call_id) REFERENCES pm_hg_artifacts (scope, session_id, artifact_id),
    FOREIGN KEY (scope, parent_session_id, parent_return_id) REFERENCES pm_hg_artifacts (scope, session_id, artifact_id),
    FOREIGN KEY (scope, child_session_id, child_terminal_id) REFERENCES pm_hg_artifacts (scope, session_id, artifact_id)
);
CREATE INDEX IF NOT EXISTS pm_hg_delegations_return ON pm_hg_delegations (scope, parent_session_id, parent_return_id);

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_trigger
        WHERE tgname = 'pm_hg_delegations_immutable'
          AND tgrelid = 'pm_hg_delegations'::regclass
    ) THEN
        CREATE TRIGGER pm_hg_delegations_immutable
            BEFORE UPDATE OR DELETE ON pm_hg_delegations
            FOR EACH ROW EXECUTE FUNCTION pm_reject_mutation();
    END IF;
END $$;
`

func (s *Store) upgradePMSchema46(ctx context.Context) error {
	_, err := s.db.Exec(ctx, pmUpgrade46SQL)
	return err
}

func (s *Store) seedBuiltinExtensions(ctx context.Context) error {
	overlays := []OverlayDef{
		{OverlayID: "entities", Name: "Entities", Kind: "entities", Description: "Extracted named entities anchored to D/E nodes", Enabled: true, Color: "#0c6c86"},
		{OverlayID: "communities", Name: "Communities", Kind: "communities", Description: "Topic clusters across sessions and memories", Enabled: true, Color: "#3451b2"},
		{OverlayID: "labels", Name: "Labels", Kind: "labels", Description: "User and agent taxonomy tags", Enabled: true, Color: "#1d764e"},
		{OverlayID: "working_memory", Name: "Working Memory", Kind: "working_memory", Description: "Daily focus items anchored to active memories", Enabled: true, Color: "#945700"},
	}
	for _, ov := range overlays {
		_, err := s.db.Exec(ctx, `INSERT INTO sm_overlays (scope, overlay_id, name, kind, description, enabled, color)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (scope, overlay_id) DO NOTHING`,
			s.scope, ov.OverlayID, ov.Name, ov.Kind, ov.Description, ov.Enabled, ov.Color)
		if err != nil {
			return err
		}
	}
	edgeTypes := []EdgeTypeDef{
		{Name: "requires", Description: "SMASH core: target required in dependency closure", Color: "#3451b2", PropagatesClosure: true, Directed: true},
		{Name: "corrects", Description: "SMASH core: source corrects target", Color: "#945700", PropagatesClosure: true, Directed: true},
		{Name: "supplements", Description: "SMASH core: source adds mandatory context to target", Color: "#0c6c86", PropagatesClosure: true, Directed: true},
		{Name: "supersedes", Description: "SMASH core: source replaces target in frontier", Color: "#c6282e", PropagatesClosure: true, Directed: true},
		{Name: "related", Description: "SMASH core: weak association (never enters closure)", Color: "#5a5e66", PropagatesClosure: false, Directed: false},
		{Name: "distilled_from", Description: "Extension: D memory distilled from M0/E session", Color: "#1d764e", PropagatesClosure: false, Directed: true},
		{Name: "mentions", Description: "Extension: node mentions an overlay entity", Color: "#6d4aff", PropagatesClosure: false, Directed: true},
	}
	for _, et := range edgeTypes {
		_, err := s.db.Exec(ctx, `INSERT INTO sm_ext_edge_types (scope, name, description, color, propagates_closure, directed)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (scope, name) DO NOTHING`,
			s.scope, et.Name, et.Description, et.Color, et.PropagatesClosure, et.Directed)
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) hasContentReuseCached(ctx context.Context) (bool, error) {
	if s.reuseSchemaPresent.Load() {
		return true, nil
	}
	has, err := s.pg.HasContentReuseSchema(ctx)
	if err != nil {
		return false, err
	}
	if has {
		s.reuseSchemaPresent.Store(true)
	}
	return has, nil
}

func (s *Store) hasSourceChunkSchemaCached(ctx context.Context, q queryRunner) (bool, error) {
	if s.chunkSchemaPresent.Load() {
		return true, nil
	}
	has, err := hasSourceChunkSchemaWithRunner(ctx, q)
	if err != nil {
		return false, err
	}
	if has {
		s.chunkSchemaPresent.Store(true)
	}
	return has, nil
}

func (s *Store) projectionReadTable(ctx context.Context) (string, error) {
	has, err := s.hasContentReuseCached(ctx)
	if err != nil {
		return "", err
	}
	if has {
		return "pm_projections_effective", nil
	}
	return "pm_projections", nil
}

func (s *Store) artifactReadTable(ctx context.Context) (string, error) {
	has, err := s.hasContentReuseCached(ctx)
	if err != nil {
		return "", err
	}
	if has {
		return "pm_hg_artifacts_effective", nil
	}
	return "pm_hg_artifacts", nil
}

// NewID generates a short URL-safe random hex ID with prefix.
func NewID(prefix string) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	if prefix == "" {
		return hex.EncodeToString(b[:])
	}
	return prefix + "-" + hex.EncodeToString(b[:])
}

// Stats summarizes database counts across all three SMASH layers and companion tables.
type Stats struct {
	Scope               string         `json:"scope"`
	SourcesM0           int            `json:"sources_m0"`
	ProjectionsM0       int            `json:"projections_m0"`
	ActiveProjectionsM0 int            `json:"active_projections_m0"`
	HGArtifactsE        int            `json:"hg_artifacts_e"`
	HGHyperedgesE       int            `json:"hg_hyperedges_e"`
	DelegationsE        int            `json:"delegations_e"`
	MemoriesD           int            `json:"memories_d"`
	ClosureVisibleD     int            `json:"closure_visible_d"`
	LinksD              int            `json:"links_d"`
	ExtLinks            int            `json:"ext_links"`
	Threads             int            `json:"threads"`
	ThreadsBySource     map[string]int `json:"threads_by_source"`
	Overlays            int            `json:"overlays"`
	OverlayNodes        int            `json:"overlay_nodes"`
	PendingProposals    int            `json:"pending_proposals"`
	WorkingMemoryDays   int            `json:"working_memory_days"`
}

// Stats returns live (or xid8-verified cached & singleflight-coalesced) counts across
// M0, E, D, overlays, threads, and proposals for this scope.
func (s *Store) Stats(ctx context.Context) (Stats, error) {
	return s.statsCached(ctx, false)
}

func (s *Store) computeStats(ctx context.Context) (Stats, error) {
	st := Stats{
		Scope:           s.scope,
		ThreadsBySource: map[string]int{},
	}
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)
	setErr := func(err error) {
		if err == nil {
			return
		}
		mu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		mu.Unlock()
	}

	// 1. Small/medium table counts bundled in a single round-trip.
	wg.Add(1)
	go func() {
		defer wg.Done()
		var sources, delegations, memories, links, extLinks, threads, overlays, ovNodes, pending, wmDays int
		err := s.db.QueryRow(ctx, `
			SELECT
				(SELECT COUNT(*) FROM pm_sources WHERE scope=$1),
				(SELECT COUNT(*) FROM pm_hg_delegations WHERE scope=$1),
				(SELECT COUNT(*) FROM pm_documents d JOIN pm_entries e ON e.scope=d.scope AND e.doc_id=d.doc_id AND e.revision=d.head_revision WHERE d.scope=$1 AND e.status='active'),
				(SELECT COUNT(*) FROM pm_links l JOIN pm_documents d ON d.scope=l.scope AND d.doc_id=l.doc_id AND d.head_revision=l.revision WHERE l.scope=$1),
				(SELECT COUNT(*) FROM sm_ext_links WHERE scope=$1),
				(SELECT COUNT(*) FROM sm_threads WHERE scope=$1),
				(SELECT COUNT(*) FROM sm_overlays WHERE scope=$1),
				(SELECT COUNT(*) FROM sm_overlay_nodes WHERE scope=$1),
				(SELECT COUNT(*) FROM sm_proposals WHERE scope=$1 AND status='pending'),
				(SELECT COUNT(*) FROM sm_working_memory WHERE scope=$1)`, s.scope).Scan(
			&sources, &delegations, &memories, &links, &extLinks,
			&threads, &overlays, &ovNodes, &pending, &wmDays)
		if err != nil {
			setErr(err)
			return
		}
		mu.Lock()
		st.SourcesM0 = sources
		st.DelegationsE = delegations
		st.MemoriesD = memories
		st.LinksD = links
		st.ExtLinks = extLinks
		st.Threads = threads
		st.Overlays = overlays
		st.OverlayNodes = ovNodes
		st.PendingProposals = pending
		st.WorkingMemoryDays = wmDays
		mu.Unlock()
	}()

	// 2. Large-table counts in parallel (single pass over pm_projections).
	wg.Add(1)
	go func() {
		defer wg.Done()
		var total, active int
		if err := s.db.QueryRow(ctx, `
			SELECT COUNT(*), COUNT(*) FILTER (WHERE NOT is_meta AND branch_state='active')
			FROM pm_projections WHERE scope=$1`, s.scope).Scan(&total, &active); err != nil {
			setErr(err)
			return
		}
		mu.Lock()
		st.ProjectionsM0 = total
		st.ActiveProjectionsM0 = active
		mu.Unlock()
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		var n int
		if err := s.db.QueryRow(ctx, `SELECT COUNT(*) FROM pm_hg_artifacts WHERE scope=$1`, s.scope).Scan(&n); err != nil {
			setErr(err)
			return
		}
		mu.Lock()
		st.HGArtifactsE = n
		mu.Unlock()
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		var n int
		if err := s.db.QueryRow(ctx, `SELECT COUNT(*) FROM pm_hg_hyperedges WHERE scope=$1`, s.scope).Scan(&n); err != nil {
			setErr(err)
			return
		}
		mu.Lock()
		st.HGHyperedgesE = n
		mu.Unlock()
	}()

	// 3. Closure-aware visible count via batch MVCC verification + in-memory closure BFS.
	wg.Add(1)
	go func() {
		defer wg.Done()
		if cnt, err := s.countClosureVisibleFast(ctx); err == nil {
			mu.Lock()
			st.ClosureVisibleD = cnt
			mu.Unlock()
		}
	}()

	// 4. Threads grouped by source kind.
	wg.Add(1)
	go func() {
		defer wg.Done()
		rows, err := s.db.Query(ctx, `SELECT source_kind, COUNT(*) FROM sm_threads WHERE scope=$1 GROUP BY source_kind`, s.scope)
		if err != nil {
			return
		}
		defer rows.Close()
		bySrc := map[string]int{}
		for rows.Next() {
			var k string
			var n int
			if rows.Scan(&k, &n) == nil {
				bySrc[k] = n
			}
		}
		mu.Lock()
		st.ThreadsBySource = bySrc
		mu.Unlock()
	}()

	wg.Wait()
	if firstErr != nil {
		return st, firstErr
	}
	return st, nil
}

// Memory represents a Layer-D memory entry with its SMASH anchor, revision, and metadata.
type Memory struct {
	ID                string            `json:"id"` // Anchor string: doc@rev#eid
	Doc               string            `json:"doc"`
	Revision          int               `json:"revision"`
	EID               string            `json:"eid"`
	Title             string            `json:"title"`
	Body              string            `json:"body"`
	Status            string            `json:"status"`
	UnitType          string            `json:"unit_type"`
	Importance        float64           `json:"importance"`
	Labels            []string          `json:"labels"`
	Origin            string            `json:"origin"`
	ThreadID          string            `json:"thread_id,omitempty"`
	Workspace         string            `json:"workspace,omitempty"`
	Projections       []string          `json:"projections"`
	ProjectionSources map[string]string `json:"projection_sources,omitempty"`
	Links             []pgstore.Link    `json:"links,omitempty"`
	Visible           bool              `json:"visible"`
	WithheldWhy       string            `json:"withheld_reason,omitempty"`
	CreatedAt         time.Time         `json:"created_at"`
}

// AddMemoryInput creates a new Layer-D memory anchored to M0 projections.
type AddMemoryInput struct {
	Doc          string         `json:"doc,omitempty"`
	Title        string         `json:"title"`
	Body         string         `json:"body"`
	UnitType     string         `json:"unit_type,omitempty"`
	Importance   float64        `json:"importance,omitempty"`
	Labels       []string       `json:"labels,omitempty"`
	Origin       string         `json:"origin,omitempty"`
	ThreadID     string         `json:"thread_id,omitempty"`
	Workspace    string         `json:"workspace,omitempty"`
	ProjectionID string         `json:"projection_id,omitempty"`
	Manifest     []string       `json:"manifest,omitempty"`
	Links        []pgstore.Link `json:"links,omitempty"`
}

// AddMemory writes an M0-anchored Layer-D memory using SMASH CommitEntries.
func (s *Store) AddMemory(ctx context.Context, in AddMemoryInput) (Memory, error) {
	if strings.TrimSpace(in.Body) == "" {
		return Memory{}, errors.New("memory body is required")
	}
	doc := strings.TrimSpace(in.Doc)
	if doc == "" {
		doc = NewID("mem")
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = firstLine(in.Body, 80)
	}
	unitType := strings.TrimSpace(in.UnitType)
	if unitType == "" {
		unitType = "fact"
	}
	importance := in.Importance
	if importance <= 0 {
		importance = 0.6
	}
	origin := strings.TrimSpace(in.Origin)
	if origin == "" {
		origin = "manual"
	}

	manifest := append([]string(nil), in.Manifest...)
	if in.ProjectionID != "" {
		manifest = append(manifest, in.ProjectionID)
	}
	if len(manifest) == 0 {
		// Create an immutable M0 source + byte-anchored projection for standalone authored memories.
		srcID := NewID("src-mem")
		projID := NewID("proj-mem")
		raw := []byte(in.Body)
		if err := s.pg.PutSource(ctx, s.scope, srcID, raw); err != nil {
			return Memory{}, fmt.Errorf("put source: %w", err)
		}
		if err := s.pg.PutProjection(ctx, s.scope, pgstore.Projection{
			ID:     projID,
			Source: srcID,
			Start:  0,
			End:    len(raw),
			Body:   in.Body,
		}); err != nil {
			return Memory{}, fmt.Errorf("put projection: %w", err)
		}
		manifest = []string{projID}
	}

	eid := "e1"
	rev, err := s.pg.CommitEntries(ctx, s.scope, doc, []pgstore.EntrySpec{{
		EID:      eid,
		Body:     in.Body,
		Status:   "active",
		Manifest: manifest,
	}}, in.Links)
	if err != nil {
		return Memory{}, fmt.Errorf("commit memory entry: %w", err)
	}

	labels := normalizeLabels(in.Labels)
	ws := NormalizeWorkspacePath(in.Workspace)
	if ws == "" {
		ws = s.inferMemoryWorkspace(ctx, in.ThreadID, manifest)
	}
	_, err = s.db.Exec(ctx, `INSERT INTO sm_memory_meta (scope, doc, revision, eid, title, unit_type, importance, labels, origin, thread_id, workspace)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
		ON CONFLICT (scope, doc, revision, eid) DO UPDATE SET
			title=EXCLUDED.title, unit_type=EXCLUDED.unit_type, importance=EXCLUDED.importance,
			labels=EXCLUDED.labels, origin=EXCLUDED.origin, thread_id=EXCLUDED.thread_id,
			workspace=CASE WHEN EXCLUDED.workspace <> '' THEN EXCLUDED.workspace ELSE sm_memory_meta.workspace END`,
		s.scope, doc, rev, eid, title, unitType, importance, labels, origin, in.ThreadID, ws)
	if err != nil {
		return Memory{}, fmt.Errorf("save memory meta: %w", err)
	}

	// Automatically anchor label overlay nodes when labels exist.
	anchorStr := pgstore.Anchor{Doc: doc, Revision: rev, EID: eid}.String()
	for _, lbl := range labels {
		_, _ = s.db.Exec(ctx, `INSERT INTO sm_overlay_nodes (scope, overlay_id, node_id, label, node_type, anchor_layer, anchor_id)
			VALUES ($1,'labels',$2,$3,'label','D',$4)
			ON CONFLICT (scope, overlay_id, node_id) DO NOTHING`,
			s.scope, "lbl:"+lbl, lbl, anchorStr)
	}
	s.InvalidateStats()
	return s.GetMemory(ctx, doc, rev, eid)
}

// GetMemory fetches one Layer-D memory by doc (latest head if rev<=0) and eid (default "e1").
func (s *Store) GetMemory(ctx context.Context, doc string, rev int, eid string) (Memory, error) {
	if eid == "" {
		eid = "e1"
	}
	if rev <= 0 {
		if err := s.db.QueryRow(ctx, `SELECT head_revision FROM pm_documents WHERE scope=$1 AND doc_id=$2`, s.scope, doc).Scan(&rev); err != nil {
			return Memory{}, err
		}
	}
	var m Memory
	m.Doc, m.Revision, m.EID = doc, rev, eid
	m.ID = pgstore.Anchor{Doc: doc, Revision: rev, EID: eid}.String()
	var reason *string
	var headStatus string
	err := s.db.QueryRow(ctx, `
		SELECT e.body, e.status,
			COALESCE(mm.title, ''), COALESCE(mm.unit_type, 'fact'), COALESCE(mm.importance, 0.6),
			COALESCE(mm.labels, '{}'), COALESCE(mm.origin, 'manual'), COALESCE(mm.thread_id, ''),
			COALESCE(
				NULLIF(mm.workspace, ''),
				(SELECT COALESCE(
					NULLIF((SELECT t.workspace FROM sm_threads t WHERE t.scope=p.scope AND t.source_id=p.source_id AND t.workspace <> '' LIMIT 1), ''),
					NULLIF((SELECT ts.workspace FROM sm_thread_sources ts WHERE ts.scope=p.scope AND ts.source_id=p.source_id AND ts.workspace <> '' ORDER BY ts.created_at DESC LIMIT 1), '')
				 ) FROM pm_entry_manifest em
				 JOIN pm_projections p ON p.scope=em.scope AND p.projection_id=em.projection_id
				 WHERE em.scope=e.scope AND em.doc_id=e.doc_id AND em.revision=e.revision AND em.eid=e.eid
				   AND (
				       EXISTS (SELECT 1 FROM sm_threads t WHERE t.scope=p.scope AND t.source_id=p.source_id AND t.workspace <> '')
				       OR EXISTS (SELECT 1 FROM sm_thread_sources ts WHERE ts.scope=p.scope AND ts.source_id=p.source_id AND ts.workspace <> '')
				   )
				 LIMIT 1),
				(SELECT t.workspace FROM sm_threads t WHERE t.scope=e.scope AND t.thread_id=mm.thread_id AND t.workspace <> '' LIMIT 1),
				''
			),
			COALESCE(mm.created_at, now()),
			pm_entry_reason($1, e.doc_id, e.revision, e.eid),
			COALESCE((SELECT h.status FROM pm_entries h WHERE h.scope=e.scope AND h.doc_id=e.doc_id AND h.eid=e.eid ORDER BY h.revision DESC LIMIT 1), '')
		FROM pm_entries e
		LEFT JOIN sm_memory_meta mm ON mm.scope=e.scope AND mm.doc=e.doc_id AND mm.revision=e.revision AND mm.eid=e.eid
		WHERE e.scope=$1 AND e.doc_id=$2 AND e.revision=$3 AND e.eid=$4`,
		s.scope, doc, rev, eid).Scan(
		&m.Body, &m.Status, &m.Title, &m.UnitType, &m.Importance,
		&m.Labels, &m.Origin, &m.ThreadID, &m.Workspace, &m.CreatedAt, &reason, &headStatus)
	if err != nil {
		return Memory{}, err
	}
	if m.Title == "" {
		m.Title = firstLine(m.Body, 80)
	}
	var headStatusVal string = headStatus
	if reason == nil && m.Status != "withdrawn" && headStatusVal != "withdrawn" {
		m.Visible = true
	} else {
		// Fail-closed: redact payload body and body-derived title for withdrawn docs or drifted M0 sources.
		m.Visible = false
		if reason != nil {
			m.WithheldWhy = *reason
		} else {
			m.WithheldWhy = "withdrawn"
		}
		m.Body = ""
		m.Workspace = ""
		m.Title = "[withheld: " + m.Doc + "]"
	}
	// Keep the manifest for writes; only visible revisions link to sources.
	prows, err := s.db.Query(ctx, `SELECT em.projection_id, COALESCE(p.source_id,'')
		FROM pm_entry_manifest em LEFT JOIN pm_projections p USING (scope,projection_id)
		WHERE em.scope=$1 AND em.doc_id=$2 AND em.revision=$3 AND em.eid=$4 ORDER BY em.projection_id`, s.scope, doc, rev, eid)
	if err != nil {
		return Memory{}, err
	}
	defer prows.Close()
	for prows.Next() {
		var pid, source string
		if err := prows.Scan(&pid, &source); err != nil {
			prows.Close()
			return Memory{}, err
		}
		m.Projections = append(m.Projections, pid)
		if m.Visible && source != "" {
			if m.ProjectionSources == nil {
				m.ProjectionSources = make(map[string]string)
			}
			m.ProjectionSources[pid] = source
		}
	}
	if err := prows.Err(); err != nil {
		return Memory{}, err
	}
	// Links
	lrows, err := s.db.Query(ctx, `SELECT src_eid, kind, dst_doc, dst_revision, dst_eid FROM pm_links WHERE scope=$1 AND doc_id=$2 AND revision=$3 AND src_eid=$4`, s.scope, doc, rev, eid)
	if err != nil {
		return Memory{}, err
	}
	var l pgstore.Link
	_, err = pgx.ForEachRow(lrows, []any{&l.Src, &l.Kind, &l.Dst.Doc, &l.Dst.Revision, &l.Dst.EID}, func() error {
		m.Links = append(m.Links, l)
		return nil
	})
	if err != nil {
		return Memory{}, err
	}
	return m, nil
}

// ListMemoriesOptions configures Layer-D memory listing and SearchFTS queries.
type ListMemoriesOptions struct {
	Query         string `json:"query,omitempty"`
	UnitType      string `json:"unit_type,omitempty"`
	Label         string `json:"label,omitempty"`
	Workspace     string `json:"workspace,omitempty"`
	AllWorkspaces bool   `json:"all_workspaces,omitempty"`
	Limit         int    `json:"limit,omitempty"`
}

// NormalizeWorkspacePath cleans a workspace path, expanding leading ~/ when present.
func NormalizeWorkspacePath(ws string) string {
	ws = strings.TrimSpace(ws)
	if ws == "" {
		return ""
	}
	if ws == "~" {
		if h, err := os.UserHomeDir(); err == nil && h != "" {
			ws = h
		}
	} else if strings.HasPrefix(ws, "~/") {
		if h, err := os.UserHomeDir(); err == nil && h != "" {
			ws = filepath.Join(h, strings.TrimPrefix(ws, "~/"))
		}
	}
	cleaned := filepath.Clean(ws)
	if cleaned == "." {
		return ""
	}
	return cleaned
}

// MatchesWorkspace reports whether candidate belongs to the same workspace tree as filter.
func MatchesWorkspace(candidate, filter string) bool {
	filt := NormalizeWorkspacePath(filter)
	if filt == "" {
		return true
	}
	cand := NormalizeWorkspacePath(candidate)
	if cand == "" {
		return false
	}
	if cand == filt {
		return true
	}
	sep := string(filepath.Separator)
	return strings.HasPrefix(cand, filt+sep) || strings.HasPrefix(filt, cand+sep)
}

func (s *Store) inferMemoryWorkspace(ctx context.Context, threadID string, manifest []string) string {
	var ws string
	if len(manifest) > 0 {
		_ = s.db.QueryRow(ctx, `
			SELECT COALESCE(
				NULLIF((SELECT t.workspace FROM sm_threads t WHERE t.scope=p.scope AND t.source_id=p.source_id AND t.workspace <> '' LIMIT 1), ''),
				NULLIF((SELECT ts.workspace FROM sm_thread_sources ts WHERE ts.scope=p.scope AND ts.source_id=p.source_id AND ts.workspace <> '' ORDER BY ts.created_at DESC LIMIT 1), '')
			)
			FROM pm_projections p
			WHERE p.scope=$1 AND p.projection_id = ANY($2)
			  AND (
			      EXISTS (SELECT 1 FROM sm_threads t WHERE t.scope=p.scope AND t.source_id=p.source_id AND t.workspace <> '')
			      OR EXISTS (SELECT 1 FROM sm_thread_sources ts WHERE ts.scope=p.scope AND ts.source_id=p.source_id AND ts.workspace <> '')
			  )
			LIMIT 1`, s.scope, manifest).Scan(&ws)
		if ws != "" {
			return NormalizeWorkspacePath(ws)
		}
	}
	if strings.TrimSpace(threadID) != "" {
		_ = s.db.QueryRow(ctx, `SELECT workspace FROM sm_threads WHERE scope=$1 AND thread_id=$2 AND workspace <> '' LIMIT 1`,
			s.scope, strings.TrimSpace(threadID)).Scan(&ws)
		if ws != "" {
			return NormalizeWorkspacePath(ws)
		}
	}
	return NormalizeWorkspacePath(ws)
}

// ListMemories returns Visible_T active head Layer-D memories (optionally filtered by SearchFTS query, unitType, and label).
func (s *Store) ListMemories(ctx context.Context, query, unitType, label string, limit int) ([]Memory, error) {
	return s.ListMemoriesWithOpts(ctx, ListMemoriesOptions{
		Query:    query,
		UnitType: unitType,
		Label:    label,
		Limit:    limit,
	})
}

// ListMemoriesWithOpts returns Visible_T active head Layer-D memories with optional workspace isolation.
func (s *Store) ListMemoriesWithOpts(ctx context.Context, opts ListMemoriesOptions) ([]Memory, error) {
	limit := opts.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	wsFilter := ""
	if !opts.AllWorkspaces {
		wsFilter = NormalizeWorkspacePath(opts.Workspace)
	}
	if strings.TrimSpace(opts.Query) != "" {
		out := make([]Memory, 0, limit)
		batchSize := max(limit*3, 30)
		if batchSize > 200 {
			batchSize = 200
		}
		after := ""
		for len(out) < limit {
			page, err := s.pg.SearchFTS(ctx, s.scope, opts.Query, batchSize, after, pgstore.FilterBeforeLimit)
			if err != nil {
				return nil, err
			}
			if len(page.Hits) == 0 {
				break
			}
			// Batch-hydrate metadata, workspace, and entry-level Visible_T verification in O(1)
			// SQL round-trips instead of an N+1 GetMemory loop per FTS hit.
			hydrated, err := s.hydrateFTSHits(ctx, page.Hits)
			if err != nil {
				return nil, err
			}
			for _, m := range hydrated {
				if !m.Visible {
					continue
				}
				if opts.UnitType != "" && m.UnitType != opts.UnitType {
					continue
				}
				if opts.Label != "" && !containsString(m.Labels, opts.Label) {
					continue
				}
				if wsFilter != "" && !MatchesWorkspace(m.Workspace, wsFilter) {
					continue
				}
				out = append(out, m)
				if len(out) >= limit {
					break
				}
			}
			if page.Next == "" || len(page.Hits) == 0 {
				break
			}
			after = page.Next
		}
		if err := s.hydrateMemoryAttachments(ctx, out); err != nil {
			return nil, err
		}
		return out, nil
	}

	// Page through ordered active head entries and verify Visible_T in batches
	// strictly BEFORE filling limit so withdrawn/drifted memories never leak and
	// we avoid hashing all 8K+ rows when only the newest page is needed.
	batchSize := max(limit*2, 64)
	if wsFilter != "" {
		batchSize = max(limit*4, 250)
	}
	if batchSize > 500 {
		batchSize = 500
	}
	out := make([]Memory, 0, limit)
	for offset := 0; len(out) < limit; offset += batchSize {
		rows, err := s.db.Query(ctx, `
			SELECT d.doc_id, d.head_revision, e.eid, e.body, e.status,
				COALESCE(mm.title, ''), COALESCE(mm.unit_type, 'fact'), COALESCE(mm.importance, 0.6),
				COALESCE(mm.labels, '{}'), COALESCE(mm.origin, 'manual'), COALESCE(mm.thread_id, ''),
				COALESCE(mm.workspace, ''), COALESCE(t.workspace, ''),
				COALESCE(mm.created_at, now())
			FROM pm_documents d
			JOIN pm_entries e ON e.scope=d.scope AND e.doc_id=d.doc_id AND e.revision=d.head_revision
			LEFT JOIN sm_memory_meta mm ON mm.scope=e.scope AND mm.doc=e.doc_id AND mm.revision=e.revision AND mm.eid=e.eid
			LEFT JOIN sm_threads t ON t.scope=e.scope AND mm.thread_id <> '' AND t.thread_id=mm.thread_id
			WHERE d.scope=$1 AND e.status='active'
				AND ($2 = '' OR COALESCE(mm.unit_type, 'fact') = $2)
				AND ($3 = '' OR $3 = ANY(COALESCE(mm.labels, '{}')))
			ORDER BY COALESCE(mm.created_at, now()) DESC, d.doc_id DESC
			LIMIT $4 OFFSET $5`, s.scope, opts.UnitType, opts.Label, batchSize, offset)
		if err != nil {
			return nil, err
		}
		var page []Memory
		var pageThreadWS []string
		var anchors []pgstore.Anchor
		for rows.Next() {
			var m Memory
			var threadWS string
			if err := rows.Scan(&m.Doc, &m.Revision, &m.EID, &m.Body, &m.Status,
				&m.Title, &m.UnitType, &m.Importance, &m.Labels, &m.Origin, &m.ThreadID,
				&m.Workspace, &threadWS, &m.CreatedAt); err != nil {
				rows.Close()
				return nil, err
			}
			a := pgstore.Anchor{Doc: m.Doc, Revision: m.Revision, EID: m.EID}
			m.ID = a.String()
			if m.Title == "" {
				m.Title = firstLine(m.Body, 80)
			}
			page = append(page, m)
			pageThreadWS = append(pageThreadWS, threadWS)
			anchors = append(anchors, a)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if len(page) == 0 {
			break
		}

		reasons, err := s.entryReasonsBatch(ctx, s.db, anchors)
		if err != nil {
			return nil, err
		}

		// Collect visible candidates from this page and resolve workspace from manifest
		// evidence source first (preserving historical workspace on thread reassignment)
		// before falling back to sm_threads.workspace by thread_id.
		var visiblePage []Memory
		var visibleThreadWS []string
		var needWSDocs []string
		for i := range page {
			if reasons[anchors[i]] != "" {
				continue
			}
			page[i].Visible = true
			if page[i].Workspace == "" {
				needWSDocs = append(needWSDocs, page[i].Doc)
			}
			visiblePage = append(visiblePage, page[i])
			visibleThreadWS = append(visibleThreadWS, pageThreadWS[i])
		}
		if len(needWSDocs) > 0 {
			wsByDoc := map[string]string{}
			wrows, werr := s.db.Query(ctx, `
				SELECT DISTINCT ON (em.doc_id) em.doc_id,
					COALESCE(
						NULLIF((SELECT t.workspace FROM sm_threads t WHERE t.scope=p.scope AND t.source_id=p.source_id AND t.workspace <> '' LIMIT 1), ''),
						NULLIF((SELECT ts.workspace FROM sm_thread_sources ts WHERE ts.scope=p.scope AND ts.source_id=p.source_id AND ts.workspace <> '' ORDER BY ts.created_at DESC LIMIT 1), '')
					) AS ws
				FROM pm_entry_manifest em
				JOIN pm_documents d ON d.scope=em.scope AND d.doc_id=em.doc_id AND d.head_revision=em.revision
				JOIN pm_projections p ON p.scope=em.scope AND p.projection_id=em.projection_id
				WHERE em.scope=$1 AND em.doc_id = ANY($2)
				  AND (
				      EXISTS (SELECT 1 FROM sm_threads t WHERE t.scope=p.scope AND t.source_id=p.source_id AND t.workspace <> '')
				      OR EXISTS (SELECT 1 FROM sm_thread_sources ts WHERE ts.scope=p.scope AND ts.source_id=p.source_id AND ts.workspace <> '')
				  )`, s.scope, needWSDocs)
			if werr == nil {
				for wrows.Next() {
					var doc, ws string
					if wrows.Scan(&doc, &ws) == nil {
						wsByDoc[doc] = ws
					}
				}
				wrows.Close()
			}
			for i := range visiblePage {
				if visiblePage[i].Workspace == "" {
					if ws := wsByDoc[visiblePage[i].Doc]; ws != "" {
						visiblePage[i].Workspace = ws
					} else {
						visiblePage[i].Workspace = visibleThreadWS[i]
					}
				}
			}
		}
		for _, m := range visiblePage {
			if wsFilter != "" && !MatchesWorkspace(m.Workspace, wsFilter) {
				continue
			}
			out = append(out, m)
			if len(out) >= limit {
				break
			}
		}
		if len(page) < batchSize {
			break
		}
	}
	if len(out) == 0 {
		return out, nil
	}

	if err := s.hydrateMemoryAttachments(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

// hydrateMemoryAttachments batch-populates Projections, ProjectionSources, and Links
// for a final page of Memories in 2 SQL queries instead of N sequential GetMemory calls.
func (s *Store) hydrateMemoryAttachments(ctx context.Context, out []Memory) error {
	if len(out) == 0 {
		return nil
	}
	docs := make([]string, len(out))
	byAnchor := make(map[pgstore.Anchor]int, len(out))
	for i := range out {
		docs[i] = out[i].Doc
		byAnchor[pgstore.Anchor{Doc: out[i].Doc, Revision: out[i].Revision, EID: out[i].EID}] = i
	}
	prows, err := s.db.Query(ctx, `
		SELECT em.doc_id, em.revision, em.eid, em.projection_id, COALESCE(p.source_id, '')
		FROM pm_entry_manifest em
		LEFT JOIN pm_projections p USING (scope, projection_id)
		WHERE em.scope=$1 AND em.doc_id = ANY($2)
		ORDER BY em.doc_id, em.revision, em.eid, em.projection_id`, s.scope, docs)
	if err != nil {
		return err
	}
	for prows.Next() {
		var a pgstore.Anchor
		var pid, source string
		if err := prows.Scan(&a.Doc, &a.Revision, &a.EID, &pid, &source); err != nil {
			prows.Close()
			return err
		}
		idx, ok := byAnchor[a]
		if !ok {
			continue
		}
		out[idx].Projections = append(out[idx].Projections, pid)
		if out[idx].Visible && source != "" {
			if out[idx].ProjectionSources == nil {
				out[idx].ProjectionSources = make(map[string]string)
			}
			out[idx].ProjectionSources[pid] = source
		}
	}
	prows.Close()
	if err := prows.Err(); err != nil {
		return err
	}

	// Fallback to document-revision pm_manifest for revisions committed without pm_entry_manifest rows.
	var missingManifestDocs []string
	for i := range out {
		if len(out[i].Projections) == 0 {
			missingManifestDocs = append(missingManifestDocs, out[i].Doc)
		}
	}
	if len(missingManifestDocs) > 0 {
		mrows, merr := s.db.Query(ctx, `
			SELECT m.doc_id, m.revision, m.projection_id, COALESCE(p.source_id, '')
			FROM pm_manifest m
			LEFT JOIN pm_projections p USING (scope, projection_id)
			WHERE m.scope=$1 AND m.doc_id = ANY($2)
			ORDER BY m.doc_id, m.revision, m.projection_id`, s.scope, missingManifestDocs)
		if merr == nil {
			type dr struct {
				doc string
				rev int
			}
			byDocRev := map[dr][]int{}
			for i := range out {
				if len(out[i].Projections) == 0 {
					k := dr{doc: out[i].Doc, rev: out[i].Revision}
					byDocRev[k] = append(byDocRev[k], i)
				}
			}
			for mrows.Next() {
				var k dr
				var pid, source string
				if mrows.Scan(&k.doc, &k.rev, &pid, &source) == nil {
					for _, idx := range byDocRev[k] {
						out[idx].Projections = append(out[idx].Projections, pid)
						if out[idx].Visible && source != "" {
							if out[idx].ProjectionSources == nil {
								out[idx].ProjectionSources = make(map[string]string)
							}
							out[idx].ProjectionSources[pid] = source
						}
					}
				}
			}
			mrows.Close()
		}
	}

	lrows, err := s.db.Query(ctx, `
		SELECT doc_id, revision, src_eid, kind, dst_doc, dst_revision, dst_eid
		FROM pm_links
		WHERE scope=$1 AND doc_id = ANY($2)`, s.scope, docs)
	if err != nil {
		return err
	}
	for lrows.Next() {
		var doc string
		var rev int
		var l pgstore.Link
		if err := lrows.Scan(&doc, &rev, &l.Src, &l.Kind, &l.Dst.Doc, &l.Dst.Revision, &l.Dst.EID); err != nil {
			lrows.Close()
			return err
		}
		if idx, ok := byAnchor[pgstore.Anchor{Doc: doc, Revision: rev, EID: l.Src}]; ok {
			out[idx].Links = append(out[idx].Links, l)
		}
	}
	lrows.Close()
	return lrows.Err()
}

// hydrateFTSHits batch-loads sm_memory_meta, workspace inference, head status, and
// entry-level Visible_T proofs for a page of SearchFTS hits in O(1) SQL round-trips,
// preserving exact field & visibility parity with GetMemory without an N+1 loop.
func (s *Store) hydrateFTSHits(ctx context.Context, hits []pgstore.Hit) ([]Memory, error) {
	if len(hits) == 0 {
		return nil, nil
	}
	docs := make([]string, len(hits))
	revs := make([]int, len(hits))
	eids := make([]string, len(hits))
	anchors := make([]pgstore.Anchor, len(hits))
	for i, h := range hits {
		docs[i] = h.Anchor.Doc
		revs[i] = h.Anchor.Revision
		eids[i] = h.Anchor.EID
		anchors[i] = h.Anchor
	}

	type hitMeta struct {
		body       string
		status     string
		title      string
		unitType   string
		importance float64
		labels     []string
		origin     string
		threadID   string
		workspace  string
		threadWS   string
		createdAt  time.Time
		headStatus string
	}
	metaByAnchor := make(map[pgstore.Anchor]hitMeta, len(hits))
	rows, err := s.db.Query(ctx, `
		WITH req AS (
			SELECT doc_id, revision, eid
			FROM unnest($2::text[], $3::int[], $4::text[]) AS u(doc_id, revision, eid)
		)
		SELECT e.doc_id, e.revision, e.eid, e.body, e.status,
			COALESCE(mm.title, ''), COALESCE(mm.unit_type, 'fact'), COALESCE(mm.importance, 0.6),
			COALESCE(mm.labels, '{}'), COALESCE(mm.origin, 'manual'), COALESCE(mm.thread_id, ''),
			COALESCE(mm.workspace, ''), COALESCE(t.workspace, ''),
			COALESCE(mm.created_at, now()),
			COALESCE((SELECT h.status FROM pm_entries h WHERE h.scope=e.scope AND h.doc_id=e.doc_id AND h.eid=e.eid ORDER BY h.revision DESC LIMIT 1), '')
		FROM req r
		JOIN pm_entries e ON e.scope=$1 AND e.doc_id=r.doc_id AND e.revision=r.revision AND e.eid=r.eid
		LEFT JOIN sm_memory_meta mm ON mm.scope=e.scope AND mm.doc=e.doc_id AND mm.revision=e.revision AND mm.eid=e.eid
		LEFT JOIN sm_threads t ON t.scope=e.scope AND mm.thread_id <> '' AND t.thread_id=mm.thread_id`,
		s.scope, docs, revs, eids)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var a pgstore.Anchor
		var hm hitMeta
		if err := rows.Scan(&a.Doc, &a.Revision, &a.EID, &hm.body, &hm.status,
			&hm.title, &hm.unitType, &hm.importance, &hm.labels, &hm.origin, &hm.threadID,
			&hm.workspace, &hm.threadWS, &hm.createdAt, &hm.headStatus); err != nil {
			rows.Close()
			return nil, err
		}
		metaByAnchor[a] = hm
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	reasons, err := s.entryReasonsBatch(ctx, s.db, anchors)
	if err != nil {
		return nil, err
	}

	out := make([]Memory, 0, len(hits))
	outThreadWS := make([]string, 0, len(hits))
	var needWSDocs []string
	seenWS := map[string]bool{}
	for _, h := range hits {
		hm, exists := metaByAnchor[h.Anchor]
		if !exists {
			continue
		}
		m := Memory{
			ID:         h.Anchor.String(),
			Doc:        h.Anchor.Doc,
			Revision:   h.Anchor.Revision,
			EID:        h.Anchor.EID,
			Title:      hm.title,
			Body:       hm.body,
			Status:     hm.status,
			UnitType:   hm.unitType,
			Importance: hm.importance,
			Labels:     hm.labels,
			Origin:     hm.origin,
			ThreadID:   hm.threadID,
			Workspace:  hm.workspace,
			CreatedAt:  hm.createdAt,
		}
		if m.Title == "" {
			m.Title = firstLine(m.Body, 80)
		}
		reason := reasons[h.Anchor]
		if reason == "" && m.Status != "withdrawn" && hm.headStatus != "withdrawn" {
			m.Visible = true
			if m.Workspace == "" && !seenWS[m.Doc] {
				seenWS[m.Doc] = true
				needWSDocs = append(needWSDocs, m.Doc)
			}
		} else {
			m.Visible = false
			m.Body = ""
			m.Title = "[withheld]"
			if reason != "" {
				m.WithheldWhy = reason
			} else {
				m.WithheldWhy = "withdrawn"
			}
		}
		out = append(out, m)
		outThreadWS = append(outThreadWS, hm.threadWS)
	}

	if len(needWSDocs) > 0 {
		wsByDoc := map[string]string{}
		wrows, werr := s.db.Query(ctx, `
			SELECT DISTINCT ON (em.doc_id) em.doc_id,
				COALESCE(
					NULLIF((SELECT t.workspace FROM sm_threads t WHERE t.scope=p.scope AND t.source_id=p.source_id AND t.workspace <> '' LIMIT 1), ''),
					NULLIF((SELECT ts.workspace FROM sm_thread_sources ts WHERE ts.scope=p.scope AND ts.source_id=p.source_id AND ts.workspace <> '' ORDER BY ts.created_at DESC LIMIT 1), '')
				) AS ws
			FROM pm_entry_manifest em
			JOIN pm_documents d ON d.scope=em.scope AND d.doc_id=em.doc_id AND d.head_revision=em.revision
			JOIN pm_projections p ON p.scope=em.scope AND p.projection_id=em.projection_id
			WHERE em.scope=$1 AND em.doc_id = ANY($2)
			  AND (
			      EXISTS (SELECT 1 FROM sm_threads t WHERE t.scope=p.scope AND t.source_id=p.source_id AND t.workspace <> '')
			      OR EXISTS (SELECT 1 FROM sm_thread_sources ts WHERE ts.scope=p.scope AND ts.source_id=p.source_id AND ts.workspace <> '')
			  )`, s.scope, needWSDocs)
		if werr == nil {
			for wrows.Next() {
				var doc, ws string
				if wrows.Scan(&doc, &ws) == nil {
					wsByDoc[doc] = ws
				}
			}
			wrows.Close()
		}
		for i := range out {
			if out[i].Visible && out[i].Workspace == "" {
				if ws := wsByDoc[out[i].Doc]; ws != "" {
					out[i].Workspace = ws
				} else {
					out[i].Workspace = outThreadWS[i]
				}
			}
		}
	}
	return out, nil
}

// MemoryHistory returns all immutable revisions (EVOLVES chain) of a memory document.
func (s *Store) MemoryHistory(ctx context.Context, doc string) ([]Memory, error) {
	rows, err := s.db.Query(ctx, `SELECT revision, eid FROM pm_entries WHERE scope=$1 AND doc_id=$2 ORDER BY revision DESC, eid ASC`, s.scope, doc)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type pair struct {
		rev int
		eid string
	}
	var pairs []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.rev, &p.eid); err != nil {
			return nil, err
		}
		pairs = append(pairs, p)
	}
	out := make([]Memory, 0, len(pairs))
	for _, p := range pairs {
		if m, err := s.GetMemory(ctx, doc, p.rev, p.eid); err == nil {
			out = append(out, m)
		}
	}
	return out, nil
}

// ErrMemoryWithdrawn is returned when an ordinary mutation attempts to modify or resurrect a withdrawn/withheld memory.
var ErrMemoryWithdrawn = errors.New("memory is withdrawn or withheld; explicit restore required")

// ErrSourceWithdrawn is returned when re-ingestion encounters an already-withdrawn M0 source.
var ErrSourceWithdrawn = errors.New("source is withdrawn; ordinary re-ingest refused")

// ErrProposalAlreadyResolved is returned when a proposal is no longer in pending state.
var ErrProposalAlreadyResolved = errors.New("proposal already resolved")

// IsSourceWithdrawn reports whether sourceID already exists in pm_sources with withdrawn=true.
func (s *Store) IsSourceWithdrawn(ctx context.Context, sourceID string) (bool, error) {
	var wd bool
	err := s.db.QueryRow(ctx, `SELECT withdrawn FROM pm_sources WHERE scope=$1 AND source_id=$2`, s.scope, sourceID).Scan(&wd)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return wd, err
}

// LinkMemories appends a new revision of srcDoc adding a typed SMASH link (requires/corrects/supplements/supersedes/related) to dstDoc.
// Refuses to link withdrawn or withheld memories so ordinary link writes cannot silently resurrect them.
func (s *Store) LinkMemories(ctx context.Context, srcDoc, kind, dstDoc string) (Memory, error) {
	src, err := s.GetMemory(ctx, srcDoc, 0, "e1")
	if err != nil {
		return Memory{}, fmt.Errorf("source memory %s: %w", srcDoc, err)
	}
	if src.Status == "withdrawn" || !src.Visible {
		return Memory{}, fmt.Errorf("source memory %s: %w", srcDoc, ErrMemoryWithdrawn)
	}
	dst, err := s.GetMemory(ctx, dstDoc, 0, "e1")
	if err != nil {
		return Memory{}, fmt.Errorf("target memory %s: %w", dstDoc, err)
	}
	if dst.Status == "withdrawn" || !dst.Visible {
		return Memory{}, fmt.Errorf("target memory %s: %w", dstDoc, ErrMemoryWithdrawn)
	}
	links := append([]pgstore.Link(nil), src.Links...)
	links = append(links, pgstore.Link{
		Src:  src.EID,
		Kind: kind,
		Dst:  pgstore.Anchor{Doc: dst.Doc, Revision: dst.Revision, EID: dst.EID},
	})
	return s.AddMemory(ctx, AddMemoryInput{
		Doc:        src.Doc,
		Title:      src.Title,
		Body:       src.Body,
		UnitType:   src.UnitType,
		Importance: src.Importance,
		Labels:     src.Labels,
		Origin:     src.Origin,
		ThreadID:   src.ThreadID,
		Workspace:  src.Workspace,
		Manifest:   src.Projections,
		Links:      links,
	})
}

// WithdrawMemory marks a Layer-D memory as withdrawn by appending an immutable revision.
func (s *Store) WithdrawMemory(ctx context.Context, doc string) (int, error) {
	src, err := s.GetMemory(ctx, doc, 0, "e1")
	if err != nil {
		return 0, err
	}
	manifest := src.Projections
	if len(manifest) == 0 {
		srcID := NewID("src-wd")
		projID := NewID("proj-wd")
		_ = s.pg.PutSource(ctx, s.scope, srcID, []byte("withdrawn"))
		_ = s.pg.PutProjection(ctx, s.scope, pgstore.Projection{ID: projID, Source: srcID, Start: 0, End: 9, Body: "withdrawn"})
		manifest = []string{projID}
	}
	rev, err := s.pg.CommitEntries(ctx, s.scope, doc, []pgstore.EntrySpec{{
		EID:      src.EID,
		Body:     src.Body,
		Status:   "withdrawn",
		Manifest: manifest,
	}}, nil)
	if err == nil {
		s.InvalidateStats()
	}
	return rev, err
}

// ReadDelivery computes SMASH's all-or-nothing dependency closure Cl_T(S) or multi-seed delivery.
// When every seed fails closed, pgstore returns *pgstore.WithheldError; we normalize it into Delivery.Withheld
// with zero delivered nodes so API/CLI/MCP/UI callers always see structured fail-closed reasons.
func (s *Store) ReadDelivery(ctx context.Context, docs []string) (pgstore.Delivery, error) {
	seeds := make([]pgstore.Anchor, 0, len(docs))
	for _, doc := range docs {
		a, err := s.ParseOrResolveAnchor(ctx, doc)
		if err != nil {
			return pgstore.Delivery{}, err
		}
		seeds = append(seeds, a)
	}
	del, err := s.pg.ReadDelivery(ctx, s.scope, seeds, pgstore.DefaultBudgets())
	var we *pgstore.WithheldError
	if errors.As(err, &we) {
		out := pgstore.Delivery{}
		for _, a := range seeds {
			out.Withheld = append(out.Withheld, pgstore.WithheldSeed{
				Seed:     a,
				Withheld: we.Withheld,
			})
		}
		return out, nil
	}
	return del, err
}

// ParseOrResolveAnchor accepts either "doc@rev#eid" or plain "doc" (resolving to head_revision#e1).
func (s *Store) ParseOrResolveAnchor(ctx context.Context, raw string) (pgstore.Anchor, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return pgstore.Anchor{}, errors.New("empty anchor")
	}
	if at := strings.Index(raw, "@"); at > 0 {
		hash := strings.Index(raw[at+1:], "#")
		if hash > 0 {
			doc := raw[:at]
			var rev int
			_, err := fmt.Sscanf(raw[at+1:at+1+hash], "%d", &rev)
			eid := raw[at+1+hash+1:]
			if err == nil && rev > 0 && eid != "" {
				return pgstore.Anchor{Doc: doc, Revision: rev, EID: eid}, nil
			}
		}
	}
	var rev int
	err := s.db.QueryRow(ctx, `SELECT head_revision FROM pm_documents WHERE scope=$1 AND doc_id=$2`, s.scope, raw).Scan(&rev)
	if err != nil {
		return pgstore.Anchor{}, fmt.Errorf("resolve anchor %q: %w", raw, err)
	}
	return pgstore.Anchor{Doc: raw, Revision: rev, EID: "e1"}, nil
}

// Thread represents an imported agent session (M0 source + E hypergraph).
type Thread struct {
	ThreadID         string         `json:"thread_id"`
	SourceKind       string         `json:"source_kind"`
	SourceID         string         `json:"source_id"`
	SessionID        string         `json:"session_id"`
	Title            string         `json:"title"`
	Workspace        string         `json:"workspace"`
	SourcePath       string         `json:"source_path"`
	TurnCount        int            `json:"turn_count"`
	ArtifactCount    int            `json:"artifact_count"`
	SmashCallCount   int            `json:"smash_call_count,omitempty"`
	LastSmashOutcome string         `json:"last_smash_outcome,omitempty"`
	Favorite         bool           `json:"favorite"`
	StartedAt        time.Time      `json:"started_at"`
	UpdatedAt        time.Time      `json:"updated_at"`
	ImportedAt       time.Time      `json:"imported_at"`
	Summary          string         `json:"summary,omitempty"`
	AgentName        string         `json:"agent_name,omitempty"`
	Metadata         map[string]any `json:"metadata,omitempty"`
}

// ThreadPageOptions configures thread directory listing.
// When SummaryOnly is true, the SQL query avoids reading sm_threads.metadata entirely,
// returning concise Summary and AgentName columns instead of large JSONB payloads.
type ThreadPageOptions struct {
	SourceKind   string
	Query        string
	Limit        int
	Offset       int
	SummaryOnly  bool
	FavoriteOnly bool
}

// UpsertThread stores or updates thread metadata linked to M0 source_id and E session_id.
func (s *Store) UpsertThread(ctx context.Context, t Thread) error {
	metaBytes, _ := json.Marshal(t.Metadata)
	if len(metaBytes) == 0 {
		metaBytes = []byte("{}")
	}
	_, err := s.db.Exec(ctx, `INSERT INTO sm_threads
		(scope, thread_id, source_kind, source_id, session_id, title, workspace, source_path, turn_count, artifact_count, favorite, started_at, updated_at, imported_at, metadata)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,now(),$14)
		ON CONFLICT (scope, thread_id) DO UPDATE SET
			source_id=EXCLUDED.source_id, session_id=EXCLUDED.session_id,
			title=EXCLUDED.title, workspace=EXCLUDED.workspace, source_path=EXCLUDED.source_path,
			turn_count=EXCLUDED.turn_count, artifact_count=EXCLUDED.artifact_count,
			updated_at=EXCLUDED.updated_at, imported_at=now(), metadata=EXCLUDED.metadata`,
		s.scope, t.ThreadID, t.SourceKind, t.SourceID, t.SessionID, t.Title, t.Workspace, t.SourcePath,
		t.TurnCount, t.ArtifactCount, t.Favorite, nonZeroTime(t.StartedAt), nonZeroTime(t.UpdatedAt), metaBytes)
	if err != nil {
		return err
	}
	s.InvalidateStats()
	s.syncThreadAgentHits(ctx, t)
	return nil
}

// ListThreads lists imported threads filtered optionally by source_kind or keyword.
func (s *Store) ListThreads(ctx context.Context, sourceKind, query string, limit int) ([]Thread, error) {
	threads, _, err := s.ThreadPage(ctx, sourceKind, query, limit, 0)
	return threads, err
}

// ThreadPage returns a stable slice and the total matching the same filters (default full metadata).
func (s *Store) ThreadPage(ctx context.Context, sourceKind, query string, limit, offset int) ([]Thread, int, error) {
	return s.ThreadPageWithOpts(ctx, ThreadPageOptions{
		SourceKind: sourceKind,
		Query:      query,
		Limit:      limit,
		Offset:     offset,
	})
}

// ThreadPageWithOpts returns a paginated thread slice matching opts.
// In SummaryOnly mode, sm_threads.metadata is never referenced in SQL, eliminating TOAST detoasting
// and large JSON marshaling while preserving search, filtering, pagination, favorites, title formatting,
// and concise list summaries.
func (s *Store) ThreadPageWithOpts(ctx context.Context, opts ThreadPageOptions) ([]Thread, int, error) {
	limit := opts.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	offset := max(0, opts.Offset)
	qLike := ""
	if strings.TrimSpace(opts.Query) != "" {
		qLike = "%" + strings.TrimSpace(opts.Query) + "%"
	}
	const filter = ` FROM sm_threads t
		WHERE scope=$1
			AND EXISTS (SELECT 1 FROM pm_sources s WHERE s.scope=t.scope AND s.source_id=t.source_id AND NOT s.withdrawn)
			AND NOT EXISTS (
				SELECT 1 FROM sm_thread_sources ts
				JOIN pm_sources ws ON ws.scope=ts.scope AND ws.source_id=ts.source_id
				WHERE ts.scope=t.scope AND ts.thread_id=t.thread_id AND ts.session_id=t.session_id AND ws.withdrawn
			)
			AND ($2 = '' OR source_kind = $2)
			AND ($3 = '' OR title ILIKE $3 OR workspace ILIKE $3 OR thread_id ILIKE $3)
			AND ($4 = false OR t.favorite = true)`

	var rows pgx.Rows
	var err error
	artTbl, err := s.artifactReadTable(ctx)
	if err != nil {
		return nil, 0, err
	}
	if opts.SummaryOnly {
		rows, err = s.db.Query(ctx, `
			WITH matched AS (
				SELECT thread_id, source_kind, source_id, session_id, title, workspace, source_path,
					turn_count, artifact_count, favorite, started_at, updated_at, imported_at,
					COALESCE(list_summary, '') AS list_summary,
					COALESCE(agent_name, '') AS agent_name,
					count(*) OVER () AS total_cnt`+filter+`
				ORDER BY updated_at DESC, thread_id
				LIMIT $5 OFFSET $6
			)
			SELECT m.thread_id, m.source_kind, m.source_id, m.session_id, m.title, m.workspace, m.source_path,
				m.turn_count, m.artifact_count, m.favorite, m.started_at, m.updated_at, m.imported_at,
				m.list_summary, m.agent_name,
				COALESCE(fb.projection_id, '') AS fallback_proj_id,
				COALESCE(fb.body, '') AS fallback_body,
				m.total_cnt
			FROM matched m
			LEFT JOIN LATERAL (
				SELECT COALESCE(a.projection_id, '') AS projection_id, left(a.body, 280) AS body
				FROM `+artTbl+` a
				LEFT JOIN pm_projections p ON p.scope=a.scope AND p.projection_id=a.projection_id
				WHERE (btrim(COALESCE(m.title, '')) = '' OR length(btrim(m.title)) = 36 OR m.title LIKE 'src-%')
					AND m.session_id <> ''
					AND a.scope=$1 AND a.session_id=m.session_id
					AND COALESCE(p.is_meta, false) = false
					AND btrim(a.body) <> ''
				ORDER BY (a.kind = 'message') DESC, a.step_idx ASC, a.artifact_id ASC
				LIMIT 1
			) fb ON true
			ORDER BY m.updated_at DESC, m.thread_id`,
			s.scope, opts.SourceKind, qLike, opts.FavoriteOnly, limit, offset)
	} else {
		rows, err = s.db.Query(ctx, `
			WITH matched AS (
				SELECT thread_id, source_kind, source_id, session_id, title, workspace, source_path,
					turn_count, artifact_count, favorite, started_at, updated_at, imported_at, metadata,
					count(*) OVER () AS total_cnt`+filter+`
				ORDER BY updated_at DESC, thread_id
				LIMIT $5 OFFSET $6
			)
			SELECT m.thread_id, m.source_kind, m.source_id, m.session_id, m.title, m.workspace, m.source_path,
				m.turn_count, m.artifact_count, m.favorite, m.started_at, m.updated_at, m.imported_at, m.metadata,
				COALESCE(fb.projection_id, '') AS fallback_proj_id,
				COALESCE(fb.body, '') AS fallback_body,
				m.total_cnt
			FROM matched m
			LEFT JOIN LATERAL (
				SELECT COALESCE(a.projection_id, '') AS projection_id, left(a.body, 280) AS body
				FROM `+artTbl+` a
				LEFT JOIN pm_projections p ON p.scope=a.scope AND p.projection_id=a.projection_id
				WHERE (btrim(COALESCE(m.title, '')) = '' OR length(btrim(m.title)) = 36 OR m.title LIKE 'src-%')
					AND m.session_id <> ''
					AND a.scope=$1 AND a.session_id=m.session_id
					AND COALESCE(p.is_meta, false) = false
					AND btrim(a.body) <> ''
				ORDER BY (a.kind = 'message') DESC, a.step_idx ASC, a.artifact_id ASC
				LIMIT 1
			) fb ON true
			ORDER BY m.updated_at DESC, m.thread_id`,
			s.scope, opts.SourceKind, qLike, opts.FavoriteOnly, limit, offset)
	}
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var total int
	out := make([]Thread, 0, limit)
	var fbPIDs []string
	var fbBodies []string
	var gateIDs []string
	for rows.Next() {
		var t Thread
		var fbPID, fallbackBody string
		if opts.SummaryOnly {
			if err := rows.Scan(&t.ThreadID, &t.SourceKind, &t.SourceID, &t.SessionID, &t.Title, &t.Workspace,
				&t.SourcePath, &t.TurnCount, &t.ArtifactCount, &t.Favorite, &t.StartedAt, &t.UpdatedAt, &t.ImportedAt,
				&t.Summary, &t.AgentName, &fbPID, &fallbackBody, &total); err != nil {
				return nil, 0, err
			}
		} else {
			var meta []byte
			if err := rows.Scan(&t.ThreadID, &t.SourceKind, &t.SourceID, &t.SessionID, &t.Title, &t.Workspace,
				&t.SourcePath, &t.TurnCount, &t.ArtifactCount, &t.Favorite, &t.StartedAt, &t.UpdatedAt, &t.ImportedAt,
				&meta, &fbPID, &fallbackBody, &total); err != nil {
				return nil, 0, err
			}
			_ = json.Unmarshal(meta, &t.Metadata)
		}
		fbPIDs = append(fbPIDs, fbPID)
		fbBodies = append(fbBodies, fallbackBody)
		if fbPID != "" {
			gateIDs = append(gateIDs, fbPID)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	var allowed map[string]bool
	if len(gateIDs) > 0 {
		allowed, err = s.admittedProjections(ctx, gateIDs)
		if err != nil {
			return nil, 0, err
		}
	}
	for i := range out {
		fb := ""
		if fbPIDs[i] != "" && allowed[fbPIDs[i]] {
			fb = fbBodies[i]
		}
		agentName := out[i].AgentName
		if agentName == "" {
			agentName = AgentNameFromMetadata(out[i].Metadata)
		}
		out[i].Title = FormatSessionDisplayTitle(out[i].Title, out[i].Workspace, out[i].SourceKind, agentName, fb)
	}
	s.populateThreadSmashCounts(ctx, out)
	// An offset beyond the last match has no row carrying the window count.
	if len(out) == 0 && offset > 0 {
		err = s.db.QueryRow(ctx, "SELECT count(*)"+filter, s.scope, opts.SourceKind, qLike, opts.FavoriteOnly).Scan(&total)
	}
	return out, total, err
}

// ThreadSourceID is used only to choose the next immutable import version.
// The importer must still see that a withdrawn version exists.
func (s *Store) ThreadSourceID(ctx context.Context, id string) (string, error) {
	var source string
	err := s.db.QueryRow(ctx, "SELECT source_id FROM sm_threads WHERE scope=$1 AND thread_id=$2", s.scope, id).Scan(&source)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return source, err
}

// GetThread returns one thread plus its Layer-E session artifacts (ordered by step)
// verified inside a single REPEATABLE READ READ ONLY snapshot.
func (s *Store) GetThread(ctx context.Context, threadID string) (Thread, []pgstore.HGArtifact, error) {
	artTbl, err := s.artifactReadTable(ctx)
	if err != nil {
		return Thread{}, nil, err
	}
	hasReuse := artTbl == "pm_hg_artifacts_effective"

	tx, err := s.beginReadOnlySnapshot(ctx)
	if err != nil {
		return Thread{}, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	t, sessStats, err := s.verifyThreadSessionTx(ctx, tx, threadID, hasReuse)
	if err != nil {
		return Thread{}, nil, err
	}

	rows, err := tx.Query(ctx, `
		SELECT artifact_id, kind, step_idx, body, entities, COALESCE(projection_id, '')
		FROM `+artTbl+` WHERE scope=$1 AND session_id=$2
		ORDER BY step_idx ASC, artifact_id ASC`, s.scope, t.SessionID)
	if err != nil {
		return Thread{}, nil, err
	}
	arts := make([]pgstore.HGArtifact, 0, sessStats.totalSteps)
	var fallbackBody string
	for rows.Next() {
		var a pgstore.HGArtifact
		var kind string
		if err := rows.Scan(&a.ID, &kind, &a.Step, &a.Body, &a.Entities, &a.ProjectionID); err != nil {
			rows.Close()
			return Thread{}, nil, err
		}
		a.Kind = pgstore.HGKind(kind)
		if fallbackBody == "" && a.Kind == pgstore.HGMessage && strings.TrimSpace(a.Body) != "" {
			if !IsPureInlineSkill(a.Body, "") && !isNoiseBoilerplateMessage(a.Body) {
				fallbackBody = a.Body
			}
		}
		arts = append(arts, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Thread{}, nil, err
	}
	if fallbackBody == "" && len(arts) > 0 {
		fallbackBody = arts[0].Body
	}
	t.Title = FormatSessionDisplayTitle(t.Title, t.Workspace, t.SourceKind, AgentNameFromMetadata(t.Metadata), fallbackBody)
	s.populateSingleThreadSmashCountWithKnownSteps(ctx, tx, &t, sessStats.smashStepCount)
	return t, arts, nil
}

var ErrThreadWithheld = errors.New("conversation withheld because execution evidence could not be verified")

// The kernel limits gate calls to one page. Never return a partial decision
// on a gate error, and never treat a missing projection as verified.
//
// For large threads (>32 projections), depth-0 projections sharing a source_id have
// identical entryCitingEntries sets under GateEntryAware (all active head entries
// citing any projection of that source_id). We verify every depth-0 projection's
// source existence, non-withdrawal, byte bounds, and SHA-256 digest in memory from
// one batch read, then delegate one depth-0 representative per distinct source_id
// (plus every depth>0 child projection) to s.pg.Gate(GateEntryAware).
func (s *Store) admittedProjections(ctx context.Context, ids []string) (map[string]bool, error) {
	ok := make(map[string]bool, len(ids))
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, seen := ok[id]; seen || id == "" {
			continue
		}
		ok[id] = false
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return ok, nil
	}
	return s.admittedProjectionsFast(ctx, unique)
}

// ThreadStep is an enriched Layer-E / M0 conversation turn for rich GUI & TUI session previews.
type ThreadStep struct {
	ID            string        `json:"id"`
	Index         int           `json:"index,omitempty"`
	Step          int           `json:"step"`
	Role          string        `json:"role"` // user | assistant | tool_call | tool_return | system
	Kind          string        `json:"kind"` // message | tool_call | tool_return | checkpoint
	ToolName      string        `json:"tool_name,omitempty"`
	Body          string        `json:"body"`
	BodyTruncated bool          `json:"body_truncated,omitempty"`
	BodyBytes     int           `json:"body_bytes,omitempty"`
	BodyLines     int           `json:"body_lines,omitempty"`
	InlineSkills  []InlineSkill `json:"inline_skills,omitempty"`
	ProjectionID  string        `json:"projection_id,omitempty"`
	ByteStart     int           `json:"byte_start"`
	ByteEnd       int           `json:"byte_end"`
	Digest        string        `json:"digest,omitempty"`
}

// GetThreadSteps returns ordered, role-enriched conversation turns joined with M0 byte anchors.
func (s *Store) GetThreadSteps(ctx context.Context, threadID string) (Thread, []ThreadStep, error) {
	t, arts, err := s.GetThread(ctx, threadID)
	if err != nil {
		return Thread{}, nil, err
	}
	// Load M0 projection byte bounds, SHA-256 digests, and canonical prefixed bodies in one query.
	return s.threadSteps(ctx, t, arts)
}

// ThreadDetail uses the same verified artifacts for the raw and rendered views.
func (s *Store) ThreadDetail(ctx context.Context, id string) (Thread, []pgstore.HGArtifact, []ThreadStep, error) {
	t, arts, err := s.GetThread(ctx, id)
	if err != nil {
		return Thread{}, nil, nil, err
	}
	_, steps, err := s.threadSteps(ctx, t, arts)
	return t, arts, steps, err
}

func (s *Store) threadSteps(ctx context.Context, t Thread, arts []pgstore.HGArtifact) (Thread, []ThreadStep, error) {
	type projMeta struct {
		start  int
		end    int
		digest string
		body   string
	}
	projs := make(map[string]projMeta, len(arts))
	projIDs := make([]string, 0, len(arts))
	seenPID := make(map[string]struct{}, len(arts))
	for _, a := range arts {
		if a.ProjectionID == "" {
			continue
		}
		if _, dup := seenPID[a.ProjectionID]; dup {
			continue
		}
		seenPID[a.ProjectionID] = struct{}{}
		projIDs = append(projIDs, a.ProjectionID)
	}
	if len(projIDs) > 0 {
		projTbl, err := s.projectionReadTable(ctx)
		if err != nil {
			return Thread{}, nil, err
		}
		// Look up by primary key (scope, projection_id) instead of scanning pm_projections by source_id.
		prows, err := s.db.Query(ctx, `
			SELECT projection_id, byte_start, byte_end, encode(digest, 'hex'), body
			FROM `+projTbl+`
			WHERE scope=$1 AND projection_id = ANY($2)`, s.scope, projIDs)
		if err != nil {
			return Thread{}, nil, err
		}
		defer prows.Close()
		for prows.Next() {
			var pid string
			var pm projMeta
			if err := prows.Scan(&pid, &pm.start, &pm.end, &pm.digest, &pm.body); err != nil {
				return Thread{}, nil, err
			}
			projs[pid] = pm
		}
		if err := prows.Err(); err != nil {
			return Thread{}, nil, err
		}
	}

	steps := make([]ThreadStep, 0, len(arts))
	for _, a := range arts {
		pm := projs[a.ProjectionID]
		role := inferStepRole(string(a.Kind), pm.body, a.Step)
		body := strings.TrimSpace(a.Body)
		toolName := ""
		var inlineSkills []InlineSkill
		if role == "tool_call" {
			if sp := strings.IndexByte(body, ' '); sp > 0 {
				toolName = body[:sp]
			} else {
				toolName = body
			}
		} else if role != "tool_return" {
			if skills, rem := ParseInlineSkills(body, pm.body); len(skills) > 0 {
				inlineSkills = skills
				if rem == "" {
					role = "tool_call"
					toolName = "skill"
				} else {
					body = rem
				}
			}
		}
		shortDig := pm.digest
		if len(shortDig) > 8 {
			shortDig = shortDig[:8]
		}
		steps = append(steps, ThreadStep{
			ID:           a.ID,
			Step:         a.Step,
			Role:         role,
			Kind:         string(a.Kind),
			ToolName:     toolName,
			Body:         body,
			InlineSkills: inlineSkills,
			ProjectionID: a.ProjectionID,
			ByteStart:    pm.start,
			ByteEnd:      pm.end,
			Digest:       shortDig,
		})
	}
	return t, steps, nil
}

func inferStepRole(kind, projBody string, step int) string {
	// Importers write canonical M0 lines prefixed with "[<role> step=<n>] ..."
	if strings.HasPrefix(projBody, "[") {
		if end := strings.IndexByte(projBody, ']'); end > 1 && end < 48 {
			tag := projBody[1:end]
			if sp := strings.IndexByte(tag, ' '); sp > 0 {
				tag = tag[:sp]
			}
			switch tag {
			case "user", "assistant", "tool_call", "tool_return", "system":
				return tag
			}
		}
	}
	switch kind {
	case string(pgstore.HGToolCall):
		return "tool_call"
	case string(pgstore.HGToolReturn):
		return "tool_return"
	case string(pgstore.HGCheckpoint):
		return "system"
	default:
		if trimmed := strings.TrimSpace(projBody); strings.HasPrefix(trimmed, "{") {
			var raw struct {
				Type    string `json:"type"`
				Message struct {
					Role string `json:"role"`
				} `json:"message"`
			}
			if json.Unmarshal([]byte(trimmed), &raw) == nil {
				switch raw.Type {
				case "compaction", "branch_summary":
					return "system"
				case "custom_message":
					return "user"
				case "message":
					switch raw.Message.Role {
					case "assistant":
						return "assistant"
					case "user", "custom", "hookMessage", "bashExecution":
						return "user"
					case "toolResult", "tool":
						return "tool_return"
					case "system":
						return "system"
					}
				}
			}
		}
		if step%2 == 1 {
			return "user"
		}
		return "assistant"
	}
}

// SyncCursor tracks incremental file import progress.
type SyncCursor struct {
	SourceKind  string
	SourceKey   string
	MtimeNs     int64
	ByteSize    int64
	ContentHash string
	StepCursor  int
}

func (s *Store) GetSyncCursor(ctx context.Context, sourceKind, sourceKey string) (SyncCursor, bool, error) {
	var c SyncCursor
	c.SourceKind, c.SourceKey = sourceKind, sourceKey
	err := s.db.QueryRow(ctx, `SELECT mtime_ns, byte_size, content_hash, step_cursor
		FROM sm_sync_cursors WHERE scope=$1 AND source_kind=$2 AND source_key=$3`,
		s.scope, sourceKind, sourceKey).Scan(&c.MtimeNs, &c.ByteSize, &c.ContentHash, &c.StepCursor)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, false, nil
	}
	return c, err == nil, err
}

func (s *Store) PutSyncCursor(ctx context.Context, c SyncCursor) error {
	_, err := s.db.Exec(ctx, `INSERT INTO sm_sync_cursors (scope, source_kind, source_key, mtime_ns, byte_size, content_hash, step_cursor, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,now())
		ON CONFLICT (scope, source_kind, source_key) DO UPDATE SET
			mtime_ns=EXCLUDED.mtime_ns, byte_size=EXCLUDED.byte_size,
			content_hash=EXCLUDED.content_hash, step_cursor=EXCLUDED.step_cursor, updated_at=now()`,
		s.scope, c.SourceKind, c.SourceKey, c.MtimeNs, c.ByteSize, c.ContentHash, c.StepCursor)
	return err
}

// WorkingMemory represents one daily Working Memory briefing.
type WorkingMemory struct {
	DayKey    string    `json:"day_key"`
	Content   string    `json:"content"`
	Source    string    `json:"source"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (s *Store) GetWorkingMemory(ctx context.Context, dayKey string) (WorkingMemory, error) {
	if dayKey == "" {
		dayKey = time.Now().Format("2006-01-02")
	}
	var wm WorkingMemory
	wm.DayKey = dayKey
	err := s.db.QueryRow(ctx, `SELECT content, source, updated_at FROM sm_working_memory WHERE scope=$1 AND day_key=$2`, s.scope, dayKey).
		Scan(&wm.Content, &wm.Source, &wm.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		// Fall back to latest available day if today is empty.
		err2 := s.db.QueryRow(ctx, `SELECT day_key, content, source, updated_at FROM sm_working_memory WHERE scope=$1 ORDER BY day_key DESC LIMIT 1`, s.scope).
			Scan(&wm.DayKey, &wm.Content, &wm.Source, &wm.UpdatedAt)
		if errors.Is(err2, pgx.ErrNoRows) {
			return WorkingMemory{
				DayKey:  dayKey,
				Content: "# Working Memory\n\nNo briefing recorded yet. Import agent sessions or add memories to populate today's focus.",
				Source:  "default",
			}, nil
		}
		return wm, err2
	}
	return wm, err
}

func (s *Store) PutWorkingMemory(ctx context.Context, dayKey, content, source string) (WorkingMemory, error) {
	if dayKey == "" {
		dayKey = time.Now().Format("2006-01-02")
	}
	if source == "" {
		source = "manual"
	}
	var wm WorkingMemory
	wm.DayKey, wm.Content, wm.Source = dayKey, content, source
	err := s.db.QueryRow(ctx, `INSERT INTO sm_working_memory (scope, day_key, content, source, updated_at)
		VALUES ($1,$2,$3,$4,now())
		ON CONFLICT (scope, day_key) DO UPDATE SET content=EXCLUDED.content, source=EXCLUDED.source, updated_at=now()
		RETURNING updated_at`, s.scope, dayKey, content, source).Scan(&wm.UpdatedAt)
	if err == nil {
		s.InvalidateStats()
	}
	return wm, err
}

// Job tracks background import and LLM tasks.
type Job struct {
	JobID     string    `json:"job_id"`
	Kind      string    `json:"kind"`
	Status    string    `json:"status"`
	Target    string    `json:"target"`
	Summary   string    `json:"summary"`
	ErrorText string    `json:"error_text,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (s *Store) RecordJob(ctx context.Context, j Job) error {
	if j.JobID == "" {
		j.JobID = NewID("job")
	}
	_, err := s.db.Exec(ctx, `INSERT INTO sm_jobs (job_id, scope, kind, status, target, summary, error_text, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,now(),now())
		ON CONFLICT (job_id) DO UPDATE SET status=EXCLUDED.status, summary=EXCLUDED.summary, error_text=EXCLUDED.error_text, updated_at=now()`,
		j.JobID, s.scope, j.Kind, j.Status, j.Target, j.Summary, j.ErrorText)
	return err
}

func (s *Store) ListJobs(ctx context.Context, limit int) ([]Job, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	rows, err := s.db.Query(ctx, `SELECT job_id, kind, status, target, summary, error_text, created_at, updated_at
		FROM sm_jobs WHERE scope=$1 ORDER BY created_at DESC LIMIT $2`, s.scope, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		var j Job
		if err := rows.Scan(&j.JobID, &j.Kind, &j.Status, &j.Target, &j.Summary, &j.ErrorText, &j.CreatedAt, &j.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// ProjectionMeta describes an M0 projection's byte coordinates, SHA-256 hex digest, and raw slice body.
type ProjectionMeta struct {
	ProjectionID string `json:"projection_id"`
	SourceID     string `json:"source_id"`
	ByteStart    int    `json:"byte_start"`
	ByteEnd      int    `json:"byte_end"`
	DigestHex    string `json:"digest_hex"`
	Body         string `json:"body"`
}

// ThreadHasCheckpoints reports whether sessionID has at least one verified compaction checkpoint in Layer E.
func (s *Store) ThreadHasCheckpoints(ctx context.Context, sessionID string) (bool, error) {
	if sessionID == "" {
		return false, nil
	}
	var exists bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pm_hg_checkpoints WHERE scope=$1 AND session_id=$2)`,
		s.scope, sessionID).Scan(&exists)
	return exists, err
}

// ThreadProjections returns M0 projection metadata indexed by projection_id for sourceID.
func (s *Store) ThreadProjections(ctx context.Context, sourceID string) (map[string]ProjectionMeta, error) {
	out := map[string]ProjectionMeta{}
	if sourceID == "" {
		return out, nil
	}
	projTbl, err := s.projectionReadTable(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, `
		SELECT projection_id, source_id, byte_start, byte_end, encode(digest, 'hex'), body
		FROM `+projTbl+`
		WHERE scope=$1 AND source_id=$2`, s.scope, sourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var pm ProjectionMeta
		if err := rows.Scan(&pm.ProjectionID, &pm.SourceID, &pm.ByteStart, &pm.ByteEnd, &pm.DigestHex, &pm.Body); err != nil {
			return nil, err
		}
		out[pm.ProjectionID] = pm
	}
	return out, rows.Err()
}

// ThreadFnEdges returns paired tool_call -> tool_return edges for sessionID.
func (s *Store) ThreadFnEdges(ctx context.Context, sessionID string) ([]pgstore.FnEdge, error) {
	if sessionID == "" {
		return nil, nil
	}
	rows, err := s.db.Query(ctx, `SELECT call_id, return_id FROM pm_hg_fn_edges WHERE scope=$1 AND session_id=$2 ORDER BY call_id`,
		s.scope, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pgstore.FnEdge
	for rows.Next() {
		var fe pgstore.FnEdge
		if err := rows.Scan(&fe.CallID, &fe.ReturnID); err != nil {
			return nil, err
		}
		out = append(out, fe)
	}
	return out, rows.Err()
}

// Proposal is a reviewable LLM suggestion (memory or link) anchored to M0/E before admission to D.
type Proposal struct {
	ProposalID   string     `json:"proposal_id"`
	Kind         string     `json:"kind"`
	Status       string     `json:"status"`
	Title        string     `json:"title"`
	Body         string     `json:"body"`
	UnitType     string     `json:"unit_type"`
	Labels       []string   `json:"labels"`
	ProjectionID string     `json:"projection_id,omitempty"`
	Manifest     []string   `json:"manifest,omitempty"`
	ThreadID     string     `json:"thread_id,omitempty"`
	LinkSrc      string     `json:"link_src,omitempty"`
	LinkKind     string     `json:"link_kind,omitempty"`
	LinkDst      string     `json:"link_dst,omitempty"`
	ResultDoc    string     `json:"result_doc,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	ResolvedAt   *time.Time `json:"resolved_at,omitempty"`
}

func (s *Store) AddProposal(ctx context.Context, p Proposal) (Proposal, error) {
	if p.ProposalID == "" {
		p.ProposalID = NewID("prop")
	}
	if p.Status == "" {
		p.Status = "pending"
	}
	if p.UnitType == "" {
		p.UnitType = "insight"
	}
	p.Labels = normalizeLabels(p.Labels)
	p.Manifest = dedupNonEmpty(p.Manifest)
	if p.ProjectionID == "" && len(p.Manifest) > 0 {
		p.ProjectionID = p.Manifest[0]
	}
	if p.ProjectionID != "" && len(p.Manifest) == 0 {
		p.Manifest = []string{p.ProjectionID}
	}
	err := s.db.QueryRow(ctx, `INSERT INTO sm_proposals
		(proposal_id, scope, kind, status, title, body, unit_type, labels, projection_id, manifest, thread_id, link_src, link_kind, link_dst)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
		RETURNING created_at`,
		p.ProposalID, s.scope, p.Kind, p.Status, p.Title, p.Body, p.UnitType, p.Labels,
		p.ProjectionID, p.Manifest, p.ThreadID, p.LinkSrc, p.LinkKind, p.LinkDst).Scan(&p.CreatedAt)
	if err == nil {
		s.InvalidateStats()
	}
	return p, err
}

func (s *Store) ListProposals(ctx context.Context, status string, limit int) ([]Proposal, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := s.db.Query(ctx, `SELECT proposal_id, kind, status, title, body, unit_type, labels, projection_id, COALESCE(manifest,'{}'), thread_id, link_src, link_kind, link_dst, COALESCE(result_doc,''), created_at, resolved_at
		FROM sm_proposals WHERE scope=$1 AND ($2='' OR status=$2) ORDER BY created_at DESC LIMIT $3`, s.scope, status, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Proposal
	for rows.Next() {
		var p Proposal
		if err := rows.Scan(&p.ProposalID, &p.Kind, &p.Status, &p.Title, &p.Body, &p.UnitType, &p.Labels,
			&p.ProjectionID, &p.Manifest, &p.ThreadID, &p.LinkSrc, &p.LinkKind, &p.LinkDst, &p.ResultDoc, &p.CreatedAt, &p.ResolvedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ResolveProposal atomically transitions a pending proposal once (approved or rejected).
// Concurrent or repeated approvals/rejections return ErrProposalAlreadyResolved and never create duplicate memories.
func (s *Store) ResolveProposal(ctx context.Context, proposalID string, approve bool) (Proposal, *Memory, error) {
	var p Proposal
	err := s.db.QueryRow(ctx, `UPDATE sm_proposals
		SET status = 'resolving'
		WHERE scope=$1 AND proposal_id=$2 AND status='pending'
		RETURNING proposal_id, kind, status, title, body, unit_type, labels, projection_id, COALESCE(manifest,'{}'), thread_id, link_src, link_kind, link_dst, COALESCE(result_doc,''), created_at`,
		s.scope, proposalID).Scan(
		&p.ProposalID, &p.Kind, &p.Status, &p.Title, &p.Body, &p.UnitType, &p.Labels,
		&p.ProjectionID, &p.Manifest, &p.ThreadID, &p.LinkSrc, &p.LinkKind, &p.LinkDst, &p.ResultDoc, &p.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		// Distinguish not-found vs already-resolved conflict.
		var curStatus string
		if err2 := s.db.QueryRow(ctx, `SELECT status FROM sm_proposals WHERE scope=$1 AND proposal_id=$2`, s.scope, proposalID).Scan(&curStatus); err2 == nil {
			return Proposal{}, nil, fmt.Errorf("%w (current status: %s)", ErrProposalAlreadyResolved, curStatus)
		}
		return Proposal{}, nil, pgx.ErrNoRows
	}
	if err != nil {
		return Proposal{}, nil, err
	}

	revertPending := func() {
		_, _ = s.db.Exec(ctx, `UPDATE sm_proposals SET status='pending' WHERE scope=$1 AND proposal_id=$2 AND status='resolving'`, s.scope, proposalID)
	}

	var created *Memory
	newStatus := "rejected"
	resultDoc := ""
	if approve {
		newStatus = "approved"
		if p.Kind == "link" && p.LinkSrc != "" && p.LinkDst != "" && p.LinkKind != "" {
			m, err := s.LinkMemories(ctx, p.LinkSrc, p.LinkKind, p.LinkDst)
			if err != nil {
				revertPending()
				return p, nil, err
			}
			created = &m
			resultDoc = m.Doc
		} else {
			m, err := s.AddMemory(ctx, AddMemoryInput{
				Title:        p.Title,
				Body:         p.Body,
				UnitType:     p.UnitType,
				Labels:       p.Labels,
				Origin:       "llm_distill",
				ThreadID:     p.ThreadID,
				ProjectionID: p.ProjectionID,
				Manifest:     p.Manifest,
			})
			if err != nil {
				revertPending()
				return p, nil, err
			}
			created = &m
			resultDoc = m.Doc
		}
	}
	now := time.Now()
	_, err = s.db.Exec(ctx, `UPDATE sm_proposals SET status=$3, result_doc=$4, resolved_at=$5 WHERE scope=$1 AND proposal_id=$2`,
		s.scope, proposalID, newStatus, resultDoc, now)
	if err == nil {
		s.InvalidateStats()
	}
	p.Status = newStatus
	p.ResultDoc = resultDoc
	p.ResolvedAt = &now
	return p, created, err
}

// APIAuditEntry records an HTTP or MCP request for the Desktop API Inspector.
type APIAuditEntry struct {
	ID         int64     `json:"id"`
	Transport  string    `json:"transport"`
	Method     string    `json:"method"`
	Path       string    `json:"path"`
	StatusCode int       `json:"status_code"`
	DurationMs float64   `json:"duration_ms"`
	CreatedAt  time.Time `json:"created_at"`
}

func (s *Store) RecordAudit(ctx context.Context, e APIAuditEntry) {
	// Single-statement CTE keeps the audit ring bounded to the latest 500 entries while
	// consuming exactly one PostgreSQL transaction ID (xid8) per recorded request.
	_, _ = s.db.Exec(ctx, `
		WITH ins AS (
			INSERT INTO sm_api_audit (scope, transport, method, path, status_code, duration_ms)
			VALUES ($1,$2,$3,$4,$5,$6)
			RETURNING id
		), pruned AS (
			DELETE FROM sm_api_audit WHERE id < (SELECT id - 500 FROM ins)
		)
		SELECT id FROM ins`,
		s.scope, e.Transport, e.Method, e.Path, e.StatusCode, e.DurationMs)
}

func (s *Store) ListAudit(ctx context.Context, limit int) ([]APIAuditEntry, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.Query(ctx, `SELECT id, transport, method, path, status_code, duration_ms, created_at FROM sm_api_audit ORDER BY id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []APIAuditEntry
	for rows.Next() {
		var e APIAuditEntry
		if err := rows.Scan(&e.ID, &e.Transport, &e.Method, &e.Path, &e.StatusCode, &e.DurationMs, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// GuardCheckRequest runs SMASH/core/guard deterministic tool-boundary write verification against live Layer-D state.
type GuardCheckRequest struct {
	Tools     map[string]guard.Mode `json:"tools"`
	IdentArgs []string              `json:"ident_args,omitempty"`
	Calls     []guard.Call          `json:"calls"`
	Kind      guard.Kind            `json:"kind,omitempty"`
	Policy    guard.Policy          `json:"policy,omitempty"`
}

// GuardCheckResponse wraps SMASH guard.Verdict plus active withhold notices from live Layer-D records.
type GuardCheckResponse struct {
	Allowed  bool           `json:"allowed"`
	Blocks   []guard.Block  `json:"blocks"`
	Notices  []guard.Notice `json:"notices"`
	Withheld []string       `json:"withheld_records"`
	Checked  int            `json:"records_checked"`
}

// Graph and guard must see the same typed links on current Diary revisions.
func (s *Store) forEachDiaryLink(ctx context.Context, visit func(src, kind string, dst pgstore.Anchor)) error {
	return s.forEachDiaryLinkWithRunner(ctx, s.db, visit)
}

func (s *Store) forEachDiaryLinkWithRunner(ctx context.Context, q queryRunner, visit func(src, kind string, dst pgstore.Anchor)) error {
	if q == nil {
		q = s.db
	}
	rows, err := q.Query(ctx, `
		SELECT l.doc_id, l.kind, l.dst_doc, l.dst_revision, l.dst_eid
		FROM pm_links l
		JOIN pm_documents d ON d.scope=l.scope AND d.doc_id=l.doc_id AND d.head_revision=l.revision
		WHERE l.scope=$1
		ORDER BY l.doc_id ASC, l.src_eid ASC, l.kind ASC, l.dst_doc ASC, l.dst_revision ASC, l.dst_eid ASC`, s.scope)
	if err != nil {
		return err
	}
	var src, kind string
	var dst pgstore.Anchor
	_, err = pgx.ForEachRow(rows, []any{&src, &kind, &dst.Doc, &dst.Revision, &dst.EID}, func() error {
		visit(src, kind, dst)
		return nil
	})
	return err
}

// EvaluateWriteGuard projects live Layer-D active entries + typed links into SMASH/core/guard and evaluates tool calls.
// All active entries, evidence proofs, and dependency links are read inside a single REPEATABLE READ snapshot.
func (s *Store) EvaluateWriteGuard(ctx context.Context, req GuardCheckRequest) (GuardCheckResponse, error) {
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return GuardCheckResponse{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	type activeEntryRow struct {
		anchor pgstore.Anchor
		body   string
	}
	rows, err := tx.Query(ctx, `
		SELECT d.doc_id, d.head_revision, e.eid, e.body
		FROM pm_documents d
		JOIN pm_entries e ON e.scope=d.scope AND e.doc_id=d.doc_id AND e.revision=d.head_revision
		WHERE d.scope=$1 AND e.status='active'
		ORDER BY d.doc_id ASC, e.eid ASC`, s.scope)
	if err != nil {
		return GuardCheckResponse{}, err
	}
	var entries []activeEntryRow
	var anchors []pgstore.Anchor
	for rows.Next() {
		var row activeEntryRow
		if err := rows.Scan(&row.anchor.Doc, &row.anchor.Revision, &row.anchor.EID, &row.body); err != nil {
			rows.Close()
			return GuardCheckResponse{}, err
		}
		entries = append(entries, row)
		anchors = append(anchors, row.anchor)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return GuardCheckResponse{}, err
	}

	reasons, err := s.headEntryReasonsBatch(ctx, tx, anchors)
	if err != nil {
		return GuardCheckResponse{}, err
	}

	var gs guard.Store
	gs.Records = make([]guard.Record, len(entries))
	for i, row := range entries {
		reason, ok := reasons[row.anchor]
		gs.Records[i] = guard.Record{
			ID:    row.anchor.Doc,
			Text:  row.body,
			Valid: ok && reason == "",
		}
	}

	if err := s.forEachDiaryLinkWithRunner(ctx, tx, func(src, kind string, dst pgstore.Anchor) {
		gs.Links = append(gs.Links, guard.Link{Source: src, Kind: kind, Target: dst.Doc})
	}); err != nil {
		return GuardCheckResponse{}, err
	}

	if err := tx.Rollback(ctx); err != nil && err != pgx.ErrTxClosed {
		return GuardCheckResponse{}, err
	}

	kind := req.Kind
	if kind == "" {
		kind = guard.Task
	}
	tools := req.Tools
	if len(tools) == 0 {
		tools = map[string]guard.Mode{}
		for _, c := range req.Calls {
			tools[c.Tool] = guard.Write
		}
	}
	cfg := guard.Config{
		Kind:      kind,
		Tools:     tools,
		IdentArgs: req.IdentArgs,
		Policy:    req.Policy,
	}
	verdict := guard.Evaluate(gs, cfg, req.Calls)
	notices := guard.NoticesFor(gs, tools)
	wmap := guard.Withheld(gs)
	wids := make([]string, 0, len(wmap))
	for id := range wmap {
		wids = append(wids, id)
	}
	sort.Strings(wids)
	return GuardCheckResponse{
		Allowed:  !verdict.Blocked,
		Blocks:   verdict.Blocks,
		Notices:  notices,
		Withheld: wids,
		Checked:  len(gs.Records),
	}, nil
}

// SHA256Hex returns the lowercase hex SHA-256 digest of b.
func SHA256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func firstLine(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	runes := []rune(s)
	if len(runes) > maxLen {
		return string(runes[:maxLen-1]) + "…"
	}
	return s
}

func normalizeLabels(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, l := range in {
		l = strings.TrimSpace(strings.ToLower(l))
		if l != "" && !seen[l] {
			seen[l] = true
			out = append(out, l)
		}
	}
	if out == nil {
		return []string{}
	}
	return out
}

func dedupNonEmpty(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	if out == nil {
		return []string{}
	}
	return out
}

func containsString(ss []string, target string) bool {
	for _, s := range ss {
		if s == target {
			return true
		}
	}
	return false
}

func nonZeroTime(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now()
	}
	return t
}
