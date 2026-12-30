package llm_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
)

func putLLMProj(t *testing.T, ctx context.Context, s *store.Store, srcID, projID string, raw []byte, start, end int, isMeta bool, branchState string) {
	t.Helper()
	slice := raw[start:end]
	if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
		ID:          projID,
		Source:      srcID,
		Start:       start,
		End:         end,
		Body:        string(slice),
		IsMeta:      isMeta,
		BranchState: branchState,
	}); err != nil {
		t.Fatalf("PutProjection(%s): %v", projID, err)
	}
}

func TestDistillExcludesMetaAndInactiveAndEmitsRewoundBranchContrasts(t *testing.T) {
	ctx := context.Background()
	s := openLLMTestStore(t, "smash46-llm")

	srcID := "src-atif-rw-llm"
	sessID := "sess-atif-rw-llm"
	threadID := "atif:rw-llm-1"

	parts := []string{
		"SYSTEM_WRAPPER META_SENTINEL_DO_NOT_DISTILL boilerplate harness prompt\n",
		"Investigate why checkpoint replay drops rows on shard-alpha.\n",
		"REWOUND_SENTINEL_DO_NOT_DISTILL abandoned branch dropping immutability trigger\n",
		"Decision: Keep immutable trigger and guard ON CONFLICT with monotonic revision check on shard-alpha.\n",
	}
	raw := []byte(strings.Join(parts, ""))
	if err := s.PG().PutSource(ctx, s.Scope(), srcID, raw); err != nil {
		t.Fatal(err)
	}

	off0 := 0
	off1 := off0 + len(parts[0])
	off2 := off1 + len(parts[1])
	off3 := off2 + len(parts[2])
	off4 := off3 + len(parts[3])

	putLLMProj(t, ctx, s, srcID, "pm-meta", raw, off0, off1, true, pgstore.BranchActive)
	putLLMProj(t, ctx, s, srcID, "pm-task", raw, off1, off2, false, pgstore.BranchActive)
	putLLMProj(t, ctx, s, srcID, "pm-rw-bad", raw, off2, off3, false, pgstore.BranchInactive)
	putLLMProj(t, ctx, s, srcID, "pm-active-ok", raw, off3, off4, false, pgstore.BranchActive)

	for _, a := range []pgstore.HGArtifact{
		{ID: "a_meta", Kind: pgstore.HGMessage, Step: 0, Body: strings.TrimSpace(parts[0]), ProjectionID: "pm-meta"},
		{ID: "a_task", Kind: pgstore.HGMessage, Step: 0, Body: strings.TrimSpace(parts[1]), ProjectionID: "pm-task"},
		{ID: "a_rw_bad", Kind: pgstore.HGMessage, Step: 1, Body: strings.TrimSpace(parts[2]), ProjectionID: "pm-rw-bad"},
		{ID: "a_active_ok", Kind: pgstore.HGMessage, Step: 1, Body: strings.TrimSpace(parts[3]), ProjectionID: "pm-active-ok"},
	} {
		if err := s.PG().PutArtifact(ctx, s.Scope(), sessID, a); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), sessID, pgstore.Hyperedge{
		ID: "h_meta", Step: 0, Out: []string{"a_meta"}, BranchState: pgstore.BranchActive,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), sessID, pgstore.Hyperedge{
		ID: "h_task", Step: 0, Out: []string{"a_task"}, BranchState: pgstore.BranchActive,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), sessID, pgstore.Hyperedge{
		ID: "h_rw_inact", Step: 1, Vis: []string{"a_task"}, Out: []string{"a_rw_bad"}, BranchState: pgstore.BranchInactive,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), sessID, pgstore.Hyperedge{
		ID: "h_rw_act", Step: 1, Vis: []string{"a_task"}, Out: []string{"a_active_ok"}, BranchState: pgstore.BranchActive,
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.UpsertThread(ctx, store.Thread{
		ThreadID:   threadID,
		SourceKind: "atif",
		SourceID:   srcID,
		SessionID:  sessID,
		Title:      "Rewound LLM Test",
		Workspace:  "/Users/private_owner/Repo",
	}); err != nil {
		t.Fatal(err)
	}

	// Capture prompt sent to mock LLM to verify ZERO is_meta or inactive leakage!
	var mu sync.Mutex
	var capturedPrompt string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		b, _ := json.Marshal(req)
		mu.Lock()
		capturedPrompt = string(b)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]any{
					"content": `[{"title":"Monotonic shard-alpha conflict guard","body":"Keep immutable trigger and guard ON CONFLICT with monotonic revision check on shard-alpha.","unit_type":"decision","evidence_ids":["pm-active-ok"]}]`,
				},
			}},
		})
	}))
	t.Cleanup(ts.Close)

	svc := llm.New(s, config.LLMConfig{
		Enabled:  true,
		Provider: "magpie",
		BaseURL:  ts.URL,
		Model:    "auto/gpt-5.4-mini",
	})

	props, err := svc.DistillThread(ctx, threadID)
	if err != nil {
		t.Fatalf("DistillThread: %v", err)
	}

	mu.Lock()
	prompt := capturedPrompt
	mu.Unlock()

	if strings.Contains(prompt, "META_SENTINEL_DO_NOT_DISTILL") {
		t.Fatalf("is_meta control-plane sentinel leaked into LLM distill prompt: %s", prompt)
	}
	if strings.Contains(prompt, "REWOUND_SENTINEL_DO_NOT_DISTILL") {
		t.Fatalf("inactive rewound-branch sentinel leaked into LLM distill prompt: %s", prompt)
	}
	if !strings.Contains(prompt, "monotonic revision check on shard-alpha") {
		t.Fatalf("active conclusion missing from LLM distill prompt: %s", prompt)
	}

	hasRewoundDraft := false
	hasDecision := false
	for _, p := range props {
		hasRWLabel := false
		for _, l := range p.Labels {
			if l == "rewound-branch" {
				hasRWLabel = true
			}
		}
		if hasRWLabel && p.UnitType == "learning" && len(p.Manifest) > 0 {
			hasRewoundDraft = true
		}
		if p.UnitType == "decision" && strings.Contains(p.Body, "monotonic revision check") {
			hasDecision = true
		}
	}
	if !hasDecision {
		t.Fatalf("expected active decision proposal, got %+v", props)
	}
	if !hasRewoundDraft {
		t.Fatalf("expected $0 rewound-branch contrastive learning proposal, got %+v", props)
	}

	// Second run MUST deduplicate cleanly without emitting duplicate proposals!
	props2, err := svc.DistillThread(ctx, threadID)
	if err != nil {
		t.Fatalf("DistillThread second run: %v", err)
	}
	if len(props2) != 0 {
		t.Fatalf("expected duplicate rewound/decision proposals to be suppressed on second run, got %+v", props2)
	}
}
