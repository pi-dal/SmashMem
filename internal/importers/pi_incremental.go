package importers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/pi-dal/smashmem/internal/store"
)

// ParseAppend inspects only the newly appended byte tail of a Pi JSONL session
// after verifying that rawBytes[:cp.RawBytes] matches cp.RawSHA256 at a clean
// line boundary. It returns (nil, false, nil) whenever any rewrite, truncation,
// branch fork, compaction, branch_summary, context_edit, session header change,
// cross-boundary tool return, or ambiguous replay requires a full re-parse.
func (a *PiAdapter) ParseAppend(_ context.Context, _ string, item DiscoveredItem, cp store.IngestCheckpoint) (*IncrementalAppend, bool, error) {
	if cp.RawBytes <= 0 || cp.RawSHA256 == "" || cp.LastEntryID == "" || cp.LastEmittedEdge == "" {
		return nil, false, nil
	}
	var tip ingestTipMeta
	if err := json.Unmarshal(cp.TipMetaJSON, &tip); err != nil {
		return nil, false, nil
	}
	if tip.FormatVersion != ingestTipFormatVersion || tip.RawThreadID == "" ||
		tip.HasActiveContextEdits || tip.PendingHasCheckpoint || tip.LastEmittedHasFromEntry ||
		tip.LastEmittedBranchState != pgstore.BranchActive || tip.PiTip == nil {
		return nil, false, nil
	}

	rawBytes, err := os.ReadFile(item.SourceKey)
	if err != nil {
		return nil, false, err
	}
	if int64(len(rawBytes)) <= cp.RawBytes {
		return nil, false, nil
	}
	// Require the previous snapshot to end on a newline boundary so the last prefix
	// JSONL record could not have been modified or extended in place.
	if rawBytes[cp.RawBytes-1] != '\n' {
		return nil, false, nil
	}
	if store.SHA256Hex(rawBytes[:cp.RawBytes]) != cp.RawSHA256 {
		return nil, false, nil
	}

	suffixOffset := int(cp.RawBytes)
	suffixBytesParsed := int64(len(rawBytes) - suffixOffset)

	piTip := *tip.PiTip
	curTip := cp.LastEntryID
	tailNoise := make(map[string]bool, len(piTip.TailNoiseIDs)+4)
	for _, id := range piTip.TailNoiseIDs {
		tailNoise[id] = true
	}
	tailWakeup := make(map[string]bool, len(piTip.TailWakeupIDs)+4)
	for _, id := range piTip.TailWakeupIDs {
		tailWakeup[id] = true
	}
	seenEntryID := map[string]bool{curTip: true}
	for id := range tailNoise {
		seenEntryID[id] = true
	}
	seenLineHash := map[string]bool{}
	seenToolCalls := map[string]string{}
	seenToolResults := map[string]string{}

	lastLinearID := piTip.LastLinearID
	lastTurnSigHash := piTip.LastTurnSigSHA256
	autoSeq := piTip.AutoSeq
	filteredNoiseDelta := 0
	dedupDelta := 0
	var suffixTurns []Turn
	step := cp.TurnCount

	for pos := suffixOffset; pos < len(rawBytes); {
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
			// Malformed/partial trailing line: fall back safely to full parse.
			return nil, false, nil
		}

		recType, _ := rec["type"].(string)
		switch recType {
		case "session", "session_info", "context_edit", "compaction", "branch_summary":
			return nil, false, nil
		}

		entryID, hadExplicitID := rec["id"].(string)
		if !hadExplicitID || entryID == "" {
			autoSeq++
			entryID = fmt.Sprintf("__pi_line_%d", autoSeq)
			hadExplicitID = false
		}
		parentID, hasParentKey := extractParentID(rec)
		if hasParentKey != cp.HasExplicitTree {
			return nil, false, nil
		}
		if !hasParentKey {
			// Without explicit parentId links we cannot rule out replayed explicit id/hash collisions
			// against the prefix without scanning the prefix, so fall back safely.
			if hadExplicitID {
				return nil, false, nil
			}
			if h, _ := rec["hash"].(string); h != "" {
				return nil, false, nil
			}
			parentID = lastLinearID
		} else {
			// Strict linear chain check: parent must attach directly to curTip or tail noise attached to curTip.
			// Any parentId pointing to an earlier prefix entry (branch fork or replay) immediately falls back!
			if parentID != curTip && !tailNoise[parentID] {
				return nil, false, nil
			}
		}

		if hadExplicitID {
			if seenEntryID[entryID] {
				dedupDelta++
				continue
			}
			seenEntryID[entryID] = true
		}
		if h, _ := rec["hash"].(string); h != "" {
			if seenLineHash[h] {
				dedupDelta++
				continue
			}
			seenLineHash[h] = true
		}

		lastLinearID = entryID
		ts := parseTimestamp(rec["timestamp"])

		var entryTurns []Turn
		isNoise := false
		isWakeup := false

		switch recType {
		case "usage", "thinking_level_change", "model_change", "custom", "label",
			"wakeup", "wake", "heartbeat", "ping", "keepalive", "cache_warm", "cache_warming", "noop":
			if recType == "usage" || recType == "wakeup" || recType == "wake" || recType == "heartbeat" || recType == "ping" || recType == "keepalive" || recType == "cache_warm" || recType == "cache_warming" {
				filteredNoiseDelta++
			}
			isNoise = true

		case "custom_message":
			customType, _ := rec["customType"].(string)
			text, _ := extractContentBlocksLossless(rec["content"])
			if isWakeupCustomType(customType) || isWakeupPromptText(text) || strings.TrimSpace(text) == "" {
				filteredNoiseDelta++
				isNoise = true
				isWakeup = true
			} else {
				sigHash := store.SHA256Hex([]byte("user\x00" + text))
				if sigHash == lastTurnSigHash {
					dedupDelta++
					isNoise = true
				} else {
					lastTurnSigHash = sigHash
					isHiddenCustom := false
					if disp, ok := rec["display"].(bool); ok && !disp {
						isHiddenCustom = true
					}
					ctLow := strings.ToLower(strings.TrimSpace(customType))
					isMetaCustom := isHiddenCustom || ctLow == "inline-skill" || ctLow == "inline_skills" || isControlPlaneMetaText(text)
					entryTurns = []Turn{{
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
					}}
				}
			}

		case "message":
			msg, _ := rec["message"].(map[string]any)
			if msg == nil {
				isNoise = true
				break
			}
			role, _ := msg["role"].(string)
			switch role {
			case "system":
				isNoise = true

			case "bashExecution":
				if excl, _ := msg["excludeFromContext"].(bool); excl {
					filteredNoiseDelta++
					isNoise = true
					break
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
					isNoise = true
					break
				}
				entryTurns = []Turn{{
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
				}}
				lastTurnSigHash = ""

			case "toolResult", "tool":
				callID, _ := msg["toolCallId"].(string)
				// Cross-boundary tool_return (pairing with a tool_call in the prefix) requires inserting
				// an fn_edge on an already-immutable prefix hyperedge -> fall back safely!
				if callID == "" {
					if piTip.HasOpenToolCalls {
						return nil, false, nil
					}
				} else if _, inSuffix := seenToolCalls[callID]; !inSuffix {
					return nil, false, nil
				}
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
					dedupDelta++
					isNoise = true
					break
				}
				if callID != "" {
					seenToolResults[callID] = resSig
				}
				entryTurns = []Turn{{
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
				}}
				lastTurnSigHash = ""

			case "custom", "hookMessage":
				customType, _ := msg["customType"].(string)
				text, _ := extractContentBlocksLossless(msg["content"])
				if isWakeupCustomType(customType) || isWakeupPromptText(text) || strings.TrimSpace(text) == "" {
					filteredNoiseDelta++
					isNoise = true
					isWakeup = true
					break
				}
				sigHash := store.SHA256Hex([]byte("user\x00" + text))
				if sigHash == lastTurnSigHash {
					dedupDelta++
					isNoise = true
					break
				}
				lastTurnSigHash = sigHash
				ctLow := strings.ToLower(strings.TrimSpace(customType))
				isMetaHook := ctLow == "inline-skill" || ctLow == "inline_skills" || isControlPlaneMetaText(text)
				entryTurns = []Turn{{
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
				}}

			default: // "user" | "assistant"
				text, toolCalls := extractContentBlocksWithRawSpans(msg["content"], rawBytes, trimStart, trimEnd)
				normRole := role
				if normRole != "assistant" {
					normRole = "user"
				}
				if normRole == "user" && isWakeupPromptText(text) && len(toolCalls) == 0 {
					filteredNoiseDelta++
					isNoise = true
					isWakeup = true
					break
				}
				if normRole == "assistant" && len(toolCalls) == 0 {
					if isWakeupReplyText(text) || strings.TrimSpace(text) == "" || (tailWakeup[parentID] && isTrivialWakeupAck(text)) {
						filteredNoiseDelta++
						isNoise = true
						break
					}
				}
				if strings.TrimSpace(text) == "" && len(toolCalls) == 0 {
					isNoise = true
					break
				}
				if len(toolCalls) == 0 {
					sigHash := store.SHA256Hex([]byte(normRole + "\x00" + text))
					if sigHash == lastTurnSigHash {
						dedupDelta++
						isNoise = true
						break
					}
					lastTurnSigHash = sigHash
				} else {
					lastTurnSigHash = ""
				}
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
							dedupDelta++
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
					isNoise = true
				}
			}

		default:
			isNoise = true
		}

		if isNoise {
			tailNoise[entryID] = true
			if isWakeup {
				tailWakeup[entryID] = true
			}
			continue
		}

		for _, tr := range entryTurns {
			step++
			tr.Step = step
			tr.ParentEntryID = curTip
			suffixTurns = append(suffixTurns, tr)
		}
		curTip = entryID
		clear(tailNoise)
		clear(tailWakeup)
	}

	if len(suffixTurns) == 0 {
		// Noise-only tail append: fall back to keep metadata & cursors identically aligned.
		return nil, false, nil
	}

	firstBatch := ""
	if (suffixTurns[0].Kind == pgstore.HGMessage || suffixTurns[0].Kind == pgstore.HGToolCall) && suffixTurns[0].BatchID != "" {
		firstBatch = suffixTurns[0].BatchID
	}
	if firstBatch != "" && firstBatch == cp.LastBatchKey {
		return nil, false, nil
	}

	hasOpenCalls := piTip.HasOpenToolCalls
	if !hasOpenCalls {
		for cid := range seenToolCalls {
			if _, ret := seenToolResults[cid]; !ret {
				hasOpenCalls = true
				break
			}
		}
	}

	nextTailNoise := make([]string, 0, len(tailNoise))
	for id := range tailNoise {
		nextTailNoise = append(nextTailNoise, id)
	}
	nextTailWakeup := make([]string, 0, len(tailWakeup))
	for id := range tailWakeup {
		nextTailWakeup = append(nextTailWakeup, id)
	}

	spans := make([]canonicalSpan, len(suffixTurns))
	for i, tr := range suffixTurns {
		spans[i] = canonicalSpan{start: tr.RawStart, end: tr.RawEnd, turn: tr}
	}

	return &IncrementalAppend{
		Checkpoint:        cp,
		TipMeta:           tip,
		SourceKind:        "pi",
		SourceKey:         item.SourceKey,
		SourcePath:        item.SourceKey,
		RawThreadID:       tip.RawThreadID,
		Workspace:         tip.Workspace,
		Title:             tip.Title,
		StartedAt:         tip.StartedAt,
		UpdatedAt:         time.Unix(0, item.MtimeNs),
		RawBody:           rawBytes,
		SuffixSpans:       spans,
		SuffixBytesParsed: suffixBytesParsed,
		NextPiTip: &piParseTip{
			LastLinearID:      lastLinearID,
			TailNoiseIDs:      nextTailNoise,
			TailWakeupIDs:     nextTailWakeup,
			LastTurnSigSHA256: lastTurnSigHash,
			AutoSeq:           autoSeq,
			HasOpenToolCalls:  hasOpenCalls,
		},
		FilteredNoiseDelta: filteredNoiseDelta,
		DedupDelta:         dedupDelta,
	}, true, nil
}
