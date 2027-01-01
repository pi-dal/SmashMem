package store

import (
	"context"
	"encoding/json"
	"path/filepath"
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
// (via Lite/Full MCP tools, Magpie smashmem_* / codemode tools, or the smashmem CLI).
func IsSmashMemToolCall(toolName, body string) bool {
	_, _, ok := ParseSmashMemToolCall(toolName, body)
	return ok
}

// ParseSmashMemToolCall inspects a Layer-E tool_call name and body, returning the
// canonical SmashMem action ("smash_recall", "smash_raw", "smash_trace", "smash_remember", ...)
// and compact query summary when the step represents a real SmashMem memory/trace/guard call.
// Pure help probes ("smashmem --help") and daemon admin commands ("smashmem status") return ok=false.
func ParseSmashMemToolCall(toolName, body string) (action, query string, ok bool) {
	lowName := strings.ToLower(strings.TrimSpace(toolName))
	if lowName == "" {
		lowName = strings.ToLower(strings.TrimSpace(extractToolNameFromBody(body)))
	}
	payload := parseToolCallJSONPayload(body)

	if act, matched := matchSmashMCPToolName(lowName); matched {
		q := firstPayloadString(payload, "query", "target", "title", "doc", "body")
		if q == "" {
			q = act
		}
		return act, sanitizeHitQuery(q), true
	}

	if lowName == "run_code" || strings.HasSuffix(lowName, "__run_code") || lowName == "codemode" {
		code := firstPayloadString(payload, "code", "script")
		if code == "" {
			code = body
		}
		lowCode := strings.ToLower(code)
		for _, cand := range []struct {
			needle string
			act    string
		}{
			{"smashmem__recall", "smash_recall"},
			{"smashmem.recall", "smash_recall"},
			{"smash_recall", "smash_recall"},
			{"smashmem__raw", "smash_raw"},
			{"smashmem.raw", "smash_raw"},
			{"smash_raw", "smash_raw"},
			{"smashmem__trace", "smash_trace"},
			{"smashmem.trace", "smash_trace"},
			{"smash_trace", "smash_trace"},
			{"smashmem__remember", "smash_remember"},
			{"smashmem.remember", "smash_remember"},
			{"smash_remember", "smash_remember"},
		} {
			if strings.Contains(lowCode, cand.needle) {
				return cand.act, sanitizeHitQuery(cand.needle + " (codemode)"), true
			}
		}
	}

	switch lowName {
	case "bash", "run_command", "shell", "exec_command":
		cmdStr := firstPayloadString(payload, "command", "cmd", "CommandLine")
		if cmdStr == "" {
			cmdStr = body
		}
		if !strings.Contains(strings.ToLower(cmdStr), "smashmem") {
			return "", "", false
		}
		for _, seg := range splitShellSegments(cmdStr) {
			if act, q, matched := parseSmashCLISegment(seg); matched {
				return act, sanitizeHitQuery(q), true
			}
		}
	}
	return "", "", false
}

func matchSmashMCPToolName(lowName string) (string, bool) {
	if lowName == "" {
		return "", false
	}
	isSmash := false
	for _, prefix := range []string{
		"smash_recall", "smash_raw", "smash_trace", "smash_remember",
		"smashmem_", "smashmem__", "mcp__smashmem__", "mcp_smashmem_", "smashmem.",
	} {
		if strings.HasPrefix(lowName, prefix) || strings.Contains(lowName, "__"+prefix) {
			isSmash = true
			break
		}
	}
	if !isSmash {
		return "", false
	}
	switch {
	case strings.HasSuffix(lowName, "recall"):
		return "smash_recall", true
	case strings.HasSuffix(lowName, "raw"):
		return "smash_raw", true
	case strings.HasSuffix(lowName, "trace"):
		return "smash_trace", true
	case strings.HasSuffix(lowName, "remember"):
		return "smash_remember", true
	default:
		if idx := strings.LastIndex(lowName, "__"); idx >= 0 && idx+2 < len(lowName) {
			return lowName[idx+2:], true
		}
		return lowName, true
	}
}

func parseToolCallJSONPayload(body string) map[string]any {
	idx := strings.IndexByte(body, '{')
	if idx < 0 {
		return nil
	}
	var m map[string]any
	if json.Unmarshal([]byte(strings.TrimSpace(body[idx:])), &m) == nil {
		return m
	}
	return nil
}

func firstPayloadString(m map[string]any, keys ...string) string {
	if len(m) == 0 {
		return ""
	}
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func splitShellSegments(cmd string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	escaped := false
	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			out = append(out, s)
		}
		cur.Reset()
	}
	for i := 0; i < len(cmd); i++ {
		ch := cmd[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' && quote != '\'' {
			cur.WriteByte(ch)
			escaped = true
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			}
			cur.WriteByte(ch)
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			cur.WriteByte(ch)
			continue
		}
		if ch == ';' || ch == '\n' {
			flush()
			continue
		}
		if ch == '|' {
			if i+1 < len(cmd) && cmd[i+1] == '|' {
				i++
			}
			flush()
			continue
		}
		if ch == '&' && i+1 < len(cmd) && cmd[i+1] == '&' {
			i++
			flush()
			continue
		}
		cur.WriteByte(ch)
	}
	flush()
	return out
}

func shellWords(seg string) []string {
	var words []string
	var cur strings.Builder
	hasToken := false
	var quote byte
	escaped := false
	for i := 0; i < len(seg); i++ {
		ch := seg[i]
		if escaped {
			cur.WriteByte(ch)
			hasToken = true
			escaped = false
			continue
		}
		if ch == '\\' && quote != '\'' {
			escaped = true
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			} else {
				cur.WriteByte(ch)
				hasToken = true
			}
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			hasToken = true
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\r' {
			if hasToken {
				words = append(words, cur.String())
				cur.Reset()
				hasToken = false
			}
			continue
		}
		cur.WriteByte(ch)
		hasToken = true
	}
	if hasToken {
		words = append(words, cur.String())
	}
	return words
}

func parseSmashCLISegment(seg string) (action, query string, ok bool) {
	words := shellWords(seg)
	if len(words) == 0 {
		return "", "", false
	}
	start := -1
	for i, w := range words {
		// Skip env assignments like PI_SESSION_ID=... before binary name.
		if start < 0 && strings.Contains(w, "=") && !strings.HasPrefix(w, "-") {
			continue
		}
		base := strings.ToLower(filepath.Base(w))
		if base == "smashmem" {
			start = i + 1
			break
		}
	}
	if start < 0 || start >= len(words) {
		return "", "", false
	}
	tokens := words[start:]
	// Strip shell redirection suffixes like 2>&1, 2>/dev/null and check for --help/-h.
	clean := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		low := strings.ToLower(tok)
		if low == "-h" || low == "--help" || low == "help" {
			return "", "", false
		}
		if strings.HasPrefix(low, "2>") || strings.HasPrefix(low, "1>") || strings.HasPrefix(low, ">") {
			continue
		}
		clean = append(clean, tok)
	}
	// Strip global flags (--json, -j, --api-url <u|=>).
	for len(clean) > 0 && strings.HasPrefix(clean[0], "-") {
		f := strings.ToLower(clean[0])
		switch {
		case f == "--json" || f == "-j":
			clean = clean[1:]
		case f == "--api-url" && len(clean) >= 2:
			clean = clean[2:]
		case strings.HasPrefix(f, "--api-url="):
			clean = clean[1:]
		default:
			return "", "", false
		}
	}
	if len(clean) == 0 {
		return "", "", false
	}

	sub := strings.ToLower(clean[0])
	rest := clean[1:]
	summary := strings.Join(clean, " ")

	switch sub {
	case "memories", "m":
		op := "list"
		if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
			op = strings.ToLower(rest[0])
		}
		switch op {
		case "add":
			return "smash_remember", summary, true
		case "link":
			return "memory_link", summary, true
		case "withdraw":
			return "memory_withdraw", summary, true
		case "history":
			return "smash_trace", summary, true
		case "list", "search", "show":
			return "smash_recall", summary, true
		default:
			return "", "", false
		}
	case "m0-search":
		return "smash_raw", summary, true
	case "threads", "t":
		op := "list"
		if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
			op = strings.ToLower(rest[0])
		}
		if op == "list" || op == "show" {
			return "smash_raw", summary, true
		}
		return "", "", false
	case "working-memory", "wm":
		op := "show"
		if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
			op = strings.ToLower(rest[0])
		}
		switch op {
		case "show":
			return "smash_recall", summary, true
		case "set", "refresh":
			return "smash_remember", summary, true
		default:
			return "", "", false
		}
	case "sql", "backtrace", "closure", "graph", "g":
		return "smash_trace", summary, true
	case "guard":
		return "guard_check", summary, true
	default:
		return "", "", false
	}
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
			  AND (t.session_id=$2 OR t.thread_id=$2 OR ($3 <> '' AND t.thread_id = ($3 || ':' || $2)))
			LIMIT 1`, s.scope, sessID, agent).Scan(&tid)
		if err == nil && tid != "" {
			return tid
		}
		// Explicit session ID has not been imported into sm_threads yet; preserve session_id
		// so syncThreadAgentHits links it deterministically on import rather than attaching to an older workspace thread.
		return ""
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
	return s.listThreadAgentHitsWithQuerier(ctx, s.db, t, limit)
}

func (s *Store) listThreadAgentHitsWithQuerier(ctx context.Context, q dbQuerier, t Thread, limit int) ([]AgentHit, error) {
	if q == nil {
		q = s.db
	}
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
	rawSessKey := strings.TrimPrefix(t.ThreadID, t.SourceKind+":")
	rows, err := q.Query(ctx, `
		SELECT id, agent, transport, action, lane, outcome,
		       workspace, session_id, thread_id, query,
		       matched_docs, withheld_docs, payload_bytes, duration_ms, created_at
		FROM sm_agent_hits
		WHERE scope=$1
		  AND NOT (transport = 'gateway' AND outcome = 'empty')
		  AND (
		      thread_id = $2
		      OR ($3 <> '' AND session_id = $3)
		      OR ($9 <> '' AND session_id = $9)
		      OR (thread_id = '' AND $4 <> '' AND workspace = $4 AND agent = $5 AND created_at BETWEEN $6 AND $7)
		  )
		ORDER BY created_at DESC, id DESC
		LIMIT $8`,
		s.scope, t.ThreadID, t.SessionID, ws, NormalizeAgentID(t.SourceKind), windowStart, windowEnd, limit, rawSessKey)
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

func (s *Store) populateSingleThreadSmashCountWithKnownSteps(ctx context.Context, q dbQuerier, t *Thread, smashStepCount int) {
	if t == nil || t.ThreadID == "" {
		return
	}
	if q == nil {
		q = s.db
	}
	var cnt int
	var lastOut string
	err := q.QueryRow(ctx, `
		SELECT COUNT(*)::int, COALESCE((ARRAY_AGG(outcome ORDER BY id DESC))[1], '')
		FROM sm_agent_hits
		WHERE scope=$1 AND thread_id=$2
		  AND NOT (transport = 'gateway' AND outcome = 'empty')`,
		s.scope, t.ThreadID).Scan(&cnt, &lastOut)
	if err == nil && cnt > 0 {
		t.SmashCallCount = cnt
		t.LastSmashOutcome = lastOut
	}
	if smashStepCount > t.SmashCallCount {
		t.SmashCallCount = smashStepCount
		if t.LastSmashOutcome == "" {
			t.LastSmashOutcome = "hit"
		}
	}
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
		artTbl, aErr := s.artifactReadTable(ctx)
		if aErr != nil {
			artTbl = "pm_hg_artifacts"
		}
		arows, err := s.db.Query(ctx, `
			SELECT session_id, body
			FROM `+artTbl+`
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

// syncThreadAgentHits links any live pre-import AgentHits matching t to t.ThreadID,
// and when a thread still has 0 recorded sm_agent_hits rows, backfills real SmashMem
// tool_call artifacts from Layer E (pm_hg_artifacts) idempotently.
func (s *Store) syncThreadAgentHits(ctx context.Context, t Thread) {
	if strings.TrimSpace(t.ThreadID) == "" {
		return
	}
	agent := NormalizeAgentID(t.SourceKind)
	ws := NormalizeWorkspacePath(t.Workspace)
	rawSessKey := strings.TrimSpace(strings.TrimPrefix(t.ThreadID, t.SourceKind+":"))

	windowStart := nonZeroTime(t.StartedAt).Add(-2 * time.Minute)
	windowEnd := nonZeroTime(t.UpdatedAt).Add(2 * time.Minute)
	if windowEnd.Before(windowStart) {
		windowEnd = windowStart.Add(4 * time.Minute)
	}

	// 1. Link live CLI/MCP hits that arrived during the turn before session import ran.
	_, _ = s.db.Exec(ctx, `
		UPDATE sm_agent_hits
		SET thread_id = $2
		WHERE scope = $1
		  AND thread_id = ''
		  AND NOT (transport = 'gateway' AND outcome = 'empty')
		  AND (
		      ($3 <> '' AND session_id = $3)
		      OR ($4 <> '' AND session_id = $4)
		      OR ($5 <> '' AND agent = $6 AND workspace = $5 AND created_at BETWEEN $7 AND $8)
		  )`,
		s.scope, t.ThreadID, strings.TrimSpace(t.SessionID), rawSessKey, ws, agent, windowStart, windowEnd)

	if strings.TrimSpace(t.SessionID) == "" {
		return
	}

	// 2. If live telemetry already recorded hits for this thread, skip transcript backfill so nothing is double-counted.
	var existing int
	if err := s.db.QueryRow(ctx, `
		SELECT COUNT(*) FROM sm_agent_hits
		WHERE scope = $1 AND thread_id = $2
		  AND NOT (transport = 'gateway' AND outcome = 'empty')`,
		s.scope, t.ThreadID).Scan(&existing); err != nil || existing > 0 {
		return
	}

	artTbl, aErr := s.artifactReadTable(ctx)
	if aErr != nil {
		artTbl = "pm_hg_artifacts"
	}
	rows, err := s.db.Query(ctx, `
		SELECT step_idx, kind, body
		FROM `+artTbl+`
		WHERE scope = $1 AND session_id = $2
		  AND kind IN ('tool_call', 'tool_return')
		ORDER BY step_idx ASC, artifact_id ASC`,
		s.scope, t.SessionID)
	if err != nil {
		return
	}
	type rawStep struct {
		step int
		kind string
		body string
	}
	var steps []rawStep
	for rows.Next() {
		var rs rawStep
		if rows.Scan(&rs.step, &rs.kind, &rs.body) == nil {
			steps = append(steps, rs)
		}
	}
	rows.Close()
	if len(steps) == 0 {
		return
	}

	type parsedHit struct {
		transport string
		action    string
		query     string
		bytes     int
	}
	var hits []parsedHit
	for i, st := range steps {
		if st.kind != "tool_call" {
			continue
		}
		lowTool := strings.ToLower(strings.TrimSpace(extractToolNameFromBody(st.body)))
		// Only backfill shell/CLI invocations (MCP calls are recorded live by smashmemd /mcp).
		if lowTool != "bash" && lowTool != "run_command" && lowTool != "shell" && lowTool != "exec_command" {
			continue
		}
		act, q, ok := ParseSmashMemToolCall(lowTool, st.body)
		if !ok {
			continue
		}
		retBytes := len(st.body)
		for j := i + 1; j < len(steps) && j <= i+3; j++ {
			if steps[j].kind == "tool_return" {
				retBytes = len(steps[j].body)
				break
			}
		}
		hits = append(hits, parsedHit{transport: "cli", action: act, query: q, bytes: retBytes})
	}
	if len(hits) == 0 {
		return
	}

	baseTS := nonZeroTime(t.UpdatedAt)
	startTS := nonZeroTime(t.StartedAt)
	if !startTS.Before(baseTS) {
		startTS = baseTS.Add(-time.Duration(len(hits)) * time.Second)
	}
	span := baseTS.Sub(startTS)
	for i, h := range hits {
		ts := baseTS
		if len(hits) > 1 {
			ts = startTS.Add(time.Duration(int64(span) * int64(i+1) / int64(len(hits))))
		}
		lane := classifyAgentHitLane(h.action, "hit")
		_, _ = s.db.Exec(ctx, `
			INSERT INTO sm_agent_hits (
				scope, agent, transport, action, lane, outcome,
				workspace, session_id, thread_id, query,
				matched_docs, withheld_docs, payload_bytes, duration_ms, created_at
			) VALUES ($1,$2,$3,$4,$5,'hit',$6,$7,$8,$9,'{}','{}',$10,0,$11)`,
			s.scope, agent, h.transport, h.action, lane,
			ws, t.SessionID, t.ThreadID, sanitizeHitQuery(h.query),
			max(0, h.bytes), ts)
	}
}

// BackfillTranscriptAgentHits scans threads updated within the last days window that
// contain SmashMem Layer-E tool_call steps and have 0 recorded sm_agent_hits rows,
// backfilling them idempotently so pre-upgrade or offline CLI calls appear in Memory Flow.
func (s *Store) BackfillTranscriptAgentHits(ctx context.Context, days int) (int, error) {
	if days <= 0 {
		days = 30
	}
	since := time.Now().UTC().AddDate(0, 0, -days)
	artTbl, aErr := s.artifactReadTable(ctx)
	if aErr != nil {
		artTbl = "pm_hg_artifacts"
	}
	rows, err := s.db.Query(ctx, `
		SELECT t.thread_id, t.source_kind, t.session_id, t.workspace, t.started_at, t.updated_at
		FROM sm_threads t
		JOIN pm_sources src ON src.scope = t.scope AND src.source_id = t.source_id
		WHERE t.scope = $1
		  AND NOT src.withdrawn
		  AND t.updated_at >= $2
		  AND t.session_id <> ''
		  AND NOT EXISTS (
		      SELECT 1 FROM sm_agent_hits h
		      WHERE h.scope = t.scope AND h.thread_id = t.thread_id
		        AND NOT (h.transport = 'gateway' AND h.outcome = 'empty')
		  )
		  AND EXISTS (
		      SELECT 1 FROM `+artTbl+` a
		      WHERE a.scope = t.scope AND a.session_id = t.session_id
		        AND a.kind = 'tool_call'
		        AND (a.body ILIKE '%smashmem%' OR a.body ILIKE '%smash_%')
		  )
		ORDER BY t.updated_at DESC
		LIMIT 200`, s.scope, since)
	if err != nil {
		return 0, err
	}
	var candidates []Thread
	for rows.Next() {
		var t Thread
		if rows.Scan(&t.ThreadID, &t.SourceKind, &t.SessionID, &t.Workspace, &t.StartedAt, &t.UpdatedAt) == nil {
			candidates = append(candidates, t)
		}
	}
	rows.Close()
	for _, t := range candidates {
		s.syncThreadAgentHits(ctx, t)
	}
	return len(candidates), nil
}
