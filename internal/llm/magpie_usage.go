package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/store"
)

const (
	magpieUsageCacheTTL   = 15 * time.Second
	magpieQuotaCacheTTL   = 30 * time.Second
	magpieCatalogCacheTTL = 30 * time.Second
)

var (
	magpieKeyIDRe  = regexp.MustCompile(`^[0-9a-f]{16,40}$`)
	magpieSecretRe = regexp.MustCompile(`sk-magpie-key-[A-Za-z0-9_-]+`)
)

// MagpieAgentUsage holds SmashMem's attributed slice from GET /v1/magpie/usage?period=today|7d|30d.
type MagpieAgentUsage struct {
	Period          string    `json:"period"`
	Since           time.Time `json:"since,omitempty"`
	Calls           int64     `json:"calls"`
	Errors          int64     `json:"errors"`
	Retried         int64     `json:"retried,omitempty"`
	Canceled        int64     `json:"canceled,omitempty"`
	InputTokens     int64     `json:"input_tokens"`
	OutputTokens    int64     `json:"output_tokens"`
	CacheReadTokens int64     `json:"cache_read_tokens,omitempty"`
	CacheWrite      int64     `json:"cache_write_tokens,omitempty"`
	ReasoningTokens int64     `json:"reasoning_tokens,omitempty"`
	TotalTokens     int64     `json:"total_tokens"`
	CostUSD         float64   `json:"cost_usd"`
	UnpricedCalls   int64     `json:"unpriced_calls,omitempty"`
	LastCallAt      time.Time `json:"last_call_at,omitempty"`
}

// MagpieQuotaWindow describes one rolling/periodic subscription or plan allowance window in Magpie.
type MagpieQuotaWindow struct {
	Name         string    `json:"name"`
	UsedPct      float64   `json:"used_pct"`
	RemainingPct float64   `json:"remaining_pct"`
	ResetsAt     time.Time `json:"resets_at,omitempty"`
}

// MagpieQuotaCard summarizes one subscription or coding-plan account card from GET /v1/magpie/quotas.
type MagpieQuotaCard struct {
	Provider     string              `json:"provider"`
	Name         string              `json:"name"`
	Kind         string              `json:"kind"` // subscription | plan | balance
	Plan         string              `json:"plan,omitempty"`
	Pin          string              `json:"pin,omitempty"`
	Error        string              `json:"error,omitempty"`
	Disabled     bool                `json:"disabled,omitempty"`
	ReadAt       time.Time           `json:"read_at,omitempty"`
	LastServedAt time.Time           `json:"last_served_at,omitempty"`
	Windows      []MagpieQuotaWindow `json:"windows,omitempty"`
}

func isLoopbackURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := u.Hostname()
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func resolveMagpieBinary() string {
	if env, ok := os.LookupEnv("SMASHMEM_MAGPIE_BIN"); ok {
		env = strings.TrimSpace(env)
		if env == "" {
			return ""
		}
		if st, err := os.Stat(env); err == nil && !st.IsDir() {
			return env
		}
		return ""
	}
	if p, err := exec.LookPath("magpie"); err == nil && p != "" {
		return p
	}
	if runtime.GOOS == "darwin" {
		const macBin = "/Applications/magpie.app/Contents/MacOS/magpie"
		if st, err := os.Stat(macBin); err == nil && !st.IsDir() {
			return macBin
		}
	}
	return ""
}

type magpieKeyRow struct {
	id   string
	name string
}

func listMagpieGatewayKeys(ctx context.Context, bin string) ([]magpieKeyRow, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, 3500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(cmdCtx, bin, "gateway-key", "list").CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("magpie gateway-key list: %w", err)
	}
	var rows []magpieKeyRow
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) < 2 {
			continue
		}
		if magpieKeyIDRe.MatchString(fields[0]) {
			rows = append(rows, magpieKeyRow{id: fields[0], name: fields[1]})
		}
	}
	return rows, nil
}

// EnsureMagpieGatewayKey reuses an existing SmashMem-owned Magpie gateway key or provisions
// a dedicated "SmashMem" gateway key when running against a local loopback Magpie gateway.
// It never modifies or rotates unknown user-created keys, and gracefully degrades to "magpie"
// when the magpie CLI binary is unavailable.
func EnsureMagpieGatewayKey(ctx context.Context, baseURL, curKeyID, curAPIKey string) (keyID, apiKey string, provisioned bool, err error) {
	curKeyID = strings.TrimSpace(curKeyID)
	curAPIKey = strings.TrimSpace(curAPIKey)
	fallbackKey := curAPIKey
	if fallbackKey == "" {
		fallbackKey = "magpie"
	}
	if !isLoopbackURL(baseURL) {
		return curKeyID, fallbackKey, false, nil
	}
	bin := resolveMagpieBinary()
	if bin == "" {
		return curKeyID, fallbackKey, false, nil
	}

	existing, lerr := listMagpieGatewayKeys(ctx, bin)
	if lerr != nil {
		return curKeyID, fallbackKey, false, nil
	}
	existingIDs := make(map[string]bool, len(existing))
	for _, r := range existing {
		existingIDs[r.id] = true
	}

	// 1. Stored SmashMem-owned key still exists in Magpie and we hold its secret.
	if curKeyID != "" {
		if existingIDs[curKeyID] && curAPIKey != "" && curAPIKey != "magpie" {
			return curKeyID, curAPIKey, false, nil
		}
		// Previously managed key was deleted in Magpie: clear stale ID/secret before re-provisioning.
		curKeyID = ""
		if strings.HasPrefix(curAPIKey, "sk-magpie-key-") {
			curAPIKey = "magpie"
			fallbackKey = "magpie"
		}
	}
	// 2. User manually supplied a custom key without a managed MagpieKeyID: respect it verbatim.
	if curKeyID == "" && curAPIKey != "" && curAPIKey != "magpie" {
		return "", curAPIKey, false, nil
	}

	// 3. Provision a fresh dedicated "SmashMem" gateway key without touching any pre-existing keys.
	cmdCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	addOut, addErr := exec.CommandContext(cmdCtx, bin, "gateway-key", "add", "SmashMem").Output()
	if addErr != nil {
		return "", "magpie", false, fmt.Errorf("magpie gateway-key add: %w", addErr)
	}
	secret := magpieSecretRe.FindString(string(addOut))
	if secret == "" {
		return "", "magpie", false, fmt.Errorf("magpie gateway-key add returned no valid gateway key")
	}

	after, aerr := listMagpieGatewayKeys(ctx, bin)
	if aerr != nil {
		return "", secret, true, nil
	}
	var newID string
	for _, r := range after {
		if !existingIDs[r.id] && strings.EqualFold(r.name, "SmashMem") {
			newID = r.id
			break
		}
	}
	if newID == "" {
		for _, r := range after {
			if !existingIDs[r.id] {
				newID = r.id
				break
			}
		}
	}
	return newID, secret, true, nil
}

// SyncMagpieGatewayKeyLimit pushes periodic Token/USD budget ceilings (or `off` when PeriodicActive is false)
// onto SmashMem's dedicated Magpie gateway key via the local magpie CLI.
func SyncMagpieGatewayKeyLimit(ctx context.Context, baseURL, keyID string, limits config.LLMLimitsConfig) (bool, error) {
	keyID = strings.TrimSpace(keyID)
	if !isLoopbackURL(baseURL) || keyID == "" || !magpieKeyIDRe.MatchString(keyID) {
		return false, nil
	}
	bin := resolveMagpieBinary()
	if bin == "" {
		return false, nil
	}
	norm := limits.Normalize()
	var args []string
	if norm.PeriodicActive() {
		args = []string{"gateway-key", "limit", keyID, norm.Window}
		if norm.MaxTokens > 0 {
			args = append(args, "--tokens", strconv.FormatInt(norm.MaxTokens, 10))
		}
		if norm.MaxCostUSD > 0 {
			args = append(args, "--cost", strconv.FormatFloat(norm.MaxCostUSD, 'f', -1, 64))
		}
	} else {
		args = []string{"gateway-key", "limit", keyID, "off"}
	}

	cmdCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(cmdCtx, bin, args...).CombinedOutput(); err != nil {
		return false, fmt.Errorf("magpie %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return true, nil
}

// MagpieCacheSummary aggregates overall gateway-wide KV cache and reasoning telemetry from /v1/magpie/usage.
type MagpieCacheSummary struct {
	Calls            int64   `json:"calls"`
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	CacheHitPct      float64 `json:"cache_hit_pct"`
	ReasoningTokens  int64   `json:"reasoning_tokens"`
}

// MagpiePeerCache reports KV cache hit rate and token volume for an external coding agent sharing Magpie.
type MagpiePeerCache struct {
	ID               string  `json:"id"`
	Name             string  `json:"name"`
	Calls            int64   `json:"calls"`
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	CacheHitPct      float64 `json:"cache_hit_pct"`
	ReasoningTokens  int64   `json:"reasoning_tokens"`
}

type cachedMagpieUsage struct {
	data       MagpieAgentUsage
	found      bool
	gateway    MagpieCacheSummary
	hasGW      bool
	peers      []MagpiePeerCache
	bucketKind string
	series     []store.LLMUsageBucket
	fetchedAt  time.Time
}

type cachedMagpieQuotas struct {
	cards     []MagpieQuotaCard
	fetchedAt time.Time
}

type cachedMagpieCatalog struct {
	models    map[string]MagpieModel
	fetchedAt time.Time
}

// MagpieMonitor reads /v1/magpie/usage, /v1/magpie/quotas, and /v1/models with short in-memory TTL caching.
type MagpieMonitor struct {
	client  *http.Client
	mu      sync.Mutex
	usage   map[string]cachedMagpieUsage
	quotas  map[string]cachedMagpieQuotas
	catalog map[string]cachedMagpieCatalog
}

func NewMagpieMonitor() *MagpieMonitor {
	return &MagpieMonitor{
		client:  &http.Client{Timeout: 2500 * time.Millisecond},
		usage:   map[string]cachedMagpieUsage{},
		quotas:  map[string]cachedMagpieQuotas{},
		catalog: map[string]cachedMagpieCatalog{},
	}
}

// Invalidate clears all cached Magpie usage, quota, and model catalog snapshots.
func (m *MagpieMonitor) Invalidate() {
	m.mu.Lock()
	defer m.mu.Unlock()
	clear(m.usage)
	clear(m.quotas)
	clear(m.catalog)
}

func normalizeMagpieUsagePeriod(period string) string {
	switch strings.ToLower(strings.TrimSpace(period)) {
	case "today", "day", "1d":
		return "today"
	case "7d", "week":
		return "7d"
	default:
		// Never request period=all on synchronous paths (full usage.jsonl scan can exceed 3s).
		return "30d"
	}
}

func magpieMonitorAuthToken(baseURL, apiKey string) string {
	if isLoopbackURL(baseURL) {
		return "magpie"
	}
	if k := strings.TrimSpace(apiKey); k != "" {
		return k
	}
	return "magpie"
}

func parseOptionalTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t
		}
	}
	return time.Time{}
}

// CachedUsage returns a non-stale in-memory /v1/magpie/usage snapshot without network I/O.
func (m *MagpieMonitor) CachedUsage(baseURL, period string) (MagpieAgentUsage, bool) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return MagpieAgentUsage{}, false
	}
	mpPeriod := normalizeMagpieUsagePeriod(period)
	cacheKey := base + "|" + mpPeriod
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.usage[cacheKey]
	if !ok || !entry.found || now.Sub(entry.fetchedAt) >= magpieUsageCacheTTL {
		return MagpieAgentUsage{}, false
	}
	if !startOfLocalDay(entry.fetchedAt).Equal(startOfLocalDay(now)) {
		return MagpieAgentUsage{}, false
	}
	return entry.data, true
}

// CachedQuotas returns a non-stale in-memory /v1/magpie/quotas snapshot without network I/O.
func (m *MagpieMonitor) CachedQuotas(baseURL string) ([]MagpieQuotaCard, bool) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.quotas[base]
	if !ok || time.Since(entry.fetchedAt) >= magpieQuotaCacheTTL {
		return nil, false
	}
	return append([]MagpieQuotaCard(nil), entry.cards...), true
}

// FetchUsage queries GET /v1/magpie/usage?period=today|7d|30d and extracts the SmashMem agent slice.
func (m *MagpieMonitor) FetchUsage(ctx context.Context, baseURL, apiKey, period string, refresh bool) (MagpieAgentUsage, bool, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return MagpieAgentUsage{}, false, fmt.Errorf("empty magpie base_url")
	}
	mpPeriod := normalizeMagpieUsagePeriod(period)
	cacheKey := base + "|" + mpPeriod
	now := time.Now()

	if !refresh {
		m.mu.Lock()
		if entry, ok := m.usage[cacheKey]; ok && now.Sub(entry.fetchedAt) < magpieUsageCacheTTL && startOfLocalDay(entry.fetchedAt).Equal(startOfLocalDay(now)) {
			m.mu.Unlock()
			return entry.data, entry.found, nil
		}
		m.mu.Unlock()
	}

	reqCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	endpoint := base + "/magpie/usage?period=" + url.QueryEscape(mpPeriod)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return MagpieAgentUsage{}, false, err
	}
	req.Header.Set("Authorization", "Bearer "+magpieMonitorAuthToken(base, apiKey))
	req.Header.Set("User-Agent", "SmashMem/0.1")

	resp, err := m.client.Do(req)
	if err != nil {
		return MagpieAgentUsage{}, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return MagpieAgentUsage{}, false, fmt.Errorf("magpie usage http %d", resp.StatusCode)
	}

	var payload struct {
		Period     string `json:"period"`
		Since      string `json:"since"`
		Bucket     string `json:"bucket"`
		Calls      int64  `json:"calls"`
		Input      int64  `json:"input"`
		Output     int64  `json:"output"`
		CacheRead  int64  `json:"cache_read"`
		CacheWrite int64  `json:"cache_write"`
		Reasoning  int64  `json:"reasoning"`
		Series     []struct {
			Label      string  `json:"label"`
			Time       string  `json:"time"`
			Calls      int64   `json:"calls"`
			Input      int64   `json:"input"`
			Output     int64   `json:"output"`
			CacheRead  int64   `json:"cache_read"`
			CacheWrite int64   `json:"cache_write"`
			Reasoning  int64   `json:"reasoning"`
			Cost       float64 `json:"cost"`
		} `json:"series"`
		Agents []struct {
			ID         string  `json:"id"`
			Name       string  `json:"name"`
			Last       string  `json:"last"`
			Calls      int64   `json:"calls"`
			Errors     int64   `json:"errors"`
			Retried    int64   `json:"retried"`
			Canceled   int64   `json:"canceled"`
			Input      int64   `json:"input"`
			Output     int64   `json:"output"`
			CacheRead  int64   `json:"cache_read"`
			CacheWrite int64   `json:"cache_write"`
			Reasoning  int64   `json:"reasoning"`
			Cost       float64 `json:"cost"`
			Unpriced   int64   `json:"unpriced"`
		} `json:"agents"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return MagpieAgentUsage{}, false, err
	}

	sinceTime := parseOptionalTime(payload.Since)
	staleToday := mpPeriod == "today" && !sinceTime.IsZero() && sinceTime.In(time.Local).Before(startOfLocalDay(now))

	out := MagpieAgentUsage{
		Period: mpPeriod,
		Since:  sinceTime,
	}
	found := false
	var peers []MagpiePeerCache
	for _, a := range payload.Agents {
		id := strings.TrimSpace(a.ID)
		name := strings.TrimSpace(a.Name)
		if strings.EqualFold(id, "smashmem") || strings.EqualFold(name, "smashmem") {
			found = true
			out.Calls += a.Calls
			out.Errors += a.Errors
			out.Retried += a.Retried
			out.Canceled += a.Canceled
			out.InputTokens += a.Input
			out.OutputTokens += a.Output
			out.CacheReadTokens += a.CacheRead
			out.CacheWrite += a.CacheWrite
			out.ReasoningTokens += a.Reasoning
			out.CostUSD += a.Cost
			out.UnpricedCalls += a.Unpriced
			if last := parseOptionalTime(a.Last); last.After(out.LastCallAt) {
				out.LastCallAt = last
			}
			continue
		}
		if a.Input+a.CacheRead+a.CacheWrite <= 0 {
			continue
		}
		disp := name
		if disp == "" {
			disp = id
		}
		peers = append(peers, MagpiePeerCache{
			ID:               id,
			Name:             disp,
			Calls:            a.Calls,
			InputTokens:      a.Input,
			OutputTokens:     a.Output,
			CacheReadTokens:  a.CacheRead,
			CacheWriteTokens: a.CacheWrite,
			CacheHitPct:      store.ComputePromptCacheHitPct(a.Input, a.CacheRead, a.CacheWrite, true),
			ReasoningTokens:  a.Reasoning,
		})
	}
	sort.Slice(peers, func(i, j int) bool {
		pi := peers[i].InputTokens + peers[i].CacheReadTokens + peers[i].CacheWriteTokens
		pj := peers[j].InputTokens + peers[j].CacheReadTokens + peers[j].CacheWriteTokens
		if pi != pj {
			return pi > pj
		}
		return peers[i].Calls > peers[j].Calls
	})
	if len(peers) > 6 {
		peers = peers[:6]
	}

	var gw MagpieCacheSummary
	hasGW := false
	if payload.Calls > 0 || payload.Input+payload.CacheRead+payload.CacheWrite > 0 {
		hasGW = true
		gw = MagpieCacheSummary{
			Calls:            payload.Calls,
			InputTokens:      payload.Input,
			OutputTokens:     payload.Output,
			CacheReadTokens:  payload.CacheRead,
			CacheWriteTokens: payload.CacheWrite,
			CacheHitPct:      store.ComputePromptCacheHitPct(payload.Input, payload.CacheRead, payload.CacheWrite, true),
			ReasoningTokens:  payload.Reasoning,
		}
	}

	bucketKind := strings.TrimSpace(payload.Bucket)
	series := make([]store.LLMUsageBucket, 0, len(payload.Series))
	for _, sb := range payload.Series {
		inTok := max(int64(0), sb.Input)
		crTok := max(int64(0), sb.CacheRead)
		cwTok := max(int64(0), sb.CacheWrite)
		series = append(series, store.LLMUsageBucket{
			Label:           strings.TrimSpace(sb.Label),
			Time:            parseOptionalTime(sb.Time),
			Calls:           max(int64(0), sb.Calls),
			InputTokens:     inTok,
			PromptTokens:    inTok + crTok + cwTok,
			OutputTokens:    max(int64(0), sb.Output),
			CacheReadTokens: crTok,
			ReasoningTokens: max(int64(0), sb.Reasoning),
			CostUSD:         max(0.0, sb.Cost),
		})
	}

	out.TotalTokens = out.InputTokens + out.OutputTokens
	if staleToday {
		out = MagpieAgentUsage{Period: mpPeriod}
		found = false
		gw = MagpieCacheSummary{}
		hasGW = false
		peers = nil
		bucketKind = ""
		series = nil
	}

	m.mu.Lock()
	m.usage[cacheKey] = cachedMagpieUsage{
		data:       out,
		found:      found,
		gateway:    gw,
		hasGW:      hasGW,
		peers:      peers,
		bucketKind: bucketKind,
		series:     series,
		fetchedAt:  now,
	}
	m.mu.Unlock()
	return out, found, nil
}

// FetchUsageSeries returns the cached timeline buckets from /v1/magpie/usage (making zero extra HTTP calls when FetchUsage already ran).
func (m *MagpieMonitor) FetchUsageSeries(ctx context.Context, baseURL, apiKey, period string, refresh bool) (string, []store.LLMUsageBucket, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return "", nil, fmt.Errorf("empty magpie base_url")
	}
	mpPeriod := normalizeMagpieUsagePeriod(period)
	cacheKey := base + "|" + mpPeriod
	now := time.Now()

	if !refresh {
		m.mu.Lock()
		if entry, ok := m.usage[cacheKey]; ok && now.Sub(entry.fetchedAt) < magpieUsageCacheTTL && startOfLocalDay(entry.fetchedAt).Equal(startOfLocalDay(now)) {
			cp := append([]store.LLMUsageBucket(nil), entry.series...)
			m.mu.Unlock()
			return entry.bucketKind, cp, nil
		}
		m.mu.Unlock()
	}
	if _, _, err := m.FetchUsage(ctx, baseURL, apiKey, period, refresh); err != nil {
		return "", nil, err
	}
	m.mu.Lock()
	entry := m.usage[cacheKey]
	cp := append([]store.LLMUsageBucket(nil), entry.series...)
	m.mu.Unlock()
	return entry.bucketKind, cp, nil
}

// FetchUsageOverview returns the gateway-wide KV cache summary and external coding agents' KV cache hit rates
// from the same cached /v1/magpie/usage snapshot (making zero extra HTTP calls when FetchUsage already ran).
func (m *MagpieMonitor) FetchUsageOverview(ctx context.Context, baseURL, apiKey, period string, refresh bool) (MagpieCacheSummary, []MagpiePeerCache, bool, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return MagpieCacheSummary{}, nil, false, fmt.Errorf("empty magpie base_url")
	}
	mpPeriod := normalizeMagpieUsagePeriod(period)
	cacheKey := base + "|" + mpPeriod
	now := time.Now()

	if !refresh {
		m.mu.Lock()
		if entry, ok := m.usage[cacheKey]; ok && now.Sub(entry.fetchedAt) < magpieUsageCacheTTL && startOfLocalDay(entry.fetchedAt).Equal(startOfLocalDay(now)) {
			cpPeers := append([]MagpiePeerCache(nil), entry.peers...)
			m.mu.Unlock()
			return entry.gateway, cpPeers, entry.hasGW || len(cpPeers) > 0, nil
		}
		m.mu.Unlock()
	}
	if _, _, err := m.FetchUsage(ctx, baseURL, apiKey, period, refresh); err != nil {
		return MagpieCacheSummary{}, nil, false, err
	}
	m.mu.Lock()
	entry := m.usage[cacheKey]
	cpPeers := append([]MagpiePeerCache(nil), entry.peers...)
	m.mu.Unlock()
	return entry.gateway, cpPeers, entry.hasGW || len(cpPeers) > 0, nil
}

// FetchQuotas queries GET /v1/magpie/quotas and returns active subscription/plan quota cards.
func (m *MagpieMonitor) FetchQuotas(ctx context.Context, baseURL, apiKey string, refresh bool) ([]MagpieQuotaCard, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return nil, fmt.Errorf("empty magpie base_url")
	}
	if !refresh {
		m.mu.Lock()
		if entry, ok := m.quotas[base]; ok && time.Since(entry.fetchedAt) < magpieQuotaCacheTTL {
			cp := append([]MagpieQuotaCard(nil), entry.cards...)
			m.mu.Unlock()
			return cp, nil
		}
		m.mu.Unlock()
	}

	reqCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, base+"/magpie/quotas", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+magpieMonitorAuthToken(base, apiKey))
	req.Header.Set("User-Agent", "SmashMem/0.1")

	resp, err := m.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("magpie quotas http %d", resp.StatusCode)
	}

	var payload struct {
		Data []struct {
			Provider     string `json:"provider"`
			Name         string `json:"name"`
			Kind         string `json:"kind"`
			Plan         string `json:"plan"`
			Pin          string `json:"pin"`
			Error        string `json:"error"`
			Disabled     bool   `json:"disabled"`
			Enabled      *bool  `json:"enabled"`
			ReadAt       string `json:"readAt"`
			LastServedAt string `json:"lastServedAt"`
			Windows      []struct {
				Name      string  `json:"name"`
				Used      float64 `json:"used"`
				Remaining float64 `json:"remaining"`
				ResetsAt  string  `json:"resetsAt"`
			} `json:"windows"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}

	cards := make([]MagpieQuotaCard, 0, len(payload.Data))
	for _, item := range payload.Data {
		disabled := item.Disabled
		if item.Enabled != nil && !*item.Enabled {
			disabled = true
		}
		card := MagpieQuotaCard{
			Provider:     strings.ToLower(strings.TrimSpace(item.Provider)),
			Name:         strings.TrimSpace(item.Name),
			Kind:         strings.ToLower(strings.TrimSpace(item.Kind)),
			Plan:         strings.TrimSpace(item.Plan),
			Pin:          strings.TrimSpace(item.Pin),
			Error:        strings.TrimSpace(item.Error),
			Disabled:     disabled,
			ReadAt:       parseOptionalTime(item.ReadAt),
			LastServedAt: parseOptionalTime(item.LastServedAt),
		}
		for _, w := range item.Windows {
			card.Windows = append(card.Windows, MagpieQuotaWindow{
				Name:         strings.TrimSpace(w.Name),
				UsedPct:      w.Used,
				RemainingPct: w.Remaining,
				ResetsAt:     parseOptionalTime(w.ResetsAt),
			})
		}
		cards = append(cards, card)
	}

	m.mu.Lock()
	m.quotas[base] = cachedMagpieQuotas{cards: cards, fetchedAt: time.Now()}
	m.mu.Unlock()
	return append([]MagpieQuotaCard(nil), cards...), nil
}

var sharedMagpieCatalogMu sync.RWMutex
var sharedMagpieCatalog = map[string]cachedMagpieCatalog{}

func rememberSharedCatalog(baseURL string, models []MagpieModel) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" || len(models) == 0 {
		return
	}
	byID := make(map[string]MagpieModel, len(models))
	for _, mm := range models {
		byID[mm.ID] = mm
	}
	sharedMagpieCatalogMu.Lock()
	sharedMagpieCatalog[base] = cachedMagpieCatalog{models: byID, fetchedAt: time.Now()}
	sharedMagpieCatalogMu.Unlock()
}

// CachedCatalog returns an already-warmed /v1/models map for baseURL without making any network call.
func (m *MagpieMonitor) CachedCatalog(baseURL string) (map[string]MagpieModel, bool) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return nil, false
	}
	m.mu.Lock()
	if entry, ok := m.catalog[base]; ok && len(entry.models) > 0 {
		out := make(map[string]MagpieModel, len(entry.models))
		for k, v := range entry.models {
			out[k] = v
		}
		m.mu.Unlock()
		return out, true
	}
	m.mu.Unlock()

	sharedMagpieCatalogMu.RLock()
	entry, ok := sharedMagpieCatalog[base]
	sharedMagpieCatalogMu.RUnlock()
	if ok && len(entry.models) > 0 {
		out := make(map[string]MagpieModel, len(entry.models))
		for k, v := range entry.models {
			out[k] = v
		}
		return out, true
	}
	return nil, false
}

// FetchCatalog queries GET /v1/models on baseURL (cached 30s, including negative lookups) so pricing
// and routing-group owned_by resolution never perform redundant per-call HTTP round-trips.
func (m *MagpieMonitor) FetchCatalog(ctx context.Context, baseURL, apiKey string, isMagpie, refresh bool) (map[string]MagpieModel, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return nil, fmt.Errorf("empty base_url")
	}
	if !refresh {
		m.mu.Lock()
		if entry, ok := m.catalog[base]; ok && time.Since(entry.fetchedAt) < magpieCatalogCacheTTL {
			out := make(map[string]MagpieModel, len(entry.models))
			for k, v := range entry.models {
				out[k] = v
			}
			m.mu.Unlock()
			return out, nil
		}
		m.mu.Unlock()
	}

	reqCtx, cancel := context.WithTimeout(ctx, 2000*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, base+"/models", nil)
	if err != nil {
		return nil, err
	}
	authTok := strings.TrimSpace(apiKey)
	if isMagpie {
		authTok = magpieMonitorAuthToken(base, apiKey)
	}
	if authTok != "" {
		req.Header.Set("Authorization", "Bearer "+authTok)
	}
	req.Header.Set("User-Agent", "SmashMem/0.1")

	resp, err := m.client.Do(req)
	if err != nil {
		m.mu.Lock()
		m.catalog[base] = cachedMagpieCatalog{models: nil, fetchedAt: time.Now()}
		m.mu.Unlock()
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		m.mu.Lock()
		m.catalog[base] = cachedMagpieCatalog{models: nil, fetchedAt: time.Now()}
		m.mu.Unlock()
		return nil, fmt.Errorf("models http %d", resp.StatusCode)
	}

	var payload struct {
		Data []struct {
			ID            string         `json:"id"`
			DisplayName   string         `json:"display_name"`
			OwnedBy       string         `json:"owned_by"`
			ContextLength int            `json:"context_length"`
			ContextWindow int            `json:"context_window"`
			Pricing       map[string]any `json:"pricing"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}

	byID := make(map[string]MagpieModel, len(payload.Data))
	for _, item := range payload.Data {
		ctxLen := item.ContextLength
		if ctxLen == 0 {
			ctxLen = item.ContextWindow
		}
		var mp MagpiePricing
		for k, target := range map[string]*float64{
			"prompt":            &mp.PromptPerToken,
			"completion":        &mp.CompletionPerToken,
			"input_cache_read":  &mp.CacheReadPerToken,
			"input_cache_write": &mp.CacheWritePerToken,
		} {
			if f, ok := parseFlexFloat(item.Pricing[k]); ok {
				*target = f
				mp.HasPricing = true
			}
		}
		dn := item.DisplayName
		if dn == "" {
			dn = item.ID
		}
		byID[item.ID] = MagpieModel{
			ID:            item.ID,
			DisplayName:   dn,
			OwnedBy:       item.OwnedBy,
			ContextLength: ctxLen,
			Pricing:       mp,
		}
	}

	m.mu.Lock()
	m.catalog[base] = cachedMagpieCatalog{models: byID, fetchedAt: time.Now()}
	m.mu.Unlock()
	sharedMagpieCatalogMu.Lock()
	sharedMagpieCatalog[base] = cachedMagpieCatalog{models: byID, fetchedAt: time.Now()}
	sharedMagpieCatalogMu.Unlock()
	out := make(map[string]MagpieModel, len(byID))
	for k, v := range byID {
		out[k] = v
	}
	return out, nil
}
