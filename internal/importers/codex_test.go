package importers_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/pi-dal/smashmem/internal/importers"
)

func TestCodexAdapterUniqueIDCustomToolsAndArchivedSessions(t *testing.T) {
	tmp := t.TempDir()
	sessionsDir := filepath.Join(tmp, "sessions", "2026", "12", "25")
	archivedDir := filepath.Join(tmp, "archived_sessions")
	if err := os.MkdirAll(sessionsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(archivedDir, 0o755); err != nil {
		t.Fatal(err)
	}

	rootFile := filepath.Join(sessionsDir, "rollout-root.jsonl")
	rootRaw := `{"timestamp":"2026-12-25T10:00:00Z","type":"session_meta","payload":{"id":"thread-root","session_id":"thread-root","cwd":"/Users/dev/BioSmash"}}
{"timestamp":"2026-12-25T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Audit kernel invariants"}]}}
{"timestamp":"2026-12-25T10:00:02Z","type":"response_item","payload":{"type":"custom_tool_call","call_id":"ct1","name":"exec","input":"go test ./..."}}
{"timestamp":"2026-12-25T10:00:03Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"ct1","output":[{"type":"input_text","text":"PASS ok 591 checks"}]}}
{"timestamp":"2026-12-25T10:00:04Z","type":"compacted","payload":{"message":"","replacement_history":[{"type":"message"}]}}
`
	if err := os.WriteFile(rootFile, []byte(rootRaw), 0o644); err != nil {
		t.Fatal(err)
	}

	// Forked/subagent rollout shares session_id="thread-root" and emits a second parent session_meta line.
	childFile := filepath.Join(sessionsDir, "rollout-child.jsonl")
	childRaw := `{"timestamp":"2026-12-25T10:05:00Z","type":"session_meta","payload":{"id":"thread-child","session_id":"thread-root","parent_thread_id":"thread-root","forked_from_id":"thread-root","cwd":"/Users/dev/BioSmash"}}
{"timestamp":"2026-12-25T10:05:00Z","type":"session_meta","payload":{"id":"thread-root","session_id":"thread-root","cwd":"/Users/dev/BioSmash"}}
{"timestamp":"2026-12-25T10:05:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Subagent review"}]}}
`
	if err := os.WriteFile(childFile, []byte(childRaw), 0o644); err != nil {
		t.Fatal(err)
	}

	archivedFile := filepath.Join(archivedDir, "rollout-archived.jsonl")
	archivedRaw := `{"timestamp":"2026-07-24T10:00:00Z","type":"session_meta","payload":{"id":"thread-archived","session_id":"thread-archived","cwd":"/Users/dev/Old"}}
{"timestamp":"2026-07-24T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Archived task"}]}}
`
	if err := os.WriteFile(archivedFile, []byte(archivedRaw), 0o644); err != nil {
		t.Fatal(err)
	}

	rootDir := filepath.Join(tmp, "sessions")
	ad := importers.NewCodexAdapter(rootDir)
	items, err := ad.Discover(context.Background(), rootDir, 0)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("expected 3 discovered items (2 sessions + 1 archived), got %d: %+v", len(items), items)
	}

	parsed := map[string]*importers.NormalizedSession{}
	for _, it := range items {
		sess, err := ad.Parse(context.Background(), rootDir, it)
		if err != nil {
			t.Fatalf("Parse %s: %v", it.SourceKey, err)
		}
		parsed[sess.ThreadID] = sess
	}

	if _, ok := parsed["thread-root"]; !ok {
		t.Fatalf("missing thread-root; got keys %v", keysOf(parsed))
	}
	child, ok := parsed["thread-child"]
	if !ok {
		t.Fatalf("expected distinct thread-child (must not collide with session_id thread-root); got keys %v", keysOf(parsed))
	}
	if child.Metadata["session_id"] != "thread-root" {
		t.Errorf("expected child metadata session_id=thread-root, got %v", child.Metadata["session_id"])
	}
	if _, ok := parsed["thread-archived"]; !ok {
		t.Fatalf("missing thread-archived; got keys %v", keysOf(parsed))
	}

	rootSess := parsed["thread-root"]
	if len(rootSess.Turns) != 4 {
		t.Fatalf("expected 4 turns on root (message + custom_tool_call + custom_tool_call_output + compacted), got %d: %+v", len(rootSess.Turns), rootSess.Turns)
	}
	if rootSess.Turns[1].Kind != pgstore.HGToolCall || rootSess.Turns[1].ToolName != "exec" || rootSess.Turns[1].CallID != "ct1" {
		t.Errorf("unexpected custom_tool_call turn: %+v", rootSess.Turns[1])
	}
	if rootSess.Turns[2].Kind != pgstore.HGToolReturn || rootSess.Turns[2].CallID != "ct1" {
		t.Errorf("unexpected custom_tool_call_output turn: %+v", rootSess.Turns[2])
	}
	if rootSess.Turns[3].Kind != pgstore.HGCheckpoint {
		t.Errorf("expected HGCheckpoint turn on compacted record, got %+v", rootSess.Turns[3])
	}
}

func keysOf(m map[string]*importers.NormalizedSession) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
