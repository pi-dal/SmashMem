package llm_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestDistillThreadInvokesContrastBacktraceAndDraftOnlyOnExplicitFailSucceedPair(t *testing.T) {
	ctx := context.Background()
	s := openLLMTestStore(t, "contrast-distill")
	piDir := filepath.Join(t.TempDir(), "pi")
	if err := os.MkdirAll(piDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Session A: NO failed/succeeded pair (only succeeded tool execution) -> MUST NOT fabricate contrastive Conditions/Omissions draft!
	unpaired := strings.Join([]string{
		`{"type":"session","version":3,"id":"pi-no-pair","timestamp":"2026-12-28T07:00:00Z","cwd":"/Users/dev/Ops"}`,
		`{"type":"message","id":"n1","parentId":null,"message":{"role":"user","content":[{"type":"text","text":"Check cluster status on ledger-db"}]}}`,
		`{"type":"message","id":"n2","parentId":"n1","message":{"role":"assistant","content":[{"type":"toolCall","id":"tc_only_ok","name":"check_cluster","arguments":{"cluster":"ledger-db"}}]}}`,
		`{"type":"message","id":"n3","parentId":"n2","message":{"role":"toolResult","toolCallId":"tc_only_ok","toolName":"check_cluster","isError":false,"content":[{"type":"text","text":"PASS cluster ledger-db healthy"}]}}`,
		`{"type":"message","id":"n4","parentId":"n3","message":{"role":"assistant","content":[{"type":"text","text":"Cluster ledger-db is healthy with zero replica lag."}]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(piDir, "pi-no-pair.jsonl"), []byte(unpaired), 0o644); err != nil {
		t.Fatal(err)
	}

	// Session B: Explicit fail -> precondition fix -> compaction checkpoint -> post-compaction succeed (with parallel sibling noise)!
	paired := strings.Join([]string{
		`{"type":"session","version":3,"id":"pi-paired-contrast","timestamp":"2026-12-28T08:00:00Z","cwd":"/Users/dev/Ops"}`,
		`{"type":"message","id":"p1","parentId":null,"message":{"role":"user","content":[{"type":"text","text":"Run restore_snapshot on billing-db"}]}}`,
		// Negative branch observation: WAL archiving frozen -> restore_snapshot FAILS with isError:true
		`{"type":"message","id":"p2","parentId":"p1","message":{"role":"assistant","content":[{"type":"toolCall","id":"tc_obs_bad","name":"inspect_wal","arguments":{"cluster":"billing-db"}}]}}`,
		`{"type":"message","id":"p3","parentId":"p2","message":{"role":"toolResult","toolCallId":"tc_obs_bad","toolName":"inspect_wal","isError":false,"content":[{"type":"text","text":"WAL_STATE_FROZEN on billing-db"}]}}`,
		`{"type":"message","id":"p4","parentId":"p3","message":{"role":"assistant","content":[{"type":"toolCall","id":"tc_restore_fail","name":"restore_snapshot","arguments":{"cluster":"billing-db"}}]}}`,
		`{"type":"message","id":"p5","parentId":"p4","message":{"role":"toolResult","toolCallId":"tc_restore_fail","toolName":"restore_snapshot","isError":true,"content":[{"type":"text","text":"ERROR: restore_snapshot aborted because WAL archiving is frozen"}]}}`,
		// Branch/retry from p1 after enabling WAL archiving + crossing a compaction checkpoint!
		`{"type":"message","id":"p6","parentId":"p1","message":{"role":"assistant","content":[{"type":"toolCall","id":"tc_obs_good","name":"inspect_wal","arguments":{"cluster":"billing-db"}}]}}`,
		`{"type":"message","id":"p7","parentId":"p6","message":{"role":"toolResult","toolCallId":"tc_obs_good","toolName":"inspect_wal","isError":false,"content":[{"type":"text","text":"WAL_STATE_ACTIVE lag=8ms on billing-db"}]}}`,
		`{"type":"compaction","id":"cp_mid","parentId":"p7","summary":"Compacted pre-cutover checks on billing-db.","firstKeptEntryId":"p7","tokensBefore":32000}`,
		// Co-emit restore_snapshot (succeeds) AND a parallel sibling tool call (post_audit_ping) that must be isolated!
		`{"type":"message","id":"p8","parentId":"cp_mid","message":{"role":"assistant","content":[{"type":"toolCall","id":"tc_restore_ok","name":"restore_snapshot","arguments":{"cluster":"billing-db"}},{"type":"toolCall","id":"tc_sib_ping","name":"post_audit_ping","arguments":{"channel":"audit"}}]}}`,
		`{"type":"message","id":"p9","parentId":"p8","message":{"role":"toolResult","toolCallId":"tc_restore_ok","toolName":"restore_snapshot","isError":false,"content":[{"type":"text","text":"PASS restore_snapshot completed on billing-db"}]}}`,
		`{"type":"message","id":"p10","parentId":"p9","message":{"role":"toolResult","toolCallId":"tc_sib_ping","toolName":"post_audit_ping","isError":false,"content":[{"type":"text","text":"SIBLING_AUDIT_PING_NOISE_999"}]}}`,
		`{"type":"message","id":"p11","parentId":"p10","message":{"role":"assistant","content":[{"type":"text","text":"Completed billing-db snapshot restore after confirming active WAL archiving."}]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(piDir, "pi-paired-contrast.jsonl"), []byte(paired), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := importers.NewManager(s, config.SourcesConfig{PiDir: piDir})
	if rep, err := mgr.Import(ctx, "pi", 10); err != nil || rep.Imported != 2 {
		t.Fatalf("Import: rep=%+v err=%v", rep, err)
	}

	svc := llm.New(s, config.LLMConfig{Enabled: false})

	// 1. Unpaired thread MUST NOT emit any contrastive draft (no Conditions: / Omissions:).
	unpairedProps, err := svc.DistillThread(ctx, "pi:pi-no-pair")
	if err != nil {
		t.Fatalf("DistillThread(unpaired): %v", err)
	}
	for _, p := range unpairedProps {
		if strings.Contains(p.Body, "Conditions:") || strings.Contains(p.Body, "Omissions:") {
			t.Fatalf("unpaired session fabricated contrastive learning draft: %+v", p)
		}
	}

	// 2. Explicitly paired thread MUST invoke ContrastBacktrace + BuildContrastiveLearningDraft!
	pairedProps, err := svc.DistillThread(ctx, "pi:pi-paired-contrast")
	if err != nil {
		t.Fatalf("DistillThread(paired): %v", err)
	}
	var contrastProp *store.Proposal
	for i := range pairedProps {
		if strings.Contains(pairedProps[i].Body, "Conditions:") && strings.Contains(pairedProps[i].Body, "Omissions:") {
			contrastProp = &pairedProps[i]
			break
		}
	}
	if contrastProp == nil {
		t.Fatalf("expected contrastive learning draft proposal with Conditions & Omissions on explicit fail/succeed pair; got %+v", pairedProps)
	}
	if contrastProp.UnitType != "learning" || contrastProp.Status != "pending" {
		t.Fatalf("expected pending learning proposal from BuildContrastiveLearningDraft, got %+v", contrastProp)
	}
	if !strings.Contains(contrastProp.Body, "WAL_STATE_ACTIVE") || !strings.Contains(contrastProp.Body, "WAL_STATE_FROZEN") {
		t.Fatalf("contrastive draft missing positive (WAL_STATE_ACTIVE) or negative (WAL_STATE_FROZEN) distinction: %q", contrastProp.Body)
	}
	if strings.Contains(contrastProp.Body, "SIBLING_AUDIT_PING_NOISE_999") {
		t.Fatalf("parallel sibling noise leaked into contrastive draft: %q", contrastProp.Body)
	}
	if len(contrastProp.Manifest) < 2 {
		t.Fatalf("expected contrastive proposal Manifest to bind both positive and negative M0 projections, got %v", contrastProp.Manifest)
	}

	// Approving the contrastive proposal commits ALL positive & negative projections into pm_entry_manifest,
	// and withdrawing the session's M0 source immediately fails closed on the resulting Layer-D memory!
	_, createdMem, err := s.ResolveProposal(ctx, contrastProp.ProposalID, true)
	if err != nil || createdMem == nil {
		t.Fatalf("ResolveProposal(contrastProp): mem=%+v err=%v", createdMem, err)
	}
	if len(createdMem.Projections) < 2 {
		t.Fatalf("expected approved contrastive memory to retain >=2 M0 projections in pm_entry_manifest, got %v", createdMem.Projections)
	}
	thPaired, _, err := s.GetThread(ctx, "pi:pi-paired-contrast")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PG().WithdrawSource(ctx, s.Scope(), thPaired.SourceID); err != nil {
		t.Fatal(err)
	}
	delAfter, err := s.ReadDelivery(ctx, []string{createdMem.Doc})
	if err != nil {
		t.Fatal(err)
	}
	if len(delAfter.Closure.Nodes) != 0 || len(delAfter.Withheld) != 1 {
		t.Fatalf("approved contrastive memory did not fail closed on M0 source withdrawal: %+v", delAfter)
	}
}

func TestAskUnseededPacksAtomicallyAndIncludesConjunctiveCoverageReceipt(t *testing.T) {
	ctx := context.Background()
	s := openLLMTestStore(t, "ask-coverage")
	piDir := filepath.Join(t.TempDir(), "pi")
	if err := os.MkdirAll(piDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Import 3 visible sessions mentioning conjunctive terms ("meridian" + "failover"),
	// while only Session 1 has a distilled Layer-D memory in Step-0 inline context!
	for i, sid := range []string{"pi-cov-1", "pi-cov-2", "pi-cov-3"} {
		body := strings.Join([]string{
			`{"type":"session","version":3,"id":"` + sid + `","timestamp":"2026-12-28T09:0` + string(rune('0'+i)) + `:00Z","cwd":"/Users/dev/Net"}`,
			`{"type":"message","id":"u1","parentId":null,"message":{"role":"user","content":[{"type":"text","text":"Measure meridian failover latency in wave ` + sid + `"}]}}`,
			`{"type":"message","id":"a1","parentId":"u1","message":{"role":"assistant","content":[{"type":"text","text":"Recorded meridian failover p99 latency sample for ` + sid + `."}]}}`,
		}, "\n") + "\n"
		if err := os.WriteFile(filepath.Join(piDir, sid+".jsonl"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mgr := importers.NewManager(s, config.SourcesConfig{PiDir: piDir})
	if rep, err := mgr.Import(ctx, "pi", 10); err != nil || rep.Imported != 3 {
		t.Fatalf("Import: rep=%+v err=%v", rep, err)
	}

	_, arts1, err := s.GetThread(ctx, "pi:pi-cov-1")
	if err != nil || len(arts1) < 2 {
		t.Fatalf("GetThread cov-1: %v", err)
	}
	// Create a 2,200-byte independent memory (> old 1500-rune mid-entry truncation!) anchored only to Session 1.
	longValidRule := "Meridian failover wave 1 summary: " + strings.Repeat("verified-quorum-lease-", 95) + "END_2200_ATOMIC_MARKER"
	if _, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:          "mem-cov-wave1",
		Title:        "Meridian failover wave 1",
		Body:         longValidRule,
		UnitType:     "fact",
		ProjectionID: arts1[1].ProjectionID,
	}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var lastPrompt string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		b, _ := json.Marshal(req)
		mu.Lock()
		lastPrompt = string(b)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": "ok"}}},
		})
	}))
	t.Cleanup(ts.Close)

	svc := llm.New(s, config.LLMConfig{
		Enabled:  true,
		Provider: "magpie",
		BaseURL:  ts.URL,
		Model:    "auto/gpt-5.4-mini",
	})

	// Exhaustive multi-session query matching all 3 sessions conjunctively ("meridian" + "failover")
	// while Step-0 inline memories only cover 1 session -> BuildConjunctiveCoverageReceipt must report 2 uninspected sessions & requires_active_search=true,
	// AND SelectInlineEntries must pack the 2,200-byte entry atomically without the old 1500-rune cut!
	if _, err := svc.Ask(ctx, "Summarize all sessions measuring meridian failover latency across history"); err != nil {
		t.Fatalf("Ask: %v", err)
	}

	mu.Lock()
	gotPrompt := lastPrompt
	mu.Unlock()

	if !strings.Contains(gotPrompt, "END_2200_ATOMIC_MARKER") {
		t.Fatalf("Ask inline entry was truncated mid-entry instead of packed atomically via SelectInlineEntries: %s", gotPrompt)
	}
	if !strings.Contains(gotPrompt, `"requires_active_search":true`) && !strings.Contains(gotPrompt, `\"requires_active_search\":true`) {
		t.Fatalf("expected BuildConjunctiveCoverageReceipt requires_active_search=true on exhaustive multi-session blind spot; got %s", gotPrompt)
	}
}

func TestDistillThreadDoesNotContrastPairSameToolOnUnrelatedTargets(t *testing.T) {
	ctx := context.Background()
	s := openLLMTestStore(t, "contrast-unrelated-targets")
	piDir := filepath.Join(t.TempDir(), "pi")
	_ = os.MkdirAll(piDir, 0o755)

	// Same non-shell tool ("read") fails on missing_alpha.toml and later succeeds on unrelated_omega.yaml:
	// these are distinct targets, NOT a contrastive failure->success retry!
	unrelatedSameTool := strings.Join([]string{
		`{"type":"session","version":3,"id":"pi-diff-files","timestamp":"2026-12-28T11:30:00Z","cwd":"/Users/dev/App"}`,
		`{"type":"message","id":"m1","parentId":null,"message":{"role":"user","content":[{"type":"text","text":"Inspect configuration files"}]}}`,
		`{"type":"message","id":"m2","parentId":"m1","message":{"role":"assistant","content":[{"type":"toolCall","id":"tc_r1","name":"read","arguments":{"file":"missing_alpha.toml"}}]}}`,
		`{"type":"message","id":"m3","parentId":"m2","message":{"role":"toolResult","toolCallId":"tc_r1","toolName":"read","isError":true,"content":[{"type":"text","text":"ENOENT: missing_alpha.toml not found"}]}}`,
		`{"type":"message","id":"m4","parentId":"m3","message":{"role":"assistant","content":[{"type":"toolCall","id":"tc_r2","name":"read","arguments":{"file":"unrelated_omega.yaml"}}]}}`,
		`{"type":"message","id":"m5","parentId":"m4","message":{"role":"toolResult","toolCallId":"tc_r2","toolName":"read","isError":false,"content":[{"type":"text","text":"port: 9090\nworkers: 4"}]}}`,
		`{"type":"message","id":"m6","parentId":"m5","message":{"role":"assistant","content":[{"type":"text","text":"Configured service port 9090 with 4 workers from unrelated_omega.yaml."}]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(piDir, "diff-files.jsonl"), []byte(unrelatedSameTool), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := importers.NewManager(s, config.SourcesConfig{PiDir: piDir})
	if rep, err := mgr.Import(ctx, "pi", 10); err != nil || rep.Imported != 1 {
		t.Fatalf("Import: %+v err=%v", rep, err)
	}

	svc := llm.New(s, config.LLMConfig{Enabled: false})
	props, err := svc.DistillThread(ctx, "pi:pi-diff-files")
	if err != nil {
		t.Fatalf("DistillThread: %v", err)
	}
	for _, p := range props {
		if strings.Contains(p.Body, "Conditions:") || strings.Contains(p.Body, "Omissions:") || strings.HasPrefix(p.Title, "Contrastive precondition") {
			t.Fatalf("falsely paired read(missing_alpha.toml) with read(unrelated_omega.yaml) as contrastive draft: %+v", p)
		}
	}
}
