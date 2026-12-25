package importers_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/klauspost/compress/zstd"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/store"
	_ "modernc.org/sqlite"
)

func openImportersTestStore(t *testing.T) *store.Store {
	t.Helper()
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
	s := store.New(pool, "imp-correctness")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return s
}

// Reproduces Bug #1 (append skipped across all 4 sources + UpsertThread stale session_id)
// and Bug #5 (tool_call / tool_return fn_edge pairing & Backtrace).
func TestCorrectnessBug1AppendAllFourSourcesAndBug5FnEdgePairing(t *testing.T) {
	ctx := context.Background()
	s := openImportersTestStore(t)

	tmp := t.TempDir()
	piDir := filepath.Join(tmp, "pi")
	codexDir := filepath.Join(tmp, "codex")
	claudeDir := filepath.Join(tmp, "claude")
	agyDir := filepath.Join(tmp, "agy")
	for _, d := range []string{piDir, codexDir, claudeDir, agyDir} {
		_ = os.MkdirAll(d, 0o755)
	}

	// --- Initial 4 fixtures ---
	piFile := filepath.Join(piDir, "s1.jsonl")
	piV1 := `{"type":"session","id":"pi-append-1","timestamp":"2026-12-24T01:00:00Z","cwd":"/dev/p"}
{"type":"message","id":"m1","message":{"role":"user","content":[{"type":"text","text":"initial user turn"}]}}
{"type":"message","id":"m2","message":{"role":"assistant","content":[{"type":"toolCall","id":"call-1","name":"bash","arguments":{"cmd":"echo hi"}}]}}
{"type":"message","id":"m3","message":{"role":"toolResult","toolCallId":"call-1","content":[{"type":"text","text":"hi"}]}}
`
	_ = os.WriteFile(piFile, []byte(piV1), 0o644)

	writeZst := func(path, content string) {
		enc, _ := zstd.NewWriter(nil)
		defer enc.Close()
		_ = os.WriteFile(path, enc.EncodeAll([]byte(content), nil), 0o644)
	}
	codexFile := filepath.Join(codexDir, "rollout-1.jsonl.zst")
	codexV1 := `{"timestamp":"2026-12-24T01:00:00Z","type":"session_meta","payload":{"session_id":"codex-append-1","cwd":"/dev/c"}}
{"timestamp":"2026-12-24T01:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"codex v1"}]}}
`
	writeZst(codexFile, codexV1)

	claudeFile := filepath.Join(claudeDir, "cc-1.jsonl")
	claudeV1 := `{"type":"user","sessionId":"cc-append-1","cwd":"/dev/cc","message":{"role":"user","content":[{"type":"text","text":"claude v1"}]}}
`
	_ = os.WriteFile(claudeFile, []byte(claudeV1), 0o644)

	agyDBPath := filepath.Join(agyDir, "conversation_summaries.db")
	agyDB, err := sql.Open("sqlite", agyDBPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = agyDB.Exec(`
		CREATE TABLE conversation_summaries (conversation_id TEXT PRIMARY KEY, title TEXT, preview TEXT, step_count INT, last_modified_time TEXT, workspace_uris TEXT, project_id TEXT, agent_name TEXT);
		CREATE TABLE conversations_fts (conversation_id TEXT, chunk_index INT, user_body TEXT, agent_body TEXT, user_step_byte_offsets BLOB, agent_step_byte_offsets BLOB);
		INSERT INTO conversation_summaries VALUES ('agy-append-1', 'Agy V1', '', 2, '2026-12-24 01:00:00+00:00', '["file:///dev/a"]', '', 'agy');
		INSERT INTO conversations_fts VALUES ('agy-append-1', 0, 'agy turn 1', 'agy reply 1', '[[0,0]]', '[[1,0]]');
	`)
	if err != nil {
		t.Fatal(err)
	}
	agyDB.Close()

	mgr := importers.NewManager(s, config.SourcesConfig{PiDir: piDir, CodexDir: codexDir, ClaudeDir: claudeDir, AgyDir: agyDir})
	rep1, err := mgr.Import(ctx, "all", 10)
	if err != nil || rep1.Imported != 4 {
		t.Fatalf("initial import: rep=%+v err=%v", rep1, err)
	}

	// Verify Bug #5: pm_hg_fn_edges MUST have the paired call-1 -> toolResult row and Backtrace from return finds call!
	var fnCount int
	if err := s.DB().QueryRow(ctx, `SELECT COUNT(*) FROM pm_hg_fn_edges WHERE scope=$1`, s.Scope()).Scan(&fnCount); err != nil {
		t.Fatal(err)
	}
	if fnCount < 1 {
		t.Fatalf("Bug #5: expected >=1 pm_hg_fn_edges row for paired tool call/return, got %d", fnCount)
	}
	thPi, artsPi, err := s.GetThread(ctx, "pi:pi-append-1")
	if err != nil {
		t.Fatal(err)
	}
	var retArtID, callArtID string
	for _, a := range artsPi {
		if a.Kind == "tool_call" {
			callArtID = a.ID
		}
		if a.Kind == "tool_return" {
			retArtID = a.ID
		}
	}
	var pairedCallID string
	if err := s.DB().QueryRow(ctx, `SELECT call_id FROM pm_hg_fn_edges WHERE scope=$1 AND session_id=$2 AND return_id=$3`, s.Scope(), thPi.SessionID, retArtID).Scan(&pairedCallID); err != nil {
		t.Fatalf("Bug #5: pm_hg_fn_edges missing pairing for return %s: %v", retArtID, err)
	}
	if pairedCallID != callArtID {
		t.Fatalf("Bug #5: pm_hg_fn_edges paired %s, want %s", pairedCallID, callArtID)
	}
	bt, err := s.PG().Backtrace(ctx, s.Scope(), thPi.SessionID, retArtID, 64*1024)
	if err != nil {
		t.Fatalf("Bug #5: Backtrace from tool_return failed: %v", err)
	}
	if bt.ProducingEdgeID == "" || len(bt.Selected) == 0 {
		t.Fatalf("Bug #5: Backtrace from return %s returned empty trace: %+v", retArtID, bt)
	}

	// --- Now APPEND a new message to ALL 4 sources (with advanced mtime) ---
	future := time.Now().Add(2 * time.Second)
	_ = os.WriteFile(piFile, []byte(piV1+`{"type":"message","id":"m4","message":{"role":"assistant","content":[{"type":"text","text":"pi appended turn 4"}]}}`+"\n"), 0o644)
	_ = os.Chtimes(piFile, future, future)

	writeZst(codexFile, codexV1+`{"timestamp":"2026-12-24T01:05:00Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"codex appended turn 2"}]}}`+"\n")
	_ = os.Chtimes(codexFile, future, future)

	_ = os.WriteFile(claudeFile, []byte(claudeV1+`{"type":"assistant","sessionId":"cc-append-1","message":{"role":"assistant","content":[{"type":"text","text":"claude appended turn 2"}]}}`+"\n"), 0o644)
	_ = os.Chtimes(claudeFile, future, future)

	agyDB, _ = sql.Open("sqlite", agyDBPath)
	_, err = agyDB.Exec(`
		UPDATE conversation_summaries SET step_count=4, last_modified_time='2026-12-24 02:00:00+00:00' WHERE conversation_id='agy-append-1';
		INSERT INTO conversations_fts VALUES ('agy-append-1', 1, 'agy turn 2', 'agy appended reply 2', '[[2,0]]', '[[3,0]]');
	`)
	if err != nil {
		t.Fatal(err)
	}
	agyDB.Close()

	rep2, err := mgr.Import(ctx, "all", 10)
	if err != nil {
		t.Fatalf("append import: %v", err)
	}
	if rep2.Imported != 4 {
		t.Fatalf("Bug #1: expected all 4 appended sources re-imported, got %+v", rep2)
	}

	// Verify GetThreadSteps returns the NEW appended text for ALL 4 sources (catches UpsertThread stale session_id!)
	wantNeedle := map[string]string{
		"pi:pi-append-1":       "pi appended turn 4",
		"codex:codex-append-1": "codex appended turn 2",
		"claude:cc-append-1":   "claude appended turn 2",
		"agy:agy-append-1":     "agy appended reply 2",
	}
	for tid, needle := range wantNeedle {
		_, steps, err := s.GetThreadSteps(ctx, tid)
		if err != nil {
			t.Fatalf("GetThreadSteps %s: %v", tid, err)
		}
		joined := ""
		for _, st := range steps {
			joined += st.Body + "\n"
		}
		if !strings.Contains(joined, needle) {
			t.Fatalf("Bug #1: thread %s missing appended text %q; got %q", tid, needle, joined)
		}
	}

	// Unchanged re-run must skip all 4
	rep3, err := mgr.Import(ctx, "all", 10)
	if err != nil || rep3.Imported != 0 || rep3.Skipped != 4 {
		t.Fatalf("expected 0 imported / 4 skipped on unchanged re-run, got %+v err=%v", rep3, err)
	}
}

// Reproduces Bug #4a: re-ingesting a withdrawn session must NOT reset withdrawn=false.
func TestCorrectnessBug4WithdrawnSourceNotResurrected(t *testing.T) {
	ctx := context.Background()
	s := openImportersTestStore(t)
	tmp := t.TempDir()
	piDir := filepath.Join(tmp, "pi")
	_ = os.MkdirAll(piDir, 0o755)
	piFile := filepath.Join(piDir, "w1.jsonl")
	_ = os.WriteFile(piFile, []byte(`{"type":"session","id":"pi-wd-1","cwd":"/dev/w"}
{"type":"message","id":"m1","message":{"role":"user","content":[{"type":"text","text":"secret withdrawn info"}]}}
`), 0o644)

	mgr := importers.NewManager(s, config.SourcesConfig{PiDir: piDir})
	if _, err := mgr.Import(ctx, "pi", 10); err != nil {
		t.Fatal(err)
	}
	th, arts, err := s.GetThread(ctx, "pi:pi-wd-1")
	if err != nil || len(arts) == 0 {
		t.Fatalf("GetThread: %v", err)
	}
	m, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-wd-src", Title: "Secret", Body: "derived from pi-wd-1", ProjectionID: arts[0].ProjectionID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PG().WithdrawSource(ctx, s.Scope(), th.SourceID); err != nil {
		t.Fatal(err)
	}

	// Now modify the file and re-import: must NOT resurrect the withdrawn source!
	future := time.Now().Add(2 * time.Second)
	_ = os.WriteFile(piFile, []byte(`{"type":"session","id":"pi-wd-1","cwd":"/dev/w"}
{"type":"message","id":"m1","message":{"role":"user","content":[{"type":"text","text":"secret withdrawn info"}]}}
{"type":"message","id":"m2","message":{"role":"assistant","content":[{"type":"text","text":"extra turn"}]}}
`), 0o644)
	_ = os.Chtimes(piFile, future, future)
	_, _ = mgr.Import(ctx, "pi", 10)

	del, err := s.ReadDelivery(ctx, []string{m.Doc})
	if err != nil {
		t.Fatal(err)
	}
	if len(del.Closure.Nodes) != 0 || len(del.Withheld) != 1 {
		t.Fatalf("Bug #4a: withdrawn source was resurrected on re-ingest! del=%+v", del)
	}
}

// Reproduces Bug #6: nested subdirectory watcher + limit=1 batch draining older sessions.
func TestCorrectnessBug6BatchDrainAndNestedWatcher(t *testing.T) {
	ctx := context.Background()
	s := openImportersTestStore(t)
	tmp := t.TempDir()
	piDir := filepath.Join(tmp, "pi")
	nested := filepath.Join(piDir, "sub1", "sub2")
	_ = os.MkdirAll(nested, 0o755)

	fOld := filepath.Join(nested, "old.jsonl")
	fNew := filepath.Join(nested, "new.jsonl")
	_ = os.WriteFile(fOld, []byte(`{"type":"session","id":"pi-old","cwd":"/dev"}`+"\n"+`{"type":"message","id":"m1","message":{"role":"user","content":[{"type":"text","text":"older session"}]}}`+"\n"), 0o644)
	older := time.Now().Add(-10 * time.Minute)
	_ = os.Chtimes(fOld, older, older)
	_ = os.WriteFile(fNew, []byte(`{"type":"session","id":"pi-new","cwd":"/dev"}`+"\n"+`{"type":"message","id":"m1","message":{"role":"user","content":[{"type":"text","text":"newer session"}]}}`+"\n"), 0o644)

	mgr := importers.NewManager(s, config.SourcesConfig{PiDir: piDir})
	// Batch 1 with limit=1 imports newest
	rep1, err := mgr.Import(ctx, "pi", 1)
	if err != nil || rep1.Imported != 1 {
		t.Fatalf("batch 1: %+v err=%v", rep1, err)
	}
	// Batch 2 with limit=1 MUST drain the older session instead of stopping at newest!
	rep2, err := mgr.Import(ctx, "pi", 1)
	if err != nil || rep2.Imported != 1 {
		t.Fatalf("Bug #6: batch 2 with limit=1 failed to drain older session: %+v err=%v", rep2, err)
	}

	// Watcher must observe files created in existing 2-level nested subdirectory
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := mgr.StartWatcher(watchCtx); err != nil {
		t.Fatalf("StartWatcher: %v", err)
	}
	defer mgr.StopWatcher()

	fSub := filepath.Join(nested, "live-nested.jsonl")
	_ = os.WriteFile(fSub, []byte(`{"type":"session","id":"pi-live-nested","cwd":"/dev"}`+"\n"+`{"type":"message","id":"m1","message":{"role":"user","content":[{"type":"text","text":"nested live event"}]}}`+"\n"), 0o644)

	deadline := time.Now().Add(6 * time.Second)
	found := false
	for time.Now().Before(deadline) {
		if _, _, err := s.GetThread(ctx, "pi:pi-live-nested"); err == nil {
			found = true
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !found {
		t.Fatalf("Bug #6: watcher missed new file created inside nested 2-level subdirectory")
	}
}
