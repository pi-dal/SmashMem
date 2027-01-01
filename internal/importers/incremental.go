package importers

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/jackc/pgx/v5"
	"github.com/pi-dal/smashmem/internal/store"
)

const (
	ingestTipFormatVersion = 1
	internalPiParseTipKey  = "__smashmem_pi_parse_tip"
)

// IncrementalStats tracks prefix-reuse vs full-fallback counters on a Manager.
type IncrementalStats struct {
	PrefixReused      int
	SuffixBytesParsed int64
	Fallbacks         int
}

type piParseTip struct {
	LastLinearID      string   `json:"last_linear_id,omitempty"`
	TailNoiseIDs      []string `json:"tail_noise_ids,omitempty"`
	TailWakeupIDs     []string `json:"tail_wakeup_ids,omitempty"`
	LastTurnSigSHA256 string   `json:"last_turn_sig_sha256,omitempty"`
	AutoSeq           int      `json:"auto_seq,omitempty"`
	HasOpenToolCalls  bool     `json:"has_open_tool_calls,omitempty"`
}

type ingestTipMeta struct {
	FormatVersion           int               `json:"v"`
	RawThreadID             string            `json:"raw_thread_id"`
	Title                   string            `json:"title,omitempty"`
	Workspace               string            `json:"workspace,omitempty"`
	StartedAt               time.Time         `json:"started_at"`
	LastEmittedOuts         []string          `json:"last_emitted_outs,omitempty"`
	LastEmittedVisOuts      []string          `json:"last_emitted_vis_outs,omitempty"`
	LastEmittedBranchState  string            `json:"last_emitted_branch_state,omitempty"`
	LastEmittedHasFromEntry bool              `json:"last_emitted_has_from_entry,omitempty"`
	PendingBetweenArtIDs    []string          `json:"pending_between_art_ids,omitempty"`
	PendingHasCheckpoint    bool              `json:"pending_has_checkpoint,omitempty"`
	HasActiveContextEdits   bool              `json:"has_active_context_edits,omitempty"`
	HasOpenToolCalls        bool              `json:"has_open_tool_calls,omitempty"`
	FilteredNoiseEvents     int               `json:"filtered_noise_events,omitempty"`
	DeduplicatedEvents      int               `json:"deduplicated_events,omitempty"`
	CompactionCheckpoints   int               `json:"compaction_checkpoints,omitempty"`
	ToolOutcomes            []ToolOutcomeMeta `json:"tool_outcomes,omitempty"`
	ExtraMeta               map[string]any    `json:"extra_meta,omitempty"`
	PiTip                   *piParseTip       `json:"pi_tip,omitempty"`
}

// IncrementalAppend carries only the newly appended suffix turns + full raw bytes
// produced by an IncrementalSessionAdapter without re-parsing the verified prefix.
type IncrementalAppend struct {
	Checkpoint         store.IngestCheckpoint
	TipMeta            ingestTipMeta
	SourceKind         string
	SourceKey          string
	SourcePath         string
	RawThreadID        string
	Workspace          string
	Title              string
	StartedAt          time.Time
	UpdatedAt          time.Time
	RawBody            []byte
	SuffixSpans        []canonicalSpan
	SuffixBytesParsed  int64
	NextPiTip          *piParseTip
	FilteredNoiseDelta int
	DedupDelta         int
}

// IncrementalSessionAdapter is optionally implemented by adapters (e.g. PiAdapter)
// that can parse only newly appended tail bytes after verifying the prefix SHA-256.
type IncrementalSessionAdapter interface {
	SessionAdapter
	ParseAppend(ctx context.Context, rootDir string, item DiscoveredItem, cp store.IngestCheckpoint) (*IncrementalAppend, bool, error)
}

// SetIncrementalReuseDisabled toggles incremental prefix reuse (used for A/B benchmarks and emergency fallback).
func (m *Manager) SetIncrementalReuseDisabled(disabled bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.incrementalDisabled = disabled
}

func (m *Manager) isIncrementalReuseDisabled() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.incrementalDisabled
}

// IncrementalStats returns a snapshot of prefix-reuse counters observed by this Manager.
func (m *Manager) IncrementalStats() IncrementalStats {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.incStats
}

func (m *Manager) recordIncrementalReuse(suffixBytes int64) {
	m.mu.Lock()
	m.incStats.PrefixReused++
	m.incStats.SuffixBytesParsed += suffixBytes
	m.mu.Unlock()
}

func (m *Manager) recordIncrementalFallback() {
	m.mu.Lock()
	m.incStats.Fallbacks++
	m.mu.Unlock()
}

func extractPiParseTip(meta map[string]any) *piParseTip {
	if meta == nil {
		return nil
	}
	raw, ok := meta[internalPiParseTipKey]
	if !ok {
		return nil
	}
	delete(meta, internalPiParseTipKey)
	switch v := raw.(type) {
	case piParseTip:
		cp := v
		return &cp
	case *piParseTip:
		return v
	}
	return nil
}

func copyExtraMeta(meta map[string]any) map[string]any {
	if len(meta) == 0 {
		return nil
	}
	out := make(map[string]any, len(meta))
	for k, v := range meta {
		switch k {
		case internalPiParseTipKey, "filtered_noise_events", "deduplicated_events", "compaction_checkpoints", "tool_outcomes":
			continue
		default:
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func mergeExtraMeta(base, overlay map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range overlay {
		out[k] = v
	}
	return out
}

func intMetaValue(meta map[string]any, key string) int {
	if meta == nil {
		return 0
	}
	switch v := meta[key].(type) {
	case int:
		return v
	case float64:
		return int(v)
	}
	return 0
}

func (m *Manager) checkThreadSourcesNotWithdrawnTx(ctx context.Context, tx pgx.Tx, canonicalThreadID, baseSourceID, previous string) error {
	if wd, err := m.store.IsSourceWithdrawnTx(ctx, tx, baseSourceID); err != nil {
		return fmt.Errorf("check withdrawn source %s: %w", baseSourceID, err)
	} else if wd {
		return fmt.Errorf("%s: %w", baseSourceID, store.ErrSourceWithdrawn)
	}
	if previous != "" {
		if wd, err := m.store.IsSourceWithdrawnTx(ctx, tx, previous); err != nil {
			return err
		} else if wd {
			return fmt.Errorf("%s: %w", previous, store.ErrSourceWithdrawn)
		}
	}
	if wd, err := m.store.AnyThreadSourceWithdrawnTx(ctx, tx, canonicalThreadID); err != nil {
		return fmt.Errorf("check thread sources withdrawn %s: %w", canonicalThreadID, err)
	} else if wd {
		return fmt.Errorf("%s: %w", canonicalThreadID, store.ErrSourceWithdrawn)
	}
	return nil
}

// allocateUniqueSourceIDTx selects an immutable, unused M0 source_id inside tx,
// refusing to resurrect any withdrawn candidate and disambiguating collisions on
// rewinds or workspace reassignments so each version owns disjoint M0 source IDs.
func (m *Manager) allocateUniqueSourceIDTx(ctx context.Context, tx pgx.Tx, baseSourceID, previous, revSuffix, extraTag string) (string, error) {
	cand := baseSourceID
	if previous != "" {
		cand = baseSourceID + "-" + revSuffix
	}
	for attempt := 0; ; attempt++ {
		if wd, err := m.store.IsSourceWithdrawnTx(ctx, tx, cand); err != nil {
			return "", fmt.Errorf("check withdrawn source %s: %w", cand, err)
		} else if wd {
			return "", fmt.Errorf("%s: %w", cand, store.ErrSourceWithdrawn)
		}
		exists, err := m.store.SourceExistsTx(ctx, tx, cand)
		if err != nil {
			return "", fmt.Errorf("check source exists %s: %w", cand, err)
		}
		if !exists {
			return cand, nil
		}
		if attempt == 0 && extraTag != "" {
			cand = fmt.Sprintf("%s-%s-%s", baseSourceID, revSuffix, extraTag)
		} else {
			cand = fmt.Sprintf("%s-%s-g%d", baseSourceID, revSuffix, attempt+1)
		}
	}
}

// ingestIncrementalAppend persists an IncrementalAppend (already verified and tail-parsed by an
// IncrementalSessionAdapter) inside ONE atomic PostgreSQL transaction holding a per-thread
// advisory lock. Any error or cancellation rolls back all M0, E, sm_threads, sm_thread_sources,
// and sm_ingest_checkpoints writes so the previously published session remains completely intact.
// Returns (outcome, true, nil) on success, or (zero, false, nil) if DB state changed concurrently
// or requires a full fallback.
func (m *Manager) ingestIncrementalAppend(ctx context.Context, inc *IncrementalAppend) (ingestOutcome, bool, error) {
	if inc == nil || len(inc.SuffixSpans) == 0 || len(inc.RawBody) == 0 {
		return ingestOutcome{}, false, nil
	}
	canonicalThreadID := inc.SourceKind + ":" + inc.RawThreadID
	baseSourceID := "src-" + sanitizeID(inc.SourceKind+"-"+inc.RawThreadID)

	tx, err := m.store.DB().Begin(ctx)
	if err != nil {
		return ingestOutcome{}, false, err
	}
	defer tx.Rollback(ctx)

	if err := m.store.LockThreadTx(ctx, tx, canonicalThreadID); err != nil {
		return ingestOutcome{}, false, err
	}

	prevSrc, curSess, curWS, headExists, err := m.store.ThreadHeadTx(ctx, tx, canonicalThreadID)
	if err != nil {
		return ingestOutcome{}, false, err
	}
	if err := m.checkThreadSourcesNotWithdrawnTx(ctx, tx, canonicalThreadID, baseSourceID, prevSrc); err != nil {
		return ingestOutcome{}, false, err
	}

	// Re-verify checkpoint & published head inside the lock to stay 100% safe under concurrency.
	liveCP, hasCP, err := m.store.GetIngestCheckpointTx(ctx, tx, canonicalThreadID)
	if err != nil {
		return ingestOutcome{}, false, err
	}
	if !headExists || !hasCP ||
		curSess != inc.Checkpoint.SessionID ||
		liveCP.SessionID != inc.Checkpoint.SessionID ||
		liveCP.RawSHA256 != inc.Checkpoint.RawSHA256 ||
		liveCP.RawBytes != inc.Checkpoint.RawBytes ||
		liveCP.ArtifactCount != inc.Checkpoint.ArtifactCount ||
		liveCP.LastStep != inc.Checkpoint.LastStep ||
		liveCP.LastEmittedEdge != inc.Checkpoint.LastEmittedEdge {
		return ingestOutcome{}, false, nil
	}
	if store.NormalizeWorkspacePath(curWS) != store.NormalizeWorkspacePath(inc.Workspace) {
		return ingestOutcome{}, false, nil
	}
	ok, err := m.store.VerifySessionTipTx(ctx, tx, liveCP.SessionID, liveCP.ArtifactCount, liveCP.LastStep, liveCP.LastEmittedEdge)
	if err != nil {
		return ingestOutcome{}, false, err
	}
	if !ok {
		return ingestOutcome{}, false, nil
	}

	out, threadObj, err := m.appendIncrementalSuffixTx(ctx, tx, prevSrc, inc)
	if err != nil {
		return ingestOutcome{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ingestOutcome{}, false, err
	}
	m.store.PostUpsertThread(ctx, threadObj)
	m.recordIncrementalReuse(inc.SuffixBytesParsed)
	return out, true, nil
}

// tryIncrementalIngestFromFullTx attempts safe prefix reuse inside an already-locked ingest tx
// for callers supplying a complete NormalizedSession (such as CaptureConversation, Codex, Claude,
// or Pi fallback after non-incremental Parse).
// Returns (outcome, threadObj, suffixBytes, usedIncremental, hadPriorCheckpoint, err).
func (m *Manager) tryIncrementalIngestFromFullTx(
	ctx context.Context,
	tx pgx.Tx,
	sess *NormalizedSession,
	rawBody []byte,
	spans []canonicalSpan,
	prevSrc, curSess, curWS string,
	headExists bool,
	piTip *piParseTip,
) (ingestOutcome, store.Thread, int64, bool, bool, error) {
	canonicalThreadID := sess.SourceKind + ":" + sess.ThreadID
	cp, hasCP, err := m.store.GetIngestCheckpointTx(ctx, tx, canonicalThreadID)
	if err != nil || !hasCP {
		return ingestOutcome{}, store.Thread{}, 0, false, false, err
	}
	if !headExists || curSess != cp.SessionID {
		return ingestOutcome{}, store.Thread{}, 0, false, true, nil
	}
	if len(sess.ContextEdits) > 0 || len(sess.Delegations) > 0 {
		return ingestOutcome{}, store.Thread{}, 0, false, true, nil
	}
	if cp.RawBytes <= 0 || cp.RawSHA256 == "" || cp.LastEmittedEdge == "" || cp.LastEntryID == "" {
		return ingestOutcome{}, store.Thread{}, 0, false, true, nil
	}
	if int64(len(rawBody)) <= cp.RawBytes || len(spans) <= cp.TurnCount || cp.TurnCount <= 0 {
		return ingestOutcome{}, store.Thread{}, 0, false, true, nil
	}
	if store.SHA256Hex(rawBody[:cp.RawBytes]) != cp.RawSHA256 {
		return ingestOutcome{}, store.Thread{}, 0, false, true, nil
	}

	var tip ingestTipMeta
	if err := json.Unmarshal(cp.TipMetaJSON, &tip); err != nil {
		return ingestOutcome{}, store.Thread{}, 0, false, true, nil
	}
	if tip.FormatVersion != ingestTipFormatVersion || tip.HasActiveContextEdits ||
		tip.PendingHasCheckpoint || tip.LastEmittedHasFromEntry ||
		tip.LastEmittedBranchState != pgstore.BranchActive {
		return ingestOutcome{}, store.Thread{}, 0, false, true, nil
	}
	// Never incrementally reuse a prefix across a workspace reassignment!
	if store.NormalizeWorkspacePath(sess.Workspace) != store.NormalizeWorkspacePath(tip.Workspace) ||
		store.NormalizeWorkspacePath(sess.Workspace) != store.NormalizeWorkspacePath(curWS) {
		return ingestOutcome{}, store.Thread{}, 0, false, true, nil
	}

	suffixSpans := spans[cp.TurnCount:]
	if len(suffixSpans) == 0 || suffixSpans[0].start < int(cp.RawBytes) {
		return ingestOutcome{}, store.Thread{}, 0, false, true, nil
	}

	// Verify linear active suffix with no compaction, branch_summary, inactive branch, batch continuation,
	// parent fork, or cross-boundary tool_return.
	firstKind := suffixSpans[0].turn.Kind
	if firstKind == "" {
		firstKind = pgstore.HGMessage
	}
	firstBatch := ""
	if (firstKind == pgstore.HGMessage || firstKind == pgstore.HGToolCall) && suffixSpans[0].turn.BatchID != "" {
		firstBatch = suffixSpans[0].turn.BatchID
	}
	if firstBatch != "" && firstBatch == cp.LastBatchKey {
		return ingestOutcome{}, store.Thread{}, 0, false, true, nil
	}

	suffixCalls := map[string]bool{}
	curTip := cp.LastEntryID
	prevNodeEntry := ""
	for i, sp := range suffixSpans {
		if sp.start < int(cp.RawBytes) {
			return ingestOutcome{}, store.Thread{}, 0, false, true, nil
		}
		k := sp.turn.Kind
		if k == "" {
			k = pgstore.HGMessage
		}
		if k == pgstore.HGCheckpoint || sp.turn.FromEntryID != "" || normalizeTurnBranchState(sp.turn.BranchState) != pgstore.BranchActive {
			return ingestOutcome{}, store.Thread{}, 0, false, true, nil
		}
		if sp.turn.HasExplicitTree != cp.HasExplicitTree {
			return ingestOutcome{}, store.Thread{}, 0, false, true, nil
		}
		if k == pgstore.HGToolCall && sp.turn.CallID != "" {
			suffixCalls[sp.turn.CallID] = true
		}
		if k == pgstore.HGToolReturn {
			if sp.turn.CallID == "" {
				if tip.HasOpenToolCalls {
					return ingestOutcome{}, store.Thread{}, 0, false, true, nil
				}
			} else if !suffixCalls[sp.turn.CallID] {
				return ingestOutcome{}, store.Thread{}, 0, false, true, nil
			}
		}
		if sp.turn.HasExplicitTree {
			eID := sp.turn.EntryID
			if eID == "" {
				eID = fmt.Sprintf("__turn_%d", cp.TurnCount+i+1)
			}
			if prevNodeEntry != "" && eID == prevNodeEntry {
				continue
			}
			if sp.turn.ParentEntryID != curTip {
				return ingestOutcome{}, store.Thread{}, 0, false, true, nil
			}
			curTip = eID
			prevNodeEntry = eID
		}
	}

	// Verify DB session tip still matches checkpoint inside the locked tx before appending.
	ok, err := m.store.VerifySessionTipTx(ctx, tx, cp.SessionID, cp.ArtifactCount, cp.LastStep, cp.LastEmittedEdge)
	if err != nil {
		return ingestOutcome{}, store.Thread{}, 0, false, true, err
	}
	if !ok {
		return ingestOutcome{}, store.Thread{}, 0, false, true, nil
	}

	title := tip.Title
	if strings.TrimSpace(sess.Title) != "" {
		clean := store.CleanInlineSkillTitle(strings.TrimSpace(sess.Title))
		if !store.IsMeaninglessSessionTitle(clean) {
			title = clean
		}
	}
	ws := tip.Workspace
	if strings.TrimSpace(sess.Workspace) != "" {
		ws = sess.Workspace
	}
	startedAt := tip.StartedAt
	if startedAt.IsZero() {
		startedAt = sess.StartedAt
	}
	suffixBytes := int64(len(rawBody)) - cp.RawBytes
	inc := &IncrementalAppend{
		Checkpoint:        cp,
		TipMeta:           tip,
		SourceKind:        sess.SourceKind,
		SourceKey:         sess.SourcePath,
		SourcePath:        sess.SourcePath,
		RawThreadID:       sess.ThreadID,
		Workspace:         ws,
		Title:             title,
		StartedAt:         startedAt,
		UpdatedAt:         sess.UpdatedAt,
		RawBody:           rawBody,
		SuffixSpans:       suffixSpans,
		SuffixBytesParsed: suffixBytes,
		NextPiTip:         piTip,
	}
	if sess.Metadata != nil {
		inc.FilteredNoiseDelta = max(0, intMetaValue(sess.Metadata, "filtered_noise_events")-tip.FilteredNoiseEvents)
		inc.DedupDelta = max(0, intMetaValue(sess.Metadata, "deduplicated_events")-tip.DeduplicatedEvents)
	}
	out, threadObj, err := m.appendIncrementalSuffixTx(ctx, tx, prevSrc, inc)
	if err != nil {
		return ingestOutcome{}, store.Thread{}, 0, false, true, err
	}
	return out, threadObj, suffixBytes, true, true, nil
}

func (m *Manager) appendIncrementalSuffixTx(ctx context.Context, tx pgx.Tx, prevSrc string, inc *IncrementalAppend) (ingestOutcome, store.Thread, error) {
	cp := inc.Checkpoint
	tip := inc.TipMeta
	rawBody := inc.RawBody
	canonicalThreadID := inc.SourceKind + ":" + inc.RawThreadID
	sanThread := sanitizeID(inc.RawThreadID)
	revSuffix := store.SHA256Hex(rawBody)[:8]
	baseSourceID := "src-" + sanitizeID(inc.SourceKind+"-"+inc.RawThreadID)
	sessionID := cp.SessionID
	planSuffix := cp.PlanSuffix

	sourceID, err := m.allocateUniqueSourceIDTx(ctx, tx, baseSourceID, prevSrc, revSuffix, fmt.Sprintf("s%04d", cp.LastStep+1))
	if err != nil {
		return ingestOutcome{}, store.Thread{}, err
	}

	txPG := m.store.PG().WithTx(tx)

	// 1. Write new full immutable M0 source inside the atomic tx (chunk-deduped in SMASH #50).
	if err := txPG.PutSource(ctx, m.store.Scope(), sourceID, rawBody); err != nil {
		return ingestOutcome{}, store.Thread{}, fmt.Errorf("PutSource %s: %w", sourceID, err)
	}
	if err := m.store.RecordThreadSourceTx(ctx, tx, canonicalThreadID, sessionID, sourceID, inc.Workspace); err != nil {
		return ingestOutcome{}, store.Thread{}, fmt.Errorf("RecordThreadSource %s: %w", sourceID, err)
	}

	// 2. Plan ONLY suffix nodes continuing step numbering & planSuffix from checkpoint tip.
	var nodes []plannedNode
	step := cp.LastStep
	prevEntryID := cp.LastEntryID
	for i, sp := range inc.SuffixSpans {
		globalTurnIdx := cp.TurnCount + i
		kind := sp.turn.Kind
		if kind == "" {
			kind = pgstore.HGMessage
		}
		emittable := kind == pgstore.HGMessage || kind == pgstore.HGToolCall
		batchKey := ""
		if emittable && sp.turn.BatchID != "" {
			batchKey = sp.turn.BatchID
		}

		entryID := sp.turn.EntryID
		if entryID == "" {
			entryID = fmt.Sprintf("__turn_%d", globalTurnIdx+1)
		}
		parentID := sp.turn.ParentEntryID
		if !sp.turn.HasExplicitTree {
			parentID = prevEntryID
		}

		if batchKey != "" && len(nodes) > 0 {
			last := &nodes[len(nodes)-1]
			if len(last.arts) > 0 && last.arts[0].batchKey == batchKey && (last.kind == pgstore.HGMessage || last.kind == pgstore.HGToolCall) {
				subIdx := len(last.arts)
				projID := fmt.Sprintf("proj-%s-%s-s%04d-%02d", sanThread, planSuffix, last.step, subIdx)
				artID := fmt.Sprintf("art-%s-%s-s%04d-%02d", sanThread, planSuffix, last.step, subIdx)
				last.arts = append(last.arts, plannedArtifact{
					idx:             i,
					step:            last.step,
					subIdx:          subIdx,
					entryID:         entryID,
					parentEntryID:   last.parentEntryID,
					hasExplicitTree: sp.turn.HasExplicitTree,
					batchKey:        batchKey,
					artID:           artID,
					projID:          projID,
					kind:            kind,
					role:            sp.turn.Role,
					callID:          sp.turn.CallID,
					toolName:        sp.turn.ToolName,
					isError:         sp.turn.IsError,
					isMeta:          sp.turn.IsMeta,
					branchState:     pgstore.BranchActive,
					body:            sp.turn.Body,
				})
				continue
			}
		}

		step++
		projID := fmt.Sprintf("proj-%s-%s-s%04d-00", sanThread, planSuffix, step)
		artID := fmt.Sprintf("art-%s-%s-s%04d-00", sanThread, planSuffix, step)
		pa := plannedArtifact{
			idx:             i,
			step:            step,
			subIdx:          0,
			entryID:         entryID,
			parentEntryID:   parentID,
			hasExplicitTree: sp.turn.HasExplicitTree,
			batchKey:        batchKey,
			artID:           artID,
			projID:          projID,
			kind:            kind,
			role:            sp.turn.Role,
			callID:          sp.turn.CallID,
			toolName:        sp.turn.ToolName,
			isError:         sp.turn.IsError,
			isMeta:          sp.turn.IsMeta,
			branchState:     pgstore.BranchActive,
			body:            sp.turn.Body,
		}
		nodes = append(nodes, plannedNode{
			nodeIdx:         len(nodes),
			step:            step,
			entryID:         entryID,
			parentEntryID:   parentID,
			hasExplicitTree: sp.turn.HasExplicitTree,
			kind:            kind,
			branchState:     pgstore.BranchActive,
			arts:            []plannedArtifact{pa},
		})
		prevEntryID = entryID
	}

	// 3. Persist ONLY suffix M0 projections and Layer-E artifacts (never swallowing 23505 conflicts!).
	returnByCallKey := map[string][]plannedArtifact{}
	callArtByCallKey := map[string]string{}
	addedArtifacts := 0
	for _, nd := range nodes {
		for _, pa := range nd.arts {
			sp := inc.SuffixSpans[pa.idx]
			if err := m.persistTurnProjectionsTx(ctx, txPG, sourceID, rawBody, pa, sp); err != nil {
				return ingestOutcome{}, store.Thread{}, err
			}
			ents := sp.turn.Entities
			if len(ents) == 0 {
				ents = deriveTurnEntities(pa.toolName, pa.body)
			}
			bodySafe := pgTextSafe(pa.body)
			entsSafe := make([]string, len(ents))
			for j, e := range ents {
				entsSafe[j] = pgTextSafe(e)
			}
			if err := txPG.PutArtifact(ctx, m.store.Scope(), sessionID, pgstore.HGArtifact{
				ID:           pa.artID,
				Kind:         pa.kind,
				Step:         pa.step,
				Body:         bodySafe,
				Entities:     entsSafe,
				ProjectionID: pa.projID,
			}); err != nil {
				return ingestOutcome{}, store.Thread{}, fmt.Errorf("PutArtifact %s: %w", pa.artID, err)
			}
			addedArtifacts++

			if pa.kind == pgstore.HGToolCall && pa.callID != "" {
				if _, exists := callArtByCallKey[pa.callID]; !exists {
					callArtByCallKey[pa.callID] = pa.artID
				}
			}
			if pa.kind == pgstore.HGToolReturn && pa.callID != "" {
				returnByCallKey[pa.callID] = append(returnByCallKey[pa.callID], pa)
			}
		}
	}

	// 4. Persist ONLY suffix hyperedges using exact O(1) HyperedgeVisSpec deltas chaining onto cp.LastEmittedEdge.
	usedReturn := map[string]bool{}
	toolOutcomes := append([]ToolOutcomeMeta(nil), tip.ToolOutcomes...)
	lastActiveOutID := ""
	if len(tip.LastEmittedOuts) > 0 {
		lastActiveOutID = tip.LastEmittedOuts[len(tip.LastEmittedOuts)-1]
	}

	curBaseEdgeID := cp.LastEmittedEdge
	curBaseOuts := append([]string(nil), tip.LastEmittedOuts...)
	curBaseVisOuts := append([]string(nil), tip.LastEmittedVisOuts...)
	pendingBetween := append([]string(nil), tip.PendingBetweenArtIDs...)

	for _, nd := range nodes {
		if nd.kind == pgstore.HGToolReturn {
			for _, pa := range nd.arts {
				if pa.isError != nil {
					toolOutcomes = append(toolOutcomes, ToolOutcomeMeta{
						CallArtifactID:   callArtByCallKey[pa.callID],
						ReturnArtifactID: pa.artID,
						ToolName:         pa.toolName,
						CallID:           pa.callID,
						IsError:          *pa.isError,
					})
				}
				if !pa.isMeta {
					pendingBetween = append(pendingBetween, pa.artID)
				}
			}
			continue
		}
		if nd.kind != pgstore.HGMessage && nd.kind != pgstore.HGToolCall {
			for _, pa := range nd.arts {
				if !pa.isMeta {
					pendingBetween = append(pendingBetween, pa.artID)
				}
			}
			continue
		}

		var outIDs []string
		var visOutIDs []string
		var fnEdges []pgstore.FnEdge
		for _, oa := range nd.arts {
			if oa.kind != pgstore.HGMessage && oa.kind != pgstore.HGToolCall {
				continue
			}
			outIDs = append(outIDs, oa.artID)
			if !oa.isMeta {
				visOutIDs = append(visOutIDs, oa.artID)
			}
			lastActiveOutID = oa.artID
			if oa.kind == pgstore.HGToolCall && oa.callID != "" {
				for _, candRet := range returnByCallKey[oa.callID] {
					if !usedReturn[candRet.artID] && candRet.step >= nd.step {
						fnEdges = append(fnEdges, pgstore.FnEdge{
							CallID:   oa.artID,
							ReturnID: candRet.artID,
						})
						usedReturn[candRet.artID] = true
						break
					}
				}
			}
		}
		if len(outIDs) == 0 {
			continue
		}

		visSpec := buildLinearVisSpec(curBaseEdgeID, curBaseOuts, curBaseVisOuts, pendingBetween)
		he := pgstore.Hyperedge{
			ID:          fmt.Sprintf("he-%s-%s-%d", sanThread, planSuffix, nd.step),
			Step:        nd.step,
			BranchState: pgstore.BranchActive,
			VisSpec:     visSpec,
			Out:         outIDs,
			FnEdges:     fnEdges,
		}
		if err := txPG.AppendHyperedge(ctx, m.store.Scope(), sessionID, he); err != nil {
			return ingestOutcome{}, store.Thread{}, fmt.Errorf("AppendHyperedge %s: %w", he.ID, err)
		}

		curBaseEdgeID = he.ID
		curBaseOuts = outIDs
		curBaseVisOuts = visOutIDs
		pendingBetween = nil
	}

	// 5. Merge metadata, update sm_threads and sm_ingest_checkpoints inside the same tx.
	nextMeta := mergeExtraMeta(tip.ExtraMeta, nil)
	filteredNoise := tip.FilteredNoiseEvents + inc.FilteredNoiseDelta
	dedupEvents := tip.DeduplicatedEvents + inc.DedupDelta
	if filteredNoise > 0 || inc.SourceKind == "pi" {
		nextMeta["filtered_noise_events"] = filteredNoise
	}
	if dedupEvents > 0 || inc.SourceKind == "pi" {
		nextMeta["deduplicated_events"] = dedupEvents
	}
	nextMeta["compaction_checkpoints"] = tip.CompactionCheckpoints
	if len(toolOutcomes) > 0 {
		nextMeta["tool_outcomes"] = toolOutcomes
	}

	totalTurns := cp.TurnCount + len(inc.SuffixSpans)
	totalArtifacts := cp.ArtifactCount + addedArtifacts

	threadObj := store.Thread{
		ThreadID:      canonicalThreadID,
		SourceKind:    inc.SourceKind,
		SourceID:      sourceID,
		SessionID:     sessionID,
		Title:         inc.Title,
		Workspace:     inc.Workspace,
		SourcePath:    inc.SourcePath,
		TurnCount:     totalTurns,
		ArtifactCount: totalArtifacts,
		StartedAt:     inc.StartedAt,
		UpdatedAt:     inc.UpdatedAt,
		Metadata:      nextMeta,
	}
	if err := m.store.UpsertThreadTx(ctx, tx, threadObj); err != nil {
		return ingestOutcome{}, store.Thread{}, err
	}

	hasOpenCalls := tip.HasOpenToolCalls
	if !hasOpenCalls {
		for cid := range callArtByCallKey {
			if len(returnByCallKey[cid]) == 0 {
				hasOpenCalls = true
				break
			}
		}
	}
	lastNode := nodes[len(nodes)-1]
	lastBatchKey := ""
	if len(lastNode.arts) > 0 {
		lastBatchKey = lastNode.arts[0].batchKey
	}
	nextTip := ingestTipMeta{
		FormatVersion:           ingestTipFormatVersion,
		RawThreadID:             inc.RawThreadID,
		Title:                   inc.Title,
		Workspace:               inc.Workspace,
		StartedAt:               inc.StartedAt,
		LastEmittedOuts:         curBaseOuts,
		LastEmittedVisOuts:      curBaseVisOuts,
		LastEmittedBranchState:  pgstore.BranchActive,
		LastEmittedHasFromEntry: false,
		PendingBetweenArtIDs:    pendingBetween,
		PendingHasCheckpoint:    false,
		HasActiveContextEdits:   false,
		HasOpenToolCalls:        hasOpenCalls,
		FilteredNoiseEvents:     filteredNoise,
		DeduplicatedEvents:      dedupEvents,
		CompactionCheckpoints:   tip.CompactionCheckpoints,
		ToolOutcomes:            toolOutcomes,
		ExtraMeta:               tip.ExtraMeta,
		PiTip:                   inc.NextPiTip,
	}
	tipJSON, _ := json.Marshal(nextTip)
	if err := m.store.PutIngestCheckpointTx(ctx, tx, store.IngestCheckpoint{
		ThreadID:        canonicalThreadID,
		SourceKind:      inc.SourceKind,
		SourceKey:       inc.SourceKey,
		SourceID:        sourceID,
		SessionID:       sessionID,
		PlanSuffix:      planSuffix,
		RawBytes:        int64(len(rawBody)),
		RawSHA256:       store.SHA256Hex(rawBody),
		TurnCount:       totalTurns,
		ArtifactCount:   totalArtifacts,
		LastStep:        step,
		LastEntryID:     lastNode.entryID,
		LastEmittedEdge: curBaseEdgeID,
		LastBatchKey:    lastBatchKey,
		HasExplicitTree: cp.HasExplicitTree,
		TipMetaJSON:     tipJSON,
	}); err != nil {
		return ingestOutcome{}, store.Thread{}, err
	}

	return ingestOutcome{
		sessionID:        sessionID,
		lastActiveOutID:  lastActiveOutID,
		callArtByCallKey: callArtByCallKey,
		returnByCallKey:  returnByCallKey,
	}, threadObj, nil
}

// buildLinearVisSpec mirrors tryIncrementalVisSpec bit-for-bit across linear active continuations.
func buildLinearVisSpec(baseEdgeID string, baseOuts, baseVisOuts, pendingBetween []string) *pgstore.HyperedgeVisSpec {
	baseOutSet := make(map[string]bool, len(baseOuts))
	for _, oa := range baseOuts {
		baseOutSet[oa] = true
	}
	wantFromBase := make(map[string]bool, len(baseVisOuts))
	for _, va := range baseVisOuts {
		wantFromBase[va] = true
	}

	var betweenVis []string
	seenExtra := make(map[string]bool, len(pendingBetween))
	for _, ba := range pendingBetween {
		if ba == "" || seenExtra[ba] || wantFromBase[ba] {
			continue
		}
		seenExtra[ba] = true
		betweenVis = append(betweenVis, ba)
	}

	var addsTrue, delsTrue []string
	for _, oa := range baseOuts {
		if !wantFromBase[oa] {
			delsTrue = append(delsTrue, oa)
		}
	}
	for wa := range wantFromBase {
		if !baseOutSet[wa] {
			addsTrue = append(addsTrue, wa)
		}
	}
	for _, ba := range betweenVis {
		if !baseOutSet[ba] {
			addsTrue = append(addsTrue, ba)
		}
	}

	var addsFalse []string
	for wa := range wantFromBase {
		addsFalse = append(addsFalse, wa)
	}
	addsFalse = append(addsFalse, betweenVis...)

	if len(baseOuts) > 0 && len(addsTrue)+len(delsTrue) <= len(addsFalse) {
		sort.Strings(addsTrue)
		sort.Strings(delsTrue)
		return &pgstore.HyperedgeVisSpec{
			BaseEdgeID:     baseEdgeID,
			IncludeBaseOut: true,
			Add:            addsTrue,
			Del:            delsTrue,
		}
	}
	sort.Strings(addsFalse)
	return &pgstore.HyperedgeVisSpec{
		BaseEdgeID:     baseEdgeID,
		IncludeBaseOut: false,
		Add:            addsFalse,
	}
}

func (m *Manager) saveFullIngestCheckpointTx(
	ctx context.Context,
	tx pgx.Tx,
	sess *NormalizedSession,
	sourceID, sessionID, planSuffix, title string,
	rawBody []byte,
	totalTurns, totalArtifacts, lastStep int,
	nodes []plannedNode,
	emittedEdgeIDByNode map[int]string,
	emittedOutIDsByNode map[int][]string,
	checkpointIDByNode map[int]string,
	checkpointRev int,
	toolOutcomes []ToolOutcomeMeta,
	callArtByCallKey map[string]string,
	returnByCallKey map[string][]plannedArtifact,
	piTip *piParseTip,
) error {
	if len(nodes) == 0 {
		return nil
	}
	lastNode := nodes[len(nodes)-1]
	lastEmittedIdx := -1
	for i := len(nodes) - 1; i >= 0; i-- {
		if emittedEdgeIDByNode[i] != "" {
			lastEmittedIdx = i
			break
		}
	}
	lastEdgeID := ""
	var lastOuts, lastVisOuts, pendingBetween []string
	lastBranchState := pgstore.BranchActive
	lastHasFrom := false
	pendingHasCP := false
	if lastEmittedIdx >= 0 {
		baseNd := nodes[lastEmittedIdx]
		lastEdgeID = emittedEdgeIDByNode[lastEmittedIdx]
		lastOuts = append([]string(nil), emittedOutIDsByNode[lastEmittedIdx]...)
		lastBranchState = baseNd.branchState
		lastHasFrom = baseNd.fromEntryID != ""
		for _, a := range baseNd.arts {
			if !a.isMeta && a.branchState == pgstore.BranchActive {
				lastVisOuts = append(lastVisOuts, a.artID)
			}
		}
		for i := lastEmittedIdx + 1; i < len(nodes); i++ {
			if checkpointIDByNode[i] != "" {
				pendingHasCP = true
			}
			for _, a := range nodes[i].arts {
				if !a.isMeta && a.branchState == pgstore.BranchActive {
					pendingBetween = append(pendingBetween, a.artID)
				}
			}
		}
	}

	hasOpenCalls := false
	for cid := range callArtByCallKey {
		if len(returnByCallKey[cid]) == 0 {
			hasOpenCalls = true
			break
		}
	}

	lastBatchKey := ""
	if len(lastNode.arts) > 0 {
		lastBatchKey = lastNode.arts[0].batchKey
	}
	tip := ingestTipMeta{
		FormatVersion:           ingestTipFormatVersion,
		RawThreadID:             sess.ThreadID,
		Title:                   title,
		Workspace:               sess.Workspace,
		StartedAt:               sess.StartedAt,
		LastEmittedOuts:         lastOuts,
		LastEmittedVisOuts:      lastVisOuts,
		LastEmittedBranchState:  lastBranchState,
		LastEmittedHasFromEntry: lastHasFrom,
		PendingBetweenArtIDs:    pendingBetween,
		PendingHasCheckpoint:    pendingHasCP,
		HasActiveContextEdits:   len(sess.ContextEdits) > 0,
		HasOpenToolCalls:        hasOpenCalls,
		FilteredNoiseEvents:     intMetaValue(sess.Metadata, "filtered_noise_events"),
		DeduplicatedEvents:      intMetaValue(sess.Metadata, "deduplicated_events"),
		CompactionCheckpoints:   checkpointRev,
		ToolOutcomes:            toolOutcomes,
		ExtraMeta:               copyExtraMeta(sess.Metadata),
		PiTip:                   piTip,
	}
	tipJSON, _ := json.Marshal(tip)
	return m.store.PutIngestCheckpointTx(ctx, tx, store.IngestCheckpoint{
		ThreadID:        sess.SourceKind + ":" + sess.ThreadID,
		SourceKind:      sess.SourceKind,
		SourceKey:       sess.SourcePath,
		SourceID:        sourceID,
		SessionID:       sessionID,
		PlanSuffix:      planSuffix,
		RawBytes:        int64(len(rawBody)),
		RawSHA256:       store.SHA256Hex(rawBody),
		TurnCount:       totalTurns,
		ArtifactCount:   totalArtifacts,
		LastStep:        lastStep,
		LastEntryID:     lastNode.entryID,
		LastEmittedEdge: lastEdgeID,
		LastBatchKey:    lastBatchKey,
		HasExplicitTree: lastNode.hasExplicitTree,
		TipMetaJSON:     tipJSON,
	})
}
