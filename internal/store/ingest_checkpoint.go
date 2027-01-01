package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type dbQuerier interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func (s *Store) pickQ(tx pgx.Tx) dbQuerier {
	if tx != nil {
		return tx
	}
	return s.db
}

// IngestCheckpoint records the verified prefix boundary and Layer-E session tip
// for a thread so subsequent linear appends reuse prefix projections, artifacts,
// and hyperedges without re-parsing or duplicating prefix rows.
type IngestCheckpoint struct {
	ThreadID        string
	SourceKind      string
	SourceKey       string
	SourceID        string
	SessionID       string
	PlanSuffix      string
	RawBytes        int64
	RawSHA256       string
	TurnCount       int
	ArtifactCount   int
	LastStep        int
	LastEntryID     string
	LastEmittedEdge string
	LastBatchKey    string
	HasExplicitTree bool
	TipMetaJSON     []byte
	UpdatedAt       time.Time
}

// LockThreadTx acquires a transaction-scoped PostgreSQL advisory lock for (scope, threadID),
// serializing concurrent imports/captures on the same thread without blocking other threads.
func (s *Store) LockThreadTx(ctx context.Context, tx pgx.Tx, threadID string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1), hashtext($2))`, s.scope, threadID)
	return err
}

// ThreadSourceIDTx reads the current sm_threads.source_id for threadID inside tx (or s.db if tx is nil).
func (s *Store) ThreadSourceIDTx(ctx context.Context, tx pgx.Tx, id string) (string, error) {
	var source string
	err := s.pickQ(tx).QueryRow(ctx, `SELECT source_id FROM sm_threads WHERE scope=$1 AND thread_id=$2`, s.scope, id).Scan(&source)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return source, err
}

// ThreadHeadTx reads the current (source_id, session_id, workspace) of sm_threads for threadID.
func (s *Store) ThreadHeadTx(ctx context.Context, tx pgx.Tx, id string) (sourceID, sessionID, workspace string, exists bool, err error) {
	err = s.pickQ(tx).QueryRow(ctx, `SELECT source_id, session_id, workspace FROM sm_threads WHERE scope=$1 AND thread_id=$2`,
		s.scope, id).Scan(&sourceID, &sessionID, &workspace)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", "", false, nil
	}
	if err != nil {
		return "", "", "", false, err
	}
	return sourceID, sessionID, workspace, true, nil
}

// IsSourceWithdrawnTx reports whether sourceID is withdrawn inside tx (or s.db if tx is nil).
func (s *Store) IsSourceWithdrawnTx(ctx context.Context, tx pgx.Tx, sourceID string) (bool, error) {
	var wd bool
	err := s.pickQ(tx).QueryRow(ctx, `SELECT withdrawn FROM pm_sources WHERE scope=$1 AND source_id=$2`, s.scope, sourceID).Scan(&wd)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return wd, err
}

// SourceExistsTx reports whether sourceID already exists in pm_sources.
func (s *Store) SourceExistsTx(ctx context.Context, tx pgx.Tx, sourceID string) (bool, error) {
	var exists bool
	err := s.pickQ(tx).QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pm_sources WHERE scope=$1 AND source_id=$2)`,
		s.scope, sourceID).Scan(&exists)
	return exists, err
}

// SessionOrProjectionExistsTx reports whether sessionID already has rows in pm_hg_artifacts
// or pm_hg_hyperedges, OR whether firstProjID already exists in pm_projections.
func (s *Store) SessionOrProjectionExistsTx(ctx context.Context, tx pgx.Tx, sessionID, firstProjID string) (bool, error) {
	var exists bool
	err := s.pickQ(tx).QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM pm_hg_artifacts WHERE scope=$1 AND session_id=$2)
		    OR EXISTS (SELECT 1 FROM pm_hg_hyperedges WHERE scope=$1 AND session_id=$2)
		    OR ($3 <> '' AND EXISTS (SELECT 1 FROM pm_projections WHERE scope=$1 AND projection_id=$3))`,
		s.scope, sessionID, firstProjID).Scan(&exists)
	return exists, err
}

// UpsertThreadTx writes sm_threads inside an existing transaction without triggering
// non-transactional side effects (call PostUpsertThread after tx.Commit).
func (s *Store) UpsertThreadTx(ctx context.Context, tx pgx.Tx, t Thread) error {
	metaBytes, _ := json.Marshal(t.Metadata)
	if len(metaBytes) == 0 {
		metaBytes = []byte("{}")
	}
	_, err := s.pickQ(tx).Exec(ctx, `INSERT INTO sm_threads
		(scope, thread_id, source_kind, source_id, session_id, title, workspace, source_path, turn_count, artifact_count, favorite, started_at, updated_at, imported_at, metadata)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,now(),$14)
		ON CONFLICT (scope, thread_id) DO UPDATE SET
			source_id=EXCLUDED.source_id, session_id=EXCLUDED.session_id,
			title=EXCLUDED.title, workspace=EXCLUDED.workspace, source_path=EXCLUDED.source_path,
			turn_count=EXCLUDED.turn_count, artifact_count=EXCLUDED.artifact_count,
			updated_at=EXCLUDED.updated_at, imported_at=now(), metadata=EXCLUDED.metadata`,
		s.scope, t.ThreadID, t.SourceKind, t.SourceID, t.SessionID, t.Title, t.Workspace, t.SourcePath,
		t.TurnCount, t.ArtifactCount, t.Favorite, nonZeroTime(t.StartedAt), nonZeroTime(t.UpdatedAt), metaBytes)
	return err
}

// PostUpsertThread runs post-commit cache invalidation and agent hit reconciliation.
func (s *Store) PostUpsertThread(ctx context.Context, t Thread) {
	s.InvalidateStats()
	s.syncThreadAgentHits(ctx, t)
}

// GetIngestCheckpoint fetches the incremental ingest checkpoint for a canonical thread_id.
func (s *Store) GetIngestCheckpoint(ctx context.Context, threadID string) (IngestCheckpoint, bool, error) {
	return s.GetIngestCheckpointTx(ctx, nil, threadID)
}

// GetIngestCheckpointTx fetches the incremental ingest checkpoint inside tx (or s.db if tx is nil).
func (s *Store) GetIngestCheckpointTx(ctx context.Context, tx pgx.Tx, threadID string) (IngestCheckpoint, bool, error) {
	var cp IngestCheckpoint
	err := s.pickQ(tx).QueryRow(ctx, `
		SELECT thread_id, source_kind, source_key, source_id, session_id, plan_suffix,
			raw_bytes, raw_sha256, turn_count, artifact_count, last_step,
			last_entry_id, last_emitted_edge, last_batch_key, has_explicit_tree,
			tip_meta_json, updated_at
		FROM sm_ingest_checkpoints
		WHERE scope=$1 AND thread_id=$2`, s.scope, threadID).Scan(
		&cp.ThreadID, &cp.SourceKind, &cp.SourceKey, &cp.SourceID, &cp.SessionID, &cp.PlanSuffix,
		&cp.RawBytes, &cp.RawSHA256, &cp.TurnCount, &cp.ArtifactCount, &cp.LastStep,
		&cp.LastEntryID, &cp.LastEmittedEdge, &cp.LastBatchKey, &cp.HasExplicitTree,
		&cp.TipMetaJSON, &cp.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return IngestCheckpoint{}, false, nil
	}
	if err != nil {
		return IngestCheckpoint{}, false, err
	}
	return cp, true, nil
}

// GetIngestCheckpointBySourceKey looks up the latest checkpoint matching a file path or source key.
func (s *Store) GetIngestCheckpointBySourceKey(ctx context.Context, sourceKind, sourceKey string) (IngestCheckpoint, bool, error) {
	if sourceKind == "" || sourceKey == "" {
		return IngestCheckpoint{}, false, nil
	}
	var cp IngestCheckpoint
	err := s.db.QueryRow(ctx, `
		SELECT thread_id, source_kind, source_key, source_id, session_id, plan_suffix,
			raw_bytes, raw_sha256, turn_count, artifact_count, last_step,
			last_entry_id, last_emitted_edge, last_batch_key, has_explicit_tree,
			tip_meta_json, updated_at
		FROM sm_ingest_checkpoints
		WHERE scope=$1 AND source_kind=$2 AND source_key=$3
		ORDER BY updated_at DESC
		LIMIT 1`, s.scope, sourceKind, sourceKey).Scan(
		&cp.ThreadID, &cp.SourceKind, &cp.SourceKey, &cp.SourceID, &cp.SessionID, &cp.PlanSuffix,
		&cp.RawBytes, &cp.RawSHA256, &cp.TurnCount, &cp.ArtifactCount, &cp.LastStep,
		&cp.LastEntryID, &cp.LastEmittedEdge, &cp.LastBatchKey, &cp.HasExplicitTree,
		&cp.TipMetaJSON, &cp.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return IngestCheckpoint{}, false, nil
	}
	if err != nil {
		return IngestCheckpoint{}, false, err
	}
	return cp, true, nil
}

// PutIngestCheckpoint upserts a thread's verified incremental ingest checkpoint.
func (s *Store) PutIngestCheckpoint(ctx context.Context, cp IngestCheckpoint) error {
	return s.PutIngestCheckpointTx(ctx, nil, cp)
}

// PutIngestCheckpointTx upserts a thread's verified incremental ingest checkpoint inside tx.
func (s *Store) PutIngestCheckpointTx(ctx context.Context, tx pgx.Tx, cp IngestCheckpoint) error {
	tip := cp.TipMetaJSON
	if len(tip) == 0 {
		tip = []byte("{}")
	}
	_, err := s.pickQ(tx).Exec(ctx, `
		INSERT INTO sm_ingest_checkpoints (
			scope, thread_id, source_kind, source_key, source_id, session_id, plan_suffix,
			raw_bytes, raw_sha256, turn_count, artifact_count, last_step,
			last_entry_id, last_emitted_edge, last_batch_key, has_explicit_tree,
			tip_meta_json, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,now())
		ON CONFLICT (scope, thread_id) DO UPDATE SET
			source_kind=EXCLUDED.source_kind,
			source_key=EXCLUDED.source_key,
			source_id=EXCLUDED.source_id,
			session_id=EXCLUDED.session_id,
			plan_suffix=EXCLUDED.plan_suffix,
			raw_bytes=EXCLUDED.raw_bytes,
			raw_sha256=EXCLUDED.raw_sha256,
			turn_count=EXCLUDED.turn_count,
			artifact_count=EXCLUDED.artifact_count,
			last_step=EXCLUDED.last_step,
			last_entry_id=EXCLUDED.last_entry_id,
			last_emitted_edge=EXCLUDED.last_emitted_edge,
			last_batch_key=EXCLUDED.last_batch_key,
			has_explicit_tree=EXCLUDED.has_explicit_tree,
			tip_meta_json=EXCLUDED.tip_meta_json,
			updated_at=now()`,
		s.scope, cp.ThreadID, cp.SourceKind, cp.SourceKey, cp.SourceID, cp.SessionID, cp.PlanSuffix,
		cp.RawBytes, cp.RawSHA256, cp.TurnCount, cp.ArtifactCount, cp.LastStep,
		cp.LastEntryID, cp.LastEmittedEdge, cp.LastBatchKey, cp.HasExplicitTree, tip,
	)
	return err
}

// RecordThreadSource associates an M0 source_id with a specific (thread_id, session_id, workspace)
// version in sm_thread_sources without overwriting older versions' workspace bindings.
func (s *Store) RecordThreadSource(ctx context.Context, threadID, sessionID, sourceID, workspace string) error {
	return s.RecordThreadSourceTx(ctx, nil, threadID, sessionID, sourceID, workspace)
}

// RecordThreadSourceTx records (thread_id, session_id, source_id, workspace) inside tx.
func (s *Store) RecordThreadSourceTx(ctx context.Context, tx pgx.Tx, threadID, sessionID, sourceID, workspace string) error {
	if threadID == "" || sourceID == "" {
		return nil
	}
	_, err := s.pickQ(tx).Exec(ctx, `
		INSERT INTO sm_thread_sources (scope, thread_id, session_id, source_id, workspace, created_at)
		VALUES ($1, $2, $3, $4, $5, now())
		ON CONFLICT (scope, thread_id, session_id, source_id) DO UPDATE SET
			workspace = CASE WHEN sm_thread_sources.workspace = '' THEN EXCLUDED.workspace ELSE sm_thread_sources.workspace END`,
		s.scope, threadID, sessionID, sourceID, NormalizeWorkspacePath(workspace),
	)
	return err
}

// AnyThreadSourceWithdrawn reports whether any M0 source ever recorded for threadID (across all versions) is withdrawn.
func (s *Store) AnyThreadSourceWithdrawn(ctx context.Context, threadID string) (bool, error) {
	return s.AnyThreadSourceWithdrawnTx(ctx, nil, threadID)
}

// AnyThreadSourceWithdrawnTx checks withdrawal across all historical and active sources of threadID inside tx.
func (s *Store) AnyThreadSourceWithdrawnTx(ctx context.Context, tx pgx.Tx, threadID string) (bool, error) {
	if threadID == "" {
		return false, nil
	}
	var withdrawn bool
	err := s.pickQ(tx).QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM sm_thread_sources ts
			JOIN pm_sources s ON s.scope = ts.scope AND s.source_id = ts.source_id
			WHERE ts.scope = $1 AND ts.thread_id = $2 AND s.withdrawn
		)`, s.scope, threadID).Scan(&withdrawn)
	return withdrawn, err
}

// VerifySessionTip checks that the persisted Layer-E session matches the checkpoint tip
// before appending incremental suffix artifacts/hyperedges onto it.
func (s *Store) VerifySessionTip(ctx context.Context, sessionID string, wantArtifacts, wantLastStep int, wantLastEdge string) (bool, error) {
	return s.VerifySessionTipTx(ctx, nil, sessionID, wantArtifacts, wantLastStep, wantLastEdge)
}

// VerifySessionTipTx checks the persisted Layer-E session tip inside tx.
func (s *Store) VerifySessionTipTx(ctx context.Context, tx pgx.Tx, sessionID string, wantArtifacts, wantLastStep int, wantLastEdge string) (bool, error) {
	if sessionID == "" || wantArtifacts <= 0 || wantLastStep <= 0 {
		return false, nil
	}
	var cnt, maxStep int
	if err := s.pickQ(tx).QueryRow(ctx, `
		SELECT COUNT(*), COALESCE(MAX(step_idx), 0)
		FROM pm_hg_artifacts
		WHERE scope = $1 AND session_id = $2`, s.scope, sessionID).Scan(&cnt, &maxStep); err != nil {
		return false, err
	}
	if cnt != wantArtifacts || maxStep != wantLastStep {
		return false, nil
	}
	if wantLastEdge != "" {
		var exists bool
		if err := s.pickQ(tx).QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pm_hg_hyperedges
				WHERE scope = $1 AND session_id = $2 AND edge_id = $3
			)`, s.scope, sessionID, wantLastEdge).Scan(&exists); err != nil {
			return false, err
		}
		if !exists {
			return false, nil
		}
	}
	return true, nil
}
