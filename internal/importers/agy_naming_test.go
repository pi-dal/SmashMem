package importers_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-dal/smashmem/internal/importers"
	_ "modernc.org/sqlite"
)

func pbEncodeVarint(v uint64) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			out = append(out, b|0x80)
		} else {
			out = append(out, b)
			return out
		}
	}
}

func pbEncodeBytes(fieldNum uint64, data []byte) []byte {
	tag := (fieldNum << 3) | 2
	out := pbEncodeVarint(tag)
	out = append(out, pbEncodeVarint(uint64(len(data)))...)
	out = append(out, data...)
	return out
}

func pbEncodeString(fieldNum uint64, s string) []byte {
	return pbEncodeBytes(fieldNum, []byte(s))
}

func buildAgyStep101(kind, senderID, unwrappedBody, rawEnvelope string) []byte {
	var f114 []byte
	if rawEnvelope != "" {
		f114 = append(f114, pbEncodeString(1, rawEnvelope)...)
	}
	if kind != "" {
		f114 = append(f114, pbEncodeString(3, kind)...)
	}
	if senderID != "" || unwrappedBody != "" {
		var f4 []byte
		if senderID != "" {
			f4 = append(f4, pbEncodeString(3, senderID)...)
		}
		if unwrappedBody != "" {
			f4 = append(f4, pbEncodeString(4, unwrappedBody)...)
		}
		f114 = append(f114, pbEncodeBytes(4, f4)...)
	}
	return pbEncodeBytes(114, f114)
}

func buildAgyStep132(callID, toolName, argsJSON, outText string) []byte {
	var f54 []byte
	f54 = append(f54, pbEncodeString(1, callID)...)
	f54 = append(f54, pbEncodeString(2, toolName)...)
	f54 = append(f54, pbEncodeString(3, argsJSON)...)
	f5 := pbEncodeBytes(4, f54)
	payload := pbEncodeBytes(5, f5)
	if outText != "" {
		f140 := pbEncodeBytes(2, pbEncodeString(1, outText))
		payload = append(payload, pbEncodeBytes(140, f140)...)
	}
	return payload
}

func TestAgySubagentStep101BriefAndTitleExtraction(t *testing.T) {
	tmp := t.TempDir()
	convDir := filepath.Join(tmp, "conversations")
	if err := os.MkdirAll(convDir, 0o755); err != nil {
		t.Fatal(err)
	}

	convID := "cb6e2249-a6c9-494a-adfc-30b39181bad2"
	sumDB, err := sql.Open("sqlite", filepath.Join(tmp, "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = sumDB.Exec(`
		CREATE TABLE conversation_summaries (
			conversation_id TEXT PRIMARY KEY,
			title TEXT,
			preview TEXT,
			workspace_uris TEXT,
			step_count INTEGER,
			last_modified_time TEXT,
			project_id TEXT,
			agent_name TEXT
		);
		INSERT INTO conversation_summaries VALUES (
			'` + convID + `',
			'',
			'',
			'["file:///Users/dev/SmashMem"]',
			4,
			'2026-12-29T19:00:00Z',
			'default-cli-project',
			'verifier'
		);
	`)
	if err != nil {
		t.Fatal(err)
	}
	sumDB.Close()

	cDB, err := sql.Open("sqlite", filepath.Join(convDir, convID+".db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cDB.Exec(`CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER, step_payload BLOB)`); err != nil {
		t.Fatal(err)
	}

	// idx 0: SessionStart hook noise (must be ignored)
	hookStep := buildAgyStep101(
		"hook_json_SessionStart",
		"",
		"",
		"The following system message was injected by a SessionStart hook:\n<EXTREMELY_IMPORTANT>\nYou have Artideck.\n</EXTREMELY_IMPORTANT>",
	)
	// idx 1: Parent/coordinator task brief via agent_message (must become step 1 user turn & derive readable title)
	briefBody := "You have just started. Your assignment (recorded on the board as #4 for @verifier):\n\nAudit closure SQL least-privilege rules and verify zero meta leakage."
	briefStep := buildAgyStep101(
		"agent_message",
		"f47700f2-c172-4832-9a99-d57a06fbf9a6",
		briefBody,
		"[Message] timestamp=2026-12-30T01:17:02Z sender=f47700f2-c172-4832-9a99-d57a06fbf9a6 priority=MESSAGE_PRIORITY_HIGH content="+briefBody,
	)
	// idx 2: Cron wakeup task_notification (must be ignored)
	cronStep := buildAgyStep101(
		"task_notification",
		convID+"/task-6",
		"[verifier] tick: check the swarm for a stall (iteration 1)",
		"[Message] timestamp=2026-12-30T01:20:02Z content=[verifier] tick",
	)
	// idx 3: Tool execution
	toolStep := buildAgyStep132(
		"call_1",
		"run_command",
		`{"CommandLine":"cd /Users/dev/SmashMem && go test ./internal/store"}`,
		"Command exited with code 0.\n\nCommand output:\nok github.com/pi-dal/smashmem/internal/store 1.2s",
	)

	for idx, row := range []struct {
		stype   int
		payload []byte
	}{
		{101, hookStep},
		{101, briefStep},
		{101, cronStep},
		{132, toolStep},
	} {
		if _, err := cDB.Exec(`INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`, idx, row.stype, row.payload); err != nil {
			t.Fatal(err)
		}
	}
	cDB.Close()

	ad := importers.NewAgyAdapter(tmp)
	items, err := ad.Discover(context.Background(), tmp, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("Discover: items=%+v err=%v", items, err)
	}
	if !strings.HasSuffix(items[0].SourceKey, "@v3") {
		t.Errorf("expected Discover cursor key to bump to @v3 so legacy UUID sessions re-import, got %q", items[0].SourceKey)
	}

	sess, err := ad.Parse(context.Background(), tmp, items[0])
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if sess.Title == "" || sess.Title == convID {
		t.Fatalf("expected meaningful derived title instead of empty/UUID, got %q", sess.Title)
	}
	if !strings.Contains(sess.Title, "@verifier") || !strings.Contains(sess.Title, "Audit closure SQL") {
		t.Errorf("expected @verifier role and brief summary in title, got %q", sess.Title)
	}
	if len(sess.Turns) != 3 {
		t.Fatalf("expected 3 turns (brief user turn + tool_call + tool_return), got %d: %+v", len(sess.Turns), sess.Turns)
	}
	if sess.Turns[0].Role != "user" || !strings.Contains(sess.Turns[0].Body, "Audit closure SQL") {
		t.Errorf("turn 0 = (%s, %q), want user brief", sess.Turns[0].Role, sess.Turns[0].Body)
	}
}
