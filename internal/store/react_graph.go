package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

// ReActNode represents one node in SMASH's intra-session ReAct execution
// hypergraph (Session Graph / Layer E) and its cleaned Memory Graph filter:
// business nodes (query, tool_call, turn_result, message), hyperedge junctions
// (hyperedge = h_m: Vis(m) -> Out(m)), and compaction checkpoints (checkpoint).
type ReActNode struct {
	ID              string   `json:"id"`
	ThreadID        string   `json:"thread_id,omitempty"`
	SessionTitle    string   `json:"session_title,omitempty"`
	Workspace       string   `json:"workspace,omitempty"`
	SourceKind      string   `json:"source_kind,omitempty"`
	ArtifactID      string   `json:"artifact_id,omitempty"`
	Kind            string   `json:"kind"` // query | hyperedge | tool_call | turn_result | message | checkpoint
	Step            int      `json:"step"`
	Title           string   `json:"title"`
	Subtitle        string   `json:"subtitle,omitempty"`
	Body            string   `json:"body,omitempty"`
	ToolName        string   `json:"tool_name,omitempty"`
	ProjectionID    string   `json:"projection_id,omitempty"`
	ByteStart       int      `json:"byte_start,omitempty"`
	ByteEnd         int      `json:"byte_end,omitempty"`
	Digest          string   `json:"digest,omitempty"`
	VisCount        int      `json:"vis_count,omitempty"`
	VisIDs          []string `json:"vis_ids,omitempty"`
	OutIDs          []string `json:"out_ids,omitempty"`
	CoveredCount    int      `json:"covered_count,omitempty"`
	BranchState     string   `json:"branch_state,omitempty"`
	IsMeta          bool     `json:"is_meta,omitempty"`
	ChildSessionID  string   `json:"child_session_id,omitempty"`
	Retained        bool     `json:"retained"`
	RetentionReason string   `json:"retention_reason,omitempty"`
	DiaryDocs       []string `json:"diary_docs,omitempty"`
}

// ReActEdge represents one directed relation in the ReAct execution hypergraph.
// Every node in Vis(m) connects into its LLM hyperedge H_m:
//   - submitted_input: newly arrived context for H_m
//   - context_input:   earlier prior context still visible in Vis(m)
//   - generated_output: H_m -> Out(m) (parallel sibling fan-out)
//   - function:        Tool Call -> Turn Result (F_E)
//   - consumes_checkpoint / history_anchor: compaction checkpoint links
//   - continues:       cross-session bridge inside the same workspace
//
// EffectiveVisCount returns the full |Vis(m)| cardinality even when VisIDs is bounded to a preview slice.
func (n ReActNode) EffectiveVisCount() int {
	if n.VisCount > len(n.VisIDs) {
		return n.VisCount
	}
	return len(n.VisIDs)
}

type ReActEdge struct {
	ID       string `json:"id"`
	ThreadID string `json:"thread_id,omitempty"`
	Source   string `json:"source"`
	Target   string `json:"target"`
	Kind     string `json:"kind"` // submitted_input | context_input | generated_output | function | consumes_checkpoint | history_anchor | continues
	Label    string `json:"label,omitempty"`
	Dashed   bool   `json:"dashed,omitempty"`
}

type ReActStats struct {
	Sessions    int `json:"sessions,omitempty"`
	Artifacts   int `json:"artifacts"`
	Retained    int `json:"retained"`
	Pruned      int `json:"pruned"`
	Hyperedges  int `json:"hyperedges"`
	FnEdges     int `json:"fn_edges"`
	Checkpoints int `json:"checkpoints"`
	DiaryPinned int `json:"diary_pinned"`
	Inactive    int `json:"inactive,omitempty"`
	Delegations int `json:"delegations,omitempty"`
}

// ReActGraph is a fail-closed SMASH Session Graph (ReAct execution hypergraph)
// or its filtered Memory Graph projection. When Merged is true, all recent
// visible sessions appear together on one unified canvas without pagination.
type ReActGraph struct {
	Mode          string      `json:"mode"` // "session" | "memory"
	Merged        bool        `json:"merged,omitempty"`
	Thread        Thread      `json:"thread"`
	Sessions      []Thread    `json:"sessions,omitempty"`
	TotalSteps    int         `json:"total_steps"`
	WindowStart   int         `json:"window_start"`
	WindowEnd     int         `json:"window_end"`
	HasMore       bool        `json:"has_more"`
	Nodes         []ReActNode `json:"nodes"`
	Edges         []ReActEdge `json:"edges"`
	Stats         ReActStats  `json:"stats"`
	RecentThreads []Thread    `json:"recent_threads,omitempty"`
}

var ErrSessionUnavailable = errors.New("session unavailable or source withdrawn")

func (s *Store) verifyFocusProjectionForSource(ctx context.Context, focusProjID, rawM0Source string) error {
	var pSrc string
	err := s.db.QueryRow(ctx, `
		SELECT p.source_id
		FROM pm_projections p
		JOIN pm_sources s ON s.scope=p.scope AND s.source_id=p.source_id
		WHERE p.scope=$1 AND p.projection_id=$2 AND NOT s.withdrawn`, s.scope, focusProjID).Scan(&pSrc)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrSessionUnavailable
		}
		return err
	}
	if rawM0Source != "" && pSrc != rawM0Source {
		return ErrSessionUnavailable
	}
	allowed, err := s.admittedProjections(ctx, []string{focusProjID})
	if err != nil {
		return err
	}
	if !allowed[focusProjID] {
		return ErrSessionUnavailable
	}
	return nil
}

func (s *Store) resolveDirectReActTarget(
	ctx context.Context,
	artTbl, projTbl, trimmedTarget, focusSess, rawM0Source string,
	isM0Target bool,
	focusProjID string,
) (Thread, bool, error) {
	candSess := focusSess
	candSrc := rawM0Source

	if isM0Target {
		var withdrawn bool
		if err := s.db.QueryRow(ctx, `
			SELECT withdrawn FROM pm_sources WHERE scope=$1 AND source_id=$2`,
			s.scope, rawM0Source).Scan(&withdrawn); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return Thread{}, false, ErrSessionUnavailable
			}
			return Thread{}, false, err
		}
		if withdrawn {
			return Thread{}, false, ErrSessionUnavailable
		}
		if focusProjID != "" {
			if err := s.verifyFocusProjectionForSource(ctx, focusProjID, rawM0Source); err != nil {
				return Thread{}, false, err
			}
		}
		_ = s.db.QueryRow(ctx, `
			SELECT a.session_id
			FROM `+artTbl+` a
			JOIN `+projTbl+` p ON p.scope=a.scope AND p.projection_id=a.projection_id
			WHERE a.scope=$1 AND p.source_id=$2
			ORDER BY a.step_idx ASC, a.artifact_id ASC
			LIMIT 1`, s.scope, rawM0Source).Scan(&candSess)
		if candSess == "" {
			// Verify existing projections on this standalone manual M0 source are admitted.
			rows, err := s.db.Query(ctx, `
				SELECT projection_id FROM pm_projections WHERE scope=$1 AND source_id=$2 LIMIT 64`,
				s.scope, rawM0Source)
			if err != nil {
				return Thread{}, false, err
			}
			var pids []string
			for rows.Next() {
				var pid string
				if err := rows.Scan(&pid); err != nil {
					rows.Close()
					return Thread{}, false, err
				}
				pids = append(pids, pid)
			}
			rows.Close()
			if len(pids) > 0 {
				allowed, err := s.admittedProjections(ctx, pids)
				if err != nil {
					return Thread{}, false, err
				}
				for _, pid := range pids {
					if !allowed[pid] {
						return Thread{}, false, ErrSessionUnavailable
					}
				}
			}
			return Thread{
				SourceID:   rawM0Source,
				SourceKind: inferSourceKindFromID(rawM0Source),
				Title:      rawM0Source,
			}, true, nil
		}
	} else if candSess == "" {
		candSess = trimmedTarget
	}

	var hasArts, hasWithdrawn bool
	if err := s.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pm_hg_artifacts WHERE scope=$1 AND session_id=$2
		),
		EXISTS (
			SELECT 1
			FROM `+artTbl+` a
			JOIN `+projTbl+` p ON p.scope=a.scope AND p.projection_id=a.projection_id
			JOIN pm_sources s ON s.scope=p.scope AND s.source_id=p.source_id
			WHERE a.scope=$1 AND a.session_id=$2 AND s.withdrawn
		)`, s.scope, candSess).Scan(&hasArts, &hasWithdrawn); err != nil {
		return Thread{}, false, err
	}
	if !hasArts || hasWithdrawn {
		return Thread{}, false, ErrSessionUnavailable
	}
	if candSrc == "" {
		_ = s.db.QueryRow(ctx, `
			SELECT p.source_id
			FROM `+artTbl+` a
			JOIN `+projTbl+` p ON p.scope=a.scope AND p.projection_id=a.projection_id
			JOIN pm_sources s ON s.scope=p.scope AND s.source_id=p.source_id
			WHERE a.scope=$1 AND a.session_id=$2 AND NOT s.withdrawn
			ORDER BY a.step_idx DESC, a.artifact_id DESC
			LIMIT 1`, s.scope, candSess).Scan(&candSrc)
	}
	srcKind := inferSourceKindFromID(candSrc)
	if srcKind == "source" {
		srcKind = ""
	}
	return Thread{
		ThreadID:   candSess,
		SessionID:  candSess,
		SourceID:   candSrc,
		SourceKind: srcKind,
		Title:      candSess,
	}, false, nil
}

func extractToolNameFromBody(body string) string {
	s := strings.TrimSpace(body)
	if s == "" {
		return "tool"
	}
	if i := strings.IndexAny(s, " \t\n{("); i > 0 {
		name := strings.TrimSpace(s[:i])
		if len(name) > 0 && len(name) <= 40 {
			return name
		}
	}
	return firstLine(s, 24)
}

func isUserRawProjection(rawBody string) bool {
	s := strings.TrimSpace(rawBody)
	if strings.HasPrefix(s, "[user ") || strings.HasPrefix(s, "[user]") {
		return true
	}
	if strings.HasPrefix(s, "{") {
		var env struct {
			Role    string `json:"role"`
			Type    string `json:"type"`
			Message struct {
				Role string `json:"role"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(s), &env) == nil {
			role := strings.ToLower(strings.TrimSpace(env.Role))
			if role == "" {
				role = strings.ToLower(strings.TrimSpace(env.Message.Role))
			}
			return role == "user"
		}
	}
	return false
}

func isReadOnlyToolCall(toolName, body string) bool {
	name := strings.ToLower(strings.TrimSpace(toolName))
	switch name {
	case "read", "read_file", "view_file", "ls", "list_dir", "find", "find_by_name", "glob", "grep", "grep_search", "rg", "skill_search", "skill_read", "vcc_recall":
		return true
	case "bash", "run_command", "shell":
		low := strings.ToLower(body)
		// Retain state-changing, test, build, or release shell actions; prune passive inspection commands.
		for _, keep := range []string{"go test", "go build", "go vet", "git commit", "git push", "git tag", "package-release", "gh release", "npm test", "pnpm test", "pytest", "rm ", "mv ", "cp "} {
			if strings.Contains(low, keep) {
				return false
			}
		}
		for _, ro := range []string{"ls ", "ls-", "git status", "git log", "git diff", "find ", "rg ", "cat ", "head ", "tail ", "ps aux", "lsof ", "which ", "curl -s"} {
			if strings.Contains(low, ro) {
				return true
			}
		}
	}
	return false
}

func isErrorTurnResult(body string) bool {
	low := strings.ToLower(body)
	for _, sig := range []string{"error:", "fail\t", "--- fail:", "panic:", "exception", "exit status", "command exited with code"} {
		if strings.Contains(low, sig) {
			return true
		}
	}
	return false
}

func isNoiseBoilerplateMessage(body string) bool {
	s := strings.TrimSpace(body)
	return strings.HasPrefix(s, "<inline_skills>") ||
		strings.HasPrefix(s, "<EXTREMELY_IMPORTANT>") ||
		strings.HasPrefix(s, "<system-reminder>")
}

// BuildReActGraph constructs the complete SMASH Session Graph (ReAct execution
// hypergraph with ALL Vis(m) -> H_m -> Out(m) hyperedges, Function edges, and
// Checkpoints) and computes Memory Graph retention flags (so Memory Graph is a
// true cleaned filter over Session Graph and Diary entries appear as projections).
func (s *Store) BuildReActGraph(ctx context.Context, threadID, mode string, offset, limit int) (ReActGraph, error) {
	return s.BuildReActGraphFocused(ctx, threadID, "", mode, offset, limit)
}

// BuildReActGraphFocused resolves threadID (a thread_id, session_id, source_id,
// M0:<source_id>, or E:<session_id>/<artifact_id>) into its fail-closed ReAct
// execution hypergraph, optionally centering the window on focusProjID or the
// target E:<session_id>/<artifact_id>. For a visible non-withdrawn M0:<source_id>
// that has zero Layer-E execution artifacts (e.g. a manual memory source), it
// returns TotalSteps=0 and nil error after verifying projection admission.
func (s *Store) BuildReActGraphFocused(ctx context.Context, threadID, focusProjID, mode string, offset, limit int) (ReActGraph, error) {
	if mode != "memory" {
		mode = "session"
	}
	if limit <= 0 {
		limit = 500
	}
	if limit > 5000 {
		limit = 5000
	}
	callerOffset := offset
	if offset < 0 {
		offset = 0
	}
	focusProjID = strings.TrimSpace(focusProjID)

	out := ReActGraph{Mode: mode}

	artTbl, err := s.artifactReadTable(ctx)
	if err != nil {
		return out, err
	}
	projTbl, err := s.projectionReadTable(ctx)
	if err != nil {
		return out, err
	}

	// Load recent visible sessions with execution artifacts for quick switching.
	recentRows, err := s.db.Query(ctx, `
		SELECT t.thread_id, t.source_kind, t.source_id, t.session_id, t.title, t.workspace,
		       t.turn_count, t.artifact_count, t.started_at, t.updated_at,
		       COALESCE(t.agent_name, '')
		FROM sm_threads t
		JOIN pm_sources s ON s.scope=t.scope AND s.source_id=t.source_id
		WHERE t.scope=$1 AND NOT s.withdrawn AND t.artifact_count > 0
		  AND NOT EXISTS (
		      SELECT 1 FROM sm_thread_sources ts
		      JOIN pm_sources ws ON ws.scope=ts.scope AND ws.source_id=ts.source_id
		      WHERE ts.scope=t.scope AND ts.thread_id=t.thread_id AND ts.session_id=t.session_id AND ws.withdrawn
		  )
		ORDER BY t.updated_at DESC, t.thread_id DESC
		LIMIT 18`, s.scope)
	if err != nil {
		return out, err
	}
	for recentRows.Next() {
		var th Thread
		var agentName string
		if err := recentRows.Scan(&th.ThreadID, &th.SourceKind, &th.SourceID, &th.SessionID,
			&th.Title, &th.Workspace, &th.TurnCount, &th.ArtifactCount, &th.StartedAt, &th.UpdatedAt, &agentName); err != nil {
			recentRows.Close()
			return out, err
		}
		th.Title = FormatSessionDisplayTitle(th.Title, th.Workspace, th.SourceKind, agentName, "")
		out.RecentThreads = append(out.RecentThreads, th)
	}
	recentRows.Close()

	trimmedTarget := strings.TrimSpace(threadID)
	focusSess, focusArt := executionKey(trimmedTarget)
	isM0Target := strings.HasPrefix(trimmedTarget, "M0:")
	rawM0Source := ""
	if isM0Target {
		rawM0Source = strings.TrimPrefix(trimmedTarget, "M0:")
		if rawM0Source == "" {
			return out, ErrSessionUnavailable
		}
	}

	// Resolve requested thread/session/source (or default to the latest visible session).
	if trimmedTarget == "" {
		if len(out.RecentThreads) == 0 {
			return out, nil
		}
		out.Thread = out.RecentThreads[0]
	} else {
		var agentName string
		lookupKey := trimmedTarget
		if focusSess != "" {
			lookupKey = focusSess
		}
		row := s.db.QueryRow(ctx, `
			SELECT t.thread_id, t.source_kind, t.source_id, t.session_id, t.title, t.workspace,
			       t.turn_count, t.artifact_count, t.started_at, t.updated_at,
			       COALESCE(t.agent_name, '')
			FROM sm_threads t
			JOIN pm_sources s ON s.scope=t.scope AND s.source_id=t.source_id
			WHERE t.scope=$1
			  AND (
			      ($4 = '' AND (t.thread_id=$2 OR t.source_id=$2 OR 'M0:'||t.source_id=$2 OR t.session_id=$2))
			      OR ($4 <> '' AND t.session_id=$3)
			  )
			  AND NOT s.withdrawn
			  AND NOT EXISTS (
			      SELECT 1 FROM sm_thread_sources ts
			      JOIN pm_sources ws ON ws.scope=ts.scope AND ws.source_id=ts.source_id
			      WHERE ts.scope=t.scope AND ts.thread_id=t.thread_id AND ts.session_id=t.session_id AND ws.withdrawn
			  )
			ORDER BY t.updated_at DESC, t.thread_id DESC
			LIMIT 1`, s.scope, lookupKey, focusSess, focusArt)
		err := row.Scan(&out.Thread.ThreadID, &out.Thread.SourceKind, &out.Thread.SourceID, &out.Thread.SessionID,
			&out.Thread.Title, &out.Thread.Workspace, &out.Thread.TurnCount, &out.Thread.ArtifactCount,
			&out.Thread.StartedAt, &out.Thread.UpdatedAt, &agentName)
		if errors.Is(err, pgx.ErrNoRows) {
			// Fallback 1: historical non-withdrawn versioned source/session in sm_thread_sources.
			histRow := s.db.QueryRow(ctx, `
				SELECT ts.thread_id,
				       COALESCE(t.source_kind, ''),
				       ts.source_id,
				       ts.session_id,
				       COALESCE(t.title, ''),
				       COALESCE(NULLIF(ts.workspace, ''), t.workspace, ''),
				       COALESCE(t.turn_count, 0),
				       COALESCE(t.artifact_count, 0),
				       COALESCE(t.started_at, ts.created_at),
				       COALESCE(t.updated_at, ts.created_at),
				       COALESCE(t.agent_name, '')
				FROM sm_thread_sources ts
				JOIN pm_sources s ON s.scope=ts.scope AND s.source_id=ts.source_id
				LEFT JOIN sm_threads t ON t.scope=ts.scope AND t.thread_id=ts.thread_id
				WHERE ts.scope=$1
				  AND (
				      ($4 = '' AND (ts.source_id=$2 OR 'M0:'||ts.source_id=$2 OR ts.session_id=$2))
				      OR ($4 <> '' AND ts.session_id=$3)
				  )
				  AND NOT s.withdrawn
				  AND (t.source_id IS NULL OR t.session_id <> ts.session_id OR EXISTS (
				      SELECT 1 FROM pm_sources hs
				      WHERE hs.scope=t.scope AND hs.source_id=t.source_id AND NOT hs.withdrawn
				  ))
				  AND NOT EXISTS (
				      SELECT 1 FROM sm_thread_sources ts2
				      JOIN pm_sources ws ON ws.scope=ts2.scope AND ws.source_id=ts2.source_id
				      WHERE ts2.scope=ts.scope AND ts2.thread_id=ts.thread_id AND ts2.session_id=ts.session_id AND ws.withdrawn
				  )
				ORDER BY ts.created_at DESC
				LIMIT 1`, s.scope, lookupKey, focusSess, focusArt)
			err = histRow.Scan(&out.Thread.ThreadID, &out.Thread.SourceKind, &out.Thread.SourceID, &out.Thread.SessionID,
				&out.Thread.Title, &out.Thread.Workspace, &out.Thread.TurnCount, &out.Thread.ArtifactCount,
				&out.Thread.StartedAt, &out.Thread.UpdatedAt, &agentName)
		}
		if errors.Is(err, pgx.ErrNoRows) {
			// Fallback 2: direct Layer-E session without sm_threads, OR standalone manual M0 source.
			resolved, emptyManual, ferr := s.resolveDirectReActTarget(ctx, artTbl, projTbl, trimmedTarget, focusSess, rawM0Source, isM0Target, focusProjID)
			if ferr != nil {
				return out, ferr
			}
			out.Thread = resolved
			if emptyManual {
				return out, nil
			}
			err = nil
		}
		if err != nil {
			return out, err
		}
		if out.Thread.SourceKind == "" && out.Thread.SourceID != "" {
			out.Thread.SourceKind = inferSourceKindFromID(out.Thread.SourceID)
		}
		out.Thread.Title = FormatSessionDisplayTitle(out.Thread.Title, out.Thread.Workspace, out.Thread.SourceKind, agentName, "")
	}

	sessID := out.Thread.SessionID
	if sessID == "" {
		if focusArt != "" {
			return out, ErrSessionUnavailable
		}
		return out, nil
	}

	_ = s.db.QueryRow(ctx, `SELECT COUNT(*) FROM pm_hg_artifacts WHERE scope=$1 AND session_id=$2`, s.scope, sessID).Scan(&out.TotalSteps)
	if out.TotalSteps == 0 {
		if focusArt != "" {
			return out, ErrSessionUnavailable
		}
		if focusProjID != "" {
			if err := s.verifyFocusProjectionForSource(ctx, focusProjID, rawM0Source); err != nil {
				return out, err
			}
		}
		return out, nil
	}

	// Verify target E:<session>/<artifact> or focusProjID exists, is admitted, and center window when needed.
	if focusArt != "" {
		var ord int
		var fpid string
		err := s.db.QueryRow(ctx, `
			SELECT ord, COALESCE(projection_id, '')
			FROM (
				SELECT artifact_id, projection_id,
				       (ROW_NUMBER() OVER (ORDER BY step_idx ASC, artifact_id ASC) - 1)::int AS ord
				FROM `+artTbl+`
				WHERE scope=$1 AND session_id=$2
			) ranked
			WHERE artifact_id=$3`, s.scope, sessID, focusArt).Scan(&ord, &fpid)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return out, ErrSessionUnavailable
			}
			return out, err
		}
		if fpid != "" {
			allowed, err := s.admittedProjections(ctx, []string{fpid})
			if err != nil {
				return out, err
			}
			if !allowed[fpid] {
				return out, ErrSessionUnavailable
			}
		}
		if callerOffset <= 0 && (ord < offset || ord >= offset+limit) {
			offset = max(0, min(ord-limit/2, max(0, out.TotalSteps-limit)))
		}
	} else if focusProjID != "" {
		if err := s.verifyFocusProjectionForSource(ctx, focusProjID, rawM0Source); err != nil {
			return out, err
		}
		var ord int
		err := s.db.QueryRow(ctx, `
			SELECT ord
			FROM (
				SELECT projection_id,
				       (ROW_NUMBER() OVER (ORDER BY step_idx ASC, artifact_id ASC) - 1)::int AS ord
				FROM `+artTbl+`
				WHERE scope=$1 AND session_id=$2
			) ranked
			WHERE projection_id=$3
			ORDER BY ord ASC
			LIMIT 1`, s.scope, sessID, focusProjID).Scan(&ord)
		if err == nil && callerOffset <= 0 && (ord < offset || ord >= offset+limit) {
			offset = max(0, min(ord-limit/2, max(0, out.TotalSteps-limit)))
		}
	} else if callerOffset < 0 && out.TotalSteps > limit {
		// Unfocused long-session lookup (e.g. View source on M0:<source_id> with offset=-1)
		// defaults to the latest conclusion window rather than turn-1 boilerplate.
		offset = out.TotalSteps - limit
	}

	if offset >= out.TotalSteps {
		offset = max(0, out.TotalSteps-limit)
	}

	// 1. Load windowed artifacts ordered chronologically with M0 projection anchors.
	type rawArt struct {
		id, kind, body, projID, projBody, digest, branchState string
		step, bStart, bEnd                                    int
		isMeta                                                bool
	}
	artRows, err := s.db.Query(ctx, `
		SELECT a.artifact_id, a.kind, a.step_idx, a.body,
		       COALESCE(a.projection_id, ''), COALESCE(p.body, ''),
		       COALESCE(p.byte_start, 0), COALESCE(p.byte_end, 0),
		       COALESCE(encode(p.digest, 'hex'), ''),
		       COALESCE(p.is_meta, false), COALESCE(p.branch_state, 'active')
		FROM `+artTbl+` a
		LEFT JOIN `+projTbl+` p ON p.scope=a.scope AND p.projection_id=a.projection_id
		WHERE a.scope=$1 AND a.session_id=$2
		ORDER BY a.step_idx ASC, a.artifact_id ASC
		OFFSET $3 LIMIT $4`, s.scope, sessID, offset, limit)
	if err != nil {
		return out, err
	}
	var arts []rawArt
	artByID := map[string]rawArt{}
	artOrder := map[string]int{}
	artIDs := make([]string, 0, limit)
	projIDs := make([]string, 0, limit)
	for artRows.Next() {
		var ra rawArt
		if err := artRows.Scan(&ra.id, &ra.kind, &ra.step, &ra.body, &ra.projID, &ra.projBody, &ra.bStart, &ra.bEnd, &ra.digest, &ra.isMeta, &ra.branchState); err != nil {
			artRows.Close()
			return out, err
		}
		artOrder[ra.id] = len(arts)
		artByID[ra.id] = ra
		artIDs = append(artIDs, ra.id)
		if ra.projID != "" {
			projIDs = append(projIDs, ra.projID)
		}
		arts = append(arts, ra)
	}
	artRows.Close()
	if len(arts) == 0 {
		return out, nil
	}
	if len(projIDs) > 0 {
		allowed, err := s.admittedProjections(ctx, projIDs)
		if err != nil {
			return out, err
		}
		for _, pid := range projIDs {
			if !allowed[pid] {
				return out, ErrSessionUnavailable
			}
		}
	}
	out.WindowStart = offset + 1
	out.WindowEnd = offset + len(arts)
	out.HasMore = out.WindowEnd < out.TotalSteps

	// Lookup active visible Diary documents projecting from these projections.
	diaryByProj := map[string][]string{}
	if len(projIDs) > 0 {
		dRows, err := s.db.Query(ctx, `
			SELECT DISTINCT em.projection_id, em.doc_id
			FROM pm_entry_manifest em
			JOIN pm_documents d ON d.scope=em.scope AND d.doc_id=em.doc_id AND d.head_revision=em.revision
			JOIN pm_entries e ON e.scope=em.scope AND e.doc_id=em.doc_id AND e.revision=em.revision AND e.eid=em.eid
			WHERE em.scope=$1 AND e.status='active' AND em.projection_id = ANY($2)
			  AND pm_entry_reason($1, e.doc_id, e.revision, e.eid) IS NULL
			ORDER BY em.doc_id ASC`, s.scope, projIDs)
		if err == nil {
			for dRows.Next() {
				var pid, doc string
				if dRows.Scan(&pid, &doc) == nil {
					diaryByProj[pid] = append(diaryByProj[pid], doc)
				}
			}
			dRows.Close()
		}
	}

	// 2. Load real hyperedges whose outputs fall in this window.
	type rawHyperedge struct {
		edgeID      string
		step        int
		branchState string
		vis         []string
		outs        []string
	}
	heRows, err := s.db.Query(ctx, `
		SELECT DISTINCT h.edge_id, h.step_idx, h.branch_state
		FROM pm_hg_hyperedges h
		JOIN pm_hg_out o ON o.scope=h.scope AND o.session_id=h.session_id AND o.edge_id=h.edge_id
		WHERE h.scope=$1 AND h.session_id=$2 AND o.artifact_id = ANY($3)
		ORDER BY h.step_idx ASC, h.edge_id ASC`, s.scope, sessID, artIDs)
	if err != nil {
		return out, err
	}
	var hyperedges []rawHyperedge
	heIndex := map[string]int{}
	heIDs := []string{}
	for heRows.Next() {
		var eid, bstate string
		var step int
		if err := heRows.Scan(&eid, &step, &bstate); err != nil {
			heRows.Close()
			return out, err
		}
		heIndex[eid] = len(hyperedges)
		heIDs = append(heIDs, eid)
		hyperedges = append(hyperedges, rawHyperedge{edgeID: eid, step: step, branchState: bstate})
	}
	heRows.Close()

	isOutputArt := map[string]bool{}
	artBranchState := map[string]string{}
	if len(heIDs) > 0 {
		oRows, err := s.db.Query(ctx, `
			SELECT edge_id, artifact_id FROM pm_hg_out
			WHERE scope=$1 AND session_id=$2 AND edge_id = ANY($3)
			ORDER BY artifact_id ASC`, s.scope, sessID, heIDs)
		if err == nil {
			for oRows.Next() {
				var eid, aid string
				if oRows.Scan(&eid, &aid) == nil {
					if idx, ok := heIndex[eid]; ok {
						hyperedges[idx].outs = append(hyperedges[idx].outs, aid)
						isOutputArt[aid] = true
						artBranchState[aid] = hyperedges[idx].branchState
					}
				}
			}
			oRows.Close()
		}
		if visMap, err := s.pg.HyperedgeVis(ctx, s.scope, sessID, heIDs); err == nil {
			for eid, aids := range visMap {
				if idx, ok := heIndex[eid]; ok {
					hyperedges[idx].vis = aids
				}
			}
		}
	}

	// 3. Load real Function edges (F_E: tool_call -> tool_return) in this window.
	type fnPair struct{ callID, retID string }
	var fnEdges []fnPair
	fnCallToRet := map[string]string{}
	fnRetToCall := map[string]string{}
	fnRows, err := s.db.Query(ctx, `
		SELECT call_id, return_id FROM pm_hg_fn_edges
		WHERE scope=$1 AND session_id=$2 AND call_id = ANY($3) AND return_id = ANY($3)
		ORDER BY call_id ASC, return_id ASC`, s.scope, sessID, artIDs)
	if err == nil {
		for fnRows.Next() {
			var cid, rid string
			if fnRows.Scan(&cid, &rid) == nil {
				fnEdges = append(fnEdges, fnPair{callID: cid, retID: rid})
				fnCallToRet[cid] = rid
				fnRetToCall[rid] = cid
			}
		}
		fnRows.Close()
	}

	// 4. Load real compaction checkpoints in or bordering this window.
	type rawCP struct {
		id, summaryID, lastRef, digest string
		step                           int
		frontier                       []string
	}
	var checkpoints []rawCP
	cpRows, err := s.db.Query(ctx, `
		SELECT cp.checkpoint_id, COALESCE(sa.step_idx, 0), cp.summary_artifact_id, cp.last_message_ref,
		       cp.frontier_refs, COALESCE(encode(cp.summary_sha256, 'hex'), '')
		FROM pm_hg_checkpoints cp
		LEFT JOIN pm_hg_artifacts sa ON sa.scope=cp.scope AND sa.session_id=cp.session_id AND sa.artifact_id=cp.summary_artifact_id
		WHERE cp.scope=$1 AND cp.session_id=$2
		  AND (cp.summary_artifact_id = ANY($3) OR cp.last_message_ref = ANY($3))
		ORDER BY COALESCE(sa.step_idx, 0) ASC, cp.checkpoint_id ASC`, s.scope, sessID, artIDs)
	if err == nil {
		for cpRows.Next() {
			var cp rawCP
			if cpRows.Scan(&cp.id, &cp.step, &cp.summaryID, &cp.lastRef, &cp.frontier, &cp.digest) == nil {
				checkpoints = append(checkpoints, cp)
			}
		}
		cpRows.Close()
	}

	// 4b. Load subagent delegations originating from this session within the window.
	type rawDel struct {
		parentCallID   string
		parentReturnID string
		childSessionID string
		childTermID    string
	}
	var delegations []rawDel
	childByCall := map[string]string{}
	childByReturn := map[string]string{}
	delRows, err := s.db.Query(ctx, `
		SELECT parent_call_id, parent_return_id, child_session_id, child_terminal_id
		FROM pm_hg_delegations
		WHERE scope=$1 AND parent_session_id=$2
		  AND (parent_call_id = ANY($3) OR parent_return_id = ANY($3))
		ORDER BY parent_call_id ASC, child_session_id ASC`, s.scope, sessID, artIDs)
	if err == nil {
		for delRows.Next() {
			var d rawDel
			if delRows.Scan(&d.parentCallID, &d.parentReturnID, &d.childSessionID, &d.childTermID) == nil {
				delegations = append(delegations, d)
				childByCall[d.parentCallID] = d.childSessionID
				childByReturn[d.parentReturnID] = d.childSessionID
			}
		}
		delRows.Close()
	}

	// Classify each artifact for the Memory Graph filter (Session Graph -> Memory Graph).
	retainedArt := map[string]bool{}
	retainReason := map[string]string{}
	effectiveBranch := func(ra rawArt) string {
		if ra.branchState == "inactive" || artBranchState[ra.id] == "inactive" {
			return "inactive"
		}
		return "active"
	}
	for _, ra := range arts {
		if ra.isMeta {
			retainedArt[ra.id] = false
			retainReason[ra.id] = "control_plane_meta"
			continue
		}
		if effectiveBranch(ra) == "inactive" {
			retainedArt[ra.id] = false
			retainReason[ra.id] = "rewound_branch"
			continue
		}
		docs := diaryByProj[ra.projID]
		if len(docs) > 0 {
			retainedArt[ra.id] = true
			retainReason[ra.id] = "diary_pinned"
			continue
		}
		switch ra.kind {
		case "summary", "checkpoint":
			retainedArt[ra.id] = true
			retainReason[ra.id] = "checkpoint"
		case "tool_call":
			tn := extractToolNameFromBody(ra.body)
			retID := fnCallToRet[ra.id]
			retErr := retID != "" && isErrorTurnResult(artByID[retID].body)
			if !isReadOnlyToolCall(tn, ra.body) || retErr {
				retainedArt[ra.id] = true
				retainReason[ra.id] = "action_evidence"
			} else {
				retainReason[ra.id] = "pruned_read_only"
			}
		case "tool_return":
			callID := fnRetToCall[ra.id]
			if isErrorTurnResult(ra.body) {
				retainedArt[ra.id] = true
				retainReason[ra.id] = "error_evidence"
				if callID != "" {
					if ca := artByID[callID]; !ca.isMeta && effectiveBranch(ca) == "active" {
						retainedArt[callID] = true
						retainReason[callID] = "error_evidence"
					}
				}
			} else if callID != "" && !isReadOnlyToolCall(extractToolNameFromBody(artByID[callID].body), artByID[callID].body) {
				retainedArt[ra.id] = true
				retainReason[ra.id] = "action_evidence"
			} else {
				retainReason[ra.id] = "pruned_read_only"
			}
		default:
			if IsPureInlineSkill(ra.body, ra.projBody) {
				retainReason[ra.id] = "pruned_read_only"
			} else if isNoiseBoilerplateMessage(ra.body) {
				retainReason[ra.id] = "pruned_boilerplate"
			} else if !isOutputArt[ra.id] || isUserRawProjection(ra.projBody) {
				retainedArt[ra.id] = true
				retainReason[ra.id] = "query"
			} else {
				retainedArt[ra.id] = true
				retainReason[ra.id] = "conclusion"
			}
		}
	}
	// Keep paired tool_call / tool_return consistent if either side was retained,
	// unless the peer is control-plane meta or on an inactive rewound branch.
	for _, fp := range fnEdges {
		ca := artByID[fp.callID]
		ra := artByID[fp.retID]
		if retainedArt[fp.callID] && !retainedArt[fp.retID] && !ra.isMeta && effectiveBranch(ra) == "active" {
			retainedArt[fp.retID] = true
			retainReason[fp.retID] = retainReason[fp.callID]
		} else if retainedArt[fp.retID] && !retainedArt[fp.callID] && !ca.isMeta && effectiveBranch(ca) == "active" {
			retainedArt[fp.callID] = true
			retainReason[fp.callID] = retainReason[fp.retID]
		}
	}

	// Build business nodes (always emit all nodes in the window with Retained flags so
	// Session shows the full graph and Memory can filter or ghost pruned nodes cleanly).
	nodeSet := map[string]bool{}
	for _, ra := range arts {
		kind := "message"
		title := "Message"
		toolName := ""
		subKindLabel := ra.kind
		switch ra.kind {
		case "tool_call":
			kind = "tool_call"
			toolName = extractToolNameFromBody(ra.body)
			title = toolName
		case "tool_return":
			kind = "turn_result"
			title = "Turn Result"
		case "summary", "checkpoint":
			kind = "checkpoint"
			title = "Summary"
		default:
			if IsPureInlineSkill(ra.body, ra.projBody) {
				kind = "tool_call"
				toolName = "skill"
				title = "skill"
				subKindLabel = "inline_skill"
			} else if !isOutputArt[ra.id] || isUserRawProjection(ra.projBody) {
				kind = "query"
				title = "Query"
			} else {
				kind = "message"
				title = "Message"
			}
		}
		docs := diaryByProj[ra.projID]
		if len(docs) > 0 {
			out.Stats.DiaryPinned++
		}
		if retainedArt[ra.id] {
			out.Stats.Retained++
		} else {
			out.Stats.Pruned++
		}
		bState := effectiveBranch(ra)
		childSess := childByCall[ra.id]
		if childSess == "" {
			childSess = childByReturn[ra.id]
		}
		nid := "A:" + ra.id
		nodeSet[nid] = true
		out.Nodes = append(out.Nodes, ReActNode{
			ID:              nid,
			ArtifactID:      ra.id,
			Kind:            kind,
			Step:            ra.step,
			Title:           title,
			Subtitle:        fmt.Sprintf("step %d · %s", ra.step, subKindLabel),
			Body:            strings.TrimSpace(ra.body),
			ToolName:        toolName,
			ProjectionID:    ra.projID,
			ByteStart:       ra.bStart,
			ByteEnd:         ra.bEnd,
			Digest:          ra.digest,
			BranchState:     bState,
			IsMeta:          ra.isMeta,
			ChildSessionID:  childSess,
			Retained:        retainedArt[ra.id],
			RetentionReason: retainReason[ra.id],
			DiaryDocs:       docs,
		})
	}
	out.Stats.Artifacts = len(arts)

	edgeSeq := 0
	edgeSeen := map[string]bool{}
	addEdge := func(src, dst, kind, label string, dashed bool) {
		if !nodeSet[src] || !nodeSet[dst] || src == dst {
			return
		}
		k := src + "->" + dst + ":" + kind
		if edgeSeen[k] {
			return
		}
		edgeSeen[k] = true
		edgeSeq++
		out.Edges = append(out.Edges, ReActEdge{
			ID:     fmt.Sprintf("re-%d", edgeSeq),
			Source: src,
			Target: dst,
			Kind:   kind,
			Label:  label,
			Dashed: dashed,
		})
	}

	// Build Function edges (F_E: Tool Call -> Turn Result).
	for _, fp := range fnEdges {
		addEdge("A:"+fp.callID, "A:"+fp.retID, "function", "Function", false)
	}
	out.Stats.FnEdges = len(fnEdges)

	// Build subagent delegation edges within/from this session.
	for _, d := range delegations {
		delNodeID := "DEL:" + d.childSessionID
		if !nodeSet[delNodeID] {
			nodeSet[delNodeID] = true
			step := 0
			if ca, ok := artByID[d.parentCallID]; ok {
				step = ca.step
			} else if ra, ok := artByID[d.parentReturnID]; ok {
				step = ra.step
			}
			out.Nodes = append(out.Nodes, ReActNode{
				ID:              delNodeID,
				ArtifactID:      d.childTermID,
				Kind:            "checkpoint",
				Step:            step,
				Title:           "Subagent",
				Subtitle:        d.childSessionID,
				ChildSessionID:  d.childSessionID,
				Retained:        true,
				RetentionReason: "delegation",
			})
		}
		addEdge("A:"+d.parentCallID, delNodeID, "delegation", "Subagent", true)
		addEdge(delNodeID, "A:"+d.parentReturnID, "delegation", "Return", true)
	}
	out.Stats.Delegations = len(delegations)

	// Build Checkpoint nodes & history anchors.
	cpBySummary := map[string]string{}
	for _, cp := range checkpoints {
		cpNodeID := "CP:" + cp.id
		nodeSet[cpNodeID] = true
		body := ""
		if sumArt, ok := artByID[cp.summaryID]; ok {
			body = strings.TrimSpace(sumArt.body)
		}
		out.Nodes = append(out.Nodes, ReActNode{
			ID:              cpNodeID,
			ArtifactID:      cp.summaryID,
			Kind:            "checkpoint",
			Step:            cp.step,
			Title:           "Checkpoint",
			Subtitle:        fmt.Sprintf("step %d · %d frontier refs", cp.step, len(cp.frontier)),
			Body:            body,
			Digest:          cp.digest,
			CoveredCount:    len(cp.frontier),
			Retained:        true,
			RetentionReason: "checkpoint",
		})
		if cp.summaryID != "" {
			cpBySummary[cp.summaryID] = cpNodeID
		}
		if cp.lastRef != "" && nodeSet["A:"+cp.lastRef] {
			addEdge("A:"+cp.lastRef, cpNodeID, "history_anchor", "history", true)
		}
	}
	out.Stats.Checkpoints = len(checkpoints)

	// Build LLM Hyperedge junctions H_m: Vis(m) -> Out(m).
	// On compact sessions (<= 64 artifacts in window), emit both newly arrived
	// "submitted_input" edges and carried-over "context_input" chords plus full VisIDs.
	// On larger windows (> 64 artifacts), omit O(N^2) carry-over chords and bound
	// VisIDs to the 16 most-recent inputs (recording exact cardinality in VisCount)
	// so wire size and frame rendering stay strictly O(N).
	compactLargeWindow := len(arts) > 64
	const maxPreviewVisIDs = 16
	seenInEarlierVis := map[string]bool{}
	seenInRetainedHE := map[string]bool{}
	prevAnyOut := ""
	prevRetainedOut := ""
	for idx, he := range hyperedges {
		hid := "H:" + he.edgeID
		nodeSet[hid] = true
		llmNum := idx + 1
		heRetained := false
		if he.branchState == "inactive" {
			out.Stats.Inactive++
		} else {
			for _, oid := range he.outs {
				if retainedArt[oid] {
					heRetained = true
					break
				}
			}
		}
		visPreview := he.vis
		if compactLargeWindow && len(visPreview) > maxPreviewVisIDs {
			visPreview = append([]string(nil), visPreview[len(visPreview)-maxPreviewVisIDs:]...)
		}
		out.Nodes = append(out.Nodes, ReActNode{
			ID:          hid,
			Kind:        "hyperedge",
			Step:        he.step,
			Title:       fmt.Sprintf("LLM %d", llmNum),
			Subtitle:    fmt.Sprintf("Vis(%d) → Out(%d)", len(he.vis), len(he.outs)),
			VisCount:    len(he.vis),
			VisIDs:      visPreview,
			OutIDs:      he.outs,
			BranchState: he.branchState,
			Retained:    heRetained,
			RetentionReason: func() string {
				if he.branchState == "inactive" {
					return "rewound_branch"
				}
				return ""
			}(),
		})

		visInWindow := make([]string, 0, len(he.vis))
		for _, vid := range he.vis {
			if nodeSet["A:"+vid] {
				visInWindow = append(visInWindow, vid)
			}
		}
		sort.Slice(visInWindow, func(i, j int) bool { return artOrder[visInWindow[i]] < artOrder[visInWindow[j]] })

		for _, vid := range visInWindow {
			if cpID, ok := cpBySummary[vid]; ok {
				addEdge(cpID, hid, "consumes_checkpoint", "summary", false)
				seenInEarlierVis[vid] = true
				if heRetained {
					seenInRetainedHE[vid] = true
				}
				continue
			}
			if !seenInEarlierVis[vid] {
				addEdge("A:"+vid, hid, "submitted_input", "", false)
			} else if !compactLargeWindow {
				addEdge("A:"+vid, hid, "context_input", "", false)
			} else if heRetained && retainedArt[vid] && !seenInRetainedHE[vid] {
				// First retained hyperedge consuming a retained input (e.g. a user query
				// whose initial read-only tool step was pruned in Memory mode).
				addEdge("A:"+vid, hid, "context_input", "", false)
			}
		}
		if compactLargeWindow {
			// Chain consecutive turns in O(1) edges per hyperedge so both Session and
			// Memory DAGs progress chronologically without O(N^2) carry-over chords.
			if prevAnyOut != "" && nodeSet["A:"+prevAnyOut] {
				addEdge("A:"+prevAnyOut, hid, "context_input", "", false)
			}
			if heRetained && prevRetainedOut != "" && prevRetainedOut != prevAnyOut && nodeSet["A:"+prevRetainedOut] {
				addEdge("A:"+prevRetainedOut, hid, "context_input", "", false)
			}
		}
		for _, vid := range visInWindow {
			seenInEarlierVis[vid] = true
			if heRetained {
				seenInRetainedHE[vid] = true
			}
		}

		// Fan out H_m to all parallel outputs Out(m) simultaneously (sibling isolation!).
		for _, oid := range he.outs {
			if nodeSet["A:"+oid] {
				addEdge(hid, "A:"+oid, "generated_output", "", false)
				prevAnyOut = oid
				if heRetained && retainedArt[oid] {
					prevRetainedOut = oid
				}
			}
		}
	}
	out.Stats.Hyperedges = len(hyperedges)
	out.Stats.Sessions = 1
	for i := range out.Nodes {
		out.Nodes[i].ThreadID = out.Thread.ThreadID
		out.Nodes[i].SessionTitle = out.Thread.Title
		out.Nodes[i].Workspace = out.Thread.Workspace
		out.Nodes[i].SourceKind = out.Thread.SourceKind
	}
	for i := range out.Edges {
		out.Edges[i].ThreadID = out.Thread.ThreadID
	}

	return out, nil
}

// BuildMergedReActGraph merges all visible sessions (up to maxSessions) into one
// unified ReAct execution hypergraph without pagination. Every node and edge retains
// its owning ThreadID so clicking any node or session can focus that session while
// softly dimming all other sessions in place.
func (s *Store) BuildMergedReActGraph(ctx context.Context, mode string, maxSessions, perSessionLimit int) (ReActGraph, error) {
	if mode != "memory" {
		mode = "session"
	}
	if maxSessions <= 0 {
		maxSessions = 10000
	}
	if maxSessions > 10000 {
		maxSessions = 10000
	}
	if perSessionLimit <= 0 {
		perSessionLimit = 12
	}
	if perSessionLimit > 60 {
		perSessionLimit = 60
	}

	out := ReActGraph{
		Mode:   mode,
		Merged: true,
	}

	fetchLimit := maxSessions
	if maxSessions < 10000 {
		fetchLimit = maxSessions + 1
	}
	rows, err := s.db.Query(ctx, `
		SELECT t.thread_id, t.source_kind, t.source_id, t.session_id, t.title, t.workspace,
		       t.turn_count, t.artifact_count, t.started_at, t.updated_at,
		       COALESCE(t.agent_name, '')
		FROM sm_threads t
		JOIN pm_sources s ON s.scope=t.scope AND s.source_id=t.source_id
		WHERE t.scope=$1 AND NOT s.withdrawn AND t.artifact_count > 0
		  AND NOT EXISTS (
		      SELECT 1 FROM sm_thread_sources ts
		      JOIN pm_sources ws ON ws.scope=ts.scope AND ws.source_id=ts.source_id
		      WHERE ts.scope=t.scope AND ts.thread_id=t.thread_id AND ts.session_id=t.session_id AND ws.withdrawn
		  )
		ORDER BY t.updated_at DESC, t.thread_id DESC
		LIMIT $2`, s.scope, fetchLimit)
	if err != nil {
		return out, err
	}
	var threads []Thread
	for rows.Next() {
		var th Thread
		var agentName string
		if err := rows.Scan(&th.ThreadID, &th.SourceKind, &th.SourceID, &th.SessionID,
			&th.Title, &th.Workspace, &th.TurnCount, &th.ArtifactCount, &th.StartedAt, &th.UpdatedAt, &agentName); err != nil {
			rows.Close()
			return out, err
		}
		th.Title = FormatSessionDisplayTitle(th.Title, th.Workspace, th.SourceKind, agentName, "")
		threads = append(threads, th)
	}
	rows.Close()
	if len(threads) == 0 {
		return out, nil
	}
	hasMore := false
	if len(threads) > maxSessions {
		hasMore = true
		threads = threads[:maxSessions]
	}
	out.HasMore = hasMore
	out.RecentThreads = threads
	out.Thread = threads[0]

	// Large multi-session galaxy (>24 sessions): use 4 batched SQL queries so
	// thousands of sessions load in ~150ms instead of N*10 sequential queries.
	if len(threads) > 24 {
		batched, err := s.buildMergedReActGraphBatched(ctx, mode, threads, perSessionLimit)
		batched.HasMore = hasMore
		return batched, err
	}

	edgeSeq := 0
	type sessAnchor struct {
		firstNodeID string
		lastNodeID  string
		workspace   string
	}
	prevByWorkspace := map[string]sessAnchor{}

	for si, th := range threads {
		sub, err := s.BuildReActGraph(ctx, th.ThreadID, mode, 0, perSessionLimit)
		if err != nil || len(sub.Nodes) == 0 {
			continue
		}
		prefix := fmt.Sprintf("S%d:", si)
		idMap := make(map[string]string, len(sub.Nodes))
		firstID, lastID := "", ""
		for _, nd := range sub.Nodes {
			newID := prefix + nd.ID
			idMap[nd.ID] = newID
			nd.ID = newID
			nd.ThreadID = th.ThreadID
			nd.SessionTitle = th.Title
			nd.Workspace = th.Workspace
			nd.SourceKind = th.SourceKind
			if nd.Kind != "hyperedge" {
				if firstID == "" {
					firstID = newID
				}
				lastID = newID
			}
			out.Nodes = append(out.Nodes, nd)
		}
		for _, e := range sub.Edges {
			src, ok1 := idMap[e.Source]
			dst, ok2 := idMap[e.Target]
			if !ok1 || !ok2 {
				continue
			}
			edgeSeq++
			e.ID = fmt.Sprintf("me-%d", edgeSeq)
			e.ThreadID = th.ThreadID
			e.Source = src
			e.Target = dst
			out.Edges = append(out.Edges, e)
		}
		out.Sessions = append(out.Sessions, th)
		out.Stats.Sessions++
		out.Stats.Artifacts += sub.Stats.Artifacts
		out.Stats.Retained += sub.Stats.Retained
		out.Stats.Pruned += sub.Stats.Pruned
		out.Stats.Hyperedges += sub.Stats.Hyperedges
		out.Stats.FnEdges += sub.Stats.FnEdges
		out.Stats.Checkpoints += sub.Stats.Checkpoints
		out.Stats.DiaryPinned += sub.Stats.DiaryPinned
		out.Stats.Inactive += sub.Stats.Inactive
		out.Stats.Delegations += sub.Stats.Delegations
		out.TotalSteps += sub.TotalSteps

		// Connect consecutive sessions sharing the same workspace with a subtle
		// cross-session bridge so project constellations stay cohesive.
		wsKey := workspaceClusterName(th.Workspace, th.SourceKind)
		if prev, ok := prevByWorkspace[wsKey]; ok && prev.firstNodeID != "" && lastID != "" {
			edgeSeq++
			out.Edges = append(out.Edges, ReActEdge{
				ID:     fmt.Sprintf("me-%d", edgeSeq),
				Source: lastID,
				Target: prev.firstNodeID,
				Kind:   "continues",
				Dashed: true,
			})
		}
		if firstID != "" && lastID != "" {
			prevByWorkspace[wsKey] = sessAnchor{firstNodeID: firstID, lastNodeID: lastID, workspace: wsKey}
		}
	}

	return out, nil
}

// buildMergedReActGraphBatched builds a unified orbital ReAct / Memory graph
// across hundreds or thousands of sessions in 3 batched SQL queries so there is
// no artificial 20/64 session cap while keeping latency under ~250ms.
func (s *Store) buildMergedReActGraphBatched(ctx context.Context, mode string, threads []Thread, perSessionLimit int) (ReActGraph, error) {
	recent := threads
	if len(recent) > 64 {
		recent = recent[:64]
	}
	out := ReActGraph{
		Mode:          mode,
		Merged:        true,
		Thread:        threads[0],
		RecentThreads: recent,
	}

	// Adapt per-session sample count to keep total canvas nodes crisp & fast
	// while still representing every single visible session.
	perSess := perSessionLimit
	switch {
	case len(threads) > 400:
		perSess = min(perSess, 3)
	case len(threads) > 120:
		perSess = min(perSess, 5)
	default:
		perSess = min(perSess, 8)
	}
	if perSess < 2 {
		perSess = 2
	}

	sessionIDs := make([]string, 0, len(threads))
	sessToThread := make(map[string]int, len(threads))
	for i, th := range threads {
		if th.SessionID == "" {
			continue
		}
		if _, dup := sessToThread[th.SessionID]; dup {
			continue
		}
		sessToThread[th.SessionID] = i
		sessionIDs = append(sessionIDs, th.SessionID)
	}
	if len(sessionIDs) == 0 {
		return out, nil
	}

	type sampledArt struct {
		sessID, artID, kind, body, projID, rawPrefix, branchState string
		step                                                      int
		isMeta                                                    bool
	}
	bySession := make(map[string][]sampledArt, len(sessionIDs))
	var allProjIDs []string
	var allArtIDs []string

	// 1. Sample earliest + latest non-meta artifacts per session in ONE query using (scope, session_id, step_idx DESC).
	artTblMulti, err := s.artifactReadTable(ctx)
	if err != nil {
		return out, err
	}
	projTblMulti, err := s.projectionReadTable(ctx)
	if err != nil {
		return out, err
	}
	arows, err := s.db.Query(ctx, `
		WITH sess AS (
			SELECT unnest($2::text[]) AS session_id
		),
		picked AS (
			SELECT s.session_id, a.artifact_id, a.kind, a.step_idx, left(a.body, 280) AS body,
				COALESCE(a.projection_id, '') AS projection_id
			FROM sess s
			JOIN LATERAL (
				(SELECT artifact_id, kind, step_idx, body, projection_id
				 FROM `+artTblMulti+`
				 WHERE scope=$1 AND session_id=s.session_id
				 ORDER BY step_idx ASC, artifact_id ASC
				 LIMIT 1)
				UNION
				(SELECT artifact_id, kind, step_idx, body, projection_id
				 FROM `+artTblMulti+`
				 WHERE scope=$1 AND session_id=s.session_id
				 ORDER BY step_idx DESC, artifact_id DESC
				 LIMIT $3)
			) a ON true
		)
		SELECT pk.session_id, pk.artifact_id, pk.kind, pk.step_idx, pk.body, pk.projection_id,
			COALESCE(left(p.body, 64), ''),
			COALESCE(p.branch_state, 'active'),
			COALESCE(p.is_meta, false)
		FROM picked pk
		LEFT JOIN `+projTblMulti+` p ON p.scope=$1 AND p.projection_id=pk.projection_id
		ORDER BY pk.session_id, pk.step_idx ASC, pk.artifact_id ASC`,
		s.scope, sessionIDs, max(1, perSess-1))
	if err != nil {
		return out, err
	}
	for arows.Next() {
		var a sampledArt
		if err := arows.Scan(&a.sessID, &a.artID, &a.kind, &a.step, &a.body, &a.projID, &a.rawPrefix, &a.branchState, &a.isMeta); err != nil {
			arows.Close()
			return out, err
		}
		if a.isMeta {
			continue
		}
		bySession[a.sessID] = append(bySession[a.sessID], a)
		allArtIDs = append(allArtIDs, a.artID)
		if a.projID != "" {
			allProjIDs = append(allProjIDs, a.projID)
		}
	}
	arows.Close()
	if err := arows.Err(); err != nil {
		return out, err
	}

	// 2. Batch Diary pins (pm_entry_manifest) for all sampled projections.
	diaryByProj := map[string][]string{}
	if len(allProjIDs) > 0 {
		drows, derr := s.db.Query(ctx, `
			SELECT em.projection_id, em.doc_id
			FROM pm_entry_manifest em
			JOIN pm_documents d ON d.scope=em.scope AND d.doc_id=em.doc_id AND d.head_revision=em.revision
			WHERE em.scope=$1 AND em.projection_id = ANY($2)`, s.scope, allProjIDs)
		if derr == nil {
			for drows.Next() {
				var pid, doc string
				if drows.Scan(&pid, &doc) == nil {
					diaryByProj[pid] = append(diaryByProj[pid], doc)
				}
			}
			drows.Close()
		}
	}

	// 3. Batch Function edges (tool_call -> tool_return) within sampled artifacts.
	type fnPair struct{ callID, retID string }
	fnBySess := map[string][]fnPair{}
	if len(allArtIDs) > 0 {
		frows, ferr := s.db.Query(ctx, `
			SELECT session_id, call_id, return_id
			FROM pm_hg_fn_edges
			WHERE scope=$1 AND session_id = ANY($2) AND call_id = ANY($3) AND return_id = ANY($3)`,
			s.scope, sessionIDs, allArtIDs)
		if ferr == nil {
			for frows.Next() {
				var sid, cid, rid string
				if frows.Scan(&sid, &cid, &rid) == nil {
					fnBySess[sid] = append(fnBySess[sid], fnPair{cid, rid})
				}
			}
			frows.Close()
		}
	}

	edgeSeq := 0
	type sessAnchor struct {
		firstNodeID string
		lastNodeID  string
	}
	prevByWorkspace := map[string]sessAnchor{}

	for si, th := range threads {
		arts := bySession[th.SessionID]
		if len(arts) == 0 {
			continue
		}
		prefix := fmt.Sprintf("S%d:", si)
		firstID, lastID := "", ""
		prevNodeID := ""
		nodeIDs := make(map[string]string, len(arts))
		sessRetained := 0
		sessPruned := 0
		sessDiaryPinned := 0

		for idx, a := range arts {
			nid := prefix + "A:" + a.artID
			nodeIDs[a.artID] = nid
			kind := a.kind
			toolName := ""
			title := ""
			switch a.kind {
			case "tool_call":
				toolName = extractToolNameFromBody(a.body)
				title = toolName
			case "tool_return":
				kind = "turn_result"
				title = "Turn Result"
			case "checkpoint":
				kind = "checkpoint"
				title = "Checkpoint"
			default:
				if idx == 0 || isUserRawProjection(a.rawPrefix) {
					kind = "query"
					title = "Query"
				} else {
					kind = "message"
					title = "Response"
				}
			}

			docs := diaryByProj[a.projID]
			retained := true
			reason := "outcome"
			switch {
			case a.branchState == "inactive":
				retained = false
				reason = "rewound_branch"
			case len(docs) > 0:
				retained = true
				reason = "diary_pinned"
				sessDiaryPinned++
			case kind == "query" || kind == "checkpoint":
				retained = true
				reason = kind
			case isNoiseBoilerplateMessage(a.body):
				retained = false
				reason = "boilerplate"
			case kind == "tool_call" && isReadOnlyToolCall(toolName, a.body):
				retained = false
				reason = "readonly_tool"
			case kind == "turn_result" && isErrorTurnResult(a.body):
				retained = true
				reason = "error_signal"
			}
			if retained {
				sessRetained++
			} else {
				sessPruned++
			}

			out.Nodes = append(out.Nodes, ReActNode{
				ID:              nid,
				ArtifactID:      a.artID,
				ProjectionID:    a.projID,
				Kind:            kind,
				Step:            a.step,
				Title:           title,
				Subtitle:        fmt.Sprintf("step %d", a.step),
				ToolName:        toolName,
				Body:            a.body,
				BranchState:     a.branchState,
				Retained:        retained,
				RetentionReason: reason,
				DiaryDocs:       docs,
				ThreadID:        th.ThreadID,
				SessionTitle:    th.Title,
				Workspace:       th.Workspace,
				SourceKind:      th.SourceKind,
			})
			if firstID == "" {
				firstID = nid
			}
			lastID = nid
			if prevNodeID != "" {
				edgeSeq++
				out.Edges = append(out.Edges, ReActEdge{
					ID:       fmt.Sprintf("me-%d", edgeSeq),
					Source:   prevNodeID,
					Target:   nid,
					Kind:     "submitted_input",
					ThreadID: th.ThreadID,
				})
			}
			prevNodeID = nid
		}

		for _, fp := range fnBySess[th.SessionID] {
			src, ok1 := nodeIDs[fp.callID]
			dst, ok2 := nodeIDs[fp.retID]
			if ok1 && ok2 && src != dst {
				edgeSeq++
				out.Edges = append(out.Edges, ReActEdge{
					ID:       fmt.Sprintf("me-%d", edgeSeq),
					Source:   src,
					Target:   dst,
					Kind:     "function",
					Label:    "Function",
					ThreadID: th.ThreadID,
				})
				out.Stats.FnEdges++
			}
		}

		out.Sessions = append(out.Sessions, th)
		out.Stats.Sessions++
		out.Stats.Artifacts += len(arts)
		out.Stats.Retained += sessRetained
		out.Stats.Pruned += sessPruned
		out.Stats.DiaryPinned += sessDiaryPinned
		out.TotalSteps += th.ArtifactCount

		wsKey := workspaceClusterName(th.Workspace, th.SourceKind)
		if prev, ok := prevByWorkspace[wsKey]; ok && prev.firstNodeID != "" && lastID != "" {
			edgeSeq++
			out.Edges = append(out.Edges, ReActEdge{
				ID:     fmt.Sprintf("me-%d", edgeSeq),
				Source: lastID,
				Target: prev.firstNodeID,
				Kind:   "continues",
				Dashed: true,
			})
		}
		if firstID != "" && lastID != "" {
			prevByWorkspace[wsKey] = sessAnchor{firstNodeID: firstID, lastNodeID: lastID}
		}
	}
	return out, nil
}
