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
	ID              int64     `json:"id,omitempty"`
	TaskKind        string    `json:"task_kind"` // distill | links | brief | ask
	Provider        string    `json:"provider,omitempty"`
	Model           string    `json:"model,omitempty"`
	RequestedModel  string    `json:"requested_model,omitempty"`
	TargetID        string    `json:"target_id,omitempty"`
	Status          string    `json:"status"` // ok | error | budget_blocked
	HTTPStatus      int       `json:"http_status,omitempty"`
	InputTokens     int64     `json:"input_tokens"`
	OutputTokens    int64     `json:"output_tokens"`
	CacheReadTokens int64     `json:"cache_read_tokens,omitempty"`
	ReasoningTokens int64     `json:"reasoning_tokens,omitempty"`
	CostUSD         float64   `json:"cost_usd,omitempty"`
	Priced          bool      `json:"priced,omitempty"`
	DurationMs      float64   `json:"duration_ms,omitempty"`
	ErrorCode       string    `json:"error_code,omitempty"`
	CreatedAt       time.Time `json:"created_at,omitempty"`
}

// LLMTaskUsage aggregates LLM calls, tokens, cost, and latency for one task category over a window.
type LLMTaskUsage struct {
	Task            string  `json:"task"`
	Calls           int64   `json:"calls"`
	Errors          int64   `json:"errors"`
	BudgetBlocked   int64   `json:"budget_blocked"`
	InputTokens     int64   `json:"input_tokens"`
	OutputTokens    int64   `json:"output_tokens"`
	CacheReadTokens int64   `json:"cache_read_tokens"`
	ReasoningTokens int64   `json:"reasoning_tokens"`
	TotalTokens     int64   `json:"total_tokens"`
	CostUSD         float64 `json:"cost_usd"`
	Priced          bool    `json:"priced"`
	AvgLatencyMs    float64 `json:"avg_latency_ms"`
}

// LLMUsageSummary aggregates local sm_llm_usage metrics since a cutoff timestamp.
type LLMUsageSummary struct {
	Since           time.Time      `json:"since"`
	Calls           int64          `json:"calls"`
	Errors          int64          `json:"errors"`
	BudgetBlocked   int64          `json:"budget_blocked"`
	InputTokens     int64          `json:"input_tokens"`
	OutputTokens    int64          `json:"output_tokens"`
	CacheReadTokens int64          `json:"cache_read_tokens"`
	ReasoningTokens int64          `json:"reasoning_tokens"`
	TotalTokens     int64          `json:"total_tokens"`
	CostUSD         float64        `json:"cost_usd"`
	Priced          bool           `json:"priced"`
	LastCallAt      time.Time      `json:"last_call_at,omitempty"`
	ByTask          []LLMTaskUsage `json:"by_task"`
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
			status, http_status, input_tokens, output_tokens, cache_read_tokens,
			reasoning_tokens, cost_usd, priced, duration_ms, error_code, created_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`,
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
			dst.ReasoningTokens += row.ReasoningTokens
			dst.TotalTokens += row.TotalTokens
			dst.CostUSD += row.CostUSD
			dst.Priced = dst.Priced || row.Priced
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

	for _, tk := range order {
		out.ByTask = append(out.ByTask, *byTask[tk])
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
