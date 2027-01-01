package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/jackc/pgx/v5"
	"github.com/pi-dal/smashmem/internal/api"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/store"
)

func seedLongSyntheticThread(t *testing.T, s *store.Store, threadID, sourceID, sessionID string, stepCount int) {
	t.Helper()
	ctx := context.Background()
	pool := s.DB()
	scope := s.Scope()

	var rawBuf bytes.Buffer
	type span struct {
		artID   string
		projID  string
		kind    pgstore.HGKind
		step    int
		start   int
		end     int
		rawLine string
		body    string
	}
	spans := make([]span, 0, stepCount)
	longToolPayload := strings.Repeat("build output line with detailed trace metrics 0123456789abcdef\n", 180) // ~11.3 KiB

	for i := 1; i <= stepCount; i++ {
		var kind pgstore.HGKind
		var roleTag, body string
		switch i % 4 {
		case 1:
			kind = pgstore.HGMessage
			roleTag = "user"
			body = fmt.Sprintf("user turn %04d: inspect step needle-%04d", i, i)
		case 2:
			kind = pgstore.HGToolCall
			roleTag = "tool_call"
			if i == 2 {
				body = `smash_recall {"query":"snapshot isolation"}`
			} else {
				body = fmt.Sprintf(`bash {"command":"go test ./pkg/step_%04d"}`, i)
			}
		case 3:
			kind = pgstore.HGToolReturn
			roleTag = "tool_return"
			if i%16 == 3 {
				body = fmt.Sprintf("LONG_OUTPUT_START_%04d\n%sLONG_OUTPUT_END_%04d", i, longToolPayload, i)
			} else {
				body = fmt.Sprintf("ok step-%04d passed (12ms) marker-%04d", i, i)
			}
		default:
			kind = pgstore.HGMessage
			roleTag = "assistant"
			body = fmt.Sprintf("assistant turn %04d: completed verification for marker-%04d", i, i)
		}
		line := fmt.Sprintf("[%s step=%d] %s\n", roleTag, i, body)
		start := rawBuf.Len()
		rawBuf.WriteString(line)
		end := rawBuf.Len()
		spans = append(spans, span{
			artID:   fmt.Sprintf("art-%s-%04d", sessionID, i),
			projID:  fmt.Sprintf("proj-%s-%04d", sessionID, i),
			kind:    kind,
			step:    i,
			start:   start,
			end:     end,
			rawLine: line,
			body:    body,
		})
	}

	rawBytes := rawBuf.Bytes()
	if err := s.PG().PutSource(ctx, scope, sourceID, rawBytes); err != nil {
		t.Fatalf("PutSource %s: %v", sourceID, err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin seed tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	projRows := make([][]any, 0, len(spans))
	artRows := make([][]any, 0, len(spans))
	for _, sp := range spans {
		sum := sha256.Sum256(rawBytes[sp.start:sp.end])
		projRows = append(projRows, []any{scope, sp.projID, sourceID, nil, sp.start, sp.end, sum[:], sp.rawLine, false, "active"})
		artRows = append(artRows, []any{scope, sessionID, sp.artID, string(sp.kind), sp.step, sp.body, []string{}, sp.projID})
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"pm_projections"},
		[]string{"scope", "projection_id", "source_id", "parent_projection_id", "byte_start", "byte_end", "digest", "body", "is_meta", "branch_state"},
		pgx.CopyFromRows(projRows)); err != nil {
		t.Fatalf("CopyFrom pm_projections: %v", err)
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"pm_hg_artifacts"},
		[]string{"scope", "session_id", "artifact_id", "kind", "step_idx", "body", "entities", "projection_id"},
		pgx.CopyFromRows(artRows)); err != nil {
		t.Fatalf("CopyFrom pm_hg_artifacts: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit seed tx: %v", err)
	}

	now := time.Now().UTC()
	if err := s.UpsertThread(ctx, store.Thread{
		ThreadID:      threadID,
		SourceKind:    "pi",
		SourceID:      sourceID,
		SessionID:     sessionID,
		Title:         "Long synthetic session benchmark",
		Workspace:     "/tmp/ws-long-session",
		TurnCount:     stepCount / 2,
		ArtifactCount: stepCount,
		StartedAt:     now.Add(-10 * time.Minute),
		UpdatedAt:     now,
	}); err != nil {
		t.Fatalf("UpsertThread: %v", err)
	}
}

func TestThreadActivityLightweightAndStepsPagination1761(t *testing.T) {
	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srvPG.Stop)

	ctx := context.Background()
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	t.Cleanup(cleanup)

	s := store.New(pool, "thread-activity-1761")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	const totalSteps = 1761
	const tid = "pi:long-1761"
	seedLongSyntheticThread(t, s, tid, "src-long-v1", "sess-long-v1", totalSteps)

	_, err = s.RecordAgentHit(ctx, store.AgentHitInput{
		Agent:        "pi",
		Transport:    "mcp",
		Action:       "smash_recall",
		Outcome:      "hit",
		Workspace:    "/tmp/ws-long-session",
		ThreadID:     tid,
		Query:        "snapshot isolation",
		MatchedDocs:  []string{"mem-1"},
		PayloadBytes: 384,
		DurationMs:   2.3,
	})
	if err != nil {
		t.Fatalf("RecordAgentHit: %v", err)
	}

	cfg := config.Default()
	imp := importers.NewManager(s, cfg.Sources)
	ts := httptest.NewServer(api.New(cfg, s, imp, nil, "16.15").Handler())
	t.Cleanup(ts.Close)

	getRaw := func(path string) (int, []byte, time.Duration) {
		t.Helper()
		t0 := time.Now()
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		return resp.StatusCode, b, time.Since(t0)
	}

	// 1. Legacy full detail endpoint must stay backward compatible and gives our BEFORE A/B baseline.
	fullCode, fullBody, fullDur := getRaw("/api/v1/threads/" + tid)
	if fullCode != 200 {
		t.Fatalf("legacy GET /api/v1/threads/%s code=%d", tid, fullCode)
	}
	var legacy struct {
		Thread    store.Thread         `json:"thread"`
		Artifacts []pgstore.HGArtifact `json:"artifacts"`
		Steps     []store.ThreadStep   `json:"steps"`
		SmashHits []store.AgentHit     `json:"smash_hits"`
	}
	if err := json.Unmarshal(fullBody, &legacy); err != nil {
		t.Fatalf("unmarshal legacy: %v", err)
	}
	if len(legacy.Artifacts) != totalSteps || len(legacy.Steps) != totalSteps {
		t.Fatalf("legacy detail expected %d artifacts/steps, got %d/%d", totalSteps, len(legacy.Artifacts), len(legacy.Steps))
	}

	// 2. Lightweight /activity endpoint: initial poll and unchanged poll MUST be < 5 KB.
	actCode, actBody, actDur := getRaw("/api/v1/threads/" + tid + "/activity")
	if actCode != 200 {
		t.Fatalf("GET /activity code=%d body=%s", actCode, string(actBody))
	}
	var act1 struct {
		ThreadID         string           `json:"thread_id"`
		SourceID         string           `json:"source_id"`
		SessionID        string           `json:"session_id"`
		ArtifactCount    int              `json:"artifact_count"`
		RevisionToken    string           `json:"revision_token"`
		Unchanged        bool             `json:"unchanged"`
		SmashCallCount   int              `json:"smash_call_count"`
		LastSmashOutcome string           `json:"last_smash_outcome"`
		SmashHits        []store.AgentHit `json:"smash_hits"`
	}
	if err := json.Unmarshal(actBody, &act1); err != nil {
		t.Fatalf("unmarshal act1: %v", err)
	}
	if act1.RevisionToken == "" || act1.Unchanged || len(act1.SmashHits) != 1 || act1.SmashCallCount < 1 {
		t.Fatalf("unexpected initial activity: %+v", act1)
	}
	if len(actBody) >= 5120 {
		t.Fatalf("initial /activity payload=%d bytes >= 5KB", len(actBody))
	}

	unchCode, unchBody, unchDur := getRaw("/api/v1/threads/" + tid + "/activity?since_token=" + act1.RevisionToken)
	if unchCode != 200 {
		t.Fatalf("GET /activity unchanged code=%d body=%s", unchCode, string(unchBody))
	}
	var act2 struct {
		RevisionToken string           `json:"revision_token"`
		Unchanged     bool             `json:"unchanged"`
		SmashHits     []store.AgentHit `json:"smash_hits"`
	}
	if err := json.Unmarshal(unchBody, &act2); err != nil {
		t.Fatalf("unmarshal act2: %v", err)
	}
	if !act2.Unchanged || act2.RevisionToken != act1.RevisionToken || len(act2.SmashHits) != 0 {
		t.Fatalf("expected unchanged lightweight response without hits, got %+v", act2)
	}
	if len(unchBody) >= 5120 {
		t.Fatalf("unchanged /activity payload=%d bytes >= 5KB", len(unchBody))
	}

	// Recording a new hit changes revision_token immediately.
	_, err = s.RecordAgentHit(ctx, store.AgentHitInput{
		Agent: "pi", Transport: "pi-ext", Action: "guard_check", Outcome: "allowed",
		Workspace: "/tmp/ws-long-session", ThreadID: tid, Query: "guard check write",
	})
	if err != nil {
		t.Fatalf("RecordAgentHit 2: %v", err)
	}
	chCode, chBody, _ := getRaw("/api/v1/threads/" + tid + "/activity?since_token=" + act1.RevisionToken)
	if chCode != 200 {
		t.Fatalf("GET /activity changed code=%d", chCode)
	}
	var act3 struct {
		RevisionToken string           `json:"revision_token"`
		Unchanged     bool             `json:"unchanged"`
		SmashHits     []store.AgentHit `json:"smash_hits"`
	}
	_ = json.Unmarshal(chBody, &act3)
	if act3.Unchanged || act3.RevisionToken == act1.RevisionToken || len(act3.SmashHits) != 2 {
		t.Fatalf("expected changed activity with 2 hits, got %+v", act3)
	}

	// 3. P1 Paginated /steps endpoint: first screen (60 steps, 4 KiB preview cap for long tool outputs).
	pageCode, pageBody, pageDur := getRaw("/api/v1/threads/" + tid + "/steps?offset=0&limit=60&preview_bytes=4096&include_thread=1")
	if pageCode != 200 {
		t.Fatalf("GET /steps page1 code=%d body=%s", pageCode, string(pageBody))
	}
	var page1 struct {
		Thread         *store.Thread      `json:"thread"`
		RevisionToken  string             `json:"revision_token"`
		Steps          []store.ThreadStep `json:"steps"`
		TotalSteps     int                `json:"total_steps"`
		FilteredSteps  int                `json:"filtered_steps"`
		HasMore        bool               `json:"has_more"`
		MsgCount       int                `json:"msg_count"`
		ToolCount      int                `json:"tool_count"`
		SmashStepCount int                `json:"smash_step_count"`
		M0Anchored     bool               `json:"m0_anchored"`
	}
	if err := json.Unmarshal(pageBody, &page1); err != nil {
		t.Fatalf("unmarshal page1: %v", err)
	}
	if page1.Thread == nil || len(page1.Steps) != 60 || page1.TotalSteps != totalSteps || !page1.HasMore || !page1.M0Anchored {
		t.Fatalf("unexpected page1 summary: steps=%d total=%d hasMore=%v anchored=%v", len(page1.Steps), page1.TotalSteps, page1.HasMore, page1.M0Anchored)
	}
	// Step 3 is a ~11.3 KiB tool_return -> MUST be preview-truncated on page 1!
	step3 := page1.Steps[2]
	if !step3.BodyTruncated || step3.BodyBytes < 10000 || len(step3.Body) > 4200 {
		t.Fatalf("expected step 3 tool output truncated preview, got truncated=%v bytes=%d len=%d", step3.BodyTruncated, step3.BodyBytes, len(step3.Body))
	}

	// 4. On-demand full step body fetch returns complete untruncated output.
	stepCode, stepBody, stepDur := getRaw("/api/v1/threads/" + tid + "/steps/" + step3.ID)
	if stepCode != 200 {
		t.Fatalf("GET /steps/%s code=%d body=%s", step3.ID, stepCode, string(stepBody))
	}
	var stepRes struct {
		SessionID string           `json:"session_id"`
		Step      store.ThreadStep `json:"step"`
	}
	if err := json.Unmarshal(stepBody, &stepRes); err != nil {
		t.Fatalf("unmarshal stepRes: %v", err)
	}
	if stepRes.Step.BodyTruncated || !strings.Contains(stepRes.Step.Body, "LONG_OUTPUT_END_0003") {
		t.Fatalf("expected full untruncated body for %s, got truncated=%v len=%d", step3.ID, stepRes.Step.BodyTruncated, len(stepRes.Step.Body))
	}

	// 5. Backend search finds needle at step 1701 (beyond first page) immediately!
	searchCode, searchBody, _ := getRaw("/api/v1/threads/" + tid + "/steps?q=needle-1701&limit=60")
	if searchCode != 200 {
		t.Fatalf("GET /steps search code=%d", searchCode)
	}
	var searchRes struct {
		Steps         []store.ThreadStep `json:"steps"`
		FilteredSteps int                `json:"filtered_steps"`
	}
	_ = json.Unmarshal(searchBody, &searchRes)
	if searchRes.FilteredSteps != 1 || len(searchRes.Steps) != 1 || searchRes.Steps[0].Step != 1701 {
		t.Fatalf("expected backend search to find step 1701, got %+v", searchRes)
	}

	// 6. Version switch: import v2 of the same thread, verify /activity and /steps report new session_id & version_changed!
	seedLongSyntheticThread(t, s, tid, "src-long-v2", "sess-long-v2", 12)
	vCode, vBody, _ := getRaw("/api/v1/threads/" + tid + "/steps?offset=0&limit=10&session_id=sess-long-v1")
	if vCode != 200 {
		t.Fatalf("GET /steps after version switch code=%d", vCode)
	}
	var vRes struct {
		SessionID      string `json:"session_id"`
		VersionChanged bool   `json:"version_changed"`
	}
	_ = json.Unmarshal(vBody, &vRes)
	if vRes.SessionID != "sess-long-v2" || !vRes.VersionChanged {
		t.Fatalf("expected version_changed=true with sess-long-v2, got %+v", vRes)
	}

	// 7. Instant revocation: withdraw v2's M0 source -> /activity, /steps, and /steps/{step_id} MUST ALL immediately return 404 with ZERO hit/body leakage!
	if err := s.PG().WithdrawSource(ctx, s.Scope(), "src-long-v2"); err != nil {
		t.Fatalf("WithdrawSource v2: %v", err)
	}
	for _, endpoint := range []string{
		"/api/v1/threads/" + tid + "/activity",
		"/api/v1/threads/" + tid + "/activity?since_token=" + act3.RevisionToken,
		"/api/v1/threads/" + tid + "/steps?offset=0&limit=10",
		"/api/v1/threads/" + tid + "/steps/art-sess-long-v2-0001",
	} {
		code, body, _ := getRaw(endpoint)
		if code != 404 {
			t.Fatalf("expected 404 after withdrawal for %s, got code=%d body=%s", endpoint, code, string(body))
		}
		if strings.Contains(string(body), "smash_recall") || strings.Contains(string(body), "needle-0001") {
			t.Fatalf("withdrawn endpoint %s leaked stale content: %s", endpoint, string(body))
		}
	}

	t.Logf("THREAD_POLL_AB_1761 full_detail_bytes=%d full_detail_ms=%.2f activity_initial_bytes=%d activity_initial_ms=%.2f activity_unchanged_bytes=%d activity_unchanged_ms=%.2f first_page_60_bytes=%d first_page_60_ms=%.2f step_body_bytes=%d step_body_ms=%.2f",
		len(fullBody), float64(fullDur.Microseconds())/1000.0,
		len(actBody), float64(actDur.Microseconds())/1000.0,
		len(unchBody), float64(unchDur.Microseconds())/1000.0,
		len(pageBody), float64(pageDur.Microseconds())/1000.0,
		len(stepBody), float64(stepDur.Microseconds())/1000.0,
	)
}
