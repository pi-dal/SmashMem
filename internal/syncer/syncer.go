package syncer

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/jackc/pgx/v5"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/store"
)

const (
	BundleVersionLegacy             = 1
	BundleVersionCompactVis         = 2 // adds compact pm_hg_vis_specs / pm_hg_vis_deltas; rejected by legacy v1 readers
	BundleVersionChunkedSources     = 3 // adds deduplicated M0 source chunks + manifests; rejected by v1/v2 readers
	BundleVersionIncrementalSources = 4 // adds multi-source incremental sessions & versioned thread_sources; rejected by v1/v2/v3 readers
	BundleVersion                   = BundleVersionIncrementalSources
)

// ErrSyncConflict is returned when an incoming sync bundle attempts to merge divergent
// M0/E/D content or inconsistent session versions under an existing immutable identifier.
// ApplyBundle refuses the bundle atomically before committing so local state is never partially mixed.
var ErrSyncConflict = errors.New("sync conflict")

// ErrIncompleteBundle is returned when an incoming sync bundle is missing required
// referenced records (e.g. a torn export whose thread head source or session artifacts
// are absent). ApplyBundle refuses incomplete bundles atomically before writing.
var ErrIncompleteBundle = errors.New("incomplete sync bundle")

// Bundle is a portable, content-addressed snapshot of all three SMASH layers (M0 / E / D)
// plus companion SmashMem tables, designed for conflict-free idempotent cross-device merging.
type Bundle struct {
	Version     int       `json:"version"`
	DeviceID    string    `json:"device_id"`
	Scope       string    `json:"scope"`
	GeneratedAt time.Time `json:"generated_at"`

	// Layer M0 (immutable byte-anchored roots)
	Sources         []SourceRow         `json:"sources"`
	SourceChunks    []SourceChunkRow    `json:"source_chunks,omitempty"`
	SourceManifests []SourceManifestRow `json:"source_manifests,omitempty"`
	Projections     []ProjectionRow     `json:"projections"`

	// Layer E (session execution hypergraph)
	HGArtifacts   []HGArtifactRow   `json:"hg_artifacts"`
	HGHyperedges  []HGHyperedgeRow  `json:"hg_hyperedges"`
	HGVis         []HGEdgeRefRow    `json:"hg_vis"`
	HGVisSpecs    []HGVisSpecRow    `json:"hg_vis_specs,omitempty"`
	HGVisDeltas   []HGVisDeltaRow   `json:"hg_vis_deltas,omitempty"`
	HGOut         []HGEdgeRefRow    `json:"hg_out"`
	HGFnEdges     []HGFnEdgeRow     `json:"hg_fn_edges"`
	HGCheckpoints []HGCheckpointRow `json:"hg_checkpoints,omitempty"`

	// Layer D (cross-session dependency graph)
	Documents      []DocumentRow      `json:"documents"`
	Revisions      []RevisionRow      `json:"revisions"`
	Entries        []EntryRow         `json:"entries"`
	Links          []LinkRow          `json:"links"`
	Manifests      []ManifestRow      `json:"manifests"`
	EntryManifests []EntryManifestRow `json:"entry_manifests"`
	MemoryMeta     []MemoryMetaRow    `json:"memory_meta"`

	// Companion SmashMem state
	Threads       []ThreadRow       `json:"threads"`
	ThreadSources []ThreadSourceRow `json:"thread_sources,omitempty"`
	Overlays      []OverlayRow      `json:"overlays"`
	OverlayNodes  []OverlayNodeRow `json:"overlay_nodes"`
	OverlayEdges  []OverlayEdgeRow `json:"overlay_edges"`
	ExtEdgeTypes  []ExtEdgeTypeRow `json:"ext_edge_types"`
	ExtLinks      []ExtLinkRow     `json:"ext_links"`
	WorkingMemory []WorkingMemRow  `json:"working_memory"`
}

type SourceRow struct {
	SourceID    string `json:"source_id"`
	Body        []byte `json:"body,omitempty"`
	Withdrawn   bool   `json:"withdrawn"`
	StorageMode string `json:"storage_mode,omitempty"`
	BodyBytes   int    `json:"body_bytes,omitempty"`
	BodySHA256  []byte `json:"body_sha256,omitempty"`
}

type SourceChunkRow struct {
	ChunkSHA256 []byte `json:"chunk_sha256"`
	ByteLength  int    `json:"byte_length"`
	Data        []byte `json:"data"`
}

type SourceManifestRow struct {
	SourceID    string `json:"source_id"`
	ChunkIdx    int    `json:"chunk_idx"`
	ChunkSHA256 []byte `json:"chunk_sha256"`
	ByteStart   int    `json:"byte_start"`
	ByteEnd     int    `json:"byte_end"`
}

type ProjectionRow struct {
	ProjectionID string  `json:"projection_id"`
	SourceID     string  `json:"source_id"`
	ParentID     *string `json:"parent_id,omitempty"`
	ByteStart    int     `json:"byte_start"`
	ByteEnd      int     `json:"byte_end"`
	Digest       []byte  `json:"digest"`
	Body         string  `json:"body"`
}

type HGArtifactRow struct {
	SessionID    string   `json:"session_id"`
	ArtifactID   string   `json:"artifact_id"`
	Kind         string   `json:"kind"`
	StepIdx      int      `json:"step_idx"`
	Body         string   `json:"body"`
	Entities     []string `json:"entities"`
	ProjectionID *string  `json:"projection_id,omitempty"`
}

type HGHyperedgeRow struct {
	SessionID string `json:"session_id"`
	EdgeID    string `json:"edge_id"`
	StepIdx   int    `json:"step_idx"`
}

type HGEdgeRefRow struct {
	SessionID  string `json:"session_id"`
	EdgeID     string `json:"edge_id"`
	ArtifactID string `json:"artifact_id"`
}

type HGVisSpecRow struct {
	SessionID      string `json:"session_id"`
	EdgeID         string `json:"edge_id"`
	BaseEdgeID     string `json:"base_edge_id"`
	IncludeBaseOut bool   `json:"include_base_out"`
}

type HGVisDeltaRow struct {
	SessionID  string `json:"session_id"`
	EdgeID     string `json:"edge_id"`
	ArtifactID string `json:"artifact_id"`
	Op         string `json:"op"`
}

type HGFnEdgeRow struct {
	SessionID string `json:"session_id"`
	CallID    string `json:"call_id"`
	ReturnID  string `json:"return_id"`
}

type HGCheckpointRow struct {
	SessionID           string   `json:"session_id"`
	CheckpointID        string   `json:"checkpoint_id"`
	Revision            int      `json:"revision"`
	PrevCheckpointID    *string  `json:"prev_checkpoint_id,omitempty"`
	SummaryArtifactID   string   `json:"summary_artifact_id"`
	SummarySHA256       []byte   `json:"summary_sha256"`
	CoveredSubgraphHash []byte   `json:"covered_subgraph_sha256"`
	LastMessageRef      string   `json:"last_message_ref"`
	FrontierRefs        []string `json:"frontier_refs"`
}

type DocumentRow struct {
	DocID        string `json:"doc_id"`
	HeadRevision int    `json:"head_revision"`
}

type RevisionRow struct {
	DocID    string `json:"doc_id"`
	Revision int    `json:"revision"`
}

type EntryRow struct {
	DocID    string `json:"doc_id"`
	Revision int    `json:"revision"`
	EID      string `json:"eid"`
	Body     string `json:"body"`
	Status   string `json:"status"`
}

type LinkRow struct {
	DocID       string `json:"doc_id"`
	Revision    int    `json:"revision"`
	SrcEID      string `json:"src_eid"`
	Kind        string `json:"kind"`
	DstDocID    string `json:"dst_doc_id"`
	DstRevision int    `json:"dst_revision"`
	DstEID      string `json:"dst_eid"`
}

type ManifestRow struct {
	DocID        string `json:"doc_id"`
	Revision     int    `json:"revision"`
	ProjectionID string `json:"projection_id"`
}

type EntryManifestRow struct {
	DocID        string `json:"doc_id"`
	Revision     int    `json:"revision"`
	EID          string `json:"eid"`
	ProjectionID string `json:"projection_id"`
}

type MemoryMetaRow struct {
	Doc        string    `json:"doc"`
	Revision   int       `json:"revision"`
	EID        string    `json:"eid"`
	Title      string    `json:"title"`
	UnitType   string    `json:"unit_type"`
	Importance float64   `json:"importance"`
	Labels     []string  `json:"labels"`
	Origin     string    `json:"origin"`
	Favorite   bool      `json:"favorite"`
	ThreadID   string    `json:"thread_id"`
	Workspace  string    `json:"workspace,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

type ThreadRow struct {
	ThreadID      string    `json:"thread_id"`
	SourceKind    string    `json:"source_kind"`
	SourceID      string    `json:"source_id"`
	SessionID     string    `json:"session_id"`
	Title         string    `json:"title"`
	Workspace     string    `json:"workspace"`
	SourcePath    string    `json:"source_path"`
	TurnCount     int       `json:"turn_count"`
	ArtifactCount int       `json:"artifact_count"`
	Favorite      bool      `json:"favorite"`
	StartedAt     time.Time `json:"started_at"`
	UpdatedAt     time.Time `json:"updated_at"`
	Metadata      []byte    `json:"metadata"`
}

type ThreadSourceRow struct {
	ThreadID  string    `json:"thread_id"`
	SessionID string    `json:"session_id"`
	SourceID  string    `json:"source_id"`
	Workspace string    `json:"workspace,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

type OverlayRow struct {
	OverlayID   string `json:"overlay_id"`
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Description string `json:"description"`
	Enabled     bool   `json:"enabled"`
	Color       string `json:"color"`
}

type OverlayNodeRow struct {
	OverlayID   string `json:"overlay_id"`
	NodeID      string `json:"node_id"`
	Label       string `json:"label"`
	NodeType    string `json:"node_type"`
	AnchorLayer string `json:"anchor_layer"`
	AnchorID    string `json:"anchor_id"`
	Properties  []byte `json:"properties"`
}

type OverlayEdgeRow struct {
	OverlayID  string `json:"overlay_id"`
	SrcNodeID  string `json:"src_node_id"`
	DstNodeID  string `json:"dst_node_id"`
	Relation   string `json:"relation"`
	Properties []byte `json:"properties"`
}

type ExtEdgeTypeRow struct {
	Name              string `json:"name"`
	Description       string `json:"description"`
	Color             string `json:"color"`
	PropagatesClosure bool   `json:"propagates_closure"`
	Directed          bool   `json:"directed"`
}

type ExtLinkRow struct {
	SrcLayer string  `json:"src_layer"`
	SrcID    string  `json:"src_id"`
	DstLayer string  `json:"dst_layer"`
	DstID    string  `json:"dst_id"`
	EdgeType string  `json:"edge_type"`
	Weight   float64 `json:"weight"`
	Metadata []byte  `json:"metadata"`
}

type WorkingMemRow struct {
	DayKey    string    `json:"day_key"`
	Content   string    `json:"content"`
	Source    string    `json:"source"`
	UpdatedAt time.Time `json:"updated_at"`
}

// MergeStats counts newly applied records from a peer Bundle.
type MergeStats struct {
	SourcesAdded        int `json:"sources_added"`
	ProjectionsAdded    int `json:"projections_added"`
	ArtifactsAdded      int `json:"artifacts_added"`
	EntriesAdded        int `json:"entries_added"`
	ThreadsMerged       int `json:"threads_merged"`
	OverlaysMerged      int `json:"overlays_merged"`
	WorkingMemoryMerged int `json:"working_memory_merged"`
}

// SyncReport summarizes one SyncNow run across Folder/iCloud and/or Remote Peer HTTP.
type SyncReport struct {
	DeviceID    string     `json:"device_id"`
	Mode        string     `json:"mode"`
	StartedAt   time.Time  `json:"started_at"`
	DurationMs  float64    `json:"duration_ms"`
	FolderPath  string     `json:"folder_path,omitempty"`
	PeerFiles   int        `json:"peer_files"`
	RemoteURL   string     `json:"remote_url,omitempty"`
	RemoteOK    bool       `json:"remote_ok,omitempty"`
	Merged      MergeStats `json:"merged"`
	ExportBytes int        `json:"export_bytes"`
	PeerErrors  []string   `json:"peer_errors,omitempty"`
	Error       string     `json:"error,omitempty"`
}

// Status reports live sync configuration, discovered peer files, and last sync outcome.
type Status struct {
	Enabled         bool        `json:"enabled"`
	DeviceID        string      `json:"device_id"`
	Mode            string      `json:"mode"`
	FolderPath      string      `json:"folder_path"`
	ICloudPath      string      `json:"icloud_path"`
	RemoteURL       string      `json:"remote_url,omitempty"`
	HasToken        bool        `json:"has_token"`
	AutoIntervalSec int         `json:"auto_interval_sec"`
	PeerFiles       []string    `json:"peer_files"`
	LastSync        *SyncReport `json:"last_sync,omitempty"`
}

// Service manages cross-device synchronization for a SmashMem Store.
type Service struct {
	store  *store.Store
	client *http.Client

	mu       sync.RWMutex
	cfg      config.SyncConfig
	lastSync *SyncReport
	stopCh   chan struct{}
}

func New(s *store.Store, cfg config.SyncConfig) *Service {
	return &Service{
		store:  s,
		client: &http.Client{Timeout: 45 * time.Second},
		cfg:    cfg,
	}
}

func (svc *Service) UpdateConfig(cfg config.SyncConfig) {
	svc.mu.Lock()
	defer svc.mu.Unlock()
	svc.cfg = cfg
}

func (svc *Service) Config() config.SyncConfig {
	svc.mu.RLock()
	defer svc.mu.RUnlock()
	return svc.cfg
}

func (svc *Service) Status() Status {
	svc.mu.RLock()
	cfg := svc.cfg
	last := svc.lastSync
	svc.mu.RUnlock()

	var peers []string
	if cfg.FolderPath != "" {
		if entries, err := os.ReadDir(cfg.FolderPath); err == nil {
			own := cfg.DeviceID + ".smashsync.json.gz"
			for _, e := range entries {
				if !e.IsDir() && strings.HasSuffix(e.Name(), ".smashsync.json.gz") && e.Name() != own {
					peers = append(peers, e.Name())
				}
			}
		}
	}
	return Status{
		Enabled:         cfg.Enabled,
		DeviceID:        cfg.DeviceID,
		Mode:            cfg.Mode,
		FolderPath:      cfg.FolderPath,
		ICloudPath:      config.DefaultICloudSyncDir(),
		RemoteURL:       cfg.RemoteURL,
		HasToken:        strings.TrimSpace(cfg.RemoteToken) != "",
		AutoIntervalSec: cfg.AutoIntervalSec,
		PeerFiles:       peers,
		LastSync:        last,
	}
}

// StartLoop launches a quiet periodic sync loop when Sync is enabled.
func (svc *Service) StartLoop(ctx context.Context) {
	svc.mu.Lock()
	if svc.stopCh != nil {
		svc.mu.Unlock()
		return
	}
	stopCh := make(chan struct{})
	svc.stopCh = stopCh
	svc.mu.Unlock()

	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		var lastRun time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case <-stopCh:
				return
			case <-ticker.C:
				cfg := svc.Config()
				if !cfg.Enabled {
					continue
				}
				interval := time.Duration(max(30, cfg.AutoIntervalSec)) * time.Second
				if time.Since(lastRun) >= interval {
					lastRun = time.Now()
					_, _ = svc.SyncNow(ctx)
				}
			}
		}
	}()
}

func (svc *Service) StopLoop() {
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if svc.stopCh != nil {
		close(svc.stopCh)
		svc.stopCh = nil
	}
}

// ExportBundle extracts a single-snapshot consistent three-layer scope export from PostgreSQL
// inside one REPEATABLE READ READ ONLY transaction (closing every cursor before the next query
// to prevent pgx cursor/pool deadlocks and propagating all query/scan/integrity errors).
func (svc *Service) ExportBundle(ctx context.Context) (Bundle, error) {
	cfg := svc.Config()
	scope := svc.store.Scope()
	db := svc.store.DB()
	b := Bundle{
		Version:     BundleVersionLegacy,
		DeviceID:    cfg.DeviceID,
		Scope:       scope,
		GeneratedAt: time.Now().UTC(),
	}

	tx, err := db.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return Bundle{}, fmt.Errorf("begin export snapshot: %w", err)
	}
	defer tx.Rollback(ctx)
	txPG := svc.store.PG().WithTx(tx)

	// M0
	hasChunkSchema, err := txPG.HasSourceChunkSchema(ctx)
	if err != nil {
		return Bundle{}, fmt.Errorf("check pm_source_chunks schema: %w", err)
	}
	hasChunkedSources := false
	if hasChunkSchema {
		sRows, err := tx.Query(ctx, `
			SELECT source_id, body, withdrawn, storage_mode, COALESCE(body_bytes, 0), body_sha256
			FROM pm_sources WHERE scope=$1 ORDER BY source_id`, scope)
		if err != nil {
			return Bundle{}, fmt.Errorf("export pm_sources: %w", err)
		}
		for sRows.Next() {
			var r SourceRow
			if err := sRows.Scan(&r.SourceID, &r.Body, &r.Withdrawn, &r.StorageMode, &r.BodyBytes, &r.BodySHA256); err != nil {
				sRows.Close()
				return Bundle{}, fmt.Errorf("scan pm_sources: %w", err)
			}
			if r.StorageMode == pgstore.SourceStorageChunked {
				if len(r.Body) != 0 {
					sRows.Close()
					return Bundle{}, fmt.Errorf("verify chunked pm_sources %s: non-null inline body on chunked source", r.SourceID)
				}
				hasChunkedSources = true
				r.Body = nil
			} else {
				r.StorageMode = ""
				r.BodyBytes = 0
				r.BodySHA256 = nil
			}
			b.Sources = append(b.Sources, r)
		}
		sRows.Close()
		if err := sRows.Err(); err != nil {
			return Bundle{}, fmt.Errorf("rows pm_sources: %w", err)
		}

		if hasChunkedSources {
			cRows, err := tx.Query(ctx, `
				SELECT DISTINCT c.chunk_sha256, c.byte_length, c.data
				FROM pm_source_chunks c
				JOIN pm_source_chunk_refs r ON r.scope = c.scope AND r.chunk_sha256 = c.chunk_sha256
				JOIN pm_sources s ON s.scope = r.scope AND s.source_id = r.source_id
				WHERE c.scope = $1 AND s.storage_mode = 'chunked'
				ORDER BY c.chunk_sha256`, scope)
			if err != nil {
				return Bundle{}, fmt.Errorf("export pm_source_chunks: %w", err)
			}
			for cRows.Next() {
				var c SourceChunkRow
				if err := cRows.Scan(&c.ChunkSHA256, &c.ByteLength, &c.Data); err != nil {
					cRows.Close()
					return Bundle{}, fmt.Errorf("scan pm_source_chunks: %w", err)
				}
				b.SourceChunks = append(b.SourceChunks, c)
			}
			cRows.Close()
			if err := cRows.Err(); err != nil {
				return Bundle{}, fmt.Errorf("rows pm_source_chunks: %w", err)
			}

			mRows, err := tx.Query(ctx, `
				SELECT r.source_id, r.chunk_idx, r.chunk_sha256, r.byte_start, r.byte_end
				FROM pm_source_chunk_refs r
				JOIN pm_sources s ON s.scope = r.scope AND s.source_id = r.source_id
				WHERE r.scope = $1 AND s.storage_mode = 'chunked'
				ORDER BY r.source_id, r.chunk_idx`, scope)
			if err != nil {
				return Bundle{}, fmt.Errorf("export pm_source_chunk_refs: %w", err)
			}
			for mRows.Next() {
				var m SourceManifestRow
				if err := mRows.Scan(&m.SourceID, &m.ChunkIdx, &m.ChunkSHA256, &m.ByteStart, &m.ByteEnd); err != nil {
					mRows.Close()
					return Bundle{}, fmt.Errorf("scan pm_source_chunk_refs: %w", err)
				}
				b.SourceManifests = append(b.SourceManifests, m)
			}
			mRows.Close()
			if err := mRows.Err(); err != nil {
				return Bundle{}, fmt.Errorf("rows pm_source_chunk_refs: %w", err)
			}

			// Fail closed on export if any chunked source has missing, non-contiguous, or corrupted chunks
			// in this snapshot (verified in-memory from the snapshot rows with zero extra DB connections).
			if _, err := verifyChunkedBundleSources(b.Sources, b.SourceChunks, b.SourceManifests); err != nil {
				return Bundle{}, fmt.Errorf("verify exported chunked sources: %w", err)
			}
		}
	} else {
		sRows, err := tx.Query(ctx, `SELECT source_id, body, withdrawn FROM pm_sources WHERE scope=$1 ORDER BY source_id`, scope)
		if err != nil {
			return Bundle{}, fmt.Errorf("export pm_sources: %w", err)
		}
		for sRows.Next() {
			var r SourceRow
			if err := sRows.Scan(&r.SourceID, &r.Body, &r.Withdrawn); err != nil {
				sRows.Close()
				return Bundle{}, fmt.Errorf("scan pm_sources: %w", err)
			}
			b.Sources = append(b.Sources, r)
		}
		sRows.Close()
		if err := sRows.Err(); err != nil {
			return Bundle{}, fmt.Errorf("rows pm_sources: %w", err)
		}
	}

	hasContentReuse, err := txPG.HasContentReuseSchema(ctx)
	if err != nil {
		return Bundle{}, fmt.Errorf("check content reuse schema: %w", err)
	}
	projExportTbl := "pm_projections"
	artExportTbl := "pm_hg_artifacts"
	if hasContentReuse {
		projExportTbl = "pm_projections_effective"
		artExportTbl = "pm_hg_artifacts_effective"
	}

	pRows, err := tx.Query(ctx, `SELECT projection_id, source_id, parent_projection_id, byte_start, byte_end, digest, body FROM `+projExportTbl+` WHERE scope=$1 ORDER BY seq ASC`, scope)
	if err != nil {
		return Bundle{}, fmt.Errorf("export pm_projections: %w", err)
	}
	for pRows.Next() {
		var r ProjectionRow
		if err := pRows.Scan(&r.ProjectionID, &r.SourceID, &r.ParentID, &r.ByteStart, &r.ByteEnd, &r.Digest, &r.Body); err != nil {
			pRows.Close()
			return Bundle{}, fmt.Errorf("scan pm_projections: %w", err)
		}
		b.Projections = append(b.Projections, r)
	}
	pRows.Close()
	if err := pRows.Err(); err != nil {
		return Bundle{}, fmt.Errorf("rows pm_projections: %w", err)
	}

	// E
	aRows, err := tx.Query(ctx, `SELECT session_id, artifact_id, kind, step_idx, body, entities, projection_id FROM `+artExportTbl+` WHERE scope=$1 ORDER BY session_id, step_idx`, scope)
	if err != nil {
		return Bundle{}, fmt.Errorf("export pm_hg_artifacts: %w", err)
	}
	for aRows.Next() {
		var r HGArtifactRow
		if err := aRows.Scan(&r.SessionID, &r.ArtifactID, &r.Kind, &r.StepIdx, &r.Body, &r.Entities, &r.ProjectionID); err != nil {
			aRows.Close()
			return Bundle{}, fmt.Errorf("scan pm_hg_artifacts: %w", err)
		}
		b.HGArtifacts = append(b.HGArtifacts, r)
	}
	aRows.Close()
	if err := aRows.Err(); err != nil {
		return Bundle{}, fmt.Errorf("rows pm_hg_artifacts: %w", err)
	}

	heRows, err := tx.Query(ctx, `SELECT session_id, edge_id, step_idx FROM pm_hg_hyperedges WHERE scope=$1`, scope)
	if err != nil {
		return Bundle{}, fmt.Errorf("export pm_hg_hyperedges: %w", err)
	}
	for heRows.Next() {
		var r HGHyperedgeRow
		if err := heRows.Scan(&r.SessionID, &r.EdgeID, &r.StepIdx); err != nil {
			heRows.Close()
			return Bundle{}, fmt.Errorf("scan pm_hg_hyperedges: %w", err)
		}
		b.HGHyperedges = append(b.HGHyperedges, r)
	}
	heRows.Close()
	if err := heRows.Err(); err != nil {
		return Bundle{}, fmt.Errorf("rows pm_hg_hyperedges: %w", err)
	}

	vRows, err := tx.Query(ctx, `SELECT session_id, edge_id, artifact_id FROM pm_hg_vis WHERE scope=$1 ORDER BY session_id, edge_id, artifact_id`, scope)
	if err != nil {
		return Bundle{}, fmt.Errorf("export pm_hg_vis: %w", err)
	}
	for vRows.Next() {
		var r HGEdgeRefRow
		if err := vRows.Scan(&r.SessionID, &r.EdgeID, &r.ArtifactID); err != nil {
			vRows.Close()
			return Bundle{}, fmt.Errorf("scan pm_hg_vis: %w", err)
		}
		b.HGVis = append(b.HGVis, r)
	}
	vRows.Close()
	if err := vRows.Err(); err != nil {
		return Bundle{}, fmt.Errorf("rows pm_hg_vis: %w", err)
	}

	var hasVisSpecs, hasVisDeltas bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('pm_hg_vis_specs') IS NOT NULL, to_regclass('pm_hg_vis_deltas') IS NOT NULL`).Scan(&hasVisSpecs, &hasVisDeltas); err != nil {
		return Bundle{}, fmt.Errorf("check compact vis tables: %w", err)
	}
	if hasVisSpecs != hasVisDeltas {
		return Bundle{}, fmt.Errorf("inconsistent compact vis schema: pm_hg_vis_specs=%v pm_hg_vis_deltas=%v", hasVisSpecs, hasVisDeltas)
	}
	if hasVisSpecs {
		spRows, err := tx.Query(ctx, `SELECT session_id, edge_id, base_edge_id, include_base_out FROM pm_hg_vis_specs WHERE scope=$1 ORDER BY session_id, edge_id`, scope)
		if err != nil {
			return Bundle{}, fmt.Errorf("export pm_hg_vis_specs: %w", err)
		}
		for spRows.Next() {
			var r HGVisSpecRow
			if err := spRows.Scan(&r.SessionID, &r.EdgeID, &r.BaseEdgeID, &r.IncludeBaseOut); err != nil {
				spRows.Close()
				return Bundle{}, fmt.Errorf("scan pm_hg_vis_specs: %w", err)
			}
			b.HGVisSpecs = append(b.HGVisSpecs, r)
		}
		spRows.Close()
		if err := spRows.Err(); err != nil {
			return Bundle{}, fmt.Errorf("rows pm_hg_vis_specs: %w", err)
		}

		dRows, err := tx.Query(ctx, `SELECT session_id, edge_id, artifact_id, op FROM pm_hg_vis_deltas WHERE scope=$1 ORDER BY session_id, edge_id, artifact_id`, scope)
		if err != nil {
			return Bundle{}, fmt.Errorf("export pm_hg_vis_deltas: %w", err)
		}
		for dRows.Next() {
			var r HGVisDeltaRow
			if err := dRows.Scan(&r.SessionID, &r.EdgeID, &r.ArtifactID, &r.Op); err != nil {
				dRows.Close()
				return Bundle{}, fmt.Errorf("scan pm_hg_vis_deltas: %w", err)
			}
			b.HGVisDeltas = append(b.HGVisDeltas, r)
		}
		dRows.Close()
		if err := dRows.Err(); err != nil {
			return Bundle{}, fmt.Errorf("rows pm_hg_vis_deltas: %w", err)
		}
	}
	if len(b.HGVisSpecs) > 0 || len(b.HGVisDeltas) > 0 {
		// Bump bundle version when compact visibility rows are present so older v1 readers
		// explicitly reject the bundle instead of silently ignoring hg_vis_specs/hg_vis_deltas.
		if b.Version < BundleVersionCompactVis {
			b.Version = BundleVersionCompactVis
		}
	}
	if hasChunkedSources {
		// Bump bundle version to v3 when chunked M0 sources are present so v1/v2 readers
		// explicitly reject the bundle instead of importing empty/null pm_sources.body.
		if b.Version < BundleVersionChunkedSources {
			b.Version = BundleVersionChunkedSources
		}
	}

	oRows, err := tx.Query(ctx, `SELECT session_id, edge_id, artifact_id FROM pm_hg_out WHERE scope=$1`, scope)
	if err != nil {
		return Bundle{}, fmt.Errorf("export pm_hg_out: %w", err)
	}
	for oRows.Next() {
		var r HGEdgeRefRow
		if err := oRows.Scan(&r.SessionID, &r.EdgeID, &r.ArtifactID); err != nil {
			oRows.Close()
			return Bundle{}, fmt.Errorf("scan pm_hg_out: %w", err)
		}
		b.HGOut = append(b.HGOut, r)
	}
	oRows.Close()
	if err := oRows.Err(); err != nil {
		return Bundle{}, fmt.Errorf("rows pm_hg_out: %w", err)
	}
	fnRows, err := tx.Query(ctx, `SELECT session_id, call_id, return_id FROM pm_hg_fn_edges WHERE scope=$1`, scope)
	if err != nil {
		return Bundle{}, fmt.Errorf("export pm_hg_fn_edges: %w", err)
	}
	for fnRows.Next() {
		var r HGFnEdgeRow
		if err := fnRows.Scan(&r.SessionID, &r.CallID, &r.ReturnID); err != nil {
			fnRows.Close()
			return Bundle{}, fmt.Errorf("scan pm_hg_fn_edges: %w", err)
		}
		b.HGFnEdges = append(b.HGFnEdges, r)
	}
	fnRows.Close()
	if err := fnRows.Err(); err != nil {
		return Bundle{}, fmt.Errorf("rows pm_hg_fn_edges: %w", err)
	}

	cpRows, err := tx.Query(ctx, `SELECT session_id, checkpoint_id, revision, prev_checkpoint_id, summary_artifact_id, summary_sha256, covered_subgraph_sha256, last_message_ref, frontier_refs FROM pm_hg_checkpoints WHERE scope=$1 ORDER BY session_id, revision ASC`, scope)
	if err != nil {
		return Bundle{}, fmt.Errorf("export pm_hg_checkpoints: %w", err)
	}
	for cpRows.Next() {
		var r HGCheckpointRow
		if err := cpRows.Scan(&r.SessionID, &r.CheckpointID, &r.Revision, &r.PrevCheckpointID, &r.SummaryArtifactID, &r.SummarySHA256, &r.CoveredSubgraphHash, &r.LastMessageRef, &r.FrontierRefs); err != nil {
			cpRows.Close()
			return Bundle{}, fmt.Errorf("scan pm_hg_checkpoints: %w", err)
		}
		b.HGCheckpoints = append(b.HGCheckpoints, r)
	}
	cpRows.Close()
	if err := cpRows.Err(); err != nil {
		return Bundle{}, fmt.Errorf("rows pm_hg_checkpoints: %w", err)
	}

	// D
	docRows, err := tx.Query(ctx, `SELECT doc_id, head_revision FROM pm_documents WHERE scope=$1`, scope)
	if err != nil {
		return Bundle{}, fmt.Errorf("export pm_documents: %w", err)
	}
	for docRows.Next() {
		var r DocumentRow
		if err := docRows.Scan(&r.DocID, &r.HeadRevision); err != nil {
			docRows.Close()
			return Bundle{}, fmt.Errorf("scan pm_documents: %w", err)
		}
		b.Documents = append(b.Documents, r)
	}
	docRows.Close()
	if err := docRows.Err(); err != nil {
		return Bundle{}, fmt.Errorf("rows pm_documents: %w", err)
	}

	revRows, err := tx.Query(ctx, `SELECT doc_id, revision FROM pm_revisions WHERE scope=$1 ORDER BY doc_id, revision`, scope)
	if err != nil {
		return Bundle{}, fmt.Errorf("export pm_revisions: %w", err)
	}
	for revRows.Next() {
		var r RevisionRow
		if err := revRows.Scan(&r.DocID, &r.Revision); err != nil {
			revRows.Close()
			return Bundle{}, fmt.Errorf("scan pm_revisions: %w", err)
		}
		b.Revisions = append(b.Revisions, r)
	}
	revRows.Close()
	if err := revRows.Err(); err != nil {
		return Bundle{}, fmt.Errorf("rows pm_revisions: %w", err)
	}

	entRows, err := tx.Query(ctx, `SELECT doc_id, revision, eid, body, status FROM pm_entries WHERE scope=$1`, scope)
	if err != nil {
		return Bundle{}, fmt.Errorf("export pm_entries: %w", err)
	}
	for entRows.Next() {
		var r EntryRow
		if err := entRows.Scan(&r.DocID, &r.Revision, &r.EID, &r.Body, &r.Status); err != nil {
			entRows.Close()
			return Bundle{}, fmt.Errorf("scan pm_entries: %w", err)
		}
		b.Entries = append(b.Entries, r)
	}
	entRows.Close()
	if err := entRows.Err(); err != nil {
		return Bundle{}, fmt.Errorf("rows pm_entries: %w", err)
	}

	links, err := tx.Query(ctx, `SELECT doc_id, revision, src_eid, kind, dst_doc, dst_revision, dst_eid FROM pm_links WHERE scope=$1`, scope)
	if err != nil {
		return Bundle{}, fmt.Errorf("export pm_links: %w", err)
	}
	for links.Next() {
		var r LinkRow
		if err := links.Scan(&r.DocID, &r.Revision, &r.SrcEID, &r.Kind, &r.DstDocID, &r.DstRevision, &r.DstEID); err != nil {
			links.Close()
			return Bundle{}, fmt.Errorf("scan pm_links: %w", err)
		}
		b.Links = append(b.Links, r)
	}
	links.Close()
	if err := links.Err(); err != nil {
		return Bundle{}, fmt.Errorf("rows pm_links: %w", err)
	}

	manRows, err := tx.Query(ctx, `SELECT doc_id, revision, projection_id FROM pm_manifest WHERE scope=$1`, scope)
	if err != nil {
		return Bundle{}, fmt.Errorf("export pm_manifest: %w", err)
	}
	for manRows.Next() {
		var r ManifestRow
		if err := manRows.Scan(&r.DocID, &r.Revision, &r.ProjectionID); err != nil {
			manRows.Close()
			return Bundle{}, fmt.Errorf("scan pm_manifest: %w", err)
		}
		b.Manifests = append(b.Manifests, r)
	}
	manRows.Close()
	if err := manRows.Err(); err != nil {
		return Bundle{}, fmt.Errorf("rows pm_manifest: %w", err)
	}

	emRows, err := tx.Query(ctx, `SELECT doc_id, revision, eid, projection_id FROM pm_entry_manifest WHERE scope=$1`, scope)
	if err != nil {
		return Bundle{}, fmt.Errorf("export pm_entry_manifest: %w", err)
	}
	for emRows.Next() {
		var r EntryManifestRow
		if err := emRows.Scan(&r.DocID, &r.Revision, &r.EID, &r.ProjectionID); err != nil {
			emRows.Close()
			return Bundle{}, fmt.Errorf("scan pm_entry_manifest: %w", err)
		}
		b.EntryManifests = append(b.EntryManifests, r)
	}
	emRows.Close()
	if err := emRows.Err(); err != nil {
		return Bundle{}, fmt.Errorf("rows pm_entry_manifest: %w", err)
	}

	// Companion sm_* (all read from the exact same REPEATABLE READ snapshot)
	mmRows, err := tx.Query(ctx, `SELECT doc, revision, eid, title, unit_type, importance, labels, origin, favorite, thread_id, COALESCE(workspace, ''), created_at FROM sm_memory_meta WHERE scope=$1`, scope)
	if err != nil {
		return Bundle{}, fmt.Errorf("export sm_memory_meta: %w", err)
	}
	for mmRows.Next() {
		var r MemoryMetaRow
		if err := mmRows.Scan(&r.Doc, &r.Revision, &r.EID, &r.Title, &r.UnitType, &r.Importance, &r.Labels, &r.Origin, &r.Favorite, &r.ThreadID, &r.Workspace, &r.CreatedAt); err != nil {
			mmRows.Close()
			return Bundle{}, fmt.Errorf("scan sm_memory_meta: %w", err)
		}
		b.MemoryMeta = append(b.MemoryMeta, r)
	}
	mmRows.Close()
	if err := mmRows.Err(); err != nil {
		return Bundle{}, fmt.Errorf("rows sm_memory_meta: %w", err)
	}

	tRows, err := tx.Query(ctx, `SELECT thread_id, source_kind, source_id, session_id, title, workspace, source_path, turn_count, artifact_count, favorite, started_at, updated_at, metadata FROM sm_threads WHERE scope=$1`, scope)
	if err != nil {
		return Bundle{}, fmt.Errorf("export sm_threads: %w", err)
	}
	for tRows.Next() {
		var r ThreadRow
		if err := tRows.Scan(&r.ThreadID, &r.SourceKind, &r.SourceID, &r.SessionID, &r.Title, &r.Workspace, &r.SourcePath, &r.TurnCount, &r.ArtifactCount, &r.Favorite, &r.StartedAt, &r.UpdatedAt, &r.Metadata); err != nil {
			tRows.Close()
			return Bundle{}, fmt.Errorf("scan sm_threads: %w", err)
		}
		b.Threads = append(b.Threads, r)
	}
	tRows.Close()
	if err := tRows.Err(); err != nil {
		return Bundle{}, fmt.Errorf("rows sm_threads: %w", err)
	}

	var hasThreadSourcesTbl bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('sm_thread_sources') IS NOT NULL`).Scan(&hasThreadSourcesTbl); err != nil {
		return Bundle{}, fmt.Errorf("check sm_thread_sources table: %w", err)
	}
	if hasThreadSourcesTbl {
		var hasTSWorkspace bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_attribute
				WHERE attrelid = 'sm_thread_sources'::regclass AND attname = 'workspace' AND NOT attisdropped
			)`).Scan(&hasTSWorkspace); err != nil {
			return Bundle{}, fmt.Errorf("check sm_thread_sources.workspace: %w", err)
		}
		tsQuery := `SELECT thread_id, session_id, source_id, ''::text, created_at FROM sm_thread_sources WHERE scope=$1 ORDER BY thread_id, session_id, source_id`
		if hasTSWorkspace {
			tsQuery = `SELECT thread_id, session_id, source_id, COALESCE(workspace, ''), created_at FROM sm_thread_sources WHERE scope=$1 ORDER BY thread_id, session_id, source_id`
		}
		tsRows, err := tx.Query(ctx, tsQuery, scope)
		if err != nil {
			return Bundle{}, fmt.Errorf("export sm_thread_sources: %w", err)
		}
		var exportedTS []ThreadSourceRow
		for tsRows.Next() {
			var r ThreadSourceRow
			if err := tsRows.Scan(&r.ThreadID, &r.SessionID, &r.SourceID, &r.Workspace, &r.CreatedAt); err != nil {
				tsRows.Close()
				return Bundle{}, fmt.Errorf("scan sm_thread_sources: %w", err)
			}
			exportedTS = append(exportedTS, r)
		}
		tsRows.Close()
		if err := tsRows.Err(); err != nil {
			return Bundle{}, fmt.Errorf("rows sm_thread_sources: %w", err)
		}

		// Only require v4 (and carry explicit thread_sources) when multi-source incremental sessions
		// or multi-version thread source histories exist beyond 1:1 sm_threads mirrors, keeping
		// single-source v1/v2/v3 bundles wire-compatible with older readers.
		threadHeadSrc := make(map[string]ThreadRow, len(b.Threads))
		for _, tr := range b.Threads {
			threadHeadSrc[tr.ThreadID] = tr
		}
		sourcesPerSession := map[string]map[string]bool{}
		needsV4 := false
		for _, ts := range exportedTS {
			if ts.SessionID != "" {
				if sourcesPerSession[ts.SessionID] == nil {
					sourcesPerSession[ts.SessionID] = map[string]bool{}
				}
				sourcesPerSession[ts.SessionID][ts.SourceID] = true
				if len(sourcesPerSession[ts.SessionID]) > 1 {
					needsV4 = true
				}
			}
			head, ok := threadHeadSrc[ts.ThreadID]
			if !ok || head.SessionID != ts.SessionID || head.SourceID != ts.SourceID ||
				store.NormalizeWorkspacePath(head.Workspace) != store.NormalizeWorkspacePath(ts.Workspace) {
				needsV4 = true
			}
		}
		if needsV4 {
			b.ThreadSources = exportedTS
			if b.Version < BundleVersionIncrementalSources {
				b.Version = BundleVersionIncrementalSources
			}
		}
	}

	ovRows, err := tx.Query(ctx, `SELECT overlay_id, name, kind, description, enabled, color FROM sm_overlays WHERE scope=$1`, scope)
	if err != nil {
		return Bundle{}, fmt.Errorf("export sm_overlays: %w", err)
	}
	for ovRows.Next() {
		var r OverlayRow
		if err := ovRows.Scan(&r.OverlayID, &r.Name, &r.Kind, &r.Description, &r.Enabled, &r.Color); err != nil {
			ovRows.Close()
			return Bundle{}, fmt.Errorf("scan sm_overlays: %w", err)
		}
		b.Overlays = append(b.Overlays, r)
	}
	ovRows.Close()
	if err := ovRows.Err(); err != nil {
		return Bundle{}, fmt.Errorf("rows sm_overlays: %w", err)
	}

	ovnRows, err := tx.Query(ctx, `SELECT overlay_id, node_id, label, node_type, anchor_layer, anchor_id, properties FROM sm_overlay_nodes WHERE scope=$1`, scope)
	if err != nil {
		return Bundle{}, fmt.Errorf("export sm_overlay_nodes: %w", err)
	}
	for ovnRows.Next() {
		var r OverlayNodeRow
		if err := ovnRows.Scan(&r.OverlayID, &r.NodeID, &r.Label, &r.NodeType, &r.AnchorLayer, &r.AnchorID, &r.Properties); err != nil {
			ovnRows.Close()
			return Bundle{}, fmt.Errorf("scan sm_overlay_nodes: %w", err)
		}
		b.OverlayNodes = append(b.OverlayNodes, r)
	}
	ovnRows.Close()
	if err := ovnRows.Err(); err != nil {
		return Bundle{}, fmt.Errorf("rows sm_overlay_nodes: %w", err)
	}

	oveRows, err := tx.Query(ctx, `SELECT overlay_id, src_node_id, dst_node_id, relation, properties FROM sm_overlay_edges WHERE scope=$1`, scope)
	if err != nil {
		return Bundle{}, fmt.Errorf("export sm_overlay_edges: %w", err)
	}
	for oveRows.Next() {
		var r OverlayEdgeRow
		if err := oveRows.Scan(&r.OverlayID, &r.SrcNodeID, &r.DstNodeID, &r.Relation, &r.Properties); err != nil {
			oveRows.Close()
			return Bundle{}, fmt.Errorf("scan sm_overlay_edges: %w", err)
		}
		b.OverlayEdges = append(b.OverlayEdges, r)
	}
	oveRows.Close()
	if err := oveRows.Err(); err != nil {
		return Bundle{}, fmt.Errorf("rows sm_overlay_edges: %w", err)
	}

	etRows, err := tx.Query(ctx, `SELECT name, description, color, propagates_closure, directed FROM sm_ext_edge_types WHERE scope=$1`, scope)
	if err != nil {
		return Bundle{}, fmt.Errorf("export sm_ext_edge_types: %w", err)
	}
	for etRows.Next() {
		var r ExtEdgeTypeRow
		if err := etRows.Scan(&r.Name, &r.Description, &r.Color, &r.PropagatesClosure, &r.Directed); err != nil {
			etRows.Close()
			return Bundle{}, fmt.Errorf("scan sm_ext_edge_types: %w", err)
		}
		b.ExtEdgeTypes = append(b.ExtEdgeTypes, r)
	}
	etRows.Close()
	if err := etRows.Err(); err != nil {
		return Bundle{}, fmt.Errorf("rows sm_ext_edge_types: %w", err)
	}

	elRows, err := tx.Query(ctx, `SELECT src_layer, src_id, dst_layer, dst_id, edge_type, weight, metadata FROM sm_ext_links WHERE scope=$1`, scope)
	if err != nil {
		return Bundle{}, fmt.Errorf("export sm_ext_links: %w", err)
	}
	for elRows.Next() {
		var r ExtLinkRow
		if err := elRows.Scan(&r.SrcLayer, &r.SrcID, &r.DstLayer, &r.DstID, &r.EdgeType, &r.Weight, &r.Metadata); err != nil {
			elRows.Close()
			return Bundle{}, fmt.Errorf("scan sm_ext_links: %w", err)
		}
		b.ExtLinks = append(b.ExtLinks, r)
	}
	elRows.Close()
	if err := elRows.Err(); err != nil {
		return Bundle{}, fmt.Errorf("rows sm_ext_links: %w", err)
	}

	wmRows, err := tx.Query(ctx, `SELECT day_key, content, source, updated_at FROM sm_working_memory WHERE scope=$1`, scope)
	if err != nil {
		return Bundle{}, fmt.Errorf("export sm_working_memory: %w", err)
	}
	for wmRows.Next() {
		var r WorkingMemRow
		if err := wmRows.Scan(&r.DayKey, &r.Content, &r.Source, &r.UpdatedAt); err != nil {
			wmRows.Close()
			return Bundle{}, fmt.Errorf("scan sm_working_memory: %w", err)
		}
		b.WorkingMemory = append(b.WorkingMemory, r)
	}
	wmRows.Close()
	if err := wmRows.Err(); err != nil {
		return Bundle{}, fmt.Errorf("rows sm_working_memory: %w", err)
	}
	return b, nil
}

// ApplyBundle idempotently merges a peer Bundle into local PostgreSQL while preserving all SMASH immutability invariants.
func (svc *Service) ApplyBundle(ctx context.Context, b Bundle) (MergeStats, error) {
	if b.Version != BundleVersionLegacy && b.Version != BundleVersionCompactVis &&
		b.Version != BundleVersionChunkedSources && b.Version != BundleVersionIncrementalSources {
		return MergeStats{}, fmt.Errorf("unsupported sync bundle version %d", b.Version)
	}
	if b.Version == BundleVersionLegacy && (len(b.HGVisSpecs) > 0 || len(b.HGVisDeltas) > 0) {
		return MergeStats{}, fmt.Errorf("invalid v1 sync bundle carrying compact visibility rows (expected version >= %d)", BundleVersionCompactVis)
	}
	hasChunkedPayload := len(b.SourceChunks) > 0 || len(b.SourceManifests) > 0
	for _, r := range b.Sources {
		if r.StorageMode == pgstore.SourceStorageChunked {
			hasChunkedPayload = true
			break
		}
	}
	if b.Version < BundleVersionChunkedSources && hasChunkedPayload {
		return MergeStats{}, fmt.Errorf("invalid v%d sync bundle carrying chunked M0 sources (expected version >= %d)", b.Version, BundleVersionChunkedSources)
	}
	if b.Version < BundleVersionIncrementalSources && len(b.ThreadSources) > 0 {
		return MergeStats{}, fmt.Errorf("invalid v%d sync bundle carrying versioned thread_sources (expected version >= %d)", b.Version, BundleVersionIncrementalSources)
	}

	// Pre-verify every chunk and every chunked source manifest before beginning DB writes.
	manifestsBySource, err := verifyChunkedBundleSources(b.Sources, b.SourceChunks, b.SourceManifests)
	if err != nil {
		return MergeStats{}, err
	}

	scope := svc.store.Scope()
	tx, err := svc.store.DB().Begin(ctx)
	if err != nil {
		return MergeStats{}, err
	}
	defer tx.Rollback(ctx)
	txPG := svc.store.PG().WithTx(tx)

	hasChunkSchema, err := txPG.HasSourceChunkSchema(ctx)
	if err != nil {
		return MergeStats{}, fmt.Errorf("check source chunk schema: %w", err)
	}
	if hasChunkedPayload && !hasChunkSchema {
		return MergeStats{}, fmt.Errorf("sync bundle contains chunked M0 sources but target database lacks pm_source_chunks; run Migrate first")
	}

	hasContentReuse, err := txPG.HasContentReuseSchema(ctx)
	if err != nil {
		return MergeStats{}, fmt.Errorf("check content reuse schema: %w", err)
	}
	useSharedContent := hasContentReuse && !svc.store.PG().ContentReuseDisabled()

	// Acquire per-thread advisory locks in deterministic sorted order before preflighting
	// so concurrent imports/captures and sync merges on the same thread serialize cleanly.
	lockThreadSet := map[string]struct{}{}
	for _, r := range b.Threads {
		if r.ThreadID != "" {
			lockThreadSet[r.ThreadID] = struct{}{}
		}
	}
	for _, r := range b.ThreadSources {
		if r.ThreadID != "" {
			lockThreadSet[r.ThreadID] = struct{}{}
		}
	}
	inSessLockSet := map[string]struct{}{}
	for _, r := range b.HGArtifacts {
		if r.SessionID != "" {
			inSessLockSet[r.SessionID] = struct{}{}
		}
	}
	for _, r := range b.HGHyperedges {
		if r.SessionID != "" {
			inSessLockSet[r.SessionID] = struct{}{}
		}
	}
	if len(inSessLockSet) > 0 {
		sessIDs := make([]string, 0, len(inSessLockSet))
		for sid := range inSessLockSet {
			sessIDs = append(sessIDs, sid)
		}
		lrows, err := tx.Query(ctx, `SELECT thread_id FROM sm_threads WHERE scope=$1 AND session_id = ANY($2)`, scope, sessIDs)
		if err != nil {
			return MergeStats{}, fmt.Errorf("lookup threads for session locks: %w", err)
		}
		for lrows.Next() {
			var tid string
			if err := lrows.Scan(&tid); err != nil {
				lrows.Close()
				return MergeStats{}, fmt.Errorf("scan thread lock id: %w", err)
			}
			if tid != "" {
				lockThreadSet[tid] = struct{}{}
			}
		}
		lrows.Close()
		if err := lrows.Err(); err != nil {
			return MergeStats{}, fmt.Errorf("rows thread lock ids: %w", err)
		}
	}
	if len(lockThreadSet) > 0 {
		lockThreads := make([]string, 0, len(lockThreadSet))
		for tid := range lockThreadSet {
			lockThreads = append(lockThreads, tid)
		}
		sort.Strings(lockThreads)
		for _, tid := range lockThreads {
			if err := svc.store.LockThreadTx(ctx, tx, tid); err != nil {
				return MergeStats{}, fmt.Errorf("lock thread %s: %w", tid, err)
			}
		}
	}

	// Pre-write referential integrity, divergence verification, and coherent thread head planning:
	// reject incomplete/torn bundles or conflicting M0/E/D records atomically BEFORE any writes.
	preflight, err := preflightBundleConflicts(ctx, tx, scope, b, hasChunkSchema, hasContentReuse)
	if err != nil {
		return MergeStats{}, err
	}

	var st MergeStats

	// 1. Layer M0
	for _, c := range b.SourceChunks {
		if _, err := tx.Exec(ctx, `
			INSERT INTO pm_source_chunks (scope, chunk_sha256, byte_length, data)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (scope, chunk_sha256) DO NOTHING`,
			scope, c.ChunkSHA256, c.ByteLength, c.Data); err != nil {
			return st, fmt.Errorf("merge pm_source_chunks: %w", err)
		}
	}
	for _, r := range b.Sources {
		if r.StorageMode == pgstore.SourceStorageChunked {
			tag, err := tx.Exec(ctx, `
				INSERT INTO pm_sources (scope, source_id, body, withdrawn, storage_mode, body_bytes, body_sha256)
				VALUES ($1, $2, NULL, $3, 'chunked', $4, $5)
				ON CONFLICT (scope, source_id) DO UPDATE
				SET withdrawn = (pm_sources.withdrawn OR EXCLUDED.withdrawn)`,
				scope, r.SourceID, r.Withdrawn, r.BodyBytes, r.BodySHA256)
			if err != nil {
				return st, fmt.Errorf("merge chunked pm_sources %s: %w", r.SourceID, err)
			}
			var curMode string
			if err := tx.QueryRow(ctx, `SELECT storage_mode FROM pm_sources WHERE scope=$1 AND source_id=$2`, scope, r.SourceID).Scan(&curMode); err != nil {
				return st, fmt.Errorf("check merged pm_sources %s: %w", r.SourceID, err)
			}
			if curMode == pgstore.SourceStorageChunked {
				for _, m := range manifestsBySource[r.SourceID] {
					if _, err := tx.Exec(ctx, `
						INSERT INTO pm_source_chunk_refs (scope, source_id, chunk_idx, chunk_sha256, byte_start, byte_end)
						VALUES ($1, $2, $3, $4, $5, $6)
						ON CONFLICT (scope, source_id, chunk_idx) DO NOTHING`,
						scope, r.SourceID, m.ChunkIdx, m.ChunkSHA256, m.ByteStart, m.ByteEnd); err != nil {
						return st, fmt.Errorf("merge pm_source_chunk_refs %s/%d: %w", r.SourceID, m.ChunkIdx, err)
					}
				}
			}
			if tag.RowsAffected() > 0 {
				st.SourcesAdded++
			}
			continue
		}
		tag, err := tx.Exec(ctx, `INSERT INTO pm_sources (scope, source_id, body, withdrawn)
			VALUES ($1,$2,$3,$4)
			ON CONFLICT (scope, source_id) DO UPDATE SET withdrawn = (pm_sources.withdrawn OR EXCLUDED.withdrawn)`,
			scope, r.SourceID, r.Body, r.Withdrawn)
		if err != nil {
			return st, fmt.Errorf("merge pm_sources %s: %w", r.SourceID, err)
		}
		if tag.RowsAffected() > 0 {
			st.SourcesAdded++
		}
	}
	for _, r := range b.Projections {
		if useSharedContent {
			sum := sha256.Sum256([]byte(r.Body))
			if _, err := tx.Exec(ctx, `INSERT INTO pm_projection_bodies (scope, body_sha256, body)
				VALUES ($1, $2, $3)
				ON CONFLICT (scope, body_sha256) DO NOTHING`,
				scope, sum[:], r.Body); err != nil {
				return st, fmt.Errorf("merge pm_projection_bodies %s: %w", r.ProjectionID, err)
			}
			tag, err := tx.Exec(ctx, `INSERT INTO pm_projections (scope, projection_id, source_id, parent_projection_id, byte_start, byte_end, digest, body, body_sha256)
				VALUES ($1,$2,$3,$4,$5,$6,$7,NULL,$8)
				ON CONFLICT (scope, projection_id) DO NOTHING`,
				scope, r.ProjectionID, r.SourceID, r.ParentID, r.ByteStart, r.ByteEnd, r.Digest, sum[:])
			if err != nil {
				return st, fmt.Errorf("merge pm_projections %s: %w", r.ProjectionID, err)
			}
			if tag.RowsAffected() > 0 {
				st.ProjectionsAdded++
			}
			continue
		}
		tag, err := tx.Exec(ctx, `INSERT INTO pm_projections (scope, projection_id, source_id, parent_projection_id, byte_start, byte_end, digest, body)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
			ON CONFLICT (scope, projection_id) DO NOTHING`,
			scope, r.ProjectionID, r.SourceID, r.ParentID, r.ByteStart, r.ByteEnd, r.Digest, r.Body)
		if err != nil {
			return st, fmt.Errorf("merge pm_projections %s: %w", r.ProjectionID, err)
		}
		if tag.RowsAffected() > 0 {
			st.ProjectionsAdded++
		}
	}

	// 2. Layer E
	for _, r := range b.HGArtifacts {
		ents := r.Entities
		if ents == nil {
			ents = []string{}
		}
		if useSharedContent {
			sum := sha256.Sum256([]byte(r.Body))
			if _, err := tx.Exec(ctx, `INSERT INTO pm_artifact_bodies (scope, body_sha256, body)
				VALUES ($1, $2, $3)
				ON CONFLICT (scope, body_sha256) DO NOTHING`,
				scope, sum[:], r.Body); err != nil {
				return st, fmt.Errorf("merge pm_artifact_bodies %s: %w", r.ArtifactID, err)
			}
			tag, err := tx.Exec(ctx, `INSERT INTO pm_hg_artifacts (scope, session_id, artifact_id, kind, step_idx, body, body_sha256, entities, projection_id)
				VALUES ($1,$2,$3,$4,$5,NULL,$6,$7,$8)
				ON CONFLICT (scope, session_id, artifact_id) DO NOTHING`,
				scope, r.SessionID, r.ArtifactID, r.Kind, r.StepIdx, sum[:], ents, r.ProjectionID)
			if err != nil {
				return st, fmt.Errorf("merge pm_hg_artifacts %s: %w", r.ArtifactID, err)
			}
			if tag.RowsAffected() > 0 {
				st.ArtifactsAdded++
			}
			continue
		}
		tag, err := tx.Exec(ctx, `INSERT INTO pm_hg_artifacts (scope, session_id, artifact_id, kind, step_idx, body, entities, projection_id)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
			ON CONFLICT (scope, session_id, artifact_id) DO NOTHING`,
			scope, r.SessionID, r.ArtifactID, r.Kind, r.StepIdx, r.Body, ents, r.ProjectionID)
		if err != nil {
			return st, fmt.Errorf("merge pm_hg_artifacts %s: %w", r.ArtifactID, err)
		}
		if tag.RowsAffected() > 0 {
			st.ArtifactsAdded++
		}
	}
	for _, r := range b.HGHyperedges {
		_, err := tx.Exec(ctx, `INSERT INTO pm_hg_hyperedges (scope, session_id, edge_id, step_idx)
			VALUES ($1,$2,$3,$4) ON CONFLICT (scope, session_id, edge_id) DO NOTHING`,
			scope, r.SessionID, r.EdgeID, r.StepIdx)
		if err != nil {
			return st, fmt.Errorf("merge pm_hg_hyperedges: %w", err)
		}
	}
	for _, r := range b.HGVis {
		if _, err := tx.Exec(ctx, `INSERT INTO pm_hg_vis (scope, session_id, edge_id, artifact_id) VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING`,
			scope, r.SessionID, r.EdgeID, r.ArtifactID); err != nil {
			return st, fmt.Errorf("merge pm_hg_vis %s/%s/%s: %w", r.SessionID, r.EdgeID, r.ArtifactID, err)
		}
	}
	if len(b.HGVisSpecs) > 0 || len(b.HGVisDeltas) > 0 {
		var hasCompactVis bool
		if err := tx.QueryRow(ctx, `SELECT to_regclass('pm_hg_vis_specs') IS NOT NULL AND to_regclass('pm_hg_vis_deltas') IS NOT NULL`).Scan(&hasCompactVis); err != nil {
			return st, fmt.Errorf("check compact vis schema: %w", err)
		}
		if !hasCompactVis {
			return st, fmt.Errorf("sync bundle contains %d compact vis specs but target database lacks pm_hg_vis_specs; run Migrate first", len(b.HGVisSpecs))
		}
		for _, r := range b.HGVisSpecs {
			if _, err := tx.Exec(ctx, `INSERT INTO pm_hg_vis_specs (scope, session_id, edge_id, base_edge_id, include_base_out)
				VALUES ($1,$2,$3,$4,$5) ON CONFLICT (scope, session_id, edge_id) DO NOTHING`,
				scope, r.SessionID, r.EdgeID, r.BaseEdgeID, r.IncludeBaseOut); err != nil {
				return st, fmt.Errorf("merge pm_hg_vis_specs %s/%s: %w", r.SessionID, r.EdgeID, err)
			}
		}
		for _, r := range b.HGVisDeltas {
			if _, err := tx.Exec(ctx, `INSERT INTO pm_hg_vis_deltas (scope, session_id, edge_id, artifact_id, op)
				VALUES ($1,$2,$3,$4,$5) ON CONFLICT (scope, session_id, edge_id, artifact_id) DO NOTHING`,
				scope, r.SessionID, r.EdgeID, r.ArtifactID, r.Op); err != nil {
				return st, fmt.Errorf("merge pm_hg_vis_deltas %s/%s/%s: %w", r.SessionID, r.EdgeID, r.ArtifactID, err)
			}
		}
	}
	for _, r := range b.HGOut {
		if _, err := tx.Exec(ctx, `INSERT INTO pm_hg_out (scope, session_id, edge_id, artifact_id) VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING`,
			scope, r.SessionID, r.EdgeID, r.ArtifactID); err != nil {
			return st, fmt.Errorf("merge pm_hg_out %s/%s/%s: %w", r.SessionID, r.EdgeID, r.ArtifactID, err)
		}
	}
	for _, r := range b.HGFnEdges {
		if _, err := tx.Exec(ctx, `INSERT INTO pm_hg_fn_edges (scope, session_id, call_id, return_id) VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING`,
			scope, r.SessionID, r.CallID, r.ReturnID); err != nil {
			return st, fmt.Errorf("merge pm_hg_fn_edges %s/%s->%s: %w", r.SessionID, r.CallID, r.ReturnID, err)
		}
	}
	for _, r := range b.HGCheckpoints {
		fr := r.FrontierRefs
		if fr == nil {
			fr = []string{}
		}
		_, err := tx.Exec(ctx, `INSERT INTO pm_hg_checkpoints
			(scope, session_id, checkpoint_id, revision, prev_checkpoint_id, summary_artifact_id, summary_sha256, covered_subgraph_sha256, last_message_ref, frontier_refs)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
			ON CONFLICT (scope, session_id, checkpoint_id) DO NOTHING`,
			scope, r.SessionID, r.CheckpointID, r.Revision, r.PrevCheckpointID, r.SummaryArtifactID, r.SummarySHA256, r.CoveredSubgraphHash, r.LastMessageRef, fr)
		if err != nil {
			return st, fmt.Errorf("merge pm_hg_checkpoints %s: %w", r.CheckpointID, err)
		}
	}

	// 3. Layer D (insert revisions first — note pm_documents is updated by trigger or upsert!)
	for _, r := range b.Revisions {
		_, err := tx.Exec(ctx, `INSERT INTO pm_revisions (scope, doc_id, revision) VALUES ($1,$2,$3) ON CONFLICT DO NOTHING`,
			scope, r.DocID, r.Revision)
		if err != nil {
			return st, fmt.Errorf("merge pm_revisions %s@%d: %w", r.DocID, r.Revision, err)
		}
	}
	for _, r := range b.Manifests {
		_, err := tx.Exec(ctx, `INSERT INTO pm_manifest (scope, doc_id, revision, projection_id) VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING`,
			scope, r.DocID, r.Revision, r.ProjectionID)
		if err != nil {
			return st, fmt.Errorf("merge pm_manifest: %w", err)
		}
	}
	for _, r := range b.Entries {
		// Check for conflicting body on same (doc_id, revision, eid) before idempotent insert.
		var existingBody, existingStatus string
		checkErr := tx.QueryRow(ctx, `SELECT body, status FROM pm_entries WHERE scope=$1 AND doc_id=$2 AND revision=$3 AND eid=$4`,
			scope, r.DocID, r.Revision, r.EID).Scan(&existingBody, &existingStatus)
		if checkErr == nil {
			if existingBody != r.Body || existingStatus != r.Status {
				return st, fmt.Errorf("%w: pm_entries %s@%d#%s has different content for same revision", ErrSyncConflict, r.DocID, r.Revision, r.EID)
			}
			continue
		}
		tag, err := tx.Exec(ctx, `INSERT INTO pm_entries (scope, doc_id, revision, eid, body, status) VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT DO NOTHING`,
			scope, r.DocID, r.Revision, r.EID, r.Body, r.Status)
		if err != nil {
			return st, fmt.Errorf("merge pm_entries %s@%d#%s: %w", r.DocID, r.Revision, r.EID, err)
		}
		if tag.RowsAffected() > 0 {
			st.EntriesAdded++
		}
	}
	for _, r := range b.EntryManifests {
		_, err := tx.Exec(ctx, `INSERT INTO pm_entry_manifest (scope, doc_id, revision, eid, projection_id) VALUES ($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`,
			scope, r.DocID, r.Revision, r.EID, r.ProjectionID)
		if err != nil {
			return st, fmt.Errorf("merge pm_entry_manifest: %w", err)
		}
	}
	for _, r := range b.Links {
		_, err := tx.Exec(ctx, `INSERT INTO pm_links (scope, doc_id, revision, src_eid, kind, dst_doc, dst_revision, dst_eid)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT DO NOTHING`,
			scope, r.DocID, r.Revision, r.SrcEID, r.Kind, r.DstDocID, r.DstRevision, r.DstEID)
		if err != nil {
			return st, fmt.Errorf("merge pm_links: %w", err)
		}
	}
	for _, r := range b.Documents {
		// Guard UPDATE strictly with WHERE EXCLUDED.head_revision > pm_documents.head_revision so equal
		// head revisions never fire SMASH's strict-monotonic BEFORE UPDATE trigger (SQLSTATE 23001).
		_, err := tx.Exec(ctx, `INSERT INTO pm_documents (scope, doc_id, head_revision) VALUES ($1,$2,$3)
			ON CONFLICT (scope, doc_id) DO UPDATE SET head_revision = EXCLUDED.head_revision
			WHERE EXCLUDED.head_revision > pm_documents.head_revision`,
			scope, r.DocID, r.HeadRevision)
		if err != nil {
			return st, fmt.Errorf("merge pm_documents: %w", err)
		}
	}

	// 4. Companion sm_* (latest-wins CRDT)
	for _, r := range b.MemoryMeta {
		lbls := r.Labels
		if lbls == nil {
			lbls = []string{}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO sm_memory_meta (scope, doc, revision, eid, title, unit_type, importance, labels, origin, favorite, thread_id, workspace, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
			ON CONFLICT (scope, doc, revision, eid) DO NOTHING`,
			scope, r.Doc, r.Revision, r.EID, r.Title, r.UnitType, r.Importance, lbls, r.Origin, r.Favorite, r.ThreadID, r.Workspace, r.CreatedAt); err != nil {
			return st, fmt.Errorf("merge sm_memory_meta %s@%d#%s: %w", r.Doc, r.Revision, r.EID, err)
		}
	}
	var hasThreadSourcesTbl bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('sm_thread_sources') IS NOT NULL`).Scan(&hasThreadSourcesTbl); err != nil {
		return st, fmt.Errorf("check sm_thread_sources table: %w", err)
	}
	if len(b.ThreadSources) > 0 && !hasThreadSourcesTbl {
		return st, fmt.Errorf("sync bundle contains %d versioned thread_sources but target database lacks sm_thread_sources; run Migrate first", len(b.ThreadSources))
	}
	var hasCheckpointsTbl bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('sm_ingest_checkpoints') IS NOT NULL`).Scan(&hasCheckpointsTbl); err != nil {
		return st, fmt.Errorf("check sm_ingest_checkpoints table: %w", err)
	}

	for _, r := range b.Threads {
		meta := r.Metadata
		if len(meta) == 0 {
			meta = []byte("{}")
		}
		act := preflight.threadActions[r.ThreadID]
		var merged bool
		switch act {
		case threadActionInsert:
			if _, err := tx.Exec(ctx, `INSERT INTO sm_threads (scope, thread_id, source_kind, source_id, session_id, title, workspace, source_path, turn_count, artifact_count, favorite, started_at, updated_at, imported_at, metadata)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,now(),$14)`,
				scope, r.ThreadID, r.SourceKind, r.SourceID, r.SessionID, r.Title, r.Workspace, r.SourcePath,
				r.TurnCount, r.ArtifactCount, r.Favorite, r.StartedAt, r.UpdatedAt, meta); err != nil {
				return st, fmt.Errorf("insert sm_threads %s: %w", r.ThreadID, err)
			}
			merged = true
		case threadActionUpdate:
			if _, err := tx.Exec(ctx, `UPDATE sm_threads SET
					source_kind=$3, source_id=$4, session_id=$5, title=$6,
					workspace=$7, source_path=$8, turn_count=$9, artifact_count=$10,
					favorite=(sm_threads.favorite OR $11), started_at=$12, updated_at=$13, metadata=$14
				WHERE scope=$1 AND thread_id=$2`,
				scope, r.ThreadID, r.SourceKind, r.SourceID, r.SessionID, r.Title, r.Workspace, r.SourcePath,
				r.TurnCount, r.ArtifactCount, r.Favorite, r.StartedAt, r.UpdatedAt, meta); err != nil {
				return st, fmt.Errorf("update sm_threads %s: %w", r.ThreadID, err)
			}
			merged = true
		case threadActionFastForward:
			// Same-session verifiable fast-forward: advance head/source/counts to the longer
			// linear extension while keeping updated_at monotonic (GREATEST) across clock skew.
			if _, err := tx.Exec(ctx, `UPDATE sm_threads SET
					source_kind=$3, source_id=$4, session_id=$5, title=$6,
					workspace=$7, source_path=$8, turn_count=$9, artifact_count=$10,
					favorite=(sm_threads.favorite OR $11), started_at=$12,
					updated_at=GREATEST(sm_threads.updated_at, $13), metadata=$14
				WHERE scope=$1 AND thread_id=$2`,
				scope, r.ThreadID, r.SourceKind, r.SourceID, r.SessionID, r.Title, r.Workspace, r.SourcePath,
				r.TurnCount, r.ArtifactCount, r.Favorite, r.StartedAt, r.UpdatedAt, meta); err != nil {
				return st, fmt.Errorf("fast-forward sm_threads %s: %w", r.ThreadID, err)
			}
			merged = true
		case threadActionKeepLocal:
			// Keep local head and local sm_ingest_checkpoints untouched (never regress same-session
			// head to a shorter prefix or overwrite a newer disjoint session).
		}
		if merged {
			st.ThreadsMerged++
			if hasCheckpointsTbl {
				if _, err := tx.Exec(ctx, `DELETE FROM sm_ingest_checkpoints WHERE scope=$1 AND thread_id=$2`, scope, r.ThreadID); err != nil {
					return st, fmt.Errorf("invalidate sm_ingest_checkpoints %s: %w", r.ThreadID, err)
				}
			}
		}
		if hasThreadSourcesTbl && r.SourceID != "" {
			if _, err := tx.Exec(ctx, `INSERT INTO sm_thread_sources (scope, thread_id, session_id, source_id, workspace, created_at)
				VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (scope, thread_id, session_id, source_id) DO NOTHING`,
				scope, r.ThreadID, r.SessionID, r.SourceID, store.NormalizeWorkspacePath(r.Workspace), r.UpdatedAt); err != nil {
				return st, fmt.Errorf("merge sm_thread_sources %s/%s: %w", r.ThreadID, r.SourceID, err)
			}
		}
	}
	for _, r := range b.ThreadSources {
		if _, err := tx.Exec(ctx, `INSERT INTO sm_thread_sources (scope, thread_id, session_id, source_id, workspace, created_at)
			VALUES ($1,$2,$3,$4,$5,$6)
			ON CONFLICT (scope, thread_id, session_id, source_id) DO UPDATE SET
				workspace = CASE WHEN sm_thread_sources.workspace = '' THEN EXCLUDED.workspace ELSE sm_thread_sources.workspace END`,
			scope, r.ThreadID, r.SessionID, r.SourceID, store.NormalizeWorkspacePath(r.Workspace), r.CreatedAt); err != nil {
			return st, fmt.Errorf("merge sm_thread_sources %s/%s/%s: %w", r.ThreadID, r.SessionID, r.SourceID, err)
		}
	}
	for _, r := range b.Overlays {
		tag, err := tx.Exec(ctx, `INSERT INTO sm_overlays (scope, overlay_id, name, kind, description, enabled, color)
			VALUES ($1,$2,$3,$4,$5,$6,$7) ON CONFLICT (scope, overlay_id) DO NOTHING`,
			scope, r.OverlayID, r.Name, r.Kind, r.Description, r.Enabled, r.Color)
		if err != nil {
			return st, fmt.Errorf("merge sm_overlays %s: %w", r.OverlayID, err)
		}
		if tag.RowsAffected() > 0 {
			st.OverlaysMerged++
		}
	}
	for _, r := range b.OverlayNodes {
		props := r.Properties
		if len(props) == 0 {
			props = []byte("{}")
		}
		if _, err := tx.Exec(ctx, `INSERT INTO sm_overlay_nodes (scope, overlay_id, node_id, label, node_type, anchor_layer, anchor_id, properties)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT (scope, overlay_id, node_id) DO NOTHING`,
			scope, r.OverlayID, r.NodeID, r.Label, r.NodeType, r.AnchorLayer, r.AnchorID, props); err != nil {
			return st, fmt.Errorf("merge sm_overlay_nodes %s/%s: %w", r.OverlayID, r.NodeID, err)
		}
	}
	for _, r := range b.ExtEdgeTypes {
		if _, err := tx.Exec(ctx, `INSERT INTO sm_ext_edge_types (scope, name, description, color, propagates_closure, directed)
			VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (scope, name) DO NOTHING`,
			scope, r.Name, r.Description, r.Color, r.PropagatesClosure, r.Directed); err != nil {
			return st, fmt.Errorf("merge sm_ext_edge_types %s: %w", r.Name, err)
		}
	}
	for _, r := range b.WorkingMemory {
		tag, err := tx.Exec(ctx, `INSERT INTO sm_working_memory (scope, day_key, content, source, updated_at)
			VALUES ($1,$2,$3,$4,$5)
			ON CONFLICT (scope, day_key) DO UPDATE SET content=EXCLUDED.content, source=EXCLUDED.source, updated_at=EXCLUDED.updated_at
			WHERE EXCLUDED.updated_at > sm_working_memory.updated_at`,
			scope, r.DayKey, r.Content, r.Source, r.UpdatedAt)
		if err != nil {
			return st, fmt.Errorf("merge sm_working_memory %s: %w", r.DayKey, err)
		}
		if tag.RowsAffected() > 0 {
			st.WorkingMemoryMerged++
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return st, err
	}
	svc.store.InvalidateStats()
	return st, nil
}

// SyncNow executes bidirectional sync across configured folder (iCloud/Syncthing/Git) and/or remote SmashMem peer.
func (svc *Service) SyncNow(ctx context.Context) (SyncReport, error) {
	start := time.Now()
	cfg := svc.Config()
	rep := SyncReport{
		DeviceID:   cfg.DeviceID,
		Mode:       cfg.Mode,
		StartedAt:  start,
		FolderPath: cfg.FolderPath,
		RemoteURL:  cfg.RemoteURL,
	}

	bundle, err := svc.ExportBundle(ctx)
	if err != nil {
		rep.Error = err.Error()
		return rep, err
	}
	gzBytes, err := encodeGzipBundle(bundle)
	if err != nil {
		rep.Error = err.Error()
		return rep, err
	}
	rep.ExportBytes = len(gzBytes)

	// 1. Folder / iCloud Drive Sync
	if cfg.Mode == "folder" || cfg.Mode == "both" {
		if cfg.FolderPath == "" {
			err = errors.New("sync folder_path is empty")
			rep.Error = err.Error()
			return rep, err
		}
		if err := os.MkdirAll(cfg.FolderPath, 0o755); err != nil {
			rep.Error = err.Error()
			return rep, err
		}
		ownFile := filepath.Join(cfg.FolderPath, cfg.DeviceID+".smashsync.json.gz")
		tmpFile := ownFile + ".tmp"
		if err := os.WriteFile(tmpFile, gzBytes, 0o600); err != nil {
			rep.Error = err.Error()
			return rep, err
		}
		if err := os.Rename(tmpFile, ownFile); err != nil {
			rep.Error = err.Error()
			return rep, err
		}

		entries, err := os.ReadDir(cfg.FolderPath)
		if err != nil {
			rep.PeerErrors = append(rep.PeerErrors, "read sync folder: "+err.Error())
		} else {
			ownName := filepath.Base(ownFile)
			for _, e := range entries {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".smashsync.json.gz") || e.Name() == ownName {
					continue
				}
				rep.PeerFiles++
				peerBundle, err := ReadGzipBundleFile(filepath.Join(cfg.FolderPath, e.Name()))
				if err != nil {
					rep.PeerErrors = append(rep.PeerErrors, fmt.Sprintf("%s: %v", e.Name(), err))
					continue
				}
				ms, err := svc.ApplyBundle(ctx, peerBundle)
				if err != nil {
					rep.PeerErrors = append(rep.PeerErrors, fmt.Sprintf("%s: %v", e.Name(), err))
					continue
				}
				rep.Merged.add(ms)
			}
		}
	}

	// 2. Remote Peer HTTP Sync (bidirectional Push + Pull)
	if (cfg.Mode == "remote" || cfg.Mode == "both") && strings.TrimSpace(cfg.RemoteURL) != "" {
		base := strings.TrimRight(cfg.RemoteURL, "/")
		// Push local bundle
		pushReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/v1/sync/bundle", bytes.NewReader(gzBytes))
		pushReq.Header.Set("Content-Type", "application/json")
		pushReq.Header.Set("Content-Encoding", "gzip")
		if cfg.RemoteToken != "" {
			pushReq.Header.Set("Authorization", "Bearer "+cfg.RemoteToken)
		}
		pushResp, err := svc.client.Do(pushReq)
		if err != nil {
			rep.Error = "remote push: " + err.Error()
			return rep, err
		}
		pushResp.Body.Close()
		if pushResp.StatusCode >= 300 {
			err = fmt.Errorf("remote push HTTP %d", pushResp.StatusCode)
			rep.Error = err.Error()
			return rep, err
		}

		// Pull remote peer bundle
		pullReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/sync/bundle", nil)
		if cfg.RemoteToken != "" {
			pullReq.Header.Set("Authorization", "Bearer "+cfg.RemoteToken)
		}
		pullResp, err := svc.client.Do(pullReq)
		if err != nil {
			rep.Error = "remote pull: " + err.Error()
			return rep, err
		}
		defer pullResp.Body.Close()
		if pullResp.StatusCode >= 300 {
			err = fmt.Errorf("remote pull HTTP %d", pullResp.StatusCode)
			rep.Error = err.Error()
			return rep, err
		}
		peerBundle, err := DecodeBundleReader(pullResp.Body, pullResp.Header.Get("Content-Encoding") == "gzip")
		if err != nil {
			rep.Error = "decode remote bundle: " + err.Error()
			return rep, err
		}
		ms, err := svc.ApplyBundle(ctx, peerBundle)
		if err != nil {
			rep.Error = "apply remote bundle: " + err.Error()
			return rep, err
		}
		rep.Merged.add(ms)
		rep.RemoteOK = true
	}

	rep.DurationMs = float64(time.Since(start).Milliseconds())
	if len(rep.PeerErrors) > 0 {
		rep.Error = strings.Join(rep.PeerErrors, "; ")
	}
	svc.mu.Lock()
	repCopy := rep
	svc.lastSync = &repCopy
	svc.mu.Unlock()

	jobStatus := "done"
	if rep.Error != "" {
		jobStatus = "failed"
	}
	_ = svc.store.RecordJob(ctx, store.Job{
		Kind:      "sync",
		Status:    jobStatus,
		Target:    cfg.Mode,
		Summary:   fmt.Sprintf("peers=%d +D:%d +E:%d +M0:%d threads:%d", rep.PeerFiles, rep.Merged.EntriesAdded, rep.Merged.ArtifactsAdded, rep.Merged.SourcesAdded, rep.Merged.ThreadsMerged),
		ErrorText: rep.Error,
	})
	if rep.Error != "" {
		return rep, errors.New(rep.Error)
	}
	return rep, nil
}

func (svc *Service) ExportFile(ctx context.Context, path string) (int, error) {
	b, err := svc.ExportBundle(ctx)
	if err != nil {
		return 0, err
	}
	gz, err := encodeGzipBundle(b)
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return 0, err
	}
	return len(gz), os.WriteFile(path, gz, 0o600)
}

func (svc *Service) ImportFile(ctx context.Context, path string) (MergeStats, error) {
	b, err := ReadGzipBundleFile(path)
	if err != nil {
		return MergeStats{}, err
	}
	return svc.ApplyBundle(ctx, b)
}

func encodeGzipBundle(b Bundle) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if err := json.NewEncoder(zw).Encode(b); err != nil {
		_ = zw.Close()
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func ReadGzipBundleFile(path string) (Bundle, error) {
	f, err := os.Open(path)
	if err != nil {
		return Bundle{}, err
	}
	defer f.Close()
	return DecodeBundleReader(f, strings.HasSuffix(path, ".gz"))
}

func DecodeBundleReader(r io.Reader, isGzip bool) (Bundle, error) {
	var b Bundle
	src := r
	if isGzip {
		zr, err := gzip.NewReader(r)
		if err != nil {
			return b, err
		}
		defer zr.Close()
		src = zr
	}
	if err := json.NewDecoder(src).Decode(&b); err != nil {
		return b, err
	}
	return b, nil
}

func (m *MergeStats) add(o MergeStats) {
	m.SourcesAdded += o.SourcesAdded
	m.ProjectionsAdded += o.ProjectionsAdded
	m.ArtifactsAdded += o.ArtifactsAdded
	m.EntriesAdded += o.EntriesAdded
	m.ThreadsMerged += o.ThreadsMerged
	m.OverlaysMerged += o.OverlaysMerged
	m.WorkingMemoryMerged += o.WorkingMemoryMerged
}
