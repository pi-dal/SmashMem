package store

import (
	"context"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

var secretPatternRE = regexp.MustCompile(`(?i)(?:(?:api[_-]?key|access[_-]?key|access[_-]?token|token|authorization|password|passwd|pwd|secret|private[_-]?key|client[_-]?secret)["']?\s*[:=]\s*\S+|\b[a-z][a-z0-9+.-]*://[^\s/?#@]+:[^\s/?#@]+@|\b(?:sk|rk)_live_[A-Za-z0-9]{8,}|\bAIza[0-9A-Za-z_-]{35}|\bbearer\s+[A-Za-z0-9._~+/=-]{8,}|\bsk-[A-Za-z0-9_-]{8,}|\bgh[pousr]_[A-Za-z0-9]{12,}|\bgithub_pat_[A-Za-z0-9_]{16,}|\bxox[abprs]-[A-Za-z0-9-]{10,}|\bAKIA[0-9A-Z]{16}\b|-----BEGIN [^-]*PRIVATE KEY-----)`)

// ContainsSecretPattern reports whether s matches common API key, token, password, or private-key patterns.
func ContainsSecretPattern(s string) bool {
	return s != "" && secretPatternRE.MatchString(s)
}

// ScrubSecretPatterns replaces credential tokens in s with [REDACTED] so telemetry never stores secrets.
func ScrubSecretPatterns(s string) string {
	if s == "" {
		return ""
	}
	return secretPatternRE.ReplaceAllString(s, "[REDACTED]")
}

func escapeLikePattern(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// AgentHit records one live or settled agent interaction with SmashMem
// (MCP pull tools, Magpie gateway recall/capture, or write-guard evaluation)
// for the Dynamic Agent Hit Kanban and active execution trace badges.
type AgentHit struct {
	ID           int64     `json:"id"`
	Agent        string    `json:"agent"`
	Transport    string    `json:"transport"` // mcp | gateway | http | cli
	Action       string    `json:"action"`    // smash_recall | smash_raw | smash_trace | smash_remember | capture | guard_check | ...
	Lane         string    `json:"lane"`      // verified | trace | passthrough | write
	Outcome      string    `json:"outcome"`   // hit | empty | withheld | saved | linked | withdrawn | captured | blocked | allowed | error
	Workspace    string    `json:"workspace,omitempty"`
	SessionID    string    `json:"session_id,omitempty"`
	ThreadID     string    `json:"thread_id,omitempty"`
	Query        string    `json:"query,omitempty"`
	MatchedDocs  []string  `json:"matched_docs,omitempty"`
	WithheldDocs []string  `json:"withheld_docs,omitempty"`
	PayloadBytes int       `json:"payload_bytes"`
	DurationMs   float64   `json:"duration_ms"`
	CreatedAt    time.Time `json:"created_at"`
}

type AgentHitInput struct {
	Agent        string   `json:"agent"`
	Transport    string   `json:"transport"`
	Action       string   `json:"action"`
	Outcome      string   `json:"outcome"`
	Workspace    string   `json:"workspace"`
	SessionID    string   `json:"session_id"`
	ThreadID     string   `json:"thread_id"`
	Query        string   `json:"query"`
	MatchedDocs  []string `json:"matched_docs"`
	WithheldDocs []string `json:"withheld_docs"`
	PayloadBytes int      `json:"payload_bytes"`
	DurationMs   float64  `json:"duration_ms"`
}

type AgentHitQuery struct {
	Days      int
	Limit     int
	Agent     string
	Workspace string
	Lane      string
	ThreadID  string
	Query     string
}

type AgentHitDay struct {
	Day   string `json:"day"`
	Calls int    `json:"calls"`
	Hits  int    `json:"hits"`
}

type AgentHitActor struct {
	Agent    string `json:"agent"`
	Calls    int    `json:"calls"`
	Hits     int    `json:"hits"`
	Withheld int    `json:"withheld"`
	Empty    int    `json:"empty"`
	Writes   int    `json:"writes"`
}

type AgentHitSummary struct {
	Total        int             `json:"total"`
	VerifiedHits int             `json:"verified_hits"`
	TraceHits    int             `json:"trace_hits"`
	Passthroughs int             `json:"passthroughs"`
	Withheld     int             `json:"withheld"`
	Writes       int             `json:"writes"`
	TotalBytes   int             `json:"total_bytes"`
	Days         []AgentHitDay   `json:"days"`
	Agents       []AgentHitActor `json:"agents"`
}

type AgentHitFeed struct {
	Summary AgentHitSummary `json:"summary"`
	Hits    []AgentHit      `json:"hits"`
}

// NormalizeAgentID canonicalizes client/harness identifiers so Claude Code, Codex,
// Pi, Antigravity, OpenCode, and Magpie align across live telemetry and sm_threads.
func NormalizeAgentID(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "mcp"
	}
	compact := strings.NewReplacer("-", "", "_", "", " ", "", "/", "").Replace(s)
	switch {
	case strings.Contains(compact, "claude"):
		return "claude"
	case strings.Contains(compact, "codex"):
		return "codex"
	case compact == "pi" || strings.HasPrefix(compact, "picoding"):
		return "pi"
	case strings.Contains(compact, "antigravity") || compact == "agy" || strings.HasPrefix(compact, "agy"):
		return "agy"
	case strings.Contains(compact, "opencode"):
		return "opencode"
	case strings.Contains(compact, "cursor"):
		return "cursor"
	case strings.Contains(compact, "zed"):
		return "zed"
	case strings.Contains(compact, "magpie"):
		return "magpie"
	case strings.Contains(compact, "atif") || strings.Contains(compact, "harbor"):
		return "atif"
	default:
		if len(s) > 28 {
			s = s[:28]
		}
		return s
	}
}

func classifyAgentHitLane(action, outcome string) string {
	act := strings.ToLower(strings.TrimSpace(action))
	out := strings.ToLower(strings.TrimSpace(outcome))
	switch act {
	case "smash_remember", "memory_add", "memory_link", "memory_withdraw", "capture", "memory_compact_supplements":
		return "write"
	}
	if out == "empty" || out == "withheld" || out == "blocked" || out == "error" {
		return "passthrough"
	}
	switch act {
	case "smash_raw", "smash_trace", "m0_search_paged", "backtrace_hierarchical", "graph_closure", "graph_analyze", "thread_rewound_contrasts", "query_closure_sql":
		return "trace"
	default:
		return "verified"
	}
}

func sanitizeHitQuery(q string) string {
	clean := ScrubSecretPatterns(strings.Join(strings.Fields(strings.TrimSpace(q)), " "))
	if len(clean) <= 240 {
		return clean
	}
	cut := 240
	for cut > 0 && !utf8.RuneStart(clean[cut]) {
		cut--
	}
	return clean[:cut] + "…"
}

func uniqueCleanIDs(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		v := strings.TrimSpace(raw)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
		if len(out) >= 16 {
			break
		}
	}
	return out
}

// IsSmashMemToolCall reports whether a Layer-E tool_call step invoked SmashMem
// (via Lite/Full MCP tools, Magpie smashmem_* tools, or the smashmem CLI).
func IsSmashMemToolCall(toolName, body string) bool {
	lowName := strings.ToLower(strings.TrimSpace(toolName))
	if lowName == "" {
		lowName = strings.ToLower(strings.TrimSpace(extractToolNameFromBody(body)))
	}
	for _, prefix := range []string{
		"smash_recall", "smash_raw", "smash_trace", "smash_remember",
		"smashmem_", "mcp__smashmem__", "mcp_smashmem_", "smashmem.",
	} {
		if strings.HasPrefix(lowName, prefix) || strings.Contains(lowName, "__"+prefix) {
			return true
		}
	}
	switch lowName {
	case "bash", "run_command", "shell", "exec_command":
		lowBody := strings.ToLower(body)
		for _, marker := range []string{
			"smashmem memories", "smashmem m0-search", "smashmem closure",
			"smashmem backtrace", "smashmem guard", "smashmem threads",
		} {
			if strings.Contains(lowBody, marker) {
				return true
			}
		}
	}
	return false
}

// RecordAgentHit persists a structured agent hit event, auto-correlating it with
// the currently active/most recent visible sm_threads execution trace when possible.
func (s *Store) RecordAgentHit(ctx context.Context, in AgentHitInput) (AgentHit, error) {
	agent := NormalizeAgentID(in.Agent)
	transport := strings.ToLower(strings.TrimSpace(in.Transport))
	if transport == "" {
		transport = "mcp"
	}
	action := strings.TrimSpace(in.Action)
	if action == "" {
		action = "smash_recall"
	}
	outcome := strings.ToLower(strings.TrimSpace(in.Outcome))
	if outcome == "" {
		outcome = "hit"
	}
	lane := classifyAgentHitLane(action, outcome)
	ws := NormalizeWorkspacePath(in.Workspace)
	sessID := strings.TrimSpace(in.SessionID)
	threadID := strings.TrimSpace(in.ThreadID)

	if threadID == "" && !(transport == "gateway" && outcome == "empty") {
		threadID = s.correlateActiveThread(ctx, agent, ws, sessID)
	}

	matched := uniqueCleanIDs(in.MatchedDocs)
	withheld := uniqueCleanIDs(in.WithheldDocs)
	q := sanitizeHitQuery(in.Query)

	var h AgentHit
	err := s.db.QueryRow(ctx, `
		INSERT INTO sm_agent_hits (
			scope, agent, transport, action, lane, outcome,
			workspace, session_id, thread_id, query,
			matched_docs, withheld_docs, payload_bytes, duration_ms
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
		RETURNING id, agent, transport, action, lane, outcome,
		          workspace, session_id, thread_id, query,
		          matched_docs, withheld_docs, payload_bytes, duration_ms, created_at`,
		s.scope, agent, transport, action, lane, outcome,
		ws, sessID, threadID, q,
		matched, withheld, max(0, in.PayloadBytes), in.DurationMs,
	).Scan(
		&h.ID, &h.Agent, &h.Transport, &h.Action, &h.Lane, &h.Outcome,
		&h.Workspace, &h.SessionID, &h.ThreadID, &h.Query,
		&h.MatchedDocs, &h.WithheldDocs, &h.PayloadBytes, &h.DurationMs, &h.CreatedAt,
	)
	if err != nil {
		return AgentHit{}, err
	}

	// Keep ring bounded to latest 1000 structured events per scope.
	_, _ = s.db.Exec(ctx, `
		DELETE FROM sm_agent_hits
		WHERE scope=$1 AND id IN (
			SELECT id FROM sm_agent_hits WHERE scope=$1 ORDER BY id DESC OFFSET 1000
		)`, s.scope)
	return h, nil
}

func (s *Store) correlateActiveThread(ctx context.Context, agent, ws, sessID string) string {
	if sessID != "" {
		var tid string
		err := s.db.QueryRow(ctx, `
			SELECT t.thread_id
			FROM sm_threads t
			JOIN pm_sources src ON src.scope=t.scope AND src.source_id=t.source_id
			WHERE t.scope=$1 AND NOT src.withdrawn
			  AND (t.session_id=$2 OR t.thread_id=$2)
			LIMIT 1`, s.scope, sessID).Scan(&tid)
		if err == nil && tid != "" {
			return tid
		}
	}
	if ws == "" {
		return ""
	}
	// Match active thread in the same workspace when source_kind matches the calling agent
	// (or when the caller only identified as generic mcp/magpie/gateway).
	genericCaller := agent == "" || agent == "mcp" || agent == "magpie" || agent == "gateway" || agent == "cli"
	var tid string
	err := s.db.QueryRow(ctx, `
		SELECT t.thread_id
		FROM sm_threads t
		JOIN pm_sources src ON src.scope=t.scope AND src.source_id=t.source_id
		WHERE t.scope=$1 AND NOT src.withdrawn
		  AND rtrim(t.workspace, '/') <> ''
		  AND (
		      rtrim(t.workspace, '/') = $2
		      OR strpos($2, rtrim(t.workspace, '/') || '/') = 1
		      OR strpos(rtrim(t.workspace, '/'), $2 || '/') = 1
		  )
		  AND ($4 OR t.source_kind = $3)
		  AND t.updated_at >= now() - interval '12 hours'
		ORDER BY (t.source_kind = $3) DESC, t.updated_at DESC
		LIMIT 1`, s.scope, ws, agent, genericCaller).Scan(&tid)
	if err == nil {
		return tid
	}
	return ""
}

// ListAgentHits returns the live Agent Hit Kanban cards plus a 7/30-day Masking-style summary.
func (s *Store) ListAgentHits(ctx context.Context, q AgentHitQuery) (AgentHitFeed, error) {
	days := q.Days
	if days <= 0 {
		days = 7
	}
	if days > 30 {
		days = 30
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 60
	}
	if limit > 200 {
		limit = 200
	}
	agentFilter := strings.TrimSpace(q.Agent)
	if agentFilter != "" {
		agentFilter = NormalizeAgentID(agentFilter)
	}
	wsFilter := NormalizeWorkspacePath(q.Workspace)
	laneFilter := strings.ToLower(strings.TrimSpace(q.Lane))
	threadFilter := strings.TrimSpace(q.ThreadID)
	qLike := ""
	if trimmedQ := strings.TrimSpace(q.Query); trimmedQ != "" {
		qLike = "%" + escapeLikePattern(trimmedQ) + "%"
	}
	nowUTC := time.Now().UTC()
	since := nowUTC.AddDate(0, 0, -(days - 1)).Truncate(24 * time.Hour)

	var feed AgentHitFeed

	// 1. Summary totals & actor breakdown across the window matching active filters.
	sumRows, err := s.db.Query(ctx, `
		SELECT agent, lane, outcome, payload_bytes, to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD')
		FROM sm_agent_hits
		WHERE scope=$1
		  AND created_at >= $2
		  AND ($3 = '' OR agent = $3)
		  AND ($4 = '' OR workspace = $4 OR strpos(workspace, $4 || '/') = 1)
		  AND ($5 = '' OR lane = $5)
		  AND ($6 = '' OR thread_id = $6)
		  AND ($7 = '' OR query ILIKE $7 ESCAPE '\' OR workspace ILIKE $7 ESCAPE '\' OR action ILIKE $7 ESCAPE '\'
		       OR array_to_string(matched_docs, ' ') ILIKE $7 ESCAPE '\'
		       OR array_to_string(withheld_docs, ' ') ILIKE $7 ESCAPE '\')
		ORDER BY created_at DESC, id DESC`,
		s.scope, since, agentFilter, wsFilter, laneFilter, threadFilter, qLike)
	if err != nil {
		return feed, err
	}
	dayMap := make(map[string]*AgentHitDay, days)
	feed.Summary.Days = make([]AgentHitDay, days)
	for i := 0; i < days; i++ {
		dk := nowUTC.AddDate(0, 0, i-(days-1)).Format("2006-01-02")
		feed.Summary.Days[i] = AgentHitDay{Day: dk}
		dayMap[dk] = &feed.Summary.Days[i]
	}

	actorMap := map[string]*AgentHitActor{}
	var actorOrder []string
	for sumRows.Next() {
		var ag, lane, out, dk string
		var bytes int
		if err := sumRows.Scan(&ag, &lane, &out, &bytes, &dk); err != nil {
			sumRows.Close()
			return feed, err
		}
		feed.Summary.Total++
		feed.Summary.TotalBytes += bytes
		isPositiveHit := false
		switch lane {
		case "verified":
			feed.Summary.VerifiedHits++
			isPositiveHit = true
		case "trace":
			feed.Summary.TraceHits++
			isPositiveHit = true
		case "write":
			feed.Summary.Writes++
			isPositiveHit = true
		case "passthrough":
			if out == "withheld" || out == "blocked" {
				feed.Summary.Withheld++
			} else {
				feed.Summary.Passthroughs++
			}
		}
		if d := dayMap[dk]; d != nil {
			d.Calls++
			if isPositiveHit {
				d.Hits++
			}
		}
		act := actorMap[ag]
		if act == nil {
			act = &AgentHitActor{Agent: ag}
			actorMap[ag] = act
			actorOrder = append(actorOrder, ag)
		}
		act.Calls++
		switch {
		case lane == "write":
			act.Writes++
		case out == "withheld" || out == "blocked":
			act.Withheld++
		case out == "empty":
			act.Empty++
		default:
			act.Hits++
		}
	}
	sumRows.Close()
	for _, ag := range actorOrder {
		feed.Summary.Agents = append(feed.Summary.Agents, *actorMap[ag])
	}
	if feed.Summary.Agents == nil {
		feed.Summary.Agents = []AgentHitActor{}
	}

	// 2. Filtered live hit cards.
	rows, err := s.db.Query(ctx, `
		SELECT id, agent, transport, action, lane, outcome,
		       workspace, session_id, thread_id, query,
		       matched_docs, withheld_docs, payload_bytes, duration_ms, created_at
		FROM sm_agent_hits
		WHERE scope=$1
		  AND created_at >= $2
		  AND ($3 = '' OR agent = $3)
		  AND ($4 = '' OR workspace = $4 OR strpos(workspace, $4 || '/') = 1)
		  AND ($5 = '' OR lane = $5)
		  AND ($6 = '' OR thread_id = $6)
		  AND ($7 = '' OR query ILIKE $7 ESCAPE '\' OR workspace ILIKE $7 ESCAPE '\' OR action ILIKE $7 ESCAPE '\'
		       OR array_to_string(matched_docs, ' ') ILIKE $7 ESCAPE '\'
		       OR array_to_string(withheld_docs, ' ') ILIKE $7 ESCAPE '\')
		ORDER BY created_at DESC, id DESC
		LIMIT $8`,
		s.scope, since, agentFilter, wsFilter, laneFilter, threadFilter, qLike, limit)
	if err != nil {
		return feed, err
	}
	defer rows.Close()
	feed.Hits = make([]AgentHit, 0, limit)
	for rows.Next() {
		var h AgentHit
		if err := rows.Scan(
			&h.ID, &h.Agent, &h.Transport, &h.Action, &h.Lane, &h.Outcome,
			&h.Workspace, &h.SessionID, &h.ThreadID, &h.Query,
			&h.MatchedDocs, &h.WithheldDocs, &h.PayloadBytes, &h.DurationMs, &h.CreatedAt,
		); err != nil {
			return feed, err
		}
		feed.Hits = append(feed.Hits, h)
	}
	return feed, rows.Err()
}

// ListThreadAgentHits returns live/recorded SmashMem hits correlated to a thread
// (either explicitly by thread_id or within the thread's active workspace/agent window).
func (s *Store) ListThreadAgentHits(ctx context.Context, t Thread, limit int) ([]AgentHit, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	ws := NormalizeWorkspacePath(t.Workspace)
	windowStart := t.StartedAt
	if windowStart.IsZero() {
		windowStart = t.UpdatedAt.Add(-2 * time.Hour)
	} else {
		windowStart = windowStart.Add(-2 * time.Minute)
	}
	windowEnd := t.UpdatedAt.Add(30 * time.Minute)
	if time.Since(t.UpdatedAt) < 2*time.Hour {
		windowEnd = time.Now().UTC().Add(time.Minute)
	}
	rows, err := s.db.Query(ctx, `
		SELECT id, agent, transport, action, lane, outcome,
		       workspace, session_id, thread_id, query,
		       matched_docs, withheld_docs, payload_bytes, duration_ms, created_at
		FROM sm_agent_hits
		WHERE scope=$1
		  AND NOT (transport = 'gateway' AND outcome = 'empty')
		  AND (
		      thread_id = $2
		      OR ($3 <> '' AND session_id = $3)
		      OR (thread_id = '' AND $4 <> '' AND workspace = $4 AND agent = $5 AND created_at BETWEEN $6 AND $7)
		  )
		ORDER BY created_at DESC, id DESC
		LIMIT $8`,
		s.scope, t.ThreadID, t.SessionID, ws, NormalizeAgentID(t.SourceKind), windowStart, windowEnd, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentHit
	for rows.Next() {
		var h AgentHit
		if err := rows.Scan(
			&h.ID, &h.Agent, &h.Transport, &h.Action, &h.Lane, &h.Outcome,
			&h.Workspace, &h.SessionID, &h.ThreadID, &h.Query,
			&h.MatchedDocs, &h.WithheldDocs, &h.PayloadBytes, &h.DurationMs, &h.CreatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	if out == nil {
		out = []AgentHit{}
	}
	return out, rows.Err()
}

func (s *Store) populateThreadSmashCounts(ctx context.Context, threads []Thread) {
	if len(threads) == 0 {
		return
	}
	tids := make([]string, len(threads))
	sids := make([]string, 0, len(threads))
	byTID := make(map[string]int, len(threads))
	bySID := make(map[string]int, len(threads))
	for i := range threads {
		tids[i] = threads[i].ThreadID
		byTID[threads[i].ThreadID] = i
		if threads[i].SessionID != "" {
			sids = append(sids, threads[i].SessionID)
			bySID[threads[i].SessionID] = i
		}
	}

	// Count structured live telemetry hits by thread_id (excluding silent 0-byte gateway passthroughs).
	rows, err := s.db.Query(ctx, `
		SELECT thread_id, COUNT(*), COALESCE((ARRAY_AGG(outcome ORDER BY id DESC))[1], '')
		FROM sm_agent_hits
		WHERE scope=$1 AND thread_id = ANY($2)
		  AND NOT (transport = 'gateway' AND outcome = 'empty')
		GROUP BY thread_id`, s.scope, tids)
	if err == nil {
		for rows.Next() {
			var tid, lastOut string
			var cnt int
			if rows.Scan(&tid, &cnt, &lastOut) == nil {
				if idx, ok := byTID[tid]; ok {
					threads[idx].SmashCallCount = cnt
					threads[idx].LastSmashOutcome = lastOut
				}
			}
		}
		rows.Close()
	}

	// Also count Layer-E tool_call artifacts invoking SmashMem in imported transcripts
	// (taking max so a call logged both in sm_agent_hits and Layer E is not double-counted).
	if len(sids) > 0 {
		arows, err := s.db.Query(ctx, `
			SELECT session_id, body
			FROM pm_hg_artifacts
			WHERE scope=$1 AND session_id = ANY($2) AND kind='tool_call'
			  AND (body ILIKE '%smash_%' OR body ILIKE '%smashmem%')`, s.scope, sids)
		if err == nil {
			stepCounts := make(map[string]int)
			for arows.Next() {
				var sid, body string
				if arows.Scan(&sid, &body) == nil && IsSmashMemToolCall("", body) {
					stepCounts[sid]++
				}
			}
			arows.Close()
			for sid, cnt := range stepCounts {
				if idx, ok := bySID[sid]; ok && cnt > threads[idx].SmashCallCount {
					threads[idx].SmashCallCount = cnt
					if threads[idx].LastSmashOutcome == "" {
						threads[idx].LastSmashOutcome = "hit"
					}
				}
			}
		}
	}
}
