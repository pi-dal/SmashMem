package importers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestPiImportPreservesLosslessRawEvidenceBeyond160StepsAnd4000Chars(t *testing.T) {
	ctx := context.Background()
	s := openImportersTestStore(t)
	tmp := t.TempDir()
	piDir := filepath.Join(tmp, "pi")
	if err := os.MkdirAll(piDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var rawLines bytes.Buffer
	writeJSONL := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		rawLines.Write(b)
		rawLines.WriteByte('\n')
	}

	writeJSONL(map[string]any{
		"type":      "session",
		"version":   3,
		"id":        "pi-lossless-210",
		"timestamp": "2026-12-28T01:00:00Z",
		"cwd":       "/Users/dev/SmashMem",
	})

	longMidBody := strings.Repeat("verifiable-segment-", 340) + "TAIL_6500_SENTINEL_INTACT"
	if len(longMidBody) <= 4000 {
		t.Fatalf("fixture setup: expected >4000 bytes, got %d", len(longMidBody))
	}
	longToolArg := strings.Repeat("a", 860) + "_LONG_ARG_900_SENTINEL"

	prevID := ""
	nextParent := func() any {
		if prevID == "" {
			return nil
		}
		return prevID
	}

	// Emit 210 turns (> 160 old cap), including a long >4000-byte turn at turn 105
	// and a >300-byte toolCall paired with an empty-stdout toolResult.
	for i := 1; i <= 208; i++ {
		id := fmt.Sprintf("m-%03d", i)
		role := "user"
		if i%2 == 0 {
			role = "assistant"
		}
		txt := fmt.Sprintf("turn-%03d-body", i)
		switch i {
		case 30:
			txt = "EARLY_TURN_30_SENTINEL_KEEP"
		case 105:
			txt = longMidBody
		case 208:
			txt = "FINAL_TURN_208_SENTINEL"
		}
		writeJSONL(map[string]any{
			"type":      "message",
			"id":        id,
			"parentId":  nextParent(),
			"timestamp": fmt.Sprintf("2026-12-28T01:%02d:%02dZ", (i/60)%60, i%60),
			"message": map[string]any{
				"role":    role,
				"content": []map[string]any{{"type": "text", "text": txt}},
			},
		})
		prevID = id
	}

	// Turn 209: toolCall with >300-byte args; Turn 210: empty-stdout toolResult (e.g. `go vet ./...`).
	writeJSONL(map[string]any{
		"type":      "message",
		"id":        "m-209",
		"parentId":  prevID,
		"timestamp": "2026-12-28T02:00:00Z",
		"message": map[string]any{
			"role": "assistant",
			"content": []map[string]any{{
				"type":      "toolCall",
				"id":        "tc-vet-empty",
				"name":      "bash",
				"arguments": map[string]any{"cmd": "go vet ./...", "flag": longToolArg},
			}},
		},
	})
	writeJSONL(map[string]any{
		"type":      "message",
		"id":        "m-210",
		"parentId":  "m-209",
		"timestamp": "2026-12-28T02:00:01Z",
		"message": map[string]any{
			"role":       "toolResult",
			"toolCallId": "tc-vet-empty",
			"toolName":   "bash",
			"isError":    false,
			"content":    []map[string]any{},
		},
	})

	expectedRaw := rawLines.Bytes()
	piFile := filepath.Join(piDir, "lossless-210.jsonl")
	if err := os.WriteFile(piFile, expectedRaw, 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := importers.NewManager(s, config.SourcesConfig{PiDir: piDir})
	rep, err := mgr.Import(ctx, "pi", 10)
	if err != nil || rep.Imported != 1 {
		t.Fatalf("Import failed: rep=%+v err=%v", rep, err)
	}

	th, arts, steps, err := s.ThreadDetail(ctx, "pi:pi-lossless-210")
	if err != nil {
		t.Fatalf("ThreadDetail: %v", err)
	}

	// 1. M0 source MUST hold the verbatim raw Pi JSONL bytes (inline or 64 KiB chunked) so raw evidence is independently verifiable.
	storedRaw, wd, err := s.PG().GetSourceBody(ctx, s.Scope(), th.SourceID)
	if err != nil {
		t.Fatalf("GetSourceBody: %v", err)
	}
	if wd {
		t.Fatalf("source %s unexpectedly withdrawn", th.SourceID)
	}
	if !bytes.Equal(storedRaw, expectedRaw) {
		t.Fatalf("M0 source bytes drifted from verbatim Pi JSONL (got %d bytes, want %d bytes)", len(storedRaw), len(expectedRaw))
	}

	// 2. Zero 160-step silent loss: all 210 artifacts must be preserved.
	if len(arts) != 210 || len(steps) != 210 {
		t.Fatalf("silent step loss: got len(arts)=%d len(steps)=%d, want 210", len(arts), len(steps))
	}

	hasEarly30 := false
	hasFull6500 := false
	hasLongArg := false
	var toolCallArtID, toolRetArtID string
	for _, a := range arts {
		if strings.Contains(a.Body, "EARLY_TURN_30_SENTINEL_KEEP") {
			hasEarly30 = true
		}
		if strings.HasSuffix(a.Body, "TAIL_6500_SENTINEL_INTACT") && len(a.Body) == len(longMidBody) {
			hasFull6500 = true
		}
		if a.Kind == "tool_call" && strings.Contains(a.Body, "LONG_ARG_900_SENTINEL") {
			hasLongArg = true
			toolCallArtID = a.ID
		}
		if a.Kind == "tool_return" {
			toolRetArtID = a.ID
		}
	}
	if !hasEarly30 {
		t.Fatalf("missing early turn 30 sentinel (dropped by turn cap)")
	}
	if !hasFull6500 {
		t.Fatalf("6500-byte turn was silently truncated at 4000 chars")
	}
	if !hasLongArg {
		t.Fatalf("900-byte toolCall argument was silently truncated")
	}
	if toolCallArtID == "" || toolRetArtID == "" {
		t.Fatalf("expected both tool_call (%q) and empty-stdout tool_return (%q) artifacts", toolCallArtID, toolRetArtID)
	}

	// 3. Empty-stdout toolResult MUST still be paired via pm_hg_fn_edges!
	var pairedRet string
	if err := s.DB().QueryRow(ctx, `SELECT return_id FROM pm_hg_fn_edges WHERE scope=$1 AND session_id=$2 AND call_id=$3`,
		s.Scope(), th.SessionID, toolCallArtID).Scan(&pairedRet); err != nil || pairedRet != toolRetArtID {
		t.Fatalf("empty-stdout toolResult not paired in pm_hg_fn_edges: got %q err=%v, want %q", pairedRet, err, toolRetArtID)
	}
}

func TestPiImportFiltersWakeupNoiseAndDuplicatesWhileIsolatingParallelSiblings(t *testing.T) {
	ctx := context.Background()
	s := openImportersTestStore(t)
	tmp := t.TempDir()
	piDir := filepath.Join(tmp, "pi")
	_ = os.MkdirAll(piDir, 0o755)

	lines := []string{
		`{"type":"session","version":3,"id":"pi-noise-sib","timestamp":"2026-12-28T03:00:00Z","cwd":"/Users/dev/SmashMem"}`,
		`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-12-28T03:00:01Z","message":{"role":"user","content":[{"type":"text","text":"Audit REPEATABLE READ gate on inventory-db"}]}}`,
		// Duplicate flush of u1 (same id)
		`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-12-28T03:00:01Z","message":{"role":"user","content":[{"type":"text","text":"Audit REPEATABLE READ gate on inventory-db"}]}}`,
		// Prompt cache warmer usage ping & extension custom state
		`{"type":"usage","id":"usg1","parentId":"u1","timestamp":"2026-12-28T03:05:00Z","kind":"cache_warm","provider":"anthropic","model":"claude","usage":{}}`,
		`{"type":"custom","id":"cst1","parentId":"usg1","timestamp":"2026-12-28T03:05:01Z","customType":"ext_internal_state","data":{"warm":true}}`,
		// Extension wakeup custom_message + OpenClaw/daemon HEARTBEAT wakeup cycle
		`{"type":"custom_message","id":"wk1","parentId":"cst1","timestamp":"2026-12-28T03:10:00Z","customType":"heartbeat_wake","content":"[WAKEUP] poll","display":false}`,
		`{"type":"message","id":"wk2","parentId":"wk1","timestamp":"2026-12-28T03:10:01Z","message":{"role":"user","content":[{"type":"text","text":"Read HEARTBEAT.md if it exists. If nothing needs attention, reply HEARTBEAT_OK."}]}}`,
		`{"type":"message","id":"wk3","parentId":"wk2","timestamp":"2026-12-28T03:10:02Z","message":{"role":"assistant","content":[{"type":"text","text":"HEARTBEAT_OK"}]}}`,
		// Excluded !! bashExecution
		`{"type":"message","id":"bx1","parentId":"wk3","timestamp":"2026-12-28T03:11:00Z","message":{"role":"bashExecution","command":"uptime","output":"up 4 days","exitCode":0,"excludeFromContext":true}}`,
		// Real assistant turn co-emitting two parallel toolCalls (tc_left and tc_right) in one invocation
		`{"type":"message","id":"a1","parentId":"bx1","timestamp":"2026-12-28T03:12:00Z","message":{"role":"assistant","content":[{"type":"text","text":"Checking WAL and unrelated slack webhook"},{"type":"toolCall","id":"tc_left","name":"check_wal","arguments":{"db":"inventory-db"}},{"type":"toolCall","id":"tc_right","name":"ping_slack","arguments":{"channel":"ops"}}]}}`,
		`{"type":"message","id":"tr_left","parentId":"a1","timestamp":"2026-12-28T03:12:02Z","message":{"role":"toolResult","toolCallId":"tc_left","toolName":"check_wal","content":[{"type":"text","text":"WAL active on inventory-db"}]}}`,
		// Duplicate toolResult event for tc_left
		`{"type":"message","id":"tr_left_dup","parentId":"tr_left","timestamp":"2026-12-28T03:12:02Z","message":{"role":"toolResult","toolCallId":"tc_left","toolName":"check_wal","content":[{"type":"text","text":"WAL active on inventory-db"}]}}`,
		`{"type":"message","id":"tr_right","parentId":"tr_left_dup","timestamp":"2026-12-28T03:12:03Z","message":{"role":"toolResult","toolCallId":"tc_right","toolName":"ping_slack","content":[{"type":"text","text":"SLACK_SIBLING_NOISE_200"}]}}`,
		`{"type":"message","id":"a2","parentId":"tr_right","timestamp":"2026-12-28T03:12:10Z","message":{"role":"assistant","content":[{"type":"text","text":"Verified inventory-db WAL is active under REPEATABLE READ."}]}}`,
	}
	piFile := filepath.Join(piDir, "noise-sib.jsonl")
	if err := os.WriteFile(piFile, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := importers.NewManager(s, config.SourcesConfig{PiDir: piDir})
	if rep, err := mgr.Import(ctx, "pi", 10); err != nil || rep.Imported != 1 {
		t.Fatalf("Import: rep=%+v err=%v", rep, err)
	}

	th, arts, steps, err := s.ThreadDetail(ctx, "pi:pi-noise-sib")
	if err != nil {
		t.Fatalf("ThreadDetail: %v", err)
	}

	// Expected kept artifacts: u1, a1_text, tc_left, tc_right, tr_left, tr_right, a2 = 7.
	for _, st := range steps {
		for _, forbidden := range []string{"HEARTBEAT_OK", "Read HEARTBEAT.md", "[WAKEUP]", "ext_internal_state", "up 4 days"} {
			if strings.Contains(st.Body, forbidden) {
				t.Fatalf("wakeup/excluded noise leaked into ingested steps: %+v", st)
			}
		}
	}
	if len(arts) != 7 {
		t.Fatalf("expected 7 deduplicated noise-free artifacts, got %d: %+v", len(arts), arts)
	}

	var trLeftID, trRightID string
	for _, a := range arts {
		if a.Kind == "tool_return" && strings.Contains(a.Body, "WAL active") {
			trLeftID = a.ID
		}
		if a.Kind == "tool_return" && strings.Contains(a.Body, "SLACK_SIBLING_NOISE_200") {
			trRightID = a.ID
		}
	}
	if trLeftID == "" || trRightID == "" {
		t.Fatalf("missing tool return artifacts: left=%q right=%q", trLeftID, trRightID)
	}

	// Backtrace from tr_left MUST recover u1 across rewiring AND isolate co-emitted parallel sibling tr_right!
	bt, err := s.PG().Backtrace(ctx, s.Scope(), th.SessionID, trLeftID, 64*1024)
	if err != nil {
		t.Fatalf("Backtrace(tr_left): %v", err)
	}
	var btBodies []string
	for _, a := range bt.Selected {
		if a.ID == trRightID || strings.Contains(a.Body, "SLACK_SIBLING_NOISE_200") {
			t.Fatalf("parallel sibling return tr_right leaked into Backtrace(tr_left): %+v", bt.Selected)
		}
		btBodies = append(btBodies, a.Body)
	}
	if !slices.ContainsFunc(btBodies, func(b string) bool { return strings.Contains(b, "Audit REPEATABLE READ gate") }) {
		t.Fatalf("Backtrace(tr_left) failed to traverse rewiring back to u1; got %v", btBodies)
	}
}

func TestPiImportCompactionCheckpointsAndTrueVisibleSet(t *testing.T) {
	ctx := context.Background()
	s := openImportersTestStore(t)
	tmp := t.TempDir()
	piDir := filepath.Join(tmp, "pi")
	_ = os.MkdirAll(piDir, 0o755)

	lines := []string{
		`{"type":"session","version":3,"id":"pi-ckpt-vis","timestamp":"2026-12-28T04:00:00Z","cwd":"/Users/dev/SmashMem"}`,
		// Ungrounded empty compaction at start must be ignored (not crash or write bogus checkpoint)
		`{"type":"compaction","id":"cp_ungrounded","parentId":null,"timestamp":"2026-12-28T04:00:00Z","summary":"   ","firstKeptEntryId":"","tokensBefore":0}`,
		`{"type":"message","id":"e1","parentId":"cp_ungrounded","timestamp":"2026-12-28T04:00:01Z","message":{"role":"user","content":[{"type":"text","text":"Restore cluster alpha-db"}]}}`,
		`{"type":"message","id":"e2","parentId":"e1","timestamp":"2026-12-28T04:00:02Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"tc_pre","name":"check_lag","arguments":{"db":"alpha-db"}}]}}`,
		`{"type":"message","id":"e3","parentId":"e2","timestamp":"2026-12-28T04:00:03Z","message":{"role":"toolResult","toolCallId":"tc_pre","toolName":"check_lag","content":[{"type":"text","text":"PRE_COMPACTION_LAG_7MS"}]}}`,
		// Kept region starts at e4 (firstKeptEntryId = "e4")
		`{"type":"message","id":"e4","parentId":"e3","timestamp":"2026-12-28T04:00:04Z","message":{"role":"user","content":[{"type":"text","text":"KEPT_ENTRY_E4_FREEZE_WRITES"}]}}`,
		`{"type":"message","id":"e5","parentId":"e4","timestamp":"2026-12-28T04:00:05Z","message":{"role":"assistant","content":[{"type":"text","text":"KEPT_ENTRY_E5_WRITES_FROZEN"}]}}`,
		// Grounded compaction checkpoint summarizing e1..e3 while keeping e4..e5
		`{"type":"compaction","id":"cp1","parentId":"e5","timestamp":"2026-12-28T04:00:06Z","summary":"Compacted summary: inspected alpha-db lag before freezing writes.","firstKeptEntryId":"e4","tokensBefore":64000}`,
		// 6 post-compaction turns (so total post-compaction active Vis exceeds old lastN(4) cap!)
		`{"type":"message","id":"e6","parentId":"cp1","timestamp":"2026-12-28T04:00:07Z","message":{"role":"user","content":[{"type":"text","text":"post-step-6"}]}}`,
		`{"type":"message","id":"e7","parentId":"e6","timestamp":"2026-12-28T04:00:08Z","message":{"role":"assistant","content":[{"type":"text","text":"post-step-7"}]}}`,
		`{"type":"message","id":"e8","parentId":"e7","timestamp":"2026-12-28T04:00:09Z","message":{"role":"user","content":[{"type":"text","text":"post-step-8"}]}}`,
		`{"type":"message","id":"e9","parentId":"e8","timestamp":"2026-12-28T04:00:10Z","message":{"role":"assistant","content":[{"type":"text","text":"post-step-9"}]}}`,
		`{"type":"message","id":"e10","parentId":"e9","timestamp":"2026-12-28T04:00:11Z","message":{"role":"user","content":[{"type":"text","text":"post-step-10"}]}}`,
		`{"type":"message","id":"e11","parentId":"e10","timestamp":"2026-12-28T04:00:12Z","message":{"role":"assistant","content":[{"type":"text","text":"FINAL_POST_COMPACTION_CUTOVER alpha-db"}]}}`,
	}
	piFile := filepath.Join(piDir, "ckpt-vis.jsonl")
	if err := os.WriteFile(piFile, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := importers.NewManager(s, config.SourcesConfig{PiDir: piDir})
	if rep, err := mgr.Import(ctx, "pi", 10); err != nil || rep.Imported != 1 {
		t.Fatalf("Import: rep=%+v err=%v", rep, err)
	}

	th, arts, err := s.GetThread(ctx, "pi:pi-ckpt-vis")
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}

	// 1. Exactly 1 grounded checkpoint must be recorded in pm_hg_checkpoints.
	var ckptCount int
	if err := s.DB().QueryRow(ctx, `SELECT COUNT(*) FROM pm_hg_checkpoints WHERE scope=$1 AND session_id=$2`,
		s.Scope(), th.SessionID).Scan(&ckptCount); err != nil {
		t.Fatal(err)
	}
	if ckptCount != 1 {
		t.Fatalf("pm_hg_checkpoints count = %d, want 1", ckptCount)
	}

	var preLagID, keptE4ID, cpArtID, finalArtID string
	for _, a := range arts {
		switch {
		case strings.Contains(a.Body, "PRE_COMPACTION_LAG_7MS"):
			preLagID = a.ID
		case strings.Contains(a.Body, "KEPT_ENTRY_E4_FREEZE_WRITES"):
			keptE4ID = a.ID
		case a.Kind == "checkpoint":
			cpArtID = a.ID
		case strings.Contains(a.Body, "FINAL_POST_COMPACTION_CUTOVER"):
			finalArtID = a.ID
		}
	}
	if preLagID == "" || keptE4ID == "" || cpArtID == "" || finalArtID == "" {
		t.Fatalf("missing expected artifacts: pre=%q kept=%q cp=%q final=%q", preLagID, keptE4ID, cpArtID, finalArtID)
	}

	// 2. Inspect true visible set Vis(m) of finalArtID's producing hyperedge:
	//    - MUST include cpArtID and keptE4ID (even though >4 steps earlier: no lastN(4) loss!)
	//    - MUST NOT directly include compacted preLagID (omitted from direct LLM context after compaction!)
	var finalEdgeID string
	if err := s.DB().QueryRow(ctx, `SELECT edge_id FROM pm_hg_out WHERE scope=$1 AND session_id=$2 AND artifact_id=$3`,
		s.Scope(), th.SessionID, finalArtID).Scan(&finalEdgeID); err != nil {
		t.Fatalf("find producing edge for finalArtID: %v", err)
	}
	visMap, err := s.PG().HyperedgeVis(ctx, s.Scope(), th.SessionID, []string{finalEdgeID})
	if err != nil {
		t.Fatal(err)
	}
	visIDs := visMap[finalEdgeID]
	// Also verify SQL view pm_hg_vis_effective agrees 100% with pgstore.HyperedgeVis.
	vrows, err := s.DB().Query(ctx, `SELECT artifact_id FROM pm_hg_vis_effective WHERE scope=$1 AND session_id=$2 AND edge_id=$3 ORDER BY artifact_id`,
		s.Scope(), th.SessionID, finalEdgeID)
	if err != nil {
		t.Fatal(err)
	}
	var sqlVisIDs []string
	for vrows.Next() {
		var vid string
		if err := vrows.Scan(&vid); err != nil {
			vrows.Close()
			t.Fatal(err)
		}
		sqlVisIDs = append(sqlVisIDs, vid)
	}
	vrows.Close()
	if !slices.Equal(visIDs, sqlVisIDs) {
		t.Fatalf("pm_hg_vis_effective mismatch: pgstore=%v sql=%v", visIDs, sqlVisIDs)
	}

	if !slices.Contains(visIDs, cpArtID) || !slices.Contains(visIDs, keptE4ID) {
		t.Fatalf("Vis(final) = %v; must contain both cpArtID (%s) and keptE4ID (%s) without lastN(4) truncation", visIDs, cpArtID, keptE4ID)
	}
	if slices.Contains(visIDs, preLagID) {
		t.Fatalf("Vis(final) = %v; compacted preLagID (%s) must not remain in direct post-compaction Vis(m)", visIDs, preLagID)
	}

	// 3. Backtrace from finalArtID MUST traverse cpArtID's verified SHA-256 checkpoint frontier back to preLagID!
	bt, err := s.PG().Backtrace(ctx, s.Scope(), th.SessionID, finalArtID, 64*1024)
	if err != nil {
		t.Fatalf("Backtrace(finalArtID): %v", err)
	}
	foundPre := false
	for _, a := range bt.Selected {
		if a.ID == preLagID {
			foundPre = true
			break
		}
	}
	if !foundPre {
		t.Fatalf("Backtrace(finalArtID) did not cross checkpoint to preLagID (%s); selected=%+v", preLagID, bt.Selected)
	}
}

func TestPiImportContextEditOmissionAndNestedCheckpointsSyncRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := openImportersTestStore(t)
	tmp := t.TempDir()
	piDir := filepath.Join(tmp, "pi")
	_ = os.MkdirAll(piDir, 0o755)

	lines := []string{
		`{"type":"session","version":3,"id":"pi-edit-2ckpt","timestamp":"2026-12-28T05:00:00Z","cwd":"/Users/dev/SmashMem"}`,
		`{"type":"message","id":"m1","parentId":null,"message":{"role":"user","content":[{"type":"text","text":"WAVE1_ROOT_GOAL deploy shard-9"}]}}`,
		`{"type":"message","id":"m2","parentId":"m1","message":{"role":"assistant","content":[{"type":"text","text":"WAVE1_ANSWER ready"}]}}`,
		`{"type":"compaction","id":"cp1","parentId":"m2","summary":"Wave 1 summary for shard-9.","firstKeptEntryId":"m2","tokensBefore":20000}`,
		`{"type":"message","id":"m3","parentId":"cp1","message":{"role":"user","content":[{"type":"text","text":"OBSOLETE_DRAFT_NOTE_TO_OMIT"}]}}`,
		`{"type":"message","id":"m4","parentId":"m3","message":{"role":"assistant","content":[{"type":"text","text":"WAVE2_KEPT_NOTE shard-9"}]}}`,
		// Append-only context_edit omitting m3 from future model context while keeping m3 in raw M0/E audit history
		`{"type":"context_edit","id":"ce1","parentId":"m4","targetId":"m3","replacement":null}`,
		`{"type":"compaction","id":"cp2","parentId":"ce1","summary":"Wave 2 summary for shard-9.","firstKeptEntryId":"m3","tokensBefore":40000}`,
		`{"type":"message","id":"m5","parentId":"cp2","message":{"role":"assistant","content":[{"type":"text","text":"POST_WAVE2_FINAL shard-9"}]}}`,
	}
	if err := os.WriteFile(filepath.Join(piDir, "edit-2ckpt.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := importers.NewManager(s, config.SourcesConfig{PiDir: piDir})
	if rep, err := mgr.Import(ctx, "pi", 10); err != nil || rep.Imported != 1 {
		t.Fatalf("Import: rep=%+v err=%v", rep, err)
	}

	th, arts, err := s.GetThread(ctx, "pi:pi-edit-2ckpt")
	if err != nil {
		t.Fatal(err)
	}

	var m1ID, m3ID, m5ID string
	for _, a := range arts {
		switch {
		case strings.Contains(a.Body, "WAVE1_ROOT_GOAL"):
			m1ID = a.ID
		case strings.Contains(a.Body, "OBSOLETE_DRAFT_NOTE_TO_OMIT"):
			m3ID = a.ID
		case strings.Contains(a.Body, "POST_WAVE2_FINAL"):
			m5ID = a.ID
		}
	}
	if m1ID == "" || m3ID == "" || m5ID == "" {
		t.Fatalf("raw M0/E history must still retain m1, m3, m5; got m1=%q m3=%q m5=%q", m1ID, m3ID, m5ID)
	}

	// Verify m3 was omitted from Vis(m5) by context_edit(replacement: null)
	var edge5 string
	if err := s.DB().QueryRow(ctx, `SELECT edge_id FROM pm_hg_out WHERE scope=$1 AND session_id=$2 AND artifact_id=$3`,
		s.Scope(), th.SessionID, m5ID).Scan(&edge5); err != nil {
		t.Fatal(err)
	}
	vis5Map, err := s.PG().HyperedgeVis(ctx, s.Scope(), th.SessionID, []string{edge5})
	if err != nil {
		t.Fatal(err)
	}
	vis5 := vis5Map[edge5]
	vrows, err := s.DB().Query(ctx, `SELECT artifact_id FROM pm_hg_vis_effective WHERE scope=$1 AND session_id=$2 AND edge_id=$3 ORDER BY artifact_id`,
		s.Scope(), th.SessionID, edge5)
	if err != nil {
		t.Fatal(err)
	}
	var sqlVis5 []string
	for vrows.Next() {
		var id string
		_ = vrows.Scan(&id)
		sqlVis5 = append(sqlVis5, id)
	}
	vrows.Close()
	if !slices.Equal(vis5, sqlVis5) {
		t.Fatalf("pm_hg_vis_effective mismatch on edge5: pgstore=%v sql=%v", vis5, sqlVis5)
	}
	if slices.Contains(vis5, m3ID) {
		t.Fatalf("context_edit(replacement:null) target m3 (%s) remained in Vis(m5): %v", m3ID, vis5)
	}

	// Verify 2-checkpoint nested Backtrace from m5 crosses cp2 -> cp1 -> m1!
	bt, err := s.PG().Backtrace(ctx, s.Scope(), th.SessionID, m5ID, 64*1024)
	if err != nil {
		t.Fatalf("2-wave Backtrace(m5): %v", err)
	}
	foundRoot := false
	for _, a := range bt.Selected {
		if a.ID == m1ID {
			foundRoot = true
			break
		}
	}
	if !foundRoot {
		t.Fatalf("2-wave Backtrace(m5) failed to cross cp2 -> cp1 -> m1 (%s); got %+v", m1ID, bt.Selected)
	}
}

func TestPiImportOversizedTsvectorChunkedProjectionsGiantImagesAndPartialRetry(t *testing.T) {
	ctx := context.Background()
	s := openImportersTestStore(t)
	tmp := t.TempDir()
	piDir := filepath.Join(tmp, "pi")
	if err := os.MkdirAll(piDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Build a >2.1 MB multi-token text output (185,000 unique tokens -> ~3.5 MB tsvector > 1,048,575-byte Postgres limit -> SQLSTATE 54000!)
	var bigDump strings.Builder
	bigDump.Grow(2_300_000)
	bigDump.WriteString("HEAD_CHUNK_ANCHOR_ALPHA ")
	for i := 0; i < 185000; i++ {
		fmt.Fprintf(&bigDump, " diagnostics_tok_%06d", i)
	}
	bigDump.WriteString(" TAIL_CHUNK_ANCHOR_OMEGA")
	hugeTextOutput := bigDump.String()

	// Build a ~2.2 MB base64 image payload (simulating full-res Retina screenshot toolResult in real Pi sessions).
	hugeBase64Image := strings.Repeat("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJ", 52000)

	var rawBuf bytes.Buffer
	writeLine := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		rawBuf.Write(b)
		rawBuf.WriteByte('\n')
	}

	writeLine(map[string]any{
		"type":      "session",
		"version":   3,
		"id":        "pi-huge-tsv-54000",
		"timestamp": "2026-12-28T12:00:00Z",
		"cwd":       "/Users/dev/SmashMem",
	})
	writeLine(map[string]any{
		"type":     "message",
		"id":       "h1",
		"parentId": nil,
		"message": map[string]any{
			"role": "user",
			"content": []map[string]any{
				{"type": "text", "text": "Capture retina screenshot and full 2MB diagnostics dump"},
				{"type": "image", "mimeType": "image/png", "data": hugeBase64Image},
			},
		},
	})
	writeLine(map[string]any{
		"type":     "message",
		"id":       "h2",
		"parentId": "h1",
		"message": map[string]any{
			"role": "assistant",
			"content": []map[string]any{
				{"type": "text", "text": "Capturing screenshot and running diagnostics dump"},
				{"type": "toolCall", "id": "tc_img", "name": "screenshot", "arguments": map[string]any{"window": "main"}},
				{"type": "toolCall", "id": "tc_dump", "name": "dump_logs", "arguments": map[string]any{"lines": 185000}},
			},
		},
	})
	// Image-only toolResult with 2.2 MB base64 image (must not be dropped, must pair with tc_img, must not overflow tsvector)
	writeLine(map[string]any{
		"type":     "message",
		"id":       "h3",
		"parentId": "h2",
		"message": map[string]any{
			"role":       "toolResult",
			"toolCallId": "tc_img",
			"toolName":   "screenshot",
			"isError":    false,
			"content": []map[string]any{
				{"type": "image", "mimeType": "image/png", "data": hugeBase64Image},
			},
		},
	})
	// 2.3 MB dense-token text toolResult (>3.5 MB tsvector -> triggers SQLSTATE 54000 without cross-projection chunking!)
	writeLine(map[string]any{
		"type":     "message",
		"id":       "h4",
		"parentId": "h3",
		"message": map[string]any{
			"role":       "toolResult",
			"toolCallId": "tc_dump",
			"toolName":   "dump_logs",
			"isError":    false,
			"content": []map[string]any{
				{"type": "text", "text": hugeTextOutput},
			},
		},
	})
	writeLine(map[string]any{
		"type":     "message",
		"id":       "h5",
		"parentId": "h4",
		"message": map[string]any{
			"role": "assistant",
			"content": []map[string]any{
				{"type": "text", "text": "POST_54000_FINAL_CONCLUSION: Both retina screenshot and 185k-token dump verified."},
			},
		},
	})

	expectedRaw := rawBuf.Bytes()
	piFile := filepath.Join(piDir, "huge-54000.jsonl")
	if err := os.WriteFile(piFile, expectedRaw, 0o644); err != nil {
		t.Fatal(err)
	}

	// Simulate an interrupted earlier attempt where PutSource + step 1 projection already committed before step 50 crashed,
	// proving that retrying Import recovers cleanly without duplicate-key failure or record loss!
	revSuffix := store.SHA256Hex(expectedRaw)[:8]
	srcID := "src-pi-pi-huge-tsv-54000"
	if err := s.PG().PutSource(ctx, s.Scope(), srcID, expectedRaw); err != nil {
		t.Fatal(err)
	}
	firstNL := bytes.IndexByte(expectedRaw, '\n')
	secondNL := firstNL + 1 + bytes.IndexByte(expectedRaw[firstNL+1:], '\n')
	if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
		ID:     fmt.Sprintf("proj-pi-huge-tsv-54000-%s-s0001-00", revSuffix),
		Source: srcID,
		Start:  firstNL + 1,
		End:    secondNL,
		Body:   `{"type":"message","id":"h1","message":{"role":"user"}}`,
	}); err != nil {
		t.Fatal(err)
	}

	mgr := importers.NewManager(s, config.SourcesConfig{PiDir: piDir})
	rep, err := mgr.Import(ctx, "pi", 10)
	if err != nil || rep.Imported != 1 || rep.Errors != 0 {
		t.Fatalf("Import failed on >1MB tsvector session: rep=%+v err=%v", rep, err)
	}

	th, arts, steps, err := s.ThreadDetail(ctx, "pi:pi-huge-tsv-54000")
	if err != nil {
		t.Fatalf("ThreadDetail: %v", err)
	}

	// 1. Verbatim raw JSONL bytes MUST be preserved (content-addressed chunked when >=64 KiB, with pm_sources.body IS NULL).
	storedRaw, wd, err := s.PG().GetSourceBody(ctx, s.Scope(), th.SourceID)
	if err != nil || wd {
		t.Fatalf("GetSourceBody: wd=%v err=%v", wd, err)
	}
	if !bytes.Equal(storedRaw, expectedRaw) {
		t.Fatalf("pm_sources raw JSONL altered (got %d bytes, want %d bytes)", len(storedRaw), len(expectedRaw))
	}
	var storageMode string
	var bodyIsNull bool
	if err := s.DB().QueryRow(ctx, `SELECT storage_mode, body IS NULL FROM pm_sources WHERE scope=$1 AND source_id=$2`, s.Scope(), th.SourceID).Scan(&storageMode, &bodyIsNull); err != nil {
		t.Fatal(err)
	}
	if storageMode != "chunked" || !bodyIsNull {
		t.Fatalf("expected >1MB source stored chunked with body IS NULL, got mode=%q bodyIsNull=%v", storageMode, bodyIsNull)
	}

	// 2. Zero silent record drop: all 7 logical artifacts (h1 user, h2 text, tc_img, tc_dump, h3 img return, h4 dump return, h5 final) must exist
	// and both tc_img and tc_dump must be paired in pm_hg_fn_edges!
	if len(arts) != 7 || len(steps) != 7 {
		t.Fatalf("expected 7 preserved artifacts without dropping huge/image records, got arts=%d steps=%d", len(arts), len(steps))
	}
	var fnCount int
	if err := s.DB().QueryRow(ctx, `SELECT COUNT(*) FROM pm_hg_fn_edges WHERE scope=$1 AND session_id=$2`, s.Scope(), th.SessionID).Scan(&fnCount); err != nil {
		t.Fatal(err)
	}
	if fnCount != 2 {
		t.Fatalf("expected both image toolResult and 2.3MB text toolResult paired in pm_hg_fn_edges, got %d", fnCount)
	}

	// 3. Every projection (including all cross-projection chunks) must re-prove with pm_projection_reason IS NULL!
	var badProjs, totalProjs int
	if err := s.DB().QueryRow(ctx, `
		SELECT COUNT(*), COUNT(*) FILTER (WHERE pm_projection_reason($1, projection_id) IS NOT NULL)
		FROM pm_projections WHERE scope=$1 AND source_id=$2`,
		s.Scope(), th.SourceID).Scan(&totalProjs, &badProjs); err != nil {
		t.Fatal(err)
	}
	if badProjs != 0 || totalProjs <= 7 {
		t.Fatalf("expected >7 chunked verified projections with 0 bad reasons, got total=%d bad=%d", totalProjs, badProjs)
	}

	// 4. Cross-projection chunking must index BOTH the head AND the 2.3MB tail in SearchProjectionsFTS!
	for _, anchorTok := range []string{"HEAD_CHUNK_ANCHOR_ALPHA", "TAIL_CHUNK_ANCHOR_OMEGA"} {
		page, err := s.PG().SearchProjectionsFTS(ctx, s.Scope(), anchorTok, 5, "")
		if err != nil || len(page.Hits) == 0 {
			t.Fatalf("SearchProjectionsFTS(%q) missed chunked large return: hits=%d err=%v", anchorTok, len(page.Hits), err)
		}
	}
}

func TestPiImportChunkedProjectionsUseAuthenticByteSpansAndPreserveUIRoles(t *testing.T) {
	ctx := context.Background()
	s := openImportersTestStore(t)
	tmp := t.TempDir()
	piDir := filepath.Join(tmp, "pi")
	if err := os.MkdirAll(piDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1.5 MB base64 image payload front-loaded before text blocks in the same JSONL turn.
	frontBase64Img := strings.Repeat("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJ", 35000)

	// Escaped multi-line + quoted + CJK text (~190 KB): JSON escapes (\n, \", \t) mean cleanText != raw bytes,
	// so child chunks MUST reference the true whole-record span [pStart, pEnd) with an explicit extracted-fragment marker
	// rather than fabricating proportional byte offsets that point into frontBase64Img!
	var escapedBuilder strings.Builder
	escapedBuilder.WriteString("ESCAPED_FRAGMENT_HEAD_MARKER\n")
	for i := 0; i < 3200; i++ {
		fmt.Fprintf(&escapedBuilder, "line_%04d\t\"quoted_cfg_%04d\" — 多行转义中文校验\n", i, i)
	}
	escapedBuilder.WriteString("ESCAPED_FRAGMENT_TAIL_MARKER")
	escapedMultilineText := escapedBuilder.String()

	// Unescaped single-line UTF-8 text (~220 KB, including unescaped UTF-8 CJK): appears verbatim inside raw JSONL bytes
	// AFTER frontBase64Img, so child chunks MUST slice exact verbatim UTF-8 byte ranges [cStart, cEnd) in pm_sources.body!
	var verbatimBuilder strings.Builder
	verbatimBuilder.WriteString("VERBATIM_UTF8_SLICE_HEAD ")
	for i := 0; i < 5500; i++ {
		fmt.Fprintf(&verbatimBuilder, "raw_segment_中文切片_%04d ", i)
	}
	verbatimBuilder.WriteString("VERBATIM_UTF8_SLICE_TAIL")
	unescapedUTF8Text := verbatimBuilder.String()

	// Large compaction checkpoint summary (~120 KB with newlines) to verify system checkpoint role & chunking.
	var ckptBuilder strings.Builder
	ckptBuilder.WriteString("CHECKPOINT_SUMMARY_HEAD\n")
	for i := 0; i < 2400; i++ {
		fmt.Fprintf(&ckptBuilder, "ckpt_fact_%04d: preserved invariant across compaction\n", i)
	}
	ckptBuilder.WriteString("CHECKPOINT_SUMMARY_TAIL")
	largeCheckpointSummary := ckptBuilder.String()

	var rawBuf bytes.Buffer
	writeLine := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		rawBuf.Write(b)
		rawBuf.WriteByte('\n')
	}

	writeLine(map[string]any{
		"type":      "session",
		"version":   3,
		"id":        "pi-authentic-child-spans",
		"timestamp": "2026-12-28T15:00:00Z",
		"cwd":       "/Users/dev/SmashMem",
	})
	// Step 1 (odd): normal user turn -> role "user"
	writeLine(map[string]any{
		"type":     "message",
		"id":       "m1",
		"parentId": nil,
		"message": map[string]any{
			"role": "user",
			"content": []map[string]any{
				{"type": "text", "text": "Inspect layout and verify byte spans"},
			},
		},
	})
	// Step 2 (even): assistant + co-emitted toolCall -> roles "assistant", "tool_call"
	writeLine(map[string]any{
		"type":     "message",
		"id":       "m2",
		"parentId": "m1",
		"message": map[string]any{
			"role": "assistant",
			"content": []map[string]any{
				{"type": "text", "text": "Running UI inspection tool now"},
				{"type": "toolCall", "id": "tc_ui_1", "name": "inspect_ui", "arguments": map[string]any{"target": "timeline"}},
			},
		},
	})
	// Step 3 (odd): toolResult -> role "tool_return" (shifts parity so next turn is EVEN step 4!)
	writeLine(map[string]any{
		"type":     "message",
		"id":       "m3",
		"parentId": "m2",
		"message": map[string]any{
			"role":       "toolResult",
			"toolCallId": "tc_ui_1",
			"toolName":   "inspect_ui",
			"isError":    false,
			"content": []map[string]any{
				{"type": "text", "text": "timeline ok"},
			},
		},
	})
	// Step 4 (EVEN step!): oversized user message with front-loaded 1.5MB image + 190KB escaped multi-line CJK text.
	// Parity trap: step%2 == 0 would wrongly guess "assistant" if root projection lost user role!
	writeLine(map[string]any{
		"type":     "message",
		"id":       "m4",
		"parentId": "m3",
		"message": map[string]any{
			"role": "user",
			"content": []map[string]any{
				{"type": "image", "mimeType": "image/png", "data": frontBase64Img},
				{"type": "text", "text": escapedMultilineText},
			},
		},
	})
	// Step 5 (odd): oversized compaction checkpoint -> role "system"
	writeLine(map[string]any{
		"type":             "compaction",
		"id":               "m5",
		"parentId":         "m4",
		"firstKeptEntryId": "m4",
		"tokensBefore":     128000,
		"summary":          largeCheckpointSummary,
	})
	// Step 6 (EVEN step!): custom_message user note with >100KB escaped text -> role "user"
	writeLine(map[string]any{
		"type":       "custom_message",
		"id":         "m6",
		"parentId":   "m5",
		"customType": "user_annotation",
		"content":    "USER_CUSTOM_NOTE_HEAD\n" + strings.Repeat("custom_note_line with \"quotes\"\n", 3600),
	})
	// Step 7 (ODD step!): oversized assistant message with front-loaded 1.5MB image + 220KB unescaped verbatim UTF-8 text.
	// Parity trap: step%2 == 1 would wrongly guess "user" if root projection lost assistant role!
	writeLine(map[string]any{
		"type":     "message",
		"id":       "m7",
		"parentId": "m6",
		"message": map[string]any{
			"role": "assistant",
			"content": []map[string]any{
				{"type": "image", "mimeType": "image/png", "data": frontBase64Img},
				{"type": "text", "text": unescapedUTF8Text},
			},
		},
	})

	expectedRaw := rawBuf.Bytes()
	if err := os.WriteFile(filepath.Join(piDir, "authentic-spans.jsonl"), expectedRaw, 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := importers.NewManager(s, config.SourcesConfig{PiDir: piDir})
	rep, err := mgr.Import(ctx, "pi", 10)
	if err != nil || rep.Imported != 1 || rep.Errors != 0 {
		t.Fatalf("Import failed: rep=%+v err=%v", rep, err)
	}

	th, _, steps, err := s.ThreadDetail(ctx, "pi:pi-authentic-child-spans")
	if err != nil {
		t.Fatalf("ThreadDetail: %v", err)
	}

	// 1. UI Role Inference & Root Span Check across parity-shifted normal, tool, checkpoint, custom_message, and oversized image+text turns.
	wantRoles := []string{"user", "assistant", "tool_call", "tool_return", "user", "system", "user", "assistant"}
	if len(steps) != len(wantRoles) {
		t.Fatalf("steps len = %d, want %d", len(steps), len(wantRoles))
	}
	for i, wantRole := range wantRoles {
		st := steps[i]
		if st.Role != wantRole {
			t.Fatalf("step[%d] (Step=%d Kind=%s ID=%s) Role = %q, want %q", i, st.Step, st.Kind, st.ID, st.Role, wantRole)
		}
		if st.ByteStart < 0 || st.ByteEnd <= st.ByteStart || st.ByteEnd > len(expectedRaw) {
			t.Fatalf("step[%d] invalid byte bounds %d..%d", i, st.ByteStart, st.ByteEnd)
		}
		rawRec := bytes.TrimSpace(expectedRaw[st.ByteStart:st.ByteEnd])
		if len(rawRec) == 0 || rawRec[0] != '{' || rawRec[len(rawRec)-1] != '}' {
			t.Fatalf("step[%d] root span %d..%d does not frame a complete JSON object", i, st.ByteStart, st.ByteEnd)
		}
	}

	// 2. Verify EVERY projection in pm_projections: zero fabricated sub-ranges!
	type projRow struct {
		id       string
		parentID string
		start    int
		end      int
		body     string
		reason   *string
	}
	rows, err := s.DB().Query(ctx, `
		SELECT projection_id, COALESCE(parent_projection_id, ''), byte_start, byte_end, body,
		       pm_projection_reason($1, projection_id)
		FROM pm_projections_effective
		WHERE scope=$1 AND source_id=$2
		ORDER BY projection_id ASC`, s.Scope(), th.SourceID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	allProjs := map[string]projRow{}
	var order []string
	for rows.Next() {
		var r projRow
		if err := rows.Scan(&r.id, &r.parentID, &r.start, &r.end, &r.body, &r.reason); err != nil {
			t.Fatal(err)
		}
		if r.reason != nil {
			t.Fatalf("projection %s failed pm_projection_reason: %s", r.id, *r.reason)
		}
		allProjs[r.id] = r
		order = append(order, r.id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	verbatimSliceChildren := 0
	wholeSpanFragmentChildren := 0
	for _, id := range order {
		r := allProjs[id]
		if r.parentID == "" {
			continue
		}
		parent, ok := allProjs[r.parentID]
		if !ok {
			t.Fatalf("child projection %s missing parent %s", r.id, r.parentID)
		}
		if r.start < parent.start || r.end > parent.end || r.end <= r.start {
			t.Fatalf("child projection %s bounds %d..%d outside parent %d..%d", r.id, r.start, r.end, parent.start, parent.end)
		}
		rawSliceStr := string(expectedRaw[r.start:r.end])
		isSubRange := r.start != parent.start || r.end != parent.end
		if isSubRange {
			// Sub-range child MUST be an exact byte-for-byte UTF-8 slice of pm_sources.body!
			if rawSliceStr != r.body {
				previewRaw := rawSliceStr
				if len(previewRaw) > 80 {
					previewRaw = previewRaw[:80]
				}
				previewBody := r.body
				if len(previewBody) > 80 {
					previewBody = previewBody[:80]
				}
				t.Fatalf("child projection %s fabricated sub-range %d..%d (parent %d..%d): raw=%q != body=%q",
					r.id, r.start, r.end, parent.start, parent.end, previewRaw, previewBody)
			}
			verbatimSliceChildren++
		} else {
			// Whole-span child (when escapes/images prevent 1:1 raw sub-slice) MUST pin exact [parent.start, parent.end)
			// and explicitly declare itself an extracted fragment of that whole span!
			if rawSliceStr != r.body && !strings.HasPrefix(r.body, "[extracted_fragment ") {
				t.Fatalf("whole-span child projection %s (%d..%d) missing explicit [extracted_fragment ...] marker: %q",
					r.id, r.start, r.end, r.body[:min(80, len(r.body))])
			}
			wholeSpanFragmentChildren++
		}
	}

	if verbatimSliceChildren < 2 {
		t.Fatalf("expected >=2 verbatim raw UTF-8 sub-slice child projections for unescaped 220KB UTF-8 turn, got %d", verbatimSliceChildren)
	}
	if wholeSpanFragmentChildren < 2 {
		t.Fatalf("expected >=2 whole-span [extracted_fragment ...] child projections for JSON-escaped+image turns, got %d", wholeSpanFragmentChildren)
	}

	// 3. FTS search must find tail tokens from BOTH verbatim-sliced and whole-span extracted-fragment child projections!
	for _, tok := range []string{"ESCAPED_FRAGMENT_TAIL_MARKER", "VERBATIM_UTF8_SLICE_TAIL", "CHECKPOINT_SUMMARY_TAIL"} {
		page, err := s.PG().SearchProjectionsFTS(ctx, s.Scope(), tok, 5, "")
		if err != nil || len(page.Hits) == 0 {
			t.Fatalf("SearchProjectionsFTS(%q) failed to find chunked token: hits=%d err=%v", tok, len(page.Hits), err)
		}
	}
}
