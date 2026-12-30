package importers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/buildsense-ai/pledge-mem/core/tracelift"
	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/pi-dal/smashmem/internal/store"
)

// DefaultEvictedBacktraceBudget is SMASH #47's 24 KiB wave-stratified evicted backtrace budget.
const DefaultEvictedBacktraceBudget = 24 * 1024

// EvictedBacktraceResult holds the wave-stratified evicted tool_return artifacts
// recovered from a raw ATIF-v1.x or organic Tree-JSONL trace under a strict byte budget.
type EvictedBacktraceResult struct {
	SessionID  string                       `json:"session_id"`
	Format     string                       `json:"format"`
	OutputID   string                       `json:"output_id"`
	ByteBudget int                          `json:"byte_budget"`
	UsedBytes  int                          `json:"used_bytes"`
	Artifacts  []tracelift.LiftedArtifact   `json:"artifacts"`
}

// ATIFAdapter deterministically ingests public Harbor ATIF-v1.x JSON trajectories
// and organically compacted/rewound Tree-JSONL logs via SMASH core/tracelift.
type ATIFAdapter struct {
	defaultDir string
}

// NewATIFAdapter returns an ATIFAdapter rooted at dir.
func NewATIFAdapter(dir string) *ATIFAdapter { return &ATIFAdapter{defaultDir: dir} }

func (a *ATIFAdapter) Name() string        { return "atif" }
func (a *ATIFAdapter) DisplayName() string { return "Harbor ATIF-v1.8" }
func (a *ATIFAdapter) Format() string      { return "ATIF-v1.8 JSON / Tree-JSONL" }
func (a *ATIFAdapter) DefaultDir() string  { return a.defaultDir }

// Discover walks rootDir for .json (Harbor ATIF-v1.x) and .jsonl (organic Tree-JSONL) files.
// Returns nil, nil gracefully when rootDir does not exist.
// Ordering places child/subagent trajectories before parents deterministically so
// delegation targets are available early (supplemented by Manager.Import's batch second pass).
func (a *ATIFAdapter) Discover(_ context.Context, rootDir string, limit int) ([]DiscoveredItem, error) {
	if strings.TrimSpace(rootDir) == "" {
		return nil, nil
	}
	st, err := os.Stat(rootDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if !st.IsDir() {
		return nil, nil
	}

	var items []DiscoveredItem
	err = filepath.WalkDir(rootDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		low := strings.ToLower(d.Name())
		if !strings.HasSuffix(low, ".json") && !strings.HasSuffix(low, ".jsonl") {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() == 0 {
			return nil
		}
		items = append(items, DiscoveredItem{
			SourceKind: "atif",
			SourceKey:  path,
			MtimeNs:    info.ModTime().UnixNano(),
			ByteSize:   info.Size(),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}

	sort.Slice(items, func(i, j int) bool {
		ci := looksLikeSubagentPath(items[i].SourceKey)
		cj := looksLikeSubagentPath(items[j].SourceKey)
		if ci != cj {
			return ci
		}
		if items[i].MtimeNs != items[j].MtimeNs {
			return items[i].MtimeNs > items[j].MtimeNs
		}
		return items[i].SourceKey < items[j].SourceKey
	})
	if limit > 0 && len(items) > limit {
		return items[:limit], nil
	}
	return items, nil
}

func looksLikeSubagentPath(p string) bool {
	low := strings.ToLower(filepath.ToSlash(p))
	return strings.Contains(low, "subagent") || strings.Contains(low, "/children/") || strings.Contains(low, "/child/")
}

func isATIFJSONBytes(raw []byte) bool {
	var head struct {
		SchemaVersion string `json:"schema_version"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return false
	}
	return strings.HasPrefix(head.SchemaVersion, "ATIF-v1.")
}

func liftTraceBytes(sourceID, format string, raw []byte) (*tracelift.LiftedTrajectory, error) {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "atif", "json", "atif-v1.8", "atif-v1":
		return tracelift.LiftATIF(sourceID, raw)
	case "tree_jsonl", "tree-jsonl", "jsonl":
		return tracelift.LiftOrganicTreeJSONL(sourceID, raw)
	case "":
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) > 0 && trimmed[0] == '{' && isATIFJSONBytes(trimmed) {
			return tracelift.LiftATIF(sourceID, raw)
		}
		return tracelift.LiftOrganicTreeJSONL(sourceID, raw)
	default:
		return nil, fmt.Errorf("atif: unsupported trace format %q", format)
	}
}

// Parse lifts an ATIF-v1.x JSON or organic Tree-JSONL file using core/tracelift,
// verifies every projection's raw [ByteStart, ByteEnd) SHA-256 digest fail-closed,
// and attaches the lossless LiftedTrajectory for 1:1 persistence into pgstore.
func (a *ATIFAdapter) Parse(_ context.Context, rootDir string, item DiscoveredItem) (*NormalizedSession, error) {
	raw, err := os.ReadFile(item.SourceKey)
	if err != nil {
		return nil, err
	}
	low := strings.ToLower(item.SourceKey)
	sourceID := atifThreadID(rootDir, item.SourceKey)

	var lifted *tracelift.LiftedTrajectory
	switch {
	case strings.HasSuffix(low, ".json"):
		if !isATIFJSONBytes(raw) {
			return nil, nil
		}
		lifted, err = tracelift.LiftATIF(sourceID, raw)
	case strings.HasSuffix(low, ".jsonl"):
		lifted, err = tracelift.LiftOrganicTreeJSONL(sourceID, raw)
	default:
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("tracelift %s: %w", filepath.Base(item.SourceKey), err)
	}
	if err := tracelift.VerifyProjections(raw, lifted.Projections); err != nil {
		return nil, fmt.Errorf("verify projections %s: %w", filepath.Base(item.SourceKey), err)
	}

	threadID := sourceID
	if lifted.SessionID != "" {
		threadID = lifted.SessionID
	}

	workspace := filepath.Dir(item.SourceKey)
	if rootDir != "" {
		if rel, relErr := filepath.Rel(rootDir, filepath.Dir(item.SourceKey)); relErr == nil && rel != "." && !strings.HasPrefix(rel, "..") {
			workspace = rel
		} else {
			workspace = filepath.Base(filepath.Dir(item.SourceKey))
		}
	}

	modTime := time.Unix(0, item.MtimeNs)
	if item.MtimeNs <= 0 {
		modTime = time.Now()
	}

	sess := &NormalizedSession{
		ThreadID:   threadID,
		SourceKind: "atif",
		SourcePath: item.SourceKey,
		Workspace:  workspace,
		StartedAt:  modTime,
		UpdatedAt:  modTime,
		RawBody:    raw,
		Lifted:     lifted,
		Metadata: map[string]any{
			"lifter_format":      lifted.Format,
			"schema_version":     lifted.SchemaVersion,
			"lifted_session_id":  lifted.SessionID,
			"active_leaf_id":     lifted.ActiveLeafID,
			"lifted_delegations": len(lifted.Delegations),
			"lifted_checkpoints": len(lifted.Checkpoints),
		},
	}

	// Populate concise Turn views for title extraction / UI TurnCount compatibility
	// while adapter.go persists sess.Lifted 1:1 into M0 & E.
	for i, la := range lifted.Artifacts {
		kind := pgstore.HGMessage
		switch la.Kind {
		case tracelift.ArtifactToolCall:
			kind = pgstore.HGToolCall
		case tracelift.ArtifactToolReturn:
			kind = pgstore.HGToolReturn
		case tracelift.ArtifactCompactionSummary:
			kind = pgstore.HGCheckpoint
		}
		sess.Turns = append(sess.Turns, Turn{
			Step:        i + 1,
			EntryID:     la.EventID,
			Role:        la.Role,
			Kind:        kind,
			CallID:      la.ToolCallID,
			ToolName:    la.ToolName,
			Body:        la.Content,
			RawStart:    la.ByteStart,
			RawEnd:      la.ByteEnd,
			IsMeta:      la.IsMeta,
			BranchState: la.BranchState,
		})
	}

	for _, d := range lifted.Delegations {
		childRef := strings.TrimSpace(d.ChildSessionID)
		if childRef == "" {
			childRef = strings.TrimSpace(d.TrajectoryPath)
		}
		trajPath := strings.TrimSpace(d.TrajectoryPath)
		if trajPath != "" && !filepath.IsAbs(trajPath) {
			resolved := filepath.Clean(filepath.Join(filepath.Dir(item.SourceKey), trajPath))
			trajPath = resolved
		}
		sess.Delegations = append(sess.Delegations, DelegationSpec{
			ParentCallArtifactID:   d.ParentCallArtifactID,
			ParentCallID:           d.ParentCallID,
			ParentReturnArtifactID: d.ParentReturnID,
			ChildSessionRef:        childRef,
			ChildTrajectoryPath:    trajPath,
		})
	}

	return sess, nil
}

func atifThreadID(rootDir, path string) string {
	base := path
	if rootDir != "" {
		if rel, err := filepath.Rel(rootDir, path); err == nil && !strings.HasPrefix(rel, "..") {
			base = rel
		}
	}
	base = strings.TrimSuffix(base, filepath.Ext(base))
	return strings.ReplaceAll(filepath.ToSlash(base), "/", "-")
}

// BacktraceEvictedFromRaw lifts raw ATIF-v1.x JSON or organic Tree-JSONL bytes,
// enforces fail-closed M0 SHA-256 verification, and recovers wave-stratified evicted
// tool_return prerequisites bounded by byteBudget (defaulting to 24 KiB when <= 0).
func BacktraceEvictedFromRaw(
	sourceID string,
	format string,
	raw []byte,
	outputID string,
	queryEntities []string,
	byteBudget int,
) (EvictedBacktraceResult, error) {
	if byteBudget <= 0 {
		byteBudget = DefaultEvictedBacktraceBudget
	}
	lifted, err := liftTraceBytes(sourceID, format, raw)
	if err != nil {
		return EvictedBacktraceResult{}, err
	}
	arts, err := lifted.BacktraceEvictedWithBudget(raw, outputID, queryEntities, byteBudget)
	if err != nil {
		return EvictedBacktraceResult{}, err
	}
	used := 0
	for _, a := range arts {
		used += len(a.Content)
	}
	return EvictedBacktraceResult{
		SessionID:  lifted.SessionID,
		Format:     lifted.Format,
		OutputID:   outputID,
		ByteBudget: byteBudget,
		UsedBytes:  used,
		Artifacts:  arts,
	}, nil
}

// isControlPlaneMetaText detects harness-injected control-plane/meta wrappers
// (skill preambles, system reminders, inline skills) so importers can gate them
// with IsMeta=true in pm_projections and exclude them from active Vis(m).
func isControlPlaneMetaText(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" {
		return false
	}
	low := strings.ToLower(t)
	for _, pfx := range []string{
		"<extremely_important>",
		"<system-reminder>",
		"<inline_skills>",
		"<inline-skill>",
		"<environment_context>",
		"<available_skills>",
		"<skills_instructions>",
	} {
		if strings.HasPrefix(low, pfx) {
			return true
		}
	}
	return store.IsPureInlineSkill(t, "")
}
