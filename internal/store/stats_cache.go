package store

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const statsCacheTTL = 10 * time.Second

type statsCacheKey struct {
	pool  *pgxpool.Pool
	scope string
}

type statsWatermark struct {
	xmin       uint64
	xmax       uint64
	auditMaxID int64
	hitMaxID   int64
	valid      bool
}

func (w statsWatermark) quiescent() bool {
	return w.valid && w.xmin == w.xmax
}

// matchesIgnoringTelemetry returns true ONLY when PostgreSQL's 64-bit xid8 snapshot
// proves that ZERO write transactions occurred since prev other than single-statement
// sm_api_audit and sm_agent_hits telemetry inserts. Any other INSERT/UPDATE/DELETE/DDL
// anywhere in the database (including out-of-band pgstore writes, withdrawals, or direct
// SQL mutations even with DISABLE TRIGGER USER) advances xmax beyond deltaAudit+deltaHits
// and guarantees an immediate cache miss.
func (w statsWatermark) matchesIgnoringTelemetry(cur statsWatermark) bool {
	if !w.quiescent() || !cur.quiescent() {
		return false
	}
	if cur.xmax < w.xmax || cur.auditMaxID < w.auditMaxID || cur.hitMaxID < w.hitMaxID {
		return false
	}
	deltaXid := cur.xmax - w.xmax
	deltaAudit := uint64(cur.auditMaxID - w.auditMaxID)
	deltaHits := uint64(cur.hitMaxID - w.hitMaxID)
	return deltaXid == deltaAudit+deltaHits
}

type statsFlight struct {
	done  chan struct{}
	stats Stats
	err   error
}

type scopeStatsState struct {
	mu           sync.Mutex
	gen          atomic.Uint64
	computeCount atomic.Uint64

	hasCached bool
	cached    Stats
	cachedAt  time.Time
	cachedGen uint64
	cachedWM  statsWatermark

	flight *statsFlight
}

var (
	statsRegistryMu sync.RWMutex
	statsRegistry   = map[statsCacheKey]*scopeStatsState{}
)

func getScopeStatsState(pool *pgxpool.Pool, scope string) *scopeStatsState {
	key := statsCacheKey{pool: pool, scope: scope}
	statsRegistryMu.RLock()
	st := statsRegistry[key]
	statsRegistryMu.RUnlock()
	if st != nil {
		return st
	}
	statsRegistryMu.Lock()
	defer statsRegistryMu.Unlock()
	if st = statsRegistry[key]; st == nil {
		st = &scopeStatsState{}
		statsRegistry[key] = st
	}
	return st
}

func cloneStats(st Stats) Stats {
	out := st
	if st.ThreadsBySource != nil {
		cp := make(map[string]int, len(st.ThreadsBySource))
		for k, v := range st.ThreadsBySource {
			cp[k] = v
		}
		out.ThreadsBySource = cp
	}
	return out
}

// Ping executes a lightweight SELECT 1 database liveness check with zero table scans.
func (s *Store) Ping(ctx context.Context) error {
	var one int
	return s.db.QueryRow(ctx, `SELECT 1`).Scan(&one)
}

// InvalidateStats immediately invalidates the cached Stats snapshot for this store's scope.
func (s *Store) InvalidateStats() {
	if s == nil || s.db == nil {
		return
	}
	st := getScopeStatsState(s.db, s.scope)
	st.gen.Add(1)
	st.mu.Lock()
	st.hasCached = false
	st.mu.Unlock()
}

// StatsComputeCount returns how many full Stats scans have executed for this store's (pool, scope).
func (s *Store) StatsComputeCount() uint64 {
	if s == nil || s.db == nil {
		return 0
	}
	return getScopeStatsState(s.db, s.scope).computeCount.Load()
}

func (s *Store) readStatsWatermark(ctx context.Context) statsWatermark {
	var xminStr, xmaxStr string
	var auditMax, hitMax int64
	err := s.db.QueryRow(ctx, `
		SELECT pg_snapshot_xmin(pg_current_snapshot())::text,
		       pg_snapshot_xmax(pg_current_snapshot())::text,
		       COALESCE((SELECT MAX(id) FROM sm_api_audit), 0),
		       COALESCE((SELECT MAX(id) FROM sm_agent_hits), 0)`).Scan(&xminStr, &xmaxStr, &auditMax, &hitMax)
	if err != nil {
		return statsWatermark{}
	}
	xmin, err1 := strconv.ParseUint(xminStr, 10, 64)
	xmax, err2 := strconv.ParseUint(xmaxStr, 10, 64)
	if err1 != nil || err2 != nil {
		return statsWatermark{}
	}
	return statsWatermark{
		xmin:       xmin,
		xmax:       xmax,
		auditMaxID: auditMax,
		hitMaxID:   hitMax,
		valid:      true,
	}
}

// StatsFresh bypasses the scope stats cache and computes a fresh live Stats snapshot.
func (s *Store) StatsFresh(ctx context.Context) (Stats, error) {
	return s.statsCached(ctx, true)
}

func (s *Store) statsCached(ctx context.Context, forceRefresh bool) (Stats, error) {
	state := getScopeStatsState(s.db, s.scope)

	if !forceRefresh {
		curGen := state.gen.Load()
		state.mu.Lock()
		has := state.hasCached && state.cachedGen == curGen && time.Since(state.cachedAt) < statsCacheTTL
		cached := state.cached
		cachedWM := state.cachedWM
		state.mu.Unlock()

		if has {
			nowWM := s.readStatsWatermark(ctx)
			if cachedWM.matchesIgnoringTelemetry(nowWM) {
				return cloneStats(cached), nil
			}
		}
	}

	// Per-(pool, scope) singleflight coalescing: concurrent callers share one live scan,
	// while each caller honors its own context cancellation without aborting sibling waiters.
	state.mu.Lock()
	if !forceRefresh && state.flight != nil {
		fl := state.flight
		state.mu.Unlock()
		select {
		case <-fl.done:
			if fl.err != nil {
				return Stats{}, fl.err
			}
			return cloneStats(fl.stats), nil
		case <-ctx.Done():
			return Stats{}, ctx.Err()
		}
	}

	// Double-check cache under lock (only when not forcing refresh).
	if !forceRefresh {
		curGen := state.gen.Load()
		if state.hasCached && state.cachedGen == curGen && time.Since(state.cachedAt) < statsCacheTTL {
			cached := state.cached
			cachedWM := state.cachedWM
			state.mu.Unlock()
			nowWM := s.readStatsWatermark(ctx)
			if cachedWM.matchesIgnoringTelemetry(nowWM) {
				return cloneStats(cached), nil
			}
			state.mu.Lock()
			if state.flight != nil {
				fl := state.flight
				state.mu.Unlock()
				select {
				case <-fl.done:
					if fl.err != nil {
						return Stats{}, fl.err
					}
					return cloneStats(fl.stats), nil
				case <-ctx.Done():
					return Stats{}, ctx.Err()
				}
			}
		}
	}

	fl := &statsFlight{done: make(chan struct{})}
	if !forceRefresh {
		state.flight = fl
	}
	state.mu.Unlock()

	go func() {
		defer close(fl.done)
		computeCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		genBefore := state.gen.Load()
		wmBefore := s.readStatsWatermark(computeCtx)

		state.computeCount.Add(1)
		st, err := s.computeStats(computeCtx)

		wmAfter := s.readStatsWatermark(computeCtx)
		genAfter := state.gen.Load()

		fl.stats = st
		fl.err = err

		state.mu.Lock()
		if err == nil && genBefore == genAfter && wmBefore.matchesIgnoringTelemetry(wmAfter) {
			state.hasCached = true
			state.cached = cloneStats(st)
			state.cachedAt = time.Now()
			state.cachedGen = genAfter
			state.cachedWM = wmAfter
		}
		if state.flight == fl {
			state.flight = nil
		}
		state.mu.Unlock()
	}()

	select {
	case <-fl.done:
		if fl.err != nil {
			return Stats{}, fl.err
		}
		return cloneStats(fl.stats), nil
	case <-ctx.Done():
		return Stats{}, ctx.Err()
	}
}
