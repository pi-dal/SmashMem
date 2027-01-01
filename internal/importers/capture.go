package importers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/pi-dal/smashmem/internal/store"
)

// CaptureToolCall represents one structured tool invocation in a captured conversation.
type CaptureToolCall struct {
	ID        string `json:"id,omitempty"`
	Name      string `json:"name"`
	Arguments any    `json:"arguments,omitempty"`
}

// CaptureMessage represents one normalized message/tool turn sent by a gateway or external harness.
type CaptureMessage struct {
	Role       string            `json:"role"`
	Content    string            `json:"content"`
	ToolCalls  []CaptureToolCall `json:"tool_calls,omitempty"`
	ToolCallID string            `json:"tool_call_id,omitempty"`
	Name       string            `json:"name,omitempty"`
}

// CaptureRequest ingests or updates a conversation directly into SmashMem M0 + E + sm_threads.
type CaptureRequest struct {
	ThreadID   string           `json:"thread_id"`
	SourceKind string           `json:"source_kind,omitempty"`
	Title      string           `json:"title,omitempty"`
	Workspace  string           `json:"workspace,omitempty"`
	Messages   []CaptureMessage `json:"messages"`
	Metadata   map[string]any   `json:"metadata,omitempty"`
}

// CaptureResult summarizes one idempotent conversation capture operation.
type CaptureResult struct {
	ThreadID string `json:"thread_id"`
	Imported bool   `json:"imported"`
	Skipped  bool   `json:"skipped"`
	Turns    int    `json:"turns"`
	ByteSize int    `json:"byte_size,omitempty"`
}

// CaptureConversation converts a structured message sequence into lossless M0 byte-span
// projections and a Layer-E execution hypergraph, deduplicating identical replays via sm_sync_cursors.
func (m *Manager) CaptureConversation(ctx context.Context, req CaptureRequest) (CaptureResult, error) {
	threadID := strings.TrimSpace(req.ThreadID)
	if threadID == "" {
		return CaptureResult{}, errors.New("thread_id is required")
	}
	if len(req.Messages) == 0 {
		return CaptureResult{}, errors.New("messages must not be empty")
	}
	sourceKind := strings.ToLower(strings.TrimSpace(req.SourceKind))
	if sourceKind == "" {
		sourceKind = "magpie"
	}
	rawThreadID := strings.TrimPrefix(threadID, sourceKind+":")
	if rawThreadID == "" {
		return CaptureResult{}, errors.New("thread_id is required")
	}
	canonicalThreadID := sourceKind + ":" + rawThreadID
	ws := store.NormalizeWorkspacePath(req.Workspace)
	if m.isExcludedWorkspace(ws) || store.ContainsSecretPattern(req.Title) {
		return CaptureResult{ThreadID: canonicalThreadID, Skipped: true}, nil
	}

	var turns []Turn
	title := strings.TrimSpace(req.Title)
	for i, msg := range req.Messages {
		if store.ContainsSecretPattern(msg.Content) {
			return CaptureResult{ThreadID: canonicalThreadID, Skipped: true}, nil
		}
		role := strings.ToLower(strings.TrimSpace(msg.Role))
		switch role {
		case "user":
			body := strings.TrimSpace(msg.Content)
			if body == "" {
				continue
			}
			if title == "" {
				title = firstLineTitle(body, 72)
			}
			turns = append(turns, Turn{
				Step: len(turns) + 1,
				Role: "user",
				Kind: pgstore.HGMessage,
				Body: body,
			})
		case "assistant", "model":
			body := strings.TrimSpace(msg.Content)
			batchID := ""
			if body != "" && len(msg.ToolCalls) > 0 {
				batchID = fmt.Sprintf("cap-b-%d", i+1)
			}
			if body != "" {
				turns = append(turns, Turn{
					Step:    len(turns) + 1,
					BatchID: batchID,
					Role:    "assistant",
					Kind:    pgstore.HGMessage,
					Body:    body,
				})
			}
			for _, tc := range msg.ToolCalls {
				tName := strings.TrimSpace(tc.Name)
				if tName == "" {
					continue
				}
				argStr := "{}"
				if tc.Arguments != nil {
					if s, ok := tc.Arguments.(string); ok {
						argStr = s
					} else if b, err := json.Marshal(tc.Arguments); err == nil {
						argStr = string(b)
					}
				}
				if store.ContainsSecretPattern(argStr) {
					return CaptureResult{ThreadID: canonicalThreadID, Skipped: true}, nil
				}
				turns = append(turns, Turn{
					Step:     len(turns) + 1,
					BatchID:  batchID,
					Role:     "tool_call",
					Kind:     pgstore.HGToolCall,
					CallID:   strings.TrimSpace(tc.ID),
					ToolName: tName,
					Body:     tName + " " + argStr,
				})
			}
		case "tool", "tool_return", "function":
			body := strings.TrimSpace(msg.Content)
			if body == "" {
				body = "(empty)"
			}
			turns = append(turns, Turn{
				Step:     len(turns) + 1,
				Role:     "tool_return",
				Kind:     pgstore.HGToolReturn,
				CallID:   strings.TrimSpace(msg.ToolCallID),
				ToolName: strings.TrimSpace(msg.Name),
				Body:     body,
			})
		}
	}
	if len(turns) == 0 {
		return CaptureResult{ThreadID: canonicalThreadID, Skipped: true}, nil
	}
	if title == "" {
		title = rawThreadID
	}

	now := time.Now().UTC()
	cursorKey := "capture:" + canonicalThreadID
	sess := &NormalizedSession{
		ThreadID:   rawThreadID,
		SourceKind: sourceKind,
		SourcePath: cursorKey,
		Title:      title,
		Workspace:  ws,
		StartedAt:  now,
		UpdatedAt:  now,
		Turns:      turns,
		Metadata:   req.Metadata,
	}
	rawBody, _ := buildCanonicalTranscript(sess)
	sess.RawBody = rawBody
	hash := store.SHA256Hex(append([]byte(ws+"\x00"), rawBody...))

	cur, exists, err := m.store.GetSyncCursor(ctx, sourceKind, cursorKey)
	if err == nil && exists && cur.ContentHash == hash && hash != "" {
		return CaptureResult{
			ThreadID: canonicalThreadID,
			Skipped:  true,
			Turns:    len(turns),
			ByteSize: len(rawBody),
		}, nil
	}

	if _, err := m.ingestSessionInternal(ctx, sess); err != nil {
		if errors.Is(err, store.ErrSourceWithdrawn) {
			return CaptureResult{ThreadID: canonicalThreadID, Skipped: true, Turns: len(turns)}, nil
		}
		return CaptureResult{}, err
	}
	_ = m.store.PutSyncCursor(ctx, store.SyncCursor{
		SourceKind:  sourceKind,
		SourceKey:   cursorKey,
		MtimeNs:     now.UnixNano(),
		ByteSize:    int64(len(rawBody)),
		ContentHash: hash,
		StepCursor:  len(turns),
	})
	return CaptureResult{
		ThreadID: canonicalThreadID,
		Imported: true,
		Turns:    len(turns),
		ByteSize: len(rawBody),
	}, nil
}

func firstLineTitle(s string, maxRunes int) string {
	line := strings.TrimSpace(s)
	if nl := strings.IndexByte(line, '\n'); nl >= 0 {
		line = strings.TrimSpace(line[:nl])
	}
	runes := []rune(line)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "…"
	}
	return line
}
