package store

import (
	"context"
	"strings"
	"time"
)

// CanonicalLLMTasks defines the ordered 4 task categories surfaced in SmashMem's LLM usage breakdown.
var CanonicalLLMTasks = []string{"distill", "links", "brief", "ask"}

// LLMUsageEntry records one Hybrid LLM request or pre-flight budget block in sm_llm_usage.
type LLMUsageEntry struct {
	ID               int64     `json:"id,omitempty"`
	TaskKind         string    `json:"task_kind"` // distill | links | brief | ask
	Provider         string    `json:"provider,omitempty"`
	Model            string    `json:"model,omitempty"`
	RequestedModel   string    `json:"requested_model,omitempty"`
	TargetID         string    `json:"target_id,omitempty"`
	Status           string    `json:"status"` // ok | error | budget_blocked
	HTTPStatus       int       `json:"http_status,omitempty"`
	InputTokens      int64     `json:"input_tokens"`
	OutputTokens     int64     `json:"output_tokens"`
	CacheReadTokens  int64     `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int64     `json:"cache_write_tokens,omitempty"`
	ReasoningTokens  int64     `json:"reasoning_tokens,omitempty"`
	CostUSD          float64   `json:"cost_usd,omitempty"`
	Priced           bool      `json:"priced,omitempty"`
	DurationMs       float64   `json:"duration_ms,omitempty"`
	ErrorCode        string    `json:"error_code,omitempty"`
	CreatedAt        time.Time `json:"created_at,omitempty"`
}

// LLMTaskUsage aggregates LLM calls, tokens, KV cache hits, cost, and latency for one task category over a window.
type LLMTaskUsage struct {
	Task             string  `json:"task"`
	Calls            int64   `json:"calls"`
	Errors           int64   `json:"errors"`
	BudgetBlocked    int64   `json:"budget_blocked"`
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	CacheHitPct      float64 `json:"cache_hit_pct"`
	ReasoningTokens  int64   `json:"reasoning_tokens"`
	TotalTokens      int64   `json:"total_tokens"`
	CostUSD          float64 `json:"cost_usd"`
	Priced           bool    `json:"priced"`
	AvgLatencyMs     float64 `json:"avg_latency_ms"`
}

// LLMUsageSummary aggregates local sm_llm_usage metrics since a cutoff timestamp.
type LLMUsageSummary struct {
	Since            time.Time      `json:"since"`
	Calls            int64          `json:"calls"`
	Errors           int64          `json:"errors"`
	BudgetBlocked    int64          `json:"budget_blocked"`
	InputTokens      int64          `json:"input_tokens"`
	OutputTokens     int64          `json:"output_tokens"`
	CacheReadTokens  int64          `json:"cache_read_tokens"`
	CacheWriteTokens int64          `json:"cache_write_tokens"`
	CacheHitPct      float64        `json:"cache_hit_pct"`
	ReasoningTokens  int64          `json:"reasoning_tokens"`
	TotalTokens      int64          `json:"total_tokens"`
	CostUSD          float64        `json:"cost_usd"`
	Priced           bool           `json:"priced"`
	LastCallAt       time.Time      `json:"last_call_at,omitempty"`
	ByTask           []LLMTaskUsage `json:"by_task"`
}

// AgentCacheImpact summarizes how SmashMem's gateway/MCP hooks preserved external coding agents'
// prompt KV cache prefixes over a window (0-byte passthroughs vs bounded sticky verified injections).
type AgentCacheImpact struct {
	TotalChecks          int64   `json:"total_checks"`
	ZeroBytePassthroughs int64   `json:"zero_byte_passthroughs"`
	StickyInjections     int64   `json:"sticky_injections"`
	AvgInjectedBytes     int64   `json:"avg_injected_bytes"`
	PassthroughPct       float64 `json:"passthrough_pct"`
}

// LLMUsageBucket represents one time-series bar bucket for stacked prompt + output token timelines.
// PromptTokens is total prompt context (uncached input + cache_read + cache_write); OutputTokens includes ReasoningTokens.
type LLMUsageBucket struct {
	Label           string    `json:"label"`
	Time            time.Time `json:"time,omitempty"`
	Calls           int64     `json:"calls"`
	InputTokens     int64     `json:"input_tokens"`
	PromptTokens    int64     `json:"prompt_tokens"`
	OutputTokens    int64     `json:"output_tokens"`
	CacheReadTokens int64     `json:"cache_read_tokens,omitempty"`
	ReasoningTokens int64     `json:"reasoning_tokens,omitempty"`
	CostUSD         float64   `json:"cost_usd,omitempty"`
}

// EmptyLLMUsageSeries builds the zero-initialized local time-bucket grid for 5h, today, 7d, or 30d.
func EmptyLLMUsageSeries(period string, now time.Time) (bucketKind string, buckets []LLMUsageBucket) {
	localNow := now.In(time.Local)
	y, m, d := localNow.Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, time.Local)

	switch strings.ToLower(strings.TrimSpace(period)) {
	case "5h":
		start := localNow.Add(-5 * time.Hour)
		buckets = make([]LLMUsageBucket, 10)
		for i := range 10 {
			bt := start.Add(time.Duration(i) * 30 * time.Minute)
			buckets[i] = LLMUsageBucket{
				Label: bt.Format("15:04"),
				Time:  bt,
			}
		}
		return "30m", buckets
	case "7d", "week":
		buckets = make([]LLMUsageBucket, 7)
		for i := range 7 {
			bt := today.AddDate(0, 0, -6+i)
			buckets[i] = LLMUsageBucket{
				Label: bt.Format("01/02"),
				Time:  bt,
			}
		}
		return "day", buckets
	case "30d", "month":
		buckets = make([]LLMUsageBucket, 30)
		for i := range 30 {
			bt := today.AddDate(0, 0, -29+i)
			buckets[i] = LLMUsageBucket{
				Label: bt.Format("01/02"),
				Time:  bt,
			}
		}
		return "day", buckets
	default: // "today" | "day"
		buckets = make([]LLMUsageBucket, 24)
		for h := range 24 {
			bt := time.Date(y, m, d, h, 0, 0, 0, time.Local)
			label := time.Date(2000, 1, 1, h, 0, 0, 0, time.UTC).Format("15")
			buckets[h] = LLMUsageBucket{
				Label: label,
				Time:  bt,
			}
		}
		return "hour", buckets
	}
}

// QueryLLMUsageSeries buckets non-blocked sm_llm_usage rows across the requested period's timeline grid.
func (s *Store) QueryLLMUsageSeries(ctx context.Context, period string, now time.Time) (string, []LLMUsageBucket, error) {
	bucketKind, buckets := EmptyLLMUsageSeries(period, now)
	if len(buckets) == 0 {
		return bucketKind, buckets, nil
	}
	since := buckets[0].Time
	rows, err := s.DB().Query(ctx, `
		SELECT
			input_tokens,
			output_tokens,
			cache_read_tokens,
			cache_write_tokens,
			reasoning_tokens,
			CASE WHEN priced THEN cost_usd ELSE 0 END,
			created_at
		FROM sm_llm_usage
		WHERE scope = $1 AND created_at >= $2 AND status <> 'budget_blocked'
		ORDER BY created_at ASC`,
		s.Scope(), since)
	if err != nil {
		return bucketKind, buckets, err
	}
	defer rows.Close()

	dayIndex := map[string]int{}
	if bucketKind == "day" {
		for i, b := range buckets {
			dayIndex[b.Time.In(time.Local).Format("2006-01-02")] = i
		}
	}

	for rows.Next() {
		var (
			inTok, outTok, crTok, cwTok, reasonTok int64
			cost                                   float64
			ts                                     time.Time
		)
		if err := rows.Scan(&inTok, &outTok, &crTok, &cwTok, &reasonTok, &cost, &ts); err != nil {
			return bucketKind, buckets, err
		}
		localTS := ts.In(time.Local)
		idx := -1
		switch bucketKind {
		case "30m":
			idx = int(localTS.Sub(since) / (30 * time.Minute))
			if idx >= len(buckets) {
				idx = len(buckets) - 1
			}
		case "hour":
			idx = localTS.Hour()
		case "day":
			if di, ok := dayIndex[localTS.Format("2006-01-02")]; ok {
				idx = di
			}
		}
		if idx < 0 || idx >= len(buckets) {
			continue
		}
		promptTok := max(inTok, crTok+cwTok)
		b := &buckets[idx]
		b.Calls++
		b.InputTokens += inTok
		b.PromptTokens += promptTok
		b.OutputTokens += outTok
		b.CacheReadTokens += crTok
		b.ReasoningTokens += reasonTok
		b.CostUSD += cost
	}
	return bucketKind, buckets, rows.Err()
}

// ComputePromptCacheHitPct returns the KV cache hit percentage (0..100) for prompt tokens.
// When inputExcludesCache is true (Magpie /v1/magpie/usage accounting), total prompt context is
// input + cacheRead + cacheWrite; when false (OpenAI /chat/completions where prompt_tokens already
// includes cached_tokens), total prompt context is max(input, cacheRead + cacheWrite).
func ComputePromptCacheHitPct(input, cacheRead, cacheWrite int64, inputExcludesCache bool) float64 {
	in := max(int64(0), input)
	cr := max(int64(0), cacheRead)
	cw := max(int64(0), cacheWrite)
	if cr == 0 {
		return 0
	}
	denom := in
	if inputExcludesCache || cr+cw > in {
		denom = in + cr + cw
	}
	if denom <= 0 {
		return 0
	}
	pct := 100.0 * float64(cr) / float64(denom)
	if pct > 100 {
		return 100
	}
	return pct
}

func normalizeLLMTaskKind(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "distill", "llm_distill":
		return "distill"
	case "links", "llm_links":
		return "links"
	case "brief", "llm_brief":
		return "brief"
	case "ask", "llm_ask":
		return "ask"
	default:
		s := strings.ToLower(strings.TrimSpace(raw))
		if s == "" {
			return "ask"
		}
		return s
	}
}

func normalizeLLMUsageStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "ok":
		return "ok"
	case "budget_blocked":
		return "budget_blocked"
	default:
		return "error"
	}
}

// RecordLLMUsage inserts a single row into sm_llm_usage for the store's scope.
func (s *Store) RecordLLMUsage(ctx context.Context, in LLMUsageEntry) error {
	ts := in.CreatedAt
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	task := normalizeLLMTaskKind(in.TaskKind)
	status := normalizeLLMUsageStatus(in.Status)
	_, err := s.DB().Exec(ctx, `
		INSERT INTO sm_llm_usage (
			scope, task_kind, provider, model, requested_model, target_id,
			status, http_status, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens,
			reasoning_tokens, cost_usd, priced, duration_ms, error_code, created_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)`,
		s.Scope(),
		task,
		strings.TrimSpace(in.Provider),
		strings.TrimSpace(in.Model),
		strings.TrimSpace(in.RequestedModel),
		strings.TrimSpace(in.TargetID),
		status,
		in.HTTPStatus,
		max(int64(0), in.InputTokens),
		max(int64(0), in.OutputTokens),
		max(int64(0), in.CacheReadTokens),
		max(int64(0), in.CacheWriteTokens),
		max(int64(0), in.ReasoningTokens),
		max(0.0, in.CostUSD),
		in.Priced,
		max(0.0, in.DurationMs),
		ScrubSecretPatterns(strings.TrimSpace(in.ErrorCode)),
		ts,
	)
	return err
}

// QueryLLMUsage aggregates sm_llm_usage rows created at or after `since` for the store's scope.
// Pre-flight `budget_blocked` rows increment BudgetBlocked without inflating upstream HTTP `Calls`.
func (s *Store) QueryLLMUsage(ctx context.Context, since time.Time) (LLMUsageSummary, error) {
	out := LLMUsageSummary{
		Since:  since,
		ByTask: make([]LLMTaskUsage, 0, len(CanonicalLLMTasks)),
	}
	byTask := make(map[string]*LLMTaskUsage, len(CanonicalLLMTasks))
	order := make([]string, 0, len(CanonicalLLMTasks)+1)
	for _, tk := range CanonicalLLMTasks {
		cp := &LLMTaskUsage{Task: tk}
		byTask[tk] = cp
		order = append(order, tk)
	}

	rows, err := s.DB().Query(ctx, `
		SELECT
			task_kind,
			COUNT(*) FILTER (WHERE status <> 'budget_blocked') AS calls,
			COUNT(*) FILTER (WHERE status = 'error') AS errors,
			COUNT(*) FILTER (WHERE status = 'budget_blocked') AS blocked,
			COALESCE(SUM(input_tokens), 0) AS input_tokens,
			COALESCE(SUM(output_tokens), 0) AS output_tokens,
			COALESCE(SUM(cache_read_tokens), 0) AS cache_read_tokens,
			COALESCE(SUM(cache_write_tokens), 0) AS cache_write_tokens,
			COALESCE(SUM(reasoning_tokens), 0) AS reasoning_tokens,
			COALESCE(SUM(cost_usd) FILTER (WHERE priced), 0) AS cost_usd,
			BOOL_OR(priced) AS any_priced,
			COALESCE(AVG(duration_ms) FILTER (WHERE status <> 'budget_blocked'), 0) AS avg_latency_ms,
			MAX(created_at) FILTER (WHERE status <> 'budget_blocked') AS last_call_at
		FROM sm_llm_usage
		WHERE scope = $1 AND created_at >= $2
		GROUP BY task_kind`,
		s.Scope(), since)
	if err != nil {
		return out, err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			tk       string
			row      LLMTaskUsage
			anyPrice *bool
			lastAt   *time.Time
		)
		if err := rows.Scan(
			&tk,
			&row.Calls,
			&row.Errors,
			&row.BudgetBlocked,
			&row.InputTokens,
			&row.OutputTokens,
			&row.CacheReadTokens,
			&row.CacheWriteTokens,
			&row.ReasoningTokens,
			&row.CostUSD,
			&anyPrice,
			&row.AvgLatencyMs,
			&lastAt,
		); err != nil {
			return out, err
		}
		tk = normalizeLLMTaskKind(tk)
		row.Task = tk
		row.TotalTokens = row.InputTokens + row.OutputTokens
		row.CacheHitPct = ComputePromptCacheHitPct(row.InputTokens, row.CacheReadTokens, row.CacheWriteTokens, false)
		if anyPrice != nil && *anyPrice {
			row.Priced = true
		}
		dst, exists := byTask[tk]
		if !exists {
			cp := row
			byTask[tk] = &cp
			order = append(order, tk)
		} else {
			dst.Calls += row.Calls
			dst.Errors += row.Errors
			dst.BudgetBlocked += row.BudgetBlocked
			dst.InputTokens += row.InputTokens
			dst.OutputTokens += row.OutputTokens
			dst.CacheReadTokens += row.CacheReadTokens
			dst.CacheWriteTokens += row.CacheWriteTokens
			dst.ReasoningTokens += row.ReasoningTokens
			dst.TotalTokens += row.TotalTokens
			dst.CostUSD += row.CostUSD
			dst.Priced = dst.Priced || row.Priced
			dst.CacheHitPct = ComputePromptCacheHitPct(dst.InputTokens, dst.CacheReadTokens, dst.CacheWriteTokens, false)
			if dst.AvgLatencyMs == 0 {
				dst.AvgLatencyMs = row.AvgLatencyMs
			}
		}

		out.Calls += row.Calls
		out.Errors += row.Errors
		out.BudgetBlocked += row.BudgetBlocked
		out.InputTokens += row.InputTokens
		out.OutputTokens += row.OutputTokens
		out.CacheReadTokens += row.CacheReadTokens
		out.CacheWriteTokens += row.CacheWriteTokens
		out.ReasoningTokens += row.ReasoningTokens
		out.TotalTokens += row.TotalTokens
		out.CostUSD += row.CostUSD
		out.Priced = out.Priced || row.Priced
		if lastAt != nil && lastAt.After(out.LastCallAt) {
			out.LastCallAt = *lastAt
		}
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	out.CacheHitPct = ComputePromptCacheHitPct(out.InputTokens, out.CacheReadTokens, out.CacheWriteTokens, false)

	for _, tk := range order {
		out.ByTask = append(out.ByTask, *byTask[tk])
	}
	return out, nil
}

// QueryAgentCacheImpact summarizes SmashMem's prompt-cache preservation across external coding agent
// hooks/MCP checks since `since` (0-byte passthrough checks vs bounded sticky verified injections).
func (s *Store) QueryAgentCacheImpact(ctx context.Context, since time.Time) (AgentCacheImpact, error) {
	var out AgentCacheImpact
	var avgBytes float64
	err := s.DB().QueryRow(ctx, `
		SELECT
			COUNT(*) FILTER (WHERE lane IN ('verified', 'passthrough')) AS total_checks,
			COUNT(*) FILTER (WHERE lane = 'passthrough' OR (lane = 'verified' AND payload_bytes = 0)) AS zero_byte_passthroughs,
			COUNT(*) FILTER (WHERE lane = 'verified' AND payload_bytes > 0) AS sticky_injections,
			COALESCE(AVG(payload_bytes) FILTER (WHERE lane = 'verified' AND payload_bytes > 0), 0) AS avg_injected_bytes
		FROM sm_agent_hits
		WHERE scope = $1 AND created_at >= $2`,
		s.Scope(), since).Scan(
		&out.TotalChecks,
		&out.ZeroBytePassthroughs,
		&out.StickyInjections,
		&avgBytes,
	)
	if err != nil {
		return out, err
	}
	out.AvgInjectedBytes = int64(avgBytes + 0.5)
	if out.TotalChecks > 0 {
		out.PassthroughPct = 100.0 * float64(out.ZeroBytePassthroughs) / float64(out.TotalChecks)
	}
	return out, nil
}

// RollingWindowResetTime computes when enough older local usage rows inside [since, now]
// will age out of a rolling `windowDur` so remaining usage drops strictly below `maxTokens` and `maxCostUSD`.
func (s *Store) RollingWindowResetTime(ctx context.Context, since time.Time, windowDur time.Duration, maxTokens int64, maxCostUSD float64) time.Time {
	rows, err := s.DB().Query(ctx, `
		SELECT input_tokens + output_tokens, CASE WHEN priced THEN cost_usd ELSE 0 END, created_at
		FROM sm_llm_usage
		WHERE scope = $1 AND created_at >= $2 AND status <> 'budget_blocked'
		ORDER BY created_at DESC`,
		s.Scope(), since)
	if err != nil {
		return time.Time{}
	}
	defer rows.Close()

	var (
		accTok  int64
		accCost float64
	)
	for rows.Next() {
		var (
			tok  int64
			cost float64
			ts   time.Time
		)
		if err := rows.Scan(&tok, &cost, &ts); err != nil {
			return time.Time{}
		}
		accTok += tok
		accCost += cost
		tokTripped := maxTokens > 0 && accTok >= maxTokens
		costTripped := maxCostUSD > 0 && accCost+1e-12 >= maxCostUSD
		if tokTripped || costTripped {
			return ts.Add(windowDur)
		}
	}
	return time.Time{}
}
