package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/jackc/pgx/v5"
)

type sessionArtifactStats struct {
	totalSteps     int
	msgCount       int
	toolCount      int
	emptyProjCount int
	smashStepCount int
	m0Anchored     bool
}

func (s *Store) computeSessionSmashStepCountTx(ctx context.Context, q dbQuerier, sessionID string, hasReuse bool) (int, error) {
	if q == nil {
		q = s.db
	}
	// Deduplicate shared body_sha256 rows before joining pm_artifact_bodies so
	// repeated tool_call bodies are probed and detoasted at most once per session.
	var srows pgx.Rows
	var err error
	if hasReuse {
		srows, err = q.Query(ctx, `
			SELECT a.body, 1 AS cnt
			FROM pm_hg_artifacts a
			WHERE a.scope = $1 AND a.session_id = $2 AND a.kind = 'tool_call'
			  AND a.body IS NOT NULL
			  AND (a.body ILIKE '%smash_%' OR a.body ILIKE '%smashmem%')
			UNION ALL
			SELECT ab.body, g.cnt
			FROM (
				SELECT body_sha256, COUNT(*)::int AS cnt
				FROM pm_hg_artifacts
				WHERE scope = $1 AND session_id = $2 AND kind = 'tool_call' AND body_sha256 IS NOT NULL
				GROUP BY body_sha256
			) g
			JOIN pm_artifact_bodies ab ON ab.scope = $1 AND ab.body_sha256 = g.body_sha256
			WHERE ab.body ILIKE '%smash_%' OR ab.body ILIKE '%smashmem%'`,
			s.scope, sessionID)
	} else {
		srows, err = q.Query(ctx, `
			SELECT body, 1 AS cnt
			FROM pm_hg_artifacts
			WHERE scope = $1 AND session_id = $2 AND kind = 'tool_call'
			  AND (body ILIKE '%smash_%' OR body ILIKE '%smashmem%')`,
			s.scope, sessionID)
	}
	if err != nil {
		return 0, err
	}
	smashStepCount := 0
	for srows.Next() {
		var b string
		var cnt int
		if err := srows.Scan(&b, &cnt); err != nil {
			srows.Close()
			return 0, err
		}
		if IsSmashMemToolCall("", b) {
			smashStepCount += cnt
		}
	}
	srows.Close()
	return smashStepCount, srows.Err()
}

// ThreadActivityResult is the lightweight per-session polling payload returned by
// GET /api/v1/threads/{id}/activity. It verifies live visibility without loading
// artifact or projection bodies.
type ThreadActivityResult struct {
	ThreadID         string     `json:"thread_id"`
	SourceID         string     `json:"source_id"`
	SessionID        string     `json:"session_id"`
	TurnCount        int        `json:"turn_count"`
	ArtifactCount    int        `json:"artifact_count"`
	UpdatedAt        time.Time  `json:"updated_at"`
	RevisionToken    string     `json:"revision_token"`
	Unchanged        bool       `json:"unchanged"`
	SmashCallCount   int        `json:"smash_call_count"`
	LastSmashOutcome string     `json:"last_smash_outcome,omitempty"`
	SmashHits        []AgentHit `json:"smash_hits,omitempty"`
}

// ThreadStepsPageOptions configures on-demand paginated session step reads.
type ThreadStepsPageOptions struct {
	Offset            int
	Limit             int
	Query             string
	IncludeTools      bool
	PreviewBytes      int
	ExpectedSessionID string
	IncludeThread     bool
	HitLimit          int
}

// ThreadStepsPageResult carries one verified window of session steps plus
// session-level summary counters and optional initial thread header + hits.
type ThreadStepsPageResult struct {
	ThreadID         string       `json:"thread_id"`
	SourceID         string       `json:"source_id"`
	SessionID        string       `json:"session_id"`
	RevisionToken    string       `json:"revision_token"`
	VersionChanged   bool         `json:"version_changed,omitempty"`
	Thread           *Thread      `json:"thread,omitempty"`
	SmashHits        []AgentHit   `json:"smash_hits,omitempty"`
	Steps            []ThreadStep `json:"steps"`
	TotalSteps       int          `json:"total_steps"`
	FilteredSteps    int          `json:"filtered_steps"`
	Offset           int          `json:"offset"`
	Limit            int          `json:"limit"`
	HasMore          bool         `json:"has_more"`
	MsgCount         int          `json:"msg_count"`
	ToolCount        int          `json:"tool_count"`
	SmashStepCount   int          `json:"smash_step_count"`
	M0Anchored       bool         `json:"m0_anchored"`
}

// ThreadStepDetailResult carries one on-demand full untruncated step body.
type ThreadStepDetailResult struct {
	ThreadID       string     `json:"thread_id"`
	SourceID       string     `json:"source_id"`
	SessionID      string     `json:"session_id"`
	VersionChanged bool       `json:"version_changed,omitempty"`
	Step           ThreadStep `json:"step"`
}

// verifyThreadSessionAdmitted reads the thread metadata row, verifies that its
// M0 source and all versioned sm_thread_sources exist and are not withdrawn, and
// verifies Visible_T + W^up_T across every artifact's projection chain inside a
// single REPEATABLE READ READ ONLY snapshot without loading body columns.
func (s *Store) verifyThreadSessionAdmitted(ctx context.Context, threadID string) (Thread, error) {
	artTbl, err := s.artifactReadTable(ctx)
	if err != nil {
		return Thread{}, err
	}
	tx, err := s.beginReadOnlySnapshot(ctx)
	if err != nil {
		return Thread{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	t, _, err := s.verifyThreadSessionTx(ctx, tx, threadID, artTbl == "pm_hg_artifacts_effective")
	if err != nil {
		return Thread{}, err
	}
	return t, nil
}

func computeThreadRevisionToken(t Thread, smashCallCount int, lastOutcome string, hits []AgentHit) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|%s|%s|%d|%d|%d|%d|%s|%d|",
		t.ThreadID, t.SourceID, t.SessionID, t.TurnCount, t.ArtifactCount,
		t.UpdatedAt.UTC().UnixNano(), smashCallCount, lastOutcome, len(hits))
	for _, hit := range hits {
		_, _ = fmt.Fprintf(h, "%d:%s:%d,", hit.ID, hit.Outcome, hit.CreatedAt.UTC().UnixNano())
	}
	return hex.EncodeToString(h.Sum(nil))[:24]
}

// ThreadActivity returns lightweight per-session activity, version identity, and
// change token without loading artifact or projection bodies. Live visibility
// (Visible_T + W^up_T) and telemetry are read inside one REPEATABLE READ snapshot;
// denied/withdrawn threads immediately return ErrThreadWithheld or pgx.ErrNoRows
// with zero leaked content.
func (s *Store) ThreadActivity(ctx context.Context, threadID, sinceToken string, hitLimit int) (ThreadActivityResult, error) {
	artTbl, err := s.artifactReadTable(ctx)
	if err != nil {
		return ThreadActivityResult{}, err
	}
	if hitLimit <= 0 || hitLimit > 100 {
		hitLimit = 40
	}

	tx, err := s.beginReadOnlySnapshot(ctx)
	if err != nil {
		return ThreadActivityResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	t, sessStats, err := s.verifyThreadSessionTx(ctx, tx, threadID, artTbl == "pm_hg_artifacts_effective")
	if err != nil {
		return ThreadActivityResult{}, err
	}

	s.populateSingleThreadSmashCountWithKnownSteps(ctx, tx, &t, sessStats.smashStepCount)

	hits, err := s.listThreadAgentHitsWithQuerier(ctx, tx, t, hitLimit)
	if err != nil {
		return ThreadActivityResult{}, err
	}
	if len(hits) > t.SmashCallCount {
		t.SmashCallCount = len(hits)
		if t.LastSmashOutcome == "" && len(hits) > 0 {
			t.LastSmashOutcome = hits[0].Outcome
		}
	}

	token := computeThreadRevisionToken(t, t.SmashCallCount, t.LastSmashOutcome, hits)
	unchanged := sinceToken != "" && sinceToken == token
	res := ThreadActivityResult{
		ThreadID:         t.ThreadID,
		SourceID:         t.SourceID,
		SessionID:        t.SessionID,
		TurnCount:        t.TurnCount,
		ArtifactCount:    t.ArtifactCount,
		UpdatedAt:        t.UpdatedAt,
		RevisionToken:    token,
		Unchanged:        unchanged,
		SmashCallCount:   t.SmashCallCount,
		LastSmashOutcome: t.LastSmashOutcome,
	}
	if !unchanged {
		res.SmashHits = hits
	}
	return res, nil
}

func truncateStepPreviewUTF8(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s, false
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

func (s *Store) resolveThreadFallbackTitleTx(ctx context.Context, q dbQuerier, artTbl string, t Thread) Thread {
	if q == nil {
		q = s.db
	}
	if artTbl == "" {
		artTbl = "pm_hg_artifacts"
	}
	rows, err := q.Query(ctx, `
		SELECT left(body, 2048)
		FROM `+artTbl+`
		WHERE scope=$1 AND session_id=$2 AND kind='message' AND btrim(body) <> ''
		ORDER BY step_idx ASC, artifact_id ASC
		LIMIT 6`, s.scope, t.SessionID)
	var fallbackBody, firstBody string
	if err == nil {
		for rows.Next() {
			var b string
			if rows.Scan(&b) == nil {
				if firstBody == "" {
					firstBody = b
				}
				if fallbackBody == "" && !IsPureInlineSkill(b, "") && !isNoiseBoilerplateMessage(b) {
					fallbackBody = b
					break
				}
			}
		}
		rows.Close()
	}
	if fallbackBody == "" {
		fallbackBody = firstBody
	}
	t.Title = FormatSessionDisplayTitle(t.Title, t.Workspace, t.SourceKind, AgentNameFromMetadata(t.Metadata), fallbackBody)
	return t
}

func (s *Store) enrichThreadStepRow(art pgstore.HGArtifact, idx int, fullBytes, fullLines int, truncated bool, projStart, projEnd int, projDigest, projBody string) ThreadStep {
	role := inferStepRole(string(art.Kind), projBody, art.Step)
	body := strings.TrimSpace(art.Body)
	toolName := ""
	var inlineSkills []InlineSkill
	if role == "tool_call" {
		if sp := strings.IndexByte(body, ' '); sp > 0 {
			toolName = body[:sp]
		} else {
			toolName = body
		}
	} else if role != "tool_return" {
		if skills, rem := ParseInlineSkills(body, projBody); len(skills) > 0 {
			inlineSkills = skills
			if rem == "" {
				role = "tool_call"
				toolName = "skill"
			} else {
				body = rem
			}
		}
	}
	shortDig := projDigest
	if len(shortDig) > 8 {
		shortDig = shortDig[:8]
	}
	return ThreadStep{
		ID:            art.ID,
		Index:         idx,
		Step:          art.Step,
		Role:          role,
		Kind:          string(art.Kind),
		ToolName:      toolName,
		Body:          body,
		BodyTruncated: truncated,
		BodyBytes:     fullBytes,
		BodyLines:     fullLines,
		InlineSkills:  inlineSkills,
		ProjectionID:  art.ProjectionID,
		ByteStart:     projStart,
		ByteEnd:       projEnd,
		Digest:        shortDig,
	}
}

// ThreadStepsPage returns one paginated, visibility-verified window of steps for
// long conversations inside a single REPEATABLE READ READ ONLY snapshot,
// truncating oversized tool bodies to preview_bytes so first screen loads remain
// fast and bounded.
func (s *Store) ThreadStepsPage(ctx context.Context, threadID string, opts ThreadStepsPageOptions) (ThreadStepsPageResult, error) {
	artTbl, err := s.artifactReadTable(ctx)
	if err != nil {
		return ThreadStepsPageResult{}, err
	}
	projTbl, err := s.projectionReadTable(ctx)
	if err != nil {
		return ThreadStepsPageResult{}, err
	}
	hasReuse := artTbl == "pm_hg_artifacts_effective"

	if opts.Limit <= 0 {
		opts.Limit = 60
	}
	if opts.Limit > 200 {
		opts.Limit = 200
	}
	if opts.Offset < 0 {
		opts.Offset = 0
	}
	if opts.HitLimit <= 0 || opts.HitLimit > 100 {
		opts.HitLimit = 40
	}

	tx, err := s.beginReadOnlySnapshot(ctx)
	if err != nil {
		return ThreadStepsPageResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	t, sessStats, err := s.verifyThreadSessionTx(ctx, tx, threadID, hasReuse)
	if err != nil {
		return ThreadStepsPageResult{}, err
	}

	res := ThreadStepsPageResult{
		ThreadID:       t.ThreadID,
		SourceID:       t.SourceID,
		SessionID:      t.SessionID,
		VersionChanged: opts.ExpectedSessionID != "" && opts.ExpectedSessionID != t.SessionID,
		Offset:         opts.Offset,
		Limit:          opts.Limit,
		Steps:          []ThreadStep{},
		TotalSteps:     sessStats.totalSteps,
		MsgCount:       sessStats.msgCount,
		ToolCount:      sessStats.toolCount,
		SmashStepCount: sessStats.smashStepCount,
		M0Anchored:     sessStats.m0Anchored,
	}

	qTrim := strings.TrimSpace(opts.Query)
	qLike := "%" + qTrim + "%"
	previewSQL := opts.PreviewBytes
	if previewSQL < 0 {
		previewSQL = 0
	}
	sqlCharCap := previewSQL

	type pageLocator struct {
		artID  string
		kind   pgstore.HGKind
		step   int
		projID string
		idx    int
	}
	var pageLocs []pageLocator

	// Phase 1: Locate <= Limit rows by lightweight ID + ordering without detoasting or
	// counting newlines across all 30k artifacts.
	switch {
	case qTrim == "" && opts.IncludeTools:
		res.FilteredSteps = res.TotalSteps
		if opts.Offset < res.TotalSteps && res.TotalSteps > 0 {
			rows, err := tx.Query(ctx, `
				SELECT artifact_id, kind, step_idx, COALESCE(projection_id, '')
				FROM pm_hg_artifacts
				WHERE scope = $1 AND session_id = $2
				ORDER BY step_idx ASC, artifact_id ASC
				LIMIT $3 OFFSET $4`,
				s.scope, t.SessionID, opts.Limit, opts.Offset)
			if err != nil {
				return ThreadStepsPageResult{}, err
			}
			i := 0
			for rows.Next() {
				var loc pageLocator
				var kind string
				if err := rows.Scan(&loc.artID, &kind, &loc.step, &loc.projID); err != nil {
					rows.Close()
					return ThreadStepsPageResult{}, err
				}
				loc.kind = pgstore.HGKind(kind)
				loc.idx = opts.Offset + i
				pageLocs = append(pageLocs, loc)
				i++
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return ThreadStepsPageResult{}, err
			}
		}

	case qTrim == "" && !opts.IncludeTools:
		res.FilteredSteps = res.MsgCount
		if opts.Offset < res.MsgCount && res.MsgCount > 0 {
			rows, err := tx.Query(ctx, `
				WITH ordered AS (
					SELECT artifact_id, kind, step_idx, COALESCE(projection_id, '') AS projection_id,
					       (row_number() OVER (ORDER BY step_idx ASC, artifact_id ASC) - 1)::int AS global_idx
					FROM pm_hg_artifacts
					WHERE scope = $1 AND session_id = $2
				)
				SELECT artifact_id, kind, step_idx, projection_id, global_idx
				FROM ordered
				WHERE kind NOT IN ('tool_call', 'tool_return')
				ORDER BY global_idx ASC
				LIMIT $3 OFFSET $4`,
				s.scope, t.SessionID, opts.Limit, opts.Offset)
			if err != nil {
				return ThreadStepsPageResult{}, err
			}
			for rows.Next() {
				var loc pageLocator
				var kind string
				if err := rows.Scan(&loc.artID, &kind, &loc.step, &loc.projID, &loc.idx); err != nil {
					rows.Close()
					return ThreadStepsPageResult{}, err
				}
				loc.kind = pgstore.HGKind(kind)
				pageLocs = append(pageLocs, loc)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return ThreadStepsPageResult{}, err
			}
		}

	default:
		var rows pgx.Rows
		if hasReuse {
			rows, err = tx.Query(ctx, `
				WITH ordered AS (
					SELECT a.artifact_id, a.kind, a.step_idx, COALESCE(a.projection_id, '') AS projection_id,
					       COALESCE(a.body, ab.body, '') AS full_body,
					       (row_number() OVER (ORDER BY a.step_idx ASC, a.artifact_id ASC) - 1)::int AS global_idx
					FROM pm_hg_artifacts a
					LEFT JOIN pm_artifact_bodies ab
					  ON ab.scope = a.scope AND ab.body_sha256 = a.body_sha256
					WHERE a.scope = $1 AND a.session_id = $2
				),
				filtered AS (
					SELECT artifact_id, kind, step_idx, projection_id, global_idx
					FROM ordered
					WHERE ($3::bool OR kind NOT IN ('tool_call', 'tool_return'))
					  AND (full_body ILIKE $4 OR kind ILIKE $4)
				)
				SELECT artifact_id, kind, step_idx, projection_id, global_idx,
				       COUNT(*) OVER ()::int AS filtered_total
				FROM filtered
				ORDER BY global_idx ASC
				LIMIT $5 OFFSET $6`,
				s.scope, t.SessionID, opts.IncludeTools, qLike, opts.Limit, opts.Offset)
		} else {
			rows, err = tx.Query(ctx, `
				WITH ordered AS (
					SELECT artifact_id, kind, step_idx, COALESCE(projection_id, '') AS projection_id,
					       COALESCE(body, '') AS full_body,
					       (row_number() OVER (ORDER BY step_idx ASC, artifact_id ASC) - 1)::int AS global_idx
					FROM pm_hg_artifacts
					WHERE scope = $1 AND session_id = $2
				),
				filtered AS (
					SELECT artifact_id, kind, step_idx, projection_id, global_idx
					FROM ordered
					WHERE ($3::bool OR kind NOT IN ('tool_call', 'tool_return'))
					  AND (full_body ILIKE $4 OR kind ILIKE $4)
				)
				SELECT artifact_id, kind, step_idx, projection_id, global_idx,
				       COUNT(*) OVER ()::int AS filtered_total
				FROM filtered
				ORDER BY global_idx ASC
				LIMIT $5 OFFSET $6`,
				s.scope, t.SessionID, opts.IncludeTools, qLike, opts.Limit, opts.Offset)
		}
		if err != nil {
			return ThreadStepsPageResult{}, err
		}
		for rows.Next() {
			var loc pageLocator
			var kind string
			var filteredTotal int
			if err := rows.Scan(&loc.artID, &kind, &loc.step, &loc.projID, &loc.idx, &filteredTotal); err != nil {
				rows.Close()
				return ThreadStepsPageResult{}, err
			}
			loc.kind = pgstore.HGKind(kind)
			res.FilteredSteps = filteredTotal
			pageLocs = append(pageLocs, loc)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return ThreadStepsPageResult{}, err
		}
		if len(pageLocs) == 0 && opts.Offset > 0 {
			_ = tx.QueryRow(ctx, `
				SELECT COUNT(*)
				FROM `+artTbl+`
				WHERE scope = $1 AND session_id = $2
				  AND ($3::bool OR kind NOT IN ('tool_call', 'tool_return'))
				  AND (body ILIKE $4 OR kind ILIKE $4)`,
				s.scope, t.SessionID, opts.IncludeTools, qLike).Scan(&res.FilteredSteps)
		}
	}

	// Phase 2: Hydrate body metrics & previews ONLY for the <= Limit artifacts on this page.
	type rawPageRow struct {
		art       pgstore.HGArtifact
		idx       int
		bodyBytes int
		bodyLines int
		truncated bool
	}
	pageRows := make([]rawPageRow, 0, len(pageLocs))
	projIDSet := make(map[string]struct{}, len(pageLocs))
	var projIDs []string
	var msgProjIDs []string
	msgProjSet := map[string]struct{}{}

	if len(pageLocs) > 0 {
		artIDs := make([]string, len(pageLocs))
		for i, loc := range pageLocs {
			artIDs[i] = loc.artID
		}
		type hydratedBody struct {
			bytes int
			lines int
			text  string
		}
		hydrated := make(map[string]hydratedBody, len(artIDs))
		hrows, err := tx.Query(ctx, `
			SELECT artifact_id,
			       octet_length(body) AS body_bytes,
			       CASE
			           WHEN body = '' THEN 0
			           ELSE length(body) - length(replace(body, E'\n', '')) + 1
			       END AS body_lines,
			       CASE
			           WHEN $4 > 0 AND kind IN ('tool_call', 'tool_return') AND octet_length(body) > $4
			           THEN left(body, $4)
			           ELSE body
			       END AS body_text
			FROM `+artTbl+`
			WHERE scope = $1 AND session_id = $2 AND artifact_id = ANY($3)`,
			s.scope, t.SessionID, artIDs, sqlCharCap)
		if err != nil {
			return ThreadStepsPageResult{}, err
		}
		for hrows.Next() {
			var aid string
			var hb hydratedBody
			if err := hrows.Scan(&aid, &hb.bytes, &hb.lines, &hb.text); err != nil {
				hrows.Close()
				return ThreadStepsPageResult{}, err
			}
			hydrated[aid] = hb
		}
		hrows.Close()
		if err := hrows.Err(); err != nil {
			return ThreadStepsPageResult{}, err
		}

		for _, loc := range pageLocs {
			hb := hydrated[loc.artID]
			r := rawPageRow{
				art: pgstore.HGArtifact{
					ID:           loc.artID,
					Kind:         loc.kind,
					Step:         loc.step,
					Body:         hb.text,
					ProjectionID: loc.projID,
				},
				idx:       loc.idx,
				bodyBytes: hb.bytes,
				bodyLines: hb.lines,
			}
			isTool := loc.kind == pgstore.HGToolCall || loc.kind == pgstore.HGToolReturn
			if opts.PreviewBytes > 0 && isTool && r.bodyBytes > opts.PreviewBytes {
				r.art.Body, _ = truncateStepPreviewUTF8(r.art.Body, opts.PreviewBytes)
				r.truncated = true
			}
			pageRows = append(pageRows, r)
			if loc.projID != "" {
				if _, seen := projIDSet[loc.projID]; !seen {
					projIDSet[loc.projID] = struct{}{}
					projIDs = append(projIDs, loc.projID)
				}
				if !isTool {
					if _, seen := msgProjSet[loc.projID]; !seen {
						msgProjSet[loc.projID] = struct{}{}
						msgProjIDs = append(msgProjIDs, loc.projID)
					}
				}
			}
		}
	}

	// Load projection anchors ONLY for the <= Limit rows in this window.
	type projMeta struct {
		start  int
		end    int
		digest string
		body   string
	}
	projs := make(map[string]projMeta, len(projIDs))
	if len(projIDs) > 0 {
		prows, err := tx.Query(ctx, `
			SELECT projection_id, byte_start, byte_end, encode(digest, 'hex'),
			       CASE WHEN projection_id = ANY($3) THEN body ELSE left(body, 256) END
			FROM `+projTbl+`
			WHERE scope=$1 AND projection_id = ANY($2)`, s.scope, projIDs, msgProjIDs)
		if err != nil {
			return ThreadStepsPageResult{}, err
		}
		for prows.Next() {
			var pid string
			var pm projMeta
			if err := prows.Scan(&pid, &pm.start, &pm.end, &pm.digest, &pm.body); err != nil {
				prows.Close()
				return ThreadStepsPageResult{}, err
			}
			projs[pid] = pm
		}
		prows.Close()
		if err := prows.Err(); err != nil {
			return ThreadStepsPageResult{}, err
		}
	}

	res.Steps = make([]ThreadStep, 0, len(pageRows))
	for _, r := range pageRows {
		pm := projs[r.art.ProjectionID]
		res.Steps = append(res.Steps, s.enrichThreadStepRow(
			r.art, r.idx, r.bodyBytes, r.bodyLines, r.truncated,
			pm.start, pm.end, pm.digest, pm.body,
		))
	}
	res.HasMore = opts.Offset+len(res.Steps) < res.FilteredSteps

	if opts.IncludeThread {
		t = s.resolveThreadFallbackTitleTx(ctx, tx, artTbl, t)
		s.populateSingleThreadSmashCountWithKnownSteps(ctx, tx, &t, res.SmashStepCount)
		hits, err := s.listThreadAgentHitsWithQuerier(ctx, tx, t, opts.HitLimit)
		if err != nil {
			return ThreadStepsPageResult{}, err
		}
		if len(hits) > t.SmashCallCount {
			t.SmashCallCount = len(hits)
			if t.LastSmashOutcome == "" && len(hits) > 0 {
				t.LastSmashOutcome = hits[0].Outcome
			}
		}
		res.RevisionToken = computeThreadRevisionToken(t, t.SmashCallCount, t.LastSmashOutcome, hits)
		tCopy := t
		res.Thread = &tCopy
		res.SmashHits = hits
	} else {
		s.populateSingleThreadSmashCountWithKnownSteps(ctx, tx, &t, res.SmashStepCount)
		hits, _ := s.listThreadAgentHitsWithQuerier(ctx, tx, t, opts.HitLimit)
		res.RevisionToken = computeThreadRevisionToken(t, t.SmashCallCount, t.LastSmashOutcome, hits)
	}
	return res, nil
}

// ThreadStepDetail fetches the full untruncated body and M0 anchor for a single
// step inside one REPEATABLE READ READ ONLY snapshot after re-verifying thread
// visibility (Visible_T + W^up_T).
func (s *Store) ThreadStepDetail(ctx context.Context, threadID, stepID, expectedSessionID string) (ThreadStepDetailResult, error) {
	artTbl, err := s.artifactReadTable(ctx)
	if err != nil {
		return ThreadStepDetailResult{}, err
	}
	projTbl, err := s.projectionReadTable(ctx)
	if err != nil {
		return ThreadStepDetailResult{}, err
	}

	tx, err := s.beginReadOnlySnapshot(ctx)
	if err != nil {
		return ThreadStepDetailResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	t, _, err := s.verifyThreadSessionTx(ctx, tx, threadID, artTbl == "pm_hg_artifacts_effective")
	if err != nil {
		return ThreadStepDetailResult{}, err
	}

	var art pgstore.HGArtifact
	var kind string
	var bodyBytes, bodyLines int
	err = tx.QueryRow(ctx, `
		SELECT artifact_id, kind, step_idx, body, COALESCE(projection_id, ''),
		       octet_length(body),
		       CASE WHEN body = '' THEN 0 ELSE length(body) - length(replace(body, E'\n', '')) + 1 END
		FROM `+artTbl+`
		WHERE scope=$1 AND session_id=$2 AND artifact_id=$3`,
		s.scope, t.SessionID, stepID).Scan(
		&art.ID, &kind, &art.Step, &art.Body, &art.ProjectionID, &bodyBytes, &bodyLines)
	if err != nil {
		return ThreadStepDetailResult{}, err
	}
	art.Kind = pgstore.HGKind(kind)

	var pStart, pEnd int
	var pDig, pBody string
	if art.ProjectionID != "" {
		err = tx.QueryRow(ctx, `
			SELECT byte_start, byte_end, encode(digest, 'hex'), body
			FROM `+projTbl+`
			WHERE scope=$1 AND projection_id=$2`,
			s.scope, art.ProjectionID).Scan(&pStart, &pEnd, &pDig, &pBody)
		if err != nil && err != pgx.ErrNoRows {
			return ThreadStepDetailResult{}, err
		}
	}

	step := s.enrichThreadStepRow(art, 0, bodyBytes, bodyLines, false, pStart, pEnd, pDig, pBody)
	return ThreadStepDetailResult{
		ThreadID:       t.ThreadID,
		SourceID:       t.SourceID,
		SessionID:      t.SessionID,
		VersionChanged: expectedSessionID != "" && expectedSessionID != t.SessionID,
		Step:           step,
	}, nil
}
