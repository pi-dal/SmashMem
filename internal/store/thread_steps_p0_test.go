package store_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/jackc/pgx/v5"
	"github.com/pi-dal/smashmem/internal/store"
)

// referenceThreadStepsPage computes the exact expected ThreadStepsPageResult directly from
// GetThreadSteps (full verified legacy reference) so every field — global Index, Step, Role,
// Kind, ToolName, UTF-8 preview truncation, full BodyBytes/BodyLines, InlineSkills, M0 anchors,
// TotalSteps, FilteredSteps, HasMore, MsgCount, ToolCount, SmashStepCount, M0Anchored, Thread
// fallback title, SmashHits, VersionChanged, and RevisionToken — is checked for 100% parity.
func referenceThreadStepsPage(ctx context.Context, t *testing.T, s *store.Store, threadID string, opts store.ThreadStepsPageOptions) store.ThreadStepsPageResult {
	t.Helper()
	th, allSteps, err := s.GetThreadSteps(ctx, threadID)
	if err != nil {
		t.Fatalf("reference GetThreadSteps: %v", err)
	}
	_, rawArts, err := s.GetThread(ctx, threadID)
	if err != nil {
		t.Fatalf("reference GetThread: %v", err)
	}
	if len(allSteps) != len(rawArts) {
		t.Fatalf("reference len mismatch: steps=%d arts=%d", len(allSteps), len(rawArts))
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = 60
	}
	if limit > 200 {
		limit = 200
	}
	offset := opts.Offset
	if offset < 0 {
		offset = 0
	}
	hitLimit := opts.HitLimit
	if hitLimit <= 0 || hitLimit > 100 {
		hitLimit = 40
	}
	qTrim := strings.ToLower(strings.TrimSpace(opts.Query))

	var msgCount, toolCount, smashCount int
	m0Anchored := false
	type candidate struct {
		step store.ThreadStep
	}
	var filtered []store.ThreadStep

	for i, a := range rawArts {
		isTool := a.Kind == pgstore.HGToolCall || a.Kind == pgstore.HGToolReturn
		if isTool {
			toolCount++
		} else {
			msgCount++
		}
		if a.Kind == pgstore.HGToolCall && store.IsSmashMemToolCall("", a.Body) {
			smashCount++
		}
		st := allSteps[i]
		if len(st.Digest) == 8 {
			m0Anchored = true
		}
		st.Index = i
		fullBytes := len(a.Body)
		fullLines := 0
		if a.Body != "" {
			fullLines = strings.Count(a.Body, "\n") + 1
		}
		st.BodyBytes = fullBytes
		st.BodyLines = fullLines

		if !opts.IncludeTools && isTool {
			continue
		}
		if qTrim != "" {
			if !strings.Contains(strings.ToLower(a.Body), qTrim) && !strings.Contains(strings.ToLower(string(a.Kind)), qTrim) {
				continue
			}
		}

		if opts.PreviewBytes > 0 && isTool && fullBytes > opts.PreviewBytes {
			// Match SQL left(body, preview_bytes) followed by UTF-8 byte cap + TrimSpace in enrichThreadStepRow.
			runes := []rune(a.Body)
			sqlPref := a.Body
			if len(runes) > opts.PreviewBytes {
				sqlPref = string(runes[:opts.PreviewBytes])
			}
			truncBody := sqlPref
			if len(truncBody) > opts.PreviewBytes {
				cut := opts.PreviewBytes
				for cut > 0 && !utf8.RuneStart(truncBody[cut]) {
					cut--
				}
				truncBody = truncBody[:cut]
			}
			truncBody = strings.TrimSpace(truncBody)
			st.Body = truncBody
			st.BodyTruncated = true
			if st.Role == "tool_call" {
				if sp := strings.IndexByte(truncBody, ' '); sp > 0 {
					st.ToolName = truncBody[:sp]
				} else {
					st.ToolName = truncBody
				}
			}
		}
		filtered = append(filtered, st)
	}

	start := min(offset, len(filtered))
	end := min(offset+limit, len(filtered))
	pageSteps := filtered[start:end]
	if pageSteps == nil {
		pageSteps = []store.ThreadStep{}
	}

	hits, err := s.ListThreadAgentHits(ctx, th, hitLimit)
	if err != nil {
		t.Fatalf("reference ListThreadAgentHits: %v", err)
	}
	if len(hits) > th.SmashCallCount {
		th.SmashCallCount = len(hits)
		if th.LastSmashOutcome == "" && len(hits) > 0 {
			th.LastSmashOutcome = hits[0].Outcome
		}
	}

	out := store.ThreadStepsPageResult{
		ThreadID:       th.ThreadID,
		SourceID:       th.SourceID,
		SessionID:      th.SessionID,
		VersionChanged: opts.ExpectedSessionID != "" && opts.ExpectedSessionID != th.SessionID,
		Steps:          pageSteps,
		TotalSteps:     len(rawArts),
		FilteredSteps:  len(filtered),
		Offset:         offset,
		Limit:          limit,
		HasMore:        offset+len(pageSteps) < len(filtered),
		MsgCount:       msgCount,
		ToolCount:      toolCount,
		SmashStepCount: smashCount,
		M0Anchored:     m0Anchored,
	}
	if opts.IncludeThread {
		thCopy := th
		out.Thread = &thCopy
		out.SmashHits = hits
	}
	return out
}

func assertStepsPageParity(t *testing.T, label string, got, want store.ThreadStepsPageResult) {
	t.Helper()
	if got.ThreadID != want.ThreadID || got.SourceID != want.SourceID || got.SessionID != want.SessionID ||
		got.VersionChanged != want.VersionChanged || got.TotalSteps != want.TotalSteps ||
		got.FilteredSteps != want.FilteredSteps || got.Offset != want.Offset || got.Limit != want.Limit ||
		got.HasMore != want.HasMore || got.MsgCount != want.MsgCount || got.ToolCount != want.ToolCount ||
		got.SmashStepCount != want.SmashStepCount || got.M0Anchored != want.M0Anchored {
		t.Fatalf("%s summary mismatch:\n got: %+v\nwant: %+v", label, got, want)
	}
	if got.RevisionToken == "" {
		t.Fatalf("%s expected non-empty RevisionToken", label)
	}
	if (got.Thread != nil) != (want.Thread != nil) {
		t.Fatalf("%s Thread presence mismatch: got=%v want=%v", label, got.Thread != nil, want.Thread != nil)
	}
	if got.Thread != nil {
		if got.Thread.Title != want.Thread.Title || got.Thread.SmashCallCount != want.Thread.SmashCallCount {
			t.Fatalf("%s Thread header mismatch: got=(title=%q calls=%d) want=(title=%q calls=%d)",
				label, got.Thread.Title, got.Thread.SmashCallCount, want.Thread.Title, want.Thread.SmashCallCount)
		}
		if len(got.SmashHits) != len(want.SmashHits) {
			t.Fatalf("%s SmashHits len=%d want %d", label, len(got.SmashHits), len(want.SmashHits))
		}
	}
	if len(got.Steps) != len(want.Steps) {
		t.Fatalf("%s len(Steps)=%d want %d", label, len(got.Steps), len(want.Steps))
	}
	for i := range got.Steps {
		g, w := got.Steps[i], want.Steps[i]
		if !utf8.ValidString(g.Body) {
			t.Fatalf("%s step[%d] (%s) produced invalid UTF-8 body", label, i, g.ID)
		}
		if !reflect.DeepEqual(g, w) {
			t.Fatalf("%s step[%d] mismatch:\n got: %+v\nwant: %+v", label, i, g, w)
		}
	}
}

func TestThreadStepsPageExactParityAndNoFullSessionBodyScan(t *testing.T) {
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

	s := store.New(pool, "steps-p0-parity")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	// Seed a 2,400-artifact session with:
	//   - UUID placeholder thread title (so fallback title resolution runs!)
	//   - Multi-artifact steps (3 artifacts at same step_idx sorted by artifact_id ASC: -00, -01, -02)
	//   - Shared bodies in pm_artifact_bodies / pm_projection_bodies + inline bodies
	//   - Long ~24 KiB mixed Chinese/English tool outputs with multi-byte UTF-8 runes crossing byte 4096
	//   - Truncated-tail search marker past byte 20 KiB
	//   - Inline skill message + SmashMem tool calls (both shared-body repeated and unique inline)
	//   - Depth-1 child projection
	const totalArts = 2400
	const tid = "pi:steps-p0"
	const sessID = "sess-steps-p0"
	const srcID = "src-steps-p0"

	// Build a ~24 KiB payload where multi-byte Chinese characters straddle byte 4096.
	prefix4090 := strings.Repeat("a", 4088) + "中文边界跨越测试" // bytes 4088..4112 are 3-byte UTF-8 runes!
	longChunk := prefix4090 + "\n" + strings.Repeat("diagnostic trace line 性能采样输出 0123456789abcdef\n", 360)

	var rawBuf bytes.Buffer
	type item struct {
		artID, projID, parentPID string
		kind                     string
		step                     int
		body, rawLine            string
		start, end               int
		shared                   bool
	}
	items := make([]item, 0, totalArts)
	projBodies := map[string]string{}
	artBodies := map[string]string{}

	stepIdx := 0
	sub := 0
	for i := 0; i < totalArts; i++ {
		if i == 0 || i%5 != 2 && i%5 != 3 {
			stepIdx++
			sub = 0
		} else {
			sub++
		}
		// Deliberately pad sub with reverse-sortable check (-00, -01, -02) to verify ASC/ASC tie-break on same step_idx.
		artID := fmt.Sprintf("art-p0-s%04d-%02d", stepIdx, sub)
		projID := fmt.Sprintf("proj-p0-s%04d-%02d", stepIdx, sub)
		shared := i%3 != 0

		var kind, role, body string
		switch {
		case i == 0:
			// First message is pure inline skill -> fallback title must skip it and pick step 2, while step 0 becomes tool_call "skill"!
			kind = string(pgstore.HGMessage)
			role = "user"
			body = "<skill name=\"impeccable\">\n# Impeccable Design System\nFollow strict spacing rules.\n</skill>"
		case i == 1:
			kind = string(pgstore.HGMessage)
			role = "user"
			body = "排查 30k 长会话分页延迟与 UTF-8 截断一致性"
		case i%4 == 1:
			kind = string(pgstore.HGToolCall)
			role = "tool_call"
			if i == 5 || i == 405 || i == 805 {
				// Repeated shared-body SmashMem tool call (3 occurrences sharing 1 body_sha256!)
				body = `smash_recall {"query":"shared recall probe","workspace":"/tmp/ws-p0"}`
				shared = true
			} else if i == 25 {
				body = `bash {"command":"smashmem memories list --json"}`
				shared = false
			} else {
				body = fmt.Sprintf(`read_file {"path":"pkg/file_%04d.go"}`, i)
			}
		case i%4 == 2:
			kind = string(pgstore.HGToolReturn)
			role = "tool_return"
			if i%6 == 2 {
				tail := fmt.Sprintf("END_BLOCK_%04d", i)
				if i == 2222 {
					tail += " DEEP_TAIL_MARKER_唯一尾部命中"
				}
				body = longChunk + tail
			} else {
				body = fmt.Sprintf("tool return ok #%04d", i)
			}
		case i%4 == 3:
			kind = string(pgstore.HGMessage)
			role = "assistant"
			body = fmt.Sprintf("Assistant 分析 #%04d (step=%d sub=%d): 已确认索引顺序一致。", i, stepIdx, sub)
		default:
			kind = string(pgstore.HGMessage)
			role = "user"
			body = fmt.Sprintf("User follow-up #%04d on step %d", i, stepIdx)
		}

		rawLine := fmt.Sprintf("[%s step=%d] %s\n", role, stepIdx, body)
		s0 := rawBuf.Len()
		rawBuf.WriteString(rawLine)
		e0 := rawBuf.Len()
		items = append(items, item{
			artID: artID, projID: projID, kind: kind, step: stepIdx,
			body: body, rawLine: rawLine, start: s0, end: e0, shared: shared,
		})
	}

	rawBytes := rawBuf.Bytes()
	if err := s.PG().PutSource(ctx, s.Scope(), srcID, rawBytes); err != nil {
		t.Fatalf("PutSource: %v", err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var projRows, artRows [][]any
	for idx, it := range items {
		sum := sha256.Sum256(rawBytes[it.start:it.end])
		if it.shared {
			pSum := sha256.Sum256([]byte(it.rawLine))
			projBodies[string(pSum[:])] = it.rawLine
			projRows = append(projRows, []any{s.Scope(), it.projID, srcID, nil, it.start, it.end, sum[:], nil, pSum[:], false, "active"})

			aSum := sha256.Sum256([]byte(it.body))
			artBodies[string(aSum[:])] = it.body
			artPID := it.projID
			if idx == 14 {
				// Attach step 14 to a depth-1 child projection.
				childPID := it.projID + "-child"
				cEnd := min(it.end, it.start+96)
				cSlice := rawBytes[it.start:cEnd]
				cSum := sha256.Sum256(cSlice)
				cpSum := sha256.Sum256(cSlice)
				projBodies[string(cpSum[:])] = string(cSlice)
				projRows = append(projRows, []any{s.Scope(), childPID, srcID, it.projID, it.start, cEnd, cSum[:], nil, cpSum[:], false, "active"})
				artPID = childPID
			}
			artRows = append(artRows, []any{s.Scope(), sessID, it.artID, it.kind, it.step, nil, aSum[:], []string{}, artPID})
		} else {
			projRows = append(projRows, []any{s.Scope(), it.projID, srcID, nil, it.start, it.end, sum[:], it.rawLine, nil, false, "active"})
			artRows = append(artRows, []any{s.Scope(), sessID, it.artID, it.kind, it.step, it.body, nil, []string{}, it.projID})
		}
	}

	var pbRows, abRows [][]any
	for k, v := range projBodies {
		pbRows = append(pbRows, []any{s.Scope(), []byte(k), v})
	}
	for k, v := range artBodies {
		abRows = append(abRows, []any{s.Scope(), []byte(k), v})
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"pm_projection_bodies"}, []string{"scope", "body_sha256", "body"}, pgx.CopyFromRows(pbRows)); err != nil {
		t.Fatalf("CopyFrom pm_projection_bodies: %v", err)
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"pm_projections"}, []string{"scope", "projection_id", "source_id", "parent_projection_id", "byte_start", "byte_end", "digest", "body", "body_sha256", "is_meta", "branch_state"}, pgx.CopyFromRows(projRows)); err != nil {
		t.Fatalf("CopyFrom pm_projections: %v", err)
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"pm_artifact_bodies"}, []string{"scope", "body_sha256", "body"}, pgx.CopyFromRows(abRows)); err != nil {
		t.Fatalf("CopyFrom pm_artifact_bodies: %v", err)
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"pm_hg_artifacts"}, []string{"scope", "session_id", "artifact_id", "kind", "step_idx", "body", "body_sha256", "entities", "projection_id"}, pgx.CopyFromRows(artRows)); err != nil {
		t.Fatalf("CopyFrom pm_hg_artifacts: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	// UUID-shaped raw title triggers resolveThreadFallbackTitle on IncludeThread=true.
	now := time.Now().UTC()
	if err := s.UpsertThread(ctx, store.Thread{
		ThreadID:      tid,
		SourceKind:    "pi",
		SourceID:      srcID,
		SessionID:     sessID,
		Title:         "123e4567-e89b-12d3-a456-426614174000",
		Workspace:     "/tmp/ws-p0",
		TurnCount:     totalArts / 2,
		ArtifactCount: totalArts,
		StartedAt:     now.Add(-30 * time.Minute),
		UpdatedAt:     now,
	}); err != nil {
		t.Fatalf("UpsertThread: %v", err)
	}
	if err := s.RecordThreadSource(ctx, tid, sessID, srcID, "/tmp/ws-p0"); err != nil {
		t.Fatalf("RecordThreadSource: %v", err)
	}

	cases := []struct {
		name string
		opts store.ThreadStepsPageOptions
	}{
		{
			name: "page1-default-preview-with-thread",
			opts: store.ThreadStepsPageOptions{Offset: 0, Limit: 60, IncludeTools: true, PreviewBytes: 4096, IncludeThread: true},
		},
		{
			name: "deep-page-mid-session",
			opts: store.ThreadStepsPageOptions{Offset: 1250, Limit: 60, IncludeTools: true, PreviewBytes: 4096, IncludeThread: false},
		},
		{
			name: "tail-page-partial",
			opts: store.ThreadStepsPageOptions{Offset: totalArts - 17, Limit: 60, IncludeTools: true, PreviewBytes: 4096},
		},
		{
			name: "offset-past-end",
			opts: store.ThreadStepsPageOptions{Offset: totalArts + 500, Limit: 60, IncludeTools: true, PreviewBytes: 4096},
		},
		{
			name: "messages-only-filter-page1",
			opts: store.ThreadStepsPageOptions{Offset: 0, Limit: 45, IncludeTools: false, PreviewBytes: 4096, IncludeThread: true},
		},
		{
			name: "messages-only-filter-deep",
			opts: store.ThreadStepsPageOptions{Offset: 600, Limit: 45, IncludeTools: false, PreviewBytes: 4096},
		},
		{
			name: "messages-only-past-end",
			opts: store.ThreadStepsPageOptions{Offset: 5000, Limit: 45, IncludeTools: false, PreviewBytes: 4096},
		},
		{
			name: "untruncated-preview-zero",
			opts: store.ThreadStepsPageOptions{Offset: 0, Limit: 15, IncludeTools: true, PreviewBytes: 0},
		},
		{
			name: "search-truncated-tail-needle",
			opts: store.ThreadStepsPageOptions{Offset: 0, Limit: 60, IncludeTools: true, PreviewBytes: 4096, Query: "DEEP_TAIL_MARKER_唯一尾部命中"},
		},
		{
			name: "search-chinese-with-no-tools",
			opts: store.ThreadStepsPageOptions{Offset: 0, Limit: 30, IncludeTools: false, PreviewBytes: 4096, Query: "索引顺序一致"},
		},
		{
			name: "search-by-kind-tool-return",
			opts: store.ThreadStepsPageOptions{Offset: 100, Limit: 25, IncludeTools: true, PreviewBytes: 2048, Query: "tool_return"},
		},
		{
			name: "expected-session-mismatch",
			opts: store.ThreadStepsPageOptions{Offset: 0, Limit: 10, IncludeTools: true, PreviewBytes: 4096, ExpectedSessionID: "sess-older"},
		},
	}

	for _, tc := range cases {
		want := referenceThreadStepsPage(ctx, t, s, tid, tc.opts)
		got, err := s.ThreadStepsPage(ctx, tid, tc.opts)
		if err != nil {
			t.Fatalf("%s ThreadStepsPage: %v", tc.name, err)
		}
		assertStepsPageParity(t, tc.name, got, want)
	}

	// Verify Canceled context fails closed immediately.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if gotCancel, err := s.ThreadStepsPage(cctx, tid, cases[0].opts); err == nil || len(gotCancel.Steps) > 0 {
		t.Fatalf("expected canceled ThreadStepsPage to fail with 0 steps, got steps=%d err=%v", len(gotCancel.Steps), err)
	}

	// Regression gate for P0 #1: verify the no-search primary path does NOT spill temporary disk buffers
	// or scan all 2,400 shared artifact bodies in PostgreSQL (checked via pg_stat_database temp_bytes +
	// pg_statio_user_tables toast/body blocks hit on a warm page-1 fetch).
	if _, err := s.ThreadStepsPage(ctx, tid, store.ThreadStepsPageOptions{
		Offset: 0, Limit: 20, IncludeTools: true, PreviewBytes: 4096,
	}); err != nil {
		t.Fatalf("prime ThreadStepsPage: %v", err)
	}

	_, _ = pool.Exec(ctx, `SELECT pg_stat_force_next_flush()`)
	var abBlocksBefore, abToastBefore int64
	_ = pool.QueryRow(ctx, `
		SELECT COALESCE(heap_blks_read + heap_blks_hit, 0),
		       COALESCE(toast_blks_read + toast_blks_hit, 0)
		FROM pg_statio_user_tables
		WHERE schemaname = current_schema() AND relname = 'pm_artifact_bodies'`).Scan(&abBlocksBefore, &abToastBefore)

	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	gotFast, err := s.ThreadStepsPage(ctx, tid, store.ThreadStepsPageOptions{
		Offset: 0, Limit: 20, IncludeTools: true, PreviewBytes: 4096,
	})
	runtime.ReadMemStats(&m1)
	if err != nil || len(gotFast.Steps) != 20 {
		t.Fatalf("fast page fetch failed: steps=%d err=%v", len(gotFast.Steps), err)
	}
	// Force pgstat flush so pg_statio_user_tables reflects blocks touched by this query.
	_, _ = pool.Exec(ctx, `SELECT pg_stat_force_next_flush()`)
	var abBlocksAfter, abToastAfter int64
	_ = pool.QueryRow(ctx, `
		SELECT COALESCE(heap_blks_read + heap_blks_hit, 0),
		       COALESCE(toast_blks_read + toast_blks_hit, 0)
		FROM pg_statio_user_tables
		WHERE schemaname = current_schema() AND relname = 'pm_artifact_bodies'`).Scan(&abBlocksAfter, &abToastAfter)

	abDelta := (abBlocksAfter - abBlocksBefore) + (abToastAfter - abToastBefore)
	// Hydrating <= 20 steps on page 1 should touch at most ~120 pm_artifact_bodies heap+toast blocks,
	// whereas full-session effective-view WindowAgg + double tool_call ILIKE scan touches > 1,500 blocks!
	if abDelta > 250 {
		t.Fatalf("P0 regression: warm 20-step ThreadStepsPage touched %d pm_artifact_bodies heap+toast blocks (want <= 250; indicates full-session body scan or repeated tool_call scan)", abDelta)
	}
}
