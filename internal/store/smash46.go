package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/buildsense-ai/pledge-mem/core/knowledge"
	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/jackc/pgx/v5"
)

const (
	defaultM0SearchLimit       = 20
	defaultM0ExcerptBytes      = 320
	defaultBacktraceByteBudget = 24576
	defaultMaxDelegationDepth  = 4
	defaultDeltaSpineBudget    = 3200
)

// M0SearchRequest configures keyset-paginated M0 projection search with pre-LIMIT
// gating over is_meta, branch_state, and ExcludeSourceID.
type M0SearchRequest struct {
	Query           string `json:"query,omitempty"`
	Workspace       string `json:"workspace,omitempty"`
	AllWorkspaces   bool   `json:"all_workspaces,omitempty"`
	FromSeq         int64  `json:"from_seq,omitempty"`
	ToSeq           int64  `json:"to_seq,omitempty"`
	Limit           int    `json:"limit,omitempty"`
	Cursor          string `json:"cursor,omitempty"`
	IncludeMeta     bool   `json:"include_meta,omitempty"`
	IncludeInactive bool   `json:"include_inactive,omitempty"`
	ExcludeSourceID string `json:"exclude_source_id,omitempty"`
	DisclosureMode  string `json:"disclosure_mode,omitempty"` // "excerpt" (default) | "verbatim"
	ExcerptBytes    int    `json:"excerpt_bytes,omitempty"`    // default 320
}

// M0SearchResult holds one page of M0 hits plus a scope-bound PagedSearchReceipt.
type M0SearchResult struct {
	Hits           []pgstore.ProjectionHit      `json:"hits"`
	NextCursor     string                       `json:"next_cursor,omitempty"`
	DisclosureMode string                       `json:"disclosure_mode"`
	Receipt        knowledge.PagedSearchReceipt `json:"receipt"`
}

// SearchM0Paged performs keyset-paginated M0 projection search (FTS when Query is non-empty,
// append-order timeline otherwise) with pre-LIMIT Visible_T, is_meta, branch_state, and
// ExcludeSourceID gating, separating ReadExcerpt from ReadVerbatim disclosure accounting.
func (s *Store) SearchM0Paged(ctx context.Context, req M0SearchRequest) (M0SearchResult, error) {
	mode := strings.ToLower(strings.TrimSpace(req.DisclosureMode))
	if mode == "" {
		mode = "excerpt"
	}
	if mode != "excerpt" && mode != "verbatim" {
		return M0SearchResult{}, fmt.Errorf("invalid disclosure_mode %q (want excerpt or verbatim)", req.DisclosureMode)
	}
	excerptBytes := req.ExcerptBytes
	if excerptBytes <= 0 {
		excerptBytes = defaultM0ExcerptBytes
	}
	limit := req.Limit
	if limit <= 0 {
		limit = defaultM0SearchLimit
	}
	if limit > 1000 {
		limit = 1000
	}

	opts := pgstore.ProjectionFilterOpts{
		IncludeMeta:     req.IncludeMeta,
		IncludeInactive: req.IncludeInactive,
		ExcludeSourceID: strings.TrimSpace(req.ExcludeSourceID),
	}
	query := strings.TrimSpace(req.Query)
	wsFilter := ""
	if !req.AllWorkspaces {
		wsFilter = NormalizeWorkspacePath(req.Workspace)
	}
	var allowedSources map[string]bool
	if wsFilter != "" {
		allowedSources = map[string]bool{}
		// Map only the currently active session's head and prefix sources to its active workspace;
		// superseded historical versions from another workspace must NEVER bleed into wsFilter.
		tRows, err := s.db.Query(ctx, `
			SELECT source_id, workspace FROM sm_threads WHERE scope=$1 AND workspace <> ''
			UNION
			SELECT ts.source_id, COALESCE(NULLIF(ts.workspace, ''), t.workspace)
			FROM sm_thread_sources ts
			JOIN sm_threads t ON t.scope = ts.scope AND t.thread_id = ts.thread_id AND t.session_id = ts.session_id
			WHERE ts.scope = $1 AND COALESCE(NULLIF(ts.workspace, ''), t.workspace) <> ''`, s.scope)
		if err != nil {
			return M0SearchResult{}, err
		}
		for tRows.Next() {
			var srcID, ws string
			if err := tRows.Scan(&srcID, &ws); err != nil {
				tRows.Close()
				return M0SearchResult{}, err
			}
			if MatchesWorkspace(ws, wsFilter) {
				allowedSources[srcID] = true
			}
		}
		tRows.Close()
		if err := tRows.Err(); err != nil {
			return M0SearchResult{}, err
		}
	}

	var (
		matchedHits []pgstore.ProjectionHit
		nextCursor  string
	)
	if wsFilter == "" {
		var (
			page pgstore.ProjectionPage
			err  error
		)
		if query != "" {
			page, err = s.pg.SearchProjectionsFTSWithOpts(ctx, s.scope, query, limit, req.Cursor, pgstore.FilterBeforeLimit, opts)
		} else {
			page, err = s.pg.ScanProjectionsTimelineWithOpts(ctx, s.scope, req.FromSeq, req.ToSeq, limit, req.Cursor, opts)
		}
		if err != nil {
			return M0SearchResult{}, err
		}
		matchedHits = page.Hits
		nextCursor = page.Next
	} else if len(allowedSources) > 0 {
		batchSize := max(limit*3, 30)
		if batchSize > 500 {
			batchSize = 500
		}
		cur := req.Cursor
		for len(matchedHits) < limit {
			var (
				page pgstore.ProjectionPage
				err  error
			)
			if query != "" {
				page, err = s.pg.SearchProjectionsFTSWithOpts(ctx, s.scope, query, batchSize, cur, pgstore.FilterBeforeLimit, opts)
			} else {
				page, err = s.pg.ScanProjectionsTimelineWithOpts(ctx, s.scope, req.FromSeq, req.ToSeq, batchSize, cur, opts)
			}
			if err != nil {
				return M0SearchResult{}, err
			}
			for _, h := range page.Hits {
				if !allowedSources[h.SourceID] {
					continue
				}
				matchedHits = append(matchedHits, h)
				if len(matchedHits) >= limit {
					break
				}
			}
			nextCursor = page.Next
			if page.Next == "" || len(page.Hits) == 0 {
				break
			}
			cur = page.Next
		}
	}

	hits := make([]pgstore.ProjectionHit, len(matchedHits))
	authTurns := make([]int, len(matchedHits))
	turnBatch := make(map[int]int, len(matchedHits))
	deliveredVerbatim := make([]int, 0, len(matchedHits))
	deliveredExcerpt := make([]int, 0, len(matchedHits))

	var maxSeq int64
	for i, h := range matchedHits {
		if h.Seq > maxSeq {
			maxSeq = h.Seq
		}
		if mode == "excerpt" {
			h.Body = truncateUTF8Bytes(h.Body, excerptBytes)
			deliveredExcerpt = append(deliveredExcerpt, int(h.Seq))
		} else {
			deliveredVerbatim = append(deliveredVerbatim, int(h.Seq))
		}
		hits[i] = h
		seqInt := int(h.Seq)
		authTurns[i] = seqInt
		turnBatch[seqInt] = 0
	}

	queryDigest := SHA256Hex([]byte(fmt.Sprintf("%s\x00%s\x00%d\x00%d\x00%t\x00%t\x00%s",
		query, wsFilter, req.FromSeq, req.ToSeq, opts.IncludeMeta, opts.IncludeInactive, opts.ExcludeSourceID)))
	snapshotRev := fmt.Sprintf("%s@seq:%d", s.scope, maxSeq)

	// When a continuation cursor is present or we resumed past page 0, the full scope total is not
	// enumerated in this page response; mark ExactTotalKnown false so receipts stay truthful.
	exactTotalKnown := req.Cursor == "" && nextCursor == ""
	pageOffset := 0
	if req.Cursor != "" {
		pageOffset = 1
	}
	receipt := knowledge.BuildPagedSearchReceipt(knowledge.PagedSearchReceiptInput{
		SnapshotRevision:       snapshotRev,
		ScopeRole:              s.scope,
		PredicateMode:          mode,
		QueryDigest:            queryDigest,
		AuthorizedMatchTurns:   authTurns,
		TurnBatch:              turnBatch,
		DeliveredVerbatimTurns: deliveredVerbatim,
		DeliveredExcerptTurns:  deliveredExcerpt,
		PageOffset:             pageOffset,
		PageLimit:              limit,
		ExactTotalKnown:        exactTotalKnown,
	})
	if nextCursor != "" {
		receipt.NextCursor = nextCursor
		receipt.Completeness = "paginated"
	}

	return M0SearchResult{
		Hits:           hits,
		NextCursor:     nextCursor,
		DisclosureMode: mode,
		Receipt:        receipt,
	}, nil
}

// ClosureSQLRequest wraps a single read-only SQL query executed over v_visible_m0 / v_active_d.
type ClosureSQLRequest struct {
	SQL string `json:"sql"`
}

// ClosureSQLResult holds rows returned from ExecReadOnlyClosureSQL.
type ClosureSQLResult struct {
	Rows     []map[string]any `json:"rows"`
	RowCount int              `json:"row_count"`
}

// QueryClosureSQL executes a validated read-only SELECT query over SMASH's least-privilege
// closure-gated views (v_visible_m0, v_active_d) as smash_closure_reader.
func (s *Store) QueryClosureSQL(ctx context.Context, sqlQuery string) (ClosureSQLResult, error) {
	if err := knowledge.ValidateReadOnlyClosureSQL(sqlQuery, []string{"v_active_d", "v_visible_m0"}); err != nil {
		return ClosureSQLResult{}, fmt.Errorf("%w: %v", pgstore.ErrUnsafeClosureSQL, err)
	}
	rows, err := s.pg.ExecReadOnlyClosureSQL(ctx, s.scope, sqlQuery)
	if err != nil {
		return ClosureSQLResult{}, err
	}
	if rows == nil {
		rows = []map[string]any{}
	}
	return ClosureSQLResult{
		Rows:     rows,
		RowCount: len(rows),
	}, nil
}

// BacktraceRequest configures hierarchical subagent backtracing across pm_hg_delegations.
type BacktraceRequest struct {
	SessionID          string   `json:"session_id"`
	OutputArtifactID   string   `json:"output_artifact_id"`
	QueryEntities      []string `json:"query_entities,omitempty"`
	ByteBudget         int      `json:"byte_budget,omitempty"`          // default 24576
	MaxDelegationDepth int      `json:"max_delegation_depth,omitempty"` // default 4
}

// BacktraceResult wraps pgstore.HierarchicalBacktraceResult with explicit byte budget accounting.
type BacktraceResult struct {
	Hierarchical pgstore.HierarchicalBacktraceResult `json:"hierarchical"`
	UsedBytes    int                                 `json:"used_bytes"`
	BudgetBytes  int                                 `json:"budget_bytes"`
}

// BacktraceSession traces backward across a session and any delegated subagent sessions in
// pm_hg_delegations inside one REPEATABLE READ snapshot, failing closed on leaf drift or cycles.
func (s *Store) BacktraceSession(ctx context.Context, req BacktraceRequest) (BacktraceResult, error) {
	if strings.TrimSpace(req.SessionID) == "" || strings.TrimSpace(req.OutputArtifactID) == "" {
		return BacktraceResult{}, errors.New("session_id and output_artifact_id are required")
	}
	if req.MaxDelegationDepth < 0 {
		return BacktraceResult{}, errors.New("max_delegation_depth must be non-negative")
	}
	budget := req.ByteBudget
	if budget <= 0 {
		budget = defaultBacktraceByteBudget
	}
	depth := req.MaxDelegationDepth
	if depth == 0 {
		depth = defaultMaxDelegationDepth
	}
	res, err := s.pg.BacktraceHierarchical(ctx, s.scope, req.SessionID, req.OutputArtifactID, req.QueryEntities, budget, depth)
	if err != nil {
		return BacktraceResult{}, err
	}
	used := res.TotalBytes
	if used == 0 {
		for _, sa := range res.Selected {
			used += len(sa.Artifact.Body)
		}
	}
	return BacktraceResult{
		Hierarchical: res,
		UsedBytes:    used,
		BudgetBytes:  budget,
	}, nil
}

// RewoundContrastItem captures one provenance-verified fork contrast paired with its $0
// core/knowledge contrastive draft (always EntryStatusDraft).
type RewoundContrastItem struct {
	ForkStep       int                            `json:"fork_step"`
	InactiveEdgeID string                         `json:"inactive_edge_id"`
	ActiveEdgeID   string                         `json:"active_edge_id"`
	AddedVisIDs    []string                       `json:"added_vis_ids"`
	RemovedVisIDs  []string                       `json:"removed_vis_ids"`
	InactiveOutIDs []string                       `json:"inactive_out_ids"`
	ActiveOutIDs   []string                       `json:"active_out_ids"`
	Draft          knowledge.ContrastiveDraftResult `json:"draft"`
}

// ThreadRewoundContrasts resolves threadID to its Layer-E session ID, extracts provenance-verified
// rewound branch contrasts via pgstore.ExtractRewoundBranchContrasts, and builds $0
// knowledge.BuildContrastiveLearningDraft items anchored solely to the offered fork artifacts.
func (s *Store) ThreadRewoundContrasts(ctx context.Context, threadID string) ([]RewoundContrastItem, error) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return nil, errors.New("thread_id is required")
	}
	sessionID := threadID
	var resolved string
	var anyWithdrawn bool
	err := s.db.QueryRow(ctx, `
		SELECT t.session_id,
		       (s.withdrawn OR EXISTS (
		           SELECT 1 FROM sm_thread_sources ts
		           JOIN pm_sources ws ON ws.scope=ts.scope AND ws.source_id=ts.source_id
		           WHERE ts.scope=t.scope AND ts.thread_id=t.thread_id AND ts.session_id=t.session_id AND ws.withdrawn
		       )) AS any_withdrawn
		FROM sm_threads t
		JOIN pm_sources s ON s.scope=t.scope AND s.source_id=t.source_id
		WHERE t.scope=$1 AND (t.thread_id=$2 OR t.source_id=$2 OR 'M0:'||t.source_id=$2)`, s.scope, threadID).Scan(&resolved, &anyWithdrawn)
	if err == nil {
		if anyWithdrawn {
			return nil, ErrThreadWithheld
		}
		if resolved != "" {
			sessionID = resolved
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	// Fast-path: a rewound branch contrast requires at least one inactive hyperedge in this session.
	// Skipping ExtractRewoundBranchContrasts when none exist avoids loading millions of pm_hg_vis rows
	// on linear mega-sessions (e.g. Codex/Claude/Agy).
	var hasInactive bool
	if qerr := s.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pm_hg_hyperedges
			WHERE scope=$1 AND session_id=$2 AND branch_state='inactive'
		)`, s.scope, sessionID).Scan(&hasInactive); qerr == nil && !hasInactive {
		return []RewoundContrastItem{}, nil
	}

	contrasts, err := s.pg.ExtractRewoundBranchContrasts(ctx, s.scope, sessionID)
	if err != nil {
		return nil, err
	}
	if len(contrasts) == 0 {
		return []RewoundContrastItem{}, nil
	}

	// Collect edge steps, vis sets, and artifact metadata in batch for deterministic $0 drafting.
	edgeSet := map[string]bool{}
	artSet := map[string]bool{}
	for _, c := range contrasts {
		edgeSet[c.InactiveEdgeID] = true
		edgeSet[c.ActiveEdgeID] = true
		for _, id := range c.SharedVisIDs {
			artSet[id] = true
		}
		for _, id := range c.ActiveOnlyVisIDs {
			artSet[id] = true
		}
		for _, id := range c.InactiveOutIDs {
			artSet[id] = true
		}
		for _, id := range c.ActiveOutIDs {
			artSet[id] = true
		}
	}

	edgeSteps := map[string]int{}
	edgeVis := map[string][]string{}
	if len(edgeSet) > 0 {
		eids := sortedKeys(edgeSet)
		eRows, err := s.db.Query(ctx, `SELECT edge_id, step_idx FROM pm_hg_hyperedges WHERE scope=$1 AND session_id=$2 AND edge_id=ANY($3)`,
			s.scope, sessionID, eids)
		if err != nil {
			return nil, err
		}
		for eRows.Next() {
			var eid string
			var step int
			if err := eRows.Scan(&eid, &step); err != nil {
				eRows.Close()
				return nil, err
			}
			edgeSteps[eid] = step
		}
		eRows.Close()
		if err := eRows.Err(); err != nil {
			return nil, err
		}

		visMap, err := s.pg.HyperedgeVis(ctx, s.scope, sessionID, eids)
		if err != nil {
			return nil, err
		}
		for eid, aids := range visMap {
			edgeVis[eid] = aids
			for _, aid := range aids {
				artSet[aid] = true
			}
		}
	}

	type artSnap struct {
		body      string
		kind      string
		byteStart int
		byteEnd   int
		digestHex string
	}
	arts := map[string]artSnap{}
	if len(artSet) > 0 {
		artTbl, err := s.artifactReadTable(ctx)
		if err != nil {
			return nil, err
		}
		aRows, err := s.db.Query(ctx, `
			SELECT a.artifact_id, a.kind, a.body,
			       COALESCE(p.byte_start, 0), COALESCE(p.byte_end, 0), COALESCE(encode(p.digest, 'hex'), '')
			FROM `+artTbl+` a
			LEFT JOIN pm_projections p ON p.scope=a.scope AND p.projection_id=a.projection_id
			WHERE a.scope=$1 AND a.session_id=$2 AND a.artifact_id=ANY($3)`,
			s.scope, sessionID, sortedKeys(artSet))
		if err != nil {
			return nil, err
		}
		for aRows.Next() {
			var aid string
			var snap artSnap
			if err := aRows.Scan(&aid, &snap.kind, &snap.body, &snap.byteStart, &snap.byteEnd, &snap.digestHex); err != nil {
				aRows.Close()
				return nil, err
			}
			arts[aid] = snap
		}
		aRows.Close()
		if err := aRows.Err(); err != nil {
			return nil, err
		}
	}

	safeSess := "sess-" + SHA256Hex([]byte(s.scope+"\x00"+sessionID))[:20]
	dayKey := knowledge.DayKey{
		Scope: knowledge.Scope{
			PrincipalID:    "usr-smashmem",
			AgentSubjectID: "agt-smashmem",
			MemoryScopeID:  "scp-" + SHA256Hex([]byte(s.scope))[:16],
		},
		Date:     time.Now().UTC().Format("2006-01-02"),
		Timezone: "UTC",
	}

	makeAnchor := func(aid string) (knowledge.Anchor, knowledge.OfferedSource) {
		snap := arts[aid]
		streamID := "art-" + SHA256Hex([]byte(sessionID+"\x00"+aid))[:20]
		contentHash := snap.digestHex
		if len(contentHash) != 64 {
			contentHash = SHA256Hex([]byte(snap.body))
		}
		byteLen := snap.byteEnd - snap.byteStart
		if byteLen <= 0 {
			byteLen = len(snap.body)
		}
		if byteLen <= 0 {
			byteLen = 1
		}
		anc := knowledge.Anchor{
			Kind:       knowledge.AnchorKindSessionResult,
			SessionID:  safeSess,
			StreamID:   streamID,
			Revision:   "rev-" + contentHash[:16],
			ByteOffset: int64(max(0, snap.byteStart)),
			ByteLength: int64(byteLen),
		}
		off := knowledge.OfferedSource{
			Anchor:      anc,
			Role:        knowledge.SourceRoleOrganic,
			ContentHash: "sha256:" + contentHash,
		}
		return anc, off
	}

	items := make([]RewoundContrastItem, 0, len(contrasts))
	for _, c := range contrasts {
		actVisSet := map[string]bool{}
		for _, vid := range edgeVis[c.ActiveEdgeID] {
			actVisSet[vid] = true
		}
		var removed []string
		seenRem := map[string]bool{}
		for _, vid := range edgeVis[c.InactiveEdgeID] {
			if !actVisSet[vid] && !seenRem[vid] {
				seenRem[vid] = true
				removed = append(removed, vid)
			}
		}
		sort.Strings(removed)
		added := append([]string(nil), c.ActiveOnlyVisIDs...)
		sort.Strings(added)

		forkStep := edgeSteps[c.InactiveEdgeID]
		if edgeSteps[c.ActiveEdgeID] > 0 && (forkStep == 0 || edgeSteps[c.ActiveEdgeID] < forkStep) {
			forkStep = edgeSteps[c.ActiveEdgeID]
		}

		var posAnchors, negAnchors []knowledge.Anchor
		var offered []knowledge.OfferedSource
		seenAnc := map[knowledge.Anchor]bool{}
		push := func(target *[]knowledge.Anchor, aid string) {
			anc, off := makeAnchor(aid)
			*target = append(*target, anc)
			if !seenAnc[anc] {
				seenAnc[anc] = true
				offered = append(offered, off)
			}
		}
		for _, aid := range c.ActiveOutIDs {
			push(&posAnchors, aid)
		}
		for _, aid := range c.InactiveOutIDs {
			push(&negAnchors, aid)
		}
		if len(posAnchors) == 0 && len(added) > 0 {
			push(&posAnchors, added[0])
		}
		if len(negAnchors) == 0 && len(removed) > 0 {
			push(&negAnchors, removed[0])
		}

		var conditions, omissions []string
		for _, aid := range added {
			conditions = append(conditions, fmt.Sprintf("visible:%s (%s)", aid, firstLine(arts[aid].body, 64)))
		}
		for _, aid := range removed {
			omissions = append(omissions, fmt.Sprintf("omitted:%s (%s)", aid, firstLine(arts[aid].body, 64)))
		}
		if len(conditions) == 0 && len(c.ActiveOutIDs) > 0 {
			conditions = append(conditions, fmt.Sprintf("active_branch_edge:%s output:%s", c.ActiveEdgeID, firstLine(arts[c.ActiveOutIDs[0]].body, 64)))
		}
		if len(omissions) == 0 && len(c.InactiveOutIDs) > 0 {
			omissions = append(omissions, fmt.Sprintf("rewound_branch_edge:%s output:%s", c.InactiveEdgeID, firstLine(arts[c.InactiveOutIDs[0]].body, 64)))
		}

		title := fmt.Sprintf("Fork step %d: active %s vs rewound %s", forkStep, c.ActiveEdgeID, c.InactiveEdgeID)
		summary := fmt.Sprintf("Rewound edge %s diverged from active edge %s across %d shared visible artifact(s) (+%d added, -%d removed).",
			c.InactiveEdgeID, c.ActiveEdgeID, len(c.SharedVisIDs), len(added), len(removed))

		draft, err := knowledge.BuildContrastiveLearningDraft(knowledge.ContrastiveDraftSpec{
			DayKey:          dayKey,
			Title:           title,
			Summary:         summary,
			Conditions:      conditions,
			Omissions:       omissions,
			PositiveAnchors: posAnchors,
			NegativeAnchors: negAnchors,
			Tags:            []string{"rewound_contrast", "fork"},
			Offered:         offered,
			GeneratedAt:     time.Now().UTC(),
			GeneratedBy:     "smashmem-contrast/1",
		})
		if err != nil {
			return nil, fmt.Errorf("build contrastive draft for %s vs %s: %w", c.InactiveEdgeID, c.ActiveEdgeID, err)
		}

		items = append(items, RewoundContrastItem{
			ForkStep:       forkStep,
			InactiveEdgeID: c.InactiveEdgeID,
			ActiveEdgeID:   c.ActiveEdgeID,
			AddedVisIDs:    added,
			RemovedVisIDs:  removed,
			InactiveOutIDs: c.InactiveOutIDs,
			ActiveOutIDs:   c.ActiveOutIDs,
			Draft:          draft,
		})
	}
	return items, nil
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
