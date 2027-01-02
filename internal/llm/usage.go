package llm

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/store"
)

// ErrLLMBudgetExceeded is matched via errors.Is whenever a Pre-Flight guardrail or upstream 429 blocks an LLM call.
var ErrLLMBudgetExceeded = errors.New("llm budget limit exceeded")

// BudgetExceededError carries structured details about which guardrail or upstream cooldown blocked an LLM request.
type BudgetExceededError struct {
	Reason   string    `json:"reason"` // max_tokens | max_cost_usd | quota_window | upstream_rate_or_quota_limit
	Message  string    `json:"message"`
	ResetsAt time.Time `json:"resets_at,omitempty"`
}

func (e *BudgetExceededError) Error() string {
	if e == nil {
		return ErrLLMBudgetExceeded.Error()
	}
	if e.Message != "" {
		return e.Message
	}
	return ErrLLMBudgetExceeded.Error()
}

func (e *BudgetExceededError) Is(target error) bool {
	return target == ErrLLMBudgetExceeded
}

// UsageTotals summarizes aggregated call, token, and USD metrics for a requested time window.
type UsageTotals struct {
	Calls           int64     `json:"calls"`
	Errors          int64     `json:"errors"`
	BudgetBlocked   int64     `json:"budget_blocked"`
	InputTokens     int64     `json:"input_tokens"`
	OutputTokens    int64     `json:"output_tokens"`
	CacheReadTokens int64     `json:"cache_read_tokens"`
	ReasoningTokens int64     `json:"reasoning_tokens"`
	TotalTokens     int64     `json:"total_tokens"`
	CostUSD         float64   `json:"cost_usd"`
	Priced          bool      `json:"priced"`
	LastCallAt      time.Time `json:"last_call_at,omitempty"`
}

// BudgetStatus reports the live evaluation of SmashMem's configured LLM guardrails and upstream 429 latch.
type BudgetStatus struct {
	Enabled           bool      `json:"enabled"`
	Window            string    `json:"window"`
	MaxTokens         int64     `json:"max_tokens,omitempty"`
	UsedTokens        int64     `json:"used_tokens"`
	MaxCostUSD        float64   `json:"max_cost_usd,omitempty"`
	UsedCostUSD       float64   `json:"used_cost_usd"`
	PricedAvailable   bool      `json:"priced_available"`
	StopAtWindowPct   int       `json:"stop_at_window_pct,omitempty"`
	QuotaProvider     string    `json:"quota_provider,omitempty"`
	MaxWindowUsedPct  float64   `json:"max_window_used_pct,omitempty"`
	ActiveWindowLabel string    `json:"active_window_label,omitempty"`
	Tripped           bool      `json:"tripped"`
	TripReason        string    `json:"trip_reason,omitempty"`
	TripMessage       string    `json:"trip_message,omitempty"`
	ResetsAt          time.Time `json:"resets_at,omitempty"`
	MagpieKeyID       string    `json:"magpie_key_id,omitempty"`
	MagpieLimitSynced bool      `json:"magpie_limit_synced"`
}

// UsageSnapshot is the unified response payload for GET /api/v1/llm/usage, CLI, and Desktop Settings › AI Models.
type UsageSnapshot struct {
	Period   string               `json:"period"` // 5h | today | 7d | 30d
	Since    time.Time            `json:"since"`
	Provider string               `json:"provider"`
	Model    string               `json:"model"`
	Source   string               `json:"source"` // magpie+local | local
	Totals   UsageTotals          `json:"totals"`
	ByTask   []store.LLMTaskUsage `json:"by_task"`
	Quotas   []MagpieQuotaCard    `json:"quotas,omitempty"`
	Budget   BudgetStatus         `json:"budget"`
}

func isMagpieConfig(cfg config.LLMConfig) bool {
	if strings.EqualFold(strings.TrimSpace(cfg.Provider), "magpie") {
		return true
	}
	return strings.Contains(strings.ToLower(cfg.BaseURL), ":3425")
}

func normalizeUsageViewPeriod(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "5h":
		return "5h"
	case "7d", "week":
		return "7d"
	case "30d", "month":
		return "30d"
	default:
		return "today"
	}
}

func startOfLocalDay(now time.Time) time.Time {
	loc := now.Location()
	y, m, d := now.In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, loc)
}

func windowBounds(window string, now time.Time) (since time.Time, resetsAt time.Time) {
	switch strings.ToLower(strings.TrimSpace(window)) {
	case "5h":
		return now.Add(-5 * time.Hour), time.Time{}
	case "week", "7d":
		today := startOfLocalDay(now)
		return today.AddDate(0, 0, -6), today.AddDate(0, 0, 1)
	case "month", "30d":
		today := startOfLocalDay(now)
		return today.AddDate(0, 0, -29), today.AddDate(0, 0, 1)
	default: // "day" | "today"
		today := startOfLocalDay(now)
		return today, today.AddDate(0, 0, 1)
	}
}

func viewPeriodSince(period string, now time.Time) time.Time {
	switch normalizeUsageViewPeriod(period) {
	case "5h":
		return now.Add(-5 * time.Hour)
	case "7d":
		return startOfLocalDay(now).AddDate(0, 0, -6)
	case "30d":
		return startOfLocalDay(now).AddDate(0, 0, -29)
	default:
		return startOfLocalDay(now)
	}
}

func (svc *Service) endpointSupportsPricing(ctx context.Context, cfg config.LLMConfig) bool {
	if isMagpieConfig(cfg) {
		return true
	}
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return false
	}
	cat, err := svc.magpie.FetchCatalog(ctx, cfg.BaseURL, cfg.APIKey, false)
	if err != nil || len(cat) == 0 {
		return false
	}
	if mm, ok := cat[strings.TrimSpace(cfg.Model)]; ok && mm.Pricing.HasPricing {
		return true
	}
	for _, mm := range cat {
		if mm.Pricing.HasPricing {
			return true
		}
	}
	return false
}

// ApplyConfigWithLimits validates pricing constraints, provisions/reuses a dedicated Magpie gateway key
// when connected to loopback Magpie, syncs periodic limits onto that key, and updates live service config.
func (svc *Service) ApplyConfigWithLimits(ctx context.Context, next config.LLMConfig) (config.LLMConfig, bool, error) {
	next.Limits = next.Limits.Normalize()
	if next.Limits.PeriodicActive() && next.Limits.MaxCostUSD > 0 {
		if !svc.endpointSupportsPricing(ctx, next) {
			return next, false, fmt.Errorf("USD limit requires a priced gateway such as Magpie; use Token limit for unpriced OpenAI-compatible endpoints")
		}
	}

	synced := false
	if isMagpieConfig(next) && next.Enabled && strings.TrimSpace(next.BaseURL) != "" {
		_, _ = svc.magpie.FetchCatalog(ctx, next.BaseURL, next.APIKey, false)
		keyID, apiKey, _, kerr := EnsureMagpieGatewayKey(ctx, next.BaseURL, next.MagpieKeyID, next.APIKey)
		if kerr == nil {
			if keyID != "" {
				next.MagpieKeyID = keyID
			}
			if apiKey != "" {
				next.APIKey = apiKey
			}
		}
		if next.MagpieKeyID != "" {
			if ok, serr := SyncMagpieGatewayKeyLimit(ctx, next.BaseURL, next.MagpieKeyID, next.Limits); serr == nil && ok {
				synced = true
			}
		}
	}

	svc.UpdateConfig(next)
	if isMagpieConfig(next) && next.Enabled && strings.TrimSpace(next.BaseURL) != "" {
		_, _ = svc.magpie.FetchCatalog(ctx, next.BaseURL, next.APIKey, false)
	}
	svc.mu.Lock()
	svc.magpieLimitSynced = synced
	svc.mu.Unlock()
	return next, synced, nil
}

func (svc *Service) setLatch(until time.Time, msg string) {
	svc.mu.Lock()
	defer svc.mu.Unlock()
	svc.latchUntil = until
	svc.latchMessage = msg
}

func (svc *Service) clearLatch() {
	svc.mu.Lock()
	defer svc.mu.Unlock()
	svc.latchUntil = time.Time{}
	svc.latchMessage = ""
}

func (svc *Service) activeLatch(now time.Time) (bool, time.Time, string) {
	svc.mu.RLock()
	defer svc.mu.RUnlock()
	if !svc.latchUntil.IsZero() && now.Before(svc.latchUntil) {
		return true, svc.latchUntil, svc.latchMessage
	}
	return false, time.Time{}, ""
}

func parseRetryAfter(h http.Header, now time.Time) time.Time {
	if h == nil {
		return now.Add(5 * time.Minute)
	}
	raw := strings.TrimSpace(h.Get("Retry-After"))
	if raw == "" {
		return now.Add(5 * time.Minute)
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		if secs > 24*3600 {
			secs = 24 * 3600
		}
		return now.Add(time.Duration(secs) * time.Second)
	}
	if t, err := http.ParseTime(raw); err == nil && t.After(now) {
		return t
	}
	return now.Add(5 * time.Minute)
}

func resolveTargetQuotaProvider(cfg config.LLMConfig, catalog map[string]MagpieModel) string {
	if explicit := strings.ToLower(strings.TrimSpace(cfg.Limits.QuotaProvider)); explicit != "" {
		return explicit
	}
	modelID := strings.TrimSpace(cfg.Model)
	if mm, ok := catalog[modelID]; ok && strings.TrimSpace(mm.OwnedBy) != "" {
		return strings.ToLower(strings.TrimSpace(mm.OwnedBy))
	}
	if idx := strings.IndexByte(modelID, '/'); idx > 0 {
		prefix := strings.ToLower(strings.TrimSpace(modelID[:idx]))
		if prefix != "auto" && prefix != "group" {
			return prefix
		}
	}
	return ""
}

func evaluateQuotaWindowStop(
	cfg config.LLMConfig,
	cards []MagpieQuotaCard,
	catalog map[string]MagpieModel,
	now time.Time,
) (maxUsed float64, activeLabel string, tripped bool, msg string, resetsAt time.Time) {
	stopPct := cfg.Limits.StopAtWindowPct
	target := resolveTargetQuotaProvider(cfg, catalog)
	if target == "" {
		return 0, "", false, "", time.Time{}
	}

	byProvider := map[string][]MagpieQuotaCard{}
	var providerOrder []string
	for _, c := range cards {
		if len(c.Windows) == 0 || c.Provider == "" {
			continue
		}
		if target == "any" {
			if c.LastServedAt.IsZero() || now.Sub(c.LastServedAt) > 24*time.Hour {
				continue
			}
		} else if c.Provider != target {
			continue
		}
		if _, seen := byProvider[c.Provider]; !seen {
			providerOrder = append(providerOrder, c.Provider)
		}
		byProvider[c.Provider] = append(byProvider[c.Provider], c)
	}

	for _, prov := range providerOrder {
		accts := byProvider[prov]
		hasHealthyAccount := false
		var provMaxUsed float64
		var provWinName string
		var provEarliestReset time.Time

		for _, acct := range accts {
			acctTripped := false
			for _, w := range acct.Windows {
				if w.UsedPct > maxUsed {
					maxUsed = w.UsedPct
					activeLabel = fmt.Sprintf("%s · %s", acct.Name, w.Name)
				}
				if stopPct > 0 && w.UsedPct >= float64(stopPct) {
					acctTripped = true
					if w.UsedPct >= provMaxUsed {
						provMaxUsed = w.UsedPct
						provWinName = fmt.Sprintf("%s (%s)", acct.Name, w.Name)
					}
					if !w.ResetsAt.IsZero() && (provEarliestReset.IsZero() || w.ResetsAt.Before(provEarliestReset)) {
						provEarliestReset = w.ResetsAt
					}
				}
			}
			if !acctTripped {
				hasHealthyAccount = true
			}
		}

		if stopPct > 0 && len(accts) > 0 && !hasHealthyAccount {
			reasonMsg := fmt.Sprintf("Magpie subscription window %s reached %.0f%% (stop-loss %d%%)", provWinName, provMaxUsed, stopPct)
			if !provEarliestReset.IsZero() {
				reasonMsg += fmt.Sprintf("; resets at %s", provEarliestReset.In(time.Local).Format("15:04"))
			}
			return maxUsed, activeLabel, true, reasonMsg, provEarliestReset
		}
	}
	return maxUsed, activeLabel, false, "", time.Time{}
}

func (svc *Service) evaluateBudget(ctx context.Context, cfg config.LLMConfig, taskKind string, refresh bool) (BudgetStatus, *BudgetExceededError) {
	now := time.Now()
	lim := cfg.Limits.Normalize()
	svc.mu.RLock()
	limitSynced := svc.magpieLimitSynced
	svc.mu.RUnlock()

	pricedAvail := isMagpieConfig(cfg)
	if !pricedAvail && taskKind == "status" {
		if cat, ok := svc.magpie.CachedCatalog(cfg.BaseURL); ok {
			for _, mm := range cat {
				if mm.Pricing.HasPricing {
					pricedAvail = true
					break
				}
			}
		} else if refresh {
			pricedAvail = svc.endpointSupportsPricing(ctx, cfg)
		}
	}
	winName := lim.Window
	if winName == "" {
		winName = "day"
	}
	st := BudgetStatus{
		Enabled:           lim.Active(),
		Window:            winName,
		MaxTokens:         lim.MaxTokens,
		MaxCostUSD:        lim.MaxCostUSD,
		PricedAvailable:   pricedAvail,
		StopAtWindowPct:   lim.StopAtWindowPct,
		QuotaProvider:     lim.QuotaProvider,
		MagpieKeyID:       cfg.MagpieKeyID,
		MagpieLimitSynced: limitSynced,
	}

	// 1. Evaluate periodic Token / USD ceiling when active (or compute current window usage when limits exist).
	checkWindow := winName
	if checkWindow == "off" {
		checkWindow = "day"
	}
	since, resetsAt := windowBounds(checkWindow, now)
	if svc.store != nil {
		if local, err := svc.store.QueryLLMUsage(ctx, since); err == nil {
			st.UsedTokens = local.TotalTokens
			st.UsedCostUSD = local.CostUSD
		}
	}
	if isMagpieConfig(cfg) && checkWindow != "5h" && (lim.PeriodicActive() || taskKind == "status") {
		if mp, found, err := svc.magpie.FetchUsage(ctx, cfg.BaseURL, cfg.APIKey, checkWindow, refresh); err == nil && found {
			if mp.TotalTokens > st.UsedTokens {
				st.UsedTokens = mp.TotalTokens
			}
			if mp.CostUSD > st.UsedCostUSD {
				st.UsedCostUSD = mp.CostUSD
			}
		}
	}

	if lim.PeriodicActive() {
		if lim.MaxTokens > 0 && st.UsedTokens >= lim.MaxTokens {
			msg := fmt.Sprintf("LLM %s token limit reached (%d / %d tokens) — adjust in Settings › AI Models", lim.Window, st.UsedTokens, lim.MaxTokens)
			st.Tripped = true
			st.TripReason = "max_tokens"
			st.TripMessage = msg
			st.ResetsAt = resetsAt
			return st, &BudgetExceededError{Reason: "max_tokens", Message: msg, ResetsAt: resetsAt}
		}
		if lim.MaxCostUSD > 0 && st.UsedCostUSD+1e-12 >= lim.MaxCostUSD {
			msg := fmt.Sprintf("LLM %s spend limit reached ($%.4f / $%.4f) — adjust in Settings › AI Models", lim.Window, st.UsedCostUSD, lim.MaxCostUSD)
			st.Tripped = true
			st.TripReason = "max_cost_usd"
			st.TripMessage = msg
			st.ResetsAt = resetsAt
			return st, &BudgetExceededError{Reason: "max_cost_usd", Message: msg, ResetsAt: resetsAt}
		}
	}

	// 2. Evaluate Magpie subscription/plan window % stop-loss (independent of Window="off").
	if isMagpieConfig(cfg) && ((lim.Enabled && lim.StopAtWindowPct > 0) || taskKind == "status") {
		cards, qerr := svc.magpie.FetchQuotas(ctx, cfg.BaseURL, cfg.APIKey, refresh)
		if qerr == nil && len(cards) > 0 {
			cat, _ := svc.magpie.FetchCatalog(ctx, cfg.BaseURL, cfg.APIKey, false)
			maxUsed, label, tripped, msg, qReset := evaluateQuotaWindowStop(cfg, cards, cat, now)
			st.MaxWindowUsedPct = maxUsed
			st.ActiveWindowLabel = label
			if lim.Enabled && lim.StopAtWindowPct > 0 && tripped {
				st.Tripped = true
				st.TripReason = "quota_window"
				st.TripMessage = msg
				st.ResetsAt = qReset
				return st, &BudgetExceededError{Reason: "quota_window", Message: msg, ResetsAt: qReset}
			}
		}
	}

	// 3. Evaluate upstream HTTP 429 cooldown latch.
	if latched, until, lmsg := svc.activeLatch(now); latched {
		if lmsg == "" {
			lmsg = fmt.Sprintf("Upstream LLM gateway returned HTTP 429 (paused until %s)", until.In(time.Local).Format("15:04:05"))
		}
		st.Tripped = true
		st.TripReason = "upstream_rate_or_quota_limit"
		st.TripMessage = lmsg
		st.ResetsAt = until
		// Manual Ask is allowed to probe live during an upstream-429 latch when local limits are not exceeded.
		if taskKind != "ask" {
			return st, &BudgetExceededError{Reason: "upstream_rate_or_quota_limit", Message: lmsg, ResetsAt: until}
		}
	}

	return st, nil
}

// Usage returns the merged Magpie + local sm_llm_usage telemetry and live BudgetStatus for a period.
func (svc *Service) Usage(ctx context.Context, period string, refresh bool) (UsageSnapshot, error) {
	cfg := svc.configSnapshot()
	normPeriod := normalizeUsageViewPeriod(period)
	now := time.Now()
	since := viewPeriodSince(normPeriod, now)

	provider := cfg.Provider
	if provider == "" {
		if isMagpieConfig(cfg) {
			provider = "magpie"
		} else {
			provider = "openai"
		}
	}

	snap := UsageSnapshot{
		Period:   normPeriod,
		Since:    since,
		Provider: provider,
		Model:    cfg.Model,
		Source:   "local",
	}

	if svc.store != nil {
		local, err := svc.store.QueryLLMUsage(ctx, since)
		if err != nil {
			return snap, err
		}
		snap.ByTask = local.ByTask
		snap.Totals = UsageTotals{
			Calls:           local.Calls,
			Errors:          local.Errors,
			BudgetBlocked:   local.BudgetBlocked,
			InputTokens:     local.InputTokens,
			OutputTokens:    local.OutputTokens,
			CacheReadTokens: local.CacheReadTokens,
			ReasoningTokens: local.ReasoningTokens,
			TotalTokens:     local.TotalTokens,
			CostUSD:         local.CostUSD,
			Priced:          local.Priced,
			LastCallAt:      local.LastCallAt,
		}
	}

	if isMagpieConfig(cfg) && strings.TrimSpace(cfg.BaseURL) != "" {
		_, _ = svc.magpie.FetchCatalog(ctx, cfg.BaseURL, cfg.APIKey, refresh)
		if normPeriod != "5h" {
			if mp, found, err := svc.magpie.FetchUsage(ctx, cfg.BaseURL, cfg.APIKey, normPeriod, refresh); err == nil && found {
				snap.Source = "magpie+local"
				if !mp.Since.IsZero() {
					snap.Since = mp.Since
				}
				snap.Totals.Calls = max(snap.Totals.Calls, mp.Calls)
				snap.Totals.Errors = max(snap.Totals.Errors, mp.Errors)
				snap.Totals.InputTokens = max(snap.Totals.InputTokens, mp.InputTokens)
				snap.Totals.OutputTokens = max(snap.Totals.OutputTokens, mp.OutputTokens)
				snap.Totals.CacheReadTokens = max(snap.Totals.CacheReadTokens, mp.CacheReadTokens)
				snap.Totals.ReasoningTokens = max(snap.Totals.ReasoningTokens, mp.ReasoningTokens)
				snap.Totals.TotalTokens = snap.Totals.InputTokens + snap.Totals.OutputTokens
				if mp.CostUSD > snap.Totals.CostUSD {
					snap.Totals.CostUSD = mp.CostUSD
				}
				if mp.Calls > 0 && mp.UnpricedCalls < mp.Calls {
					snap.Totals.Priced = true
				} else if mp.CostUSD > 0 {
					snap.Totals.Priced = true
				}
				if mp.LastCallAt.After(snap.Totals.LastCallAt) {
					snap.Totals.LastCallAt = mp.LastCallAt
				}
			}
		}
		if cards, err := svc.magpie.FetchQuotas(ctx, cfg.BaseURL, cfg.APIKey, refresh); err == nil {
			for _, c := range cards {
				if len(c.Windows) > 0 {
					snap.Quotas = append(snap.Quotas, c)
				}
			}
		}
	}

	budget, _ := svc.evaluateBudget(ctx, cfg, "status", false)
	snap.Budget = budget

	if normPeriod == "today" {
		svc.updateQuickSummary(snap.Totals.TotalTokens, snap.Totals.CostUSD, budget.Tripped, budget.TripReason)
	}
	return snap, nil
}

func (svc *Service) updateQuickSummary(todayTokens int64, todayCost float64, tripped bool, reason string) {
	svc.mu.Lock()
	defer svc.mu.Unlock()
	svc.quickTodayTokens = todayTokens
	svc.quickTodayCost = math.Max(0, todayCost)
	svc.quickTripped = tripped
	svc.quickTripReason = reason
	svc.quickUpdatedAt = time.Now()
}

func (svc *Service) refreshQuickFromLocal(ctx context.Context) {
	if svc.store == nil {
		return
	}
	now := time.Now()
	local, err := svc.store.QueryLLMUsage(ctx, startOfLocalDay(now))
	if err != nil {
		return
	}
	cfg := svc.configSnapshot()
	lim := cfg.Limits.Normalize()
	tripped, _, _ := svc.activeLatch(now)
	reason := ""
	if tripped {
		reason = "upstream_rate_or_quota_limit"
	} else if lim.PeriodicActive() && (lim.Window == "day" || lim.Window == "") {
		if lim.MaxTokens > 0 && local.TotalTokens >= lim.MaxTokens {
			tripped = true
			reason = "max_tokens"
		} else if lim.MaxCostUSD > 0 && local.CostUSD+1e-12 >= lim.MaxCostUSD {
			tripped = true
			reason = "max_cost_usd"
		}
	}
	svc.mu.Lock()
	if local.TotalTokens > svc.quickTodayTokens {
		svc.quickTodayTokens = local.TotalTokens
	}
	if local.CostUSD > svc.quickTodayCost {
		svc.quickTodayCost = local.CostUSD
	}
	svc.quickTripped = tripped
	svc.quickTripReason = reason
	svc.quickUpdatedAt = now
	svc.mu.Unlock()
}
