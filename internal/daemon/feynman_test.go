package daemon_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/daemon"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
	_ "modernc.org/sqlite"
)

func TestRunFeynmanBackfillAllFourSourcesAndIdempotent(t *testing.T) {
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

	s := store.New(pool, "feynman-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	tmp := t.TempDir()
	piDir := filepath.Join(tmp, "pi")
	codexDir := filepath.Join(tmp, "codex", "sessions")
	claudeDir := filepath.Join(tmp, "claude")
	agyDir := filepath.Join(tmp, "agy")
	for _, d := range []string{piDir, codexDir, claudeDir, agyDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Pi fixture
	piRaw := `{"type":"session","id":"pi-f1","timestamp":"2026-12-24T01:00:00Z","cwd":"/Users/dev/Proj"}
{"type":"message","id":"m1","message":{"role":"user","content":[{"type":"text","text":"Configure retry_backoff_ms for worker_pool"}]}}
{"type":"message","id":"m2","message":{"role":"assistant","content":[{"type":"text","text":"Decision: set retry_backoff_ms=500 for worker_pool to stabilize ingestion."}]}}
`
	if err := os.WriteFile(filepath.Join(piDir, "pi-f1.jsonl"), []byte(piRaw), 0o644); err != nil {
		t.Fatal(err)
	}

	// Codex fixture (two rollouts sharing session_id)
	codexA := `{"timestamp":"2026-12-24T02:00:00Z","type":"session_meta","payload":{"id":"codex-root","session_id":"codex-root","cwd":"/Users/dev/Proj"}}
{"timestamp":"2026-12-24T02:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Check lease_ttl_seconds in cluster_sync"}]}}
{"timestamp":"2026-12-24T02:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Decision: set lease_ttl_seconds=120 in cluster_sync to prevent flapping."}]}}
`
	codexB := `{"timestamp":"2026-12-24T02:05:00Z","type":"session_meta","payload":{"id":"codex-fork","session_id":"codex-root","cwd":"/Users/dev/Proj"}}
{"timestamp":"2026-12-24T02:05:00Z","type":"session_meta","payload":{"id":"codex-root","session_id":"codex-root","cwd":"/Users/dev/Proj"}}
{"timestamp":"2026-12-24T02:05:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Audit retry_backoff_ms in worker_pool"}]}}
{"timestamp":"2026-12-24T02:05:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Confirmed retry_backoff_ms=500 avoids burst retries in worker_pool."}]}}
`
	if err := os.WriteFile(filepath.Join(codexDir, "r1.jsonl"), []byte(codexA), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexDir, "r2.jsonl"), []byte(codexB), 0o644); err != nil {
		t.Fatal(err)
	}

	// Claude fixture
	claudeProj := filepath.Join(claudeDir, "-Users-dev-Proj")
	if err := os.MkdirAll(claudeProj, 0o755); err != nil {
		t.Fatal(err)
	}
	claudeRaw := `{"type":"user","sessionId":"cc-f1","cwd":"/Users/dev/Proj","message":{"role":"user","content":[{"type":"text","text":"Review cache_ttl_seconds for query_planner"}]}}
{"type":"assistant","sessionId":"cc-f1","message":{"role":"assistant","content":[{"type":"text","text":"Decision: keep cache_ttl_seconds=300 for query_planner."}]}}
`
	if err := os.WriteFile(filepath.Join(claudeProj, "cc-f1.jsonl"), []byte(claudeRaw), 0o644); err != nil {
		t.Fatal(err)
	}

	// Agy fixture
	agyDB, err := sql.Open("sqlite", filepath.Join(agyDir, "conversation_summaries.db"))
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
		INSERT INTO conversation_summaries VALUES ('agy-f1', 'Tune snapshot_interval_ms', '', 4, '2026-12-24 03:00:00+00:00', '["file:///Users/dev/Proj"]', 'p1', 'agy');
		INSERT INTO conversations_fts VALUES ('agy-f1', 0, 'Set snapshot_interval_ms for checkpoint_writer', 'Decision: set snapshot_interval_ms=1000 for checkpoint_writer.');
	`)
	if err != nil {
		t.Fatal(err)
	}
	agyDB.Close()

	imp := importers.NewManager(s, config.SourcesConfig{
		PiDir:     piDir,
		CodexDir:  codexDir,
		ClaudeDir: claudeDir,
		AgyDir:    agyDir,
	})
	llmSvc := llm.New(s, config.LLMConfig{}) // deterministic offline path in tests

	rep, err := daemon.RunFeynmanBackfill(ctx, s, imp, llmSvc, daemon.FeynmanOptions{
		Sources: []string{"claude", "codex", "agy", "pi"},
		Workers: 4,
	})
	if err != nil {
		t.Fatalf("RunFeynmanBackfill: %v", err)
	}
	if rep.TotalThreadsFound != 5 || rep.DistilledThreads != 5 || rep.DistillErrors != 0 {
		t.Fatalf("expected 5/5 distilled threads with 0 errors, got %+v", rep)
	}
	if rep.CommittedMemories < 4 {
		t.Fatalf("expected >=4 committed memories across all 4 sources, got %+v", rep)
	}

	// Second pass must be idempotent (0 undistilled threads, 0 unlinked docs).
	rep2, err := daemon.RunFeynmanBackfill(ctx, s, imp, llmSvc, daemon.FeynmanOptions{
		Sources: []string{"claude", "codex", "agy", "pi"},
		Workers: 4,
	})
	if err != nil {
		t.Fatalf("second RunFeynmanBackfill: %v", err)
	}
	if rep2.TotalThreadsFound != 0 || rep2.DistilledThreads != 0 || rep2.CommittedMemories != 0 {
		t.Fatalf("expected idempotent second run, got %+v", rep2)
	}
}
