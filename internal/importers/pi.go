package importers

import (
	"bufio"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
)

type PiAdapter struct {
	defaultDir string
}

func NewPiAdapter(dir string) *PiAdapter { return &PiAdapter{defaultDir: dir} }

func (a *PiAdapter) Name() string        { return "pi" }
func (a *PiAdapter) DisplayName() string { return "Pi Coding Agent" }
func (a *PiAdapter) Format() string      { return "JSONL (~/.pi/agent/sessions/**/*.jsonl)" }
func (a *PiAdapter) DefaultDir() string  { return a.defaultDir }

func (a *PiAdapter) Discover(_ context.Context, rootDir string, limit int) ([]DiscoveredItem, error) {
	var items []DiscoveredItem
	err := filepath.WalkDir(rootDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		items = append(items, DiscoveredItem{
			SourceKind: "pi",
			SourceKey:  path,
			MtimeNs:    info.ModTime().UnixNano(),
			ByteSize:   info.Size(),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return sortItemsNewestFirst(items, limit), nil
}

func (a *PiAdapter) Parse(_ context.Context, _ string, item DiscoveredItem) (*NormalizedSession, error) {
	f, err := os.Open(item.SourceKey)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	sess := &NormalizedSession{
		ThreadID:   strings.TrimSuffix(filepath.Base(item.SourceKey), ".jsonl"),
		SourceKind: "pi",
		SourcePath: item.SourceKey,
		UpdatedAt:  time.Unix(0, item.MtimeNs),
		Metadata:   map[string]any{},
	}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	step := 0
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		recType, _ := rec["type"].(string)
		switch recType {
		case "session":
			if id, _ := rec["id"].(string); id != "" {
				sess.ThreadID = id
			}
			if cwd, _ := rec["cwd"].(string); cwd != "" {
				sess.Workspace = cwd
			}
			if ts, _ := rec["timestamp"].(string); ts != "" {
				if parsed, err := time.Parse(time.RFC3339Nano, ts); err == nil {
					sess.StartedAt = parsed
				}
			}
		case "message":
			msg, _ := rec["message"].(map[string]any)
			if msg == nil {
				continue
			}
			role, _ := msg["role"].(string)
			if role == "system" {
				continue
			}
			text, toolCalls := extractContentBlocks(msg["content"])
			if strings.TrimSpace(text) != "" {
				step++
				kind := pgstore.HGMessage
				if role == "toolResult" || role == "tool" {
					kind = pgstore.HGToolReturn
					role = "tool_return"
				}
				callID, _ := msg["toolCallId"].(string)
				sess.Turns = append(sess.Turns, Turn{
					Step:   step,
					Role:   role,
					Kind:   kind,
					CallID: callID,
					Body:   text,
				})
			}
			for _, tc := range toolCalls {
				step++
				sess.Turns = append(sess.Turns, Turn{
					Step:     step,
					Role:     "tool_call",
					Kind:     pgstore.HGToolCall,
					CallID:   tc.id,
					ToolName: tc.name,
					Body:     tc.summary,
				})
			}
		}
	}
	if sess.StartedAt.IsZero() {
		sess.StartedAt = sess.UpdatedAt
	}
	return sess, sc.Err()
}

type parsedToolCall struct {
	id      string
	name    string
	summary string
}

func extractContentBlocks(raw any) (string, []parsedToolCall) {
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v), nil
	case []any:
		var parts []string
		var calls []parsedToolCall
		for _, elem := range v {
			m, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := m["type"].(string)
			switch typ {
			case "text", "input_text", "output_text":
				if txt, _ := m["text"].(string); strings.TrimSpace(txt) != "" {
					parts = append(parts, strings.TrimSpace(txt))
				}
			case "toolCall", "tool_use":
				name, _ := m["name"].(string)
				id, _ := m["id"].(string)
				argsJSON, _ := json.Marshal(m["arguments"])
				if len(argsJSON) <= 4 {
					argsJSON, _ = json.Marshal(m["input"])
				}
				calls = append(calls, parsedToolCall{
					id:      id,
					name:    name,
					summary: name + " " + truncateText(string(argsJSON), 300),
				})
			case "tool_result":
				content, _ := extractContentBlocks(m["content"])
				if content != "" {
					parts = append(parts, "[tool_result] "+content)
				}
			}
		}
		return strings.Join(parts, "\n"), calls
	}
	return "", nil
}
