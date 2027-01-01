package syncer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/jackc/pgx/v5"
)

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// preflightBundleConflicts verifies BEFORE writing a single row inside tx that no incoming
// M0/E/D immutable record conflicts with an already-persisted record under the same identity,
// and that no incoming session diverges from an existing session at any step or hyperedge.
// Any conflict returns ErrSyncConflict so ApplyBundle rolls back cleanly with zero mixed state.
func preflightBundleConflicts(ctx context.Context, tx pgx.Tx, scope string, b Bundle, hasChunkSchema, hasContentReuse bool) error {
	// 1. M0 sources: same source_id must never carry different bytes.
	if len(b.Sources) > 0 {
		srcIDs := make([]string, len(b.Sources))
		inSHA := make(map[string][]byte, len(b.Sources))
		for i, r := range b.Sources {
			srcIDs[i] = r.SourceID
			if r.StorageMode == pgstore.SourceStorageChunked {
				inSHA[r.SourceID] = r.BodySHA256
			} else {
				sum := sha256.Sum256(r.Body)
				inSHA[r.SourceID] = sum[:]
			}
		}
		var q string
		if hasChunkSchema {
			q = `SELECT source_id,
			            CASE WHEN storage_mode = 'chunked' THEN body_sha256 ELSE sha256(COALESCE(body, ''::bytea)) END
			     FROM pm_sources
			     WHERE scope=$1 AND source_id = ANY($2)`
		} else {
			q = `SELECT source_id, sha256(COALESCE(body, ''::bytea))
			     FROM pm_sources
			     WHERE scope=$1 AND source_id = ANY($2)`
		}
		rows, err := tx.Query(ctx, q, scope, srcIDs)
		if err != nil {
			return fmt.Errorf("preflight pm_sources: %w", err)
		}
		for rows.Next() {
			var sid string
			var curSHA []byte
			if err := rows.Scan(&sid, &curSHA); err != nil {
				rows.Close()
				return fmt.Errorf("preflight scan pm_sources: %w", err)
			}
			if want, ok := inSHA[sid]; ok && !bytes.Equal(curSHA, want) {
				rows.Close()
				return fmt.Errorf("%w: pm_sources %s has divergent bytes", ErrSyncConflict, sid)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("preflight rows pm_sources: %w", err)
		}
	}

	// 2. M0 projections: same projection_id must match (source_id, parent, byte_start, byte_end, digest, body).
	if len(b.Projections) > 0 {
		projTbl := "pm_projections"
		if hasContentReuse {
			projTbl = "pm_projections_effective"
		}
		pids := make([]string, len(b.Projections))
		inProj := make(map[string]ProjectionRow, len(b.Projections))
		for i, r := range b.Projections {
			pids[i] = r.ProjectionID
			inProj[r.ProjectionID] = r
		}
		rows, err := tx.Query(ctx, `
			SELECT projection_id, source_id, COALESCE(parent_projection_id, ''), byte_start, byte_end, digest, body
			FROM `+projTbl+`
			WHERE scope=$1 AND projection_id = ANY($2)`, scope, pids)
		if err != nil {
			return fmt.Errorf("preflight pm_projections: %w", err)
		}
		for rows.Next() {
			var pid, srcID, parentID, body string
			var bStart, bEnd int
			var digest []byte
			if err := rows.Scan(&pid, &srcID, &parentID, &bStart, &bEnd, &digest, &body); err != nil {
				rows.Close()
				return fmt.Errorf("preflight scan pm_projections: %w", err)
			}
			want, ok := inProj[pid]
			if !ok {
				continue
			}
			if srcID != want.SourceID || parentID != derefStr(want.ParentID) ||
				bStart != want.ByteStart || bEnd != want.ByteEnd ||
				!bytes.Equal(digest, want.Digest) || body != want.Body {
				rows.Close()
				return fmt.Errorf("%w: pm_projections %s diverged across peers", ErrSyncConflict, pid)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("preflight rows pm_projections: %w", err)
		}
	}

	// 3. Layer-E artifacts: same (session_id, artifact_id) must match (kind, step_idx, body, projection_id),
	//    and an existing session must not hold a different artifact at a step present in the incoming bundle.
	inSessionsMap := map[string]struct{}{}
	type artKey struct {
		sess string
		art  string
	}
	type sessStepKey struct {
		sess string
		step int
	}
	inArt := make(map[artKey]HGArtifactRow, len(b.HGArtifacts))
	inSessSteps := make(map[sessStepKey]bool)
	for _, r := range b.HGArtifacts {
		inSessionsMap[r.SessionID] = struct{}{}
		inArt[artKey{sess: r.SessionID, art: r.ArtifactID}] = r
		inSessSteps[sessStepKey{sess: r.SessionID, step: r.StepIdx}] = true
	}
	for _, r := range b.HGHyperedges {
		inSessionsMap[r.SessionID] = struct{}{}
	}

	if len(inSessionsMap) > 0 {
		inSessions := make([]string, 0, len(inSessionsMap))
		for s := range inSessionsMap {
			inSessions = append(inSessions, s)
		}
		artTbl := "pm_hg_artifacts"
		if hasContentReuse {
			artTbl = "pm_hg_artifacts_effective"
		}
		rows, err := tx.Query(ctx, `
			SELECT session_id, artifact_id, kind, step_idx, body, COALESCE(projection_id, '')
			FROM `+artTbl+`
			WHERE scope=$1 AND session_id = ANY($2)`, scope, inSessions)
		if err != nil {
			return fmt.Errorf("preflight pm_hg_artifacts: %w", err)
		}
		for rows.Next() {
			var sid, aid, kind, body, pid string
			var step int
			if err := rows.Scan(&sid, &aid, &kind, &step, &body, &pid); err != nil {
				rows.Close()
				return fmt.Errorf("preflight scan pm_hg_artifacts: %w", err)
			}
			if want, ok := inArt[artKey{sess: sid, art: aid}]; ok {
				if kind != want.Kind || step != want.StepIdx || body != want.Body || pid != derefStr(want.ProjectionID) {
					rows.Close()
					return fmt.Errorf("%w: pm_hg_artifacts %s/%s diverged across peers", ErrSyncConflict, sid, aid)
				}
			} else if inSessSteps[sessStepKey{sess: sid, step: step}] {
				rows.Close()
				return fmt.Errorf("%w: session %s diverged at step %d (local artifact %s absent from incoming step)", ErrSyncConflict, sid, step, aid)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("preflight rows pm_hg_artifacts: %w", err)
		}

		// 4. Layer-E hyperedges: same (session_id, edge_id) must match step_idx; same (session_id, step_idx)
		//    must not map to a different edge_id; existing edges must match Out/VisSpec/Vis/VisDelta sets.
		type edgeKey struct {
			sess string
			edge string
		}
		inEdge := make(map[edgeKey]int, len(b.HGHyperedges))
		inEdgeByStep := make(map[sessStepKey]string, len(b.HGHyperedges))
		for _, r := range b.HGHyperedges {
			inEdge[edgeKey{sess: r.SessionID, edge: r.EdgeID}] = r.StepIdx
			inEdgeByStep[sessStepKey{sess: r.SessionID, step: r.StepIdx}] = r.EdgeID
		}
		existingSharedEdges := map[edgeKey]bool{}
		hrows, err := tx.Query(ctx, `
			SELECT session_id, edge_id, step_idx
			FROM pm_hg_hyperedges
			WHERE scope=$1 AND session_id = ANY($2)`, scope, inSessions)
		if err != nil {
			return fmt.Errorf("preflight pm_hg_hyperedges: %w", err)
		}
		for hrows.Next() {
			var sid, eid string
			var step int
			if err := hrows.Scan(&sid, &eid, &step); err != nil {
				hrows.Close()
				return fmt.Errorf("preflight scan pm_hg_hyperedges: %w", err)
			}
			ek := edgeKey{sess: sid, edge: eid}
			if wantStep, ok := inEdge[ek]; ok {
				if step != wantStep {
					hrows.Close()
					return fmt.Errorf("%w: pm_hg_hyperedges %s/%s step mismatch (%d vs %d)", ErrSyncConflict, sid, eid, step, wantStep)
				}
				existingSharedEdges[ek] = true
			} else if wantEdge, ok := inEdgeByStep[sessStepKey{sess: sid, step: step}]; ok && wantEdge != eid {
				hrows.Close()
				return fmt.Errorf("%w: session %s diverged at step %d (local edge %s vs incoming %s)", ErrSyncConflict, sid, step, eid, wantEdge)
			}
		}
		hrows.Close()
		if err := hrows.Err(); err != nil {
			return fmt.Errorf("preflight rows pm_hg_hyperedges: %w", err)
		}

		// Verify vis specs, vis deltas, and legacy pm_hg_vis exact match for any shared existing edges.
		if len(existingSharedEdges) > 0 {
			var hasSpecs, hasDeltas bool
			if err := tx.QueryRow(ctx, `SELECT to_regclass('pm_hg_vis_specs') IS NOT NULL, to_regclass('pm_hg_vis_deltas') IS NOT NULL`).Scan(&hasSpecs, &hasDeltas); err != nil {
				return fmt.Errorf("preflight check compact vis tables: %w", err)
			}
			if hasSpecs {
				inSpec := make(map[edgeKey]HGVisSpecRow, len(b.HGVisSpecs))
				for _, r := range b.HGVisSpecs {
					ek := edgeKey{sess: r.SessionID, edge: r.EdgeID}
					if existingSharedEdges[ek] {
						inSpec[ek] = r
					}
				}
				curSpec := make(map[edgeKey]HGVisSpecRow)
				srows, err := tx.Query(ctx, `
					SELECT session_id, edge_id, base_edge_id, include_base_out
					FROM pm_hg_vis_specs
					WHERE scope=$1 AND session_id = ANY($2)`, scope, inSessions)
				if err != nil {
					return fmt.Errorf("preflight pm_hg_vis_specs: %w", err)
				}
				for srows.Next() {
					var r HGVisSpecRow
					if err := srows.Scan(&r.SessionID, &r.EdgeID, &r.BaseEdgeID, &r.IncludeBaseOut); err != nil {
						srows.Close()
						return fmt.Errorf("preflight scan pm_hg_vis_specs: %w", err)
					}
					ek := edgeKey{sess: r.SessionID, edge: r.EdgeID}
					if existingSharedEdges[ek] {
						curSpec[ek] = r
					}
				}
				srows.Close()
				if err := srows.Err(); err != nil {
					return fmt.Errorf("preflight rows pm_hg_vis_specs: %w", err)
				}
				for ek := range existingSharedEdges {
					aSpec, hasA := curSpec[ek]
					bSpec, hasB := inSpec[ek]
					if hasA != hasB || (hasA && (aSpec.BaseEdgeID != bSpec.BaseEdgeID || aSpec.IncludeBaseOut != bSpec.IncludeBaseOut)) {
						return fmt.Errorf("%w: pm_hg_vis_specs %s/%s diverged", ErrSyncConflict, ek.sess, ek.edge)
					}
				}
			}

			if hasDeltas {
				inDeltaByEdge := make(map[edgeKey]map[string]string)
				for _, r := range b.HGVisDeltas {
					ek := edgeKey{sess: r.SessionID, edge: r.EdgeID}
					if !existingSharedEdges[ek] {
						continue
					}
					if inDeltaByEdge[ek] == nil {
						inDeltaByEdge[ek] = map[string]string{}
					}
					inDeltaByEdge[ek][r.ArtifactID] = r.Op
				}
				curDeltaByEdge := make(map[edgeKey]map[string]string)
				drows, err := tx.Query(ctx, `
					SELECT session_id, edge_id, artifact_id, op
					FROM pm_hg_vis_deltas
					WHERE scope=$1 AND session_id = ANY($2)`, scope, inSessions)
				if err != nil {
					return fmt.Errorf("preflight pm_hg_vis_deltas: %w", err)
				}
				for drows.Next() {
					var sid, eid, aid, op string
					if err := drows.Scan(&sid, &eid, &aid, &op); err != nil {
						drows.Close()
						return fmt.Errorf("preflight scan pm_hg_vis_deltas: %w", err)
					}
					ek := edgeKey{sess: sid, edge: eid}
					if !existingSharedEdges[ek] {
						continue
					}
					if curDeltaByEdge[ek] == nil {
						curDeltaByEdge[ek] = map[string]string{}
					}
					curDeltaByEdge[ek][aid] = op
				}
				drows.Close()
				if err := drows.Err(); err != nil {
					return fmt.Errorf("preflight rows pm_hg_vis_deltas: %w", err)
				}
				for ek := range existingSharedEdges {
					aMap := curDeltaByEdge[ek]
					bMap := inDeltaByEdge[ek]
					if len(aMap) != len(bMap) {
						return fmt.Errorf("%w: pm_hg_vis_deltas %s/%s size mismatch (%d vs %d)", ErrSyncConflict, ek.sess, ek.edge, len(aMap), len(bMap))
					}
					for aid, op := range aMap {
						if bMap[aid] != op {
							return fmt.Errorf("%w: pm_hg_vis_deltas %s/%s/%s diverged", ErrSyncConflict, ek.sess, ek.edge, aid)
						}
					}
				}
			}

			// Verify legacy pm_hg_vis exact set match for shared existing edges.
			inVis := make(map[edgeKey]map[string]bool)
			for _, r := range b.HGVis {
				ek := edgeKey{sess: r.SessionID, edge: r.EdgeID}
				if !existingSharedEdges[ek] {
					continue
				}
				if inVis[ek] == nil {
					inVis[ek] = map[string]bool{}
				}
				inVis[ek][r.ArtifactID] = true
			}
			curVis := make(map[edgeKey]map[string]bool)
			vrows, err := tx.Query(ctx, `
				SELECT session_id, edge_id, artifact_id
				FROM pm_hg_vis
				WHERE scope=$1 AND session_id = ANY($2)`, scope, inSessions)
			if err != nil {
				return fmt.Errorf("preflight pm_hg_vis: %w", err)
			}
			for vrows.Next() {
				var sid, eid, aid string
				if err := vrows.Scan(&sid, &eid, &aid); err != nil {
					vrows.Close()
					return fmt.Errorf("preflight scan pm_hg_vis: %w", err)
				}
				ek := edgeKey{sess: sid, edge: eid}
				if !existingSharedEdges[ek] {
					continue
				}
				if curVis[ek] == nil {
					curVis[ek] = map[string]bool{}
				}
				curVis[ek][aid] = true
			}
			vrows.Close()
			if err := vrows.Err(); err != nil {
				return fmt.Errorf("preflight rows pm_hg_vis: %w", err)
			}
			for ek := range existingSharedEdges {
				aSet := curVis[ek]
				bSet := inVis[ek]
				if len(aSet) != len(bSet) {
					return fmt.Errorf("%w: pm_hg_vis %s/%s set mismatch (%d vs %d)", ErrSyncConflict, ek.sess, ek.edge, len(aSet), len(bSet))
				}
				for aid := range aSet {
					if !bSet[aid] {
						return fmt.Errorf("%w: pm_hg_vis %s/%s diverged on artifact %s", ErrSyncConflict, ek.sess, ek.edge, aid)
					}
				}
			}
		}

		// Verify pm_hg_out exact set match for edges present on both peers.
		if len(existingSharedEdges) > 0 {
			inOut := make(map[edgeKey]map[string]bool)
			for _, r := range b.HGOut {
				ek := edgeKey{sess: r.SessionID, edge: r.EdgeID}
				if !existingSharedEdges[ek] {
					continue
				}
				if inOut[ek] == nil {
					inOut[ek] = map[string]bool{}
				}
				inOut[ek][r.ArtifactID] = true
			}
			curOut := make(map[edgeKey]map[string]bool)
			orows, err := tx.Query(ctx, `
				SELECT session_id, edge_id, artifact_id
				FROM pm_hg_out
				WHERE scope=$1 AND session_id = ANY($2)`, scope, inSessions)
			if err != nil {
				return fmt.Errorf("preflight pm_hg_out: %w", err)
			}
			for orows.Next() {
				var sid, eid, aid string
				if err := orows.Scan(&sid, &eid, &aid); err != nil {
					orows.Close()
					return fmt.Errorf("preflight scan pm_hg_out: %w", err)
				}
				ek := edgeKey{sess: sid, edge: eid}
				if !existingSharedEdges[ek] {
					continue
				}
				if curOut[ek] == nil {
					curOut[ek] = map[string]bool{}
				}
				curOut[ek][aid] = true
			}
			orows.Close()
			if err := orows.Err(); err != nil {
				return fmt.Errorf("preflight rows pm_hg_out: %w", err)
			}
			for ek := range existingSharedEdges {
				aSet := curOut[ek]
				bSet := inOut[ek]
				if len(aSet) != len(bSet) {
					return fmt.Errorf("%w: pm_hg_out %s/%s set mismatch (%d vs %d)", ErrSyncConflict, ek.sess, ek.edge, len(aSet), len(bSet))
				}
				for aid := range aSet {
					if !bSet[aid] {
						return fmt.Errorf("%w: pm_hg_out %s/%s diverged on artifact %s", ErrSyncConflict, ek.sess, ek.edge, aid)
					}
				}
			}
		}

		// Verify pm_hg_checkpoints consistency.
		if len(b.HGCheckpoints) > 0 {
			type cpKey struct {
				sess string
				id   string
			}
			inCP := make(map[cpKey]HGCheckpointRow, len(b.HGCheckpoints))
			for _, r := range b.HGCheckpoints {
				inCP[cpKey{sess: r.SessionID, id: r.CheckpointID}] = r
			}
			crows, err := tx.Query(ctx, `
				SELECT session_id, checkpoint_id, revision, summary_artifact_id, summary_sha256, covered_subgraph_sha256, last_message_ref
				FROM pm_hg_checkpoints
				WHERE scope=$1 AND session_id = ANY($2)`, scope, inSessions)
			if err != nil {
				return fmt.Errorf("preflight pm_hg_checkpoints: %w", err)
			}
			for crows.Next() {
				var sid, cid, sumArt, lastRef string
				var rev int
				var sumSHA, covSHA []byte
				if err := crows.Scan(&sid, &cid, &rev, &sumArt, &sumSHA, &covSHA, &lastRef); err != nil {
					crows.Close()
					return fmt.Errorf("preflight scan pm_hg_checkpoints: %w", err)
				}
				if want, ok := inCP[cpKey{sess: sid, id: cid}]; ok {
					if rev != want.Revision || sumArt != want.SummaryArtifactID || lastRef != want.LastMessageRef ||
						!bytes.Equal(sumSHA, want.SummarySHA256) || !bytes.Equal(covSHA, want.CoveredSubgraphHash) {
						crows.Close()
						return fmt.Errorf("%w: pm_hg_checkpoints %s/%s diverged", ErrSyncConflict, sid, cid)
					}
				}
			}
			crows.Close()
			if err := crows.Err(); err != nil {
				return fmt.Errorf("preflight rows pm_hg_checkpoints: %w", err)
			}
		}
	}

	// 5. Layer-D entries: same (doc_id, revision, eid) must never carry divergent body or status.
	if len(b.Entries) > 0 {
		type entryKey struct {
			doc string
			rev int
			eid string
		}
		inEntry := make(map[entryKey]EntryRow, len(b.Entries))
		docSet := map[string]struct{}{}
		for _, r := range b.Entries {
			inEntry[entryKey{doc: r.DocID, rev: r.Revision, eid: r.EID}] = r
			docSet[r.DocID] = struct{}{}
		}
		docs := make([]string, 0, len(docSet))
		for d := range docSet {
			docs = append(docs, d)
		}
		erows, err := tx.Query(ctx, `
			SELECT doc_id, revision, eid, body, status
			FROM pm_entries
			WHERE scope=$1 AND doc_id = ANY($2)`, scope, docs)
		if err != nil {
			return fmt.Errorf("preflight pm_entries: %w", err)
		}
		for erows.Next() {
			var doc, eid, body, status string
			var rev int
			if err := erows.Scan(&doc, &rev, &eid, &body, &status); err != nil {
				erows.Close()
				return fmt.Errorf("preflight scan pm_entries: %w", err)
			}
			if want, ok := inEntry[entryKey{doc: doc, rev: rev, eid: eid}]; ok {
				if body != want.Body || status != want.Status {
					erows.Close()
					return fmt.Errorf("%w: pm_entries %s@%d#%s diverged across peers", ErrSyncConflict, doc, rev, eid)
				}
			}
		}
		erows.Close()
		if err := erows.Err(); err != nil {
			return fmt.Errorf("preflight rows pm_entries: %w", err)
		}
	}

	return nil
}
