package importers

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/fsnotify/fsnotify"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/store"
)

// Turn represents one normalized turn/step from any coding agent session.
type Turn struct {
	Step       int
	Role       string // user | assistant | tool_call | tool_return | system
	Kind       pgstore.HGKind
	CallID     string
	ToolName   string
	Body       string
	Timestamp  time.Time
	Entities   []string
}

// NormalizedSession is the canonical intermediate representation written into SMASH M0 + E + sm_threads.
type NormalizedSession struct {
	ThreadID   string
	SourceKind string // pi | codex | claude | agy | custom
	SourcePath string
	Title      string
	Workspace  string
	StartedAt  time.Time
	UpdatedAt  time.Time
	RawBody    []byte // Canonical UTF-8 transcript stored in pm_sources (M0)
	Turns      []Turn // Projected into pm_projections (M0) + pm_hg_artifacts/hyperedges (E)
	Metadata   map[string]any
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
		items, err := a.Discover(ctx, dir, limitPerSource)
		if err != nil {
			rep.Errors++
			rep.ErrorMsgs = append(rep.ErrorMsgs, fmt.Sprintf("%s discover: %v", a.Name(), err))
			continue
		}
		for _, it := range items {
			if ctx.Err() != nil {
				break
			}
			rep.Scanned++
			if m.isExcludedWorkspace(it.Workspace) {
				rep.Skipped++
				continue
			}
			cur, exists, err := m.store.GetSyncCursor(ctx, a.Name(), it.SourceKey)
			if err == nil && exists && cur.MtimeNs == it.MtimeNs && cur.ByteSize == it.ByteSize && it.MtimeNs > 0 {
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
			hash := store.SHA256Hex(sess.RawBody)
			if exists && cur.ContentHash == hash && hash != "" {
				rep.Skipped++
				_ = m.store.PutSyncCursor(ctx, store.SyncCursor{
					SourceKind: a.Name(), SourceKey: it.SourceKey, MtimeNs: it.MtimeNs, ByteSize: it.ByteSize, ContentHash: hash, StepCursor: len(sess.Turns),
				})
				continue
			}
			if err := m.IngestSession(ctx, sess); err != nil {
				rep.Errors++
				if len(rep.ErrorMsgs) < 20 {
					rep.ErrorMsgs = append(rep.ErrorMsgs, fmt.Sprintf("%s ingest %s: %v", a.Name(), sess.ThreadID, err))
				}
				continue
			}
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

// IngestSession writes a NormalizedSession into SMASH Layer M0 (pm_sources + pm_projections),
// Layer E (pm_hg_artifacts + pm_hg_hyperedges), and companion sm_threads.
func (m *Manager) IngestSession(ctx context.Context, sess *NormalizedSession) error {
	if sess == nil || sess.ThreadID == "" {
		return fmt.Errorf("empty session")
	}
	const maxTurns = 160
	totalTurns := len(sess.Turns)
	selectedTurns := selectTurnsPreservingDialogue(sess.Turns, maxTurns)

	// Build canonical M0 transcript with exact byte spans per turn so every projection hashes cleanly.
	var buf bytes.Buffer
	type span struct {
		start int
		end   int
		turn  Turn
	}
	spans := make([]span, 0, len(selectedTurns))
	for i, t := range selectedTurns {
		start := buf.Len()
		body := truncateText(strings.TrimSpace(t.Body), 4000)
		line := fmt.Sprintf("[%s step=%d] %s\n", t.Role, i+1, body)
		buf.WriteString(line)
		end := buf.Len()
		t.Body = body
		spans = append(spans, span{start: start, end: end, turn: t})
	}
	rawBody := buf.Bytes()
	if len(rawBody) == 0 {
		rawBody = sess.RawBody
	}
	sess.RawBody = rawBody

	revSuffix := store.SHA256Hex(rawBody)[:8]
	sourceID := "src-" + sanitizeID(sess.SourceKind+"-"+sess.ThreadID)
	sessionID := "sess-" + sanitizeID(sess.SourceKind+"-"+sess.ThreadID) + "-" + revSuffix

	// 1. M0 source (immutable byte-anchored root).
	if err := m.store.PG().PutSource(ctx, m.store.Scope(), sourceID, rawBody); err != nil {
		return fmt.Errorf("PutSource %s: %w", sourceID, err)
	}

	// 2. M0 per-turn projections + Layer E execution hypergraph artifacts & causal hyperedges.
	var prevArtIDs []string
	callByID := map[string]string{}
	artCount := 0
	for i, sp := range spans {
		step := i + 1
		projID := fmt.Sprintf("proj-%s-%s-t%d", sanitizeID(sess.ThreadID), revSuffix, step)
		artID := fmt.Sprintf("art-%s-%s-t%d", sanitizeID(sess.ThreadID), revSuffix, step)
		bodySlice := string(rawBody[sp.start:sp.end])

		// Projections & HG artifacts are append-only; ignore duplicate primary keys on incremental re-sync.
		_ = m.store.PG().PutProjection(ctx, m.store.Scope(), pgstore.Projection{
			ID:     projID,
			Source: sourceID,
			Start:  sp.start,
			End:    sp.end,
			Body:   bodySlice,
		})

		kind := sp.turn.Kind
		if kind == "" {
			kind = pgstore.HGMessage
		}
		err := m.store.PG().PutArtifact(ctx, m.store.Scope(), sessionID, pgstore.HGArtifact{
			ID:           artID,
			Kind:         kind,
			Step:         step,
			Body:         truncateText(sp.turn.Body, 4000),
			Entities:     sp.turn.Entities,
			ProjectionID: projID,
		})
		if err == nil {
			artCount++
		}
		if kind == pgstore.HGToolCall && sp.turn.CallID != "" {
			callByID[sp.turn.CallID] = artID
		}
		if len(prevArtIDs) > 0 {
			he := pgstore.Hyperedge{
				ID:   fmt.Sprintf("he-%s-%d", sanitizeID(sess.ThreadID), step),
				Step: step,
				Vis:  lastN(prevArtIDs, 4),
				Out:  []string{artID},
			}
			if kind == pgstore.HGToolReturn && sp.turn.CallID != "" {
				if cid, ok := callByID[sp.turn.CallID]; ok {
					he.FnEdges = []pgstore.FnEdge{{CallID: cid, ReturnID: artID}}
				}
			}
			_ = m.store.PG().AppendHyperedge(ctx, m.store.Scope(), sessionID, he)
		}
		prevArtIDs = append(prevArtIDs, artID)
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
		ArtifactCount: max(artCount, len(selectedTurns)),
		StartedAt:     sess.StartedAt,
		UpdatedAt:     sess.UpdatedAt,
		Metadata:      sess.Metadata,
	})
}

// StartWatcher launches a debounced fsnotify background watcher for configured session directories.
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
	watched := 0
	for _, dir := range m.dirs {
		if dir == "" {
			continue
		}
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			if watcher.Add(dir) == nil {
				watched++
			}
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
		pending := false
		for {
			select {
			case <-ctx.Done():
				return
			case <-stopCh:
				return
			case _, ok := <-watcher.Events:
				if !ok {
					return
				}
				if !pending {
					pending = true
					timer.Reset(3 * time.Second)
				}
			case <-watcher.Errors:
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

func selectTurnsPreservingDialogue(turns []Turn, maxTurns int) []Turn {
	if len(turns) <= maxTurns {
		return turns
	}
	keep := make([]bool, len(turns))
	kept := 0
	// 1. Always preserve user & assistant dialogue turns first (preferring earliest + latest if >maxTurns).
	var dialogueIdx []int
	for i, t := range turns {
		if t.Role == "user" || t.Role == "assistant" {
			dialogueIdx = append(dialogueIdx, i)
		}
	}
	if len(dialogueIdx) <= maxTurns {
		for _, idx := range dialogueIdx {
			keep[idx] = true
			kept++
		}
	} else {
		headN := maxTurns / 4
		tailN := maxTurns - headN
		for _, idx := range dialogueIdx[:headN] {
			keep[idx] = true
			kept++
		}
		for _, idx := range dialogueIdx[len(dialogueIdx)-tailN:] {
			keep[idx] = true
			kept++
		}
	}
	// 2. Fill remaining budget with recent tool steps so execution hypergraph E stays rich.
	for i := len(turns) - 1; i >= 0 && kept < maxTurns; i-- {
		if !keep[i] {
			keep[i] = true
			kept++
		}
	}
	out := make([]Turn, 0, kept)
	for i, t := range turns {
		if keep[i] {
			out = append(out, t)
		}
	}
	return out
}

func truncateText(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	rs := []rune(s)
	if len(rs) <= maxRunes {
		return s
	}
	return string(rs[:maxRunes-1]) + "…"
}

func lastN(ss []string, n int) []string {
	if len(ss) <= n {
		return append([]string(nil), ss...)
	}
	return append([]string(nil), ss[len(ss)-n:]...)
}

func sortItemsNewestFirst(items []DiscoveredItem, limit int) []DiscoveredItem {
	sort.Slice(items, func(i, j int) bool { return items[i].MtimeNs > items[j].MtimeNs })
	if limit > 0 && len(items) > limit {
		return items[:limit]
	}
	return items
}
