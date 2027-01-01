package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pi-dal/smashmem/internal/store"
)

type coldEndpointDist struct {
	Name              string
	Samples           int
	FirstSampleMs     float64
	P50Ms             float64
	P95Ms             float64
	MaxMs             float64
	HeaderP50Ms       float64
	ColdVerifyP50Ms   float64
	HeadCiteP50Ms     float64
	CitedClosureP50Ms float64
	PostVerifyP50Ms   float64
	RespBytes         int
	AllocsOp          uint64
	BytesOp           uint64
}

func measureFreshStoreColdHTTP(
	t *testing.T,
	fix *perf030Fixture,
	name, path string,
	coldRuns int,
	validate func(body []byte),
) coldEndpointDist {
	t.Helper()
	client := &http.Client{Timeout: 30 * time.Second}

	// Run coldRuns + 1 independent brand-new Store instances:
	// index 0 captures the first post-seed/previous-step run; indices 1..coldRuns form the N-sample distribution.
	totalRuns := coldRuns + 1
	var firstMs float64
	wallDurs := make([]time.Duration, 0, coldRuns)
	headerDurs := make([]time.Duration, 0, coldRuns)
	coldVerifyDurs := make([]time.Duration, 0, coldRuns)
	headCiteDurs := make([]time.Duration, 0, coldRuns)
	closureDurs := make([]time.Duration, 0, coldRuns)
	postVerifyDurs := make([]time.Duration, 0, coldRuns)

	var sumAllocs, sumBytes uint64
	var respBytes int

	for i := 0; i < totalRuns; i++ {
		freshStore, coldSrv := fix.newFreshStoreAndServer(t)
		req, err := http.NewRequest(http.MethodGet, coldSrv.URL+path, nil)
		if err != nil {
			coldSrv.Close()
			t.Fatalf("%s NewRequest[%d]: %v", name, i, err)
		}

		runtime.GC()
		var m0, m1 runtime.MemStats
		runtime.ReadMemStats(&m0)
		t0 := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			coldSrv.Close()
			t.Fatalf("%s GET[%d] %s: %v", name, i, path, err)
		}
		body, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		dur := time.Since(t0)
		runtime.ReadMemStats(&m1)
		coldSrv.Close()

		if readErr != nil {
			t.Fatalf("%s readBody[%d]: %v", name, i, readErr)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status[%d]=%d body=%s", name, i, resp.StatusCode, string(body))
		}
		if validate != nil {
			validate(body)
		}
		prof := freshStore.LastSessionStageProfile()
		if prof.WarmHit {
			t.Fatalf("%s sample[%d] unexpectedly hit warm session cache on brand-new Store", name, i)
		}

		if i == 0 {
			firstMs = float64(dur.Microseconds()) / 1000.0
			continue
		}

		respBytes = len(body)
		wallDurs = append(wallDurs, dur)
		hDur := time.Duration(prof.HeaderUs) * time.Microsecond
		cvDur := time.Duration(prof.ColdVerifyUs) * time.Microsecond
		hcDur := time.Duration(prof.HeadCiteUs) * time.Microsecond
		ccDur := time.Duration(prof.CitedClosureUs) * time.Microsecond
		rem := dur - (hDur + cvDur + hcDur + ccDur)
		if rem < 0 {
			rem = 0
		}
		headerDurs = append(headerDurs, hDur)
		coldVerifyDurs = append(coldVerifyDurs, cvDur)
		headCiteDurs = append(headCiteDurs, hcDur)
		closureDurs = append(closureDurs, ccDur)
		postVerifyDurs = append(postVerifyDurs, rem)
		sumAllocs += m1.Mallocs - m0.Mallocs
		sumBytes += m1.TotalAlloc - m0.TotalAlloc
	}

	return coldEndpointDist{
		Name:              name,
		Samples:           coldRuns,
		FirstSampleMs:     firstMs,
		P50Ms:             percentileMs(wallDurs, 50),
		P95Ms:             percentileMs(wallDurs, 95),
		MaxMs:             percentileMs(wallDurs, 100),
		HeaderP50Ms:       percentileMs(headerDurs, 50),
		ColdVerifyP50Ms:   percentileMs(coldVerifyDurs, 50),
		HeadCiteP50Ms:     percentileMs(headCiteDurs, 50),
		CitedClosureP50Ms: percentileMs(closureDurs, 50),
		PostVerifyP50Ms:   percentileMs(postVerifyDurs, 50),
		RespBytes:         respBytes,
		AllocsOp:          sumAllocs / uint64(max(1, coldRuns)),
		BytesOp:           sumBytes / uint64(max(1, coldRuns)),
	}
}

func measureFreshStoreColdDirect(
	t *testing.T,
	fix *perf030Fixture,
	name string,
	coldRuns int,
	callFn func(s *store.Store) (int, error),
) coldEndpointDist {
	t.Helper()
	scope := fix.store.Scope()
	totalRuns := coldRuns + 1

	var firstMs float64
	wallDurs := make([]time.Duration, 0, coldRuns)
	headerDurs := make([]time.Duration, 0, coldRuns)
	coldVerifyDurs := make([]time.Duration, 0, coldRuns)
	headCiteDurs := make([]time.Duration, 0, coldRuns)
	closureDurs := make([]time.Duration, 0, coldRuns)
	postVerifyDurs := make([]time.Duration, 0, coldRuns)

	var sumAllocs, sumBytes uint64
	var respBytes int

	for i := 0; i < totalRuns; i++ {
		freshStore := store.New(fix.pool, scope)
		runtime.GC()
		var m0, m1 runtime.MemStats
		runtime.ReadMemStats(&m0)
		t0 := time.Now()
		nBytes, err := callFn(freshStore)
		dur := time.Since(t0)
		runtime.ReadMemStats(&m1)
		if err != nil {
			t.Fatalf("%s sample[%d]: %v", name, i, err)
		}
		prof := freshStore.LastSessionStageProfile()
		if prof.WarmHit {
			t.Fatalf("%s sample[%d] unexpectedly hit warm session cache on brand-new Store", name, i)
		}
		if i == 0 {
			firstMs = float64(dur.Microseconds()) / 1000.0
			continue
		}
		respBytes = nBytes
		wallDurs = append(wallDurs, dur)
		hDur := time.Duration(prof.HeaderUs) * time.Microsecond
		cvDur := time.Duration(prof.ColdVerifyUs) * time.Microsecond
		hcDur := time.Duration(prof.HeadCiteUs) * time.Microsecond
		ccDur := time.Duration(prof.CitedClosureUs) * time.Microsecond
		rem := dur - (hDur + cvDur + hcDur + ccDur)
		if rem < 0 {
			rem = 0
		}
		headerDurs = append(headerDurs, hDur)
		coldVerifyDurs = append(coldVerifyDurs, cvDur)
		headCiteDurs = append(headCiteDurs, hcDur)
		closureDurs = append(closureDurs, ccDur)
		postVerifyDurs = append(postVerifyDurs, rem)
		sumAllocs += m1.Mallocs - m0.Mallocs
		sumBytes += m1.TotalAlloc - m0.TotalAlloc
	}

	return coldEndpointDist{
		Name:              name,
		Samples:           coldRuns,
		FirstSampleMs:     firstMs,
		P50Ms:             percentileMs(wallDurs, 50),
		P95Ms:             percentileMs(wallDurs, 95),
		MaxMs:             percentileMs(wallDurs, 100),
		HeaderP50Ms:       percentileMs(headerDurs, 50),
		ColdVerifyP50Ms:   percentileMs(coldVerifyDurs, 50),
		HeadCiteP50Ms:     percentileMs(headCiteDurs, 50),
		CitedClosureP50Ms: percentileMs(closureDurs, 50),
		PostVerifyP50Ms:   percentileMs(postVerifyDurs, 50),
		RespBytes:         respBytes,
		AllocsOp:          sumAllocs / uint64(max(1, coldRuns)),
		BytesOp:           sumBytes / uint64(max(1, coldRuns)),
	}
}

// TestPerf030ColdReadMultiSampleProfile is an opt-in multi-sample benchmark dedicated to
// brand-new Store cold-read session verification & first-page hydration on the realistic
// 30,000-step / 12-chunked-source / 8,585-Layer-D-head / 600-link dataset.
//
// IMPORTANT MEASUREMENT SEMANTICS:
//   - "Cold" here means a brand-new in-memory *store.Store (and httptest.Server) instance
//     with completely empty Go caches (sessVisCache, projCache, schema flags) executing full
//     single-snapshot Repeatable Read Visible_T + W^up_T verification against an already-running
//     in-RAM pgtest PostgreSQL cluster (shared_buffers / OS page cache warm).
//   - This does NOT measure OS/disk cold-boot I/O latency.
func TestPerf030ColdReadMultiSampleProfile(t *testing.T) {
	if os.Getenv("SMASHMEM_PERF030_COLD_BENCH") != "1" {
		t.Skip("set SMASHMEM_PERF030_COLD_BENCH=1 to run multi-sample brand-new-Store cold-read benchmark")
	}

	ctx := context.Background()
	fix := seedPerf030RealisticDataset(t)
	scope := fix.store.Scope()

	// Prime the fixture's shared warm Store once to obtain the canonical RevisionToken
	// and ensure PostgreSQL shared_buffers are in a consistent state across all endpoints.
	initPage, err := fix.store.ThreadStepsPage(ctx, fix.megaThreadID, store.ThreadStepsPageOptions{
		Offset: 0, Limit: 60, IncludeTools: true, PreviewBytes: 4096, IncludeThread: true,
	})
	if err != nil {
		t.Fatalf("prime ThreadStepsPage: %v", err)
	}
	if len(initPage.Steps) != 60 || initPage.TotalSteps != fix.totalArtifacts || initPage.SmashStepCount != fix.smashStepCount {
		t.Fatalf("unexpected initial page stats: steps=%d total=%d smash=%d",
			len(initPage.Steps), initPage.TotalSteps, initPage.SmashStepCount)
	}
	revTok := initPage.RevisionToken

	const coldRuns = 12
	const warmRuns = 20

	// 1. Multi-sample Cold HTTP measurements (each sample uses an independent brand-new Store + Server).
	var coldHTTP []coldEndpointDist

	coldHTTP = append(coldHTTP, measureFreshStoreColdHTTP(t, fix,
		"COLD HTTP GET /activity (unchanged since_token)",
		fmt.Sprintf("/api/v1/threads/%s/activity?since_token=%s", fix.megaThreadID, revTok),
		coldRuns,
		func(b []byte) {
			var parsed store.ThreadActivityResult
			if err := json.Unmarshal(b, &parsed); err != nil || !parsed.Unchanged {
				t.Fatalf("activity unchanged mismatch: %+v err=%v", parsed, err)
			}
		},
	))

	coldHTTP = append(coldHTTP, measureFreshStoreColdHTTP(t, fix,
		"COLD HTTP GET /activity (initial empty token)",
		fmt.Sprintf("/api/v1/threads/%s/activity", fix.megaThreadID),
		coldRuns,
		func(b []byte) {
			var parsed store.ThreadActivityResult
			if err := json.Unmarshal(b, &parsed); err != nil || parsed.Unchanged || parsed.RevisionToken != revTok {
				t.Fatalf("activity initial mismatch: %+v err=%v", parsed, err)
			}
		},
	))

	coldHTTP = append(coldHTTP, measureFreshStoreColdHTTP(t, fix,
		"COLD HTTP GET /steps (first 60, preview=4096, include_thread=1)",
		fmt.Sprintf("/api/v1/threads/%s/steps?offset=0&limit=60&preview_bytes=4096&include_thread=1", fix.megaThreadID),
		coldRuns,
		func(b []byte) {
			var parsed store.ThreadStepsPageResult
			if err := json.Unmarshal(b, &parsed); err != nil || len(parsed.Steps) != 60 || parsed.TotalSteps != fix.totalArtifacts || parsed.SmashStepCount != fix.smashStepCount {
				t.Fatalf("steps first 60 mismatch: len=%d total=%d smash=%d err=%v",
					len(parsed.Steps), parsed.TotalSteps, parsed.SmashStepCount, err)
			}
		},
	))

	coldHTTP = append(coldHTTP, measureFreshStoreColdHTTP(t, fix,
		"COLD HTTP GET /steps (deep offset=15000, limit=60, preview=4096)",
		fmt.Sprintf("/api/v1/threads/%s/steps?offset=15000&limit=60&preview_bytes=4096", fix.megaThreadID),
		coldRuns,
		func(b []byte) {
			var parsed store.ThreadStepsPageResult
			if err := json.Unmarshal(b, &parsed); err != nil || len(parsed.Steps) != 60 || parsed.TotalSteps != fix.totalArtifacts {
				t.Fatalf("steps deep 15000 mismatch: len=%d total=%d err=%v", len(parsed.Steps), parsed.TotalSteps, err)
			}
		},
	))

	coldHTTP = append(coldHTTP, measureFreshStoreColdHTTP(t, fix,
		"COLD HTTP GET /steps/{step_id} (31KB full tool body)",
		fmt.Sprintf("/api/v1/threads/%s/steps/%s", fix.megaThreadID, fix.longToolStepID),
		coldRuns,
		func(b []byte) {
			var parsed store.ThreadStepDetailResult
			if err := json.Unmarshal(b, &parsed); err != nil || parsed.Step.BodyTruncated || parsed.Step.BodyBytes < 25000 {
				t.Fatalf("step detail mismatch: truncated=%v bytes=%d err=%v", parsed.Step.BodyTruncated, parsed.Step.BodyBytes, err)
			}
		},
	))

	// 2. Multi-sample Cold Direct Store measurements (no HTTP loopback/JSON serialization overhead).
	var coldDirect []coldEndpointDist

	coldDirect = append(coldDirect, measureFreshStoreColdDirect(t, fix,
		"COLD Store.ThreadActivity (unchanged since_token)",
		coldRuns,
		func(s *store.Store) (int, error) {
			res, err := s.ThreadActivity(ctx, fix.megaThreadID, revTok, 40)
			if err != nil {
				return 0, err
			}
			if !res.Unchanged {
				return 0, fmt.Errorf("expected unchanged=true")
			}
			return len(res.RevisionToken), nil
		},
	))

	coldDirect = append(coldDirect, measureFreshStoreColdDirect(t, fix,
		"COLD Store.ThreadStepsPage (first 60, preview=4096, include_thread=1)",
		coldRuns,
		func(s *store.Store) (int, error) {
			res, err := s.ThreadStepsPage(ctx, fix.megaThreadID, store.ThreadStepsPageOptions{
				Offset: 0, Limit: 60, IncludeTools: true, PreviewBytes: 4096, IncludeThread: true,
			})
			if err != nil {
				return 0, err
			}
			if len(res.Steps) != 60 || res.TotalSteps != fix.totalArtifacts {
				return 0, fmt.Errorf("unexpected steps=%d total=%d", len(res.Steps), res.TotalSteps)
			}
			return len(res.Steps), nil
		},
	))

	// 3. Warm HTTP steady-state controls on primed fix.ts (verifying zero warm-path regression).
	var warmControls []latencyDist
	dWarmAct, _ := measureHTTPEndpoint(t, fix.ts, fix.ts,
		"WARM HTTP GET /activity (unchanged since_token)",
		http.MethodGet,
		fmt.Sprintf("/api/v1/threads/%s/activity?since_token=%s", fix.megaThreadID, revTok),
		nil, warmRuns,
	)
	warmProf := fix.store.LastSessionStageProfile()
	warmControls = append(warmControls, dWarmAct)

	dWarmSteps1, _ := measureHTTPEndpoint(t, fix.ts, fix.ts,
		"WARM HTTP GET /steps (first 60, preview=4096, include_thread=1)",
		http.MethodGet,
		fmt.Sprintf("/api/v1/threads/%s/steps?offset=0&limit=60&preview_bytes=4096&include_thread=1", fix.megaThreadID),
		nil, warmRuns,
	)
	warmControls = append(warmControls, dWarmSteps1)

	dWarmStepsDeep, _ := measureHTTPEndpoint(t, fix.ts, fix.ts,
		"WARM HTTP GET /steps (deep offset=15000, limit=60, preview=4096)",
		http.MethodGet,
		fmt.Sprintf("/api/v1/threads/%s/steps?offset=15000&limit=60&preview_bytes=4096", fix.megaThreadID),
		nil, warmRuns,
	)
	warmControls = append(warmControls, dWarmStepsDeep)

	dWarmDetail, _ := measureHTTPEndpoint(t, fix.ts, fix.ts,
		"WARM HTTP GET /steps/{step_id} (31KB full tool body)",
		http.MethodGet,
		fmt.Sprintf("/api/v1/threads/%s/steps/%s", fix.megaThreadID, fix.longToolStepID),
		nil, warmRuns,
	)
	warmControls = append(warmControls, dWarmDetail)

	// 4. EXPLAIN (ANALYZE, BUFFERS) inside a single REPEATABLE READ READ ONLY snapshot (immediately rolled back).
	var explainBuf strings.Builder
	expTx, err := fix.pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		t.Fatalf("BeginTx explain: %v", err)
	}
	defer func() { _ = expTx.Rollback(context.Background()) }()

	runTxExplain := func(label, sqlText string, args ...any) {
		rows, qErr := expTx.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+sqlText, args...)
		if qErr != nil {
			t.Fatalf("EXPLAIN %s: %v", label, qErr)
		}
		defer rows.Close()
		fmt.Fprintf(&explainBuf, "=== EXPLAIN (ANALYZE, BUFFERS): %s ===\n", label)
		for rows.Next() {
			var ln string
			if sErr := rows.Scan(&ln); sErr != nil {
				t.Fatalf("scan explain %s: %v", label, sErr)
			}
			explainBuf.WriteString(ln + "\n")
		}
		explainBuf.WriteByte('\n')
	}

	runTxExplain("1. Cold pm_hg_artifacts scan (30k rows)",
		`SELECT kind, COALESCE(projection_id, ''), xmin, cmin, ctid
		FROM pm_hg_artifacts
		WHERE scope = $1 AND session_id = $2`,
		scope, fix.megaSessionID)

	runTxExplain("2a. Cold recursive chain via session artifacts join (in-DB join vs 30k unnest round-trip)",
		`WITH RECURSIVE direct_pids AS (
			SELECT DISTINCT projection_id AS pid
			FROM pm_hg_artifacts
			WHERE scope = $1 AND session_id = $2 AND projection_id IS NOT NULL AND projection_id <> ''
		),
		chain(cur_id, parent_id, found, depth, source_id, byte_start, byte_end, digest, p_xmin, p_cmin, p_ctid) AS (
			SELECT d.pid,
			       COALESCE(p.parent_projection_id, ''),
			       (p.projection_id IS NOT NULL),
			       0,
			       COALESCE(p.source_id, ''), COALESCE(p.byte_start, 0), COALESCE(p.byte_end, 0),
			       COALESCE(p.digest, ''::bytea),
			       p.xmin, p.cmin, p.ctid
			FROM direct_pids d
			LEFT JOIN pm_projections p ON p.scope = $1 AND p.projection_id = d.pid
			UNION ALL
			SELECT c.parent_id,
			       COALESCE(p.parent_projection_id, ''),
			       (p.projection_id IS NOT NULL),
			       c.depth + 1,
			       COALESCE(p.source_id, ''), COALESCE(p.byte_start, 0), COALESCE(p.byte_end, 0),
			       COALESCE(p.digest, ''::bytea),
			       p.xmin, p.cmin, p.ctid
			FROM chain c
			LEFT JOIN pm_projections p ON p.scope = $1 AND p.projection_id = c.parent_id
			WHERE c.found AND c.parent_id <> '' AND c.depth < 15
		)
		SELECT count(*) FROM chain`,
		scope, fix.megaSessionID)

	runTxExplain("2b. Cold scan of pm_projections by backing source_id = ANY(12 sources) (30k rows)",
		`SELECT projection_id, source_id, COALESCE(parent_projection_id, ''), byte_start, byte_end, digest, xmin, cmin, ctid
		FROM pm_projections
		WHERE scope = $1 AND source_id = ANY($2)`,
		scope, fix.megaSources)

	runTxExplain("3a. Baseline SmashStepCount HashJoin (planner Seq Scan + TOAST decompression across 21k pm_artifact_bodies)",
		`SELECT a.body, 1 AS cnt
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
		scope, fix.megaSessionID)

	var distinctToolSHAs [][]byte
	shaRows, err := expTx.Query(ctx, `
		SELECT DISTINCT body_sha256
		FROM pm_hg_artifacts
		WHERE scope = $1 AND session_id = $2 AND kind = 'tool_call' AND body_sha256 IS NOT NULL`,
		scope, fix.megaSessionID)
	if err != nil {
		t.Fatalf("collect distinct tool_call body_sha256: %v", err)
	}
	for shaRows.Next() {
		var h []byte
		if err := shaRows.Scan(&h); err != nil {
			shaRows.Close()
			t.Fatalf("scan tool_call body_sha256: %v", err)
		}
		distinctToolSHAs = append(distinctToolSHAs, append([]byte(nil), h...))
	}
	shaRows.Close()

	runTxExplain(fmt.Sprintf("3b. Optimized SmashStepCount PK lookup on pm_artifact_bodies (%d deduplicated tool_call hashes)", len(distinctToolSHAs)),
		`SELECT body_sha256, body
		FROM pm_artifact_bodies
		WHERE scope = $1 AND body_sha256 = ANY($2)
		  AND (body ILIKE '%smash_%' OR body ILIKE '%smashmem%')`,
		scope, distinctToolSHAs)

	runTxExplain("4. Cold pm_source_chunk_refs + pm_source_chunks metadata join (12 sources)",
		`SELECT u.ord::int4, r.chunk_idx::int4, r.byte_start::int4, r.byte_end::int4, r.chunk_sha256,
		       r.xmin, r.cmin, r.ctid,
		       COALESCE(c.byte_length, -1)::int4,
		       c.xmin, c.cmin, c.ctid
		FROM unnest($2::text[]) WITH ORDINALITY AS u(sid, ord)
		JOIN pm_source_chunk_refs r ON r.scope = $1 AND r.source_id = u.sid
		LEFT JOIN pm_source_chunks c ON c.scope = r.scope AND c.chunk_sha256 = r.chunk_sha256
		ORDER BY u.ord ASC, r.chunk_idx ASC`,
		scope, fix.megaSources)

	_ = expTx.Rollback(ctx)

	// 5. Format full report.
	var rep strings.Builder
	fmt.Fprintf(&rep, "=== PERF-030 COLD-READ MULTI-SAMPLE REPORT ===\n")
	fmt.Fprintf(&rep, "Dataset: 30,000 steps / 12 incremental 64KiB-chunked M0 sources (~46MB logical) / 8,585 active D heads / 600 links\n")
	fmt.Fprintf(&rep, "Scope Notice: Measures brand-new Go Store cold admission & hydration against warm in-RAM pgtest PostgreSQL (NOT OS/disk cold start).\n")
	fmt.Fprintf(&rep, "Samples: %d independent brand-new Store instances per cold row (+1 initial sample reported in FirstMs); %d sequential requests per warm control row.\n\n", coldRuns, warmRuns)

	fmt.Fprintf(&rep, "--- A. Brand-New Store Cold Latencies & Stage Breakdown (ms) ---\n")
	fmt.Fprintf(&rep, "%-58s | %7s | %7s | %7s | %7s | %7s | %8s | %8s | %7s | %7s | %9s | %10s\n",
		"Endpoint / Call", "FirstMs", "P50(ms)", "P95(ms)", "Max(ms)", "HdrP50", "ColdVP50", "HCiteP50", "ClosP50", "PostP50", "Allocs/op", "AllocB/op")
	rep.WriteString(strings.Repeat("-", 175) + "\n")
	for _, r := range append(append([]coldEndpointDist(nil), coldHTTP...), coldDirect...) {
		fmt.Fprintf(&rep, "%-58s | %7.2f | %7.2f | %7.2f | %7.2f | %7.2f | %8.2f | %8.2f | %7.2f | %7.2f | %9d | %10d\n",
			r.Name, r.FirstSampleMs, r.P50Ms, r.P95Ms, r.MaxMs,
			r.HeaderP50Ms, r.ColdVerifyP50Ms, r.HeadCiteP50Ms, r.CitedClosureP50Ms, r.PostVerifyP50Ms,
			r.AllocsOp, r.BytesOp)
	}

	fmt.Fprintf(&rep, "\n--- B. Warm Steady-State Controls (N=%d) ---\n", warmRuns)
	fmt.Fprintf(&rep, "%-58s | %9s | %9s | %9s | %9s | %9s | %10s\n",
		"Endpoint", "WarmP50", "WarmP95", "WarmMax", "RespBytes", "Allocs/op", "AllocB/op")
	rep.WriteString(strings.Repeat("-", 132) + "\n")
	for _, w := range warmControls {
		fmt.Fprintf(&rep, "%-58s | %9.2f | %9.2f | %9.2f | %9d | %9d | %10d\n",
			w.Name, w.P50Ms, w.P95Ms, w.MaxMs, w.RespBytes, w.AllocsOp, w.BytesOp)
	}
	fmt.Fprintf(&rep, "Warm Stage Profile Sample: WarmHit=%v Header=%.2fms ArtStats=%.2fms BackingStamp=%.2fms HeadCite=%.2fms CitedClosure=%.2fms\n\n",
		warmProf.WarmHit,
		float64(warmProf.HeaderUs)/1000.0,
		float64(warmProf.ArtStatsUs)/1000.0,
		float64(warmProf.BackingStampUs)/1000.0,
		float64(warmProf.HeadCiteUs)/1000.0,
		float64(warmProf.CitedClosureUs)/1000.0,
	)

	rep.WriteString(explainBuf.String())

	t.Log("\n" + rep.String())
	if outPath := os.Getenv("SMASHMEM_PERF030_COLD_OUT"); outPath != "" {
		if err := os.WriteFile(outPath, []byte(rep.String()), 0o644); err != nil {
			t.Fatalf("write %s: %v", outPath, err)
		}
	}
}
