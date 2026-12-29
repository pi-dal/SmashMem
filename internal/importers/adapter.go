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
	Timestamp        time.Time
	Entities         []string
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
	SourceKind   string // pi | codex | claude | agy | custom
	SourcePath   string
	Title        string
	Workspace    string
	StartedAt    time.Time
	UpdatedAt    time.Time
	RawBody      []byte            // Verbatim raw source bytes (e.g. Pi JSONL) or lossless canonical UTF-8 transcript in pm_sources (M0)
	Turns        []Turn            // Projected into pm_projections (M0) + pm_hg_artifacts/hyperedges/checkpoints (E)
	ContextEdits []ContextEditSpec // Optional append-only context edits affecting subsequent Vis(m)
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

	mu       sync.RWMutex
	adapters map[string]SessionAdapter
	watching bool
	stopCh   chan struct{}
}

// NewManager creates a Manager pre-registered with pi, codex, claude, and agy adapters.
func NewManager(s *store.Store, srcCfg config.SourcesConfig) *Manager {
	m := &Manager{
		store: s,
		dirs: map[string]string{
			"pi":     srcCfg.PiDir,
			"codex":  srcCfg.CodexDir,
			"claude": srcCfg.ClaudeDir,
			"agy":    srcCfg.AgyDir,
		},
		excludeWorkspaces: append([]string(nil), srcCfg.ExcludeWorkspaces...),
		adapters:          map[string]SessionAdapter{},
	}
	m.Register(NewPiAdapter(srcCfg.PiDir))
	m.Register(NewCodexAdapter(srcCfg.CodexDir))
	m.Register(NewClaudeAdapter(srcCfg.ClaudeDir))
	m.Register(NewAgyAdapter(srcCfg.AgyDir))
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
			sess, err := a.Parse(ctx, dir, it)
			if err != nil {
				rep.Errors++
				if len(rep.ErrorMsgs) < 20 {
					rep.ErrorMsgs = append(rep.ErrorMsgs, fmt.Sprintf("%s parse %s: %v", a.Name(), filepath.Base(it.SourceKey), err))
				}
				continue
			}
			if sess == nil || len(sess.Turns) == 0 {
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
			rawBody, _ := buildCanonicalTranscript(sess)
			sess.RawBody = rawBody
			hash := store.SHA256Hex(rawBody)
			if exists && !legacyEmptyHash && cur.ContentHash == hash && hash != "" {
				rep.Skipped++
				_ = m.store.PutSyncCursor(ctx, store.SyncCursor{
					SourceKind: a.Name(), SourceKey: it.SourceKey, MtimeNs: it.MtimeNs, ByteSize: it.ByteSize, ContentHash: hash, StepCursor: len(sess.Turns),
				})
				continue
			}
			processedForSource++
			if err := m.IngestSession(ctx, sess); err != nil {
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
	arts             []plannedArtifact
	firstKeptEntryID string
	fromEntryID      string
}

type ToolOutcomeMeta struct {
	CallArtifactID   string `json:"call_artifact_id,omitempty"`
	ReturnArtifactID string `json:"return_artifact_id"`
	ToolName         string `json:"tool_name,omitempty"`
	CallID           string `json:"call_id,omitempty"`
	IsError          bool   `json:"is_error"`
}

// IngestSession writes a NormalizedSession into SMASH Layer M0 (pm_sources + pm_projections),
// Layer E (pm_hg_artifacts + pm_hg_hyperedges + paired pm_hg_fn_edges + pm_hg_checkpoints), and companion sm_threads.
func (m *Manager) IngestSession(ctx context.Context, sess *NormalizedSession) error {
	if sess == nil || sess.ThreadID == "" {
		return fmt.Errorf("empty session")
	}
	totalTurns := len(sess.Turns)
	rawBody, spans := buildCanonicalTranscript(sess)
	sess.RawBody = rawBody

	revSuffix := store.SHA256Hex(rawBody)[:8]
	baseSourceID := "src-" + sanitizeID(sess.SourceKind+"-"+sess.ThreadID)

	// Refuse to silently resurrect a withdrawn M0 source on ordinary re-ingestion.
	if wd, err := m.store.IsSourceWithdrawn(ctx, baseSourceID); err != nil {
		return fmt.Errorf("check withdrawn source %s: %w", baseSourceID, err)
	} else if wd {
		return fmt.Errorf("%s: %w", baseSourceID, store.ErrSourceWithdrawn)
	}
	previous, err := m.store.ThreadSourceID(ctx, sess.SourceKind+":"+sess.ThreadID)
	if err != nil {
		return err
	}
	sourceID := baseSourceID
	if previous != "" {
		if wd, err := m.store.IsSourceWithdrawn(ctx, previous); err != nil {
			return err
		} else if wd {
			return fmt.Errorf("%s: %w", previous, store.ErrSourceWithdrawn)
		}
		sourceID = baseSourceID + "-" + revSuffix
	}
	sessionID := "sess-" + sanitizeID(sess.SourceKind+"-"+sess.ThreadID) + "-" + revSuffix

	// 1. M0 source (immutable byte-anchored root).
	if err := m.store.PG().PutSource(ctx, m.store.Scope(), sourceID, rawBody); err != nil {
		return fmt.Errorf("PutSource %s: %w", sourceID, err)
	}

	// Group co-emitted invocation turns (same non-empty BatchID with Kind in {HGMessage, HGToolCall})
	// into a single logical execution step so parallel tool calls share one Hyperedge Out(m).
	// Compute planSuffix over rawBody digest + planned (step, subIdx, kind) layout so:
	// - same-plan retries resume idempotently across 23505 unique conflicts, AND
	// - upgraded importer retries after an earlier mid-session crash never collide with stale step_idx rows.
	sanThread := sanitizeID(sess.ThreadID)
	var planSig strings.Builder
	planSig.WriteString("v2|")
	planSig.WriteString(store.SHA256Hex(rawBody))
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
	planSuffix := store.SHA256Hex([]byte(planSig.String()))[:8]
	sessionID = "sess-" + sanitizeID(sess.SourceKind+"-"+sess.ThreadID) + "-" + planSuffix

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
					body:            sp.turn.Body,
				})
				continue
			}
		}

		step++
		projID := fmt.Sprintf("proj-%s-%s-s%04d-00", sanThread, planSuffix, step)
		artID := fmt.Sprintf("art-%s-%s-s%04d-00", sanThread, planSuffix, step)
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
			if err := m.persistTurnProjections(ctx, sourceID, rawBody, pa, sp); err != nil {
				return err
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
			if err := m.store.PG().PutArtifact(ctx, m.store.Scope(), sessionID, pgstore.HGArtifact{
				ID:           pa.artID,
				Kind:         pa.kind,
				Step:         pa.step,
				Body:         bodySafe,
				Entities:     entsSafe,
				ProjectionID: pa.projID,
			}); err != nil && !isUniqueViolation(err) {
				return fmt.Errorf("PutArtifact %s: %w", pa.artID, err)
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
	checkpointIDByNode := map[int]string{}
	checkpointRev := 0
	usedReturn := map[string]bool{}
	var toolOutcomes []ToolOutcomeMeta

	for idx, nd := range nodes {
		anc := ancestorChain(idx)

		if nd.kind == pgstore.HGCheckpoint {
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
					if a.step >= cpArt.step || seenRef[a.artID] {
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
			if err := m.store.PG().AppendCheckpoint(ctx, m.store.Scope(), sessionID, pgstore.Checkpoint{
				ID:                  ckptID,
				Revision:            checkpointRev,
				PrevCheckpointID:    prevCkptID,
				SummaryArtifactID:   cpArt.artID,
				SummarySHA256:       sumHash[:],
				CoveredSubgraphHash: covHash[:],
				LastMessageRef:      lastRef,
				FrontierRefs:        frontier,
			}); err != nil && !isUniqueViolation(err) {
				return fmt.Errorf("AppendCheckpoint %s: %w", ckptID, err)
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

		// Compute true visible set Vis(m) for this hyperedge:
		// If a grounded compaction checkpoint exists on anc, active context starts at that latest checkpoint
		// followed by kept entries [firstKeptEntryId..cp) and post-compaction entries (cp..nd), minus context_edit omissions.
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
				if va.step >= nd.step || seenVis[va.artID] {
					continue
				}
				seenVis[va.artID] = true
				visIDs = append(visIDs, va.artID)
			}
		}

		var outIDs []string
		var fnEdges []pgstore.FnEdge
		for _, oa := range nd.arts {
			if oa.kind != pgstore.HGMessage && oa.kind != pgstore.HGToolCall {
				continue
			}
			outIDs = append(outIDs, oa.artID)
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
			ID:      fmt.Sprintf("he-%s-%s-%d", sanThread, planSuffix, nd.step),
			Step:    nd.step,
			Vis:     visIDs,
			Out:     outIDs,
			FnEdges: fnEdges,
		}
		if err := m.store.PG().AppendHyperedge(ctx, m.store.Scope(), sessionID, he); err != nil && !isUniqueViolation(err) {
			return fmt.Errorf("AppendHyperedge %s: %w", he.ID, err)
		}
	}

	if sess.Metadata == nil {
		sess.Metadata = map[string]any{}
	}
	sess.Metadata["compaction_checkpoints"] = checkpointRev
	if len(toolOutcomes) > 0 {
		sess.Metadata["tool_outcomes"] = toolOutcomes
	}

	title := strings.TrimSpace(sess.Title)
	if title == "" {
		for _, t := range sess.Turns {
			if t.Role == "user" && strings.TrimSpace(t.Body) != "" {
				title = truncateText(strings.TrimSpace(t.Body), 72)
				break
			}
		}
	}
	if title == "" {
		title = sess.ThreadID
	}

	return m.store.UpsertThread(ctx, store.Thread{
		ThreadID:      sess.SourceKind + ":" + sess.ThreadID,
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
	})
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
func (m *Manager) persistTurnProjections(ctx context.Context, sourceID string, rawBody []byte, pa plannedArtifact, sp canonicalSpan) error {
	rawSlice := rawBody[sp.start:sp.end]
	hasGiantBase64 := hasLargeBase64Run(rawSlice, 8192)

	if len(rawSlice) <= maxProjectionTSVBytes && !hasGiantBase64 {
		return m.putProjectionSafe(ctx, pgstore.Projection{
			ID:     pa.projID,
			Source: sourceID,
			Start:  sp.start,
			End:    sp.end,
			Body:   string(rawSlice),
		}, pa, rawBody, sp)
	}

	// Oversized or base64-heavy record:
	// 1. Root projection pins the ENTIRE raw byte window [sp.start, sp.end) with role-preserving metadata + head excerpt.
	rootBody := buildTSVSafeRootBody(rawSlice, pa, pa.role, maxProjectionTSVBytes/2)
	if err := m.putProjectionSafe(ctx, pgstore.Projection{
		ID:     pa.projID,
		Source: sourceID,
		Start:  sp.start,
		End:    sp.end,
		Body:   rootBody,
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

		if err := m.putProjectionSafe(ctx, pgstore.Projection{
			ID:     chunkProjID,
			Source: sourceID,
			Parent: pa.projID, // strictly depth 1 (< 16 limit in pm_projection_reason)
			Start:  cStart,
			End:    cEnd,
			Body:   cBody,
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

// putProjectionSafe inserts p idempotently (tolerating 23505 on retries) and automatically halves p.Body
// on SQLSTATE 54000 (program_limit_exceeded / tsvector > 1 MiB) while strictly preserving authentic raw byte spans.
func (m *Manager) putProjectionSafe(ctx context.Context, p pgstore.Projection, pa plannedArtifact, rawBody []byte, sp canonicalSpan) error {
	cur := p
	cur.Body = pgTextSafe(cur.Body)
	budget := len(cur.Body)
	rawSlice := rawBody[sp.start:sp.end]
	for attempt := 0; attempt < 6; attempt++ {
		cur.Body = pgTextSafe(cur.Body)
		err := m.store.PG().PutProjection(ctx, m.store.Scope(), cur)
		if err == nil || isUniqueViolation(err) {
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
	if err := m.store.PG().PutProjection(ctx, m.store.Scope(), cur); err != nil && !isUniqueViolation(err) {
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
		rescan := time.NewTicker(45 * time.Second)
		defer rescan.Stop()
		pending := false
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
					}
				}
				if !pending {
					pending = true
					timer.Reset(800 * time.Millisecond)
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
	low := strings.ToLower(ws)
	for _, ex := range m.excludeWorkspaces {
		if ex != "" && strings.Contains(low, strings.ToLower(ex)) {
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
