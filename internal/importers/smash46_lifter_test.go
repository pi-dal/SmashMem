package importers_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/buildsense-ai/pledge-mem/core/tracelift"
	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
)

func TestATIFV18ImportParallelCallsMetaCheckpointDelegationAndHierarchicalBacktrace(t *testing.T) {
	ctx := context.Background()
	s := openImportersTestStore(t)

	atifDir := filepath.Join(t.TempDir(), "atif")
	if err := os.MkdirAll(atifDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Child subagent trajectory placed in a sibling path referenced by parent's subagent_trajectory_ref.
	// Intentionally named WITHOUT "subagent" to prove Manager.Import's second-pass batch resolution works
	// even when the parent is discovered before the child.
	childJSON := `{
  "schema_version": "ATIF-v1.8",
  "session_id": "child_worker_9",
  "steps": [
    {"step_id": 1, "source": "user", "message": "Inspect retry_policy.go for timeout defaults."},
    {
      "step_id": 2,
      "source": "agent",
      "message": "Reading retry_policy.go",
      "tool_calls": [
        {"tool_call_id": "c_read", "function_name": "read_file", "arguments": {"path": "retry_policy.go"}}
      ],
      "observation": {
        "results": [
          {"source_call_id": "c_read", "content": "CHILD_LEAF_FACT retry_policy.go sets timeout_ms=4200 and max_retries=5"}
        ]
      }
    },
    {"step_id": 3, "source": "agent", "message": "timeout_ms is 4200 and max_retries is 5 in retry_policy.go."}
  ]
}`
	parentJSON := `{
  "schema_version": "ATIF-v1.8",
  "session_id": "parent_main_1",
  "steps": [
    {"step_id": 1, "source": "system", "message": "META_CANARY_TOKEN <EXTREMELY_IMPORTANT> harness preamble", "extra": {"is_meta": true}},
    {"step_id": 2, "source": "user", "message": "Fix timeout bug in retry_policy.go using a delegated check."},
    {
      "step_id": 3,
      "source": "agent",
      "message": "Spawning helper and checking unrelated lint in parallel.",
      "tool_calls": [
        {"tool_call_id": "call_delegate", "function_name": "delegate_task", "arguments": {"target": "retry_policy.go"}},
        {"tool_call_id": "call_lint", "function_name": "lint_unrelated", "arguments": {"target": "docs/notes.md"}}
      ],
      "observation": {
        "results": [
          {
            "source_call_id": "call_delegate",
            "content": "Delegated worker confirmed timeout_ms=4200 in retry_policy.go",
            "subagent_trajectory_ref": [{"session_id": "child_worker_9", "trajectory_path": "zzz_worker.json"}]
          },
          {
            "source_call_id": "call_lint",
            "content": "PARALLEL_SIBLING_NOISE docs lint ok"
          }
        ]
      }
    },
    {
      "step_id": 4,
      "source": "system",
      "message": "Compacted early retry_policy.go investigation.",
      "extra": {"compaction_summary": true, "frontier_step_ids": [2, 3], "last_step_id": 3}
    },
    {"step_id": 5, "source": "agent", "message": "Final patch updated retry_policy.go timeout_ms from 4200."}
  ]
}`

	parentPath := filepath.Join(atifDir, "aaa_parent.json")
	childPath := filepath.Join(atifDir, "zzz_worker.json")
	if err := os.WriteFile(parentPath, []byte(parentJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(childPath, []byte(childJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	_ = os.Chtimes(parentPath, now, now)
	_ = os.Chtimes(childPath, now.Add(-1*time.Minute), now.Add(-1*time.Minute))

	mgr := importers.NewManager(s, config.SourcesConfig{AtifDir: atifDir})
	rep, err := mgr.Import(ctx, "atif", 10)
	if err != nil {
		t.Fatalf("Import(atif): %v", err)
	}
	if rep.Imported != 2 || rep.Errors != 0 || rep.BySource["atif"] != 2 {
		t.Fatalf("expected 2 ATIF sessions imported with 0 errors, got %+v", rep)
	}

	// Incremental re-run must skip both unchanged files.
	rep2, err := mgr.Import(ctx, "atif", 10)
	if err != nil {
		t.Fatalf("Import(atif) pass 2: %v", err)
	}
	if rep2.Imported != 0 || rep2.Skipped != 2 {
		t.Fatalf("expected 0 imported and 2 skipped on re-run, got %+v", rep2)
	}

	parentThread, parentArts, err := s.GetThread(ctx, "atif:parent_main_1")
	if err != nil {
		t.Fatalf("GetThread parent: %v", err)
	}
	childThread, childArts, err := s.GetThread(ctx, "atif:child_worker_9")
	if err != nil {
		t.Fatalf("GetThread child: %v", err)
	}
	if len(parentArts) < 6 || len(childArts) < 3 {
		t.Fatalf("unexpected artifact counts: parent=%d child=%d", len(parentArts), len(childArts))
	}

	// Verify exact byte-span SHA-256 provenance on every ATIF projection.
	var projCount int
	rows, err := s.DB().Query(ctx, `
		SELECT p.projection_id, p.byte_start, p.byte_end, p.digest, p.is_meta, p.branch_state, s.body
		FROM pm_projections p
		JOIN pm_sources s ON s.scope = p.scope AND s.source_id = p.source_id
		WHERE p.scope = $1 AND p.source_id IN ($2, $3)`,
		s.Scope(), parentThread.SourceID, childThread.SourceID)
	if err != nil {
		t.Fatal(err)
	}
	metaCount := 0
	for rows.Next() {
		var pid, bState string
		var bStart, bEnd int
		var digest, raw []byte
		var isMeta bool
		if err := rows.Scan(&pid, &bStart, &bEnd, &digest, &isMeta, &bState, &raw); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		projCount++
		if isMeta {
			metaCount++
		}
		if bState != pgstore.BranchActive {
			rows.Close()
			t.Fatalf("projection %s branch_state = %q, want active", pid, bState)
		}
		sum := sha256.Sum256(raw[bStart:bEnd])
		if !bytes.Equal(sum[:], digest) {
			rows.Close()
			t.Fatalf("projection %s digest mismatch at [%d,%d)", pid, bStart, bEnd)
		}
	}
	rows.Close()
	if projCount != 8 || metaCount != 1 {
		t.Fatalf("expected 8 projections with 1 is_meta step across parent+child, got total=%d meta=%d", projCount, metaCount)
	}

	// Verify META_CANARY_TOKEN is excluded from default M0 FTS search and visible only with IncludeMeta: true.
	pageExcluded, err := s.PG().SearchProjectionsFTSWithOpts(ctx, s.Scope(), "META_CANARY_TOKEN", 10, "", pgstore.FilterBeforeLimit, pgstore.ProjectionFilterOpts{
		IncludeMeta:     false,
		IncludeInactive: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(pageExcluded.Hits) != 0 {
		t.Fatalf("expected META_CANARY_TOKEN excluded when IncludeMeta=false, got %+v", pageExcluded.Hits)
	}
	pageIncluded, err := s.PG().SearchProjectionsFTSWithOpts(ctx, s.Scope(), "META_CANARY_TOKEN", 10, "", pgstore.FilterBeforeLimit, pgstore.ProjectionFilterOpts{
		IncludeMeta:     true,
		IncludeInactive: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(pageIncluded.Hits) != 1 {
		t.Fatalf("expected META_CANARY_TOKEN found when IncludeMeta=true, got %+v", pageIncluded.Hits)
	}

	// Verify compaction checkpoint was persisted.
	var ckptCount int
	if err := s.DB().QueryRow(ctx, `SELECT COUNT(*) FROM pm_hg_checkpoints WHERE scope=$1 AND session_id=$2`, s.Scope(), parentThread.SessionID).Scan(&ckptCount); err != nil {
		t.Fatal(err)
	}
	if ckptCount != 1 {
		t.Fatalf("expected 1 checkpoint in parent session, got %d", ckptCount)
	}

	// Verify pm_hg_delegations linked parent -> child automatically.
	var delChildSess, delChildTerm string
	if err := s.DB().QueryRow(ctx, `
		SELECT child_session_id, child_terminal_id
		FROM pm_hg_delegations
		WHERE scope = $1 AND parent_session_id = $2`,
		s.Scope(), parentThread.SessionID).Scan(&delChildSess, &delChildTerm); err != nil {
		t.Fatalf("missing pm_hg_delegations row: %v", err)
	}
	if delChildSess != childThread.SessionID || delChildTerm == "" {
		t.Fatalf("unexpected delegation target: child=%s term=%s (want child=%s)", delChildSess, delChildTerm, childThread.SessionID)
	}

	// Run pgstore.BacktraceHierarchical across parent -> child from parent's final output artifact!
	var finalParentArtID string
	for _, a := range parentArts {
		if strings.Contains(a.Body, "Final patch updated retry_policy.go") {
			finalParentArtID = a.ID
		}
	}
	if finalParentArtID == "" {
		t.Fatalf("could not locate final parent output artifact")
	}

	bt, err := s.PG().BacktraceHierarchical(ctx, s.Scope(), parentThread.SessionID, finalParentArtID, []string{"retry_policy.go"}, 24*1024, 4)
	if err != nil {
		t.Fatalf("BacktraceHierarchical failed: %v", err)
	}
	if len(bt.Children) != 1 {
		t.Fatalf("expected 1 expanded child subagent backtrace, got %+v", bt)
	}
	foundChildFact := false
	for _, sc := range bt.Selected {
		if sc.SessionID == childThread.SessionID && strings.Contains(sc.Artifact.Body, "CHILD_LEAF_FACT") {
			foundChildFact = true
		}
		if strings.Contains(sc.Artifact.Body, "META_CANARY_TOKEN") {
			t.Fatalf("is_meta token leaked into BacktraceHierarchical: %+v", sc)
		}
	}
	if !foundChildFact {
		t.Fatalf("expected CHILD_LEAF_FACT from delegated child session in BacktraceHierarchical, got %+v", bt.Selected)
	}

	// Mutate 1 byte inside child leaf projection -> BacktraceHierarchical MUST fail closed with *WithheldError and zero leaked bytes!
	if _, err := s.DB().Exec(ctx, `
		UPDATE pm_sources
		SET body = set_byte(body, position('CHILD_LEAF_FACT'::bytea IN body), get_byte(body, position('CHILD_LEAF_FACT'::bytea IN body)) # 1)
		WHERE scope = $1 AND source_id = $2`, s.Scope(), childThread.SourceID); err != nil {
		t.Fatal(err)
	}
	tamperedRes, err := s.PG().BacktraceHierarchical(ctx, s.Scope(), parentThread.SessionID, finalParentArtID, []string{"retry_policy.go"}, 24*1024, 4)
	var we *pgstore.WithheldError
	if !errors.As(err, &we) {
		t.Fatalf("expected fail-closed *pgstore.WithheldError after 1-byte child mutation, got res=%+v err=%v", tamperedRes, err)
	}
	if len(tamperedRes.Selected) != 0 || strings.Contains(err.Error(), "CHILD_LEAF_FACT") {
		t.Fatalf("withheld backtrace leaked bytes: res=%+v err=%v", tamperedRes, err)
	}
}

func TestOrganicTreeJSONLRewoundBranchesContrastsAndFTSGating(t *testing.T) {
	ctx := context.Background()
	s := openImportersTestStore(t)

	atifDir := filepath.Join(t.TempDir(), "atif")
	if err := os.MkdirAll(atifDir, 0o755); err != nil {
		t.Fatal(err)
	}

	treeJSONL := strings.Join([]string{
		`{"type":"session","session_id":"sess_tree_rewound","leaf_id":"a_good"}`,
		`{"type":"custom_message","id":"m_meta","parent_id":null,"customType":"inline-skill","display":false,"content":"INLINE_META_CANARY hidden skill instructions"}`,
		`{"type":"message","id":"u1","parent_id":"m_meta","role":"user","content":"Should we use mutex or channel for worker_pool.go?"}`,
		`{"type":"message","id":"a_bad","parent_id":"u1","role":"assistant","content":"REWIND_BAD_CANARY use busy spin loop in worker_pool.go"}`,
		`{"type":"message","id":"a_good","parent_id":"u1","role":"assistant","content":"ACTIVE_GOOD_CANARY use bounded channel in worker_pool.go"}`,
	}, "\n") + "\n"

	filePath := filepath.Join(atifDir, "session_tree.jsonl")
	if err := os.WriteFile(filePath, []byte(treeJSONL), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := importers.NewManager(s, config.SourcesConfig{AtifDir: atifDir})
	rep, err := mgr.Import(ctx, "atif", 10)
	if err != nil {
		t.Fatalf("Import tree-jsonl: %v", err)
	}
	if rep.Imported != 1 || rep.Errors != 0 {
		t.Fatalf("expected 1 tree-jsonl session imported, got %+v", rep)
	}

	th, _, err := s.GetThread(ctx, "atif:sess_tree_rewound")
	if err != nil {
		t.Fatalf("GetThread tree: %v", err)
	}

	// Verify pm_projections branch_state & is_meta flags.
	var activeCount, inactiveCount, metaCount int
	if err := s.DB().QueryRow(ctx, `
		SELECT
			COUNT(*) FILTER (WHERE branch_state = 'active' AND NOT is_meta),
			COUNT(*) FILTER (WHERE branch_state = 'inactive'),
			COUNT(*) FILTER (WHERE is_meta)
		FROM pm_projections
		WHERE scope = $1 AND source_id = $2`,
		s.Scope(), th.SourceID).Scan(&activeCount, &inactiveCount, &metaCount); err != nil {
		t.Fatal(err)
	}
	if activeCount < 2 || inactiveCount != 1 || metaCount != 2 {
		// metaCount = session header + inline-skill custom_message
		t.Fatalf("unexpected projection flags: active=%d inactive=%d meta=%d", activeCount, inactiveCount, metaCount)
	}

	// Verify pm_hg_hyperedges preserves both active and inactive branch_state.
	var activeHE, inactiveHE int
	if err := s.DB().QueryRow(ctx, `
		SELECT
			COUNT(*) FILTER (WHERE branch_state = 'active'),
			COUNT(*) FILTER (WHERE branch_state = 'inactive')
		FROM pm_hg_hyperedges
		WHERE scope = $1 AND session_id = $2`,
		s.Scope(), th.SessionID).Scan(&activeHE, &inactiveHE); err != nil {
		t.Fatal(err)
	}
	if activeHE != 1 || inactiveHE != 1 {
		t.Fatalf("expected 1 active and 1 inactive hyperedge, got active=%d inactive=%d", activeHE, inactiveHE)
	}

	// Zero inactive / is_meta leakage in default SearchProjectionsFTSWithOpts.
	defaultOpts := pgstore.ProjectionFilterOpts{IncludeMeta: false, IncludeInactive: false}
	for _, canary := range []string{"INLINE_META_CANARY", "REWIND_BAD_CANARY"} {
		page, err := s.PG().SearchProjectionsFTSWithOpts(ctx, s.Scope(), canary, 10, "", pgstore.FilterBeforeLimit, defaultOpts)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Hits) != 0 {
			t.Fatalf("expected %s excluded under default filter, got %+v", canary, page.Hits)
		}
	}
	activePage, err := s.PG().SearchProjectionsFTSWithOpts(ctx, s.Scope(), "ACTIVE_GOOD_CANARY", 10, "", pgstore.FilterBeforeLimit, defaultOpts)
	if err != nil || len(activePage.Hits) != 1 {
		t.Fatalf("expected ACTIVE_GOOD_CANARY found, got hits=%+v err=%v", activePage.Hits, err)
	}

	// Verify ExtractRewoundBranchContrasts produces the $0 fork contrast between a_bad and a_good.
	contrasts, err := s.PG().ExtractRewoundBranchContrasts(ctx, s.Scope(), th.SessionID)
	if err != nil {
		t.Fatalf("ExtractRewoundBranchContrasts: %v", err)
	}
	if len(contrasts) != 1 {
		t.Fatalf("expected 1 rewound branch contrast, got %+v", contrasts)
	}
	if len(contrasts[0].SharedVisIDs) == 0 || len(contrasts[0].InactiveOutIDs) == 0 || len(contrasts[0].ActiveOutIDs) == 0 {
		t.Fatalf("unexpected contrast shape: %+v", contrasts[0])
	}
}

func TestBacktraceEvictedFromRawMultiWave24KiBAndUTF8Safety(t *testing.T) {
	padA := strings.Repeat("alpha日志😀", 1600)
	padB := strings.Repeat("beta说明🚀", 2600)
	w1Content := fmt.Sprintf("WAVE1_HEAD %s MAX_RETRY_LIMIT=7 %s WAVE1_TAIL", padA, padA)
	w2Content := fmt.Sprintf("WAVE2_HEAD %s CACHE_TTL_SEC=300 %s WAVE2_TAIL", padB, padB)

	rawJSON := fmt.Sprintf(`{
  "schema_version": "ATIF-v1.8",
  "session_id": "multiwave_24k",
  "steps": [
    {"step_id": 1, "source": "user", "message": "Inspect config waves."},
    {
      "step_id": 2,
      "source": "agent",
      "message": "Read wave 1 config",
      "tool_calls": [{"tool_call_id": "c1", "function_name": "read_file", "arguments": {"path": "w1.conf"}}],
      "observation": {"results": [{"source_call_id": "c1", "content": %q}]}
    },
    {"step_id": 3, "source": "system", "message": "Wave 1 compacted.", "extra": {"compaction_summary": true, "frontier_step_ids": [1, 2], "last_step_id": 2}},
    {
      "step_id": 4,
      "source": "agent",
      "message": "Read wave 2 config",
      "tool_calls": [{"tool_call_id": "c2", "function_name": "read_file", "arguments": {"path": "w2.conf"}}],
      "observation": {"results": [{"source_call_id": "c2", "content": %q}]}
    },
    {"step_id": 5, "source": "system", "message": "Wave 2 compacted.", "extra": {"compaction_summary": true, "frontier_step_ids": [3, 4], "last_step_id": 4}},
    {"step_id": 6, "source": "agent", "message": "Apply patch with MAX_RETRY_LIMIT and CACHE_TTL_SEC."}
  ]
}`, w1Content, w2Content)
	raw := []byte(rawJSON)

	lifted, err := tracelift.LiftATIF("multiwave", raw)
	if err != nil {
		t.Fatal(err)
	}
	finalArtID := lifted.Artifacts[len(lifted.Artifacts)-1].ArtifactID

	res, err := importers.BacktraceEvictedFromRaw("multiwave", "atif", raw, finalArtID, []string{"MAX_RETRY_LIMIT", "CACHE_TTL_SEC"}, 0)
	if err != nil {
		t.Fatalf("BacktraceEvictedFromRaw: %v", err)
	}
	if res.ByteBudget != importers.DefaultEvictedBacktraceBudget {
		t.Fatalf("expected default 24 KiB budget, got %d", res.ByteBudget)
	}
	if res.UsedBytes > res.ByteBudget {
		t.Fatalf("used %d bytes > budget %d", res.UsedBytes, res.ByteBudget)
	}
	if len(res.Artifacts) != 2 {
		t.Fatalf("expected both compaction waves preserved (anti-starvation), got %d artifacts", len(res.Artifacts))
	}
	var sawW1, sawW2 bool
	for _, a := range res.Artifacts {
		if !utf8.ValidString(a.Content) {
			t.Fatalf("artifact %s excerpt contains invalid UTF-8", a.ArtifactID)
		}
		if strings.Contains(a.Content, "MAX_RETRY_LIMIT=7") {
			sawW1 = true
		}
		if strings.Contains(a.Content, "CACHE_TTL_SEC=300") {
			sawW2 = true
		}
	}
	if !sawW1 || !sawW2 {
		t.Fatalf("expected both wave entity hits preserved: sawW1=%v sawW2=%v", sawW1, sawW2)
	}

	// Tampering 1 byte inside raw against the original lifted projections must fail closed with ErrProjectionDrift.
	tampered := bytes.Clone(raw)
	idx := bytes.Index(tampered, []byte("CACHE_TTL_SEC=300"))
	tampered[idx+len("CACHE_TTL_SEC=")] = '9'
	if _, err := lifted.BacktraceEvictedWithBudget(tampered, finalArtID, []string{"CACHE_TTL_SEC"}, importers.DefaultEvictedBacktraceBudget); !errors.Is(err, tracelift.ErrProjectionDrift) {
		t.Fatalf("expected ErrProjectionDrift on tampered raw input, got %v", err)
	}
}

func TestATIFDiscoverMissingDirGraceful(t *testing.T) {
	ad := importers.NewATIFAdapter(filepath.Join(t.TempDir(), "does-not-exist"))
	items, err := ad.Discover(context.Background(), ad.DefaultDir(), 10)
	if err != nil || len(items) != 0 {
		t.Fatalf("expected nil, nil for missing rootDir, got items=%+v err=%v", items, err)
	}
}
