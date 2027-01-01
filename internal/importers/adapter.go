package importers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/buildsense-ai/pledge-mem/core/tracelift"
	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/fsnotify/fsnotify"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/store"
)

// emptySHA256 is the SHA-256 of empty bytes; legacy cursors stored this before canonical transcript hashing.
const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// Turn represents one normalized turn/step from any coding agent session.
type Turn struct {
	Step             int
	EntryID          string // Optional source entry ID (e.g. Pi tree entry ID)
	ParentEntryID    string // Optional parent entry ID after noise/duplicate rewiring
	HasExplicitTree  bool   // True when EntryID/ParentEntryID express an explicit tree
	BatchID          string // Co-emitted outputs from one model call share BatchID -> one Hyperedge Out(m)
	Role             string // user | assistant | tool_call | tool_return | system
	Kind             pgstore.HGKind
	CallID           string
	ToolName         string
	IsError          *bool // Explicit tool error/outcome flag when present in raw source
	Body             string
	RawStart         int    // Verbatim byte window start in NormalizedSession.RawBody (when RawEnd > RawStart)
	RawEnd           int    // Verbatim byte window end in NormalizedSession.RawBody
	FirstKeptEntryID string // Compaction checkpoint firstKeptEntryId
	FromEntryID      string // Branch summary origin entry ID
	TokensBefore     int    // Compaction checkpoint tokensBefore
	IsMeta           bool   // Control-plane / system / meta wrapper injection -> pm_projections.is_meta
	BranchState      string // "" or "active" -> pgstore.BranchActive; "inactive" -> pgstore.BranchInactive
	Timestamp        time.Time
	Entities         []string
}

// DelegationSpec records a subagent delegation edge from a parent tool call/return
// to a child session trajectory persisted in pm_hg_delegations.
type DelegationSpec struct {
	ParentCallArtifactID   string // Optional explicit parent tool_call artifact ID
	ParentCallID           string // Optional raw tool call ID (resolved during persistence)
	ParentReturnArtifactID string // Optional explicit parent tool_return artifact ID
	ChildSessionRef        string // Child trajectory path, source key, or session ID
	ChildTrajectoryPath    string // Optional resolved trajectory file path (e.g. from ATIF subagent_trajectory_ref)
	ChildTerminalID        string // Optional; if empty, resolved to child session's last active output artifact
}

// ContextEditSpec records an append-only Pi context_edit operation affecting subsequent Vis(m).
type ContextEditSpec struct {
	EntryID       string
	ParentEntryID string
	TargetEntryID string
	Omit          bool
	Replacement   string
}

// NormalizedSession is the canonical intermediate representation written into SMASH M0 + E + sm_threads.
type NormalizedSession struct {
	ThreadID     string
	SourceKind   string // pi | codex | claude | agy | atif | custom
	SourcePath   string
	Title        string
	Workspace    string
	StartedAt    time.Time
	UpdatedAt    time.Time
	RawBody      []byte                      // Verbatim raw source bytes (e.g. Pi JSONL / ATIF) or lossless canonical UTF-8 transcript in pm_sources (M0)
	Turns        []Turn                      // Projected into pm_projections (M0) + pm_hg_artifacts/hyperedges/checkpoints (E)
	ContextEdits []ContextEditSpec           // Optional append-only context edits affecting subsequent Vis(m)
	Delegations  []DelegationSpec            // Optional subagent delegation edges persisted into pm_hg_delegations
	Lifted       *tracelift.LiftedTrajectory // Optional lossless 1:1 tracelift payload (ATIF-v1.x / Tree-JSONL)
	Metadata     map[string]any
}

// DiscoveredItem describes one candidate session artifact found on disk or in SQLite.
type DiscoveredItem struct {
	SourceKind string
	SourceKey  string // file path or conversation_id
	MtimeNs    int64
	ByteSize   int64
	Workspace  string
}

// SessionAdapter is Extension Point #3: any new coding agent or local document source implements this.
type SessionAdapter interface {
	Name() string
	DisplayName() string
	Format() string
	DefaultDir() string
	Discover(ctx context.Context, rootDir string, limit int) ([]DiscoveredItem, error)
	Parse(ctx context.Context, rootDir string, item DiscoveredItem) (*NormalizedSession, error)
}

// ImportReport summarizes an import run across one or more adapters.
type ImportReport struct {
	StartedAt  time.Time      `json:"started_at"`
	DurationMs float64        `json:"duration_ms"`
	Scanned    int            `json:"scanned"`
	Imported   int            `json:"imported"`
	Skipped    int            `json:"skipped"`
	Errors     int            `json:"errors"`
	BySource   map[string]int `json:"by_source"`
	ErrorMsgs  []string       `json:"error_msgs,omitempty"`
}

// Manager coordinates registered SessionAdapters, incremental cursors, and optional fsnotify watching.
type Manager struct {
	store             *store.Store
	dirs              map[string]string
	excludeWorkspaces []string

	mu                  sync.RWMutex
	adapters            map[string]SessionAdapter
	watching            bool
	stopCh              chan struct{}
	incrementalDisabled bool
	incStats            IncrementalStats
}

// NewManager creates a Manager pre-registered with pi, codex, claude, agy, and atif adapters.
func NewManager(s *store.Store, srcCfg config.SourcesConfig) *Manager {
	m := &Manager{
		store: s,
		dirs: map[string]string{
			"pi":     srcCfg.PiDir,
			"codex":  srcCfg.CodexDir,
			"claude": srcCfg.ClaudeDir,
			"agy":    srcCfg.AgyDir,
			"atif":   srcCfg.AtifDir,
		},
		excludeWorkspaces: append([]string(nil), srcCfg.ExcludeWorkspaces...),
		adapters:          map[string]SessionAdapter{},
	}
	m.Register(NewPiAdapter(srcCfg.PiDir))
	m.Register(NewCodexAdapter(srcCfg.CodexDir))
	m.Register(NewClaudeAdapter(srcCfg.ClaudeDir))
	m.Register(NewAgyAdapter(srcCfg.AgyDir))
	m.Register(NewATIFAdapter(srcCfg.AtifDir))
	return m
}

// Register installs a SessionAdapter and advertises it in the Store's adapter registry.
func (m *Manager) Register(a SessionAdapter) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.adapters[a.Name()] = a
	dir := m.dirs[a.Name()]
	if dir == "" {
		dir = a.DefaultDir()
		m.dirs[a.Name()] = dir
	}
	m.store.RegisterAdapterInfo(store.AdapterInfo{
		Name:        a.Name(),
		DisplayName: a.DisplayName(),
		DefaultPath: dir,
		Format:      a.Format(),
	})
}

// Import runs incremental import for sourceKind ("all" or specific adapter name), capped at limitPerSource if >0.
func (m *Manager) Import(ctx context.Context, sourceKind string, limitPerSource int) (ImportReport, error) {
	start := time.Now()
	rep := ImportReport{
		StartedAt: start,
		BySource:  map[string]int{},
	}
	m.mu.RLock()
	var targets []SessionAdapter
	if sourceKind == "" || sourceKind == "all" {
		names := make([]string, 0, len(m.adapters))
		for k := range m.adapters {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			targets = append(targets, m.adapters[k])
		}
	} else if a, ok := m.adapters[sourceKind]; ok {
		targets = []SessionAdapter{a}
	} else {
		m.mu.RUnlock()
		return rep, fmt.Errorf("unknown session adapter %q", sourceKind)
	}
	m.mu.RUnlock()

	refMap := map[string]delegationTarget{}
	var pendingDelegations []pendingDelegationBatch

	for _, a := range targets {
		dir := m.dirs[a.Name()]
		if dir == "" {
			dir = a.DefaultDir()
		}
		if _, err := os.Stat(dir); err != nil {
			continue
		}
		// Discover ALL candidates newest-first so limitPerSource caps only pending/changed items
		// and successive batches drain older sessions cleanly.
		items, err := a.Discover(ctx, dir, 0)
		if err != nil {
			rep.Errors++
			rep.ErrorMsgs = append(rep.ErrorMsgs, fmt.Sprintf("%s discover: %v", a.Name(), err))
			continue
		}
		processedForSource := 0
		for _, it := range items {
			if ctx.Err() != nil {
				break
			}
			if limitPerSource > 0 && processedForSource >= limitPerSource {
				break
			}
			rep.Scanned++
			if m.isExcludedWorkspace(it.Workspace) {
				rep.Skipped++
				continue
			}
			cur, exists, err := m.store.GetSyncCursor(ctx, a.Name(), it.SourceKey)
			legacyEmptyHash := exists && (cur.ContentHash == "" || cur.ContentHash == emptySHA256)
			if err == nil && exists && !legacyEmptyHash && cur.MtimeNs == it.MtimeNs && cur.ByteSize == it.ByteSize && it.MtimeNs > 0 {
				rep.Skipped++
				continue
			}

			// Fast incremental path: when an adapter supports verified prefix-tail parsing and the file
			// strictly grew beyond the last checkpointed prefix, parse ONLY the newly appended bytes
			// and write ONLY suffix projections/artifacts/hyperedges.
			if !m.isIncrementalReuseDisabled() {
				if incAdapter, ok := a.(IncrementalSessionAdapter); ok {
					cp, hasCP, cpErr := m.store.GetIngestCheckpointBySourceKey(ctx, a.Name(), it.SourceKey)
					if cpErr == nil && hasCP && cp.RawBytes > 0 && it.ByteSize > cp.RawBytes {
						inc, incOK, incParseErr := incAdapter.ParseAppend(ctx, dir, it, cp)
						if incParseErr == nil && incOK && inc != nil {
							if m.isExcludedWorkspace(inc.Workspace) {
								rep.Skipped++
								continue
							}
							hash := store.SHA256Hex(inc.RawBody)
							if exists && !legacyEmptyHash && cur.ContentHash == hash && hash != "" {
								rep.Skipped++
								_ = m.store.PutSyncCursor(ctx, store.SyncCursor{
									SourceKind: a.Name(), SourceKey: it.SourceKey, MtimeNs: it.MtimeNs, ByteSize: it.ByteSize, ContentHash: hash, StepCursor: cp.TurnCount + len(inc.SuffixSpans),
								})
								continue
							}
							ing, applied, ingErr := m.ingestIncrementalAppend(ctx, inc)
							if ingErr != nil {
								if errors.Is(ingErr, store.ErrSourceWithdrawn) {
									rep.Skipped++
									continue
								}
								rep.Errors++
								if len(rep.ErrorMsgs) < 20 {
									rep.ErrorMsgs = append(rep.ErrorMsgs, fmt.Sprintf("%s ingest %s: %v", a.Name(), inc.RawThreadID, ingErr))
								}
								continue
							}
							if applied {
								processedForSource++
								registerDelegationRefs(refMap, it.SourceKey, &NormalizedSession{
									ThreadID:   inc.RawThreadID,
									SourceKind: inc.SourceKind,
									SourcePath: inc.SourcePath,
								}, ing.sessionID, ing.lastActiveOutID)
								_ = m.store.PutSyncCursor(ctx, store.SyncCursor{
									SourceKind:  a.Name(),
									SourceKey:   it.SourceKey,
									MtimeNs:     it.MtimeNs,
									ByteSize:    it.ByteSize,
									ContentHash: hash,
									StepCursor:  cp.TurnCount + len(inc.SuffixSpans),
								})
								rep.Imported++
								rep.BySource[a.Name()]++
								continue
							}
						}
					}
				}
			}

			sess, err := a.Parse(ctx, dir, it)
			if err != nil {
				rep.Errors++
				if len(rep.ErrorMsgs) < 20 {
					rep.ErrorMsgs = append(rep.ErrorMsgs, fmt.Sprintf("%s parse %s: %v", a.Name(), filepath.Base(it.SourceKey), err))
				}
				continue
			}
			hasLifted := sess != nil && sess.Lifted != nil && len(sess.Lifted.Projections) > 0
			if sess == nil || (len(sess.Turns) == 0 && !hasLifted) {
				rep.Skipped++
				_ = m.store.PutSyncCursor(ctx, store.SyncCursor{
					SourceKind: a.Name(), SourceKey: it.SourceKey, MtimeNs: it.MtimeNs, ByteSize: it.ByteSize,
				})
				continue
			}
			if m.isExcludedWorkspace(sess.Workspace) {
				rep.Skipped++
				continue
			}
			// Build/preserve M0 source BEFORE computing content hash so appended turns never match an empty hash.
			rawBody := sess.RawBody
			if sess.Lifted == nil {
				rawBody, _ = buildCanonicalTranscript(sess)
				sess.RawBody = rawBody
			}
			hash := store.SHA256Hex(rawBody)
			if exists && !legacyEmptyHash && cur.ContentHash == hash && hash != "" {
				rep.Skipped++
				_ = m.store.PutSyncCursor(ctx, store.SyncCursor{
					SourceKind: a.Name(), SourceKey: it.SourceKey, MtimeNs: it.MtimeNs, ByteSize: it.ByteSize, ContentHash: hash, StepCursor: len(sess.Turns),
				})
				continue
			}
			processedForSource++
			ing, err := m.ingestSessionInternal(ctx, sess)
			if err != nil {
				if errors.Is(err, store.ErrSourceWithdrawn) {
					rep.Skipped++
					continue
				}
				rep.Errors++
				if len(rep.ErrorMsgs) < 20 {
					rep.ErrorMsgs = append(rep.ErrorMsgs, fmt.Sprintf("%s ingest %s: %v", a.Name(), sess.ThreadID, err))
				}
				continue
			}
			registerDelegationRefs(refMap, it.SourceKey, sess, ing.sessionID, ing.lastActiveOutID)
			if len(sess.Delegations) > 0 {
				pendingDelegations = append(pendingDelegations, pendingDelegationBatch{
					parentSessionID:  ing.sessionID,
					delegations:      sess.Delegations,
					callArtByCallKey: ing.callArtByCallKey,
					returnByCallKey:  ing.returnByCallKey,
				})
			}
			// Only advance cursor AFTER M0, E, and sm_threads have all succeeded.
			_ = m.store.PutSyncCursor(ctx, store.SyncCursor{
				SourceKind:  a.Name(),
				SourceKey:   it.SourceKey,
				MtimeNs:     it.MtimeNs,
				ByteSize:    it.ByteSize,
				ContentHash: hash,
				StepCursor:  len(sess.Turns),
			})
			rep.Imported++
			rep.BySource[a.Name()]++
		}
	}
	// Second-pass batch delegation resolution so parent -> child pm_hg_delegations link regardless of discovery order.
	for _, pd := range pendingDelegations {
		if err := m.persistDelegations(ctx, pd.parentSessionID, pd.delegations, pd.callArtByCallKey, pd.returnByCallKey, refMap); err != nil {
			rep.Errors++
			if len(rep.ErrorMsgs) < 20 {
				rep.ErrorMsgs = append(rep.ErrorMsgs, fmt.Sprintf("delegation %s: %v", pd.parentSessionID, err))
			}
		}
	}
	rep.DurationMs = float64(time.Since(start).Milliseconds())
	_ = m.store.RecordJob(ctx, store.Job{
		Kind:    "import",
		Status:  "done",
		Target:  sourceKind,
		Summary: fmt.Sprintf("scanned=%d imported=%d skipped=%d errors=%d", rep.Scanned, rep.Imported, rep.Skipped, rep.Errors),
	})
	return rep, nil
}

type canonicalSpan struct {
	start int
	end   int
	turn  Turn
}

// buildCanonicalTranscript preserves verbatim RawBody + byte windows when supplied by the adapter (e.g. Pi JSONL),
// and otherwise builds a lossless UTF-8 transcript across ALL turns with zero turn-count or character truncation.
func buildCanonicalTranscript(sess *NormalizedSession) ([]byte, []canonicalSpan) {
	if len(sess.RawBody) > 0 && hasValidRawSpans(sess.RawBody, sess.Turns) {
		spans := make([]canonicalSpan, 0, len(sess.Turns))
		for _, t := range sess.Turns {
			spans = append(spans, canonicalSpan{start: t.RawStart, end: t.RawEnd, turn: t})
		}
		return sess.RawBody, spans
	}

	var buf bytes.Buffer
	spans := make([]canonicalSpan, 0, len(sess.Turns))
	for i, t := range sess.Turns {
		start := buf.Len()
		body := strings.TrimSpace(t.Body)
		role := t.Role
		if role == "" {
			role = "user"
		}
		line := fmt.Sprintf("[%s step=%d] %s\n", role, i+1, body)
		buf.WriteString(line)
		end := buf.Len()
		t.Body = body
		spans = append(spans, canonicalSpan{start: start, end: end, turn: t})
	}
	rawBody := buf.Bytes()
	if len(rawBody) == 0 {
		rawBody = sess.RawBody
	}
	return rawBody, spans
}

func hasValidRawSpans(raw []byte, turns []Turn) bool {
	if len(turns) == 0 {
		return false
	}
	for _, t := range turns {
		if t.RawStart < 0 || t.RawEnd <= t.RawStart || t.RawEnd > len(raw) {
			return false
		}
	}
	return true
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func isTsvectorLimitExceeded(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "54000"
}

// maxProjectionTSVBytes bounds each individual pm_projections.body fed into PostgreSQL's
// GENERATED ALWAYS AS (to_tsvector('simple', body)) STORED column (1 MiB tsvector cap).
// Oversized raw spans keep their exact [sp.start, sp.end) byte window and SHA-256 digest on
// the root projection while splitting full searchable text across depth-1 child chunk projections.
const (
	maxProjectionTSVBytes   = 96 * 1024
	maxChildProjectionBytes = 48 * 1024 // keeps token count well under PostgreSQL tsvector MAXSTRPOS (16,383) so compound_identifiers stay phrase-searchable
)

type plannedArtifact struct {
	idx              int
	step             int
	subIdx           int
	entryID          string
	parentEntryID    string
	hasExplicitTree  bool
	batchKey         string
	artID            string
	projID           string
	kind             pgstore.HGKind
	role             string
	callID           string
	toolName         string
	isError          *bool
	isMeta           bool
	branchState      string
	body             string
	firstKeptEntryID string
	fromEntryID      string
	tokensBefore     int
}

type plannedNode struct {
	nodeIdx          int
	step             int
	entryID          string
	parentEntryID    string
	hasExplicitTree  bool
	kind             pgstore.HGKind // HGMessage/HGToolCall invocation batch, HGToolReturn, or HGCheckpoint
	branchState      string
	arts             []plannedArtifact
	firstKeptEntryID string
	fromEntryID      string
}

type delegationTarget struct {
	sessionID       string
	childTerminalID string
}

type pendingDelegationBatch struct {
	parentSessionID  string
	delegations      []DelegationSpec
	callArtByCallKey map[string]string
	returnByCallKey  map[string][]plannedArtifact
}

type ingestOutcome struct {
	sessionID        string
	lastActiveOutID  string
	callArtByCallKey map[string]string
	returnByCallKey  map[string][]plannedArtifact
}

func normalizeTurnBranchState(s string) string {
	if strings.EqualFold(strings.TrimSpace(s), pgstore.BranchInactive) {
		return pgstore.BranchInactive
	}
	return pgstore.BranchActive
}

func registerDelegationRefs(refMap map[string]delegationTarget, sourceKey string, sess *NormalizedSession, sessionID, terminalID string) {
	if refMap == nil || sessionID == "" {
		return
	}
	tgt := delegationTarget{sessionID: sessionID, childTerminalID: terminalID}
	add := func(k string) {
		k = strings.TrimSpace(k)
		if k != "" {
			refMap[k] = tgt
		}
	}
	add(sessionID)
	if sourceKey != "" {
		add(sourceKey)
		add(filepath.Clean(sourceKey))
		add(filepath.Base(sourceKey))
	}
	if sess != nil {
		add(sess.ThreadID)
		add(sess.SourceKind + ":" + sess.ThreadID)
		if sess.SourcePath != "" {
			add(sess.SourcePath)
			add(filepath.Clean(sess.SourcePath))
			add(filepath.Base(sess.SourcePath))
		}
		if sess.Lifted != nil && sess.Lifted.SessionID != "" {
			add(sess.Lifted.SessionID)
		}
	}
}

type ToolOutcomeMeta struct {
	CallArtifactID   string `json:"call_artifact_id,omitempty"`
	ReturnArtifactID string `json:"return_artifact_id"`
	ToolName         string `json:"tool_name,omitempty"`
	CallID           string `json:"call_id,omitempty"`
	IsError          bool   `json:"is_error"`
}

// IngestSession writes a NormalizedSession into SMASH Layer M0 (pm_sources + pm_projections),
// Layer E (pm_hg_artifacts + pm_hg_hyperedges + paired pm_hg_fn_edges + pm_hg_checkpoints + pm_hg_delegations),
// and companion sm_threads.
func (m *Manager) IngestSession(ctx context.Context, sess *NormalizedSession) error {
	ing, err := m.ingestSessionInternal(ctx, sess)
	if err != nil {
		return err
	}
	if len(sess.Delegations) > 0 {
		if err := m.persistDelegations(ctx, ing.sessionID, sess.Delegations, ing.callArtByCallKey, ing.returnByCallKey, nil); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) ingestSessionInternal(ctx context.Context, sess *NormalizedSession) (ingestOutcome, error) {
	if sess == nil || sess.ThreadID == "" {
		return ingestOutcome{}, fmt.Errorf("empty session")
	}
	if sess.Lifted != nil {
		return m.ingestLiftedSession(ctx, sess)
	}
	piTip := extractPiParseTip(sess.Metadata)
	totalTurns := len(sess.Turns)
	rawBody, spans := buildCanonicalTranscript(sess)
	sess.RawBody = rawBody

	canonicalThreadID := sess.SourceKind + ":" + sess.ThreadID
	fullSHA := store.SHA256Hex(rawBody)
	revSuffix := fullSHA[:8]
	baseSourceID := "src-" + sanitizeID(sess.SourceKind+"-"+sess.ThreadID)

	tx, err := m.store.DB().Begin(ctx)
	if err != nil {
		return ingestOutcome{}, err
	}
	defer tx.Rollback(ctx)

	if err := m.store.LockThreadTx(ctx, tx, canonicalThreadID); err != nil {
		return ingestOutcome{}, err
	}

	previous, curSess, curWS, headExists, err := m.store.ThreadHeadTx(ctx, tx, canonicalThreadID)
	if err != nil {
		return ingestOutcome{}, err
	}
	// Refuse to silently resurrect a withdrawn M0 source (including any reused prefix source) on ordinary re-ingestion.
	if err := m.checkThreadSourcesNotWithdrawnTx(ctx, tx, canonicalThreadID, baseSourceID, previous); err != nil {
		return ingestOutcome{}, err
	}

	hadCP := false
	if !m.isIncrementalReuseDisabled() {
		incOut, threadObj, suffixBytes, usedInc, seenCP, incErr := m.tryIncrementalIngestFromFullTx(ctx, tx, sess, rawBody, spans, previous, curSess, curWS, headExists, piTip)
		if incErr != nil {
			return ingestOutcome{}, incErr
		}
		hadCP = seenCP
		if usedInc {
			if err := tx.Commit(ctx); err != nil {
				return ingestOutcome{}, err
			}
			m.store.PostUpsertThread(ctx, threadObj)
			m.recordIncrementalReuse(suffixBytes)
			return incOut, nil
		}
	}

	// Group co-emitted invocation turns (same non-empty BatchID with Kind in {HGMessage, HGToolCall})
	// into a single logical execution step so parallel tool calls share one Hyperedge Out(m).
	// Compute deterministic base planSuffix over rawBody digest + planned layout, then verify
	// inside the atomic tx that the resulting (session_id, projection_id) is unused — minting a
	// fresh generation suffix whenever an earlier session with the same base hash was grown or
	// superseded (e.g. exact rewind 4->6->4 and subsequent re-fork).
	sanThread := sanitizeID(sess.ThreadID)
	sanKindThread := sanitizeID(sess.SourceKind + "-" + sess.ThreadID)
	var planSig strings.Builder
	planSig.WriteString("v2|")
	planSig.WriteString(fullSHA)
	tmpStep := 0
	lastBatch := ""
	lastEmittable := false
	for _, sp := range spans {
		k := sp.turn.Kind
		if k == "" {
			k = pgstore.HGMessage
		}
		em := k == pgstore.HGMessage || k == pgstore.HGToolCall
		bk := ""
		if em && sp.turn.BatchID != "" {
			bk = sp.turn.BatchID
		}
		if bk == "" || !lastEmittable || bk != lastBatch {
			tmpStep++
		}
		lastBatch = bk
		lastEmittable = em
		fmt.Fprintf(&planSig, "|%d:%s:%d:%d", tmpStep, k, sp.start, sp.end)
	}
	basePlanSig := planSig.String()
	planSuffix := store.SHA256Hex([]byte(basePlanSig))[:8]
	sessionID := "sess-" + sanKindThread + "-" + planSuffix

	// Exact idempotent replay of the already-published head session (same bytes, turns, workspace, tip).
	if headExists && len(sess.Delegations) == 0 && curSess == sessionID &&
		store.NormalizeWorkspacePath(curWS) == store.NormalizeWorkspacePath(sess.Workspace) {
		if cp, okCP, cpErr := m.store.GetIngestCheckpointTx(ctx, tx, canonicalThreadID); cpErr == nil && okCP &&
			cp.SessionID == sessionID && cp.RawSHA256 == fullSHA && cp.TurnCount == totalTurns && cp.LastStep == tmpStep {
			if tipOK, tipErr := m.store.VerifySessionTipTx(ctx, tx, sessionID, cp.ArtifactCount, cp.LastStep, cp.LastEmittedEdge); tipErr == nil && tipOK {
				return ingestOutcome{sessionID: sessionID}, nil
			}
		}
	}

	for gen := 0; ; gen++ {
		firstProj := ""
		if len(spans) > 0 {
			firstProj = fmt.Sprintf("proj-%s-%s-s0001-00", sanThread, planSuffix)
		}
		exists, err := m.store.SessionOrProjectionExistsTx(ctx, tx, sessionID, firstProj)
		if err != nil {
			return ingestOutcome{}, err
		}
		if !exists {
			break
		}
		planSuffix = store.SHA256Hex([]byte(fmt.Sprintf("%s|gen:%d", basePlanSig, gen+1)))[:8]
		sessionID = "sess-" + sanKindThread + "-" + planSuffix
	}

	sourceID, err := m.allocateUniqueSourceIDTx(ctx, tx, baseSourceID, previous, revSuffix, planSuffix)
	if err != nil {
		return ingestOutcome{}, err
	}

	txPG := m.store.PG().WithTx(tx)

	// 1. M0 source (immutable byte-anchored root, inside atomic tx).
	if err := txPG.PutSource(ctx, m.store.Scope(), sourceID, rawBody); err != nil {
		return ingestOutcome{}, fmt.Errorf("PutSource %s: %w", sourceID, err)
	}

	var nodes []plannedNode
	step := 0
	for i, sp := range spans {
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
			entryID = fmt.Sprintf("__turn_%d", i+1)
		}
		parentID := sp.turn.ParentEntryID
		if !sp.turn.HasExplicitTree && len(nodes) > 0 {
			parentID = nodes[len(nodes)-1].entryID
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
					branchState:     normalizeTurnBranchState(sp.turn.BranchState),
					body:            sp.turn.Body,
				})
				continue
			}
		}

		step++
		projID := fmt.Sprintf("proj-%s-%s-s%04d-00", sanThread, planSuffix, step)
		artID := fmt.Sprintf("art-%s-%s-s%04d-00", sanThread, planSuffix, step)
		bState := normalizeTurnBranchState(sp.turn.BranchState)
		pa := plannedArtifact{
			idx:              i,
			step:             step,
			subIdx:           0,
			entryID:          entryID,
			parentEntryID:    parentID,
			hasExplicitTree:  sp.turn.HasExplicitTree,
			batchKey:         batchKey,
			artID:            artID,
			projID:           projID,
			kind:             kind,
			role:             sp.turn.Role,
			callID:           sp.turn.CallID,
			toolName:         sp.turn.ToolName,
			isError:          sp.turn.IsError,
			isMeta:           sp.turn.IsMeta,
			branchState:      bState,
			body:             sp.turn.Body,
			firstKeptEntryID: sp.turn.FirstKeptEntryID,
			fromEntryID:      sp.turn.FromEntryID,
			tokensBefore:     sp.turn.TokensBefore,
		}
		nodes = append(nodes, plannedNode{
			nodeIdx:          len(nodes),
			step:             step,
			entryID:          entryID,
			parentEntryID:    parentID,
			hasExplicitTree:  sp.turn.HasExplicitTree,
			kind:             kind,
			branchState:      bState,
			arts:             []plannedArtifact{pa},
			firstKeptEntryID: sp.turn.FirstKeptEntryID,
			fromEntryID:      sp.turn.FromEntryID,
		})
	}

	// 2. Pass 1: Persist ALL M0 projections (with cross-projection chunking for >96 KiB / base64 records)
	// and ALL Layer-E artifacts losslessly.
	returnByCallKey := map[string][]plannedArtifact{}
	callArtByCallKey := map[string]string{}
	totalArtifacts := 0
	for _, nd := range nodes {
		for _, pa := range nd.arts {
			sp := spans[pa.idx]
			if err := m.persistTurnProjectionsTx(ctx, txPG, sourceID, rawBody, pa, sp); err != nil {
				return ingestOutcome{}, err
			}

			ents := sp.turn.Entities
			if len(ents) == 0 {
				ents = deriveTurnEntities(pa.toolName, pa.body)
			}
			bodySafe := pgTextSafe(pa.body)
			entsSafe := make([]string, len(ents))
			for i, e := range ents {
				entsSafe[i] = pgTextSafe(e)
			}
			if err := txPG.PutArtifact(ctx, m.store.Scope(), sessionID, pgstore.HGArtifact{
				ID:           pa.artID,
				Kind:         pa.kind,
				Step:         pa.step,
				Body:         bodySafe,
				Entities:     entsSafe,
				ProjectionID: pa.projID,
			}); err != nil {
				return ingestOutcome{}, fmt.Errorf("PutArtifact %s: %w", pa.artID, err)
			}
			totalArtifacts++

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

	// Index nodes by entryID for ancestor-chain traversal (supporting branching, compaction, and context_edit).
	nodeByEntryID := make(map[string]int, len(nodes))
	for i, nd := range nodes {
		if _, exists := nodeByEntryID[nd.entryID]; !exists {
			nodeByEntryID[nd.entryID] = i
		}
	}

	// Map context_edit omissions to the node index after which they take effect.
	omittedAfterStep := map[string]int{} // targetEntryID -> effective after step
	for _, ce := range sess.ContextEdits {
		if !ce.Omit || ce.TargetEntryID == "" {
			continue
		}
		effStep := 0
		if pIdx, ok := nodeByEntryID[ce.ParentEntryID]; ok {
			effStep = nodes[pIdx].step
		}
		if prev, exists := omittedAfterStep[ce.TargetEntryID]; !exists || effStep < prev {
			omittedAfterStep[ce.TargetEntryID] = effStep
		}
	}

	ancestorChain := func(idx int) []int {
		var rev []int
		seen := map[int]bool{idx: true}
		cur := nodes[idx]
		for cur.parentEntryID != "" {
			pIdx, ok := nodeByEntryID[cur.parentEntryID]
			if !ok || seen[pIdx] || nodes[pIdx].step >= nodes[idx].step {
				break
			}
			seen[pIdx] = true
			rev = append(rev, pIdx)
			cur = nodes[pIdx]
		}
		for l, r := 0, len(rev)-1; l < r; l, r = l+1, r-1 {
			rev[l], rev[r] = rev[r], rev[l]
		}
		// If a branch_summary references fromEntryID, include its pre-step branch ancestors before the summary.
		if nodes[idx].fromEntryID != "" {
			if fIdx, ok := nodeByEntryID[nodes[idx].fromEntryID]; ok && !seen[fIdx] && nodes[fIdx].step < nodes[idx].step {
				var branchRev []int
				bCur := fIdx
				for !seen[bCur] && nodes[bCur].step < nodes[idx].step {
					seen[bCur] = true
					branchRev = append(branchRev, bCur)
					if nodes[bCur].parentEntryID == "" {
						break
					}
					nextIdx, ok2 := nodeByEntryID[nodes[bCur].parentEntryID]
					if !ok2 {
						break
					}
					bCur = nextIdx
				}
				for l, r := len(branchRev)-1, 0; l >= r; l-- {
					rev = append(rev, branchRev[l])
				}
			}
		}
		return rev
	}

	// 3. Pass 2: Append grounded compaction checkpoints (pm_hg_checkpoints) and causal hyperedges (pm_hg_hyperedges)
	// using the true visible set Vis(m) (respecting branch ancestry, compaction windows, and context_edit omissions).
	// For linear/branch/ReAct continuations without intervening checkpoints or new omissions, construct O(1)
	// HyperedgeVisSpec deltas directly against the nearest ancestor hyperedge instead of re-expanding all ancestors.
	checkpointIDByNode := map[int]string{}
	checkpointRev := 0
	usedReturn := map[string]bool{}
	var toolOutcomes []ToolOutcomeMeta
	lastActiveOutID := ""

	omitSteps := make([]int, 0, len(omittedAfterStep))
	for _, st := range omittedAfterStep {
		omitSteps = append(omitSteps, st)
	}
	hasOmitBetween := func(baseStep, curStep int) bool {
		for _, st := range omitSteps {
			if baseStep <= st && st < curStep {
				return true
			}
		}
		return false
	}
	emittedEdgeIDByNode := make(map[int]string, len(nodes))
	emittedOutIDsByNode := make(map[int][]string, len(nodes))

	tryIncrementalVisSpec := func(idx int) *pgstore.HyperedgeVisSpec {
		nd := nodes[idx]
		if nd.fromEntryID != "" || nd.parentEntryID == "" {
			return nil
		}
		seenWalk := map[int]bool{idx: true}
		var betweenNodes []int
		curParent := nd.parentEntryID
		baseNodeIdx := -1
		for curParent != "" {
			pIdx, ok := nodeByEntryID[curParent]
			if !ok || seenWalk[pIdx] || pIdx >= idx || nodes[pIdx].step >= nd.step {
				return nil
			}
			seenWalk[pIdx] = true
			if checkpointIDByNode[pIdx] != "" {
				return nil
			}
			if emittedEdgeIDByNode[pIdx] != "" {
				baseNodeIdx = pIdx
				break
			}
			betweenNodes = append(betweenNodes, pIdx)
			curParent = nodes[pIdx].parentEntryID
		}
		if baseNodeIdx < 0 {
			return nil
		}
		baseNode := nodes[baseNodeIdx]
		if baseNode.fromEntryID != "" || baseNode.branchState != nd.branchState {
			return nil
		}
		if hasOmitBetween(baseNode.step, nd.step) {
			return nil
		}

		baseEdgeID := emittedEdgeIDByNode[baseNodeIdx]
		baseOuts := emittedOutIDsByNode[baseNodeIdx]
		baseOutSet := make(map[string]bool, len(baseOuts))
		for _, oa := range baseOuts {
			baseOutSet[oa] = true
		}

		wantFromBase := map[string]bool{}
		if omitAfter, omitted := omittedAfterStep[baseNode.entryID]; !(omitted && nd.step > omitAfter && baseNode.step <= omitAfter) {
			for _, va := range baseNode.arts {
				if va.step >= nd.step || va.isMeta {
					continue
				}
				if nd.branchState == pgstore.BranchActive && va.branchState == pgstore.BranchInactive {
					continue
				}
				wantFromBase[va.artID] = true
			}
		}

		var betweenVis []string
		seenExtra := map[string]bool{}
		for i := len(betweenNodes) - 1; i >= 0; i-- {
			bn := nodes[betweenNodes[i]]
			if omitAfter, omitted := omittedAfterStep[bn.entryID]; omitted && nd.step > omitAfter && bn.step <= omitAfter {
				continue
			}
			for _, va := range bn.arts {
				if va.step >= nd.step || va.isMeta || seenExtra[va.artID] || wantFromBase[va.artID] {
					continue
				}
				if nd.branchState == pgstore.BranchActive && va.branchState == pgstore.BranchInactive {
					continue
				}
				seenExtra[va.artID] = true
				betweenVis = append(betweenVis, va.artID)
			}
		}

		// Compare include_base_out=true vs include_base_out=false and choose minimum delta size.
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

	for idx, nd := range nodes {
		if nd.kind == pgstore.HGCheckpoint {
			anc := ancestorChain(idx)
			cpArt := nd.arts[0]
			if strings.TrimSpace(cpArt.body) == "" || len(anc) == 0 {
				continue
			}
			// Determine pre-compaction summarized slice vs kept slice (matching Pi buildContextEntries).
			fkPos := -1
			if nd.firstKeptEntryID != "" {
				for pos, aIdx := range anc {
					if nodes[aIdx].entryID == nd.firstKeptEntryID {
						fkPos = pos
						break
					}
				}
			}
			summarizedNodes := anc
			if fkPos > 0 {
				summarizedNodes = anc[:fkPos]
			}
			var summarizedArtIDs []string
			var subgraphMaterial strings.Builder
			seenRef := map[string]bool{}
			for _, aIdx := range summarizedNodes {
				for _, a := range nodes[aIdx].arts {
					if a.step >= cpArt.step || seenRef[a.artID] || a.isMeta {
						continue
					}
					if nd.branchState == pgstore.BranchActive && a.branchState == pgstore.BranchInactive {
						continue
					}
					seenRef[a.artID] = true
					summarizedArtIDs = append(summarizedArtIDs, a.artID)
					subgraphMaterial.WriteString(a.projID)
					subgraphMaterial.WriteByte('\n')
				}
			}
			if len(summarizedArtIDs) == 0 {
				continue
			}
			prevCkptID := ""
			for pos := len(anc) - 1; pos >= 0; pos-- {
				if cid, ok := checkpointIDByNode[anc[pos]]; ok {
					prevCkptID = cid
					break
				}
			}

			checkpointRev++
			ckptID := fmt.Sprintf("ckpt-%s-%s-%d", sanThread, planSuffix, checkpointRev)
			lastRef := summarizedArtIDs[len(summarizedArtIDs)-1]
			var frontier []string
			if len(summarizedArtIDs) > 1 {
				frontier = append(frontier, summarizedArtIDs[:len(summarizedArtIDs)-1]...)
			}
			sumHash := sha256.Sum256([]byte(cpArt.body))
			covHash := sha256.Sum256([]byte(subgraphMaterial.String()))
			if err := txPG.AppendCheckpoint(ctx, m.store.Scope(), sessionID, pgstore.Checkpoint{
				ID:                  ckptID,
				Revision:            checkpointRev,
				PrevCheckpointID:    prevCkptID,
				SummaryArtifactID:   cpArt.artID,
				SummarySHA256:       sumHash[:],
				CoveredSubgraphHash: covHash[:],
				LastMessageRef:      lastRef,
				FrontierRefs:        frontier,
			}); err != nil {
				return ingestOutcome{}, fmt.Errorf("AppendCheckpoint %s: %w", ckptID, err)
			}
			checkpointIDByNode[idx] = ckptID
			continue
		}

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
			}
			continue
		}

		if nd.kind != pgstore.HGMessage && nd.kind != pgstore.HGToolCall {
			continue
		}

		var outIDs []string
		var fnEdges []pgstore.FnEdge
		for _, oa := range nd.arts {
			if oa.kind != pgstore.HGMessage && oa.kind != pgstore.HGToolCall {
				continue
			}
			outIDs = append(outIDs, oa.artID)
			if nd.branchState == pgstore.BranchActive {
				lastActiveOutID = oa.artID
			}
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

		he := pgstore.Hyperedge{
			ID:          fmt.Sprintf("he-%s-%s-%d", sanThread, planSuffix, nd.step),
			Step:        nd.step,
			BranchState: nd.branchState,
			Out:         outIDs,
			FnEdges:     fnEdges,
		}

		if visSpec := tryIncrementalVisSpec(idx); visSpec != nil {
			he.VisSpec = visSpec
		} else {
			// Exact fallback: expand full ancestorChain (handles root turns, compaction checkpoints,
			// context_edit activation boundaries, branch_summary fromEntryID, and branch transitions).
			// pgstore.AppendHyperedge still auto-compacts when a smaller prior base exists.
			anc := ancestorChain(idx)
			latestCPPos := -1
			for pos := len(anc) - 1; pos >= 0; pos-- {
				if _, ok := checkpointIDByNode[anc[pos]]; ok {
					latestCPPos = pos
					break
				}
			}

			var visibleNodeIdxs []int
			if latestCPPos < 0 {
				visibleNodeIdxs = anc
			} else {
				cpNode := nodes[anc[latestCPPos]]
				visibleNodeIdxs = append(visibleNodeIdxs, anc[latestCPPos])
				if cpNode.firstKeptEntryID != "" {
					foundKept := false
					for pos := 0; pos < latestCPPos; pos++ {
						if nodes[anc[pos]].entryID == cpNode.firstKeptEntryID {
							foundKept = true
						}
						if foundKept && nodes[anc[pos]].kind != pgstore.HGCheckpoint {
							visibleNodeIdxs = append(visibleNodeIdxs, anc[pos])
						}
					}
				}
				for pos := latestCPPos + 1; pos < len(anc); pos++ {
					if nodes[anc[pos]].kind != pgstore.HGCheckpoint {
						visibleNodeIdxs = append(visibleNodeIdxs, anc[pos])
					}
				}
			}

			var visIDs []string
			seenVis := map[string]bool{}
			for _, vIdx := range visibleNodeIdxs {
				vNode := nodes[vIdx]
				if omitAfter, omitted := omittedAfterStep[vNode.entryID]; omitted && nd.step > omitAfter && vNode.step <= omitAfter {
					continue
				}
				for _, va := range vNode.arts {
					if va.step >= nd.step || seenVis[va.artID] || va.isMeta {
						continue
					}
					if nd.branchState == pgstore.BranchActive && va.branchState == pgstore.BranchInactive {
						continue
					}
					seenVis[va.artID] = true
					visIDs = append(visIDs, va.artID)
				}
			}
			he.Vis = visIDs
		}

		if err := txPG.AppendHyperedge(ctx, m.store.Scope(), sessionID, he); err != nil {
			return ingestOutcome{}, fmt.Errorf("AppendHyperedge %s: %w", he.ID, err)
		}
		emittedEdgeIDByNode[idx] = he.ID
		emittedOutIDsByNode[idx] = outIDs
	}

	if sess.Metadata == nil {
		sess.Metadata = map[string]any{}
	}
	sess.Metadata["compaction_checkpoints"] = checkpointRev
	if len(toolOutcomes) > 0 {
		sess.Metadata["tool_outcomes"] = toolOutcomes
	}

	agentRole := store.AgentNameFromMetadata(sess.Metadata)
	title := store.CleanInlineSkillTitle(strings.TrimSpace(sess.Title))
	if store.IsMeaninglessSessionTitle(title) {
		title = ""
		var fallbackSkillTitle string
		for _, t := range sess.Turns {
			if t.Role == "user" && !t.IsMeta && strings.TrimSpace(t.Body) != "" {
				if skills, rem := store.ParseInlineSkills(t.Body, ""); len(skills) > 0 {
					if rem != "" {
						title = store.SummarizePromptTitle(rem, agentRole, 72)
						break
					}
					if fallbackSkillTitle == "" {
						fallbackSkillTitle = store.CleanInlineSkillTitle(t.Body)
					}
					continue
				}
				title = store.SummarizePromptTitle(t.Body, agentRole, 72)
				break
			}
		}
		if title == "" {
			title = fallbackSkillTitle
		}
	}
	if store.IsMeaninglessSessionTitle(title) {
		var fb string
		for _, t := range sess.Turns {
			if !t.IsMeta && strings.TrimSpace(t.Body) != "" {
				fb = t.Body
				break
			}
		}
		title = store.FormatSessionDisplayTitle("", sess.Workspace, sess.SourceKind, agentRole, fb)
	}

	threadObj := store.Thread{
		ThreadID:      canonicalThreadID,
		SourceKind:    sess.SourceKind,
		SourceID:      sourceID,
		SessionID:     sessionID,
		Title:         title,
		Workspace:     sess.Workspace,
		SourcePath:    sess.SourcePath,
		TurnCount:     totalTurns,
		ArtifactCount: totalArtifacts,
		StartedAt:     sess.StartedAt,
		UpdatedAt:     sess.UpdatedAt,
		Metadata:      sess.Metadata,
	}
	if err := m.store.UpsertThreadTx(ctx, tx, threadObj); err != nil {
		return ingestOutcome{}, err
	}
	if err := m.store.RecordThreadSourceTx(ctx, tx, canonicalThreadID, sessionID, sourceID, sess.Workspace); err != nil {
		return ingestOutcome{}, err
	}
	if err := m.saveFullIngestCheckpointTx(ctx, tx, sess, sourceID, sessionID, planSuffix, title, rawBody,
		totalTurns, totalArtifacts, step, nodes, emittedEdgeIDByNode, emittedOutIDsByNode,
		checkpointIDByNode, checkpointRev, toolOutcomes, callArtByCallKey, returnByCallKey, piTip); err != nil {
		return ingestOutcome{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ingestOutcome{}, err
	}
	m.store.PostUpsertThread(ctx, threadObj)
	if hadCP {
		m.recordIncrementalFallback()
	}
	return ingestOutcome{
		sessionID:        sessionID,
		lastActiveOutID:  lastActiveOutID,
		callArtByCallKey: callArtByCallKey,
		returnByCallKey:  returnByCallKey,
	}, nil
}

// ingestLiftedSession persists a core/tracelift LiftedTrajectory 1:1 into SMASH M0 + E + sm_threads,
// preserving exact [ByteStart, ByteEnd) SHA-256 spans, is_meta flags, active/inactive branch_state,
// sibling-isolated hyperedges, paired fn_edges, and compaction checkpoints.
func (m *Manager) ingestLiftedSession(ctx context.Context, sess *NormalizedSession) (ingestOutcome, error) {
	lifted := sess.Lifted
	rawBody := sess.RawBody
	if err := tracelift.VerifyProjections(rawBody, lifted.Projections); err != nil {
		return ingestOutcome{}, fmt.Errorf("VerifyProjections %s: %w", sess.ThreadID, err)
	}

	fullSHA := store.SHA256Hex(rawBody)
	revSuffix := fullSHA[:8]
	sanThread := sanitizeID(sess.ThreadID)
	sanKindThread := sanitizeID(sess.SourceKind + "-" + sess.ThreadID)
	baseSourceID := "src-" + sanKindThread
	canonicalThreadID := sess.SourceKind + ":" + sess.ThreadID

	tx, err := m.store.DB().Begin(ctx)
	if err != nil {
		return ingestOutcome{}, err
	}
	defer tx.Rollback(ctx)
	if err := m.store.LockThreadTx(ctx, tx, canonicalThreadID); err != nil {
		return ingestOutcome{}, err
	}

	previous, _, _, _, err := m.store.ThreadHeadTx(ctx, tx, canonicalThreadID)
	if err != nil {
		return ingestOutcome{}, err
	}
	if err := m.checkThreadSourcesNotWithdrawnTx(ctx, tx, canonicalThreadID, baseSourceID, previous); err != nil {
		return ingestOutcome{}, err
	}

	planSuffix := revSuffix
	sessionID := "sess-" + sanKindThread + "-" + planSuffix
	for gen := 0; ; gen++ {
		firstProj := ""
		if len(lifted.Projections) > 0 {
			p0 := fmt.Sprintf("proj-%s-%s-%s", sanThread, planSuffix, lifted.Projections[0].ProjectionID)
			if len(p0) > 120 {
				p0 = p0[:80] + "-" + store.SHA256Hex([]byte(p0))[:16]
			}
			firstProj = p0
		}
		exists, err := m.store.SessionOrProjectionExistsTx(ctx, tx, sessionID, firstProj)
		if err != nil {
			return ingestOutcome{}, err
		}
		if !exists {
			break
		}
		planSuffix = store.SHA256Hex([]byte(fmt.Sprintf("%s|lifted-gen:%d", fullSHA, gen+1)))[:8]
		sessionID = "sess-" + sanKindThread + "-" + planSuffix
	}
	sourceID, err := m.allocateUniqueSourceIDTx(ctx, tx, baseSourceID, previous, revSuffix, planSuffix)
	if err != nil {
		return ingestOutcome{}, err
	}

	txPG := m.store.PG().WithTx(tx)
	if err := txPG.PutSource(ctx, m.store.Scope(), sourceID, rawBody); err != nil {
		return ingestOutcome{}, fmt.Errorf("PutSource %s: %w", sourceID, err)
	}

	// Namespace projection IDs per (thread, planSuffix) because pm_projections PK is (scope, projection_id),
	// preventing collisions across parent/child ATIF files that share step_id "1".
	projIDMap := make(map[string]string, len(lifted.Projections))
	projByOrigID := make(map[string]tracelift.LiftedProjection, len(lifted.Projections))
	for _, lp := range lifted.Projections {
		nsProj := fmt.Sprintf("proj-%s-%s-%s", sanThread, planSuffix, lp.ProjectionID)
		if len(nsProj) > 120 {
			nsProj = nsProj[:80] + "-" + store.SHA256Hex([]byte(nsProj))[:16]
		}
		projIDMap[lp.ProjectionID] = nsProj
		projByOrigID[lp.ProjectionID] = lp

		rawSlice := rawBody[lp.ByteStart:lp.ByteEnd]
		body := pgTextSafe(lp.Body)
		if len(rawSlice) > maxProjectionTSVBytes || hasLargeBase64Run(rawSlice, 8192) {
			paStub := plannedArtifact{step: 0, role: "turn", body: body}
			body = buildTSVSafeRootBody(rawSlice, paStub, "turn", maxProjectionTSVBytes/2)
		}
		p := pgstore.Projection{
			ID:          nsProj,
			Source:      sourceID,
			Start:       lp.ByteStart,
			End:         lp.ByteEnd,
			Body:        body,
			IsMeta:      lp.IsMeta,
			BranchState: normalizeTurnBranchState(lp.BranchState),
		}
		sp := canonicalSpan{start: lp.ByteStart, end: lp.ByteEnd}
		if err := m.putProjectionSafeTx(ctx, txPG, p, plannedArtifact{role: "turn", body: body}, rawBody, sp); err != nil {
			return ingestOutcome{}, err
		}
	}

	// Index hyperedges by Out artifact and checkpoints by summary artifact to compute causal step_idx.
	heOutOwner := make(map[string]tracelift.LiftedHyperedge)
	for _, he := range lifted.Hyperedges {
		for _, oid := range he.Out {
			heOutOwner[oid] = he
		}
	}
	cpBySummary := make(map[string]tracelift.LiftedCheckpoint, len(lifted.Checkpoints))
	for _, cp := range lifted.Checkpoints {
		cpBySummary[cp.SummaryArtifactID] = cp
	}
	callOfReturn := make(map[string]string, len(lifted.FnEdges))
	for _, fn := range lifted.FnEdges {
		callOfReturn[fn.ReturnArtifactID] = fn.CallArtifactID
	}

	artByID := make(map[string]tracelift.LiftedArtifact, len(lifted.Artifacts))
	artStep := make(map[string]int, len(lifted.Artifacts))
	heStep := make(map[string]int, len(lifted.Hyperedges))
	artBodySafe := make(map[string]string, len(lifted.Artifacts))
	nextStep := 0

	callArtByCallKey := map[string]string{}
	returnByCallKey := map[string][]plannedArtifact{}

	for _, la := range lifted.Artifacts {
		artByID[la.ArtifactID] = la
		var st int
		if ownerHE, isOut := heOutOwner[la.ArtifactID]; isOut {
			if existing, ok := heStep[ownerHE.HyperedgeID]; ok {
				st = existing
			} else {
				minStep := nextStep + 1
				for _, vid := range ownerHE.Vis {
					if vs, ok := artStep[vid]; ok && vs >= minStep {
						minStep = vs + 1
					}
				}
				st = minStep
				heStep[ownerHE.HyperedgeID] = st
				nextStep = st
			}
		} else {
			minStep := nextStep + 1
			if cid, ok := callOfReturn[la.ArtifactID]; ok {
				if cs, ok := artStep[cid]; ok && cs > minStep {
					minStep = cs
				}
			}
			if cp, ok := cpBySummary[la.ArtifactID]; ok {
				if cp.LastMessageRef != "" {
					if ls, ok := artStep[cp.LastMessageRef]; ok && ls >= minStep {
						minStep = ls + 1
					}
				}
				for _, f := range cp.FrontierRefs {
					if fs, ok := artStep[f]; ok && fs >= minStep {
						minStep = fs + 1
					}
				}
			}
			st = minStep
			nextStep = st
		}
		artStep[la.ArtifactID] = st

		kind := pgstore.HGMessage
		switch la.Kind {
		case tracelift.ArtifactToolCall:
			kind = pgstore.HGToolCall
		case tracelift.ArtifactToolReturn:
			kind = pgstore.HGToolReturn
		case tracelift.ArtifactCompactionSummary:
			kind = pgstore.HGCheckpoint
		case tracelift.ArtifactMeta:
			kind = pgstore.HGMessage
		}

		bodySafe := pgTextSafe(la.Content)
		artBodySafe[la.ArtifactID] = bodySafe
		ents := deriveTurnEntities(la.ToolName, bodySafe)
		entsSafe := make([]string, len(ents))
		for i, e := range ents {
			entsSafe[i] = pgTextSafe(e)
		}

		if err := txPG.PutArtifact(ctx, m.store.Scope(), sessionID, pgstore.HGArtifact{
			ID:           la.ArtifactID,
			Kind:         kind,
			Step:         st,
			Body:         bodySafe,
			Entities:     entsSafe,
			ProjectionID: projIDMap[la.ProjectionID],
		}); err != nil {
			return ingestOutcome{}, fmt.Errorf("PutArtifact %s: %w", la.ArtifactID, err)
		}

		if kind == pgstore.HGToolCall && la.ToolCallID != "" {
			if _, exists := callArtByCallKey[la.ToolCallID]; !exists {
				callArtByCallKey[la.ToolCallID] = la.ArtifactID
			}
		}
		if kind == pgstore.HGToolReturn && la.ToolCallID != "" {
			returnByCallKey[la.ToolCallID] = append(returnByCallKey[la.ToolCallID], plannedArtifact{
				step:     st,
				artID:    la.ArtifactID,
				callID:   la.ToolCallID,
				toolName: la.ToolName,
			})
		}
	}

	// Persist checkpoints with summary_sha256 computed over pm_hg_artifacts.body (matching pgstore.AppendCheckpoint).
	ckptRev := 0
	var prevCkptID string
	for _, cp := range lifted.Checkpoints {
		if cp.LastMessageRef == "" || cp.SummaryArtifactID == "" {
			continue
		}
		sumArt, ok := artByID[cp.SummaryArtifactID]
		if !ok {
			continue
		}
		sumSt := artStep[cp.SummaryArtifactID]
		lastSt, hasLast := artStep[cp.LastMessageRef]
		if !hasLast || lastSt >= sumSt {
			continue
		}
		var frontier []string
		var subMat strings.Builder
		for _, f := range cp.FrontierRefs {
			if fs, exists := artStep[f]; exists && fs < sumSt {
				frontier = append(frontier, f)
				subMat.WriteString(projIDMap[artByID[f].ProjectionID])
				subMat.WriteByte('\n')
			}
		}
		ckptRev++
		sumHash := sha256.Sum256([]byte(artBodySafe[sumArt.ArtifactID]))
		covHash := sha256.Sum256([]byte(subMat.String()))
		prevForThis := ""
		if prevCkptID != "" && normalizeTurnBranchState(cp.BranchState) == pgstore.BranchActive {
			prevForThis = prevCkptID
		}
		if err := txPG.AppendCheckpoint(ctx, m.store.Scope(), sessionID, pgstore.Checkpoint{
			ID:                  cp.CheckpointID,
			Revision:            ckptRev,
			PrevCheckpointID:    prevForThis,
			SummaryArtifactID:   cp.SummaryArtifactID,
			SummarySHA256:       sumHash[:],
			CoveredSubgraphHash: covHash[:],
			LastMessageRef:      cp.LastMessageRef,
			FrontierRefs:        frontier,
		}); err != nil {
			return ingestOutcome{}, fmt.Errorf("AppendCheckpoint %s: %w", cp.CheckpointID, err)
		}
		if normalizeTurnBranchState(cp.BranchState) == pgstore.BranchActive {
			prevCkptID = cp.CheckpointID
		}
	}

	// Group FnEdges by their owning call artifact ID.
	fnByCall := make(map[string][]tracelift.LiftedFnEdge, len(lifted.FnEdges))
	for _, fn := range lifted.FnEdges {
		fnByCall[fn.CallArtifactID] = append(fnByCall[fn.CallArtifactID], fn)
	}
	usedCall := map[string]bool{}
	usedReturn := map[string]bool{}
	lastActiveOutID := ""

	// Track emitted lifted hyperedges in memory so we can emit O(1) HyperedgeVisSpec deltas
	// without repeated DB ancestor scans on long ATIF / Tree-JSONL sessions.
	type liftedEmitted struct {
		edgeID string
		step   int
		visSet map[string]struct{}
		outs   []string
	}
	liftedByEdge := make(map[string]liftedEmitted, len(lifted.Hyperedges))
	liftedProducerOf := map[string]string{}
	liftedRecentByState := map[string][]string{}
	var liftedRecentAll []string

	for _, he := range lifted.Hyperedges {
		bState := normalizeTurnBranchState(he.BranchState)
		st, ok := heStep[he.HyperedgeID]
		if !ok || len(he.Out) == 0 {
			continue
		}

		var visIDs []string
		seenVis := map[string]bool{}
		for _, vid := range he.Vis {
			va, exists := artByID[vid]
			if !exists || va.IsMeta || seenVis[vid] {
				continue
			}
			if bState == pgstore.BranchActive && normalizeTurnBranchState(va.BranchState) == pgstore.BranchInactive {
				continue
			}
			if artStep[vid] >= st {
				continue
			}
			seenVis[vid] = true
			visIDs = append(visIDs, vid)
		}

		var outIDs []string
		var fnEdges []pgstore.FnEdge
		for _, oid := range he.Out {
			oa, exists := artByID[oid]
			if !exists {
				continue
			}
			if oa.Kind != tracelift.ArtifactMessage && oa.Kind != tracelift.ArtifactToolCall {
				continue
			}
			if artStep[oid] != st {
				continue
			}
			outIDs = append(outIDs, oid)
			if bState == pgstore.BranchActive {
				lastActiveOutID = oid
			}
			if oa.Kind == tracelift.ArtifactToolCall && !usedCall[oid] {
				for _, fn := range fnByCall[oid] {
					if usedReturn[fn.ReturnArtifactID] {
						continue
					}
					if retSt, retExists := artStep[fn.ReturnArtifactID]; retExists && retSt >= st {
						fnEdges = append(fnEdges, pgstore.FnEdge{
							CallID:   oid,
							ReturnID: fn.ReturnArtifactID,
						})
						usedCall[oid] = true
						usedReturn[fn.ReturnArtifactID] = true
						break
					}
				}
			}
		}
		if len(outIDs) == 0 {
			continue
		}

		pgHE := pgstore.Hyperedge{
			ID:          he.HyperedgeID,
			Step:        st,
			BranchState: bState,
			Out:         outIDs,
			FnEdges:     fnEdges,
		}
		visSet := make(map[string]struct{}, len(visIDs))
		for _, v := range visIDs {
			visSet[v] = struct{}{}
		}
		if len(visIDs) > 1 {
			candSeen := map[string]bool{}
			var cands []string
			addCand := func(cid string) {
				if cid == "" || cid == he.HyperedgeID || candSeen[cid] {
					return
				}
				em, exists := liftedByEdge[cid]
				if !exists || em.step >= st {
					return
				}
				candSeen[cid] = true
				cands = append(cands, cid)
			}
			bestStep, secondStep := -1, -1
			bestProd, secondProd := "", ""
			for _, vid := range visIDs {
				prod := liftedProducerOf[vid]
				if prod == "" {
					continue
				}
				ps := liftedByEdge[prod].step
				if ps >= st {
					continue
				}
				if ps > bestStep {
					if prod != bestProd {
						secondStep, secondProd = bestStep, bestProd
					}
					bestStep, bestProd = ps, prod
				} else if ps > secondStep && prod != bestProd {
					secondStep, secondProd = ps, prod
				}
			}
			addCand(bestProd)
			addCand(secondProd)
			stList := liftedRecentByState[bState]
			for i := len(stList) - 1; i >= 0 && len(cands) < 5; i-- {
				addCand(stList[i])
			}
			for i := len(liftedRecentAll) - 1; i >= 0 && len(cands) < 7; i-- {
				addCand(liftedRecentAll[i])
			}

			bestCost := len(visIDs)
			var bestSpec *pgstore.HyperedgeVisSpec
			for _, cid := range cands {
				em := liftedByEdge[cid]
				for _, incOut := range []bool{true, false} {
					if incOut && len(em.outs) == 0 {
						continue
					}
					baseSet := make(map[string]struct{}, len(em.visSet)+len(em.outs))
					for v := range em.visSet {
						baseSet[v] = struct{}{}
					}
					if incOut {
						for _, o := range em.outs {
							baseSet[o] = struct{}{}
						}
					}
					var adds, dels []string
					for _, v := range visIDs {
						if _, ok := baseSet[v]; !ok {
							adds = append(adds, v)
						}
					}
					for v := range baseSet {
						if _, ok := visSet[v]; !ok {
							dels = append(dels, v)
						}
					}
					cost := 1 + len(adds) + len(dels)
					if cost < bestCost {
						sort.Strings(adds)
						sort.Strings(dels)
						bestCost = cost
						bestSpec = &pgstore.HyperedgeVisSpec{
							BaseEdgeID:     cid,
							IncludeBaseOut: incOut,
							Add:            adds,
							Del:            dels,
						}
						if bestCost == 1 {
							break
						}
					}
				}
				if bestCost == 1 {
					break
				}
			}
			if bestSpec != nil {
				pgHE.VisSpec = bestSpec
			} else {
				pgHE.Vis = visIDs
			}
		} else {
			pgHE.Vis = visIDs
		}

		if err := txPG.AppendHyperedge(ctx, m.store.Scope(), sessionID, pgHE); err != nil {
			return ingestOutcome{}, fmt.Errorf("AppendHyperedge %s: %w", he.HyperedgeID, err)
		}

		liftedByEdge[he.HyperedgeID] = liftedEmitted{
			edgeID: he.HyperedgeID,
			step:   st,
			visSet: visSet,
			outs:   outIDs,
		}
		for _, oid := range outIDs {
			liftedProducerOf[oid] = he.HyperedgeID
		}
		for _, fe := range fnEdges {
			liftedProducerOf[fe.ReturnID] = he.HyperedgeID
		}
		liftedRecentByState[bState] = append(liftedRecentByState[bState], he.HyperedgeID)
		liftedRecentAll = append(liftedRecentAll, he.HyperedgeID)
	}

	if sess.Metadata == nil {
		sess.Metadata = map[string]any{}
	}
	sess.Metadata["compaction_checkpoints"] = ckptRev

	title := store.CleanInlineSkillTitle(strings.TrimSpace(sess.Title))
	if title == "" {
		var fallbackSkillTitle string
		for _, la := range lifted.Artifacts {
			if la.Role == "user" && !la.IsMeta && normalizeTurnBranchState(la.BranchState) == pgstore.BranchActive && strings.TrimSpace(la.Content) != "" {
				if skills, rem := store.ParseInlineSkills(la.Content, ""); len(skills) > 0 {
					if rem != "" {
						title = truncateText(rem, 72)
						break
					}
					if fallbackSkillTitle == "" {
						fallbackSkillTitle = store.CleanInlineSkillTitle(la.Content)
					}
					continue
				}
				title = truncateText(strings.TrimSpace(la.Content), 72)
				break
			}
		}
		if title == "" {
			title = fallbackSkillTitle
		}
	}
	if title == "" {
		title = sess.ThreadID
	}

	threadObj := store.Thread{
		ThreadID:      canonicalThreadID,
		SourceKind:    sess.SourceKind,
		SourceID:      sourceID,
		SessionID:     sessionID,
		Title:         title,
		Workspace:     sess.Workspace,
		SourcePath:    sess.SourcePath,
		TurnCount:     len(lifted.Artifacts),
		ArtifactCount: len(lifted.Artifacts),
		StartedAt:     sess.StartedAt,
		UpdatedAt:     sess.UpdatedAt,
		Metadata:      sess.Metadata,
	}
	if err := m.store.UpsertThreadTx(ctx, tx, threadObj); err != nil {
		return ingestOutcome{}, err
	}
	if err := m.store.RecordThreadSourceTx(ctx, tx, canonicalThreadID, sessionID, sourceID, sess.Workspace); err != nil {
		return ingestOutcome{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ingestOutcome{}, err
	}
	m.store.PostUpsertThread(ctx, threadObj)

	return ingestOutcome{
		sessionID:        sessionID,
		lastActiveOutID:  lastActiveOutID,
		callArtByCallKey: callArtByCallKey,
		returnByCallKey:  returnByCallKey,
	}, nil
}

// persistDelegations resolves DelegationSpec targets against refMap (in-batch) or pm_hg_artifacts / sm_threads
// and calls pgstore.AppendDelegation idempotently.
func (m *Manager) persistDelegations(
	ctx context.Context,
	parentSessionID string,
	delegations []DelegationSpec,
	callArtByCallKey map[string]string,
	returnByCallKey map[string][]plannedArtifact,
	refMap map[string]delegationTarget,
) error {
	for _, d := range delegations {
		parentCallArtID := strings.TrimSpace(d.ParentCallArtifactID)
		if parentCallArtID == "" && d.ParentCallID != "" {
			parentCallArtID = callArtByCallKey[d.ParentCallID]
		}
		parentRetArtID := strings.TrimSpace(d.ParentReturnArtifactID)
		if parentRetArtID == "" && d.ParentCallID != "" {
			if rets := returnByCallKey[d.ParentCallID]; len(rets) > 0 {
				parentRetArtID = rets[0].artID
			}
		}
		if parentCallArtID == "" || parentRetArtID == "" {
			continue
		}

		childSessID, childTermID := m.resolveDelegationTarget(ctx, d, refMap)
		if childSessID == "" || childTermID == "" || childSessID == parentSessionID {
			continue
		}

		err := m.store.PG().AppendDelegation(ctx, m.store.Scope(), pgstore.Delegation{
			ParentSessionID: parentSessionID,
			ParentCallID:    parentCallArtID,
			ParentReturnID:  parentRetArtID,
			ChildSessionID:  childSessID,
			ChildTerminalID: childTermID,
		})
		if err != nil && !isUniqueViolation(err) {
			return fmt.Errorf("AppendDelegation %s -> %s: %w", parentSessionID, childSessID, err)
		}
	}
	return nil
}

func (m *Manager) resolveDelegationTarget(ctx context.Context, d DelegationSpec, refMap map[string]delegationTarget) (childSessID, childTermID string) {
	candidates := []string{
		strings.TrimSpace(d.ChildSessionRef),
		strings.TrimSpace(d.ChildTrajectoryPath),
	}
	if d.ChildTrajectoryPath != "" {
		candidates = append(candidates, filepath.Clean(d.ChildTrajectoryPath), filepath.Base(d.ChildTrajectoryPath))
	}

	if refMap != nil {
		for _, c := range candidates {
			if c == "" {
				continue
			}
			if tgt, ok := refMap[c]; ok && tgt.sessionID != "" {
				childSessID = tgt.sessionID
				childTermID = strings.TrimSpace(d.ChildTerminalID)
				if childTermID == "" {
					childTermID = tgt.childTerminalID
				}
				break
			}
		}
	}

	// Fallback: look up already-persisted child session in sm_threads or pm_hg_artifacts.
	if childSessID == "" {
		for _, c := range candidates {
			if c == "" {
				continue
			}
			var sid string
			err := m.store.DB().QueryRow(ctx, `
				SELECT session_id FROM sm_threads
				WHERE scope = $1 AND (
					session_id = $2
					OR thread_id = $2
					OR thread_id = 'atif:' || $2
					OR source_path = $2
					OR metadata->>'lifted_session_id' = $2
				)
				ORDER BY updated_at DESC LIMIT 1`,
				m.store.Scope(), c).Scan(&sid)
			if err == nil && sid != "" {
				childSessID = sid
				break
			}
			err = m.store.DB().QueryRow(ctx, `
				SELECT session_id FROM pm_hg_artifacts
				WHERE scope = $1 AND session_id = $2
				LIMIT 1`,
				m.store.Scope(), c).Scan(&sid)
			if err == nil && sid != "" {
				childSessID = sid
				break
			}
		}
	}
	if childSessID == "" {
		return "", ""
	}
	if childTermID == "" {
		childTermID = strings.TrimSpace(d.ChildTerminalID)
	}
	if childTermID == "" {
		// Resolve to child session's last active output artifact (pm_hg_out on active hyperedge).
		_ = m.store.DB().QueryRow(ctx, `
			SELECT a.artifact_id
			FROM pm_hg_artifacts a
			JOIN pm_hg_out o ON o.scope = a.scope AND o.session_id = a.session_id AND o.artifact_id = a.artifact_id
			JOIN pm_hg_hyperedges h ON h.scope = o.scope AND h.session_id = o.session_id AND h.edge_id = o.edge_id
			WHERE a.scope = $1 AND a.session_id = $2 AND h.branch_state = 'active'
			ORDER BY a.step_idx DESC, a.artifact_id DESC
			LIMIT 1`,
			m.store.Scope(), childSessID).Scan(&childTermID)
		if childTermID == "" {
			_ = m.store.DB().QueryRow(ctx, `
				SELECT artifact_id FROM pm_hg_artifacts
				WHERE scope = $1 AND session_id = $2
				ORDER BY step_idx DESC, artifact_id DESC
				LIMIT 1`,
				m.store.Scope(), childSessID).Scan(&childTermID)
		}
	}
	return childSessID, childTermID
}

var entityTokenRe = regexp.MustCompile(`[A-Za-z0-9_./-]{3,64}`)

func deriveTurnEntities(toolName, body string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if len(s) < 3 || len(s) > 64 || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	if toolName != "" {
		add("tool:" + toolName)
	}
	// Scan a bounded prefix so multi-MB tool outputs never spend O(MB) regex work on 24 sample tokens.
	sample := body
	if len(sample) > 8192 {
		sample = cutValidUTF8(sample, 8192)
	}
	for _, m := range entityTokenRe.FindAllString(sample, 24) {
		if len(out) >= 12 {
			break
		}
		if strings.ContainsAny(m, "-_/.") {
			if strings.Contains(m, "/") {
				base := filepath.Base(m)
				if base != "." && base != "/" {
					add(base)
				}
			} else {
				add(m)
			}
		}
	}
	return out
}

// persistTurnProjections pins the exact raw byte window [sp.start, sp.end) on pa.projID (preserving
// full SHA-256 verification against pm_sources.body) while splitting oversized searchable text across
// depth-1 child chunk projections (Parent = pa.projID) and avoiding base64 image tsvector bloat.
// Every child chunk either slices an exact verbatim UTF-8 byte sub-range of rawBody[sp.start:sp.end]
// or uniformly pins the true whole-record span [sp.start, sp.end) with an explicit [extracted_fragment ...]
// header when JSON escapes or extracted image blocks prevent 1:1 raw byte identity — never fabricating sub-ranges.
func (m *Manager) persistTurnProjectionsTx(ctx context.Context, pg *pgstore.Store, sourceID string, rawBody []byte, pa plannedArtifact, sp canonicalSpan) error {
	rawSlice := rawBody[sp.start:sp.end]
	hasGiantBase64 := hasLargeBase64Run(rawSlice, 8192)

	if len(rawSlice) <= maxProjectionTSVBytes && !hasGiantBase64 {
		return m.putProjectionSafeTx(ctx, pg, pgstore.Projection{
			ID:          pa.projID,
			Source:      sourceID,
			Start:       sp.start,
			End:         sp.end,
			Body:        string(rawSlice),
			IsMeta:      pa.isMeta,
			BranchState: pa.branchState,
		}, pa, rawBody, sp)
	}

	// Oversized or base64-heavy record:
	// 1. Root projection pins the ENTIRE raw byte window [sp.start, sp.end) with role-preserving metadata + head excerpt.
	rootBody := buildTSVSafeRootBody(rawSlice, pa, pa.role, maxProjectionTSVBytes/2)
	if err := m.putProjectionSafeTx(ctx, pg, pgstore.Projection{
		ID:          pa.projID,
		Source:      sourceID,
		Start:       sp.start,
		End:         sp.end,
		Body:        rootBody,
		IsMeta:      pa.isMeta,
		BranchState: pa.branchState,
	}, pa, rawBody, sp); err != nil {
		return err
	}

	// 2. Partition full searchable turn text across depth-1 child chunk projections.
	cleanText := strings.TrimSpace(pa.body)
	if len(cleanText) <= maxProjectionTSVBytes/2 {
		return nil
	}
	textChunks := buildSearchableChildChunks(cleanText, rootBody, rawSlice, maxChildProjectionBytes-128)
	if len(textChunks) == 0 {
		return nil
	}

	numChunks := len(textChunks)
	rawCursor := 0
	for idx, chunkText := range textChunks {
		chunkProjID := fmt.Sprintf("%s-c%04d", pa.projID, idx+1)
		cStart, cEnd := sp.start, sp.end
		cBody := chunkText
		matchedVerbatim := false

		chunkBytes := []byte(chunkText)
		if len(chunkBytes) > 0 && utf8.Valid(chunkBytes) && !bytes.ContainsRune(chunkBytes, 0) {
			off := -1
			if rel := bytes.Index(rawSlice[rawCursor:], chunkBytes); rel >= 0 {
				off = rawCursor + rel
			} else if rawCursor > 0 {
				if relAll := bytes.Index(rawSlice, chunkBytes); relAll >= 0 {
					off = relAll
				}
			}
			if off >= 0 {
				candStart := sp.start + off
				candEnd := candStart + len(chunkBytes)
				if candStart >= sp.start && candEnd <= sp.end && candEnd > candStart && bytes.Equal(rawBody[candStart:candEnd], chunkBytes) {
					cStart, cEnd = candStart, candEnd
					rawCursor = max(rawCursor, off+len(chunkBytes))
					matchedVerbatim = true
				}
			}
		}

		if !matchedVerbatim {
			cStart, cEnd = sp.start, sp.end
			cBody = fmt.Sprintf("[extracted_fragment chunk=%d/%d raw_bytes=%d..%d]\n%s",
				idx+1, numChunks, sp.start, sp.end, chunkText)
		}

		if err := m.putProjectionSafeTx(ctx, pg, pgstore.Projection{
			ID:          chunkProjID,
			Source:      sourceID,
			Parent:      pa.projID, // strictly depth 1 (< 16 limit in pm_projection_reason)
			Start:       cStart,
			End:         cEnd,
			Body:        cBody,
			IsMeta:      pa.isMeta,
			BranchState: pa.branchState,
		}, pa, rawBody, sp); err != nil {
			return err
		}
	}
	return nil
}

// buildSearchableChildChunks separates synthetic [image mime=...] descriptors from real text segments
// so front-loaded image summaries never block verbatim UTF-8 raw byte slicing on the turn's text blocks.
func buildSearchableChildChunks(cleanText, rootBody string, rawSlice []byte, maxChunkBytes int) []string {
	lines := strings.Split(cleanText, "\n")
	var textBlocks []string
	var curLines []string
	var unindexedImageLines []string

	flushCur := func() {
		if len(curLines) > 0 {
			block := strings.Join(curLines, "\n")
			if strings.TrimSpace(block) != "" {
				textBlocks = append(textBlocks, block)
			}
			curLines = nil
		}
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		isSyntheticImageDesc := strings.HasPrefix(trimmed, "[image mime=") &&
			strings.HasSuffix(trimmed, "]") &&
			!bytes.Contains(rawSlice, []byte(trimmed))
		if isSyntheticImageDesc {
			flushCur()
			if !strings.Contains(rootBody, trimmed) {
				unindexedImageLines = append(unindexedImageLines, trimmed)
			}
			continue
		}
		curLines = append(curLines, line)
	}
	flushCur()

	var chunks []string
	for _, tb := range textBlocks {
		chunks = append(chunks, splitUTF8Chunks(tb, maxChunkBytes)...)
	}
	if len(unindexedImageLines) > 0 {
		chunks = append(chunks, splitUTF8Chunks(strings.Join(unindexedImageLines, "\n"), maxChunkBytes)...)
	}
	return chunks
}

func pgTextSafe(s string) string {
	if !strings.ContainsRune(s, 0) {
		return s
	}
	return strings.ReplaceAll(s, "\x00", "")
}

// putProjectionSafeTx inserts p inside pg (never swallowing 23505 unique conflicts!) and
// automatically halves p.Body on SQLSTATE 54000 (program_limit_exceeded / tsvector > 1 MiB)
// while strictly preserving authentic raw byte spans.
func (m *Manager) putProjectionSafeTx(ctx context.Context, pg *pgstore.Store, p pgstore.Projection, pa plannedArtifact, rawBody []byte, sp canonicalSpan) error {
	if pg == nil {
		pg = m.store.PG()
	}
	cur := p
	cur.Body = pgTextSafe(cur.Body)
	budget := len(cur.Body)
	rawSlice := rawBody[sp.start:sp.end]
	for attempt := 0; attempt < 6; attempt++ {
		cur.Body = pgTextSafe(cur.Body)
		err := pg.PutProjection(ctx, m.store.Scope(), cur)
		if err == nil {
			return nil
		}
		if !isTsvectorLimitExceeded(err) {
			return fmt.Errorf("PutProjection %s: %w", cur.ID, err)
		}
		if budget <= 4096 {
			budget = 2048
		} else {
			budget /= 2
		}
		if cur.Parent == "" {
			cur.Body = buildTSVSafeRootBody(rawSlice, pa, pa.role, budget)
		} else if cur.Start >= sp.start && cur.End <= sp.end && bytes.Equal(rawBody[cur.Start:cur.End], []byte(cur.Body)) {
			trimmed := cutValidUTF8(cur.Body, budget)
			if len(trimmed) > 0 {
				cur.Body = trimmed
				cur.End = cur.Start + len(trimmed)
			} else {
				cur.Start, cur.End = sp.start, sp.end
				cur.Body = fmt.Sprintf("[extracted_fragment raw_bytes=%d..%d]\n", sp.start, sp.end)
			}
		} else {
			cur.Start, cur.End = sp.start, sp.end
			trimmed := cutValidUTF8(cur.Body, budget)
			if !strings.HasPrefix(trimmed, "[extracted_fragment ") {
				trimmed = fmt.Sprintf("[extracted_fragment raw_bytes=%d..%d]\n%s", sp.start, sp.end, trimmed)
			}
			cur.Body = trimmed
		}
	}
	if err := pg.PutProjection(ctx, m.store.Scope(), cur); err != nil {
		return fmt.Errorf("PutProjection %s: %w", cur.ID, err)
	}
	return nil
}

func buildTSVSafeRootBody(rawSlice []byte, pa plannedArtifact, fallbackRole string, maxTextBytes int) string {
	if fallbackRole == "" {
		fallbackRole = pa.role
	}
	if maxTextBytes < 512 {
		maxTextBytes = 512
	}
	excerpt := cutValidUTF8(strings.TrimSpace(pa.body), maxTextBytes)
	trimmed := bytes.TrimSpace(rawSlice)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		// Preserve JSON metadata envelope fields read by inferStepRole and detectToolReturnOutcome
		// without carrying multi-megabyte raw content arrays or base64 blobs into body_tsv.
		var meta struct {
			Type    string `json:"type"`
			ID      string `json:"id,omitempty"`
			Message *struct {
				Role       string `json:"role,omitempty"`
				ToolCallID string `json:"toolCallId,omitempty"`
				ToolName   string `json:"toolName,omitempty"`
				IsError    *bool  `json:"isError,omitempty"`
				ExitCode   *int   `json:"exitCode,omitempty"`
			} `json:"message,omitempty"`
		}
		_ = json.Unmarshal(trimmed, &meta)
		envType := meta.Type
		switch envType {
		case "message", "compaction", "branch_summary", "custom_message":
		default:
			envType = "message"
		}
		env := map[string]any{
			"type":    envType,
			"excerpt": excerpt,
		}
		if meta.Type != "" && meta.Type != envType {
			env["raw_type"] = meta.Type
		}
		if meta.ID != "" {
			env["id"] = meta.ID
		}
		if meta.Message != nil {
			role := meta.Message.Role
			if role == "" {
				role = fallbackRole
			}
			msgMap := map[string]any{"role": role}
			if meta.Message.ToolCallID != "" {
				msgMap["toolCallId"] = meta.Message.ToolCallID
			}
			if meta.Message.ToolName != "" {
				msgMap["toolName"] = meta.Message.ToolName
			}
			if meta.Message.IsError != nil {
				msgMap["isError"] = *meta.Message.IsError
			}
			if meta.Message.ExitCode != nil {
				msgMap["exitCode"] = *meta.Message.ExitCode
			}
			env["message"] = msgMap
		} else if fallbackRole != "" && envType == "message" {
			env["message"] = map[string]any{"role": fallbackRole}
		}
		if b, err := json.Marshal(env); err == nil {
			return string(b)
		}
	}
	role := fallbackRole
	if role == "" {
		role = "turn"
	}
	return fmt.Sprintf("[%s step=%d] %s", role, pa.step, excerpt)
}

func hasLargeBase64Run(b []byte, minRun int) bool {
	run := 0
	for _, c := range b {
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '/' || c == '=' {
			run++
			if run >= minRun {
				return true
			}
		} else {
			run = 0
		}
	}
	return false
}

func splitUTF8Chunks(s string, maxBytes int) []string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		if s == "" {
			return nil
		}
		return []string{s}
	}
	var chunks []string
	for len(s) > 0 {
		if len(s) <= maxBytes {
			chunks = append(chunks, s)
			break
		}
		cut := maxBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		// Prefer splitting at whitespace/newline within the last 512 bytes so words aren't split across FTS chunks.
		minBack := max(1, cut-512)
		for ws := cut - 1; ws >= minBack; ws-- {
			if s[ws] == '\n' || s[ws] == ' ' || s[ws] == '\t' {
				cut = ws + 1
				break
			}
		}
		if cut <= 0 {
			_, width := utf8.DecodeRuneInString(s)
			cut = max(1, width)
		}
		chunks = append(chunks, s[:cut])
		s = s[cut:]
	}
	return chunks
}

func cutValidUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

// StartWatcher launches a recursive debounced fsnotify watcher (including subdirectories + new dir registration + periodic rescan).
func (m *Manager) StartWatcher(ctx context.Context) error {
	m.mu.Lock()
	if m.watching {
		m.mu.Unlock()
		return nil
	}
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		m.mu.Unlock()
		return err
	}
	addTree := func(root string) int {
		added := 0
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return nil
			}
			if watcher.Add(p) == nil {
				added++
			}
			return nil
		})
		return added
	}
	watched := 0
	for _, dir := range m.dirs {
		if dir == "" {
			continue
		}
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			watched += addTree(dir)
		}
	}
	if watched == 0 {
		watcher.Close()
		m.mu.Unlock()
		return nil
	}
	m.watching = true
	m.stopCh = make(chan struct{})
	stopCh := m.stopCh
	m.mu.Unlock()

	go func() {
		defer watcher.Close()
		timer := time.NewTimer(time.Hour)
		timer.Stop()
		// fsnotify delivers live updates immediately; keep periodic safety rescan
		// low-frequency (10m) and throttle repeated writes to already-seen active
		// session files (60s cooldown) so streaming agents do not trigger continuous
		// multi-MB re-snapshots and pm_hg_vis write storms.
		rescan := time.NewTicker(10 * time.Minute)
		defer rescan.Stop()
		pending := false
		seenFiles := map[string]time.Time{}
		const activeFileCooldown = 60 * time.Second
		for {
			select {
			case <-ctx.Done():
				return
			case <-stopCh:
				return
			case ev, ok := <-watcher.Events:
				if !ok {
					return
				}
				if ev.Has(fsnotify.Create) {
					if st, err := os.Stat(ev.Name); err == nil && st.IsDir() {
						addTree(ev.Name)
						continue
					}
				}
				now := time.Now()
				lastSeen, alreadySeen := seenFiles[ev.Name]
				if alreadySeen && now.Sub(lastSeen) < activeFileCooldown {
					continue
				}
				seenFiles[ev.Name] = now
				if !pending {
					pending = true
					delay := 2 * time.Second
					if alreadySeen {
						delay = 10 * time.Second
					}
					timer.Reset(delay)
				}
			case <-watcher.Errors:
			case <-rescan.C:
				_, _ = m.Import(ctx, "all", 25)
			case <-timer.C:
				pending = false
				_, _ = m.Import(ctx, "all", 25)
			}
		}
	}()
	return nil
}

// StopWatcher halts the background session watcher.
func (m *Manager) StopWatcher() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.watching && m.stopCh != nil {
		close(m.stopCh)
		m.watching = false
		m.stopCh = nil
	}
}

// IsWatching reports whether the background fsnotify watcher is running.
func (m *Manager) IsWatching() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.watching
}

func (m *Manager) isExcludedWorkspace(ws string) bool {
	if ws == "" || len(m.excludeWorkspaces) == 0 {
		return false
	}
	normWS := store.NormalizeWorkspacePath(ws)
	for _, ex := range m.excludeWorkspaces {
		normEx := store.NormalizeWorkspacePath(ex)
		if normEx != "" && store.MatchesWorkspace(normWS, normEx) {
			return true
		}
	}
	return false
}

func sanitizeID(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	if len(out) > 80 {
		out = out[:48] + "_" + store.SHA256Hex([]byte(out))[:12]
	}
	return out
}

// truncateText is used only for UI-facing 72-rune short thread titles, never for M0/E evidence storage.
func truncateText(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	rs := []rune(s)
	if len(rs) <= maxRunes {
		return s
	}
	return string(rs[:maxRunes-1]) + "…"
}

func sortItemsNewestFirst(items []DiscoveredItem, limit int) []DiscoveredItem {
	sort.Slice(items, func(i, j int) bool { return items[i].MtimeNs > items[j].MtimeNs })
	if limit > 0 && len(items) > limit {
		return items[:limit]
	}
	return items
}
