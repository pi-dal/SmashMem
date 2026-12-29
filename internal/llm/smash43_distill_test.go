package llm_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
)

func openLLMTestStore(t *testing.T, scope string) *store.Store {
	t.Helper()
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

	s := store.New(pool, scope)
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return s
}

func writeSyntheticLongSupervisedPiSession(t *testing.T, dir, sessionID string) {
	t.Helper()
	var buf bytes.Buffer
	emit := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}

	emit(map[string]any{
		"type":      "session",
		"version":   3,
		"id":        sessionID,
		"timestamp": "2026-12-28T05:00:00Z",
		"cwd":       "/Users/secretuser/PrivateRepo/SmashMem",
	})

	prev := ""
	addMsg := func(id, role, text string) {
		var pid any
		if prev != "" {
			pid = prev
		}
		emit(map[string]any{
			"type":     "message",
			"id":       id,
			"parentId": pid,
			"message": map[string]any{
				"role":    role,
				"content": []map[string]any{{"type": "text", "text": text}},
			},
		})
		prev = id
	}

	addMsg("t1", "user", "TASK_ANCHOR_HEAD_REV: Investigate why sync bundle import fails on equal head_revision in /Users/secretuser/PrivateRepo/SmashMem/internal/syncer/syncer.go")
	for i := 2; i <= 40; i++ {
		role := "assistant"
		if i%2 == 1 {
			role = "user"
		}
		addMsg(fmt.Sprintf("t%d", i), role, fmt.Sprintf("intermediate inspection note %d checking schema triggers", i))
	}
	addMsg("t41", "user", "CORRECTION_ANCHOR_GUARD: No, do not drop pm_documents_forward trigger; instead guard ON CONFLICT DO UPDATE with WHERE EXCLUDED.head_revision > pm_documents.head_revision.")

	emit(map[string]any{
		"type":     "message",
		"id":       "t42",
		"parentId": prev,
		"message": map[string]any{
			"role": "assistant",
			"content": []map[string]any{{
				"type":      "toolCall",
				"id":        "tc-sync-verify",
				"name":      "bash",
				"arguments": map[string]any{"cmd": "go test ./internal/syncer"},
			}},
		},
	})
	emit(map[string]any{
		"type":     "message",
		"id":       "t43",
		"parentId": "t42",
		"message": map[string]any{
			"role":       "toolResult",
			"toolCallId": "tc-sync-verify",
			"toolName":   "bash",
			"isError":    false,
			"content":    []map[string]any{{"type": "text", "text": "PASS ok github.com/pi-dal/smashmem/internal/syncer 0.84s"}},
		},
	})
	prev = "t43"
	addMsg("t44", "assistant", "Decision: Guard pm_documents upsert with WHERE EXCLUDED.head_revision > pm_documents.head_revision in /Users/secretuser/PrivateRepo/SmashMem/internal/syncer/syncer.go so idempotent sync merges never fire SQLSTATE 23001.")

	if err := os.WriteFile(filepath.Join(dir, sessionID+".jsonl"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDistillThreadOfflineExtractsRealConclusionBindsSupportingProjectionScrubsPathsAndDeduplicates(t *testing.T) {
	ctx := context.Background()
	s := openLLMTestStore(t, "distill-offline")
	piDir := filepath.Join(t.TempDir(), "pi")
	if err := os.MkdirAll(piDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeSyntheticLongSupervisedPiSession(t, piDir, "pi-sync-fix")

	mgr := importers.NewManager(s, config.SourcesConfig{PiDir: piDir})
	if rep, err := mgr.Import(ctx, "pi", 10); err != nil || rep.Imported != 1 {
		t.Fatalf("Import: rep=%+v err=%v", rep, err)
	}

	_, arts, err := s.GetThread(ctx, "pi:pi-sync-fix")
	if err != nil || len(arts) < 44 {
		t.Fatalf("GetThread: len(arts)=%d err=%v", len(arts), err)
	}
	firstStepProj := arts[0].ProjectionID
	finalConclusionProj := arts[len(arts)-1].ProjectionID

	svc := llm.New(s, config.LLMConfig{Enabled: false})
	props, err := svc.DistillThread(ctx, "pi:pi-sync-fix")
	if err != nil {
		t.Fatalf("DistillThread offline: %v", err)
	}
	if len(props) == 0 {
		t.Fatalf("expected >=1 grounded offline proposal, got 0")
	}

	p := props[0]
	// 1. Must extract real conclusion, NEVER "Session [pi] ... in workspace ... First step: ..."
	if strings.HasPrefix(p.Body, "Session [") || strings.Contains(p.Body, "First step:") {
		t.Fatalf("offline DistillThread emitted legacy metadata boilerplate instead of real conclusion: %q", p.Body)
	}
	if !strings.Contains(p.Body, "EXCLUDED.head_revision > pm_documents.head_revision") || !strings.Contains(p.Body, "SQLSTATE 23001") {
		t.Fatalf("offline DistillThread missed final conclusion at turn 44 (>20-step cutoff): %q", p.Body)
	}
	// 2. Must scrub local filesystem paths (/Users/secretuser/...)
	if strings.Contains(p.Body, "/Users/secretuser") || strings.Contains(p.Title, "/Users/secretuser") {
		t.Fatalf("DistillThread leaked local user filesystem path: title=%q body=%q", p.Title, p.Body)
	}
	// 3. Must bind the projection supporting the conclusion, NOT blindly arts[0].ProjectionID!
	if p.ProjectionID == "" || p.ProjectionID == firstStepProj {
		t.Fatalf("proposal ProjectionID = %q, must bind supporting conclusion projection (%q) instead of first step (%q)", p.ProjectionID, finalConclusionProj, firstStepProj)
	}
	if p.ProjectionID != finalConclusionProj {
		t.Fatalf("proposal ProjectionID = %q, want final conclusion projection %q", p.ProjectionID, finalConclusionProj)
	}

	// 4. Job record must report SelectContextRoute decision and real offline mode.
	jobs, err := s.ListJobs(ctx, 5)
	if err != nil || len(jobs) == 0 {
		t.Fatalf("ListJobs: %v", err)
	}
	if !strings.Contains(jobs[0].Summary, "route=bounded_discriminative") || !strings.Contains(jobs[0].Summary, "mode=offline-deterministic") {
		t.Fatalf("expected job summary to report route=bounded_discriminative and mode=offline-deterministic, got %q", jobs[0].Summary)
	}

	// 5. Re-running DistillThread on the same thread must reject duplicate proposals.
	dupProps, err := svc.DistillThread(ctx, "pi:pi-sync-fix")
	if err != nil {
		t.Fatalf("DistillThread second pass: %v", err)
	}
	if len(dupProps) != 0 {
		t.Fatalf("expected 0 duplicate proposals on second DistillThread pass, got %+v", dupProps)
	}
}

func TestDistillThreadHybridRoutesSelectsEvidenceRejectsUngroundedAndReportsHonestFallback(t *testing.T) {
	ctx := context.Background()
	s := openLLMTestStore(t, "distill-hybrid")
	piDir := filepath.Join(t.TempDir(), "pi")
	if err := os.MkdirAll(piDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Session 1: short unsupervised session -> SelectContextRoute must choose raw_m0_passthrough.
	shortSession := strings.Join([]string{
		`{"type":"session","version":3,"id":"pi-short-obs","timestamp":"2026-12-28T06:00:00Z","cwd":"/Users/alice_private/secret_repo"}`,
		`{"type":"message","id":"s1","parentId":null,"message":{"role":"user","content":[{"type":"text","text":"What port does smashmemd listen on in /Users/alice_private/secret_repo?"}]}}`,
		`{"type":"message","id":"s2","parentId":"s1","message":{"role":"assistant","content":[{"type":"text","text":"smashmemd listens on 127.0.0.1:14343 by default and serves OpenAPI 3.1 at /openapi.json."}]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(piDir, "pi-short-obs.jsonl"), []byte(shortSession), 0o644); err != nil {
		t.Fatal(err)
	}

	// Session 2: 44-turn supervised session -> SelectContextRoute must choose bounded_discriminative and include Task + Correction + Outcome.
	writeSyntheticLongSupervisedPiSession(t, piDir, "pi-long-sup")

	mgr := importers.NewManager(s, config.SourcesConfig{PiDir: piDir})
	if rep, err := mgr.Import(ctx, "pi", 10); err != nil || rep.Imported != 2 {
		t.Fatalf("Import: rep=%+v err=%v", rep, err)
	}

	_, shortArts, err := s.GetThread(ctx, "pi:pi-short-obs")
	if err != nil || len(shortArts) != 2 {
		t.Fatalf("GetThread short: len=%d err=%v", len(shortArts), err)
	}
	projAnswer := shortArts[1].ProjectionID

	var mu sync.Mutex
	var prompts []string
	failHTTP := false

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var reqBody map[string]any
		_ = json.NewDecoder(r.Body).Decode(&reqBody)
		rawBytes, _ := json.Marshal(reqBody)
		mu.Lock()
		prompts = append(prompts, string(rawBytes))
		shouldFail := failHTTP
		mu.Unlock()

		if shouldFail {
			http.Error(w, "upstream gateway timeout", http.StatusBadGateway)
			return
		}

		// Return 1 grounded candidate + 2 ungrounded/hallucinated candidates + 1 batch duplicate.
		respJSON, _ := json.Marshal([]map[string]any{
			{
				"title":        "Default smashmemd HTTP port 14343",
				"body":         "smashmemd listens on 127.0.0.1:14343 and serves OpenAPI 3.1 at /openapi.json.",
				"unit_type":    "fact",
				"labels":       []string{"api", "openapi"},
				"evidence_ids": []string{projAnswer},
			},
			{
				"title":        "Hallucinated Redis Sentinel",
				"body":         "Deploy Redis Sentinel on port 26379 for distributed locks.",
				"unit_type":    "decision",
				"labels":       []string{"redis"},
				"evidence_ids": []string{"proj-fabricated-does-not-exist"},
			},
			{
				"title":     "Ungrounded Kubernetes HPA",
				"body":      "Configure HorizontalPodAutoscaler minReplicas=5 on GKE clusters.",
				"unit_type": "procedure",
				"labels":    []string{"k8s"},
			},
			{
				"title":        "Default smashmemd HTTP port 14343",
				"body":         "smashmemd listens on 127.0.0.1:14343 and serves OpenAPI 3.1 at /openapi.json.",
				"unit_type":    "fact",
				"labels":       []string{"api"},
				"evidence_ids": []string{projAnswer},
			},
		})
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": string(respJSON)}},
			},
		})
	}))
	t.Cleanup(ts.Close)

	svc := llm.New(s, config.LLMConfig{
		Enabled:  true,
		Provider: "magpie",
		BaseURL:  ts.URL,
		Model:    "auto/gpt-5.4-mini",
	})

	// Part A: Short unsupervised thread -> raw_m0_passthrough, scrubs /Users/alice_private, keeps ONLY grounded non-duplicate proposal!
	shortProps, err := svc.DistillThread(ctx, "pi:pi-short-obs")
	if err != nil {
		t.Fatalf("DistillThread(short): %v", err)
	}
	if len(shortProps) != 1 {
		t.Fatalf("expected exactly 1 grounded deduplicated proposal (2 hallucinations + 1 duplicate rejected), got %d: %+v", len(shortProps), shortProps)
	}
	if shortProps[0].ProjectionID != projAnswer {
		t.Fatalf("expected bound projection %q, got %q", projAnswer, shortProps[0].ProjectionID)
	}

	mu.Lock()
	firstPrompt := prompts[len(prompts)-1]
	mu.Unlock()
	if strings.Contains(firstPrompt, "/Users/alice_private") {
		t.Fatalf("outbound LLM prompt leaked local user directory /Users/alice_private: %s", firstPrompt)
	}

	jobs, _ := s.ListJobs(ctx, 5)
	if len(jobs) == 0 || !strings.Contains(jobs[0].Summary, "route=raw_m0_passthrough") || !strings.Contains(jobs[0].Summary, "mode=hybrid-llm") {
		t.Fatalf("expected route=raw_m0_passthrough and mode=hybrid-llm in job summary, got %+v", jobs)
	}

	// Part B: Simulate LLM HTTP 502 failure on 44-turn supervised thread:
	// Must select Task + Correction + Outcome in outbound prompt, then honestly report fallback-deterministic mode!
	mu.Lock()
	failHTTP = true
	mu.Unlock()

	supProps, err := svc.DistillThread(ctx, "pi:pi-long-sup")
	if err != nil {
		t.Fatalf("DistillThread(long-sup fallback): %v", err)
	}
	if len(supProps) == 0 || !strings.Contains(supProps[0].Body, "EXCLUDED.head_revision > pm_documents.head_revision") {
		t.Fatalf("fallback on HTTP 502 failed to recover real conclusion: %+v", supProps)
	}
	if strings.Contains(supProps[0].Body, "/Users/secretuser") {
		t.Fatalf("fallback proposal leaked local user path: %q", supProps[0].Body)
	}

	mu.Lock()
	longPrompt := prompts[len(prompts)-1]
	mu.Unlock()
	for _, mustAnchor := range []string{"TASK_ANCHOR_HEAD_REV", "CORRECTION_ANCHOR_GUARD", "SQLSTATE 23001"} {
		if !strings.Contains(longPrompt, mustAnchor) {
			t.Fatalf("bounded_discriminative evidence selector missed %q (truncated at old 20-step head?): %s", mustAnchor, longPrompt)
		}
	}
	if strings.Contains(longPrompt, "/Users/secretuser") {
		t.Fatalf("outbound prompt on long thread leaked /Users/secretuser: %s", longPrompt)
	}

	jobs2, _ := s.ListJobs(ctx, 5)
	if len(jobs2) == 0 || !strings.Contains(jobs2[0].Summary, "route=bounded_discriminative") || !strings.Contains(jobs2[0].Summary, "mode=fallback-deterministic") {
		t.Fatalf("expected honest mode=fallback-deterministic and route=bounded_discriminative on HTTP 502, got %+v", jobs2[0])
	}
}

func TestDistillThreadStrictlyRejectsUnofferedSameThreadProjections(t *testing.T) {
	ctx := context.Background()
	s := openLLMTestStore(t, "distill-offered-closed")
	piDir := filepath.Join(t.TempDir(), "pi")
	if err := os.MkdirAll(piDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Build a 44-turn supervised session where middle turn t12 is NOT selected into offeredByProj
	// (bounded_discriminative caps selected steps to Task + Corrections + Outcomes + recent tail <= 16 steps).
	var buf bytes.Buffer
	emit := func(v any) {
		b, _ := json.Marshal(v)
		buf.Write(b)
		buf.WriteByte('\n')
	}
	emit(map[string]any{
		"type": "session", "version": 3, "id": "pi-offered-strict",
		"timestamp": "2026-12-28T11:00:00Z", "cwd": "/Users/dev/Repo",
	})
	prev := ""
	addTurn := func(id, role, text string) {
		var pid any
		if prev != "" {
			pid = prev
		}
		emit(map[string]any{
			"type": "message", "id": id, "parentId": pid,
			"message": map[string]any{
				"role":    role,
				"content": []map[string]any{{"type": "text", "text": text}},
			},
		})
		prev = id
	}
	addTurn("t1", "user", "Audit connection timeout settings on gateway-proxy")
	for i := 2; i <= 40; i++ {
		role := "assistant"
		if i%2 == 1 {
			role = "user"
		}
		txt := fmt.Sprintf("routine middle log scan %d", i)
		if i == 12 {
			// Unique middle claim that sits outside the 16-step bounded_discriminative offered window!
			txt = "UNOFFERED_MIDDLE_ZIRCON_CACHE_TTL_777 seconds observed during early scratch scan"
		}
		addTurn(fmt.Sprintf("t%d", i), role, txt)
	}
	addTurn("t41", "user", "No, ignore cache TTL; instead set gateway-proxy keepalive_timeout=65s.")
	addTurn("t42", "assistant", "Decision: Set gateway-proxy keepalive_timeout=65s above LB idle timeout.")

	if err := os.WriteFile(filepath.Join(piDir, "offered-strict.jsonl"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	mgr := importers.NewManager(s, config.SourcesConfig{PiDir: piDir})
	if rep, err := mgr.Import(ctx, "pi", 10); err != nil || rep.Imported != 1 {
		t.Fatalf("Import: %+v err=%v", rep, err)
	}

	_, arts, err := s.GetThread(ctx, "pi:pi-offered-strict")
	if err != nil {
		t.Fatal(err)
	}
	var unofferedProj, offeredFinalProj string
	for _, a := range arts {
		if strings.Contains(a.Body, "UNOFFERED_MIDDLE_ZIRCON_CACHE_TTL_777") {
			unofferedProj = a.ProjectionID
		}
		if strings.Contains(a.Body, "keepalive_timeout=65s above LB") {
			offeredFinalProj = a.ProjectionID
		}
	}
	if unofferedProj == "" || offeredFinalProj == "" {
		t.Fatalf("fixture setup failed: unoffered=%q final=%q", unofferedProj, offeredFinalProj)
	}

	var sentPrompt string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		b, _ := json.Marshal(req)
		sentPrompt = string(b)

		// LLM attempts to cite unofferedProj (which exists in allByProj of the same thread, but was NOT offered!),
		// plus an un-cited claim matching only the unoffered middle step, plus 1 genuinely offered candidate.
		cands, _ := json.Marshal([]map[string]any{
			{
				"title":        "Zircon cache TTL 777s",
				"body":         "UNOFFERED_MIDDLE_ZIRCON_CACHE_TTL_777 seconds observed during early scratch scan.",
				"unit_type":    "fact",
				"evidence_ids": []string{unofferedProj},
			},
			{
				"title":     "Implicit unoffered zircon TTL",
				"body":      "UNOFFERED_MIDDLE_ZIRCON_CACHE_TTL_777 seconds observed during scratch scan.",
				"unit_type": "fact",
			},
			{
				"title":        "Gateway proxy keepalive_timeout 65s",
				"body":         "Set gateway-proxy keepalive_timeout=65s above LB idle timeout.",
				"unit_type":    "decision",
				"evidence_ids": []string{offeredFinalProj},
			},
		})
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": string(cands)}}},
		})
	}))
	t.Cleanup(ts.Close)

	svc := llm.New(s, config.LLMConfig{
		Enabled:  true,
		Provider: "magpie",
		BaseURL:  ts.URL,
		Model:    "auto/gpt-5.4-mini",
	})
	props, err := svc.DistillThread(ctx, "pi:pi-offered-strict")
	if err != nil {
		t.Fatalf("DistillThread: %v", err)
	}
	if strings.Contains(sentPrompt, unofferedProj) {
		t.Fatalf("test setup error: expected %s to be excluded from offered prompt", unofferedProj)
	}
	// Strictly Offered-closed: ONLY the candidate backed by offeredFinalProj may be admitted!
	if len(props) != 1 || props[0].ProjectionID != offeredFinalProj {
		t.Fatalf("Offered-closed violation: admitted unoffered same-thread projection! got %+v", props)
	}
}
