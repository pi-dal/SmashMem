package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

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

// GetIngestCheckpoint fetches the incremental ingest checkpoint for a canonical thread_id.
func (s *Store) GetIngestCheckpoint(ctx context.Context, threadID string) (IngestCheckpoint, bool, error) {
	var cp IngestCheckpoint
	err := s.db.QueryRow(ctx, `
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
	tip := cp.TipMetaJSON
	if len(tip) == 0 {
		tip = []byte("{}")
	}
	_, err := s.db.Exec(ctx, `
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

// RecordThreadSource associates an M0 source_id with a thread/session in sm_thread_sources.
func (s *Store) RecordThreadSource(ctx context.Context, threadID, sessionID, sourceID string) error {
	if threadID == "" || sourceID == "" {
		return nil
	}
	_, err := s.db.Exec(ctx, `
		INSERT INTO sm_thread_sources (scope, thread_id, session_id, source_id, created_at)
		VALUES ($1, $2, $3, $4, now())
		ON CONFLICT (scope, thread_id, source_id) DO UPDATE SET
			session_id = CASE WHEN EXCLUDED.session_id <> '' THEN EXCLUDED.session_id ELSE sm_thread_sources.session_id END`,
		s.scope, threadID, sessionID, sourceID,
	)
	return err
}

// AnyThreadSourceWithdrawn reports whether any M0 source ever recorded for threadID is withdrawn.
func (s *Store) AnyThreadSourceWithdrawn(ctx context.Context, threadID string) (bool, error) {
	if threadID == "" {
		return false, nil
	}
	var withdrawn bool
	err := s.db.QueryRow(ctx, `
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
	if sessionID == "" || wantArtifacts <= 0 || wantLastStep <= 0 {
		return false, nil
	}
	var cnt, maxStep int
	if err := s.db.QueryRow(ctx, `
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
		if err := s.db.QueryRow(ctx, `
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
