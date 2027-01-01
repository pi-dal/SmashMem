package store_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/core/guard"
	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pi-dal/smashmem/internal/store"
)

func testRaceEnabled() bool {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}
	for _, s := range info.Settings {
		if s.Key == "-race" && s.Value == "true" {
			return true
		}
	}
	return false
}

func TestEvaluateWriteGuardP1ExactMVCCBoundedAllocsAndCrossProcessParity(t *testing.T) {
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

	const scope = "p1-guard-8585"
	s := store.New(pool, scope)
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	const (
		activeHeads   = 8585
		bgProjections = 50000
		numInlineSrc  = 120
		numChunkedSrc = 24
		chunkSz       = pgstore.DefaultSourceChunkSize
	)

	var srcRows, chunkRefRows [][]any
	type chunkItem struct {
		sha []byte
		dat []byte
	}
	uniqueChunks := map[string]chunkItem{}

	inlineBodies := make([][]byte, numInlineSrc)
	for i := 0; i < numInlineSrc; i++ {
		b := []byte(fmt.Sprintf("p1-inline-%03d %s\n", i, strings.Repeat("immutable snapshot write-guard policy constraint ", 80)))
		inlineBodies[i] = b
		srcRows = append(srcRows, []any{scope, fmt.Sprintf("src-p1-in-%03d", i), b, false, pgstore.SourceStorageInline, nil, nil})
	}

	chunkedBodies := make([][]byte, numChunkedSrc)
	var sharedChunk0SHA, sharedChunk0Orig []byte
	sharedPrefix := bytes.Repeat([]byte("shared-chunk0-prefix-0123456789abcdef"), 1800) // > 64 KiB so chunk 0 is shared across ALL 24 chunked sources (even multiplicity 24x!)
	for i := 0; i < numChunkedSrc; i++ {
		tail := bytes.Repeat([]byte(fmt.Sprintf("tail-ch-%02d-abcdef0123456789", i)), 2800)
		b := append(append([]byte(nil), sharedPrefix...), tail...)
		chunkedBodies[i] = b
		srcID := fmt.Sprintf("src-p1-ch-%03d", i)
		fSum := sha256.Sum256(b)
		srcRows = append(srcRows, []any{scope, srcID, nil, false, pgstore.SourceStorageChunked, len(b), fSum[:]})
		cIdx := 0
		for off := 0; off < len(b); off += chunkSz {
			cEnd := min(off+chunkSz, len(b))
			blk := b[off:cEnd]
			cSum := sha256.Sum256(blk)
			if sharedChunk0SHA == nil {
				sharedChunk0SHA = append([]byte(nil), cSum[:]...)
				sharedChunk0Orig = append([]byte(nil), blk...)
			}
			k := string(cSum[:])
			if _, exists := uniqueChunks[k]; !exists {
				uniqueChunks[k] = chunkItem{sha: append([]byte(nil), cSum[:]...), dat: append([]byte(nil), blk...)}
			}
			chunkRefRows = append(chunkRefRows, []any{scope, srcID, cIdx, cSum[:], off, cEnd})
			cIdx++
		}
	}

	projRows := make([][]any, 0, activeHeads+bgProjections+16)
	// Add 50,000 background session projections so pm_projections B-tree depth reflects multi-session storage.
	bgSum := sha256.Sum256(inlineBodies[0][:64])
	bgSlice := string(inlineBodies[0][:64])
	for i := 0; i < bgProjections; i++ {
		projRows = append(projRows, []any{
			scope, fmt.Sprintf("proj-bg-sess-%06d", i), "src-p1-in-000", nil, 0, 64, bgSum[:], bgSlice, false, "active",
		})
	}

	// Add a root + depth-1 child projection for nested projection coverage.
	nestedRootSum := sha256.Sum256(inlineBodies[1][:128])
	nestedChildSum := sha256.Sum256(inlineBodies[1][:64])
	projRows = append(projRows,
		[]any{scope, "proj-p1-nested-root", "src-p1-in-001", nil, 0, 128, nestedRootSum[:], string(inlineBodies[1][:128]), false, "active"},
		[]any{scope, "proj-p1-nested-child", "src-p1-in-001", "proj-p1-nested-root", 0, 64, nestedChildSum[:], string(inlineBodies[1][:64]), false, "active"},
	)

	docRows := make([][]any, 0, activeHeads)
	revRows := make([][]any, 0, activeHeads+250)
	entryRows := make([][]any, 0, activeHeads+250)
	emRows := make([][]any, 0, activeHeads+240)
	manRows := make([][]any, 0, activeHeads+250)

	for i := 0; i < activeHeads; i++ {
		docID := fmt.Sprintf("p1-mem-%05d", i)
		headRev := 1
		if i < 250 {
			headRev = 2
		}
		var pid string
		switch {
		case i == 5:
			pid = "proj-p1-nested-child"
		case i%5 == 0:
			ci := i % numChunkedSrc
			srcID := fmt.Sprintf("src-p1-ch-%03d", ci)
			// Half inside shared chunk 0, half crossing chunk 0 -> chunk 1 boundary!
			st := 128 + (i % 40)
			en := st + 96
			if i%10 == 0 {
				st = chunkSz - 40
				en = chunkSz + 56
			}
			win := chunkedBodies[ci][st:en]
			sum := sha256.Sum256(win)
			pid = fmt.Sprintf("proj-p1-d-%05d", i)
			projRows = append(projRows, []any{scope, pid, srcID, nil, st, en, sum[:], string(win), false, "active"})
		default:
			ii := i % numInlineSrc
			srcID := fmt.Sprintf("src-p1-in-%03d", ii)
			st := (i % 16) * 20
			en := st + 100
			win := inlineBodies[ii][st:en]
			sum := sha256.Sum256(win)
			pid = fmt.Sprintf("proj-p1-d-%05d", i)
			projRows = append(projRows, []any{scope, pid, srcID, nil, st, en, sum[:], string(win), false, "active"})
		}

		docRows = append(docRows, []any{scope, docID, headRev})
		if headRev == 2 {
			revRows = append(revRows, []any{scope, docID, 1})
			entryRows = append(entryRows, []any{scope, docID, 1, "e1", "superseded rev 1 body", "active"})
			emRows = append(emRows, []any{scope, docID, 1, "e1", pid})
			manRows = append(manRows, []any{scope, docID, 1, pid})
		}

		body := fmt.Sprintf("architectural memory %05d: enforce isolated MVCC snapshot reads (%05d)", i, i)
		switch i {
		case 12:
			body = "bash rotate-keys requires verified inline prerequisite"
		case 13:
			body = "write config/prod.yaml follows rotate-keys policy"
		case 20:
			body = "edit internal/auth/token.go backed by shared chunk0 proof"
		case 30:
			body = "delete cluster/prod-db requires legacy revision manifest proof"
		}
		revRows = append(revRows, []any{scope, docID, headRev})
		entryRows = append(entryRows, []any{scope, docID, headRev, "e1", body, "active"})
		// Include 10 fallback legacy revisions (pm_manifest only, NO pm_entry_manifest rows, including i==30)
		if i < 25 || i >= 35 {
			emRows = append(emRows, []any{scope, docID, headRev, "e1", pid})
		}
		manRows = append(manRows, []any{scope, docID, headRev, pid})
	}

	revOf := func(idx int) int {
		if idx < 250 {
			return 2
		}
		return 1
	}
	linkRows := make([][]any, 0, 600)
	linkRows = append(linkRows,
		[]any{scope, "p1-mem-00013", revOf(13), "e1", pgstore.Requires, "p1-mem-00012", revOf(12), "e1"},
	)
	for i := 50; i < 649; i++ {
		kind := pgstore.Requires
		switch i % 4 {
		case 1:
			kind = pgstore.Supplements
		case 2:
			kind = pgstore.Corrects
		case 3:
			kind = pgstore.Related
		}
		linkRows = append(linkRows, []any{
			scope, fmt.Sprintf("p1-mem-%05d", i+1), revOf(i + 1), "e1",
			kind, fmt.Sprintf("p1-mem-%05d", i), revOf(i), "e1",
		})
	}

	chunkRows := make([][]any, 0, len(uniqueChunks))
	for _, ci := range uniqueChunks {
		chunkRows = append(chunkRows, []any{scope, ci.sha, len(ci.dat), ci.dat})
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin seed tx: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	mustCopy := func(tbl string, cols []string, rows [][]any) {
		t.Helper()
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{tbl}, cols, pgx.CopyFromRows(rows)); err != nil {
			t.Fatalf("CopyFrom %s: %v", tbl, err)
		}
	}
	mustCopy("pm_sources", []string{"scope", "source_id", "body", "withdrawn", "storage_mode", "body_bytes", "body_sha256"}, srcRows)
	mustCopy("pm_source_chunks", []string{"scope", "chunk_sha256", "byte_length", "data"}, chunkRows)
	mustCopy("pm_source_chunk_refs", []string{"scope", "source_id", "chunk_idx", "chunk_sha256", "byte_start", "byte_end"}, chunkRefRows)
	mustCopy("pm_projections", []string{"scope", "projection_id", "source_id", "parent_projection_id", "byte_start", "byte_end", "digest", "body", "is_meta", "branch_state"}, projRows)
	mustCopy("pm_documents", []string{"scope", "doc_id", "head_revision"}, docRows)
	mustCopy("pm_revisions", []string{"scope", "doc_id", "revision"}, revRows)
	mustCopy("pm_entries", []string{"scope", "doc_id", "revision", "eid", "body", "status"}, entryRows)
	mustCopy("pm_entry_manifest", []string{"scope", "doc_id", "revision", "eid", "projection_id"}, emRows)
	mustCopy("pm_manifest", []string{"scope", "doc_id", "revision", "projection_id"}, manRows)
	mustCopy("pm_links", []string{"scope", "doc_id", "revision", "src_eid", "kind", "dst_doc", "dst_revision", "dst_eid"}, linkRows)
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit seed tx: %v", err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE`); err != nil {
		t.Fatalf("ANALYZE: %v", err)
	}

	req := store.GuardCheckRequest{
		Tools: map[string]guard.Mode{
			"write":  guard.Write,
			"edit":   guard.Write,
			"delete": guard.Destructive,
		},
		IdentArgs: []string{"path"},
		Calls: []guard.Call{
			{Tool: "write", Args: map[string]any{"path": "config/prod.yaml"}},
			{Tool: "edit", Args: map[string]any{"path": "internal/auth/token.go"}},
			{Tool: "delete", Args: map[string]any{"path": "cluster/prod-db"}},
		},
	}

	want0, err := referenceEvaluateWriteGuard(ctx, pool, scope, req)
	if err != nil {
		t.Fatalf("referenceEvaluateWriteGuard healthy: %v", err)
	}
	gotCold, err := s.EvaluateWriteGuard(ctx, req)
	if err != nil {
		t.Fatalf("EvaluateWriteGuard cold: %v", err)
	}
	assertGuardParity(t, "p1-8585-cold", gotCold, want0)

	// Measure warm allocations & latency over 21 runs.
	runtime.GC()
	var mBefore, mAfter runtime.MemStats
	const warmRuns = 21
	durs := make([]time.Duration, warmRuns)
	runtime.ReadMemStats(&mBefore)
	for i := 0; i < warmRuns; i++ {
		t0 := time.Now()
		got, err := s.EvaluateWriteGuard(ctx, req)
		durs[i] = time.Since(t0)
		if err != nil {
			t.Fatalf("EvaluateWriteGuard warm %d: %v", i, err)
		}
		if !got.Allowed || got.Checked != activeHeads {
			t.Fatalf("warm %d unexpected: allowed=%v checked=%d", i, got.Allowed, got.Checked)
		}
	}
	runtime.ReadMemStats(&mAfter)
	sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
	p50 := durs[warmRuns/2]
	p95 := durs[(warmRuns*95)/100]
	allocBytesPerOp := (mAfter.TotalAlloc - mBefore.TotalAlloc) / warmRuns
	allocsPerOp := (mAfter.Mallocs - mBefore.Mallocs) / warmRuns

	t.Logf("P1_GUARD_8585_50KPROJS warm_p50=%v warm_p95=%v allocs_op=%d alloc_bytes_op=%d stage=%+v", p50, p95, allocsPerOp, allocBytesPerOp, s.LastGuardStageProfile())

	// Unoptimized path re-transfers all 8,585 e.body strings + ANY(8585) projection_ids + text xmin/ctid (~30.7 MB/op).
	// Exact per-tuple MVCC reuse must keep warm allocation < 12 MiB/op and warm p50 < 50ms, p95 < 100ms
	// (under -race ThreadSanitizer instrumentation, core/guard.Evaluate alone adds ~22ms of TSan CPU checks).
	if allocBytesPerOp > 12*1024*1024 {
		t.Fatalf("warm EvaluateWriteGuard allocated %d bytes/op (> 12 MiB/op budget); full body/projection round-trip not eliminated", allocBytesPerOp)
	}
	maxP50, maxP95 := 50*time.Millisecond, 100*time.Millisecond
	if testRaceEnabled() {
		maxP50, maxP95 = 150*time.Millisecond, 250*time.Millisecond
	}
	if p50 >= maxP50 || p95 >= maxP95 {
		t.Fatalf("warm EvaluateWriteGuard latency p50=%v p95=%v exceeds target (p50<%v, p95<%v, race=%v)", p50, p95, maxP50, maxP95, testRaceEnabled())
	}

	// Adversarial cross-process parity checks:
	extPool, err := pgxpool.NewWithConfig(ctx, pool.Config().Copy())
	if err != nil {
		t.Fatalf("extPool: %v", err)
	}
	t.Cleanup(extPool.Close)

	// 1. Cross-process inline source withdrawal (src-p1-in-012 backs p1-mem-00012, required by p1-mem-00013 -> blocks Call 0)
	if _, err := extPool.Exec(ctx, `UPDATE pm_sources SET withdrawn = true WHERE scope = $1 AND source_id = 'src-p1-in-012'`, scope); err != nil {
		t.Fatal(err)
	}
	gotWD, err := s.EvaluateWriteGuard(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	wantWD, err := referenceEvaluateWriteGuard(ctx, pool, scope, req)
	if err != nil {
		t.Fatal(err)
	}
	assertGuardParity(t, "p1-cross-proc-inline-withdraw", gotWD, wantWD)
	if gotWD.Allowed {
		t.Fatalf("expected Call 0 blocked after cross-process inline withdrawal")
	}

	// Restore src-p1-in-012, then tamper 24x shared chunk 0 via same-tx double update -> blocks Call 1 (p1-mem-00020)
	if _, err := extPool.Exec(ctx, `UPDATE pm_sources SET withdrawn = false WHERE scope = $1 AND source_id = 'src-p1-in-012'`, scope); err != nil {
		t.Fatal(err)
	}
	cTx, err := extPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cTx.Rollback(context.Background()) }()
	if _, err := cTx.Exec(ctx, `UPDATE pm_source_chunks SET data = set_byte(data, 0, (get_byte(data, 0) + 1) % 256) WHERE scope = $1 AND chunk_sha256 = $2`, scope, sharedChunk0SHA); err != nil {
		t.Fatal(err)
	}
	if _, err := cTx.Exec(ctx, `UPDATE pm_source_chunks SET data = set_byte(data, 2, (get_byte(data, 2) + 1) % 256) WHERE scope = $1 AND chunk_sha256 = $2`, scope, sharedChunk0SHA); err != nil {
		t.Fatal(err)
	}
	if err := cTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	gotChunkTamper, err := s.EvaluateWriteGuard(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	wantChunkTamper, err := referenceEvaluateWriteGuard(ctx, pool, scope, req)
	if err != nil {
		t.Fatal(err)
	}
	assertGuardParity(t, "p1-24x-shared-chunk-double-update", gotChunkTamper, wantChunkTamper)
	if gotChunkTamper.Allowed {
		t.Fatalf("expected Call 1 blocked after 24x shared chunk double-update tamper")
	}

	// Restore shared chunk 0, then withdraw src-p1-ch-006 (backs fallback pm_manifest-only p1-mem-00030 -> blocks Call 2)
	if _, err := extPool.Exec(ctx, `UPDATE pm_source_chunks SET data = $3 WHERE scope = $1 AND chunk_sha256 = $2`, scope, sharedChunk0SHA, sharedChunk0Orig); err != nil {
		t.Fatal(err)
	}
	if _, err := extPool.Exec(ctx, `UPDATE pm_sources SET withdrawn = true WHERE scope = $1 AND source_id = 'src-p1-ch-006'`, scope); err != nil {
		t.Fatal(err)
	}
	gotFallbackWD, err := s.EvaluateWriteGuard(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	wantFallbackWD, err := referenceEvaluateWriteGuard(ctx, pool, scope, req)
	if err != nil {
		t.Fatal(err)
	}
	assertGuardParity(t, "p1-fallback-manifest-withdraw", gotFallbackWD, wantFallbackWD)
	if gotFallbackWD.Allowed {
		t.Fatalf("expected Call 2 blocked after fallback-manifest chunked source withdrawal")
	}

	// Also verify direct SQL mutation of pm_entries.body (with trigger temporarily bypassed) invalidates any per-entry MVCC body cache!
	eTx, err := extPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eTx.Rollback(context.Background()) }()
	if _, err := eTx.Exec(ctx, `ALTER TABLE pm_entries DISABLE TRIGGER pm_entries_immutable`); err != nil {
		t.Fatal(err)
	}
	if _, err := eTx.Exec(ctx, `UPDATE pm_entries SET body = 'write config/prod.yaml governed by faulted fallback entry' WHERE scope = $1 AND doc_id = 'p1-mem-00030' AND revision = 2 AND eid = 'e1'`, scope); err != nil {
		t.Fatal(err)
	}
	if _, err := eTx.Exec(ctx, `ALTER TABLE pm_entries ENABLE TRIGGER pm_entries_immutable`); err != nil {
		t.Fatal(err)
	}
	if err := eTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	gotBodyMut, err := s.EvaluateWriteGuard(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	wantBodyMut, err := referenceEvaluateWriteGuard(ctx, pool, scope, req)
	if err != nil {
		t.Fatal(err)
	}
	assertGuardParity(t, "p1-entry-body-mvcc-mutation", gotBodyMut, wantBodyMut)
}
