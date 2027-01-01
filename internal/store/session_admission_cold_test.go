package store_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pi-dal/smashmem/internal/store"
)

func artifactBodiesTotalBlocksReadAndHit(ctx context.Context, t *testing.T, pool *pgxpool.Pool) int64 {
	t.Helper()
	// Flush backend pgstat counters inside a short query so pg_statio reflects prior tx activity.
	_, _ = pool.Exec(ctx, `SELECT pg_stat_force_next_flush()`)
	var total int64
	err := pool.QueryRow(ctx, `
		SELECT COALESCE(
			s.heap_blks_read + s.heap_blks_hit +
			COALESCE(s.idx_blks_read, 0) + COALESCE(s.idx_blks_hit, 0) +
			COALESCE(s.toast_blks_read, 0) + COALESCE(s.toast_blks_hit, 0) +
			COALESCE(s.tidx_blks_read, 0) + COALESCE(s.tidx_blks_hit, 0),
			0
		)
		FROM pg_statio_user_tables s
		WHERE s.relid = 'pm_artifact_bodies'::regclass`).Scan(&total)
	if err != nil {
		t.Fatalf("query pg_statio_user_tables(pm_artifact_bodies): %v", err)
	}
	return total
}

func artifactBodiesToastBlocksReadAndHit(ctx context.Context, t *testing.T, pool *pgxpool.Pool) int64 {
	t.Helper()
	_, _ = pool.Exec(ctx, `SELECT pg_stat_force_next_flush()`)
	var toastTotal int64
	err := pool.QueryRow(ctx, `
		SELECT COALESCE(s.toast_blks_read, 0) + COALESCE(s.toast_blks_hit, 0) +
		       COALESCE(s.tidx_blks_read, 0) + COALESCE(s.tidx_blks_hit, 0)
		FROM pg_statio_user_tables s
		WHERE s.relid = 'pm_artifact_bodies'::regclass`).Scan(&toastTotal)
	if err != nil {
		t.Fatalf("query toast blocks(pm_artifact_bodies): %v", err)
	}
	return toastTotal
}

// TestColdSessionVerifyAvoidsArtifactBodiesToastScanAndBoundedAllocs verifies that a brand-new
// cold Store executing ThreadActivity / ThreadStepsPage:
//  1. Never detoasts large non-tool_call (e.g. 28 KiB tool_return) rows in pm_artifact_bodies
//     when computing exact SmashStepCount.
//  2. Bounds per-step Go heap allocations on cold multi-source chunked session verification.
//  3. Produces exact counts (TotalSteps, MsgCount, ToolCount, SmashStepCount, M0Anchored) across
//     mixed shared (pm_artifact_bodies) and inline tool_call rows, ignoring false-positive CLI flags.
func TestColdSessionVerifyAvoidsArtifactBodiesToastScanAndBoundedAllocs(t *testing.T) {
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

	const scope = "cold-toast-alloc"
	seedStore := store.New(pool, scope)
	if err := seedStore.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	const (
		tid         = "pi:cold-3k"
		sessID      = "sess-cold-3k"
		numSources  = 4
		stepsPerSrc = 750
		totalSteps  = numSources * stepsPerSrc // 3,000 steps
		chunkSz     = pgstore.DefaultSourceChunkSize
	)

	// Build 320 unique ~24 KiB incompressible hex tool_return bodies in pm_artifact_bodies so
	// PostgreSQL stores them out-of-line in TOAST pages (cannot compress pseudo-random hex < 2KB).
	makeIncompressibleBody := func(seed int) string {
		var sb strings.Builder
		sb.Grow(24 * 1024)
		var state [32]byte
		state[0] = byte(seed)
		state[1] = byte(seed >> 8)
		for chunk := 0; chunk < 384; chunk++ {
			state[2] = byte(chunk)
			state[3] = byte(chunk >> 8)
			state = sha256.Sum256(state[:])
			fmt.Fprintf(&sb, "%x\n", state)
		}
		return sb.String()
	}

	var raw bytes.Buffer
	incEnds := make([]int, numSources)
	sources := make([]string, numSources)
	for k := 0; k < numSources; k++ {
		sources[k] = fmt.Sprintf("src-cold3k-%02d", k)
	}

	artBodies := map[string]string{}
	addSharedBody := func(b string) []byte {
		sum := sha256.Sum256([]byte(b))
		artBodies[string(sum[:])] = b
		return sum[:]
	}

	var projRows [][]any
	var artRows [][]any
	wantMsg := 0
	wantTool := 0
	wantSmash := 0

	for i := 0; i < totalSteps; i++ {
		si := i / stepsPerSrc
		srcID := sources[si]
		var kind, role, body string
		useShared := true

		switch i % 4 {
		case 0:
			kind = string(pgstore.HGMessage)
			role = "user"
			wantMsg++
			body = fmt.Sprintf("user message %05d asking about cold verification", i)
		case 1:
			kind = string(pgstore.HGToolCall)
			role = "tool_call"
			wantTool++
			switch {
			case i == 1:
				// Shared MCP smash_recall
				body = `smash_recall {"query":"cold session admission","workspace":"/tmp/ws-cold"}`
				wantSmash++
			case i == 401 || i == 801:
				// Shared repeated bash smashmem CLI call (counts twice!)
				body = `bash {"command":"smashmem memories search --json 'mvcc proof'"}`
				wantSmash++
			case i == 1201:
				// Inline (non-shared) codemode smashmem__trace call
				body = `run_code {"code":"await smashmem__trace({target:'mem-1'})"}`
				useShared = false
				wantSmash++
			case i == 1601:
				// False positive: smashmem --help must NOT be counted as SmashStepCount!
				body = `bash {"command":"smashmem --help"}`
			case i == 2001:
				// False positive: smashmem status daemon admin command must NOT be counted!
				body = `bash {"command":"smashmem status"}`
				useShared = false
			default:
				body = fmt.Sprintf(`read_file {"path":"internal/store/file_%02d.go"}`, i%25)
			}
		case 2:
			kind = string(pgstore.HGToolReturn)
			role = "tool_return"
			wantTool++
			if i < 1280 {
				// 320 distinct ~24 KiB incompressible TOASTed tool_return bodies in pm_artifact_bodies
				body = makeIncompressibleBody(i)
			} else {
				body = "ok\tinternal/store\t0.042s"
			}
		default:
			kind = string(pgstore.HGMessage)
			role = "assistant"
			wantMsg++
			body = fmt.Sprintf("assistant summary %05d verified", i)
		}

		line := fmt.Sprintf("[%s step=%d] %s\n", role, i+1, body)
		st := raw.Len()
		raw.WriteString(line)
		en := raw.Len()
		if (i+1)%stepsPerSrc == 0 {
			incEnds[si] = en
		}

		pid := fmt.Sprintf("p-c3k-%05d", i)
		aid := fmt.Sprintf("a-c3k-%05d", i)
		dig := sha256.Sum256(raw.Bytes()[st:en])
		projRows = append(projRows, []any{scope, pid, srcID, nil, st, en, dig[:], line, nil, false, "active"})
		if useShared {
			bSHA := addSharedBody(body)
			artRows = append(artRows, []any{scope, sessID, aid, kind, i + 1, nil, bSHA, []string{}, pid})
		} else {
			artRows = append(artRows, []any{scope, sessID, aid, kind, i + 1, body, nil, []string{}, pid})
		}
	}

	fullRaw := raw.Bytes()
	type cRow struct {
		sha []byte
		dat []byte
	}
	chunks := map[string]cRow{}
	var srcRows, refRows, tsRows, abRows [][]any
	now := time.Now().UTC()
	for si := 0; si < numSources; si++ {
		sb := fullRaw[:incEnds[si]]
		fSum := sha256.Sum256(sb)
		srcRows = append(srcRows, []any{scope, sources[si], nil, false, pgstore.SourceStorageChunked, len(sb), fSum[:]})
		tsRows = append(tsRows, []any{scope, tid, sessID, sources[si], "/tmp/ws-cold", now})
		cIdx := 0
		for off := 0; off < len(sb); off += chunkSz {
			cEnd := min(off+chunkSz, len(sb))
			blk := sb[off:cEnd]
			cSum := sha256.Sum256(blk)
			k := string(cSum[:])
			if _, ok := chunks[k]; !ok {
				chunks[k] = cRow{sha: append([]byte(nil), cSum[:]...), dat: append([]byte(nil), blk...)}
			}
			refRows = append(refRows, []any{scope, sources[si], cIdx, cSum[:], off, cEnd})
			cIdx++
		}
	}
	chunkRows := make([][]any, 0, len(chunks))
	for _, cr := range chunks {
		chunkRows = append(chunkRows, []any{scope, cr.sha, len(cr.dat), cr.dat})
	}
	for shaKey, b := range artBodies {
		abRows = append(abRows, []any{scope, []byte(shaKey), b})
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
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
	mustCopy("pm_source_chunk_refs", []string{"scope", "source_id", "chunk_idx", "chunk_sha256", "byte_start", "byte_end"}, refRows)
	mustCopy("pm_projections", []string{"scope", "projection_id", "source_id", "parent_projection_id", "byte_start", "byte_end", "digest", "body", "body_sha256", "is_meta", "branch_state"}, projRows)
	mustCopy("pm_artifact_bodies", []string{"scope", "body_sha256", "body"}, abRows)
	mustCopy("pm_hg_artifacts", []string{"scope", "session_id", "artifact_id", "kind", "step_idx", "body", "body_sha256", "entities", "projection_id"}, artRows)
	mustCopy("sm_thread_sources", []string{"scope", "thread_id", "session_id", "source_id", "workspace", "created_at"}, tsRows)
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := seedStore.UpsertThread(ctx, store.Thread{
		ThreadID: tid, SourceKind: "pi", SourceID: sources[numSources-1], SessionID: sessID,
		Title: "Cold TOAST & alloc regression session", Workspace: "/tmp/ws-cold",
		TurnCount: totalSteps / 2, ArtifactCount: totalSteps, StartedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("UpsertThread: %v", err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE`); err != nil {
		t.Fatalf("ANALYZE: %v", err)
	}

	// Verify TOAST storage actually exists on pm_artifact_bodies so the check is non-trivial.
	var toastBytes int64
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(pg_relation_size(c.reltoastrelid), 0)
		FROM pg_class c
		WHERE c.oid = 'pm_artifact_bodies'::regclass`).Scan(&toastBytes); err != nil {
		t.Fatalf("check toast relation size: %v", err)
	}
	if toastBytes < 2*1024*1024 {
		t.Fatalf("expected >=2MiB TOAST data on pm_artifact_bodies for 320x24KiB incompressible bodies, got %d bytes", toastBytes)
	}

	toastBefore := artifactBodiesToastBlocksReadAndHit(ctx, t, pool)
	totalAbBefore := artifactBodiesTotalBlocksReadAndHit(ctx, t, pool)

	coldStore := store.New(pool, scope)
	runtime.GC()
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	act, err := coldStore.ThreadActivity(ctx, tid, "", 20)
	runtime.ReadMemStats(&m1)
	if err != nil {
		t.Fatalf("cold ThreadActivity: %v", err)
	}
	if act.SmashCallCount != wantSmash {
		t.Fatalf("cold ThreadActivity SmashCallCount=%d, want %d", act.SmashCallCount, wantSmash)
	}

	toastDelta := artifactBodiesToastBlocksReadAndHit(ctx, t, pool) - toastBefore
	totalAbDelta := artifactBodiesTotalBlocksReadAndHit(ctx, t, pool) - totalAbBefore
	coldAllocs := m1.Mallocs - m0.Mallocs

	if toastDelta > 10 {
		t.Fatalf("cold ThreadActivity detoasted %d pm_artifact_bodies TOAST blocks (total ab blocks=%d); want <= 10 (must probe only deduplicated tool_call body_sha256 PKs, never full-scan tool_return TOAST pages)",
			toastDelta, totalAbDelta)
	}
	// 3,000 steps: baseline ec85851 allocates >105,000 objects (~35 allocs/step) due to text Scan + verifyFetchedRootProjections + projCache.
	// Optimized cold verify must stay <= 25,000 objects (< ~8 allocs/step).
	const maxColdAllocs3k = 25_000
	if coldAllocs > maxColdAllocs3k {
		t.Fatalf("cold ThreadActivity on 3,000 chunked steps allocated %d heap objects (want <= %d)", coldAllocs, maxColdAllocs3k)
	}

	// Brand-new Store cold ThreadStepsPage must also report exact session stats & warm transition.
	coldStore2 := store.New(pool, scope)
	page, err := coldStore2.ThreadStepsPage(ctx, tid, store.ThreadStepsPageOptions{
		Offset: 0, Limit: 20, IncludeTools: true, PreviewBytes: 4096, IncludeThread: true,
	})
	if err != nil {
		t.Fatalf("cold ThreadStepsPage: %v", err)
	}
	if page.TotalSteps != totalSteps || page.MsgCount != wantMsg || page.ToolCount != wantTool || page.SmashStepCount != wantSmash || !page.M0Anchored {
		t.Fatalf("cold ThreadStepsPage stats mismatch: got total=%d msg=%d tool=%d smash=%d m0=%v, want total=%d msg=%d tool=%d smash=%d m0=true",
			page.TotalSteps, page.MsgCount, page.ToolCount, page.SmashStepCount, page.M0Anchored,
			totalSteps, wantMsg, wantTool, wantSmash)
	}
	if coldStore2.LastSessionStageProfile().WarmHit {
		t.Fatalf("expected first call on coldStore2 to have WarmHit=false")
	}
	actWarm, err := coldStore2.ThreadActivity(ctx, tid, page.RevisionToken, 20)
	if err != nil || !actWarm.Unchanged {
		t.Fatalf("follow-up warm ThreadActivity failed: unchanged=%v err=%v", actWarm.Unchanged, err)
	}
	if !coldStore2.LastSessionStageProfile().WarmHit {
		t.Fatalf("expected second call on coldStore2 to hit exact MVCC warm proof (WarmHit=true)")
	}
}

// TestColdSessionAdmissionEquivalenceAndAdversarialMatrix exercises brand-new cold Store instances
// against the SMASH kernel Gate(GateEntryAware) ground-truth oracle across mixed inline + shared-chunk
// sources, cross-source depth-15/depth-16/cyclic parent chains, chunk ref anomalies, W^up_T citing
// closures (including fallback pm_manifest-only revisions and budget overflows), and cold->warm transitions.
func TestColdSessionAdmissionEquivalenceAndAdversarialMatrix(t *testing.T) {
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

	var curSchema string
	if err := pool.QueryRow(ctx, `SELECT current_schema()`).Scan(&curSchema); err != nil {
		t.Fatalf("current_schema: %v", err)
	}
	extConn, err := pgx.Connect(ctx, srv.DSN)
	if err != nil {
		t.Fatalf("pgx.Connect ext: %v", err)
	}
	t.Cleanup(func() { _ = extConn.Close(context.Background()) })
	if _, err := extConn.Exec(ctx, fmt.Sprintf(`SET search_path TO %s`, pgx.Identifier{curSchema}.Sanitize())); err != nil {
		t.Fatalf("extConn search_path: %v", err)
	}

	const scope = "cold-eq-matrix"
	baseStore := store.New(pool, scope)
	if err := baseStore.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	const tid = "pi:cold-matrix"
	// 4 incremental chunked sources (even multiplicity 4x on shared prefix chunk 0!) x 210 steps = 840 chunked steps.
	chunkSources, tailStepID, prefixProjID := seedMultiSourceChunkedSession(t, baseStore, tid, "sess-matrix", "/tmp/ws-matrix", 4, 210)

	// Add 2 inline M0 sources:
	// - src-inline-anc: backsONLY ancestor projections in a cross-source depth-15 chain (no direct depth-0 artifact sits on src-inline-anc!)
	// - src-inline-direct: backs a direct inline artifact step + an unhinted mid-session single-step source.
	inlineAncRaw := []byte("[ancestor inline source] root span backing cross-source depth-15 projection chain\n")
	if err := baseStore.PG().PutSource(ctx, scope, "src-inline-anc", inlineAncRaw); err != nil {
		t.Fatalf("PutSource inline-anc: %v", err)
	}
	if err := baseStore.PG().PutProjection(ctx, scope, pgstore.Projection{
		ID: "proj-inline-anc-d00", Source: "src-inline-anc", Start: 0, End: len(inlineAncRaw), Body: string(inlineAncRaw),
	}); err != nil {
		t.Fatalf("PutProjection inline-anc-d00: %v", err)
	}
	prevPID := "proj-inline-anc-d00"
	// Walk 15 hops across inline -> chunked -> inline sources (depth 15 must be admitted!).
	var p0Start, p0End int
	var p0Body string
	if err := pool.QueryRow(ctx, `SELECT byte_start, byte_end, body FROM pm_projections WHERE scope=$1 AND projection_id=$2`,
		scope, prefixProjID).Scan(&p0Start, &p0End, &p0Body); err != nil {
		t.Fatalf("read prefixProjID: %v", err)
	}
	for d := 1; d <= 15; d++ {
		curPID := fmt.Sprintf("proj-xsrc-d%02d", d)
		if d%2 == 1 {
			if err := baseStore.PG().PutProjection(ctx, scope, pgstore.Projection{
				ID: curPID, Source: chunkSources[d%len(chunkSources)], Parent: prevPID,
				Start: p0Start, End: p0End, Body: p0Body,
			}); err != nil {
				t.Fatalf("PutProjection d=%d: %v", d, err)
			}
		} else {
			if err := baseStore.PG().PutProjection(ctx, scope, pgstore.Projection{
				ID: curPID, Source: "src-inline-anc", Parent: prevPID,
				Start: 0, End: len(inlineAncRaw), Body: string(inlineAncRaw),
			}); err != nil {
				t.Fatalf("PutProjection d=%d: %v", d, err)
			}
		}
		prevPID = curPID
	}
	if err := baseStore.PG().PutArtifact(ctx, scope, "sess-matrix", pgstore.HGArtifact{
		ID: "art-sess-matrix-xsrc-d15", Kind: pgstore.HGMessage, Step: 900,
		Body: "cross-source depth-15 valid step", ProjectionID: prevPID,
	}); err != nil {
		t.Fatalf("PutArtifact xsrc-d15: %v", err)
	}

	// Single-step mid-session inline source (never recorded in sm_thread_sources, testing unhinted source discovery!).
	inlineMidRaw := []byte("[tool_call step=425] smash_trace {\"target\":\"mem-matrix\"}\n")
	if err := baseStore.PG().PutSource(ctx, scope, "src-inline-mid-1step", inlineMidRaw); err != nil {
		t.Fatalf("PutSource inline-mid: %v", err)
	}
	if err := baseStore.PG().PutProjection(ctx, scope, pgstore.Projection{
		ID: "proj-inline-mid-1step", Source: "src-inline-mid-1step", Start: 0, End: len(inlineMidRaw), Body: string(inlineMidRaw),
	}); err != nil {
		t.Fatalf("PutProjection inline-mid: %v", err)
	}
	if err := baseStore.PG().PutArtifact(ctx, scope, "sess-matrix", pgstore.HGArtifact{
		ID: "art-sess-matrix-mid-inline", Kind: pgstore.HGToolCall, Step: 425,
		Body: `smash_trace {"target":"mem-matrix"}`, ProjectionID: "proj-inline-mid-1step",
	}); err != nil {
		t.Fatalf("PutArtifact inline-mid: %v", err)
	}

	var savedToken string
	assertColdAndWarmParity := func(label string, wantAdmitted bool) {
		t.Helper()
		refErr := referenceSessionAdmitted(ctx, t, pool, baseStore, tid)
		if wantAdmitted && refErr != nil {
			t.Fatalf("%s: oracle Gate(GateEntryAware) expected admitted, got %v", label, refErr)
		}
		if !wantAdmitted && refErr == nil {
			t.Fatalf("%s: oracle Gate(GateEntryAware) expected withheld, got nil", label)
		}

		// Every endpoint is tested on its OWN brand-new cold Store (0 cached state!).
		sColdAct := store.New(pool, scope)
		act, actErr := sColdAct.ThreadActivity(ctx, tid, savedToken, 20)

		sColdPage := store.New(pool, scope)
		page, pageErr := sColdPage.ThreadStepsPage(ctx, tid, store.ThreadStepsPageOptions{
			Offset: 780, Limit: 40, IncludeTools: true, PreviewBytes: 2048, IncludeThread: true,
		})

		sColdDet := store.New(pool, scope)
		det, detErr := sColdDet.ThreadStepDetail(ctx, tid, tailStepID, "")

		sColdGet := store.New(pool, scope)
		_, arts, getErr := sColdGet.GetThread(ctx, tid)

		if wantAdmitted {
			if actErr != nil || pageErr != nil || detErr != nil || getErr != nil {
				t.Fatalf("%s: expected cold endpoints admitted, got act=%v page=%v det=%v get=%v",
					label, actErr, pageErr, detErr, getErr)
			}
			savedToken = act.RevisionToken
			if act.SmashCallCount != 2 || page.SmashStepCount != 2 {
				t.Fatalf("%s: expected Smash count=2 (1 shared/chunked + 1 inline), got act=%d page=%d",
					label, act.SmashCallCount, page.SmashStepCount)
			}
			// Verify warm follow-up on sColdAct hits warm proof and matches!
			warmAct, warmErr := sColdAct.ThreadActivity(ctx, tid, savedToken, 20)
			if warmErr != nil || !warmAct.Unchanged || !sColdAct.LastSessionStageProfile().WarmHit {
				t.Fatalf("%s: warm follow-up mismatch: unchanged=%v warmHit=%v err=%v",
					label, warmAct.Unchanged, sColdAct.LastSessionStageProfile().WarmHit, warmErr)
			}
		} else {
			for ep, err := range map[string]error{
				"Cold ThreadActivity":   actErr,
				"Cold ThreadStepsPage":  pageErr,
				"Cold ThreadStepDetail": detErr,
				"Cold GetThread":        getErr,
			} {
				if err == nil {
					t.Fatalf("%s: %s FAILED TO FAIL CLOSED!", label, ep)
				}
			}
			if len(act.SmashHits) != 0 || len(page.Steps) != 0 || det.Step.Body != "" || len(arts) != 0 {
				t.Fatalf("%s: withheld cold response leaked payload!", label)
			}
		}
	}

	// 0. Healthy baseline
	assertColdAndWarmParity("0-healthy-baseline", true)

	// 1. Ancestor-only inline source withdrawal & byte drift
	if _, err := extConn.Exec(ctx, `UPDATE pm_sources SET withdrawn = true WHERE scope=$1 AND source_id='src-inline-anc'`, scope); err != nil {
		t.Fatal(err)
	}
	assertColdAndWarmParity("1a-ancestor-only-source-withdrawn", false)
	corruptAnc := append([]byte(nil), inlineAncRaw...)
	corruptAnc[5] ^= 0x01
	if _, err := extConn.Exec(ctx, `UPDATE pm_sources SET withdrawn = false, body = $2 WHERE scope=$1 AND source_id='src-inline-anc'`, scope, corruptAnc); err != nil {
		t.Fatal(err)
	}
	assertColdAndWarmParity("1b-ancestor-only-inline-body-drift", false)
	if _, err := extConn.Exec(ctx, `UPDATE pm_sources SET body = $2 WHERE scope=$1 AND source_id='src-inline-anc'`, scope, inlineAncRaw); err != nil {
		t.Fatal(err)
	}
	assertColdAndWarmParity("1c-ancestor-restored", true)

	// 2. Unhinted mid-session inline source truncation (byte_end > octet_length(body))
	if _, err := extConn.Exec(ctx, `UPDATE pm_sources SET body = $2 WHERE scope=$1 AND source_id='src-inline-mid-1step'`, scope, inlineMidRaw[:10]); err != nil {
		t.Fatal(err)
	}
	assertColdAndWarmParity("2a-unhinted-inline-truncated", false)
	if _, err := extConn.Exec(ctx, `UPDATE pm_sources SET body = $2 WHERE scope=$1 AND source_id='src-inline-mid-1step'`, scope, inlineMidRaw); err != nil {
		t.Fatal(err)
	}
	assertColdAndWarmParity("2b-unhinted-inline-restored", true)

	// 3. Even-multiplicity (4x) shared chunk 0 tamper & chunk_ref contiguity/index corruption
	var chunk0SHA, chunk0Orig []byte
	var chunk0End int
	if err := pool.QueryRow(ctx, `
		SELECT r.chunk_sha256, r.byte_end, c.data
		FROM pm_source_chunk_refs r
		JOIN pm_source_chunks c ON c.scope=r.scope AND c.chunk_sha256=r.chunk_sha256
		WHERE r.scope=$1 AND r.source_id=$2 AND r.chunk_idx=0`,
		scope, chunkSources[0]).Scan(&chunk0SHA, &chunk0End, &chunk0Orig); err != nil {
		t.Fatalf("load chunk 0: %v", err)
	}
	tamperedChunk := append([]byte(nil), chunk0Orig...)
	tamperedChunk[len(tamperedChunk)-3] ^= 0xff
	if _, err := extConn.Exec(ctx, `UPDATE pm_source_chunks SET data = $3 WHERE scope=$1 AND chunk_sha256=$2`,
		scope, chunk0SHA, tamperedChunk); err != nil {
		t.Fatal(err)
	}
	assertColdAndWarmParity("3a-shared-4x-chunk0-data-tamper", false)
	if _, err := extConn.Exec(ctx, `UPDATE pm_source_chunks SET data = $3 WHERE scope=$1 AND chunk_sha256=$2`,
		scope, chunk0SHA, chunk0Orig); err != nil {
		t.Fatal(err)
	}
	assertColdAndWarmParity("3b-shared-4x-chunk0-restored", true)

	// Gap in pm_source_chunk_refs (shift byte_start of chunk_idx=0 on chunkSources[2] from 0 to 16 -> breaks projections starting in [0,16) or cByteLen != byteEnd-byteStart!)
	if _, err := extConn.Exec(ctx, `UPDATE pm_source_chunk_refs SET byte_start = 16 WHERE scope=$1 AND source_id=$2 AND chunk_idx=0`,
		scope, chunkSources[0]); err != nil {
		t.Fatal(err)
	}
	assertColdAndWarmParity("3c-chunk-ref-gap-mismatch", false)
	if _, err := extConn.Exec(ctx, `UPDATE pm_source_chunk_refs SET byte_start = 0 WHERE scope=$1 AND source_id=$2 AND chunk_idx=0`,
		scope, chunkSources[0]); err != nil {
		t.Fatal(err)
	}
	assertColdAndWarmParity("3d-chunk-ref-gap-restored", true)

	// 4. Empty projection_id, dangling missing parent_projection_id, and cyclic parent_projection_id chain -> all fail closed!
	_, _, _ = seedMultiSourceChunkedSession(t, baseStore, "pi:cold-null-pid", "sess-null-pid", "/tmp/ws-null", 1, 10)
	if _, err := extConn.Exec(ctx, `INSERT INTO pm_hg_artifacts (scope, session_id, artifact_id, kind, step_idx, body, projection_id) VALUES ($1, 'sess-null-pid', 'art-empty-pid', 'message', 99, 'bad', NULL)`, scope); err != nil {
		t.Fatal(err)
	}
	if _, err := store.New(pool, scope).ThreadActivity(ctx, "pi:cold-null-pid", "", 10); !errors.Is(err, store.ErrThreadWithheld) {
		t.Fatalf("expected cold ThreadActivity ErrThreadWithheld on NULL projection_id artifact, got %v", err)
	}
	if _, err := store.New(pool, scope).ThreadStepsPage(ctx, "pi:cold-null-pid", store.ThreadStepsPageOptions{Limit: 5}); !errors.Is(err, store.ErrThreadWithheld) {
		t.Fatalf("expected cold ThreadStepsPage ErrThreadWithheld on NULL projection_id artifact, got %v", err)
	}

	// Dangling parent_projection_id (points to non-existent parent)
	_, _, _ = seedMultiSourceChunkedSession(t, baseStore, "pi:cold-dangling-parent", "sess-dangling-parent", "/tmp/ws-dp", 1, 10)
	danglingDig := sha256.Sum256(inlineAncRaw)
	if _, err := extConn.Exec(ctx, `
		INSERT INTO pm_projections (scope, projection_id, source_id, parent_projection_id, byte_start, byte_end, digest, body, is_meta, branch_state)
		VALUES ($1, 'proj-has-missing-parent', 'src-inline-anc', 'proj-nonexistent-parent-999', 0, $2, $3, $4, false, 'active')`,
		scope, len(inlineAncRaw), danglingDig[:], string(inlineAncRaw)); err != nil {
		t.Fatal(err)
	}
	if _, err := extConn.Exec(ctx, `
		INSERT INTO pm_hg_artifacts (scope, session_id, artifact_id, kind, step_idx, body, projection_id)
		VALUES ($1, 'sess-dangling-parent', 'art-dangling-p', 'message', 99, 'dangling parent', 'proj-has-missing-parent')`, scope); err != nil {
		t.Fatal(err)
	}
	if refErr := referenceSessionAdmitted(ctx, t, pool, baseStore, "pi:cold-dangling-parent"); !errors.Is(refErr, store.ErrThreadWithheld) {
		t.Fatalf("expected oracle ErrThreadWithheld on dangling parent, got %v", refErr)
	}
	if _, err := store.New(pool, scope).ThreadActivity(ctx, "pi:cold-dangling-parent", "", 10); !errors.Is(err, store.ErrThreadWithheld) {
		t.Fatalf("expected cold ThreadActivity ErrThreadWithheld on dangling parent, got %v", err)
	}

	// Cyclic parent_projection_id chain (proj-cyc-a <-> proj-cyc-b) must fail closed in O(16) without infinite loop!
	_, _, _ = seedMultiSourceChunkedSession(t, baseStore, "pi:cold-cycle-parent", "sess-cycle-parent", "/tmp/ws-cyc", 1, 10)
	if _, err := extConn.Exec(ctx, `
		INSERT INTO pm_projections (scope, projection_id, source_id, parent_projection_id, byte_start, byte_end, digest, body, is_meta, branch_state)
		VALUES
		  ($1, 'proj-cyc-a', 'src-inline-anc', 'proj-cyc-b', 0, $2, $3, $4, false, 'active'),
		  ($1, 'proj-cyc-b', 'src-inline-anc', 'proj-cyc-a', 0, $2, $3, $4, false, 'active')`,
		scope, len(inlineAncRaw), danglingDig[:], string(inlineAncRaw)); err != nil {
		t.Fatal(err)
	}
	if _, err := extConn.Exec(ctx, `
		INSERT INTO pm_hg_artifacts (scope, session_id, artifact_id, kind, step_idx, body, projection_id)
		VALUES ($1, 'sess-cycle-parent', 'art-cyc', 'message', 99, 'cycle parent', 'proj-cyc-a')`, scope); err != nil {
		t.Fatal(err)
	}
	if refErr := referenceSessionAdmitted(ctx, t, pool, baseStore, "pi:cold-cycle-parent"); !errors.Is(refErr, store.ErrThreadWithheld) {
		t.Fatalf("expected oracle ErrThreadWithheld on cyclic parent chain, got %v", refErr)
	}
	if _, err := store.New(pool, scope).ThreadActivity(ctx, "pi:cold-cycle-parent", "", 10); !errors.Is(err, store.ErrThreadWithheld) {
		t.Fatalf("expected cold ThreadActivity ErrThreadWithheld on cyclic parent chain, got %v", err)
	}

	// Variable-sized (non-64KiB) multi-chunk-spanning projection + non-consecutive chunk_idx + unreferenced tail chunk parity!
	var cPart0 = bytes.Repeat([]byte("A1b2C3d4"), 150)                   // 1200 B
	var cPart1 = bytes.Repeat([]byte("E5f6G7h8"), 300)                   // 2400 B
	var cPart2 = bytes.Repeat([]byte("J9k0L1m2"), 200)                   // 1600 B
	var cPart3 = bytes.Repeat([]byte("TailUnrf"), 125)                   // 1000 B (unreferenced by session projections!)
	varFull := bytes.Join([][]byte{cPart0, cPart1, cPart2, cPart3}, nil) // 6200 B
	varFullSHA := sha256.Sum256(varFull)
	c0SHA, c1SHA, c2SHA, c3SHA := sha256.Sum256(cPart0), sha256.Sum256(cPart1), sha256.Sum256(cPart2), sha256.Sum256(cPart3)
	if _, err := extConn.Exec(ctx, `
		INSERT INTO pm_sources (scope, source_id, body, withdrawn, storage_mode, body_bytes, body_sha256)
		VALUES ($1, 'src-var-chunks', NULL, false, 'chunked', $2, $3)`,
		scope, len(varFull), varFullSHA[:]); err != nil {
		t.Fatal(err)
	}
	for _, cp := range []struct {
		idx int
		st  int
		en  int
		sha [32]byte
		dat []byte
	}{
		{0, 0, 1200, c0SHA, cPart0},
		{1, 1200, 3600, c1SHA, cPart1},
		{2, 3600, 5200, c2SHA, cPart2},
		{3, 5200, 6200, c3SHA, cPart3},
	} {
		var sCopy = append([]byte(nil), cp.sha[:]...)
		if _, err := extConn.Exec(ctx, `
			INSERT INTO pm_source_chunks (scope, chunk_sha256, byte_length, data)
			VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`, scope, sCopy, len(cp.dat), cp.dat); err != nil {
			t.Fatal(err)
		}
		if _, err := extConn.Exec(ctx, `
			INSERT INTO pm_source_chunk_refs (scope, source_id, chunk_idx, chunk_sha256, byte_start, byte_end)
			VALUES ($1, 'src-var-chunks', $2, $3, $4, $5)`, scope, cp.idx, sCopy, cp.st, cp.en); err != nil {
			t.Fatal(err)
		}
	}
	// Projection spanning across chunks 0, 1, and 2 ([400, 4800)) -> exercises non-uniform overlap + multiHasher!
	spanWin := varFull[400:4800]
	spanSHA := sha256.Sum256(spanWin)
	if _, err := extConn.Exec(ctx, `
		INSERT INTO pm_projections (scope, projection_id, source_id, parent_projection_id, byte_start, byte_end, digest, body, is_meta, branch_state)
		VALUES ($1, 'proj-var-3chunk', 'src-var-chunks', NULL, 400, 4800, $2, $3, false, 'active')`,
		scope, spanSHA[:], string(spanWin)); err != nil {
		t.Fatal(err)
	}
	nowVar := time.Now().UTC()
	if err := baseStore.RecordThreadSource(ctx, "pi:cold-var-chunk", "sess-var-chunk", "src-var-chunks", "/tmp/ws-var"); err != nil {
		t.Fatal(err)
	}
	if _, err := extConn.Exec(ctx, `
		INSERT INTO pm_hg_artifacts (scope, session_id, artifact_id, kind, step_idx, body, projection_id)
		VALUES ($1, 'sess-var-chunk', 'art-var-1', 'message', 1, '3-chunk span', 'proj-var-3chunk')`, scope); err != nil {
		t.Fatal(err)
	}
	if err := baseStore.UpsertThread(ctx, store.Thread{
		ThreadID: "pi:cold-var-chunk", SourceKind: "pi", SourceID: "src-var-chunks", SessionID: "sess-var-chunk",
		Title: "Variable multi-chunk session", Workspace: "/tmp/ws-var", TurnCount: 1, ArtifactCount: 1,
		StartedAt: nowVar, UpdatedAt: nowVar,
	}); err != nil {
		t.Fatal(err)
	}
	if err := referenceSessionAdmitted(ctx, t, pool, baseStore, "pi:cold-var-chunk"); err != nil {
		t.Fatalf("expected healthy variable 3-chunk session in oracle, got %v", err)
	}
	if _, err := store.New(pool, scope).ThreadActivity(ctx, "pi:cold-var-chunk", "", 10); err != nil {
		t.Fatalf("expected healthy variable 3-chunk session in cold ThreadActivity, got %v", err)
	}
	// Tampering middle chunk 1 of the 3-chunk span must fail closed!
	badC1 := append([]byte(nil), cPart1...)
	badC1[100] ^= 0xff
	if _, err := extConn.Exec(ctx, `UPDATE pm_source_chunks SET data = $3 WHERE scope=$1 AND chunk_sha256=$2`, scope, c1SHA[:], badC1); err != nil {
		t.Fatal(err)
	}
	if _, err := store.New(pool, scope).ThreadActivity(ctx, "pi:cold-var-chunk", "", 10); !errors.Is(err, store.ErrThreadWithheld) {
		t.Fatalf("expected ErrThreadWithheld when middle chunk of 3-chunk span is tampered, got %v", err)
	}
	if _, err := extConn.Exec(ctx, `UPDATE pm_source_chunks SET data = $3 WHERE scope=$1 AND chunk_sha256=$2`, scope, c1SHA[:], cPart1); err != nil {
		t.Fatal(err)
	}
	// Tampering unreferenced trailing chunk 3 ([5200, 6200)) matches GateEntryAware (still admitted until cited by Layer-D, then withheld!).
	badC3 := append([]byte(nil), cPart3...)
	badC3[10] ^= 0xff
	if _, err := extConn.Exec(ctx, `UPDATE pm_source_chunks SET data = $3 WHERE scope=$1 AND chunk_sha256=$2`, scope, c3SHA[:], badC3); err != nil {
		t.Fatal(err)
	}
	if err := referenceSessionAdmitted(ctx, t, pool, baseStore, "pi:cold-var-chunk"); err != nil {
		t.Fatalf("oracle expected unreferenced chunk 3 not to withhold uncited [400,4800) projection, got %v", err)
	}
	if _, err := store.New(pool, scope).ThreadActivity(ctx, "pi:cold-var-chunk", "", 10); err != nil {
		t.Fatalf("cold ThreadActivity diverged from oracle on unreferenced chunk 3: %v", err)
	}
	// Now cite chunk 3 from an active head Layer-D memory on src-var-chunks -> W^up_T immediately withholds both oracle and cold Store!
	tailWin := varFull[5300:5500]
	tailSHA := sha256.Sum256(tailWin)
	if _, err := extConn.Exec(ctx, `
		INSERT INTO pm_projections (scope, projection_id, source_id, parent_projection_id, byte_start, byte_end, digest, body, is_meta, branch_state)
		VALUES ($1, 'proj-var-tail-cited', 'src-var-chunks', NULL, 5300, 5500, $2, $3, false, 'active')`,
		scope, tailSHA[:], string(tailWin)); err != nil {
		t.Fatal(err)
	}
	if _, err := baseStore.AddMemory(ctx, store.AddMemoryInput{
		Doc: "d-cites-var-tail", Title: "Cites tail chunk 3", Body: "memory citing chunk 3 of src-var-chunks",
		ProjectionID: "proj-var-tail-cited",
	}); err != nil {
		t.Fatal(err)
	}
	if err := referenceSessionAdmitted(ctx, t, pool, baseStore, "pi:cold-var-chunk"); !errors.Is(err, store.ErrThreadWithheld) {
		t.Fatalf("oracle expected ErrThreadWithheld once Layer-D cites tampered chunk 3 on same source, got %v", err)
	}
	if _, err := store.New(pool, scope).ThreadActivity(ctx, "pi:cold-var-chunk", "", 10); !errors.Is(err, store.ErrThreadWithheld) {
		t.Fatalf("cold ThreadActivity expected ErrThreadWithheld once Layer-D cites tampered chunk 3, got %v", err)
	}

	// 5. Layer-D W^up_T citing memory via legacy pm_manifest-only fallback (no pm_entry_manifest row!) + closure Nodes budget overflow!
	depSrcRaw := []byte("legacy manifest citing dependency source\n")
	if err := baseStore.PG().PutSource(ctx, scope, "src-legacy-d", depSrcRaw); err != nil {
		t.Fatal(err)
	}
	if err := baseStore.PG().PutProjection(ctx, scope, pgstore.Projection{
		ID: "proj-legacy-d", Source: "src-legacy-d", Start: 0, End: len(depSrcRaw), Body: string(depSrcRaw),
	}); err != nil {
		t.Fatal(err)
	}
	// Commit doc 'd-legacy-fb' with ONLY pm_manifest (no pm_entry_manifest) citing ancestor 'proj-inline-anc-d00' AND 'proj-legacy-d'.
	if _, err := extConn.Exec(ctx, `
		WITH d AS (INSERT INTO pm_documents (scope, doc_id, head_revision) VALUES ($1, 'd-legacy-fb', 1)),
		     r AS (INSERT INTO pm_revisions (scope, doc_id, revision) VALUES ($1, 'd-legacy-fb', 1)),
		     e AS (INSERT INTO pm_entries (scope, doc_id, revision, eid, body, status) VALUES ($1, 'd-legacy-fb', 1, 'e1', 'fallback manifest citer', 'active'))
		INSERT INTO pm_manifest (scope, doc_id, revision, projection_id)
		VALUES ($1, 'd-legacy-fb', 1, 'proj-inline-anc-d00'), ($1, 'd-legacy-fb', 1, 'proj-legacy-d')`, scope); err != nil {
		t.Fatalf("insert d-legacy-fb: %v", err)
	}
	assertColdAndWarmParity("5a-healthy-legacy-manifest-citer-on-ancestor", true)
	if _, err := extConn.Exec(ctx, `UPDATE pm_sources SET withdrawn = true WHERE scope=$1 AND source_id='src-legacy-d'`, scope); err != nil {
		t.Fatal(err)
	}
	assertColdAndWarmParity("5b-withdrawn-legacy-manifest-citer-dep", false)
	if _, err := extConn.Exec(ctx, `UPDATE pm_sources SET withdrawn = false WHERE scope=$1 AND source_id='src-legacy-d'`, scope); err != nil {
		t.Fatal(err)
	}
	assertColdAndWarmParity("5c-restored-legacy-manifest-citer-dep", true)

	// Closure Nodes budget overflow (> DefaultGateLimits().Closure.Nodes) on citing memory -> fail closed!
	maxNodes := pgstore.DefaultGateLimits().Closure.Nodes
	for ni := 0; ni <= maxNodes; ni++ {
		docID := fmt.Sprintf("d-budget-n%03d", ni)
		var links []pgstore.Link
		if ni > 0 {
			links = []pgstore.Link{{
				Src: "e1", Kind: pgstore.Requires,
				Dst: pgstore.Anchor{Doc: fmt.Sprintf("d-budget-n%03d", ni-1), Revision: 1, EID: "e1"},
			}}
		}
		in := store.AddMemoryInput{
			Doc: docID, Title: docID, Body: fmt.Sprintf("budget chain node %d", ni), Links: links,
		}
		if ni == maxNodes {
			in.ProjectionID = prefixProjID
		}
		if _, err := baseStore.AddMemory(ctx, in); err != nil {
			t.Fatalf("AddMemory %s: %v", docID, err)
		}
	}
	assertColdAndWarmParity("5d-citing-closure-nodes-budget-overflow", false)

	// Withdraw head of d-budget-n{maxNodes} so it is no longer an active head citing prefixProjID -> session recovers!
	topDoc := fmt.Sprintf("d-budget-n%03d", maxNodes)
	if _, err := baseStore.PG().CommitEntries(ctx, scope, topDoc, []pgstore.EntrySpec{{
		EID: "e1", Body: "retired overflow citer", Status: "withdrawn", Manifest: []string{prefixProjID},
	}}, nil); err != nil {
		t.Fatalf("retire overflow citer: %v", err)
	}
	assertColdAndWarmParity("5e-recovered-after-retiring-overflow-citer", true)

	// 6. Depth-16 parent chain overflow -> fail closed!
	if err := baseStore.PG().PutProjection(ctx, scope, pgstore.Projection{
		ID: "proj-xsrc-d16-overflow", Source: "src-inline-anc", Parent: prevPID,
		Start: 0, End: len(inlineAncRaw), Body: string(inlineAncRaw),
	}); err != nil {
		t.Fatal(err)
	}
	if err := baseStore.PG().PutArtifact(ctx, scope, "sess-matrix", pgstore.HGArtifact{
		ID: "art-sess-matrix-xsrc-d16", Kind: pgstore.HGMessage, Step: 902,
		Body: "depth-16 overflow", ProjectionID: "proj-xsrc-d16-overflow",
	}); err != nil {
		t.Fatal(err)
	}
	assertColdAndWarmParity("6-depth-16-parent-chain-overflow", false)
}

// TestColdStoresSingleSnapshotConcurrentSameSourceMutations verifies that concurrent brand-new
// cold Store instances maintain strict single-snapshot Repeatable Read isolation and fail closed
// under overlapping same-source appends, rolled-back transactions, shared-chunk mutations, and withdrawals.
func TestColdStoresSingleSnapshotConcurrentSameSourceMutations(t *testing.T) {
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

	const scope = "cold-conc-snap"
	writerStore := store.New(pool, scope)
	if err := writerStore.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	const tid = "pi:cold-conc"
	sources, tailStep, _ := seedMultiSourceChunkedSession(t, writerStore, tid, "sess-c1", "/tmp/ws-c1", 3, 180)

	extPool, err := pgxpool.NewWithConfig(ctx, pool.Config().Copy())
	if err != nil {
		t.Fatalf("extPool: %v", err)
	}
	t.Cleanup(extPool.Close)

	var chunk0SHA, chunk0Orig []byte
	if err := pool.QueryRow(ctx, `
		SELECT r.chunk_sha256, c.data
		FROM pm_source_chunk_refs r
		JOIN pm_source_chunks c ON c.scope=r.scope AND c.chunk_sha256=r.chunk_sha256
		WHERE r.scope=$1 AND r.source_id=$2 AND r.chunk_idx=0`,
		scope, sources[0]).Scan(&chunk0SHA, &chunk0Orig); err != nil {
		t.Fatalf("load chunk0: %v", err)
	}

	stopCh := make(chan struct{})
	errCh := make(chan error, 32)
	var wg sync.WaitGroup

	// 9 reader goroutines creating a BRAND-NEW Store on every iteration so coldVerifySessionTx runs continuously!
	for g := 0; g < 9; g++ {
		wg.Add(1)
		kind := g % 3
		go func(k int) {
			defer wg.Done()
			for {
				select {
				case <-stopCh:
					return
				default:
				}
				fresh := store.New(pool, scope)
				switch k {
				case 0:
					res, err := fresh.ThreadActivity(ctx, tid, "", 20)
					if err != nil {
						if errors.Is(err, store.ErrThreadWithheld) || errors.Is(err, pgx.ErrNoRows) {
							continue
						}
						errCh <- fmt.Errorf("cold ThreadActivity: %w", err)
						return
					}
					if res.SessionID != "sess-c1" {
						errCh <- fmt.Errorf("unexpected SessionID %q", res.SessionID)
						return
					}
				case 1:
					res, err := fresh.ThreadStepsPage(ctx, tid, store.ThreadStepsPageOptions{
						Offset: 0, Limit: 40, IncludeTools: true, PreviewBytes: 2048, IncludeThread: true,
					})
					if err != nil {
						if errors.Is(err, store.ErrThreadWithheld) || errors.Is(err, pgx.ErrNoRows) {
							continue
						}
						errCh <- fmt.Errorf("cold ThreadStepsPage: %w", err)
						return
					}
					if res.TotalSteps != 540 && res.TotalSteps != 541 {
						errCh <- fmt.Errorf("unexpected snapshot TotalSteps=%d", res.TotalSteps)
						return
					}
					for _, st := range res.Steps {
						if strings.Contains(st.ID, "rolledback") {
							errCh <- fmt.Errorf("leaked rolled-back step %s", st.ID)
							return
						}
					}
				default:
					res, err := fresh.ThreadStepDetail(ctx, tid, tailStep, "sess-c1")
					if err != nil {
						if errors.Is(err, store.ErrThreadWithheld) || errors.Is(err, pgx.ErrNoRows) {
							continue
						}
						errCh <- fmt.Errorf("cold ThreadStepDetail: %w", err)
						return
					}
					if res.Step.ID != tailStep || res.Step.Body == "" {
						errCh <- fmt.Errorf("unexpected empty/mismatched step detail: %+v", res.Step)
						return
					}
				}
			}
		}(kind)
	}

	time.Sleep(15 * time.Millisecond)

	// 1. Rolled-back uncommitted step + rolled-back chunk tamper must never leak or crash readers.
	rbTx, err := extPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rbTx.Rollback(context.Background()) }()
	_, _ = rbTx.Exec(ctx, `UPDATE pm_source_chunks SET data = set_byte(data, 0, (get_byte(data, 0)+1)%256) WHERE scope=$1 AND chunk_sha256=$2`, scope, chunk0SHA)
	time.Sleep(15 * time.Millisecond)
	_ = rbTx.Rollback(ctx)

	// 2. Committed append onto existing source[2] (same-source projection + artifact addition).
	var s2End int
	var pLastStart, pLastEnd int
	var pLastBody string
	if err := pool.QueryRow(ctx, `SELECT byte_start, byte_end, body FROM pm_projections WHERE scope=$1 AND source_id=$2 ORDER BY byte_end DESC LIMIT 1`,
		scope, sources[2]).Scan(&pLastStart, &pLastEnd, &pLastBody); err != nil {
		t.Fatal(err)
	}
	_ = s2End
	if err := writerStore.PG().PutProjection(ctx, scope, pgstore.Projection{
		ID: "proj-sess-c1-00541", Source: sources[2], Start: pLastStart, End: pLastEnd, Body: pLastBody,
	}); err != nil {
		t.Fatal(err)
	}
	if err := writerStore.PG().PutArtifact(ctx, scope, "sess-c1", pgstore.HGArtifact{
		ID: "art-sess-c1-00541", Kind: pgstore.HGMessage, Step: 541, Body: "same-source appended step", ProjectionID: "proj-sess-c1-00541",
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)

	// 3. Transient chunk tamper -> restore -> final source withdrawal across extPool.
	corrupt0 := append([]byte(nil), chunk0Orig...)
	corrupt0[2] ^= 0xff
	if _, err := extPool.Exec(ctx, `UPDATE pm_source_chunks SET data = $3 WHERE scope=$1 AND chunk_sha256=$2`, scope, chunk0SHA, corrupt0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	if _, err := extPool.Exec(ctx, `UPDATE pm_source_chunks SET data = $3 WHERE scope=$1 AND chunk_sha256=$2`, scope, chunk0SHA, chunk0Orig); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	if _, err := extPool.Exec(ctx, `UPDATE pm_sources SET withdrawn = true WHERE scope=$1 AND source_id=$2`, scope, sources[0]); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)

	close(stopCh)
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("concurrent cold snapshot violation: %v", e)
	}

	// Final brand-new cold Store must fail closed after withdrawal.
	finalCold := store.New(pool, scope)
	if _, err := finalCold.ThreadActivity(ctx, tid, "", 10); !errors.Is(err, store.ErrThreadWithheld) {
		t.Fatalf("expected final cold ThreadActivity ErrThreadWithheld, got %v", err)
	}
	if _, err := finalCold.ThreadStepsPage(ctx, tid, store.ThreadStepsPageOptions{Limit: 10}); !errors.Is(err, store.ErrThreadWithheld) {
		t.Fatalf("expected final cold ThreadStepsPage ErrThreadWithheld, got %v", err)
	}
}

// TestColdSessionEmptyStringVsNullParentProjectionParity verifies exact parity with PostgreSQL's
// pm_projection_reason and Gate(GateEntryAware) when pm_projections.parent_projection_id is a
// non-NULL empty string (”) versus SQL NULL across:
//  1. Small-session PK path (<= 64 steps) and large-session hinted bulk-scan path (> 64 steps) when ” is missing.
//  2. Valid existing projection_id = ” (including on an unhinted ancestor source), ancestor drift/withdrawal,
//     Layer-D W^up_T citation onto ”, and consecutive cold -> warm -> invalidated -> recovered reads.
//  3. Self-cycle (” -> ”) and depth-15 (admitted) vs depth-16 (withheld) chains terminating at ”.
func TestColdSessionEmptyStringVsNullParentProjectionParity(t *testing.T) {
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

	assertAllSessionReads := func(t *testing.T, s *store.Store, tid, stepID, sinceTok string, wantAdmitted bool) string {
		t.Helper()
		refErr := referenceSessionAdmitted(ctx, t, pool, s, tid)
		if wantAdmitted && refErr != nil {
			t.Fatalf("oracle Gate(GateEntryAware) expected admitted on %s, got %v", tid, refErr)
		}
		if !wantAdmitted && !errors.Is(refErr, store.ErrThreadWithheld) {
			t.Fatalf("oracle Gate(GateEntryAware) expected ErrThreadWithheld on %s, got %v", tid, refErr)
		}

		act, actErr := s.ThreadActivity(ctx, tid, sinceTok, 20)
		page, pageErr := s.ThreadStepsPage(ctx, tid, store.ThreadStepsPageOptions{
			Offset: 0, Limit: 10, IncludeTools: true, PreviewBytes: 1024, IncludeThread: true,
		})
		det, detErr := s.ThreadStepDetail(ctx, tid, stepID, "")
		_, arts, getErr := s.GetThread(ctx, tid)

		if wantAdmitted {
			if actErr != nil || pageErr != nil || detErr != nil || getErr != nil {
				t.Fatalf("expected %s admitted, got act=%v page=%v det=%v get=%v", tid, actErr, pageErr, detErr, getErr)
			}
			if len(page.Steps) == 0 || det.Step.ID != stepID || len(arts) == 0 {
				t.Fatalf("expected non-empty payloads on admitted %s", tid)
			}
			return act.RevisionToken
		}
		for name, gotErr := range map[string]error{
			"ThreadActivity":   actErr,
			"ThreadStepsPage":  pageErr,
			"ThreadStepDetail": detErr,
			"GetThread":        getErr,
		} {
			if !errors.Is(gotErr, store.ErrThreadWithheld) {
				t.Fatalf("%s on %s: expected ErrThreadWithheld, got %v", name, tid, gotErr)
			}
		}
		if len(act.SmashHits) != 0 || len(page.Steps) != 0 || det.Step.Body != "" || len(arts) != 0 {
			t.Fatalf("withheld %s leaked payload!", tid)
		}
		return ""
	}

	t.Run("small_and_large_hinted_missing_empty_string_parent_fail_closed", func(t *testing.T) {
		const sc = "cold-ep-missing"
		seed := store.New(pool, sc)
		if err := seed.Migrate(ctx); err != nil {
			t.Fatalf("Migrate: %v", err)
		}

		// 1. Small path (1 step <= 64): parent_projection_id = '' with no projection_id = '' row.
		body := "valid m0 payload with non-null empty parent_projection_id"
		if err := seed.PG().PutSource(ctx, sc, "src-ep-small", []byte(body)); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(body))
		if _, err := pool.Exec(ctx, `
			INSERT INTO pm_projections (scope, projection_id, source_id, parent_projection_id, byte_start, byte_end, digest, body, is_meta, branch_state)
			VALUES ($1, 'p-ep-small', 'src-ep-small', '', 0, $2, $3, $4, false, 'active')`,
			sc, len(body), sum[:], body); err != nil {
			t.Fatal(err)
		}
		var sqlReason string
		if err := pool.QueryRow(ctx, `SELECT COALESCE(pm_projection_reason($1, 'p-ep-small'), '')`, sc).Scan(&sqlReason); err != nil {
			t.Fatal(err)
		}
		if sqlReason != "missing" {
			t.Fatalf("expected SQL pm_projection_reason='missing', got %q", sqlReason)
		}
		now := time.Now().UTC()
		if err := seed.RecordThreadSource(ctx, "pi:ep-small", "sess-ep-small", "src-ep-small", "/tmp/ws-ep"); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO pm_hg_artifacts (scope, session_id, artifact_id, kind, step_idx, body, projection_id)
			VALUES ($1, 'sess-ep-small', 'a-ep-small-1', 'message', 1, 'EMPTY_PARENT_SMALL', 'p-ep-small')`, sc); err != nil {
			t.Fatal(err)
		}
		if err := seed.UpsertThread(ctx, store.Thread{
			ThreadID: "pi:ep-small", SourceKind: "pi", SourceID: "src-ep-small", SessionID: "sess-ep-small",
			Title: "Small empty parent", Workspace: "/tmp/ws-ep", TurnCount: 1, ArtifactCount: 1, StartedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}

		sSmall := store.New(pool, sc)
		assertAllSessionReads(t, sSmall, "pi:ep-small", "a-ep-small-1", "", false)
		// Consecutive repeat call on same Store must also fail closed.
		assertAllSessionReads(t, sSmall, "pi:ep-small", "a-ep-small-1", "", false)

		// 2. Large hinted path (90 steps > 64 across chunked sources): step 90 has parent_projection_id = ''.
		largeSrcs, firstStepLarge, _ := seedMultiSourceChunkedSession(t, seed, "pi:ep-large", "sess-ep-large", "/tmp/ws-ep", 2, 45)
		_ = firstStepLarge
		var p0Start, p0End int
		var p0Digest []byte
		var p0Body string
		if err := pool.QueryRow(ctx, `
			SELECT byte_start, byte_end, digest, body
			FROM pm_projections WHERE scope=$1 AND source_id=$2 ORDER BY projection_id ASC LIMIT 1`,
			sc, largeSrcs[0]).Scan(&p0Start, &p0End, &p0Digest, &p0Body); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO pm_projections (scope, projection_id, source_id, parent_projection_id, byte_start, byte_end, digest, body, is_meta, branch_state)
			VALUES ($1, 'p-ep-large-bad', $2, '', $3, $4, $5, $6, false, 'active')`,
			sc, largeSrcs[0], p0Start, p0End, p0Digest, p0Body); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO pm_hg_artifacts (scope, session_id, artifact_id, kind, step_idx, body, projection_id)
			VALUES ($1, 'sess-ep-large', 'art-sess-ep-large-00091', 'message', 91, 'tail bad empty parent', 'p-ep-large-bad')`, sc); err != nil {
			t.Fatal(err)
		}
		sLarge := store.New(pool, sc)
		assertAllSessionReads(t, sLarge, "pi:ep-large", "art-sess-ep-large-00001", "", false)
		assertAllSessionReads(t, sLarge, "pi:ep-large", "art-sess-ep-large-00001", "", false)
	})

	t.Run("existing_empty_string_parent_resolves_and_preserves_cold_warm_invariants", func(t *testing.T) {
		const sc = "cold-ep-existing"
		seed := store.New(pool, sc)
		if err := seed.Migrate(ctx); err != nil {
			t.Fatalf("Migrate: %v", err)
		}

		// Large session (>64 steps) on hinted chunked sources, with middle step #45 pointing to p-child-ep
		// whose parent_projection_id = '' will live on a SEPARATE unhinted inline source 'src-anc-empty-id'!
		largeSrcs, tailStepID, _ := seedMultiSourceChunkedSession(t, seed, "pi:ep-resolve-large", "sess-ep-res-large", "/tmp/ws-epr", 2, 45)
		var p0Start, p0End int
		var p0Digest []byte
		var p0Body string
		if err := pool.QueryRow(ctx, `
			SELECT byte_start, byte_end, digest, body
			FROM pm_projections WHERE scope=$1 AND source_id=$2 ORDER BY projection_id ASC LIMIT 1`,
			sc, largeSrcs[0]).Scan(&p0Start, &p0End, &p0Digest, &p0Body); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO pm_projections (scope, projection_id, source_id, parent_projection_id, byte_start, byte_end, digest, body, is_meta, branch_state)
			VALUES ($1, 'p-child-ep-large', $2, '', $3, $4, $5, $6, false, 'active')`,
			sc, largeSrcs[0], p0Start, p0End, p0Digest, p0Body); err != nil {
			t.Fatal(err)
		}
		// Place artifact at step 45 (middle, between sample steps so src-anc-empty-id is strictly unhinted!).
		if _, err := pool.Exec(ctx, `
			INSERT INTO pm_hg_artifacts (scope, session_id, artifact_id, kind, step_idx, body, projection_id)
			VALUES ($1, 'sess-ep-res-large', 'art-sess-ep-res-large-mid', 'message', 45, 'child of empty-id projection', 'p-child-ep-large')`, sc); err != nil {
			t.Fatal(err)
		}

		// Also create a small session (<=64 steps) referencing p-child-ep-large.
		now := time.Now().UTC()
		if err := seed.RecordThreadSource(ctx, "pi:ep-resolve-small", "sess-ep-res-small", largeSrcs[0], "/tmp/ws-epr"); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO pm_hg_artifacts (scope, session_id, artifact_id, kind, step_idx, body, projection_id)
			VALUES ($1, 'sess-ep-res-small', 'art-ep-small-only', 'message', 1, 'small child of empty-id', 'p-child-ep-large')`, sc); err != nil {
			t.Fatal(err)
		}
		if err := seed.UpsertThread(ctx, store.Thread{
			ThreadID: "pi:ep-resolve-small", SourceKind: "pi", SourceID: largeSrcs[0], SessionID: "sess-ep-res-small",
			Title: "Small empty-id resolve", Workspace: "/tmp/ws-epr", TurnCount: 1, ArtifactCount: 1, StartedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}

		// Phase A: Before projection_id = '' is inserted, persistent & fresh Stores fail closed.
		sPersistLarge := store.New(pool, sc)
		sPersistSmall := store.New(pool, sc)
		assertAllSessionReads(t, sPersistLarge, "pi:ep-resolve-large", tailStepID, "", false)
		assertAllSessionReads(t, sPersistSmall, "pi:ep-resolve-small", "art-ep-small-only", "", false)

		// Phase B: Insert valid root projection with projection_id = '' (parent_projection_id IS NULL) on unhinted 'src-anc-empty-id'.
		ancRaw := []byte("[root empty-id projection] valid M0 ancestor bytes\n")
		if err := seed.PG().PutSource(ctx, sc, "src-anc-empty-id", ancRaw); err != nil {
			t.Fatal(err)
		}
		ancSum := sha256.Sum256(ancRaw)
		if _, err := pool.Exec(ctx, `
			INSERT INTO pm_projections (scope, projection_id, source_id, parent_projection_id, byte_start, byte_end, digest, body, is_meta, branch_state)
			VALUES ($1, '', 'src-anc-empty-id', NULL, 0, $2, $3, $4, false, 'active')`,
			sc, len(ancRaw), ancSum[:], string(ancRaw)); err != nil {
			t.Fatal(err)
		}

		var sqlReason *string
		if err := pool.QueryRow(ctx, `SELECT pm_projection_reason($1, 'p-child-ep-large')`, sc).Scan(&sqlReason); err != nil {
			t.Fatal(err)
		}
		if sqlReason != nil {
			t.Fatalf("expected SQL pm_projection_reason=NULL once projection_id='' exists, got %q", *sqlReason)
		}

		// Both previously-withheld persistent Stores AND brand-new cold Stores must now ADMIT, then transition cleanly to warm!
		tokLarge := assertAllSessionReads(t, sPersistLarge, "pi:ep-resolve-large", tailStepID, "", true)
		tokSmall := assertAllSessionReads(t, sPersistSmall, "pi:ep-resolve-small", "art-ep-small-only", "", true)

		// Verify explicit warm hit on next ThreadActivity call!
		if actW, err := sPersistLarge.ThreadActivity(ctx, "pi:ep-resolve-large", tokLarge, 20); err != nil || !actW.Unchanged || !sPersistLarge.LastSessionStageProfile().WarmHit {
			t.Fatalf("expected warm hit on large Store after empty-id ancestor resolution: unchanged=%v warm=%v err=%v",
				actW.Unchanged, sPersistLarge.LastSessionStageProfile().WarmHit, err)
		}
		if actW, err := sPersistSmall.ThreadActivity(ctx, "pi:ep-resolve-small", tokSmall, 20); err != nil || !actW.Unchanged || !sPersistSmall.LastSessionStageProfile().WarmHit {
			t.Fatalf("expected warm hit on small Store after empty-id ancestor resolution: unchanged=%v warm=%v err=%v",
				actW.Unchanged, sPersistSmall.LastSessionStageProfile().WarmHit, err)
		}

		// Phase C: Byte drift on 'src-anc-empty-id' (backing projection_id='') must fail closed on BOTH cold and warm Stores!
		tamperedAnc := append([]byte(nil), ancRaw...)
		tamperedAnc[0] ^= 0xff
		if _, err := pool.Exec(ctx, `UPDATE pm_sources SET body = $2 WHERE scope=$1 AND source_id='src-anc-empty-id'`, sc, tamperedAnc); err != nil {
			t.Fatal(err)
		}
		assertAllSessionReads(t, store.New(pool, sc), "pi:ep-resolve-large", tailStepID, tokLarge, false)
		assertAllSessionReads(t, sPersistLarge, "pi:ep-resolve-large", tailStepID, tokLarge, false)
		assertAllSessionReads(t, store.New(pool, sc), "pi:ep-resolve-small", "art-ep-small-only", tokSmall, false)
		assertAllSessionReads(t, sPersistSmall, "pi:ep-resolve-small", "art-ep-small-only", tokSmall, false)

		// Restore 'src-anc-empty-id' -> recovers!
		if _, err := pool.Exec(ctx, `UPDATE pm_sources SET body = $2 WHERE scope=$1 AND source_id='src-anc-empty-id'`, sc, ancRaw); err != nil {
			t.Fatal(err)
		}
		assertAllSessionReads(t, sPersistLarge, "pi:ep-resolve-large", tailStepID, tokLarge, true)
		assertAllSessionReads(t, sPersistSmall, "pi:ep-resolve-small", "art-ep-small-only", tokSmall, true)

		// Phase D: Layer-D W^up_T memory citing projection_id='' whose dependency source is withdrawn -> must withhold!
		depMem, err := seed.AddMemory(ctx, store.AddMemoryInput{
			Doc: "d-ep-prereq", Title: "EP Prereq", Body: "prereq for empty-id citer",
		})
		if err != nil {
			t.Fatal(err)
		}
		var depSrc string
		for _, sid := range depMem.ProjectionSources {
			depSrc = sid
		}
		if _, err := pool.Exec(ctx, `
			WITH d AS (INSERT INTO pm_documents (scope, doc_id, head_revision) VALUES ($1, 'd-cites-empty-pid', 1)),
			     r AS (INSERT INTO pm_revisions (scope, doc_id, revision) VALUES ($1, 'd-cites-empty-pid', 1)),
			     e AS (INSERT INTO pm_entries (scope, doc_id, revision, eid, body, status) VALUES ($1, 'd-cites-empty-pid', 1, 'e1', 'cites projection_id empty string', 'active')),
			     m AS (INSERT INTO pm_manifest (scope, doc_id, revision, projection_id) VALUES ($1, 'd-cites-empty-pid', 1, '')),
			     em AS (INSERT INTO pm_entry_manifest (scope, doc_id, revision, eid, projection_id) VALUES ($1, 'd-cites-empty-pid', 1, 'e1', ''))
			INSERT INTO pm_links (scope, doc_id, revision, src_eid, kind, dst_doc, dst_revision, dst_eid)
			VALUES ($1, 'd-cites-empty-pid', 1, 'e1', 'requires', 'd-ep-prereq', 1, 'e1')`, sc); err != nil {
			t.Fatal(err)
		}
		assertAllSessionReads(t, store.New(pool, sc), "pi:ep-resolve-large", tailStepID, tokLarge, true)
		if err := seed.PG().WithdrawSource(ctx, sc, depSrc); err != nil {
			t.Fatal(err)
		}
		assertAllSessionReads(t, store.New(pool, sc), "pi:ep-resolve-large", tailStepID, tokLarge, false)
		assertAllSessionReads(t, sPersistLarge, "pi:ep-resolve-large", tailStepID, tokLarge, false)
		if _, err := pool.Exec(ctx, `UPDATE pm_sources SET withdrawn = false WHERE scope=$1 AND source_id=$2`, sc, depSrc); err != nil {
			t.Fatal(err)
		}
		assertAllSessionReads(t, store.New(pool, sc), "pi:ep-resolve-large", tailStepID, tokLarge, true)

		// Withdraw 'src-anc-empty-id' itself -> both cold and warm fail closed!
		if err := seed.PG().WithdrawSource(ctx, sc, "src-anc-empty-id"); err != nil {
			t.Fatal(err)
		}
		assertAllSessionReads(t, store.New(pool, sc), "pi:ep-resolve-large", tailStepID, tokLarge, false)
		assertAllSessionReads(t, sPersistLarge, "pi:ep-resolve-large", tailStepID, tokLarge, false)
	})

	t.Run("empty_string_parent_self_cycle_and_depth_15_vs_16_limits", func(t *testing.T) {
		// 1. Self-cycle: projection_id = '' has parent_projection_id = '' (non-NULL self-loop).
		const scCyc = "cold-ep-selfcycle"
		sCyc := store.New(pool, scCyc)
		if err := sCyc.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		raw := []byte("self cycle on empty projection id\n")
		if err := sCyc.PG().PutSource(ctx, scCyc, "src-cyc", raw); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(raw)
		if _, err := pool.Exec(ctx, `
			INSERT INTO pm_projections (scope, projection_id, source_id, parent_projection_id, byte_start, byte_end, digest, body, is_meta, branch_state)
			VALUES
			  ($1, '', 'src-cyc', '', 0, $2, $3, $4, false, 'active'),
			  ($1, 'p-into-empty-selfcycle', 'src-cyc', '', 0, $2, $3, $4, false, 'active')`,
			scCyc, len(raw), sum[:], string(raw)); err != nil {
			t.Fatal(err)
		}
		var cycReason string
		if err := pool.QueryRow(ctx, `SELECT COALESCE(pm_projection_reason($1, 'p-into-empty-selfcycle'), '')`, scCyc).Scan(&cycReason); err != nil {
			t.Fatal(err)
		}
		if cycReason != "depth" {
			t.Fatalf("expected SQL pm_projection_reason='depth' on ''->'' self-cycle, got %q", cycReason)
		}
		now := time.Now().UTC()
		if err := sCyc.RecordThreadSource(ctx, "pi:ep-selfcyc", "sess-ep-selfcyc", "src-cyc", "/tmp/ws-cyc"); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO pm_hg_artifacts (scope, session_id, artifact_id, kind, step_idx, body, projection_id)
			VALUES ($1, 'sess-ep-selfcyc', 'a-cyc-1', 'message', 1, 'self cycle', 'p-into-empty-selfcycle')`, scCyc); err != nil {
			t.Fatal(err)
		}
		if err := sCyc.UpsertThread(ctx, store.Thread{
			ThreadID: "pi:ep-selfcyc", SourceKind: "pi", SourceID: "src-cyc", SessionID: "sess-ep-selfcyc",
			Title: "Empty self cycle", Workspace: "/tmp/ws-cyc", TurnCount: 1, ArtifactCount: 1, StartedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		assertAllSessionReads(t, store.New(pool, scCyc), "pi:ep-selfcyc", "a-cyc-1", "", false)

		// 2. Depth-15 chain ending at root projection_id = '' (NULL parent) -> ADMITTED; adding depth-16 hop -> WITHHELD!
		const scDepth = "cold-ep-depth"
		sDepth := store.New(pool, scDepth)
		if err := sDepth.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		if err := sDepth.PG().PutSource(ctx, scDepth, "src-d", raw); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO pm_projections (scope, projection_id, source_id, parent_projection_id, byte_start, byte_end, digest, body, is_meta, branch_state)
			VALUES ($1, '', 'src-d', NULL, 0, $2, $3, $4, false, 'active')`,
			scDepth, len(raw), sum[:], string(raw)); err != nil {
			t.Fatal(err)
		}
		prev := ""
		for d := 1; d <= 16; d++ {
			cur := fmt.Sprintf("p-ep-d%02d", d)
			if _, err := pool.Exec(ctx, `
				INSERT INTO pm_projections (scope, projection_id, source_id, parent_projection_id, byte_start, byte_end, digest, body, is_meta, branch_state)
				VALUES ($1, $2, 'src-d', $3, 0, $4, $5, $6, false, 'active')`,
				scDepth, cur, prev, len(raw), sum[:], string(raw)); err != nil {
				t.Fatal(err)
			}
			prev = cur
		}
		var r15 *string
		var r16 string
		if err := pool.QueryRow(ctx, `SELECT pm_projection_reason($1, 'p-ep-d15'), COALESCE(pm_projection_reason($1, 'p-ep-d16'), '')`, scDepth).Scan(&r15, &r16); err != nil {
			t.Fatal(err)
		}
		if r15 != nil || r16 != "depth" {
			t.Fatalf("expected SQL d15=NULL and d16='depth', got d15=%v d16=%q", r15, r16)
		}

		if err := sDepth.RecordThreadSource(ctx, "pi:ep-d15", "sess-ep-d15", "src-d", "/tmp/ws-d"); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO pm_hg_artifacts (scope, session_id, artifact_id, kind, step_idx, body, projection_id)
			VALUES ($1, 'sess-ep-d15', 'a-d15-1', 'message', 1, 'depth 15 via empty root', 'p-ep-d15')`, scDepth); err != nil {
			t.Fatal(err)
		}
		if err := sDepth.UpsertThread(ctx, store.Thread{
			ThreadID: "pi:ep-d15", SourceKind: "pi", SourceID: "src-d", SessionID: "sess-ep-d15",
			Title: "Depth 15 empty root", Workspace: "/tmp/ws-d", TurnCount: 1, ArtifactCount: 1, StartedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		sD15 := store.New(pool, scDepth)
		tok15 := assertAllSessionReads(t, sD15, "pi:ep-d15", "a-d15-1", "", true)
		assertAllSessionReads(t, sD15, "pi:ep-d15", "a-d15-1", tok15, true)

		// Now append depth-16 artifact onto sess-ep-d15 -> both cold and previously-warm sD15 must fail closed!
		if _, err := pool.Exec(ctx, `
			INSERT INTO pm_hg_artifacts (scope, session_id, artifact_id, kind, step_idx, body, projection_id)
			VALUES ($1, 'sess-ep-d15', 'a-d16-overflow', 'message', 2, 'depth 16 overflow', 'p-ep-d16')`, scDepth); err != nil {
			t.Fatal(err)
		}
		assertAllSessionReads(t, store.New(pool, scDepth), "pi:ep-d15", "a-d15-1", tok15, false)
		assertAllSessionReads(t, sD15, "pi:ep-d15", "a-d15-1", tok15, false)
	})
}
