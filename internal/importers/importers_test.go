package importers_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/klauspost/compress/zstd"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/store"
	_ "modernc.org/sqlite"
)

func TestAllFourSessionAdaptersAndIncrementalDedup(t *testing.T) {
	srv, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srv.Stop)

	ctx := context.Background()
	pool, cleanup, err := srv.Schema(ctx)
	if err != nil {
		t.Fatalf("pgtest.Schema: %v", err)
	}
	t.Cleanup(cleanup)

	s := store.New(pool, "imp-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	tmp := t.TempDir()
	piDir := filepath.Join(tmp, "pi")
	codexDir := filepath.Join(tmp, "codex")
	claudeDir := filepath.Join(tmp, "claude")
	agyDir := filepath.Join(tmp, "agy")
	for _, d := range []string{piDir, codexDir, claudeDir, agyDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Pi JSONL fixture
	piFile := filepath.Join(piDir, "2026-12-24_pi-01.jsonl")
	piBody := `{"type":"session","id":"pi-sess-1","timestamp":"2026-12-24T01:00:00Z","cwd":"/Users/dev/SmashMem"}
{"type":"message","id":"m1","message":{"role":"user","content":[{"type":"text","text":"Build SmashMem 3-layer graph"}]}}
{"type":"message","id":"m2","message":{"role":"assistant","content":[{"type":"text","text":"Running pgstore tests"},{"type":"toolCall","id":"tc1","name":"bash","arguments":{"cmd":"go test ./..."}}]}}
{"type":"message","id":"m3","message":{"role":"toolResult","toolCallId":"tc1","content":[{"type":"text","text":"PASS ok"}]}}
`
	if err := os.WriteFile(piFile, []byte(piBody), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Codex zstd-compressed JSONL fixture (.jsonl.zst)
	codexZst := filepath.Join(codexDir, "rollout-2026-12-24.jsonl.zst")
	codexRaw := `{"timestamp":"2026-12-24T02:00:00Z","type":"session_meta","payload":{"session_id":"codex-sess-1","cwd":"/Users/dev/SMASH"}}
{"timestamp":"2026-12-24T02:00:05Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Verify closure gate W*"}]}}
{"timestamp":"2026-12-24T02:00:09Z","type":"response_item","payload":{"type":"function_call","call_id":"fc1","name":"run_eval","arguments":"{\"target\":\"pgstore\"}"}}
{"timestamp":"2026-12-24T02:00:12Z","type":"response_item","payload":{"type":"function_call_output","call_id":"fc1","output":"0 leaks / 34 cells"}}
`
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codexZst, enc.EncodeAll([]byte(codexRaw), nil), 0o644); err != nil {
		t.Fatal(err)
	}
	enc.Close()

	// 3. Claude Code JSONL fixture
	claudeProj := filepath.Join(claudeDir, "-Users-dev-SmashMem")
	if err := os.MkdirAll(claudeProj, 0o755); err != nil {
		t.Fatal(err)
	}
	claudeFile := filepath.Join(claudeProj, "cc-sess-1.jsonl")
	claudeBody := `{"type":"last-prompt","sessionId":"cc-sess-1","lastPrompt":"Implement MCP server for SmashMem"}
{"type":"user","sessionId":"cc-sess-1","cwd":"/Users/dev/SmashMem","message":{"role":"user","content":[{"type":"text","text":"Implement MCP server for SmashMem"}]}}
{"type":"assistant","sessionId":"cc-sess-1","message":{"role":"assistant","content":[{"type":"text","text":"Added stdio and HTTP MCP transports."}]}}
`
	if err := os.WriteFile(claudeFile, []byte(claudeBody), 0o644); err != nil {
		t.Fatal(err)
	}

	// 4. Agy SQLite fixture (matching ~/.gemini/antigravity-cli/conversation_summaries.db schema)
	agyDBPath := filepath.Join(agyDir, "conversation_summaries.db")
	agyDB, err := sql.Open("sqlite", agyDBPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = agyDB.Exec(`
		CREATE TABLE conversation_summaries (
			conversation_id TEXT PRIMARY KEY,
			title TEXT NOT NULL DEFAULT '',
			preview TEXT NOT NULL DEFAULT '',
			step_count INTEGER NOT NULL DEFAULT 0,
			last_modified_time TEXT NOT NULL,
			workspace_uris TEXT NOT NULL DEFAULT '[]',
			project_id TEXT NOT NULL DEFAULT '',
			agent_name TEXT NOT NULL DEFAULT ''
		);
		CREATE TABLE conversations_fts (
			conversation_id TEXT,
			chunk_index INTEGER,
			user_body TEXT,
			agent_body TEXT
		);
		INSERT INTO conversation_summaries VALUES ('agy-conv-1', 'Design 3-layer graph UI', 'preview text', 12, '2026-12-24 03:00:00+00:00', '["file:///Users/dev/SmashMem"]', 'proj1', 'agy');
		INSERT INTO conversations_fts VALUES ('agy-conv-1', 0, 'Compare 3-layer graph extensibility', 'M0, E, D layers decouple provenance from overlays.');
	`)
	if err != nil {
		t.Fatal(err)
	}
	agyDB.Close()

	mgr := importers.NewManager(s, config.SourcesConfig{
		PiDir:     piDir,
		CodexDir:  codexDir,
		ClaudeDir: claudeDir,
		AgyDir:    agyDir,
	})

	// Pass 1: import all 4 sources.
	rep, err := mgr.Import(ctx, "all", 10)
	if err != nil {
		t.Fatalf("Import pass 1: %v", err)
	}
	if rep.Imported != 4 || rep.Errors != 0 {
		t.Fatalf("expected 4 imported and 0 errors, got %+v", rep)
	}
	for _, src := range []string{"pi", "codex", "claude", "agy"} {
		if rep.BySource[src] != 1 {
			t.Fatalf("expected source %s imported=1, got %+v", src, rep.BySource)
		}
	}

	// Verify M0 sources, E artifacts, and sm_threads are all populated.
	st, err := s.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if st.Threads != 4 || st.SourcesM0 != 4 || st.HGArtifactsE < 8 {
		t.Fatalf("unexpected stats after import: %+v", st)
	}

	// Pass 2: incremental re-run must skip all 4 unchanged sessions.
	rep2, err := mgr.Import(ctx, "all", 10)
	if err != nil {
		t.Fatalf("Import pass 2: %v", err)
	}
	if rep2.Imported != 0 || rep2.Skipped != 4 {
		t.Fatalf("expected 0 imported and 4 skipped on re-run, got %+v", rep2)
	}
}

func TestAgyFTSByteOffsetInterleavingAndProtobufSteps(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "conversation_summaries.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		CREATE TABLE conversation_summaries (
			conversation_id TEXT PRIMARY KEY,
			title TEXT NOT NULL DEFAULT '',
			preview TEXT NOT NULL DEFAULT '',
			step_count INTEGER NOT NULL DEFAULT 0,
			last_modified_time TEXT NOT NULL,
			workspace_uris TEXT NOT NULL DEFAULT '[]',
			project_id TEXT NOT NULL DEFAULT '',
			agent_name TEXT NOT NULL DEFAULT ''
		);
		CREATE TABLE conversations_fts (
			conversation_id TEXT,
			chunk_index INTEGER,
			user_body TEXT,
			agent_body TEXT,
			user_step_byte_offsets BLOB,
			agent_step_byte_offsets BLOB
		);
		INSERT INTO conversation_summaries VALUES ('conv-fts', 'FTS Interleaved', '', 40, '2026-12-24 05:00:00+00:00', '["file:///Users/dev/Proj"]', '', 'agy');
		INSERT INTO conversations_fts VALUES (
			'conv-fts', 0,
			'first question' || char(10) || 'second follow-up',
			char(10) || 'first answer' || char(10) || 'second answer',
			'[[0,0],[10,15]]',
			'[[1,0],[5,1],[15,14]]'
		);
	`)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	adapter := importers.NewAgyAdapter(tmp)
	items, err := adapter.Discover(context.Background(), tmp, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("Discover: items=%+v err=%v", items, err)
	}
	sess, err := adapter.Parse(context.Background(), tmp, items[0])
	if err != nil {
		t.Fatalf("Parse FTS: %v", err)
	}
	// Must interleave chronologically by step index: 0(user) -> 5(assistant) -> 10(user) -> 15(assistant)
	if len(sess.Turns) != 4 {
		t.Fatalf("expected 4 interleaved turns, got %d: %+v", len(sess.Turns), sess.Turns)
	}
	wantRoles := []string{"user", "assistant", "user", "assistant"}
	wantBodies := []string{"first question", "first answer", "second follow-up", "second answer"}
	for i := range wantRoles {
		if sess.Turns[i].Role != wantRoles[i] || sess.Turns[i].Body != wantBodies[i] {
			t.Fatalf("turn %d = (%s, %q), want (%s, %q)", i, sess.Turns[i].Role, sess.Turns[i].Body, wantRoles[i], wantBodies[i])
		}
	}
}

func TestLiveLocalAgyParseWhenRequested(t *testing.T) {
	if os.Getenv("SMASHMEM_LIVE_AGY") != "1" {
		t.Skip("set SMASHMEM_LIVE_AGY=1 to inspect real ~/.gemini/antigravity-cli parsing")
	}
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".gemini", "antigravity-cli")
	ad := importers.NewAgyAdapter(dir)
	items, err := ad.Discover(context.Background(), dir, 4)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		sess, err := ad.Parse(context.Background(), dir, it)
		if err != nil {
			t.Fatalf("Parse %s: %v", it.SourceKey, err)
		}
		roles := map[string]int{}
		for _, tr := range sess.Turns {
			roles[tr.Role]++
		}
		t.Logf("CONV %s | title=%q | turns=%d | roles=%v", sess.ThreadID[:8], sess.Title, len(sess.Turns), roles)
		for i := 0; i < min(4, len(sess.Turns)); i++ {
			b := sess.Turns[i].Body
			if rs := []rune(b); len(rs) > 80 {
				b = string(rs[:80]) + "…"
			}
			t.Logf("   [%d %s] %q", i+1, sess.Turns[i].Role, b)
		}
	}
}
