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

// UsageTotals summarizes aggregated call, token, KV cache, reasoning, and USD metrics for a requested time window.
type UsageTotals struct {
	Calls            int64     `json:"calls"`
	Errors           int64     `json:"errors"`
	BudgetBlocked    int64     `json:"budget_blocked"`
	InputTokens      int64     `json:"input_tokens"`
	OutputTokens     int64     `json:"output_tokens"`
	CacheReadTokens  int64     `json:"cache_read_tokens"`
	CacheWriteTokens int64     `json:"cache_write_tokens"`
	CacheHitPct      float64   `json:"cache_hit_pct"`
	ReasoningTokens  int64     `json:"reasoning_tokens"`
	TotalTokens      int64     `json:"total_tokens"`
	CostUSD          float64   `json:"cost_usd"`
	Priced           bool      `json:"priced"`
	LastCallAt       time.Time `json:"last_call_at,omitempty"`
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

// UsageSnapshot is the unified response payload for GET /api/v1/llm/usage, CLI, and Desktop Settings › Usage & Limits.
type UsageSnapshot struct {
	Period       string                  `json:"period"` // 5h | today | 7d | 30d
	Since        time.Time               `json:"since"`
	Provider     string                  `json:"provider"`
	Model        string                  `json:"model"`
	Source       string                  `json:"source"` // magpie+local | local
	Totals       UsageTotals             `json:"totals"`
	SeriesBucket string                  `json:"series_bucket,omitempty"` // 30m | hour | day
	SeriesScope  string                  `json:"series_scope,omitempty"`  // smashmem | gateway
	Series       []store.LLMUsageBucket  `json:"series,omitempty"`
	ByTask       []store.LLMTaskUsage    `json:"by_task"`
	GatewayCache *MagpieCacheSummary     `json:"gateway_cache,omitempty"`
	PeerAgents   []MagpiePeerCache       `json:"peer_agents,omitempty"`
	AgentImpact  *store.AgentCacheImpact `json:"agent_impact,omitempty"`
	Quotas       []MagpieQuotaCard       `json:"quotas,omitempty"`
	Budget       BudgetStatus            `json:"budget"`
}

func isMagpieConfig(cfg config.LLMConfig) bool {
	if strings.EqualFold(strings.TrimSpace(cfg.Provider), "magpie") {
		return true
	}
	return strings.Contains(strings.ToLower(cfg.BaseURL), ":3425")
}

func effectiveAuthKey(cfg config.LLMConfig) string {
	if isMagpieConfig(cfg) {
		if mk := strings.TrimSpace(cfg.MagpieAPIKey); mk != "" {
			return mk
		}
		if k := strings.TrimSpace(cfg.APIKey); k != "" {
			return k
		}
		return "magpie"
	}
	k := strings.TrimSpace(cfg.APIKey)
	if strings.HasPrefix(k, "sk-magpie-key-") && !isLoopbackURL(cfg.BaseURL) {
		return ""
	}
	return k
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
	localNow := now.In(time.Local)
	y, m, d := localNow.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.Local)
}

func windowBounds(window string, now time.Time) (since time.Time, calendarReset time.Time, rollingDur time.Duration) {
	switch strings.ToLower(strings.TrimSpace(window)) {
	case "5h":
		return now.Add(-5 * time.Hour), time.Time{}, 5 * time.Hour
	case "week", "7d":
		today := startOfLocalDay(now)
		return today.AddDate(0, 0, -6), time.Time{}, 7 * 24 * time.Hour
	case "month", "30d":
		today := startOfLocalDay(now)
		return today.AddDate(0, 0, -29), time.Time{}, 30 * 24 * time.Hour
	default: // "day" | "today"
		today := startOfLocalDay(now)
		return today, today.AddDate(0, 0, 1), 0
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
	isMP := isMagpieConfig(cfg)
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return isMP
	}
	cat, err := svc.magpie.FetchCatalog(ctx, cfg.BaseURL, effectiveAuthKey(cfg), isMP, false)
	if err != nil || len(cat) == 0 {
		return isMP
	}
	modelID := strings.TrimSpace(cfg.Model)
	if mm, ok := cat[modelID]; ok {
		return mm.Pricing.HasPricing
	}
	if isMP {
		return true
	}
	return false
}

// ApplyConfigWithLimits validates pricing constraints, provisions/reuses a dedicated Magpie gateway key
// when connected to loopback Magpie, syncs periodic limits onto that key, and updates live service config.
func (svc *Service) ApplyConfigWithLimits(ctx context.Context, next config.LLMConfig) (config.LLMConfig, bool, error) {
	next.Limits = next.Limits.Normalize()
	if next.Limits.PeriodicActive() && next.Limits.MaxCostUSD > 0 {
		if !svc.endpointSupportsPricing(ctx, next) {
			return next, false, fmt.Errorf("USD limit requires a priced model/gateway such as Magpie; use Token limit for unpriced endpoints")
		}
	}

	synced := false
	isMP := isMagpieConfig(next)
	if isMP && next.Enabled && strings.TrimSpace(next.BaseURL) != "" {
		curManagedSecret := strings.TrimSpace(next.MagpieAPIKey)
		if curManagedSecret == "" && strings.HasPrefix(strings.TrimSpace(next.APIKey), "sk-magpie-key-") {
			curManagedSecret = strings.TrimSpace(next.APIKey)
		}
		if curManagedSecret == "" {
			curManagedSecret = strings.TrimSpace(next.APIKey)
		}
		keyID, secret, _, kerr := EnsureMagpieGatewayKey(ctx, next.BaseURL, next.MagpieKeyID, curManagedSecret)
		if kerr == nil {
			next.MagpieKeyID = keyID
			if strings.HasPrefix(secret, "sk-magpie-key-") {
				next.MagpieAPIKey = secret
			} else if keyID == "" {
				next.MagpieAPIKey = ""
			}
		}
		if next.MagpieKeyID != "" {
			if ok, serr := SyncMagpieGatewayKeyLimit(ctx, next.BaseURL, next.MagpieKeyID, next.Limits); serr == nil && ok {
				synced = true
			}
		}
	}

	svc.UpdateConfig(next)
	if next.Enabled && strings.TrimSpace(next.BaseURL) != "" {
		_, _ = svc.magpie.FetchCatalog(ctx, next.BaseURL, effectiveAuthKey(next), isMP, false)
	}
	svc.mu.Lock()
	svc.magpieLimitSynced = synced
	svc.mu.Unlock()
	return next, synced, nil
}

func (svc *Service) setLatch(now, until time.Time, msg string) {
	svc.mu.Lock()
	defer svc.mu.Unlock()
	svc.latchSetAt = now
	svc.latchUntil = until
	svc.latchMessage = msg
}

func (svc *Service) clearLatchIfAfter(reqStartedAt time.Time) {
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if svc.latchUntil.IsZero() {
		return
	}
	if svc.latchSetAt.IsZero() || !reqStartedAt.Before(svc.latchSetAt) {
		svc.latchSetAt = time.Time{}
		svc.latchUntil = time.Time{}
		svc.latchMessage = ""
	}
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

func resolveModelQuotaProvider(modelID string, catalog map[string]MagpieModel) string {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return ""
	}
	if mm, ok := catalog[modelID]; ok && strings.TrimSpace(mm.OwnedBy) != "" {
		prov := strings.ToLower(strings.TrimSpace(mm.OwnedBy))
		if prov != "auto" && prov != "group" && prov != "magpie" {
			return prov
		}
	}
	if idx := strings.IndexByte(modelID, '/'); idx > 0 {
		prefix := strings.ToLower(strings.TrimSpace(modelID[:idx]))
		if prefix != "auto" && prefix != "group" && prefix != "magpie" {
			return prefix
		}
	}
	return ""
}

func resolveTargetQuotaProvider(cfg config.LLMConfig, catalog map[string]MagpieModel) string {
	if explicit := strings.ToLower(strings.TrimSpace(cfg.Limits.QuotaProvider)); explicit != "" {
		return explicit
	}
	return resolveModelQuotaProvider(cfg.Model, catalog)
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
		if len(c.Windows) == 0 || c.Provider == "" || c.Disabled || c.Error != "" {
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
		var provEarliestAccountRecovery time.Time

		for _, acct := range accts {
			acctTripped := false
			var acctLatestTrippedReset time.Time
			acctMissingReset := false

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
					// An account with multiple tripped windows cannot recover until ALL of its tripped windows reset.
					if w.ResetsAt.IsZero() {
						acctMissingReset = true
					} else if w.ResetsAt.After(acctLatestTrippedReset) {
						acctLatestTrippedReset = w.ResetsAt
					}
				}
			}
			if !acctTripped {
				hasHealthyAccount = true
			} else if !acctMissingReset && !acctLatestTrippedReset.IsZero() {
				if provEarliestAccountRecovery.IsZero() || acctLatestTrippedReset.Before(provEarliestAccountRecovery) {
					provEarliestAccountRecovery = acctLatestTrippedReset
				}
			}
		}

		if stopPct > 0 && len(accts) > 0 && !hasHealthyAccount {
			reasonMsg := fmt.Sprintf("Magpie subscription window %s reached %.0f%% (stop-loss %d%%)", provWinName, provMaxUsed, stopPct)
			if !provEarliestAccountRecovery.IsZero() {
				reasonMsg += fmt.Sprintf("; resets at %s", provEarliestAccountRecovery.In(time.Local).Format("15:04"))
			}
			return maxUsed, activeLabel, true, reasonMsg, provEarliestAccountRecovery
		}
	}
	return maxUsed, activeLabel, false, "", time.Time{}
}

func (svc *Service) evaluateBudget(ctx context.Context, cfg config.LLMConfig, taskKind string, refresh bool) (BudgetStatus, *BudgetExceededError) {
	now := time.Now()
	lim := cfg.Limits.Normalize()
	isMP := isMagpieConfig(cfg)
	authKey := effectiveAuthKey(cfg)

	svc.mu.RLock()
	limitSynced := svc.magpieLimitSynced
	svc.mu.RUnlock()

	pricedAvail := isMP
	if taskKind == "status" {
		if cat, ok := svc.magpie.CachedCatalog(cfg.BaseURL); ok && len(cat) > 0 {
			if mm, found := cat[strings.TrimSpace(cfg.Model)]; found {
				pricedAvail = mm.Pricing.HasPricing
			} else if !isMP {
				pricedAvail = false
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

	// 1. Evaluate periodic Token / USD ceiling using Magpie `since` when available so windows align across TZ.
	checkWindow := winName
	if checkWindow == "off" {
		checkWindow = "day"
	}
	since, calendarReset, rollingDur := windowBounds(checkWindow, now)
	var mpUsage MagpieAgentUsage
	mpFound := false
	if isMP && checkWindow != "5h" && (lim.PeriodicActive() || taskKind == "status") {
		if mp, found, err := svc.magpie.FetchUsage(ctx, cfg.BaseURL, authKey, checkWindow, refresh); err == nil && found {
			mpUsage = mp
			mpFound = true
			if !mp.Since.IsZero() {
				since = mp.Since
			}
		}
	}

	var localTokens int64
	var localCost float64
	if svc.store != nil {
		if local, err := svc.store.QueryLLMUsage(ctx, since); err == nil {
			localTokens = local.TotalTokens
			localCost = local.CostUSD
			st.UsedTokens = localTokens
			st.UsedCostUSD = localCost
		}
	}
	if mpFound {
		if mpUsage.TotalTokens > st.UsedTokens {
			st.UsedTokens = mpUsage.TotalTokens
		}
		if mpUsage.CostUSD > st.UsedCostUSD {
			st.UsedCostUSD = mpUsage.CostUSD
		}
	}

	computeReset := func() time.Time {
		if !calendarReset.IsZero() {
			return calendarReset
		}
		if rollingDur > 0 && svc.store != nil {
			localTripped := (lim.MaxTokens > 0 && localTokens >= lim.MaxTokens) || (lim.MaxCostUSD > 0 && localCost+1e-12 >= lim.MaxCostUSD)
			if localTripped {
				return svc.store.RollingWindowResetTime(ctx, since, rollingDur, lim.MaxTokens, lim.MaxCostUSD)
			}
		}
		return time.Time{}
	}

	if lim.PeriodicActive() {
		if lim.MaxTokens > 0 && st.UsedTokens >= lim.MaxTokens {
			resetsAt := computeReset()
			msg := fmt.Sprintf("LLM %s token limit reached (%d / %d tokens) — adjust in Settings › Usage & Limits", lim.Window, st.UsedTokens, lim.MaxTokens)
			st.Tripped = true
			st.TripReason = "max_tokens"
			st.TripMessage = msg
			st.ResetsAt = resetsAt
			return st, &BudgetExceededError{Reason: "max_tokens", Message: msg, ResetsAt: resetsAt}
		}
		if lim.MaxCostUSD > 0 && st.UsedCostUSD+1e-12 >= lim.MaxCostUSD {
			resetsAt := computeReset()
			msg := fmt.Sprintf("LLM %s spend limit reached ($%.4f / $%.4f) — adjust in Settings › Usage & Limits", lim.Window, st.UsedCostUSD, lim.MaxCostUSD)
			st.Tripped = true
			st.TripReason = "max_cost_usd"
			st.TripMessage = msg
			st.ResetsAt = resetsAt
			return st, &BudgetExceededError{Reason: "max_cost_usd", Message: msg, ResetsAt: resetsAt}
		}
	}

	// 2. Evaluate Magpie subscription/plan window % stop-loss (independent of Window="off").
	if isMP && ((lim.Enabled && lim.StopAtWindowPct > 0) || taskKind == "status") {
		cards, qerr := svc.magpie.FetchQuotas(ctx, cfg.BaseURL, authKey, refresh)
		if qerr == nil && len(cards) > 0 {
			cat, _ := svc.magpie.FetchCatalog(ctx, cfg.BaseURL, authKey, true, false)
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
	isMP := isMagpieConfig(cfg)
	authKey := effectiveAuthKey(cfg)

	provider := cfg.Provider
	if provider == "" {
		if isMP {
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

	var (
		mpUsage MagpieAgentUsage
		mpFound bool
		catalog map[string]MagpieModel
	)
	if isMP && strings.TrimSpace(cfg.BaseURL) != "" {
		catalog, _ = svc.magpie.FetchCatalog(ctx, cfg.BaseURL, authKey, true, refresh)
		if normPeriod != "5h" {
			if mp, found, err := svc.magpie.FetchUsage(ctx, cfg.BaseURL, authKey, normPeriod, refresh); err == nil && found {
				mpUsage = mp
				mpFound = true
				if !mp.Since.IsZero() {
					since = mp.Since
					snap.Since = mp.Since
				}
			}
		}
	}

	var (
		localCalls  int64
		localBucket string
		localSeries []store.LLMUsageBucket
	)
	if svc.store != nil {
		local, err := svc.store.QueryLLMUsage(ctx, since)
		if err != nil {
			return snap, err
		}
		localCalls = local.Calls
		snap.ByTask = local.ByTask
		snap.Totals = UsageTotals{
			Calls:            local.Calls,
			Errors:           local.Errors,
			BudgetBlocked:    local.BudgetBlocked,
			InputTokens:      local.InputTokens,
			OutputTokens:     local.OutputTokens,
			CacheReadTokens:  local.CacheReadTokens,
			CacheWriteTokens: local.CacheWriteTokens,
			CacheHitPct:      local.CacheHitPct,
			ReasoningTokens:  local.ReasoningTokens,
			TotalTokens:      local.TotalTokens,
			CostUSD:          local.CostUSD,
			Priced:           local.Priced,
			LastCallAt:       local.LastCallAt,
		}
		if bKind, bSeries, serr := svc.store.QueryLLMUsageSeries(ctx, normPeriod, now); serr == nil {
			localBucket = bKind
			localSeries = bSeries
		}
		if impact, ierr := svc.store.QueryAgentCacheImpact(ctx, since); ierr == nil && impact.TotalChecks > 0 {
			snap.AgentImpact = &impact
		}
	}
	if len(localSeries) == 0 {
		localBucket, localSeries = store.EmptyLLMUsageSeries(normPeriod, now)
	}
	snap.SeriesBucket = localBucket
	snap.SeriesScope = "smashmem"
	snap.Series = localSeries

	if mpFound {
		snap.Source = "magpie+local"
		usedMagpiePrompt := mpUsage.InputTokens >= snap.Totals.InputTokens && mpUsage.CacheReadTokens >= snap.Totals.CacheReadTokens
		snap.Totals.Calls = max(snap.Totals.Calls, mpUsage.Calls)
		snap.Totals.Errors = max(snap.Totals.Errors, mpUsage.Errors)
		snap.Totals.InputTokens = max(snap.Totals.InputTokens, mpUsage.InputTokens)
		snap.Totals.OutputTokens = max(snap.Totals.OutputTokens, mpUsage.OutputTokens)
		snap.Totals.CacheReadTokens = max(snap.Totals.CacheReadTokens, mpUsage.CacheReadTokens)
		snap.Totals.CacheWriteTokens = max(snap.Totals.CacheWriteTokens, mpUsage.CacheWrite)
		snap.Totals.ReasoningTokens = max(snap.Totals.ReasoningTokens, mpUsage.ReasoningTokens)
		snap.Totals.TotalTokens = snap.Totals.InputTokens + snap.Totals.OutputTokens
		snap.Totals.CacheHitPct = store.ComputePromptCacheHitPct(
			snap.Totals.InputTokens,
			snap.Totals.CacheReadTokens,
			snap.Totals.CacheWriteTokens,
			usedMagpiePrompt,
		)
		if mpUsage.CostUSD > snap.Totals.CostUSD {
			snap.Totals.CostUSD = mpUsage.CostUSD
		}
		if (mpUsage.Calls > 0 && mpUsage.UnpricedCalls < mpUsage.Calls) || mpUsage.CostUSD > 0 {
			snap.Totals.Priced = true
		}
		if mpUsage.LastCallAt.After(snap.Totals.LastCallAt) {
			snap.Totals.LastCallAt = mpUsage.LastCallAt
		}
	}

	if isMP && strings.TrimSpace(cfg.BaseURL) != "" {
		if normPeriod != "5h" {
			if gw, peers, hasOverview, oerr := svc.magpie.FetchUsageOverview(ctx, cfg.BaseURL, authKey, normPeriod, false); oerr == nil && hasOverview {
				if gw.Calls > 0 || gw.InputTokens+gw.CacheReadTokens+gw.CacheWriteTokens > 0 {
					gwCopy := gw
					snap.GatewayCache = &gwCopy
				}
				if len(peers) > 0 {
					snap.PeerAgents = peers
				}
			}
			if localCalls == 0 {
				if mpBucket, mpSeries, serr := svc.magpie.FetchUsageSeries(ctx, cfg.BaseURL, authKey, normPeriod, false); serr == nil && len(mpSeries) > 0 && (mpFound || snap.GatewayCache != nil) {
					if mpBucket != "" {
						snap.SeriesBucket = mpBucket
					}
					snap.SeriesScope = "gateway"
					snap.Series = mpSeries
				}
			}
		}
		if len(catalog) == 0 {
			catalog, _ = svc.magpie.CachedCatalog(cfg.BaseURL)
		}
		matchedProv := resolveModelQuotaProvider(cfg.Model, catalog)
		if matchedProv != "" {
			if cards, err := svc.magpie.FetchQuotas(ctx, cfg.BaseURL, authKey, refresh); err == nil {
				for _, c := range cards {
					if len(c.Windows) > 0 && !c.Disabled && c.Error == "" && strings.EqualFold(c.Provider, matchedProv) {
						snap.Quotas = append(snap.Quotas, c)
					}
				}
			}
		}
	}

	budget, _ := svc.evaluateBudget(ctx, cfg, "status", false)
	snap.Budget = budget

	if normPeriod == "today" {
		svc.updateQuickSummary(now, snap.Totals.TotalTokens, snap.Totals.CostUSD, snap.Totals.CacheReadTokens, snap.Totals.CacheHitPct, budget.Tripped, budget.TripReason)
	}
	return snap, nil
}

func (svc *Service) updateQuickSummary(now time.Time, todayTokens int64, todayCost float64, cacheRead int64, cacheHitPct float64, tripped bool, reason string) {
	dayKey := startOfLocalDay(now).Format("2006-01-02")
	svc.mu.Lock()
	defer svc.mu.Unlock()
	svc.quickDayKey = dayKey
	svc.quickTodayTokens = todayTokens
	svc.quickTodayCost = math.Max(0, todayCost)
	svc.quickTodayCacheRead = max(int64(0), cacheRead)
	svc.quickTodayCacheHitPct = math.Max(0, cacheHitPct)
	svc.quickTripped = tripped
	svc.quickTripReason = reason
	svc.quickUpdatedAt = now
}

func (svc *Service) refreshQuickFromLocal(ctx context.Context) {
	now := time.Now()
	todayStart := startOfLocalDay(now)
	dayKey := todayStart.Format("2006-01-02")
	cfg := svc.configSnapshot()
	isMP := isMagpieConfig(cfg)
	lim := cfg.Limits.Normalize()

	var todayTok int64
	var todayCost float64
	var todayCacheRead int64
	var todayCacheHitPct float64
	if svc.store != nil {
		if localToday, err := svc.store.QueryLLMUsage(ctx, todayStart); err == nil {
			todayTok = localToday.TotalTokens
			todayCost = localToday.CostUSD
			todayCacheRead = localToday.CacheReadTokens
			todayCacheHitPct = localToday.CacheHitPct
		}
	}
	if isMP && svc.magpie != nil {
		if mpToday, ok := svc.magpie.CachedUsage(cfg.BaseURL, "today"); ok {
			if mpToday.TotalTokens > todayTok {
				todayTok = mpToday.TotalTokens
			}
			if mpToday.CostUSD > todayCost {
				todayCost = mpToday.CostUSD
			}
			if mpToday.CacheReadTokens >= todayCacheRead {
				todayCacheRead = mpToday.CacheReadTokens
				todayCacheHitPct = store.ComputePromptCacheHitPct(mpToday.InputTokens, mpToday.CacheReadTokens, mpToday.CacheWrite, true)
			}
		}
	}

	tripped := false
	reason := ""

	// 1. Check active periodic window (5h, day, week, month) against local + warm Magpie cache.
	if lim.PeriodicActive() {
		since, _, _ := windowBounds(lim.Window, now)
		usedTok := int64(0)
		usedCost := 0.0
		if isMP && svc.magpie != nil && lim.Window != "5h" {
			if mpWin, ok := svc.magpie.CachedUsage(cfg.BaseURL, lim.Window); ok {
				if !mpWin.Since.IsZero() {
					since = mpWin.Since
				}
				usedTok = mpWin.TotalTokens
				usedCost = mpWin.CostUSD
			}
		}
		if svc.store != nil {
			if localWin, err := svc.store.QueryLLMUsage(ctx, since); err == nil {
				if localWin.TotalTokens > usedTok {
					usedTok = localWin.TotalTokens
				}
				if localWin.CostUSD > usedCost {
					usedCost = localWin.CostUSD
				}
			}
		}
		if lim.MaxTokens > 0 && usedTok >= lim.MaxTokens {
			tripped = true
			reason = "max_tokens"
		} else if lim.MaxCostUSD > 0 && usedCost+1e-12 >= lim.MaxCostUSD {
			tripped = true
			reason = "max_cost_usd"
		}
	}

	// 2. Check warm Magpie subscription window % cache if not already tripped.
	if !tripped && isMP && lim.Enabled && lim.StopAtWindowPct > 0 && svc.magpie != nil {
		if cards, ok := svc.magpie.CachedQuotas(cfg.BaseURL); ok && len(cards) > 0 {
			cat, _ := svc.magpie.CachedCatalog(cfg.BaseURL)
			if _, _, qTripped, _, _ := evaluateQuotaWindowStop(cfg, cards, cat, now); qTripped {
				tripped = true
				reason = "quota_window"
			}
		}
	}

	// 3. Check 429 cooldown latch.
	if !tripped {
		if latched, _, _ := svc.activeLatch(now); latched {
			tripped = true
			reason = "upstream_rate_or_quota_limit"
		}
	}

	svc.mu.Lock()
	svc.quickDayKey = dayKey
	svc.quickTodayTokens = todayTok
	svc.quickTodayCost = todayCost
	svc.quickTodayCacheRead = todayCacheRead
	svc.quickTodayCacheHitPct = todayCacheHitPct
	svc.quickTripped = tripped
	svc.quickTripReason = reason
	svc.quickUpdatedAt = now
	svc.mu.Unlock()
}
