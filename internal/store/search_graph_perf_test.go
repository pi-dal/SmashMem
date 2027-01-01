package store_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/store"
)

func seedSearchAndGraphDataset(t *testing.T, ctx context.Context, s *store.Store) {
	t.Helper()
	pg := s.PG()
	scope := s.Scope()

	// Seed 24 sources (mix of chunked >= 64 KiB and inline) with 250 projections each = 6,000 projections.
	// Includes English targeted ("SmashMem"), Chinese sparse/late ("性能"), common term ("session"),
	// withdrawn source, is_meta, and inactive branch rows so planner + Visible_T gating match production.
	const numSources = 24
	const projsPerSource = 250
	pad := strings.Repeat("background session context payload alpha beta gamma ", 8)

	var memProjIDs []string
	for si := 0; si < numSources; si++ {
		srcID := fmt.Sprintf("src-perf-%02d", si)
		ws := "/tmp/ws-alpha"
		if si%3 == 1 {
			ws = "/tmp/ws-beta"
		}
		var rawBuf strings.Builder
		type spanSpec struct {
			id      string
			start   int
			end     int
			body    string
			isMeta  bool
			bState  string
		}
		specs := make([]spanSpec, 0, projsPerSource)
		for pi := 0; pi < projsPerSource; pi++ {
			globalIdx := si*projsPerSource + pi
			var b strings.Builder
			fmt.Fprintf(&b, "session turn %05d workspace %s %s", globalIdx, ws, pad)
			// Common term "common_signal" appears in ~60% of projections.
			if globalIdx%5 != 0 {
				b.WriteString(" common_signal 常见词")
			}
			// English targeted term "SmashMem" appears ~30 times spread across sources.
			if globalIdx%200 == 5 {
				b.WriteString(" SmashMem architecture verification")
			}
			// Chinese sparse/late term "性能" appears ONLY in the last 2 sources (high seq!),
			// reproducing the exact planner trap where seq-ordered scans traverse nearly the entire table!
			if si >= numSources-2 && pi%25 == 3 {
				b.WriteString(" 性能 瓶颈 剖析 查询计划")
			}
			body := b.String()
			start := rawBuf.Len()
			rawBuf.WriteString(body)
			rawBuf.WriteByte('\n')
			end := rawBuf.Len()

			isMeta := pi%47 == 0
			bState := pgstore.BranchActive
			if pi%53 == 0 {
				bState = pgstore.BranchInactive
			}
			pid := fmt.Sprintf("proj-perf-%02d-%04d", si, pi)
			specs = append(specs, spanSpec{
				id:     pid,
				start:  start,
				end:    end,
				body:   body,
				isMeta: isMeta,
				bState: bState,
			})
		}
		if err := pg.PutSource(ctx, scope, srcID, []byte(rawBuf.String())); err != nil {
			t.Fatalf("PutSource %s: %v", srcID, err)
		}
		if err := s.UpsertThread(ctx, store.Thread{
			ThreadID:      fmt.Sprintf("pi:perf-%02d", si),
			SourceKind:    "pi",
			SourceID:      srcID,
			SessionID:     fmt.Sprintf("sess-perf-%02d", si),
			Title:         fmt.Sprintf("Perf Thread %02d", si),
			Workspace:     ws,
			TurnCount:     projsPerSource,
			ArtifactCount: projsPerSource,
			StartedAt:     time.Now().Add(-time.Duration(numSources-si) * time.Hour),
			UpdatedAt:     time.Now().Add(-time.Duration(numSources-si) * time.Minute),
		}); err != nil {
			t.Fatalf("UpsertThread %s: %v", srcID, err)
		}
		if err := s.RecordThreadSource(ctx, fmt.Sprintf("pi:perf-%02d", si), fmt.Sprintf("sess-perf-%02d", si), srcID, ws); err != nil {
			t.Fatalf("RecordThreadSource: %v", err)
		}
		for _, sp := range specs {
			if err := pg.PutProjection(ctx, scope, pgstore.Projection{
				ID:          sp.id,
				Source:      srcID,
				Start:       sp.start,
				End:         sp.end,
				Body:        sp.body,
				IsMeta:      sp.isMeta,
				BranchState: sp.bState,
			}); err != nil {
				t.Fatalf("PutProjection %s: %v", sp.id, err)
			}
			if len(memProjIDs) < 60 && !sp.isMeta && sp.bState == pgstore.BranchActive && si != 2 {
				memProjIDs = append(memProjIDs, sp.id)
			}
		}
	}

	// Withdraw source 2 (contains "SmashMem" and "common_signal") to enforce live Visible_T exclusion.
	if err := pg.WithdrawSource(ctx, scope, "src-perf-02"); err != nil {
		t.Fatalf("WithdrawSource: %v", err)
	}

	// Seed 1,200 Layer-D memories with English/Chinese/common terms and ~900 pm_links across them.
	const numDocs = 1200
	baseT := time.Now().Add(-24 * time.Hour)
	for i := 0; i < numDocs; i++ {
		doc := fmt.Sprintf("doc-perf-%04d", i)
		projID := memProjIDs[i%len(memProjIDs)]
		var body strings.Builder
		fmt.Fprintf(&body, "Memory entry %04d session common_signal ", i)
		if i%15 == 0 {
			body.WriteString("SmashMem diary decision ")
		}
		if i%20 == 7 {
			body.WriteString("性能 优化 结论 基准 ")
		}
		body.WriteString(strings.Repeat("decision rationale detail ", 6))
		if _, err := pg.CommitEntries(ctx, scope, doc, []pgstore.EntrySpec{{
			EID:      "e1",
			Body:     body.String(),
			Status:   "active",
			Manifest: []string{projID},
		}}, nil); err != nil {
			t.Fatalf("CommitEntries %s: %v", doc, err)
		}
		ws := "/tmp/ws-alpha"
		if i%3 == 1 {
			ws = "/tmp/ws-beta"
		}
		createdAt := baseT.Add(time.Duration(i) * time.Second)
		if _, err := s.DB().Exec(ctx, `
			INSERT INTO sm_memory_meta (scope, doc, revision, eid, title, unit_type, importance, labels, origin, workspace, created_at)
			VALUES ($1,$2,1,'e1',$3,'decision',0.8,$4,'manual',$5,$6)`,
			scope, doc, fmt.Sprintf("Title %04d", i), []string{"perf"}, ws, createdAt); err != nil {
			t.Fatalf("insert sm_memory_meta %s: %v", doc, err)
		}
		if i > 0 && i%4 != 0 {
			dst := fmt.Sprintf("doc-perf-%04d", i-1)
			_, err := s.DB().Exec(ctx, `
				INSERT INTO pm_links (scope, doc_id, revision, src_eid, kind, dst_doc, dst_revision, dst_eid)
				VALUES ($1,$2,1,'e1','requires',$3,1,'e1')
				ON CONFLICT DO NOTHING`, scope, doc, dst)
			if err != nil {
				t.Fatalf("insert pm_links %s: %v", doc, err)
			}
		}
	}

	// Ensure PostgreSQL planner statistics and GIN pending lists are completely fresh (realistic post-VACUUM state).
	if _, err := s.DB().Exec(ctx, `VACUUM ANALYZE`); err != nil {
		t.Fatalf("VACUUM ANALYZE: %v", err)
	}
}

func explainAnalyze(t *testing.T, ctx context.Context, s *store.Store, label, query string, args ...any) string {
	t.Helper()
	rows, err := s.DB().Query(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN %s: %v", label, err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan explain %s: %v", label, err)
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

func TestSearchAndGraphQueryPlansAndBenchmarks(t *testing.T) {
	srv, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srv.Stop)

	ctx := context.Background()
	pool, cleanup, err := srv.Schema(ctx)
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	t.Cleanup(cleanup)

	s := store.New(pool, "perf-search-graph")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	seedSearchAndGraphDataset(t, ctx, s)

	// 1. Inspect PostgreSQL EXPLAIN (ANALYZE, BUFFERS) plans for the optimized candidate M0 FTS query
	//    (no SQL pm_projection_reason, no TOAST body in Sort, NOT s.withdrawn pushdown, custom plan).
	m0CandSQL := `WITH matched AS (
		SELECT p.projection_id, p.source_id, p.seq, p.is_meta, p.branch_state,
		       p.byte_start, p.byte_end, p.digest, COALESCE(p.parent_projection_id, '') AS parent_id
		FROM pm_projection_bodies pb
		JOIN pm_projections p ON p.scope = pb.scope AND p.body_sha256 = pb.body_sha256
		JOIN pm_sources s ON s.scope = p.scope AND s.source_id = p.source_id
		WHERE pb.scope = $1
		  AND pb.body_tsv @@ websearch_to_tsquery('simple', $2)
		  AND p.seq > $3
		  AND ($4::bool OR NOT p.is_meta)
		  AND ($5::bool OR p.branch_state = 'active')
		  AND ($6 = '' OR p.source_id <> $6)
		  AND NOT s.withdrawn
		UNION ALL
		SELECT p.projection_id, p.source_id, p.seq, p.is_meta, p.branch_state,
		       p.byte_start, p.byte_end, p.digest, COALESCE(p.parent_projection_id, '') AS parent_id
		FROM pm_projections p
		JOIN pm_sources s ON s.scope = p.scope AND s.source_id = p.source_id
		WHERE p.scope = $1
		  AND p.body_sha256 IS NULL
		  AND p.body_tsv @@ websearch_to_tsquery('simple', $2)
		  AND p.seq > $3
		  AND ($4::bool OR NOT p.is_meta)
		  AND ($5::bool OR p.branch_state = 'active')
		  AND ($6 = '' OR p.source_id <> $6)
		  AND NOT s.withdrawn
	)
	SELECT projection_id, source_id, seq, is_meta, branch_state, byte_start, byte_end, digest, parent_id
	FROM matched
	ORDER BY seq ASC
	LIMIT $7`

	for _, tc := range []struct {
		name  string
		query string
	}{
		{"en_targeted", "SmashMem"},
		{"zh_sparse_late", "性能"},
		{"common_high_freq", "common_signal"},
		{"zero_zh", "完全不存在的中文词"},
		{"zero_en", "nonexistent_xyz_999"},
	} {
		plan := explainAnalyze(t, ctx, s, "m0_"+tc.name, m0CandSQL, s.Scope(), tc.query, int64(0), false, false, "", 64)
		t.Logf("=== EXPLAIN M0 %s (%q) ===\n%s", tc.name, tc.query, plan)
	}

	// 2. Benchmark actual Store API latencies across all query shapes + pagination + D search + Graph Stage 1!
	bench := func(label string, runs int, fn func() (int, error)) {
		t.Helper()
		var firstDur time.Duration
		var sum time.Duration
		var lastCnt int
		for i := 0; i < runs; i++ {
			t0 := time.Now()
			cnt, err := fn()
			d := time.Since(t0)
			if err != nil {
				t.Fatalf("%s run %d: %v", label, i, err)
			}
			if i == 0 {
				firstDur = d
			}
			sum += d
			lastCnt = cnt
		}
		avgMs := float64(sum.Microseconds()) / float64(runs) / 1000.0
		t.Logf("BENCH %-34s hits=%-4d cold_ms=%7.2f avg_ms=%7.2f (runs=%d)",
			label, lastCnt, float64(firstDur.Microseconds())/1000.0, avgMs, runs)
	}

	bench("M0_EN_SmashMem_p1", 5, func() (int, error) {
		r, err := s.SearchM0Paged(ctx, store.M0SearchRequest{Query: "SmashMem", Limit: 10})
		return len(r.Hits), err
	})
	bench("M0_ZH_性能_p1", 5, func() (int, error) {
		r, err := s.SearchM0Paged(ctx, store.M0SearchRequest{Query: "性能", Limit: 10})
		return len(r.Hits), err
	})
	bench("M0_COMMON_common_signal_p1", 5, func() (int, error) {
		r, err := s.SearchM0Paged(ctx, store.M0SearchRequest{Query: "common_signal", Limit: 10})
		return len(r.Hits), err
	})
	bench("M0_COMMON_paginate_3pages", 3, func() (int, error) {
		cur := ""
		total := 0
		for p := 0; p < 3; p++ {
			r, err := s.SearchM0Paged(ctx, store.M0SearchRequest{Query: "common_signal", Limit: 10, Cursor: cur})
			if err != nil {
				return total, err
			}
			total += len(r.Hits)
			cur = r.NextCursor
			if cur == "" {
				break
			}
		}
		return total, nil
	})
	bench("M0_ZERO_zh", 5, func() (int, error) {
		r, err := s.SearchM0Paged(ctx, store.M0SearchRequest{Query: "完全不存在的中文词", Limit: 10})
		return len(r.Hits), err
	})
	bench("M0_ZERO_en", 5, func() (int, error) {
		r, err := s.SearchM0Paged(ctx, store.M0SearchRequest{Query: "nonexistent_xyz_999", Limit: 10})
		return len(r.Hits), err
	})
	bench("M0_WS_common_signal_p1", 5, func() (int, error) {
		r, err := s.SearchM0Paged(ctx, store.M0SearchRequest{Query: "common_signal", Workspace: "/tmp/ws-alpha", Limit: 10})
		return len(r.Hits), err
	})
	bench("D_ListMemories_EN_SmashMem", 5, func() (int, error) {
		ms, err := s.ListMemoriesWithOpts(ctx, store.ListMemoriesOptions{Query: "SmashMem", Limit: 30})
		return len(ms), err
	})
	bench("D_ListMemories_ZH_性能", 5, func() (int, error) {
		ms, err := s.ListMemoriesWithOpts(ctx, store.ListMemoriesOptions{Query: "性能", Limit: 30})
		return len(ms), err
	})
	bench("D_ListMemories_COMMON", 5, func() (int, error) {
		ms, err := s.ListMemoriesWithOpts(ctx, store.ListMemoriesOptions{Query: "common_signal", Limit: 30})
		return len(ms), err
	})
	bench("D_ListMemories_ZERO", 5, func() (int, error) {
		ms, err := s.ListMemoriesWithOpts(ctx, store.ListMemoriesOptions{Query: "完全不存在的中文词", Limit: 30})
		return len(ms), err
	})
	bench("Graph_Stage1_D80_Visible", 5, func() (int, error) {
		g, err := s.BuildThreeLayerGraph(ctx, store.GraphQueryOptions{
			IncludeD:         true,
			VisibleDiaryOnly: true,
			IncludeOverlays:  []string{"__none__"},
			LimitPerLayer:    80,
		})
		return len(g.Nodes), err
	})
	bench("Graph_D_Query_ZH_性能", 5, func() (int, error) {
		g, err := s.BuildThreeLayerGraph(ctx, store.GraphQueryOptions{
			IncludeD:         true,
			VisibleDiaryOnly: true,
			IncludeOverlays:  []string{"__none__"},
			LimitPerLayer:    80,
			Query:            "性能",
		})
		return len(g.Nodes), err
	})

	// 3. Semantic equivalence assertions (Visible_T, ordering, pagination, D hydration, Graph edges).
	m0Smash, err := s.SearchM0Paged(ctx, store.M0SearchRequest{Query: "SmashMem", Limit: 50})
	if err != nil || len(m0Smash.Hits) == 0 {
		t.Fatalf("SearchM0Paged(SmashMem): hits=%d err=%v", len(m0Smash.Hits), err)
	}
	for i, h := range m0Smash.Hits {
		if h.SourceID == "src-perf-02" {
			t.Fatalf("withdrawn source src-perf-02 leaked into SearchM0Paged")
		}
		if h.IsMeta || h.BranchState != pgstore.BranchActive {
			t.Fatalf("meta/inactive projection leaked: %+v", h)
		}
		if i > 0 && h.Seq <= m0Smash.Hits[i-1].Seq {
			t.Fatalf("non-monotonic seq ordering: %d <= %d", h.Seq, m0Smash.Hits[i-1].Seq)
		}
	}

	// Verify ListMemoriesWithOpts hydrated fields match GetMemory field-for-field.
	dHits, err := s.ListMemoriesWithOpts(ctx, store.ListMemoriesOptions{Query: "性能", Limit: 10})
	if err != nil || len(dHits) != 10 {
		t.Fatalf("ListMemoriesWithOpts(性能): len=%d err=%v", len(dHits), err)
	}
	for _, m := range dHits {
		ref, err := s.GetMemory(ctx, m.Doc, m.Revision, m.EID)
		if err != nil {
			t.Fatalf("GetMemory %s: %v", m.Doc, err)
		}
		if !ref.Visible || m.Title != ref.Title || m.Body != ref.Body || m.Workspace != ref.Workspace || m.UnitType != ref.UnitType {
			t.Fatalf("hydrated memory mismatch for %s:\ngot=%+v\nref=%+v", m.Doc, m, ref)
		}
	}

	// Verify Stage 1 Diary Graph returns 80 visible nodes with intact intra-D links and HasMore=true.
	g1, err := s.BuildThreeLayerGraph(ctx, store.GraphQueryOptions{
		IncludeD:         true,
		VisibleDiaryOnly: true,
		IncludeOverlays:  []string{"__none__"},
		LimitPerLayer:    80,
	})
	if err != nil || len(g1.Nodes) != 80 || !g1.HasMore || len(g1.Edges) == 0 {
		t.Fatalf("Stage 1 Diary Graph unexpected: nodes=%d edges=%d hasMore=%v err=%v", len(g1.Nodes), len(g1.Edges), g1.HasMore, err)
	}
}
