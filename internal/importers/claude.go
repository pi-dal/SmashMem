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

type ClaudeAdapter struct {
	defaultDir string
}

func NewClaudeAdapter(dir string) *ClaudeAdapter { return &ClaudeAdapter{defaultDir: dir} }

func (a *ClaudeAdapter) Name() string        { return "claude" }
func (a *ClaudeAdapter) DisplayName() string { return "Claude Code" }
func (a *ClaudeAdapter) Format() string      { return "JSONL (~/.claude/projects/*/*.jsonl)" }
func (a *ClaudeAdapter) DefaultDir() string  { return a.defaultDir }

func (a *ClaudeAdapter) Discover(_ context.Context, rootDir string, limit int) ([]DiscoveredItem, error) {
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
			SourceKind: "claude",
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

func (a *ClaudeAdapter) Parse(_ context.Context, _ string, item DiscoveredItem) (*NormalizedSession, error) {
	f, err := os.Open(item.SourceKey)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	sess := &NormalizedSession{
		ThreadID:   strings.TrimSuffix(filepath.Base(item.SourceKey), ".jsonl"),
		SourceKind: "claude",
		SourcePath: item.SourceKey,
		Workspace:  filepath.Base(filepath.Dir(item.SourceKey)),
		UpdatedAt:  time.Unix(0, item.MtimeNs),
		Metadata:   map[string]any{},
	}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	step := 0
	seenHashes := map[string]bool{}
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		if sid, _ := rec["sessionId"].(string); sid != "" {
			sess.ThreadID = sid
		}
		if cwd, _ := rec["cwd"].(string); cwd != "" {
			sess.Workspace = cwd
		}
		recType, _ := rec["type"].(string)
		switch recType {
		case "last-prompt":
			if lp, _ := rec["lastPrompt"].(string); lp != "" && sess.Title == "" {
				sess.Title = truncateText(lp, 72)
			}
		case "user", "assistant", "api-request-blob":
			if h, _ := rec["hash"].(string); h != "" {
				if seenHashes[h] {
					continue
				}
				seenHashes[h] = true
			}
			msg, _ := rec["message"].(map[string]any)
			if msg == nil {
				continue
			}
			role, _ := msg["role"].(string)
			if role == "" {
				role = recType
			}
			if role == "system" {
				continue
			}
			text, toolCalls := extractContentBlocks(msg["content"])
			if strings.HasPrefix(text, "<system-reminder>") {
				continue
			}
			isMetaRec, _ := rec["isMeta"].(bool)
			isMeta := isMetaRec || (role == "user" && isControlPlaneMetaText(text))
			if strings.TrimSpace(text) != "" {
				step++
				sess.Turns = append(sess.Turns, Turn{
					Step:   step,
					Role:   role,
					Kind:   pgstore.HGMessage,
					Body:   text,
					IsMeta: isMeta,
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
