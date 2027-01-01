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

	"github.com/buildsense-ai/pledge-mem/core/guard"
	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pi-dal/smashmem/internal/store"
)

// referenceSessionAdmitted evaluates thread admission directly against the SMASH kernel's
// s.PG().Gate(..., pgstore.GateEntryAware, ...) in <=200-candidate batches inside the test DB,
// serving as the ground-truth oracle for verifyThreadSessionAdmitted.
func referenceSessionAdmitted(ctx context.Context, t *testing.T, pool *pgxpool.Pool, s *store.Store, threadID string) error {
	t.Helper()
	var sessID string
	var prefixBad bool
	err := pool.QueryRow(ctx, `
		SELECT t.session_id,
		       EXISTS (
		           SELECT 1 FROM sm_thread_sources ts
		           LEFT JOIN pm_sources ws ON ws.scope = ts.scope AND ws.source_id = ts.source_id
		           WHERE ts.scope = t.scope AND ts.thread_id = t.thread_id AND ts.session_id = t.session_id
		             AND (ws.source_id IS NULL OR ws.withdrawn)
		       )
		FROM sm_threads t
		WHERE t.scope = $1 AND t.thread_id = $2
		  AND EXISTS (
		      SELECT 1 FROM pm_sources src
		      WHERE src.scope = t.scope AND src.source_id = t.source_id AND NOT src.withdrawn
		  )`, s.Scope(), threadID).Scan(&sessID, &prefixBad)
	if err != nil {
		return err
	}
	if prefixBad {
		return store.ErrThreadWithheld
	}

	rows, err := pool.Query(ctx, `
		SELECT DISTINCT COALESCE(projection_id, '')
		FROM pm_hg_artifacts
		WHERE scope = $1 AND session_id = $2`, s.Scope(), sessID)
	if err != nil {
		return err
	}
	var pids []string
	for rows.Next() {
		var pid string
		if err := rows.Scan(&pid); err != nil {
			rows.Close()
			return err
		}
		if pid == "" {
			rows.Close()
			return store.ErrThreadWithheld
		}
		pids = append(pids, pid)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	lim := pgstore.DefaultGateLimits()
	const batchSize = 200
	for i := 0; i < len(pids); i += batchSize {
		end := min(i+batchSize, len(pids))
		cands := make([]pgstore.Candidate, end-i)
		for j := range cands {
			cands[j] = pgstore.Candidate{Projection: pids[i+j]}
		}
		dec, err := s.PG().Gate(ctx, s.Scope(), cands, pgstore.GateEntryAware, lim)
		if err != nil {
			return store.ErrThreadWithheld
		}
		for _, ok := range dec {
			if !ok {
				return store.ErrThreadWithheld
			}
		}
	}
	return nil
}

func seedMultiSourceChunkedSession(
	t *testing.T,
	s *store.Store,
	threadID, sessionID, workspace string,
	numSources, stepsPerSource int,
) (sources []string, tailStepID string, prefixProjID string) {
	t.Helper()
	ctx := context.Background()
	pool := s.DB()
	scope := s.Scope()

	var raw bytes.Buffer
	sources = make([]string, numSources)
	endOffsets := make([]int, numSources)
	for k := 0; k < numSources; k++ {
		sources[k] = fmt.Sprintf("src-%s-inc-%02d", sessionID, k)
	}

	type span struct {
		artID, projID, srcID, kind, body, line string
		step, start, end                       int
	}
	total := numSources * stepsPerSource
	spans := make([]span, 0, total)
	filler := strings.Repeat("chunked-multi-source-payload-0123456789abcdef ", 8) // ~368B/step -> >64KiB per 200+ steps

	for i := 1; i <= total; i++ {
		k := (i - 1) / stepsPerSource
		srcID := sources[k]
		kind := string(pgstore.HGMessage)
		role := "user"
		switch i % 4 {
		case 2:
			kind = string(pgstore.HGToolCall)
			role = "tool_call"
		case 3:
			kind = string(pgstore.HGToolReturn)
			role = "tool_return"
		case 0:
			role = "assistant"
		}
		body := fmt.Sprintf("session=%s step=%05d %s", sessionID, i, filler)
		if i == 2 {
			body = `smash_recall {"query":"multi-source session"}`
		}
		line := fmt.Sprintf("[%s step=%d] %s\n", role, i, body)
		s0 := raw.Len()
		raw.WriteString(line)
		e0 := raw.Len()
		if i%stepsPerSource == 0 {
			endOffsets[k] = e0
		}
		aid := fmt.Sprintf("art-%s-%05d", sessionID, i)
		pid := fmt.Sprintf("proj-%s-%05d", sessionID, i)
		if i == 1 {
			prefixProjID = pid
		}
		tailStepID = aid
		spans = append(spans, span{
			artID: aid, projID: pid, srcID: srcID, kind: kind,
			body: body, line: line, step: i, start: s0, end: e0,
		})
	}

	rawBytes := raw.Bytes()
	for k := 0; k < numSources; k++ {
		if err := s.PG().PutSource(ctx, scope, sources[k], rawBytes[:endOffsets[k]]); err != nil {
			t.Fatalf("PutSource %s: %v", sources[k], err)
		}
		if err := s.RecordThreadSource(ctx, threadID, sessionID, sources[k], workspace); err != nil {
			t.Fatalf("RecordThreadSource %s: %v", sources[k], err)
		}
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	projRows := make([][]any, 0, len(spans))
	artRows := make([][]any, 0, len(spans))
	for _, sp := range spans {
		sum := sha256.Sum256(rawBytes[sp.start:sp.end])
		projRows = append(projRows, []any{scope, sp.projID, sp.srcID, nil, sp.start, sp.end, sum[:], sp.line, nil, false, "active"})
		artRows = append(artRows, []any{scope, sessionID, sp.artID, sp.kind, sp.step, sp.body, nil, []string{}, sp.projID})
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"pm_projections"},
		[]string{"scope", "projection_id", "source_id", "parent_projection_id", "byte_start", "byte_end", "digest", "body", "body_sha256", "is_meta", "branch_state"},
		pgx.CopyFromRows(projRows)); err != nil {
		t.Fatalf("CopyFrom pm_projections: %v", err)
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"pm_hg_artifacts"},
		[]string{"scope", "session_id", "artifact_id", "kind", "step_idx", "body", "body_sha256", "entities", "projection_id"},
		pgx.CopyFromRows(artRows)); err != nil {
		t.Fatalf("CopyFrom pm_hg_artifacts: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	now := time.Now().UTC()
	if err := s.UpsertThread(ctx, store.Thread{
		ThreadID:      threadID,
		SourceKind:    "pi",
		SourceID:      sources[len(sources)-1],
		SessionID:     sessionID,
		Title:         "Multi-source chunked admission test",
		Workspace:     workspace,
		TurnCount:     total / 2,
		ArtifactCount: total,
		StartedAt:     now.Add(-20 * time.Minute),
		UpdatedAt:     now,
	}); err != nil {
		t.Fatalf("UpsertThread: %v", err)
	}
	return sources, tailStepID, prefixProjID
}

func TestSessionAdmissionParityAndAdversarialFailClosed(t *testing.T) {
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

	sA := store.New(pool, "sess-adm-a")
	sB := store.New(pool, "sess-adm-b")
	if err := sA.Migrate(ctx); err != nil {
		t.Fatalf("Migrate sA: %v", err)
	}
	if err := sB.Migrate(ctx); err != nil {
		t.Fatalf("Migrate sB: %v", err)
	}

	const tid = "pi:adm-multi"
	sourcesA, tailStepA, prefixProjA := seedMultiSourceChunkedSession(t, sA, tid, "sess-adm-v1", "/tmp/ws-adm", 3, 220)
	sourcesB, _, _ := seedMultiSourceChunkedSession(t, sB, tid, "sess-adm-v1", "/tmp/ws-adm", 3, 220)

	// Add a valid depth-15 projection chain to sess-adm-v1 in scope A (boundary < 16 must pass!).
	var baseStart, baseEnd int
	var baseDigest []byte
	var baseBody string
	if err := pool.QueryRow(ctx, `SELECT byte_start, byte_end, digest, body FROM pm_projections WHERE scope=$1 AND projection_id=$2`,
		sA.Scope(), prefixProjA).Scan(&baseStart, &baseEnd, &baseDigest, &baseBody); err != nil {
		t.Fatalf("read prefixProjA: %v", err)
	}
	prevPID := prefixProjA
	for d := 1; d <= 15; d++ {
		curPID := fmt.Sprintf("proj-chain-d%02d", d)
		if err := sA.PG().PutProjection(ctx, sA.Scope(), pgstore.Projection{
			ID: curPID, Source: sourcesA[0], Parent: prevPID,
			Start: baseStart, End: baseEnd, Body: baseBody,
		}); err != nil {
			t.Fatalf("PutProjection depth %d: %v", d, err)
		}
		prevPID = curPID
	}
	if err := sA.PG().PutArtifact(ctx, sA.Scope(), "sess-adm-v1", pgstore.HGArtifact{
		ID: "art-chain-d15", Kind: pgstore.HGMessage, Step: 999, Body: "depth-15 valid step", ProjectionID: prevPID,
	}); err != nil {
		t.Fatalf("PutArtifact depth 15: %v", err)
	}

	var savedToken string
	assertAllEndpoints := func(label string, target *store.Store, wantAdmitted bool) {
		t.Helper()
		refErr := referenceSessionAdmitted(ctx, t, pool, target, tid)
		if wantAdmitted && refErr != nil {
			t.Fatalf("%s: reference expected admitted, got %v", label, refErr)
		}
		if !wantAdmitted && refErr == nil {
			t.Fatalf("%s: reference expected withheld, got nil", label)
		}

		// 1. ThreadActivity (BOTH empty token AND matching sinceToken — must NEVER skip verification on matching token!)
		act, actErr := target.ThreadActivity(ctx, tid, savedToken, 20)
		// 2. ThreadStepsPage on TAIL page (offset=640, far away from prefix step #1!)
		page, pageErr := target.ThreadStepsPage(ctx, tid, store.ThreadStepsPageOptions{
			Offset: 640, Limit: 30, IncludeTools: true, PreviewBytes: 2048, IncludeThread: true,
		})
		// 3. ThreadStepDetail on TAIL step
		det, detErr := target.ThreadStepDetail(ctx, tid, tailStepA, "")
		// 4. Legacy GetThread
		_, arts, getErr := target.GetThread(ctx, tid)

		if wantAdmitted {
			if actErr != nil || pageErr != nil || detErr != nil || getErr != nil {
				t.Fatalf("%s: expected all endpoints admitted, got act=%v page=%v det=%v get=%v",
					label, actErr, pageErr, detErr, getErr)
			}
			savedToken = act.RevisionToken
			if len(page.Steps) == 0 || det.Step.ID != tailStepA || len(arts) == 0 {
				t.Fatalf("%s: unexpected empty payload on admitted thread", label)
			}
		} else {
			for name, err := range map[string]error{
				"ThreadActivity(with sinceToken)": actErr,
				"ThreadStepsPage(tail page)":      pageErr,
				"ThreadStepDetail(tail step)":     detErr,
				"GetThread":                       getErr,
			} {
				if err == nil {
					t.Fatalf("%s: %s FAILED TO FAIL-CLOSED (returned nil error!)", label, name)
				}
			}
			if len(act.SmashHits) != 0 || len(page.Steps) != 0 || det.Step.Body != "" || len(arts) != 0 {
				t.Fatalf("%s: withheld endpoints leaked payload!", label)
			}
		}
	}

	// 1. Cold & warm parity (scope A & B both healthy; withdraw scope B prefix source -> only B fails closed).
	assertAllEndpoints("cold-healthy-A", sA, true)
	assertAllEndpoints("warm-healthy-A", sA, true)
	if err := sB.PG().WithdrawSource(ctx, sB.Scope(), sourcesB[0]); err != nil {
		t.Fatalf("withdraw sB prefix: %v", err)
	}
	assertAllEndpoints("withdrawn-prefix-B", sB, false)
	assertAllEndpoints("still-healthy-A-after-B-withdraw", sA, true)

	// 2. Layer-D W^up_T transitive & cross-revision incoming modifier dependency checks on scope A!
	prereqMem, err := sA.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-prereq", Title: "Prereq", Body: "core prerequisite invariant",
	})
	if err != nil {
		t.Fatalf("AddMemory prereq: %v", err)
	}
	var prereqSrc string
	for _, sid := range prereqMem.ProjectionSources {
		prereqSrc = sid
	}
	weakMem, err := sA.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-weak", Title: "Weak", Body: "weak related note",
	})
	if err != nil {
		t.Fatalf("AddMemory weak: %v", err)
	}
	var weakSrc string
	for _, sid := range weakMem.ProjectionSources {
		weakSrc = sid
	}
	// Cite prefixProjA (step #1 on sourcesA[0]) with requires->prereqMem and related->weakMem.
	citingMem, err := sA.AddMemory(ctx, store.AddMemoryInput{
		Doc:          "mem-citing-prefix",
		Title:        "Citing prefix step",
		Body:         "distilled from step 1",
		ProjectionID: prefixProjA,
		Links: []pgstore.Link{
			{Src: "e1", Kind: pgstore.Requires, Dst: pgstore.Anchor{Doc: prereqMem.Doc, Revision: prereqMem.Revision, EID: "e1"}},
			{Src: "e1", Kind: pgstore.Related, Dst: pgstore.Anchor{Doc: weakMem.Doc, Revision: weakMem.Revision, EID: "e1"}},
		},
	})
	if err != nil {
		t.Fatalf("AddMemory citing: %v", err)
	}
	assertAllEndpoints("healthy-citing-closure", sA, true)

	// Withdrawing weak related target MUST NOT withhold session.
	if err := sA.PG().WithdrawSource(ctx, sA.Scope(), weakSrc); err != nil {
		t.Fatalf("withdraw weakSrc: %v", err)
	}
	assertAllEndpoints("after-weak-related-withdraw", sA, true)

	// Cross-process write (via independent pgx.Conn!) withdrawing prereqSrc -> MUST immediately withhold session even on tail page & matching sinceToken!
	extConn, err := pgx.Connect(ctx, srv.DSN)
	if err != nil {
		t.Fatalf("pgx.Connect ext: %v", err)
	}
	defer extConn.Close(ctx)
	if _, err := extConn.Exec(ctx, fmt.Sprintf(`SET search_path TO %s`, pgx.Identifier{curSchema}.Sanitize())); err != nil {
		t.Fatalf("extConn set search_path: %v", err)
	}
	if _, err := extConn.Exec(ctx, `UPDATE pm_sources SET withdrawn = true WHERE scope=$1 AND source_id=$2`, sA.Scope(), prereqSrc); err != nil {
		t.Fatalf("extConn withdraw prereqSrc: %v", err)
	}
	assertAllEndpoints("after-cross-process-wup-prereq-withdraw", sA, false)

	// Un-withdraw prereqSrc via extConn -> immediately recovers!
	if _, err := extConn.Exec(ctx, `UPDATE pm_sources SET withdrawn = false WHERE scope=$1 AND source_id=$2`, sA.Scope(), prereqSrc); err != nil {
		t.Fatalf("extConn restore prereqSrc: %v", err)
	}
	assertAllEndpoints("after-cross-process-wup-prereq-restore", sA, true)

	// Incoming head modifier (`supplements`) from a new document whose source gets withdrawn -> MUST withhold!
	modMem, err := sA.AddMemory(ctx, store.AddMemoryInput{
		Doc:   "mem-incoming-sup",
		Title: "Incoming supplement",
		Body:  "mandatory supplement to mem-citing-prefix",
		Links: []pgstore.Link{{
			Src: "e1", Kind: pgstore.Supplements,
			Dst: pgstore.Anchor{Doc: citingMem.Doc, Revision: citingMem.Revision, EID: "e1"},
		}},
	})
	if err != nil {
		t.Fatalf("AddMemory incoming supplement: %v", err)
	}
	var modSrc string
	for _, sid := range modMem.ProjectionSources {
		modSrc = sid
	}
	assertAllEndpoints("with-healthy-incoming-supplement", sA, true)
	if err := sA.PG().WithdrawSource(ctx, sA.Scope(), modSrc); err != nil {
		t.Fatalf("withdraw modSrc: %v", err)
	}
	assertAllEndpoints("after-incoming-supplement-withdraw", sA, false)
	if _, err := extConn.Exec(ctx, `UPDATE pm_sources SET withdrawn = false WHERE scope=$1 AND source_id=$2`, sA.Scope(), modSrc); err != nil {
		t.Fatalf("restore modSrc: %v", err)
	}
	assertAllEndpoints("after-incoming-supplement-restore", sA, true)

	// 3. Direct chunk tampering on non-page middle chunked source (sourcesA[1], chunk 0) -> MUST immediately fail closed!
	var midChunkSHA []byte
	var origChunkData []byte
	if err := pool.QueryRow(ctx, `
		SELECT r.chunk_sha256, c.data
		FROM pm_source_chunk_refs r
		JOIN pm_source_chunks c ON c.scope=r.scope AND c.chunk_sha256=r.chunk_sha256
		WHERE r.scope=$1 AND r.source_id=$2 AND r.chunk_idx=0`,
		sA.Scope(), sourcesA[1]).Scan(&midChunkSHA, &origChunkData); err != nil {
		t.Fatalf("load middle chunk 0: %v", err)
	}
	corrupt := append([]byte(nil), origChunkData...)
	corrupt[17] ^= 0xff
	if _, err := extConn.Exec(ctx, `UPDATE pm_source_chunks SET data = $3 WHERE scope=$1 AND chunk_sha256=$2`,
		sA.Scope(), midChunkSHA, corrupt); err != nil {
		t.Fatalf("tamper middle chunk: %v", err)
	}
	assertAllEndpoints("after-middle-chunk-tamper", sA, false)
	// Restore chunk data -> recovers cleanly!
	if _, err := extConn.Exec(ctx, `UPDATE pm_source_chunks SET data = $3 WHERE scope=$1 AND chunk_sha256=$2`,
		sA.Scope(), midChunkSHA, origChunkData); err != nil {
		t.Fatalf("restore middle chunk: %v", err)
	}
	assertAllEndpoints("after-middle-chunk-restore", sA, true)

	// 4. Depth-16 parent chain overflow -> MUST fail closed ('depth')!
	d16PID := "proj-chain-d16-overflow"
	if err := sA.PG().PutProjection(ctx, sA.Scope(), pgstore.Projection{
		ID: d16PID, Source: sourcesA[0], Parent: prevPID,
		Start: baseStart, End: baseEnd, Body: baseBody,
	}); err != nil {
		t.Fatalf("PutProjection depth 16: %v", err)
	}
	if err := sA.PG().PutArtifact(ctx, sA.Scope(), "sess-adm-v1", pgstore.HGArtifact{
		ID: "art-chain-d16", Kind: pgstore.HGMessage, Step: 1000, Body: "depth-16 overflow step", ProjectionID: d16PID,
	}); err != nil {
		t.Fatalf("PutArtifact depth 16: %v", err)
	}
	assertAllEndpoints("after-depth-16-overflow", sA, false)
}

func TestSessionSingleSnapshotConcurrencyAndOverlap(t *testing.T) {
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

	s := store.New(pool, "sess-snap-conc")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	const tid = "pi:conc-snap"
	sourcesV1, tailV1, _ := seedMultiSourceChunkedSession(t, s, tid, "sess-v1", "/tmp/ws-v1", 2, 180)
	_ = sourcesV1

	// Launch 12 overlapping reader goroutines (4 ThreadActivity, 4 ThreadStepsPage, 4 ThreadStepDetail)
	// exercising concurrent request overlap while writers append, abort/rollback, fork to sess-v2, and withdraw.
	stopCh := make(chan struct{})
	errCh := make(chan error, 32)
	var wg sync.WaitGroup

	for g := 0; g < 12; g++ {
		wg.Add(1)
		kind := g % 3
		go func(k int) {
			defer wg.Done()
			var tok string
			for {
				select {
				case <-stopCh:
					return
				default:
				}
				switch k {
				case 0:
					res, err := s.ThreadActivity(ctx, tid, tok, 20)
					if err != nil {
						if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, store.ErrThreadWithheld) {
							continue
						}
						errCh <- fmt.Errorf("ThreadActivity err: %w", err)
						return
					}
					tok = res.RevisionToken
					if res.SessionID != "sess-v1" && res.SessionID != "sess-v2" {
						errCh <- fmt.Errorf("unexpected activity session_id %q", res.SessionID)
						return
					}
				case 1:
					res, err := s.ThreadStepsPage(ctx, tid, store.ThreadStepsPageOptions{
						Offset: 0, Limit: 50, IncludeTools: true, PreviewBytes: 2048, IncludeThread: true,
					})
					if err != nil {
						if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, store.ErrThreadWithheld) {
							continue
						}
						errCh <- fmt.Errorf("ThreadStepsPage err: %w", err)
						return
					}
					// Strict single-snapshot invariant: Thread header SessionID, Result SessionID,
					// EVERY returned step ID prefix, and TotalSteps MUST belong to the exact same version
					// and NEVER include rolled-back steps!
					if res.Thread != nil && res.Thread.SessionID != res.SessionID {
						errCh <- fmt.Errorf("mixed Thread.SessionID=%s vs Result.SessionID=%s", res.Thread.SessionID, res.SessionID)
						return
					}
					wantPrefix := "art-" + res.SessionID + "-"
					for _, st := range res.Steps {
						if !strings.HasPrefix(st.ID, wantPrefix) {
							errCh <- fmt.Errorf("mixed version step %s inside session %s response", st.ID, res.SessionID)
							return
						}
						if strings.Contains(st.ID, "rolledback") {
							errCh <- fmt.Errorf("leaked uncommitted/rolled-back step %s", st.ID)
							return
						}
					}
					if res.SessionID == "sess-v1" && res.TotalSteps != 360 && res.TotalSteps != 361 {
						errCh <- fmt.Errorf("unexpected sess-v1 TotalSteps=%d (want 360 or 361)", res.TotalSteps)
						return
					}
					if res.SessionID == "sess-v2" && res.TotalSteps != 240 {
						errCh <- fmt.Errorf("unexpected sess-v2 TotalSteps=%d (want 240)", res.TotalSteps)
						return
					}
				default:
					res, err := s.ThreadStepDetail(ctx, tid, tailV1, "sess-v1")
					if err != nil {
						if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, store.ErrThreadWithheld) {
							continue
						}
						errCh <- fmt.Errorf("ThreadStepDetail err: %w", err)
						return
					}
					if res.SessionID != "sess-v1" || !strings.HasPrefix(res.Step.ID, "art-sess-v1-") {
						errCh <- fmt.Errorf("mixed version in ThreadStepDetail: sess=%s step=%s", res.SessionID, res.Step.ID)
						return
					}
				}
			}
		}(kind)
	}

	time.Sleep(20 * time.Millisecond)

	// 1. Concurrent atomic incremental append of step 361 onto sess-v1.
	appRaw := []byte("[assistant step=361] live concurrent appended turn\n")
	if err := s.PG().PutSource(ctx, s.Scope(), "src-sess-v1-app361", appRaw); err != nil {
		t.Fatalf("PutSource app361: %v", err)
	}
	if err := s.RecordThreadSource(ctx, tid, "sess-v1", "src-sess-v1-app361", "/tmp/ws-v1"); err != nil {
		t.Fatalf("RecordThreadSource app361: %v", err)
	}
	if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
		ID: "proj-sess-v1-00361", Source: "src-sess-v1-app361", Start: 0, End: len(appRaw), Body: string(appRaw),
	}); err != nil {
		t.Fatalf("PutProjection app361: %v", err)
	}
	if err := s.PG().PutArtifact(ctx, s.Scope(), "sess-v1", pgstore.HGArtifact{
		ID: "art-sess-v1-00361", Kind: pgstore.HGMessage, Step: 361, Body: "live concurrent appended turn", ProjectionID: "proj-sess-v1-00361",
	}); err != nil {
		t.Fatalf("PutArtifact app361: %v", err)
	}

	// 2. Concurrent aborted/rolled-back append transaction ("回退") — readers MUST NEVER see it!
	rbTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin rbTx: %v", err)
	}
	defer func() { _ = rbTx.Rollback(context.Background()) }()
	rbPG := s.PG().WithTx(rbTx)
	_ = rbPG.PutSource(ctx, s.Scope(), "src-rolledback", appRaw)
	_ = rbPG.PutProjection(ctx, s.Scope(), pgstore.Projection{
		ID: "proj-sess-v1-rolledback", Source: "src-rolledback", Start: 0, End: len(appRaw), Body: string(appRaw),
	})
	_ = rbPG.PutArtifact(ctx, s.Scope(), "sess-v1", pgstore.HGArtifact{
		ID: "art-sess-v1-rolledback", Kind: pgstore.HGMessage, Step: 362, Body: "should rollback", ProjectionID: "proj-sess-v1-rolledback",
	})
	time.Sleep(15 * time.Millisecond)
	_ = rbTx.Rollback(ctx)

	// 3. Fork / switch thread to brand-new session sess-v2 (240 steps, different workspace "/tmp/ws-v2").
	sourcesV2, _, _ := seedMultiSourceChunkedSession(t, s, tid, "sess-v2", "/tmp/ws-v2", 1, 240)
	time.Sleep(25 * time.Millisecond)

	// 4. Withdraw sess-v2's source while readers are active.
	if err := s.PG().WithdrawSource(ctx, s.Scope(), sourcesV2[0]); err != nil {
		t.Fatalf("WithdrawSource v2: %v", err)
	}
	time.Sleep(20 * time.Millisecond)

	close(stopCh)
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("concurrency/snapshot violation: %v", e)
	}

	// Post-withdrawal check: thread must be completely withheld with zero leaked content.
	if _, err := s.ThreadActivity(ctx, tid, "", 10); err == nil {
		t.Fatalf("expected ThreadActivity withheld after sess-v2 withdrawal")
	}
	if _, err := s.ThreadStepsPage(ctx, tid, store.ThreadStepsPageOptions{Limit: 10}); err == nil {
		t.Fatalf("expected ThreadStepsPage withheld after sess-v2 withdrawal")
	}
}

func TestSessionWarmPollBoundedAllocations(t *testing.T) {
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

	s := store.New(pool, "sess-warm-alloc")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	// Seed a 4,000-step multi-source chunked session + 1 healthy Layer-D memory citing it.
	const tid = "pi:warm-4k"
	_, tailStepID, prefixProjID := seedMultiSourceChunkedSession(t, s, tid, "sess-warm-4k", "/tmp/ws-warm", 4, 1000)
	if _, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:          "mem-warm-cite",
		Title:        "Citing warm session",
		Body:         "distilled invariant from warm-4k",
		ProjectionID: prefixProjID,
	}); err != nil {
		t.Fatalf("AddMemory: %v", err)
	}

	// Prime once so MVCC-bound intermediate proofs are populated.
	initAct, err := s.ThreadActivity(ctx, tid, "", 20)
	if err != nil {
		t.Fatalf("prime ThreadActivity: %v", err)
	}
	if _, err := s.ThreadStepsPage(ctx, tid, store.ThreadStepsPageOptions{
		Offset: 0, Limit: 60, IncludeTools: true, PreviewBytes: 4096,
	}); err != nil {
		t.Fatalf("prime ThreadStepsPage: %v", err)
	}

	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	actRes, err := s.ThreadActivity(ctx, tid, initAct.RevisionToken, 20)
	runtime.ReadMemStats(&m1)
	if err != nil || !actRes.Unchanged {
		t.Fatalf("warm ThreadActivity: unchanged=%v err=%v", actRes.Unchanged, err)
	}
	actAllocBytes := m1.TotalAlloc - m0.TotalAlloc

	runtime.ReadMemStats(&m0)
	detRes, err := s.ThreadStepDetail(ctx, tid, tailStepID, "")
	runtime.ReadMemStats(&m1)
	if err != nil || detRes.Step.ID != tailStepID {
		t.Fatalf("warm ThreadStepDetail: id=%s err=%v", detRes.Step.ID, err)
	}
	detAllocBytes := m1.TotalAlloc - m0.TotalAlloc

	// Before P0 #2 optimization, warm ThreadActivity & ThreadStepDetail on 4,000 chunked steps
	// pull 4,000 projection IDs PG->Go->PG x3 and hash 4,000 chunk stamps in Go, allocating ~18 MB per call!
	// With single-snapshot MVCC-bound set verification, warm calls must allocate < 512 KB.
	const maxAllowedWarmAlloc = 512 * 1024
	if actAllocBytes > maxAllowedWarmAlloc {
		t.Fatalf("P0 regression: warm ThreadActivity on 4k chunked steps allocated %d bytes (want <= %d; indicates full projection ID SQL/Go round-trips)",
			actAllocBytes, maxAllowedWarmAlloc)
	}
	if detAllocBytes > maxAllowedWarmAlloc {
		t.Fatalf("P0 regression: warm ThreadStepDetail on 4k chunked steps allocated %d bytes (want <= %d; indicates full projection ID SQL/Go round-trips)",
			detAllocBytes, maxAllowedWarmAlloc)
	}
}

func TestSessionThreadSourcesPrefixWithdrawalFailsClosed(t *testing.T) {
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

	s := store.New(pool, "sess-ts-prefix")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	const tid = "pi:ts-prefix"
	_, _, _ = seedMultiSourceChunkedSession(t, s, tid, "sess-ts-1", "/tmp/ws-ts", 1, 20)
	// Record an ancestor/prefix M0 source in sm_thread_sources for (tid, sess-ts-1) and withdraw it.
	if err := s.PG().PutSource(ctx, s.Scope(), "src-ts-ancestor-0", []byte("ancestor prefix bytes\n")); err != nil {
		t.Fatalf("PutSource ancestor: %v", err)
	}
	if err := s.RecordThreadSource(ctx, tid, "sess-ts-1", "src-ts-ancestor-0", "/tmp/ws-ts"); err != nil {
		t.Fatalf("RecordThreadSource ancestor: %v", err)
	}
	if _, err := s.ThreadActivity(ctx, tid, "", 10); err != nil {
		t.Fatalf("healthy before ancestor withdraw: %v", err)
	}
	if err := s.PG().WithdrawSource(ctx, s.Scope(), "src-ts-ancestor-0"); err != nil {
		t.Fatalf("WithdrawSource ancestor: %v", err)
	}
	if _, err := s.ThreadActivity(ctx, tid, "", 10); !errors.Is(err, store.ErrThreadWithheld) {
		t.Fatalf("expected ErrThreadWithheld when sm_thread_sources prefix source is withdrawn, got %v", err)
	}
	if _, err := s.ThreadStepsPage(ctx, tid, store.ThreadStepsPageOptions{Limit: 10}); !errors.Is(err, store.ErrThreadWithheld) {
		t.Fatalf("expected ThreadStepsPage ErrThreadWithheld when sm_thread_sources prefix source is withdrawn, got %v", err)
	}
	if _, _, err := s.GetThread(ctx, tid); !errors.Is(err, store.ErrThreadWithheld) {
		t.Fatalf("expected GetThread ErrThreadWithheld when sm_thread_sources prefix source is withdrawn, got %v", err)
	}
}

func TestPGNativeTupleMVCCStampPrimitives(t *testing.T) {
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

	s := store.New(pool, "mvcc-prim")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if err := s.PG().PutSource(ctx, s.Scope(), "src-1", []byte("hello world\n")); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
		ID: "p-1", Source: "src-1", Start: 0, End: 12, Body: "hello world\n",
	}); err != nil {
		t.Fatal(err)
	}

	var h0, h1 int64
	err = pool.QueryRow(ctx, `
		SELECT
			hash_record_extended((projection_id, source_id, parent_projection_id, byte_start, byte_end, digest, xmin, ctid), 101),
			hash_record_extended((projection_id, source_id, parent_projection_id, byte_start, byte_end, digest, xmin, ctid), 202)
		FROM pm_projections
		WHERE scope = $1 AND projection_id = 'p-1'`, s.Scope()).Scan(&h0, &h1)
	if err != nil {
		t.Fatalf("hash_record_extended failed: %v", err)
	}
	if h0 == 0 || h1 == 0 || h0 == h1 {
		t.Fatalf("unexpected hashes: h0=%d h1=%d", h0, h1)
	}
	// Unrelated write advancing XID must NOT change p-1's hash_record_extended!
	if err := s.PG().PutSource(ctx, s.Scope(), "src-unrelated", []byte("other")); err != nil {
		t.Fatal(err)
	}
	var h0After int64
	if err := pool.QueryRow(ctx, `
		SELECT hash_record_extended((projection_id, source_id, parent_projection_id, byte_start, byte_end, digest, xmin, ctid), 101)
		FROM pm_projections WHERE scope = $1 AND projection_id = 'p-1'`, s.Scope()).Scan(&h0After); err != nil {
		t.Fatal(err)
	}
	if h0After != h0 {
		t.Fatalf("hash_record_extended drifted after unrelated write: before=%d after=%d", h0, h0After)
	}

	// Verify (xmin, cmin, ctid) binary send primitives exist and detect same-transaction multi-updates!
	var xb, cb, tb []byte
	if err := pool.QueryRow(ctx, `
		SELECT xidsend(xmin), cidsend(cmin), tidsend(ctid)
		FROM pm_sources WHERE scope = $1 AND source_id = 'src-1'`, s.Scope()).Scan(&xb, &cb, &tb); err != nil {
		t.Fatalf("xidsend/cidsend/tidsend failed: %v", err)
	}
	if len(xb) != 4 || len(cb) != 4 || len(tb) != 6 {
		t.Fatalf("unexpected binary tuple header lengths: xid=%d cid=%d tid=%d", len(xb), len(cb), len(tb))
	}

	// Same-transaction multiple updates MUST produce distinct (xmin, cmin, ctid) on every update!
	multiTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = multiTx.Rollback(context.Background()) }()
	if _, err := multiTx.Exec(ctx, `UPDATE pm_sources SET body = 'v1'::bytea WHERE scope = $1 AND source_id = 'src-1'`, s.Scope()); err != nil {
		t.Fatal(err)
	}
	var xb1, cb1, tb1 []byte
	if err := multiTx.QueryRow(ctx, `SELECT xidsend(xmin), cidsend(cmin), tidsend(ctid) FROM pm_sources WHERE scope = $1 AND source_id = 'src-1'`, s.Scope()).Scan(&xb1, &cb1, &tb1); err != nil {
		t.Fatal(err)
	}
	if _, err := multiTx.Exec(ctx, `UPDATE pm_sources SET body = 'v2'::bytea WHERE scope = $1 AND source_id = 'src-1'`, s.Scope()); err != nil {
		t.Fatal(err)
	}
	var xb2, cb2, tb2 []byte
	if err := multiTx.QueryRow(ctx, `SELECT xidsend(xmin), cidsend(cmin), tidsend(ctid) FROM pm_sources WHERE scope = $1 AND source_id = 'src-1'`, s.Scope()).Scan(&xb2, &cb2, &tb2); err != nil {
		t.Fatal(err)
	}
	if err := multiTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(cb1, cb2) && bytes.Equal(tb1, tb2) {
		t.Fatalf("expected same-tx double update to change cmin/ctid: u1=(%x,%x) u2=(%x,%x)", cb1, tb1, cb2, tb2)
	}
}

func TestSessionSameTxMultiUpdateAndEvenChunkMultiplicityFailClosed(t *testing.T) {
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

	const scope = "p0-exact-mvcc"
	s := store.New(pool, scope)
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	const (
		tid       = "pi:even-chunks-exact"
		sessID    = "sess-even-exact"
		numSrcs   = 12 // even multiplicity (12x) on shared prefix chunk 0!
		totalArts = 2400
		artsPer   = totalArts / numSrcs
		chunkSz   = pgstore.DefaultSourceChunkSize
	)

	var raw bytes.Buffer
	incEnds := make([]int, numSrcs)
	projRows := make([][]any, 0, totalArts+32)
	artRows := make([][]any, 0, totalArts)
	linePad := strings.Repeat("x", 320) // 200 lines * ~385 B = ~77 KB > 65,536 B so all 12 sources share full chunk 0
	for i := 0; i < totalArts; i++ {
		si := i / artsPer
		srcID := fmt.Sprintf("src-ev-%02d", si)
		line := fmt.Sprintf("[user step=%d] exact tuple MVCC verification payload line %05d %s\n", i+1, i+1, linePad)
		st := raw.Len()
		raw.WriteString(line)
		en := raw.Len()
		if (i+1)%artsPer == 0 {
			incEnds[si] = en
		}
		sum := sha256.Sum256(raw.Bytes()[st:en])
		pid := fmt.Sprintf("p-ev-%05d", i)
		aid := fmt.Sprintf("a-ev-%05d", i)
		projRows = append(projRows, []any{scope, pid, srcID, nil, st, en, sum[:], line, false, "active"})
		artRows = append(artRows, []any{scope, sessID, aid, "message", i + 1, line, pid})
	}

	full := raw.Bytes()
	var srcRows, refRows, tsRows [][]any
	type cEntry struct {
		sha []byte
		dat []byte
	}
	chunks := map[string]cEntry{}
	var firstChunkSHA []byte
	var firstChunkOrig []byte
	now := time.Now().UTC()
	for si := 0; si < numSrcs; si++ {
		srcID := fmt.Sprintf("src-ev-%02d", si)
		sb := full[:incEnds[si]]
		fSum := sha256.Sum256(sb)
		srcRows = append(srcRows, []any{scope, srcID, nil, false, pgstore.SourceStorageChunked, len(sb), fSum[:]})
		tsRows = append(tsRows, []any{scope, tid, sessID, srcID, "/tmp/ws-ev", now})
		cIdx := 0
		for off := 0; off < len(sb); off += chunkSz {
			cEnd := min(off+chunkSz, len(sb))
			blk := sb[off:cEnd]
			cSum := sha256.Sum256(blk)
			if firstChunkSHA == nil {
				firstChunkSHA = append([]byte(nil), cSum[:]...)
				firstChunkOrig = append([]byte(nil), blk...)
			}
			k := string(cSum[:])
			if _, ok := chunks[k]; !ok {
				chunks[k] = cEntry{sha: append([]byte(nil), cSum[:]...), dat: append([]byte(nil), blk...)}
			}
			refRows = append(refRows, []any{scope, srcID, cIdx, cSum[:], off, cEnd})
			cIdx++
		}
	}

	dBody := []byte(strings.Repeat("layer-d citing dependency backing source line\n", 20))
	srcRows = append(srcRows, []any{scope, "src-d-dep", dBody, false, pgstore.SourceStorageInline, nil, nil})
	dSum := sha256.Sum256(dBody[:46])
	projRows = append(projRows, []any{scope, "pd-dep-0", "src-d-dep", nil, 0, 46, dSum[:], string(dBody[:46]), false, "active"})

	docRows := [][]any{
		{scope, "d-dep", 1},
		{scope, "d-citer", 1},
	}
	revRows := [][]any{
		{scope, "d-dep", 1},
		{scope, "d-citer", 1},
	}
	entRows := [][]any{
		{scope, "d-dep", 1, "e1", "prerequisite memory", "active"},
		{scope, "d-citer", 1, "e1", "memory citing prefix projection", "active"},
	}
	emRows := [][]any{
		{scope, "d-dep", 1, "e1", "pd-dep-0"},
		{scope, "d-citer", 1, "e1", "p-ev-00010"},
	}
	manRows := [][]any{
		{scope, "d-dep", 1, "pd-dep-0"},
		{scope, "d-citer", 1, "p-ev-00010"},
	}
	linkRows := [][]any{
		{scope, "d-citer", 1, "e1", pgstore.Requires, "d-dep", 1, "e1"},
	}

	chunkRows := make([][]any, 0, len(chunks))
	for _, ce := range chunks {
		chunkRows = append(chunkRows, []any{scope, ce.sha, len(ce.dat), ce.dat})
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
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
	mustCopy("pm_projections", []string{"scope", "projection_id", "source_id", "parent_projection_id", "byte_start", "byte_end", "digest", "body", "is_meta", "branch_state"}, projRows)
	mustCopy("pm_hg_artifacts", []string{"scope", "session_id", "artifact_id", "kind", "step_idx", "body", "projection_id"}, artRows)
	mustCopy("sm_thread_sources", []string{"scope", "thread_id", "session_id", "source_id", "workspace", "created_at"}, tsRows)
	mustCopy("pm_documents", []string{"scope", "doc_id", "head_revision"}, docRows)
	mustCopy("pm_revisions", []string{"scope", "doc_id", "revision"}, revRows)
	mustCopy("pm_entries", []string{"scope", "doc_id", "revision", "eid", "body", "status"}, entRows)
	mustCopy("pm_entry_manifest", []string{"scope", "doc_id", "revision", "eid", "projection_id"}, emRows)
	mustCopy("pm_manifest", []string{"scope", "doc_id", "revision", "projection_id"}, manRows)
	mustCopy("pm_links", []string{"scope", "doc_id", "revision", "src_eid", "kind", "dst_doc", "dst_revision", "dst_eid"}, linkRows)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	if len(firstChunkOrig) != chunkSz {
		t.Fatalf("fixture defect: firstChunkOrig len=%d, want full %d B block", len(firstChunkOrig), chunkSz)
	}
	var sharedChunk0Sources int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(DISTINCT source_id) FROM pm_source_chunk_refs WHERE scope = $1 AND chunk_idx = 0 AND chunk_sha256 = $2`,
		scope, firstChunkSHA,
	).Scan(&sharedChunk0Sources); err != nil {
		t.Fatalf("count shared chunk 0 sources: %v", err)
	}
	if sharedChunk0Sources != numSrcs {
		t.Fatalf("fixture defect: firstChunkSHA shared by %d distinct sources at chunk_idx=0, want %d (first source must exceed %d B)",
			sharedChunk0Sources, numSrcs, chunkSz)
	}
	var tailByteStart int
	if err := pool.QueryRow(ctx,
		`SELECT byte_start FROM pm_projections WHERE scope = $1 AND projection_id = 'p-ev-02399'`,
		scope,
	).Scan(&tailByteStart); err != nil {
		t.Fatalf("query tail projection byte_start: %v", err)
	}
	if tailByteStart < chunkSz {
		t.Fatalf("fixture defect: tail step p-ev-02399 byte_start=%d overlaps chunk 0 (< %d)", tailByteStart, chunkSz)
	}

	if err := s.UpsertThread(ctx, store.Thread{
		ThreadID: tid, SourceKind: "pi", SourceID: "src-ev-11", SessionID: sessID,
		Title: "Even Chunk Multiplicity Session", Workspace: "/tmp/ws-ev",
		TurnCount: 1200, ArtifactCount: totalArts, StartedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	// Prime cold & warm cache (with d-late already committed in Layer-D referencing not-yet-inserted proj-late-cite)
	if _, err := pool.Exec(ctx, `
		WITH d AS (INSERT INTO pm_documents (scope, doc_id, head_revision) VALUES ($1, 'd-late', 1)),
		     r AS (INSERT INTO pm_revisions (scope, doc_id, revision) VALUES ($1, 'd-late', 1)),
		     e AS (INSERT INTO pm_entries (scope, doc_id, revision, eid, body, status) VALUES ($1, 'd-late', 1, 'e1', 'late bound memory', 'active')),
		     m AS (INSERT INTO pm_manifest (scope, doc_id, revision, projection_id) VALUES ($1, 'd-late', 1, 'proj-late-cite'))
		INSERT INTO pm_entry_manifest (scope, doc_id, revision, eid, projection_id) VALUES ($1, 'd-late', 1, 'e1', 'proj-late-cite')
	`, scope); err != nil {
		t.Fatalf("insert d-late: %v", err)
	}

	act0, err := s.ThreadActivity(ctx, tid, "", 20)
	if err != nil {
		t.Fatalf("cold ThreadActivity: %v", err)
	}
	if _, err := s.ThreadActivity(ctx, tid, act0.RevisionToken, 20); err != nil {
		t.Fatalf("warm ThreadActivity: %v", err)
	}

	// Separate pool simulating a cross-process writer (CLI / MCP / external process) sharing the exact DB schema
	extPool, err := pgxpool.NewWithConfig(ctx, pool.Config().Copy())
	if err != nil {
		t.Fatalf("extPool: %v", err)
	}
	t.Cleanup(extPool.Close)

	// 0. Cross-process insertion of proj-late-cite whose source_id collides with session projection 'p-ev-00010' (orphan source -> unhealthy closure!).
	// Ground-truth SMASH Gate(GateEntryAware) rejects 'p-ev-00010' because d-late cites backing key 'p-ev-00010' and d-late's closure is unhealthy!
	fakeDig := make([]byte, 32)
	if _, err := extPool.Exec(ctx, `
		INSERT INTO pm_projections (scope, projection_id, source_id, parent_projection_id, byte_start, byte_end, digest, body, is_meta, branch_state)
		VALUES ($1, 'proj-late-cite', 'p-ev-00010', NULL, 0, 5, $2, 'hello', false, 'active')`, scope, fakeDig); err != nil {
		t.Fatalf("insert proj-late-cite: %v", err)
	}
	if refErr := referenceSessionAdmitted(ctx, t, pool, s, tid); !errors.Is(refErr, store.ErrThreadWithheld) {
		t.Fatalf("expected ground-truth referenceSessionAdmitted ErrThreadWithheld on orphan colliding source_id, got %v", refErr)
	}
	if _, err := s.ThreadActivity(ctx, tid, act0.RevisionToken, 20); !errors.Is(err, store.ErrThreadWithheld) {
		t.Fatalf("SECURITY PARITY FAIL: expected ErrThreadWithheld matching GateEntryAware when cross-process pm_projections links d-late to session projection key, got %v", err)
	}
	// Retire d-late to revision 2 (withdrawn) so session becomes healthy again for subsequent checks.
	for _, stmt := range []string{
		`INSERT INTO pm_revisions (scope, doc_id, revision) VALUES ($1, 'd-late', 2)`,
		`INSERT INTO pm_entries (scope, doc_id, revision, eid, body, status) VALUES ($1, 'd-late', 2, 'e1', 'retired', 'withdrawn')`,
		`INSERT INTO pm_entry_manifest (scope, doc_id, revision, eid, projection_id) VALUES ($1, 'd-late', 2, 'e1', 'proj-late-cite')`,
		`INSERT INTO pm_manifest (scope, doc_id, revision, projection_id) VALUES ($1, 'd-late', 2, 'proj-late-cite')`,
		`UPDATE pm_documents SET head_revision = 2 WHERE scope = $1 AND doc_id = 'd-late'`,
	} {
		if _, err := extPool.Exec(ctx, stmt, scope); err != nil {
			t.Fatalf("retire d-late (%s): %v", stmt, err)
		}
	}
	if _, err := s.ThreadActivity(ctx, tid, act0.RevisionToken, 20); err != nil {
		t.Fatalf("expected healthy after retiring d-late, got %v", err)
	}

	// 1. Cross-process same-transaction multiple updates on Layer-D dependency source ("同事务多次更新 + 跨进程依赖变更"):
	// Update 1 sets withdrawn=true, Update 2 sets withdrawn=false BUT tampers body in the SAME transaction!
	extTx, err := extPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = extTx.Rollback(context.Background()) }()
	if _, err := extTx.Exec(ctx, `UPDATE pm_sources SET withdrawn = true WHERE scope = $1 AND source_id = 'src-d-dep'`, scope); err != nil {
		t.Fatal(err)
	}
	if _, err := extTx.Exec(ctx, `UPDATE pm_sources SET withdrawn = false, body = set_byte(body, 0, (get_byte(body, 0) + 1) % 256) WHERE scope = $1 AND source_id = 'src-d-dep'`, scope); err != nil {
		t.Fatal(err)
	}
	if err := extTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ThreadActivity(ctx, tid, act0.RevisionToken, 20); !errors.Is(err, store.ErrThreadWithheld) {
		t.Fatalf("expected ErrThreadWithheld after cross-process same-tx multi-update on citing dependency, got %v", err)
	}
	// Restore src-d-dep and re-warm
	if _, err := extPool.Exec(ctx, `UPDATE pm_sources SET body = $2 WHERE scope = $1 AND source_id = 'src-d-dep'`, scope, dBody); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ThreadActivity(ctx, tid, act0.RevisionToken, 20); err != nil {
		t.Fatalf("expected healthy after restoring src-d-dep, got %v", err)
	}

	// 2. Even-multiplicity (12x) shared chunk tamper via cross-process double-update in one transaction!
	extTx2, err := extPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = extTx2.Rollback(context.Background()) }()
	if _, err := extTx2.Exec(ctx, `UPDATE pm_source_chunks SET data = set_byte(data, 0, (get_byte(data, 0) + 1) % 256) WHERE scope = $1 AND chunk_sha256 = $2`, scope, firstChunkSHA); err != nil {
		t.Fatal(err)
	}
	if _, err := extTx2.Exec(ctx, `UPDATE pm_source_chunks SET data = set_byte(data, 1, (get_byte(data, 1) + 1) % 256) WHERE scope = $1 AND chunk_sha256 = $2`, scope, firstChunkSHA); err != nil {
		t.Fatal(err)
	}
	if err := extTx2.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ThreadActivity(ctx, tid, act0.RevisionToken, 20); !errors.Is(err, store.ErrThreadWithheld) {
		t.Fatalf("expected ErrThreadWithheld after 12x shared chunk tamper, got %v", err)
	}
	if _, err := s.ThreadStepsPage(ctx, tid, store.ThreadStepsPageOptions{Limit: 10}); !errors.Is(err, store.ErrThreadWithheld) {
		t.Fatalf("expected ThreadStepsPage ErrThreadWithheld after 12x shared chunk tamper, got %v", err)
	}
	if _, err := s.ThreadStepDetail(ctx, tid, "a-ev-02399", ""); !errors.Is(err, store.ErrThreadWithheld) {
		t.Fatalf("expected ThreadStepDetail (even on tail step not overlapping chunk 0!) ErrThreadWithheld, got %v", err)
	}
	// Restore chunk 0 and verify cross-process prefix source withdrawal
	if _, err := extPool.Exec(ctx, `UPDATE pm_source_chunks SET data = $3 WHERE scope = $1 AND chunk_sha256 = $2`, scope, firstChunkSHA, firstChunkOrig); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ThreadActivity(ctx, tid, act0.RevisionToken, 20); err != nil {
		t.Fatalf("expected healthy after restoring chunk 0, got %v", err)
	}
	if _, err := extPool.Exec(ctx, `UPDATE pm_sources SET withdrawn = true WHERE scope = $1 AND source_id = 'src-ev-00'`, scope); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ThreadActivity(ctx, tid, act0.RevisionToken, 20); !errors.Is(err, store.ErrThreadWithheld) {
		t.Fatalf("expected ErrThreadWithheld after cross-process prefix withdrawal, got %v", err)
	}
}

func TestReviewFixesMultiSeedClosureBudgetAndEmptyParentParity(t *testing.T) {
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

	t.Run("multi_seed_supernode_does_not_starve_sibling_closure", func(t *testing.T) {
		const sc = "rev-fix-multiseed"
		s := store.New(pool, sc)
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("Migrate: %v", err)
		}

		putInlineProj := func(srcID, pid, text string) {
			t.Helper()
			if err := s.PG().PutSource(ctx, sc, srcID, []byte(text)); err != nil {
				t.Fatalf("PutSource %s: %v", srcID, err)
			}
			sum := sha256.Sum256([]byte(text))
			if _, err := pool.Exec(ctx, `
				INSERT INTO pm_projections (scope, projection_id, source_id, parent_projection_id, byte_start, byte_end, digest, body, is_meta, branch_state)
				VALUES ($1, $2, $3, NULL, 0, $4, $5, $6, false, 'active')`,
				sc, pid, srcID, len(text), sum[:], text); err != nil {
				t.Fatalf("insert projection %s: %v", pid, err)
			}
		}

		putInlineProj("src-super", "p-super", "SUPER_UNHEALTHY_FALLBACK_TITLE")
		putInlineProj("src-sib", "p-sibling", "SIBLING_HEALTHY_FALLBACK_TITLE")
		putInlineProj("src-d", "p-d-ok", "layer-d backing text")

		now := time.Now().UTC()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()

		var docRows, revRows, entRows, emRows, manRows, linkRows [][]any
		addDoc := func(docID, manifestPID string) {
			docRows = append(docRows, []any{sc, docID, 1})
			revRows = append(revRows, []any{sc, docID, 1})
			entRows = append(entRows, []any{sc, docID, 1, "e1", "entry " + docID, "active"})
			emRows = append(emRows, []any{sc, docID, 1, "e1", manifestPID})
			manRows = append(manRows, []any{sc, docID, 1, manifestPID})
		}

		// Seed 1: doc-super cites p-super and fans out to > 2*(b.Nodes+2) leaves (exceeding shared targeted budget).
		numLeaves := 2*(pgstore.DefaultGateLimits().Closure.Nodes+2) + 20
		addDoc("doc-super", "p-super")
		for i := 0; i < numLeaves; i++ {
			leaf := fmt.Sprintf("doc-leaf-%04d", i)
			addDoc(leaf, "p-d-ok")
			linkRows = append(linkRows, []any{sc, "doc-super", 1, "e1", pgstore.Requires, leaf, 1, "e1"})
		}

		// Seed 2: doc-sib-0 cites p-sibling with a healthy 2-hop chain (3 <= 64 nodes).
		addDoc("doc-sib-0", "p-sibling")
		addDoc("doc-sib-1", "p-d-ok")
		addDoc("doc-sib-2", "p-d-ok")
		linkRows = append(linkRows,
			[]any{sc, "doc-sib-0", 1, "e1", pgstore.Requires, "doc-sib-1", 1, "e1"},
			[]any{sc, "doc-sib-1", 1, "e1", pgstore.Requires, "doc-sib-2", 1, "e1"},
		)

		mustCopy := func(tbl string, cols []string, rows [][]any) {
			t.Helper()
			if _, err := tx.CopyFrom(ctx, pgx.Identifier{tbl}, cols, pgx.CopyFromRows(rows)); err != nil {
				t.Fatalf("CopyFrom %s: %v", tbl, err)
			}
		}
		mustCopy("pm_documents", []string{"scope", "doc_id", "head_revision"}, docRows)
		mustCopy("pm_revisions", []string{"scope", "doc_id", "revision"}, revRows)
		mustCopy("pm_entries", []string{"scope", "doc_id", "revision", "eid", "body", "status"}, entRows)
		mustCopy("pm_entry_manifest", []string{"scope", "doc_id", "revision", "eid", "projection_id"}, emRows)
		mustCopy("pm_manifest", []string{"scope", "doc_id", "revision", "projection_id"}, manRows)
		mustCopy("pm_links", []string{"scope", "doc_id", "revision", "src_eid", "kind", "dst_doc", "dst_revision", "dst_eid"}, linkRows)
		mustCopy("pm_hg_artifacts", []string{"scope", "session_id", "artifact_id", "kind", "step_idx", "body", "projection_id"}, [][]any{
			{sc, "sess-super", "a-super-1", "message", 1, "SUPER_UNHEALTHY_FALLBACK_TITLE", "p-super"},
			{sc, "sess-sib", "a-sib-1", "message", 1, "SIBLING_HEALTHY_FALLBACK_TITLE", "p-sibling"},
		})
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}

		if err := s.UpsertThread(ctx, store.Thread{
			ThreadID: "pi:t-super", SourceKind: "pi", SourceID: "src-super", SessionID: "sess-super",
			Title: "", Workspace: "/tmp/ws-ms", TurnCount: 1, ArtifactCount: 1, StartedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertThread(ctx, store.Thread{
			ThreadID: "pi:t-sib", SourceKind: "pi", SourceID: "src-sib", SessionID: "sess-sib",
			Title: "", Workspace: "/tmp/ws-ms", TurnCount: 1, ArtifactCount: 1, StartedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}

		gtDec, err := s.PG().Gate(ctx, sc, []pgstore.Candidate{
			{Projection: "p-super"},
			{Projection: "p-sibling"},
		}, pgstore.GateEntryAware, pgstore.DefaultGateLimits())
		if err != nil {
			t.Fatalf("ground-truth Gate: %v", err)
		}
		if len(gtDec) != 2 || gtDec[0] || !gtDec[1] {
			t.Fatalf("expected ground-truth Gate decision [false, true], got %v", gtDec)
		}

		threads, _, err := s.ThreadPageWithOpts(ctx, store.ThreadPageOptions{Limit: 10, SummaryOnly: true})
		if err != nil {
			t.Fatalf("ThreadPageWithOpts: %v", err)
		}
		titles := map[string]string{}
		for _, th := range threads {
			titles[th.ThreadID] = th.Title
		}
		if strings.Contains(titles["pi:t-super"], "SUPER_UNHEALTHY_FALLBACK_TITLE") {
			t.Fatalf("unhealthy supernode thread title leaked: %q", titles["pi:t-super"])
		}
		if !strings.Contains(titles["pi:t-sib"], "SIBLING_HEALTHY_FALLBACK_TITLE") {
			t.Fatalf("sibling healthy thread fallback title starved by supernode in batch: got %q, want SIBLING_HEALTHY_FALLBACK_TITLE", titles["pi:t-sib"])
		}
	})

	t.Run("non_null_empty_parent_projection_id_fails_closed", func(t *testing.T) {
		const sc = "rev-fix-emptyparent"
		s := store.New(pool, sc)
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("Migrate: %v", err)
		}

		body := "valid m0 payload with non-null empty parent_projection_id"
		if err := s.PG().PutSource(ctx, sc, "src-ep", []byte(body)); err != nil {
			t.Fatalf("PutSource: %v", err)
		}
		sum := sha256.Sum256([]byte(body))
		// Raw SQL insert with parent_projection_id = '' (non-NULL empty string).
		if _, err := pool.Exec(ctx, `
			INSERT INTO pm_projections (scope, projection_id, source_id, parent_projection_id, byte_start, byte_end, digest, body, is_meta, branch_state)
			VALUES ($1, 'p-empty-parent', 'src-ep', '', 0, $2, $3, $4, false, 'active')`,
			sc, len(body), sum[:], body); err != nil {
			t.Fatalf("insert p-empty-parent: %v", err)
		}

		var sqlReason string
		if err := pool.QueryRow(ctx, `SELECT COALESCE(pm_projection_reason($1, 'p-empty-parent'), '')`, sc).Scan(&sqlReason); err != nil {
			t.Fatalf("pm_projection_reason: %v", err)
		}
		if sqlReason != "missing" {
			t.Fatalf("expected SQL pm_projection_reason='missing' for non-NULL empty parent_projection_id, got %q", sqlReason)
		}

		now := time.Now().UTC()
		if _, err := pool.Exec(ctx, `
			INSERT INTO pm_hg_artifacts (scope, session_id, artifact_id, kind, step_idx, body, projection_id)
			VALUES ($1, 'sess-ep', 'a-ep-1', 'message', 1, 'EMPTY_PARENT_FALLBACK_TITLE', 'p-empty-parent')`, sc); err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertThread(ctx, store.Thread{
			ThreadID: "pi:t-ep", SourceKind: "pi", SourceID: "src-ep", SessionID: "sess-ep",
			Title: "", Workspace: "/tmp/ws-ep", TurnCount: 1, ArtifactCount: 1, StartedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}

		// 1. fast_visibility.go (admittedProjections -> projectionReasonsBatch) via ThreadPageWithOpts
		ths, _, err := s.ThreadPageWithOpts(ctx, store.ThreadPageOptions{Limit: 10, SummaryOnly: true})
		if err != nil {
			t.Fatalf("ThreadPageWithOpts: %v", err)
		}
		if len(ths) == 1 && strings.Contains(ths[0].Title, "EMPTY_PARENT_FALLBACK_TITLE") {
			t.Errorf("fast_visibility admitted non-NULL empty parent_projection_id fallback title: %q", ths[0].Title)
		}

		// 2. session_admission.go (coldVerifySessionTx) via ThreadActivity
		if _, err := s.ThreadActivity(ctx, "pi:t-ep", "", 10); !errors.Is(err, store.ErrThreadWithheld) {
			t.Errorf("expected ThreadActivity ErrThreadWithheld on non-NULL empty parent_projection_id, got %v", err)
		}

		// 3. write_guard_fast.go (buildExactGuardProofTx) via EvaluateWriteGuard
		if _, err := pool.Exec(ctx, `
			WITH d AS (INSERT INTO pm_documents (scope, doc_id, head_revision) VALUES ($1, 'doc-ep', 1)),
			     r AS (INSERT INTO pm_revisions (scope, doc_id, revision) VALUES ($1, 'doc-ep', 1)),
			     e AS (INSERT INTO pm_entries (scope, doc_id, revision, eid, body, status) VALUES ($1, 'doc-ep', 1, 'e1', 'write config/ep.yaml requires empty-parent proof', 'active')),
			     m AS (INSERT INTO pm_manifest (scope, doc_id, revision, projection_id) VALUES ($1, 'doc-ep', 1, 'p-empty-parent'))
			INSERT INTO pm_entry_manifest (scope, doc_id, revision, eid, projection_id) VALUES ($1, 'doc-ep', 1, 'e1', 'p-empty-parent')`,
			sc); err != nil {
			t.Fatal(err)
		}

		gres, err := s.EvaluateWriteGuard(ctx, store.GuardCheckRequest{
			Tools:     map[string]guard.Mode{"write": guard.Write},
			IdentArgs: []string{"path"},
			Calls:     []guard.Call{{Tool: "write", Args: map[string]any{"path": "config/ep.yaml"}}},
		})
		if err != nil {
			t.Fatalf("EvaluateWriteGuard: %v", err)
		}
		if len(gres.Withheld) == 0 {
			t.Errorf("expected EvaluateWriteGuard to withhold doc-ep#e1 on non-NULL empty parent_projection_id, got %+v", gres)
		}
	})
}
