package importers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/pi-dal/smashmem/internal/store"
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

type piRawNode struct {
	entryID         string
	parentID        string
	hasExplicitTree bool
	isContextEdit   bool
	editTargetID    string
	editOmit        bool
	editReplacement string
	isFilteredNoise bool
	turns           []Turn
}

func (a *PiAdapter) Parse(_ context.Context, _ string, item DiscoveredItem) (*NormalizedSession, error) {
	rawBytes, err := os.ReadFile(item.SourceKey)
	if err != nil {
		return nil, err
	}

	sess := &NormalizedSession{
		ThreadID:   strings.TrimSuffix(filepath.Base(item.SourceKey), ".jsonl"),
		SourceKind: "pi",
		SourcePath: item.SourceKey,
		UpdatedAt:  time.Unix(0, item.MtimeNs),
		RawBody:    rawBytes,
		Metadata:   map[string]any{},
	}

	var nodes []piRawNode
	rawParentByID := map[string]string{}
	wakeupPromptIDs := map[string]bool{}
	seenEntryID := map[string]bool{}
	seenLineHash := map[string]bool{}
	seenToolCalls := map[string]string{}   // callID -> toolName
	seenToolResults := map[string]string{} // callID -> canonical signature

	filteredNoiseCount := 0
	dedupCount := 0
	var lastLinearID string
	autoSeq := 0
	var lastTurnSig string

	for pos := 0; pos < len(rawBytes); {
		lineStart := pos
		nl := bytes.IndexByte(rawBytes[pos:], '\n')
		var lineEnd int
		if nl < 0 {
			lineEnd = len(rawBytes)
			pos = len(rawBytes)
		} else {
			lineEnd = pos + nl
			pos = pos + nl + 1
		}

		// Trim whitespace while keeping exact byte offsets inside rawBytes.
		trimStart, trimEnd := lineStart, lineEnd
		for trimStart < trimEnd && isASCIIWhitespace(rawBytes[trimStart]) {
			trimStart++
		}
		for trimEnd > trimStart && isASCIIWhitespace(rawBytes[trimEnd-1]) {
			trimEnd--
		}
		if trimStart >= trimEnd {
			continue
		}

		lineSlice := rawBytes[trimStart:trimEnd]
		var rec map[string]any
		if json.Unmarshal(lineSlice, &rec) != nil {
			continue
		}

		recType, _ := rec["type"].(string)
		if recType == "session" {
			if id, _ := rec["id"].(string); id != "" {
				sess.ThreadID = id
			}
			if cwd, _ := rec["cwd"].(string); cwd != "" {
				sess.Workspace = cwd
			}
			if ts := parseTimestamp(rec["timestamp"]); !ts.IsZero() {
				sess.StartedAt = ts
			}
			continue
		}

		entryID, _ := rec["id"].(string)
		parentID, hasParentKey := extractParentID(rec)
		if entryID == "" {
			autoSeq++
			entryID = fmt.Sprintf("__pi_line_%d", autoSeq)
		}
		if !hasParentKey {
			parentID = lastLinearID
		}

		// Deduplicate replayed/flushed entries with the same entry ID or explicit record hash.
		if _, hadExplicitID := rec["id"].(string); hadExplicitID && rec["id"] != "" {
			if seenEntryID[entryID] {
				dedupCount++
				continue
			}
			seenEntryID[entryID] = true
		}
		if h, _ := rec["hash"].(string); h != "" {
			if seenLineHash[h] {
				dedupCount++
				continue
			}
			seenLineHash[h] = true
		}

		rawParentByID[entryID] = parentID
		lastLinearID = entryID
		ts := parseTimestamp(rec["timestamp"])

		switch recType {
		case "session_info":
			if name, _ := rec["name"].(string); strings.TrimSpace(name) != "" {
				sess.Title = strings.TrimSpace(name)
			}
			nodes = append(nodes, piRawNode{entryID: entryID, parentID: parentID, hasExplicitTree: hasParentKey, isFilteredNoise: true})

		case "usage", "thinking_level_change", "model_change", "custom", "label",
			"wakeup", "wake", "heartbeat", "ping", "keepalive", "cache_warm", "cache_warming", "noop":
			// Non-context telemetry, prompt cache warming, and internal state entries.
			if recType == "usage" || recType == "wakeup" || recType == "wake" || recType == "heartbeat" || recType == "ping" || recType == "keepalive" || recType == "cache_warm" || recType == "cache_warming" {
				filteredNoiseCount++
			}
			nodes = append(nodes, piRawNode{entryID: entryID, parentID: parentID, hasExplicitTree: hasParentKey, isFilteredNoise: true})

		case "context_edit":
			targetID, _ := rec["targetId"].(string)
			repRaw, hasRep := rec["replacement"]
			omit := !hasRep || repRaw == nil
			repText := ""
			if !omit {
				if repMap, ok := repRaw.(map[string]any); ok {
					repText, _ = extractContentBlocksLossless(repMap["content"])
				}
			}
			nodes = append(nodes, piRawNode{
				entryID:         entryID,
				parentID:        parentID,
				hasExplicitTree: hasParentKey,
				isContextEdit:   true,
				editTargetID:    targetID,
				editOmit:        omit,
				editReplacement: repText,
			})

		case "compaction":
			summary, _ := rec["summary"].(string)
			summary = strings.TrimSpace(summary)
			if summary == "" {
				filteredNoiseCount++
				nodes = append(nodes, piRawNode{entryID: entryID, parentID: parentID, hasExplicitTree: hasParentKey, isFilteredNoise: true})
				continue
			}
			firstKept, _ := rec["firstKeptEntryId"].(string)
			tokensBefore := intFromAny(rec["tokensBefore"])
			nodes = append(nodes, piRawNode{
				entryID:         entryID,
				parentID:        parentID,
				hasExplicitTree: hasParentKey,
				turns: []Turn{{
					EntryID:          entryID,
					HasExplicitTree:  hasParentKey,
					Role:             "system",
					Kind:             pgstore.HGCheckpoint,
					Body:             summary,
					RawStart:         trimStart,
					RawEnd:           trimEnd,
					FirstKeptEntryID: firstKept,
					TokensBefore:     tokensBefore,
					Timestamp:        ts,
				}},
			})
			lastTurnSig = ""

		case "branch_summary":
			summary, _ := rec["summary"].(string)
			summary = strings.TrimSpace(summary)
			if summary == "" {
				nodes = append(nodes, piRawNode{entryID: entryID, parentID: parentID, hasExplicitTree: hasParentKey, isFilteredNoise: true})
				continue
			}
			fromID, _ := rec["fromId"].(string)
			nodes = append(nodes, piRawNode{
				entryID:         entryID,
				parentID:        parentID,
				hasExplicitTree: hasParentKey,
				turns: []Turn{{
					EntryID:         entryID,
					BatchID:         entryID,
					HasExplicitTree: hasParentKey,
					Role:            "system",
					Kind:            pgstore.HGMessage,
					Body:            summary,
					RawStart:        trimStart,
					RawEnd:          trimEnd,
					FromEntryID:     fromID,
					Timestamp:       ts,
				}},
			})
			lastTurnSig = ""

		case "custom_message":
			customType, _ := rec["customType"].(string)
			text, _ := extractContentBlocksLossless(rec["content"])
			if isWakeupCustomType(customType) || isWakeupPromptText(text) || strings.TrimSpace(text) == "" {
				filteredNoiseCount++
				wakeupPromptIDs[entryID] = true
				nodes = append(nodes, piRawNode{entryID: entryID, parentID: parentID, hasExplicitTree: hasParentKey, isFilteredNoise: true})
				continue
			}
			sig := "user\x00" + text
			if sig == lastTurnSig {
				dedupCount++
				nodes = append(nodes, piRawNode{entryID: entryID, parentID: parentID, hasExplicitTree: hasParentKey, isFilteredNoise: true})
				continue
			}
			lastTurnSig = sig
			isHiddenCustom := false
			if disp, ok := rec["display"].(bool); ok && !disp {
				isHiddenCustom = true
			}
			ctLow := strings.ToLower(strings.TrimSpace(customType))
			isMetaCustom := isHiddenCustom || ctLow == "inline-skill" || ctLow == "inline_skills" || isControlPlaneMetaText(text)
			nodes = append(nodes, piRawNode{
				entryID:         entryID,
				parentID:        parentID,
				hasExplicitTree: hasParentKey,
				turns: []Turn{{
					EntryID:         entryID,
					BatchID:         entryID,
					HasExplicitTree: hasParentKey,
					Role:            "user",
					Kind:            pgstore.HGMessage,
					Body:            text,
					RawStart:        trimStart,
					RawEnd:          trimEnd,
					IsMeta:          isMetaCustom,
					Timestamp:       ts,
				}},
			})

		case "message":
			msg, _ := rec["message"].(map[string]any)
			if msg == nil {
				nodes = append(nodes, piRawNode{entryID: entryID, parentID: parentID, hasExplicitTree: hasParentKey, isFilteredNoise: true})
				continue
			}
			role, _ := msg["role"].(string)
			switch role {
			case "system":
				nodes = append(nodes, piRawNode{entryID: entryID, parentID: parentID, hasExplicitTree: hasParentKey, isFilteredNoise: true})

			case "bashExecution":
				if excl, _ := msg["excludeFromContext"].(bool); excl {
					filteredNoiseCount++
					nodes = append(nodes, piRawNode{entryID: entryID, parentID: parentID, hasExplicitTree: hasParentKey, isFilteredNoise: true})
					continue
				}
				cmdStr, _ := msg["command"].(string)
				outStr, _ := msg["output"].(string)
				var isErr *bool
				if ec, ok := intPtrFromAny(msg["exitCode"]); ok {
					failed := *ec != 0
					isErr = &failed
				}
				body := strings.TrimSpace("$ " + strings.TrimSpace(cmdStr) + "\n" + strings.TrimSpace(outStr))
				if body == "$" {
					nodes = append(nodes, piRawNode{entryID: entryID, parentID: parentID, hasExplicitTree: hasParentKey, isFilteredNoise: true})
					continue
				}
				nodes = append(nodes, piRawNode{
					entryID:         entryID,
					parentID:        parentID,
					hasExplicitTree: hasParentKey,
					turns: []Turn{{
						EntryID:         entryID,
						BatchID:         entryID,
						HasExplicitTree: hasParentKey,
						Role:            "user",
						Kind:            pgstore.HGMessage,
						ToolName:        "bash",
						IsError:         isErr,
						Body:            body,
						RawStart:        trimStart,
						RawEnd:          trimEnd,
						Timestamp:       ts,
					}},
				})
				lastTurnSig = ""

			case "toolResult", "tool":
				callID, _ := msg["toolCallId"].(string)
				toolName, _ := msg["toolName"].(string)
				if toolName == "" && callID != "" {
					toolName = seenToolCalls[callID]
				}
				text, _ := extractContentBlocksLossless(msg["content"])
				if text == "" {
					if errStr, _ := msg["error"].(string); strings.TrimSpace(errStr) != "" {
						text = strings.TrimSpace(errStr)
					}
				}
				var isErr *bool
				errFlag := false
				if b, ok := msg["isError"].(bool); ok {
					isErr = &b
					errFlag = b
				}
				resSig := fmt.Sprintf("%s\x00%t\x00%s", callID, errFlag, text)
				if callID != "" && seenToolResults[callID] == resSig {
					dedupCount++
					nodes = append(nodes, piRawNode{entryID: entryID, parentID: parentID, hasExplicitTree: hasParentKey, isFilteredNoise: true})
					continue
				}
				if callID != "" {
					seenToolResults[callID] = resSig
				}
				// Preserve empty-stdout tool results so tool_call <-> tool_return FnEdges always pair cleanly.
				nodes = append(nodes, piRawNode{
					entryID:         entryID,
					parentID:        parentID,
					hasExplicitTree: hasParentKey,
					turns: []Turn{{
						EntryID:         entryID,
						HasExplicitTree: hasParentKey,
						Role:            "tool_return",
						Kind:            pgstore.HGToolReturn,
						CallID:          callID,
						ToolName:        toolName,
						IsError:         isErr,
						Body:            text,
						RawStart:        trimStart,
						RawEnd:          trimEnd,
						Timestamp:       ts,
					}},
				})
				lastTurnSig = ""

			case "custom", "hookMessage":
				customType, _ := msg["customType"].(string)
				text, _ := extractContentBlocksLossless(msg["content"])
				if isWakeupCustomType(customType) || isWakeupPromptText(text) || strings.TrimSpace(text) == "" {
					filteredNoiseCount++
					wakeupPromptIDs[entryID] = true
					nodes = append(nodes, piRawNode{entryID: entryID, parentID: parentID, hasExplicitTree: hasParentKey, isFilteredNoise: true})
					continue
				}
				sig := "user\x00" + text
				if sig == lastTurnSig {
					dedupCount++
					nodes = append(nodes, piRawNode{entryID: entryID, parentID: parentID, hasExplicitTree: hasParentKey, isFilteredNoise: true})
					continue
				}
				lastTurnSig = sig
				ctLow := strings.ToLower(strings.TrimSpace(customType))
				isMetaHook := ctLow == "inline-skill" || ctLow == "inline_skills" || isControlPlaneMetaText(text)
				nodes = append(nodes, piRawNode{
					entryID:         entryID,
					parentID:        parentID,
					hasExplicitTree: hasParentKey,
					turns: []Turn{{
						EntryID:         entryID,
						BatchID:         entryID,
						HasExplicitTree: hasParentKey,
						Role:            "user",
						Kind:            pgstore.HGMessage,
						Body:            text,
						RawStart:        trimStart,
						RawEnd:          trimEnd,
						IsMeta:          isMetaHook,
						Timestamp:       ts,
					}},
				})

			default: // "user" | "assistant"
				text, toolCalls := extractContentBlocksWithRawSpans(msg["content"], rawBytes, trimStart, trimEnd)
				normRole := role
				if normRole != "assistant" {
					normRole = "user"
				}
				if normRole == "user" && isWakeupPromptText(text) && len(toolCalls) == 0 {
					filteredNoiseCount++
					wakeupPromptIDs[entryID] = true
					nodes = append(nodes, piRawNode{entryID: entryID, parentID: parentID, hasExplicitTree: hasParentKey, isFilteredNoise: true})
					continue
				}
				if normRole == "assistant" && len(toolCalls) == 0 {
					if isWakeupReplyText(text) || (strings.TrimSpace(text) == "") || (wakeupPromptIDs[parentID] && isTrivialWakeupAck(text)) {
						filteredNoiseCount++
						nodes = append(nodes, piRawNode{entryID: entryID, parentID: parentID, hasExplicitTree: hasParentKey, isFilteredNoise: true})
						continue
					}
				}
				if strings.TrimSpace(text) == "" && len(toolCalls) == 0 {
					nodes = append(nodes, piRawNode{entryID: entryID, parentID: parentID, hasExplicitTree: hasParentKey, isFilteredNoise: true})
					continue
				}

				if len(toolCalls) == 0 {
					sig := normRole + "\x00" + text
					if sig == lastTurnSig {
						dedupCount++
						nodes = append(nodes, piRawNode{entryID: entryID, parentID: parentID, hasExplicitTree: hasParentKey, isFilteredNoise: true})
						continue
					}
					lastTurnSig = sig
				} else {
					lastTurnSig = ""
				}

				var entryTurns []Turn
				if strings.TrimSpace(text) != "" {
					isMetaMsg := normRole == "user" && isControlPlaneMetaText(text)
					entryTurns = append(entryTurns, Turn{
						EntryID:         entryID,
						BatchID:         entryID,
						HasExplicitTree: hasParentKey,
						Role:            normRole,
						Kind:            pgstore.HGMessage,
						Body:            text,
						RawStart:        trimStart,
						RawEnd:          trimEnd,
						IsMeta:          isMetaMsg,
						Timestamp:       ts,
					})
				}
				for _, tc := range toolCalls {
					if tc.id != "" {
						if _, dup := seenToolCalls[tc.id]; dup {
							dedupCount++
							continue
						}
						seenToolCalls[tc.id] = tc.name
					}
					tcStart, tcEnd := trimStart, trimEnd
					if tc.rawStart >= trimStart && tc.rawEnd > tc.rawStart && tc.rawEnd <= trimEnd {
						tcStart, tcEnd = tc.rawStart, tc.rawEnd
					}
					entryTurns = append(entryTurns, Turn{
						EntryID:         entryID,
						BatchID:         entryID,
						HasExplicitTree: hasParentKey,
						Role:            "tool_call",
						Kind:            pgstore.HGToolCall,
						CallID:          tc.id,
						ToolName:        tc.name,
						Body:            tc.fullBody,
						RawStart:        tcStart,
						RawEnd:          tcEnd,
						Timestamp:       ts,
					})
				}
				if len(entryTurns) == 0 {
					nodes = append(nodes, piRawNode{entryID: entryID, parentID: parentID, hasExplicitTree: hasParentKey, isFilteredNoise: true})
					continue
				}
				nodes = append(nodes, piRawNode{
					entryID:         entryID,
					parentID:        parentID,
					hasExplicitTree: hasParentKey,
					turns:           entryTurns,
				})
			}

		default:
			nodes = append(nodes, piRawNode{entryID: entryID, parentID: parentID, hasExplicitTree: hasParentKey, isFilteredNoise: true})
		}
	}

	// Build active turn list while rewiring parentId across filtered noise/duplicate/metadata entries
	// and tracking append-only context_edit operations.
	emittedEntries := map[string]bool{}
	for _, n := range nodes {
		if !n.isFilteredNoise && !n.isContextEdit && len(n.turns) > 0 {
			emittedEntries[n.entryID] = true
		}
	}
	resolveEmittedParent := func(pid string) string {
		visited := map[string]bool{}
		cur := pid
		for cur != "" && !visited[cur] {
			if emittedEntries[cur] {
				return cur
			}
			visited[cur] = true
			cur = rawParentByID[cur]
		}
		return ""
	}

	step := 0
	lastEmittedID := ""
	var tailNoiseIDs []string
	var tailWakeupIDs []string
	for _, n := range nodes {
		if n.isContextEdit {
			sess.ContextEdits = append(sess.ContextEdits, ContextEditSpec{
				EntryID:       n.entryID,
				ParentEntryID: resolveEmittedParent(n.parentID),
				TargetEntryID: n.editTargetID,
				Omit:          n.editOmit,
				Replacement:   n.editReplacement,
			})
			continue
		}
		if n.isFilteredNoise || len(n.turns) == 0 {
			if lastEmittedID != "" && resolveEmittedParent(n.parentID) == lastEmittedID {
				tailNoiseIDs = append(tailNoiseIDs, n.entryID)
				if wakeupPromptIDs[n.entryID] {
					tailWakeupIDs = append(tailWakeupIDs, n.entryID)
				}
			}
			continue
		}
		rewiredParent := resolveEmittedParent(n.parentID)
		rewiredFirstKept := n.turns[0].FirstKeptEntryID
		if rewiredFirstKept != "" && !emittedEntries[rewiredFirstKept] {
			// Walk forward to the first emitted descendant if firstKeptEntryId landed on a non-emitting metadata entry.
			rewiredFirstKept = resolveFirstKeptEmitted(nodes, emittedEntries, rewiredFirstKept)
		}
		// Grounded compaction check: a compaction entry at the root with zero preceding emitted entries is ungrounded.
		if n.turns[0].Kind == pgstore.HGCheckpoint && rewiredParent == "" && len(sess.Turns) == 0 {
			filteredNoiseCount++
			emittedEntries[n.entryID] = false
			continue
		}
		lastEmittedID = n.entryID
		tailNoiseIDs = nil
		tailWakeupIDs = nil
		for _, tr := range n.turns {
			step++
			tr.Step = step
			tr.ParentEntryID = rewiredParent
			if tr.Kind == pgstore.HGCheckpoint {
				tr.FirstKeptEntryID = rewiredFirstKept
			}
			if tr.FromEntryID != "" && !emittedEntries[tr.FromEntryID] {
				tr.FromEntryID = resolveEmittedParent(tr.FromEntryID)
			}
			sess.Turns = append(sess.Turns, tr)
		}
	}

	hasOpenToolCalls := false
	for cid := range seenToolCalls {
		if _, returned := seenToolResults[cid]; !returned {
			hasOpenToolCalls = true
			break
		}
	}

	lastTurnSigHash := ""
	if lastTurnSig != "" {
		lastTurnSigHash = store.SHA256Hex([]byte(lastTurnSig))
	}

	sess.Metadata["filtered_noise_events"] = filteredNoiseCount
	sess.Metadata["deduplicated_events"] = dedupCount
	sess.Metadata[internalPiParseTipKey] = piParseTip{
		LastLinearID:      lastLinearID,
		TailNoiseIDs:      tailNoiseIDs,
		TailWakeupIDs:     tailWakeupIDs,
		LastTurnSigSHA256: lastTurnSigHash,
		AutoSeq:           autoSeq,
		HasOpenToolCalls:  hasOpenToolCalls,
	}
	if sess.StartedAt.IsZero() {
		sess.StartedAt = sess.UpdatedAt
	}
	return sess, nil
}

func resolveFirstKeptEmitted(nodes []piRawNode, emitted map[string]bool, targetID string) string {
	seen := false
	for _, n := range nodes {
		if n.entryID == targetID {
			seen = true
		}
		if seen && emitted[n.entryID] {
			return n.entryID
		}
	}
	return targetID
}

type parsedToolCall struct {
	id       string
	name     string
	summary  string
	fullBody string
	rawStart int
	rawEnd   int
}

// extractContentBlocks is retained for Codex and Claude adapters while returning lossless text and full tool calls.
func extractContentBlocks(raw any) (string, []parsedToolCall) {
	return extractContentBlocksLossless(raw)
}

func extractContentBlocksWithRawSpans(raw any, rawFile []byte, lineStart, lineEnd int) (string, []parsedToolCall) {
	text, calls := extractContentBlocksLossless(raw)
	if len(calls) == 0 || lineStart < 0 || lineEnd <= lineStart || lineEnd > len(rawFile) {
		return text, calls
	}
	spansByID := locateToolCallByteSpans(rawFile[lineStart:lineEnd], lineStart)
	for i := range calls {
		if calls[i].id != "" {
			if sp, ok := spansByID[calls[i].id]; ok {
				calls[i].rawStart = sp[0]
				calls[i].rawEnd = sp[1]
			}
		}
	}
	return text, calls
}

// locateToolCallByteSpans locates exact [start, end) byte windows inside rawFile for each toolCall/tool_use block
// so co-emitted tool calls pin only their own JSON object rather than re-indexing an entire multi-MB parent line.
func locateToolCallByteSpans(lineBytes []byte, baseOffset int) map[string][2]int {
	var env struct {
		Message struct {
			Content []json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(lineBytes, &env) != nil || len(env.Message.Content) == 0 {
		return nil
	}
	out := map[string][2]int{}
	searchFrom := 0
	for _, rawElem := range env.Message.Content {
		if len(rawElem) == 0 {
			continue
		}
		rel := bytes.Index(lineBytes[searchFrom:], rawElem)
		if rel < 0 {
			continue
		}
		absStart := baseOffset + searchFrom + rel
		absEnd := absStart + len(rawElem)
		searchFrom += rel + len(rawElem)

		var head struct {
			Type string `json:"type"`
			ID   string `json:"id"`
		}
		if json.Unmarshal(rawElem, &head) == nil && (head.Type == "toolCall" || head.Type == "tool_use") && head.ID != "" {
			out[head.ID] = [2]int{absStart, absEnd}
		}
	}
	return out
}

func extractContentBlocksLossless(raw any) (string, []parsedToolCall) {
	switch v := raw.(type) {
	case string:
		return scrubInlineDataURIs(strings.TrimSpace(v)), nil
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
					parts = append(parts, scrubInlineDataURIs(strings.TrimSpace(txt)))
				}
			case "image", "input_image":
				parts = append(parts, summarizeImageBlock(m))
			case "toolCall", "tool_use":
				name, _ := m["name"].(string)
				id, _ := m["id"].(string)
				argsVal, hasArgs := m["arguments"]
				if !hasArgs || argsVal == nil {
					argsVal = m["input"]
				}
				argsJSON, _ := json.Marshal(argsVal)
				argStr := scrubInlineDataURIs(strings.TrimSpace(string(argsJSON)))
				if argStr == "" || argStr == "null" {
					argStr = "{}"
				}
				full := strings.TrimSpace(name + " " + argStr)
				calls = append(calls, parsedToolCall{
					id:       id,
					name:     name,
					summary:  full,
					fullBody: full,
				})
			case "tool_result":
				content, _ := extractContentBlocksLossless(m["content"])
				if content != "" {
					parts = append(parts, "[tool_result] "+content)
				}
			}
		}
		return strings.Join(parts, "\n"), calls
	}
	return "", nil
}

func summarizeImageBlock(m map[string]any) string {
	mime, _ := m["mimeType"].(string)
	data, _ := m["data"].(string)
	if src, ok := m["source"].(map[string]any); ok {
		if mime == "" {
			mime, _ = src["media_type"].(string)
		}
		if data == "" {
			data, _ = src["data"].(string)
		}
	}
	if mime == "" {
		mime = "image/unknown"
	}
	if data == "" {
		if u, _ := m["url"].(string); u != "" {
			return scrubInlineDataURIs("[image mime=" + mime + " url=" + u + "]")
		}
		return fmt.Sprintf("[image mime=%s]", mime)
	}
	dig := store.SHA256Hex([]byte(data))
	if len(dig) > 16 {
		dig = dig[:16]
	}
	return fmt.Sprintf("[image mime=%s base64_bytes=%d sha256=%s]", mime, len(data), dig)
}

func scrubInlineDataURIs(s string) string {
	const marker = ";base64,"
	if !strings.Contains(s, "data:") || !strings.Contains(s, marker) || len(s) < 4096 {
		return s
	}
	var out strings.Builder
	rest := s
	for {
		dIdx := strings.Index(rest, "data:")
		if dIdx < 0 {
			out.WriteString(rest)
			break
		}
		mIdx := strings.Index(rest[dIdx:], marker)
		if mIdx < 0 || mIdx > 128 {
			out.WriteString(rest[:dIdx+5])
			rest = rest[dIdx+5:]
			continue
		}
		b64Start := dIdx + mIdx + len(marker)
		b64End := b64Start
		for b64End < len(rest) && isBase64Char(rest[b64End]) {
			b64End++
		}
		b64Len := b64End - b64Start
		if b64Len >= 2048 {
			out.WriteString(rest[:b64Start])
			dig := store.SHA256Hex([]byte(rest[b64Start:b64End]))[:16]
			fmt.Fprintf(&out, "[omitted_base64_bytes=%d,sha256=%s]", b64Len, dig)
			rest = rest[b64End:]
		} else {
			out.WriteString(rest[:b64End])
			rest = rest[b64End:]
		}
	}
	return out.String()
}

func isBase64Char(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '/' || c == '=' || c == '-' || c == '_'
}

func extractParentID(rec map[string]any) (string, bool) {
	raw, exists := rec["parentId"]
	if !exists {
		return "", false
	}
	if raw == nil {
		return "", true
	}
	s, ok := raw.(string)
	if !ok {
		return "", true
	}
	return s, true
}

func isASCIIWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

func parseTimestamp(raw any) time.Time {
	switch v := raw.(type) {
	case string:
		if v == "" {
			return time.Time{}
		}
		if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
			return t
		}
	case float64:
		if v > 1e12 {
			return time.UnixMilli(int64(v))
		}
		if v > 0 {
			return time.Unix(int64(v), 0)
		}
	}
	return time.Time{}
}

func intFromAny(v any) int {
	if p, ok := intPtrFromAny(v); ok {
		return *p
	}
	return 0
}

func intPtrFromAny(v any) (*int, bool) {
	switch n := v.(type) {
	case float64:
		i := int(n)
		return &i, true
	case int:
		i := n
		return &i, true
	}
	return nil, false
}

func isWakeupCustomType(customType string) bool {
	low := strings.ToLower(strings.TrimSpace(customType))
	if low == "" {
		return false
	}
	for _, tok := range []string{"wakeup", "wake", "heartbeat", "keepalive", "cache_warm", "cache-warm", "idle_check", "cron_wake", "timer_wake"} {
		if strings.Contains(low, tok) {
			return true
		}
	}
	return low == "ping" || low == "poll" || low == "adeck-bootstrap"
}

func isWakeupPromptText(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" {
		return false
	}
	switch t {
	case "HEARTBEAT_OK", "NO_REPLY", "[HEARTBEAT]", "[WAKEUP]", "WAKEUP", "HEARTBEAT":
		return true
	}
	low := strings.ToLower(t)
	if strings.Contains(t, "HEARTBEAT_OK") && (strings.Contains(low, "heartbeat") || strings.Contains(low, "nothing needs attention") || strings.Contains(low, "reply")) {
		return true
	}
	for _, pfx := range []string{
		"read heartbeat.md",
		"[herdr-wake] agent ",
		"[wakeup]",
		"[heartbeat]",
		"[system wakeup]",
		"[cache_warm]",
		"<wakeup>",
		"<wakeup ",
		"<heartbeat>",
		"<heartbeat ",
		"<system-reminder>",
	} {
		if strings.HasPrefix(low, pfx) {
			return true
		}
	}
	return false
}

func isWakeupReplyText(text string) bool {
	t := strings.TrimSpace(text)
	switch t {
	case "HEARTBEAT_OK", "NO_REPLY", "[HEARTBEAT_OK]", "[NO_REPLY]":
		return true
	}
	return false
}

func isTrivialWakeupAck(text string) bool {
	t := strings.ToLower(strings.TrimSpace(text))
	return t == "ok" || t == "nothing to report." || t == "nothing needs attention."
}
