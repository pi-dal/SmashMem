package importers

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/klauspost/compress/zstd"
)

type CodexAdapter struct {
	defaultDir string
}

func NewCodexAdapter(dir string) *CodexAdapter { return &CodexAdapter{defaultDir: dir} }

func (a *CodexAdapter) Name() string        { return "codex" }
func (a *CodexAdapter) DisplayName() string { return "OpenAI Codex" }
func (a *CodexAdapter) Format() string      { return "JSONL & zstd (~/.codex/sessions/**/*.jsonl[.zst])" }
func (a *CodexAdapter) DefaultDir() string  { return a.defaultDir }

func (a *CodexAdapter) Discover(_ context.Context, rootDir string, limit int) ([]DiscoveredItem, error) {
	roots := []string{rootDir}
	if filepath.Base(filepath.Clean(rootDir)) == "sessions" {
		archived := filepath.Join(filepath.Dir(filepath.Clean(rootDir)), "archived_sessions")
		if st, err := os.Stat(archived); err == nil && st.IsDir() {
			roots = append(roots, archived)
		}
	}
	seen := map[string]bool{}
	var items []DiscoveredItem
	for _, r := range roots {
		err := filepath.WalkDir(r, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			name := d.Name()
			if !strings.HasSuffix(name, ".jsonl") && !strings.HasSuffix(name, ".jsonl.zst") {
				return nil
			}
			if seen[path] {
				return nil
			}
			seen[path] = true
			info, err := d.Info()
			if err != nil {
				return nil
			}
			items = append(items, DiscoveredItem{
				SourceKind: "codex",
				SourceKey:  path,
				MtimeNs:    info.ModTime().UnixNano(),
				ByteSize:   info.Size(),
			})
			return nil
		})
		if err != nil && r == rootDir {
			return nil, err
		}
	}
	return sortItemsNewestFirst(items, limit), nil
}

func (a *CodexAdapter) Parse(_ context.Context, _ string, item DiscoveredItem) (*NormalizedSession, error) {
	f, err := os.Open(item.SourceKey)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var r io.Reader = f
	if strings.HasSuffix(item.SourceKey, ".zst") {
		dec, err := zstd.NewReader(f)
		if err != nil {
			return nil, err
		}
		defer dec.Close()
		r = dec
	}

	baseID := filepath.Base(item.SourceKey)
	baseID = strings.TrimSuffix(strings.TrimSuffix(baseID, ".zst"), ".jsonl")
	sess := &NormalizedSession{
		ThreadID:   baseID,
		SourceKind: "codex",
		SourcePath: item.SourceKey,
		UpdatedAt:  time.Unix(0, item.MtimeNs),
		Metadata:   map[string]any{},
	}

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 32*1024*1024)
	step := 0
	seenPrimaryMeta := false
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
		payload, _ := rec["payload"].(map[string]any)
		switch recType {
		case "session_meta":
			if payload != nil {
				if !seenPrimaryMeta {
					seenPrimaryMeta = true
					// Prefer payload.id (unique per rollout/fork/subagent) over payload.session_id
					// (shared root session ID across forks/subagents) so rollouts never collide.
					if id, _ := payload["id"].(string); id != "" {
						sess.ThreadID = id
					} else if id, _ := payload["session_id"].(string); id != "" {
						sess.ThreadID = id
					}
					if sid, _ := payload["session_id"].(string); sid != "" {
						sess.Metadata["session_id"] = sid
					}
					if pid, _ := payload["parent_thread_id"].(string); pid != "" {
						sess.Metadata["parent_thread_id"] = pid
					}
					if fid, _ := payload["forked_from_id"].(string); fid != "" {
						sess.Metadata["forked_from_id"] = fid
					}
				}
				if cwd, _ := payload["cwd"].(string); cwd != "" && sess.Workspace == "" {
					sess.Workspace = cwd
				}
			}
			if ts, _ := rec["timestamp"].(string); ts != "" && sess.StartedAt.IsZero() {
				if parsed, err := time.Parse(time.RFC3339Nano, ts); err == nil {
					sess.StartedAt = parsed
				}
			}
		case "turn_context":
			if payload != nil && sess.Workspace == "" {
				if cwd, _ := payload["cwd"].(string); cwd != "" {
					sess.Workspace = cwd
				}
			}
		case "compacted", "compaction":
			summary := ""
			if payload != nil {
				if msg, _ := payload["message"].(string); strings.TrimSpace(msg) != "" {
					summary = strings.TrimSpace(msg)
				}
				if summary == "" {
					if rh, ok := payload["replacement_history"].([]any); ok && len(rh) > 0 {
						summary = fmt.Sprintf("[codex compaction checkpoint: %d replacement items]", len(rh))
					}
				}
			}
			if summary == "" {
				summary = "[codex compaction checkpoint]"
			}
			step++
			sess.Turns = append(sess.Turns, Turn{
				Step: step,
				Role: "compaction",
				Kind: pgstore.HGCheckpoint,
				Body: summary,
			})
		case "event_msg":
			if payload != nil {
				if ptyp, _ := payload["type"].(string); ptyp == "context_compacted" {
					step++
					sess.Turns = append(sess.Turns, Turn{
						Step: step,
						Role: "compaction",
						Kind: pgstore.HGCheckpoint,
						Body: "[codex context_compacted checkpoint]",
					})
				}
			}
		case "response_item":
			if payload == nil {
				continue
			}
			ptyp, _ := payload["type"].(string)
			switch ptyp {
			case "message":
				role, _ := payload["role"].(string)
				if role == "developer" || role == "system" {
					continue
				}
				text, _ := extractContentBlocks(payload["content"])
				// Skip boilerplate AGENTS.md injection user prompts when extracting title/turns.
				if strings.HasPrefix(text, "# AGENTS.md instructions") || strings.HasPrefix(text, "<environment_context>") {
					continue
				}
				if strings.TrimSpace(text) != "" {
					step++
					sess.Turns = append(sess.Turns, Turn{
						Step:   step,
						Role:   role,
						Kind:   pgstore.HGMessage,
						Body:   text,
						IsMeta: role == "user" && isControlPlaneMetaText(text),
					})
				}
			case "function_call":
				name, _ := payload["name"].(string)
				callID, _ := payload["call_id"].(string)
				args, _ := payload["arguments"].(string)
				step++
				sess.Turns = append(sess.Turns, Turn{
					Step:     step,
					Role:     "tool_call",
					Kind:     pgstore.HGToolCall,
					CallID:   callID,
					ToolName: name,
					Body:     name + " " + truncateText(args, 350),
				})
			case "custom_tool_call":
				name, _ := payload["name"].(string)
				callID, _ := payload["call_id"].(string)
				input, _ := payload["input"].(string)
				step++
				sess.Turns = append(sess.Turns, Turn{
					Step:     step,
					Role:     "tool_call",
					Kind:     pgstore.HGToolCall,
					CallID:   callID,
					ToolName: name,
					Body:     name + " " + truncateText(input, 350),
				})
			case "function_call_output", "custom_tool_call_output":
				callID, _ := payload["call_id"].(string)
				out, _ := payload["output"].(string)
				if out == "" {
					out, _ = extractContentBlocks(payload["output"])
				}
				if strings.TrimSpace(out) != "" {
					step++
					sess.Turns = append(sess.Turns, Turn{
						Step:   step,
						Role:   "tool_return",
						Kind:   pgstore.HGToolReturn,
						CallID: callID,
						Body:   truncateText(out, 1200),
					})
				}
			}
		}
	}
	if sess.StartedAt.IsZero() {
		sess.StartedAt = sess.UpdatedAt
	}
	return sess, sc.Err()
}
