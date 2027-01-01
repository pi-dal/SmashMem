package syncer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/jackc/pgx/v5"
	"github.com/pi-dal/smashmem/internal/store"
)

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

type threadMergeAction int

const (
	threadActionInsert threadMergeAction = iota
	threadActionUpdate
	threadActionFastForward
	threadActionKeepLocal
)

type localThreadState struct {
	ThreadID      string
	SourceID      string
	SessionID     string
	Workspace     string
	TurnCount     int
	ArtifactCount int
	UpdatedAt     time.Time
}

type preflightResult struct {
	threadActions map[string]threadMergeAction
}

func compareArtSets(a, b map[string]bool) (aSubB, bSubA bool, unionLen int) {
	aSubB = true
	for k := range a {
		if !b[k] {
			aSubB = false
			break
		}
	}
	bSubA = true
	extra := 0
	for k := range b {
		if !a[k] {
			bSubA = false
			extra++
		}
	}
	return aSubB, bSubA, len(a) + extra
}

// verifyChunkedBundleSources validates every chunk and chunked source manifest for both
// ExportBundle (fail-closed on DB corruption) and ApplyBundle (fail-closed on bad bundles).
func verifyChunkedBundleSources(sources []SourceRow, chunks []SourceChunkRow, manifests []SourceManifestRow) (map[string][]SourceManifestRow, error) {
	chunkMap := make(map[string]SourceChunkRow, len(chunks))
	for _, c := range chunks {
		if len(c.ChunkSHA256) != 32 || c.ByteLength <= 0 || len(c.Data) != c.ByteLength {
			return nil, fmt.Errorf("%w: invalid source chunk metadata in sync bundle", ErrIncompleteBundle)
		}
		sum := sha256.Sum256(c.Data)
		if !bytes.Equal(sum[:], c.ChunkSHA256) {
			return nil, fmt.Errorf("%w: corrupted source chunk sha256 in sync bundle", ErrIncompleteBundle)
		}
		chunkMap[string(c.ChunkSHA256)] = c
	}

	chunkedSet := make(map[string]bool)
	for _, r := range sources {
		if r.StorageMode == pgstore.SourceStorageChunked {
			chunkedSet[r.SourceID] = true
		}
	}

	manifestsBySource := make(map[string][]SourceManifestRow)
	for _, m := range manifests {
		if !chunkedSet[m.SourceID] {
			return nil, fmt.Errorf("%w: manifest references non-chunked or missing source %s", ErrIncompleteBundle, m.SourceID)
		}
		manifestsBySource[m.SourceID] = append(manifestsBySource[m.SourceID], m)
	}

	for _, r := range sources {
		if r.StorageMode != pgstore.SourceStorageChunked {
			continue
		}
		if len(r.Body) != 0 || r.BodyBytes < 0 || len(r.BodySHA256) != 32 {
			return nil, fmt.Errorf("%w: invalid chunked source metadata for %s", ErrIncompleteBundle, r.SourceID)
		}
		refs := manifestsBySource[r.SourceID]
		h := sha256.New()
		cursor := 0
		for idx, m := range refs {
			if m.ChunkIdx != idx || m.ByteStart != cursor || m.ByteEnd <= m.ByteStart {
				return nil, fmt.Errorf("%w: non-contiguous manifest for chunked source %s at idx %d", ErrIncompleteBundle, r.SourceID, m.ChunkIdx)
			}
			c, ok := chunkMap[string(m.ChunkSHA256)]
			if !ok || c.ByteLength != (m.ByteEnd-m.ByteStart) {
				return nil, fmt.Errorf("%w: missing or mismatched chunk for %s idx %d", ErrIncompleteBundle, r.SourceID, m.ChunkIdx)
			}
			_, _ = h.Write(c.Data)
			cursor = m.ByteEnd
		}
		if cursor != r.BodyBytes || !bytes.Equal(h.Sum(nil), r.BodySHA256) {
			return nil, fmt.Errorf("%w: chunked source %s failed full sha256 verification", ErrIncompleteBundle, r.SourceID)
		}
	}
	return manifestsBySource, nil
}

// preflightBundleConflicts verifies BEFORE writing a single row inside tx that:
//  1. The bundle is structurally complete and referentially intact (rejecting torn or
//     missing-source/missing-artifact/missing-projection bundles with ErrIncompleteBundle
//     while remaining compatible with legitimate legacy v1/v2/v3 bundles).
//  2. No incoming M0/E/D immutable record conflicts with an already-persisted record under
//     the same identity, and no incoming session diverges from an existing session.
//  3. Every thread head transition selects one coherent version whose sm_threads metadata
//     and pm_hg_artifacts rows strictly agree (verifiable fast-forward or non-regressing
//     keep-local within the same session; LWW across disjoint sessions; atomic ErrSyncConflict
//     otherwise).
func preflightBundleConflicts(ctx context.Context, tx pgx.Tx, scope string, b Bundle, hasChunkSchema, hasContentReuse bool) (preflightResult, error) {
	res := preflightResult{
		threadActions: make(map[string]threadMergeAction, len(b.Threads)),
	}

	// ---- Phase A: Bundle structural & referential integrity (pre-write) ----

	bundleSources := make(map[string]bool, len(b.Sources))
	inSrcSHA := make(map[string][]byte, len(b.Sources))
	for _, r := range b.Sources {
		if r.SourceID == "" {
			return res, fmt.Errorf("%w: empty source_id in pm_sources", ErrIncompleteBundle)
		}
		if bundleSources[r.SourceID] {
			return res, fmt.Errorf("%w: duplicate source_id %s in bundle", ErrIncompleteBundle, r.SourceID)
		}
		bundleSources[r.SourceID] = true
		if r.StorageMode == pgstore.SourceStorageChunked {
			inSrcSHA[r.SourceID] = r.BodySHA256
		} else {
			sum := sha256.Sum256(r.Body)
			inSrcSHA[r.SourceID] = sum[:]
		}
	}

	// Gather any source_ids referenced outside b.Sources to check local DB existence.
	needLocalSourcesSet := map[string]bool{}
	for _, r := range b.Projections {
		if r.SourceID == "" {
			return res, fmt.Errorf("%w: projection %s has empty source_id", ErrIncompleteBundle, r.ProjectionID)
		}
		if !bundleSources[r.SourceID] {
			needLocalSourcesSet[r.SourceID] = true
		}
	}
	for _, r := range b.Threads {
		if r.ThreadID == "" {
			return res, fmt.Errorf("%w: thread row has empty thread_id", ErrIncompleteBundle)
		}
		if r.SourceID != "" && !bundleSources[r.SourceID] {
			// A snapshot bundle carrying a ThreadRow MUST include its head SourceRow;
			// a missing head source is the hallmark of a torn export.
			return res, fmt.Errorf("%w: thread %s references missing head source %s", ErrIncompleteBundle, r.ThreadID, r.SourceID)
		}
	}
	for _, r := range b.ThreadSources {
		if r.SourceID != "" && !bundleSources[r.SourceID] {
			return res, fmt.Errorf("%w: thread_sources %s/%s references missing source %s", ErrIncompleteBundle, r.ThreadID, r.SessionID, r.SourceID)
		}
	}

	availSources := make(map[string]bool, len(bundleSources)+len(needLocalSourcesSet))
	for sid := range bundleSources {
		availSources[sid] = true
	}
	if len(needLocalSourcesSet) > 0 {
		need := make([]string, 0, len(needLocalSourcesSet))
		for sid := range needLocalSourcesSet {
			need = append(need, sid)
		}
		rows, err := tx.Query(ctx, `SELECT source_id FROM pm_sources WHERE scope=$1 AND source_id = ANY($2)`, scope, need)
		if err != nil {
			return res, fmt.Errorf("preflight check source refs: %w", err)
		}
		for rows.Next() {
			var sid string
			if err := rows.Scan(&sid); err != nil {
				rows.Close()
				return res, fmt.Errorf("preflight scan source refs: %w", err)
			}
			availSources[sid] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return res, fmt.Errorf("preflight rows source refs: %w", err)
		}
	}
	for _, r := range b.Projections {
		if !availSources[r.SourceID] {
			return res, fmt.Errorf("%w: projection %s references missing source %s", ErrIncompleteBundle, r.ProjectionID, r.SourceID)
		}
	}

	bundleProjections := make(map[string]ProjectionRow, len(b.Projections))
	for _, r := range b.Projections {
		if r.ProjectionID == "" {
			return res, fmt.Errorf("%w: empty projection_id in bundle", ErrIncompleteBundle)
		}
		if _, dup := bundleProjections[r.ProjectionID]; dup {
			return res, fmt.Errorf("%w: duplicate projection_id %s in bundle", ErrIncompleteBundle, r.ProjectionID)
		}
		bundleProjections[r.ProjectionID] = r
	}
	needLocalProjsSet := map[string]bool{}
	for _, r := range b.Projections {
		if p := derefStr(r.ParentID); p != "" {
			if _, ok := bundleProjections[p]; !ok {
				needLocalProjsSet[p] = true
			}
		}
	}
	for _, r := range b.HGArtifacts {
		if p := derefStr(r.ProjectionID); p != "" {
			if _, ok := bundleProjections[p]; !ok {
				needLocalProjsSet[p] = true
			}
		}
	}
	for _, r := range b.Manifests {
		if _, ok := bundleProjections[r.ProjectionID]; !ok {
			needLocalProjsSet[r.ProjectionID] = true
		}
	}
	for _, r := range b.EntryManifests {
		if _, ok := bundleProjections[r.ProjectionID]; !ok {
			needLocalProjsSet[r.ProjectionID] = true
		}
	}
	projSourceByID := make(map[string]string, len(bundleProjections)+len(needLocalProjsSet))
	for pid, pr := range bundleProjections {
		projSourceByID[pid] = pr.SourceID
	}
	if len(needLocalProjsSet) > 0 {
		need := make([]string, 0, len(needLocalProjsSet))
		for pid := range needLocalProjsSet {
			need = append(need, pid)
		}
		rows, err := tx.Query(ctx, `SELECT projection_id, source_id FROM pm_projections WHERE scope=$1 AND projection_id = ANY($2)`, scope, need)
		if err != nil {
			return res, fmt.Errorf("preflight check projection refs: %w", err)
		}
		for rows.Next() {
			var pid, srcID string
			if err := rows.Scan(&pid, &srcID); err != nil {
				rows.Close()
				return res, fmt.Errorf("preflight scan projection refs: %w", err)
			}
			projSourceByID[pid] = srcID
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return res, fmt.Errorf("preflight rows projection refs: %w", err)
		}
	}
	for _, r := range b.Projections {
		if p := derefStr(r.ParentID); p != "" {
			if _, ok := projSourceByID[p]; !ok {
				return res, fmt.Errorf("%w: projection %s references missing parent projection %s", ErrIncompleteBundle, r.ProjectionID, p)
			}
		}
	}
	for _, r := range b.HGArtifacts {
		if p := derefStr(r.ProjectionID); p != "" {
			if _, ok := projSourceByID[p]; !ok {
				return res, fmt.Errorf("%w: artifact %s/%s references missing projection %s", ErrIncompleteBundle, r.SessionID, r.ArtifactID, p)
			}
		}
	}
	for _, r := range b.Manifests {
		if _, ok := projSourceByID[r.ProjectionID]; !ok {
			return res, fmt.Errorf("%w: manifest %s@%d references missing projection %s", ErrIncompleteBundle, r.DocID, r.Revision, r.ProjectionID)
		}
	}
	for _, r := range b.EntryManifests {
		if _, ok := projSourceByID[r.ProjectionID]; !ok {
			return res, fmt.Errorf("%w: entry_manifest %s@%d#%s references missing projection %s", ErrIncompleteBundle, r.DocID, r.Revision, r.EID, r.ProjectionID)
		}
	}

	// Index Layer-E bundle rows & detect duplicate IDs.
	type artKey struct {
		sess string
		art  string
	}
	type edgeKey struct {
		sess string
		edge string
	}
	type sessStepKey struct {
		sess string
		step int
	}
	inSessionsMap := map[string]struct{}{}
	inArt := make(map[artKey]HGArtifactRow, len(b.HGArtifacts))
	bundleArtIDsBySess := map[string]map[string]bool{}
	bundleArtSourcesBySess := map[string]map[string]bool{}
	inSessSteps := make(map[sessStepKey]bool)
	for _, r := range b.HGArtifacts {
		if r.SessionID == "" || r.ArtifactID == "" {
			return res, fmt.Errorf("%w: empty session_id or artifact_id in hg_artifacts", ErrIncompleteBundle)
		}
		ak := artKey{sess: r.SessionID, art: r.ArtifactID}
		if _, dup := inArt[ak]; dup {
			return res, fmt.Errorf("%w: duplicate artifact %s/%s in bundle", ErrIncompleteBundle, r.SessionID, r.ArtifactID)
		}
		inArt[ak] = r
		inSessionsMap[r.SessionID] = struct{}{}
		inSessSteps[sessStepKey{sess: r.SessionID, step: r.StepIdx}] = true
		if bundleArtIDsBySess[r.SessionID] == nil {
			bundleArtIDsBySess[r.SessionID] = map[string]bool{}
		}
		bundleArtIDsBySess[r.SessionID][r.ArtifactID] = true
		if pid := derefStr(r.ProjectionID); pid != "" {
			if srcID := projSourceByID[pid]; srcID != "" {
				if bundleArtSourcesBySess[r.SessionID] == nil {
					bundleArtSourcesBySess[r.SessionID] = map[string]bool{}
				}
				bundleArtSourcesBySess[r.SessionID][srcID] = true
			}
		}
	}

	inEdge := make(map[edgeKey]int, len(b.HGHyperedges))
	inEdgeByStep := make(map[sessStepKey]string, len(b.HGHyperedges))
	for _, r := range b.HGHyperedges {
		if r.SessionID == "" || r.EdgeID == "" {
			return res, fmt.Errorf("%w: empty session_id or edge_id in hg_hyperedges", ErrIncompleteBundle)
		}
		ek := edgeKey{sess: r.SessionID, edge: r.EdgeID}
		if _, dup := inEdge[ek]; dup {
			return res, fmt.Errorf("%w: duplicate hyperedge %s/%s in bundle", ErrIncompleteBundle, r.SessionID, r.EdgeID)
		}
		inEdge[ek] = r.StepIdx
		inEdgeByStep[sessStepKey{sess: r.SessionID, step: r.StepIdx}] = r.EdgeID
		inSessionsMap[r.SessionID] = struct{}{}
	}
	for _, r := range b.HGVis {
		inSessionsMap[r.SessionID] = struct{}{}
	}
	for _, r := range b.HGVisSpecs {
		inSessionsMap[r.SessionID] = struct{}{}
	}
	for _, r := range b.HGVisDeltas {
		inSessionsMap[r.SessionID] = struct{}{}
	}
	for _, r := range b.HGOut {
		inSessionsMap[r.SessionID] = struct{}{}
	}
	for _, r := range b.HGFnEdges {
		inSessionsMap[r.SessionID] = struct{}{}
	}
	for _, r := range b.HGCheckpoints {
		inSessionsMap[r.SessionID] = struct{}{}
	}

	// Validate b.Threads uniqueness and self-consistency against bundle artifacts,
	// artifact->projection->source lineage, and v4 thread_sources workspace mappings.
	type tsKey struct {
		thread string
		sess   string
		src    string
	}
	inThreadByID := make(map[string]ThreadRow, len(b.Threads))
	tsByKey := make(map[tsKey]ThreadSourceRow, len(b.ThreadSources))
	tsCountByThread := map[string]int{}
	for _, r := range b.ThreadSources {
		if r.ThreadID == "" || r.SourceID == "" {
			return res, fmt.Errorf("%w: thread_sources row has empty thread_id or source_id", ErrIncompleteBundle)
		}
		k := tsKey{thread: r.ThreadID, sess: r.SessionID, src: r.SourceID}
		if _, dup := tsByKey[k]; dup {
			return res, fmt.Errorf("%w: duplicate thread_sources (%s/%s/%s) in bundle", ErrIncompleteBundle, r.ThreadID, r.SessionID, r.SourceID)
		}
		tsByKey[k] = r
		tsCountByThread[r.ThreadID]++
	}
	if b.Version >= BundleVersionIncrementalSources && len(b.Threads) > 0 && len(b.ThreadSources) == 0 {
		return res, fmt.Errorf("%w: v%d sync bundle with %d thread(s) is missing thread_sources mappings",
			ErrIncompleteBundle, b.Version, len(b.Threads))
	}
	for _, r := range b.Threads {
		if _, dup := inThreadByID[r.ThreadID]; dup {
			return res, fmt.Errorf("%w: duplicate thread_id %s in bundle", ErrIncompleteBundle, r.ThreadID)
		}
		inThreadByID[r.ThreadID] = r
		if r.SessionID != "" {
			inSessionsMap[r.SessionID] = struct{}{}
			gotArts := len(bundleArtIDsBySess[r.SessionID])
			if r.ArtifactCount < 0 || gotArts != r.ArtifactCount {
				return res, fmt.Errorf("%w: thread %s claims artifact_count=%d for session %s but bundle carries %d artifacts",
					ErrIncompleteBundle, r.ThreadID, r.ArtifactCount, r.SessionID, gotArts)
			}
		}

		// Verify every actual M0 source backing this thread's active session (head + all
		// artifact->projection sources) has an explicit, workspace-consistent thread_sources
		// mapping whenever multi-source or v4 mappings are required. Never guess or fabricate.
		artSources := bundleArtSourcesBySess[r.SessionID]
		hasNonHeadSource := false
		for srcID := range artSources {
			if srcID != r.SourceID {
				hasNonHeadSource = true
				break
			}
		}
		if hasNonHeadSource && b.Version < BundleVersionIncrementalSources {
			return res, fmt.Errorf("%w: thread %s session %s spans multiple M0 sources but bundle version %d lacks v%d thread_sources",
				ErrIncompleteBundle, r.ThreadID, r.SessionID, b.Version, BundleVersionIncrementalSources)
		}
		requireExplicitTS := hasNonHeadSource || b.Version >= BundleVersionIncrementalSources || tsCountByThread[r.ThreadID] > 0
		if requireExplicitTS {
			wantWS := store.NormalizeWorkspacePath(r.Workspace)
			reqSources := make(map[string]bool, len(artSources)+1)
			if r.SourceID != "" {
				reqSources[r.SourceID] = true
			}
			for srcID := range artSources {
				reqSources[srcID] = true
			}
			for srcID := range reqSources {
				tsRow, ok := tsByKey[tsKey{thread: r.ThreadID, sess: r.SessionID, src: srcID}]
				if !ok {
					return res, fmt.Errorf("%w: thread %s session %s missing thread_sources mapping for source %s",
						ErrIncompleteBundle, r.ThreadID, r.SessionID, srcID)
				}
				if store.NormalizeWorkspacePath(tsRow.Workspace) != wantWS {
					return res, fmt.Errorf("%w: thread %s session %s source %s thread_sources workspace mismatch (%q vs %q)",
						ErrIncompleteBundle, r.ThreadID, r.SessionID, srcID, tsRow.Workspace, r.Workspace)
				}
			}
		}
	}
	// Any thread_sources row belonging to an active thread's current session must also agree
	// on normalized workspace (historical versions with a different session_id keep their own workspace).
	for _, tsRow := range b.ThreadSources {
		if r, ok := inThreadByID[tsRow.ThreadID]; ok && r.SessionID != "" && tsRow.SessionID == r.SessionID {
			if store.NormalizeWorkspacePath(tsRow.Workspace) != store.NormalizeWorkspacePath(r.Workspace) {
				return res, fmt.Errorf("%w: thread %s active session %s source %s has mismatched workspace (%q vs %q)",
					ErrIncompleteBundle, tsRow.ThreadID, tsRow.SessionID, tsRow.SourceID, tsRow.Workspace, r.Workspace)
			}
		}
	}

	// Verify Layer-D referential completeness (Revisions -> Documents / Entries / Manifests / EntryManifests).
	type docRevKey struct {
		doc string
		rev int
	}
	type entryKey struct {
		doc string
		rev int
		eid string
	}
	bundleRevs := make(map[docRevKey]bool, len(b.Revisions))
	for _, r := range b.Revisions {
		bundleRevs[docRevKey{doc: r.DocID, rev: r.Revision}] = true
	}
	bundleEntries := make(map[entryKey]bool, len(b.Entries))
	needRevDocs := map[string]bool{}
	for _, r := range b.Documents {
		if r.HeadRevision > 0 && !bundleRevs[docRevKey{doc: r.DocID, rev: r.HeadRevision}] {
			needRevDocs[r.DocID] = true
		}
	}
	for _, r := range b.Entries {
		bundleEntries[entryKey{doc: r.DocID, rev: r.Revision, eid: r.EID}] = true
		if !bundleRevs[docRevKey{doc: r.DocID, rev: r.Revision}] {
			needRevDocs[r.DocID] = true
		}
	}
	for _, r := range b.Manifests {
		if !bundleRevs[docRevKey{doc: r.DocID, rev: r.Revision}] {
			needRevDocs[r.DocID] = true
		}
	}
	availRevs := make(map[docRevKey]bool, len(bundleRevs))
	for k := range bundleRevs {
		availRevs[k] = true
	}
	if len(needRevDocs) > 0 {
		docs := make([]string, 0, len(needRevDocs))
		for d := range needRevDocs {
			docs = append(docs, d)
		}
		rows, err := tx.Query(ctx, `SELECT doc_id, revision FROM pm_revisions WHERE scope=$1 AND doc_id = ANY($2)`, scope, docs)
		if err != nil {
			return res, fmt.Errorf("preflight check pm_revisions: %w", err)
		}
		for rows.Next() {
			var k docRevKey
			if err := rows.Scan(&k.doc, &k.rev); err != nil {
				rows.Close()
				return res, fmt.Errorf("preflight scan pm_revisions: %w", err)
			}
			availRevs[k] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return res, fmt.Errorf("preflight rows pm_revisions: %w", err)
		}
	}
	for _, r := range b.Documents {
		if r.HeadRevision > 0 && !availRevs[docRevKey{doc: r.DocID, rev: r.HeadRevision}] {
			return res, fmt.Errorf("%w: document %s head_revision %d missing from pm_revisions", ErrIncompleteBundle, r.DocID, r.HeadRevision)
		}
	}
	for _, r := range b.Entries {
		if !availRevs[docRevKey{doc: r.DocID, rev: r.Revision}] {
			return res, fmt.Errorf("%w: entry %s@%d#%s missing revision", ErrIncompleteBundle, r.DocID, r.Revision, r.EID)
		}
	}
	for _, r := range b.Manifests {
		if !availRevs[docRevKey{doc: r.DocID, rev: r.Revision}] {
			return res, fmt.Errorf("%w: manifest %s@%d missing revision", ErrIncompleteBundle, r.DocID, r.Revision)
		}
	}
	needEntryDocs := map[string]bool{}
	for _, r := range b.EntryManifests {
		if !bundleEntries[entryKey{doc: r.DocID, rev: r.Revision, eid: r.EID}] {
			needEntryDocs[r.DocID] = true
		}
	}
	for _, r := range b.Links {
		if !bundleEntries[entryKey{doc: r.DocID, rev: r.Revision, eid: r.SrcEID}] {
			needEntryDocs[r.DocID] = true
		}
		if !bundleEntries[entryKey{doc: r.DstDocID, rev: r.DstRevision, eid: r.DstEID}] {
			needEntryDocs[r.DstDocID] = true
		}
	}
	availEntries := make(map[entryKey]bool, len(bundleEntries))
	for k := range bundleEntries {
		availEntries[k] = true
	}
	if len(needEntryDocs) > 0 {
		docs := make([]string, 0, len(needEntryDocs))
		for d := range needEntryDocs {
			docs = append(docs, d)
		}
		rows, err := tx.Query(ctx, `SELECT doc_id, revision, eid FROM pm_entries WHERE scope=$1 AND doc_id = ANY($2)`, scope, docs)
		if err != nil {
			return res, fmt.Errorf("preflight check pm_entries refs: %w", err)
		}
		for rows.Next() {
			var k entryKey
			if err := rows.Scan(&k.doc, &k.rev, &k.eid); err != nil {
				rows.Close()
				return res, fmt.Errorf("preflight scan pm_entries refs: %w", err)
			}
			availEntries[k] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return res, fmt.Errorf("preflight rows pm_entries refs: %w", err)
		}
	}
	for _, r := range b.EntryManifests {
		if !availEntries[entryKey{doc: r.DocID, rev: r.Revision, eid: r.EID}] {
			return res, fmt.Errorf("%w: entry_manifest %s@%d#%s missing entry", ErrIncompleteBundle, r.DocID, r.Revision, r.EID)
		}
	}
	for _, r := range b.Links {
		if !availEntries[entryKey{doc: r.DocID, rev: r.Revision, eid: r.SrcEID}] {
			return res, fmt.Errorf("%w: link src %s@%d#%s missing entry", ErrIncompleteBundle, r.DocID, r.Revision, r.SrcEID)
		}
		if !availEntries[entryKey{doc: r.DstDocID, rev: r.DstRevision, eid: r.DstEID}] {
			return res, fmt.Errorf("%w: link dst %s@%d#%s missing entry", ErrIncompleteBundle, r.DstDocID, r.DstRevision, r.DstEID)
		}
	}

	// ---- Phase B: Immutability & Divergence Conflict Detection against Local DB ----

	// 1. M0 sources: same source_id must never carry different bytes.
	if len(b.Sources) > 0 {
		srcIDs := make([]string, len(b.Sources))
		for i, r := range b.Sources {
			srcIDs[i] = r.SourceID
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
			return res, fmt.Errorf("preflight pm_sources: %w", err)
		}
		for rows.Next() {
			var sid string
			var curSHA []byte
			if err := rows.Scan(&sid, &curSHA); err != nil {
				rows.Close()
				return res, fmt.Errorf("preflight scan pm_sources: %w", err)
			}
			if want, ok := inSrcSHA[sid]; ok && !bytes.Equal(curSHA, want) {
				rows.Close()
				return res, fmt.Errorf("%w: pm_sources %s has divergent bytes", ErrSyncConflict, sid)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return res, fmt.Errorf("preflight rows pm_sources: %w", err)
		}
	}

	// 2. M0 projections: same projection_id must match (source_id, parent, byte_start, byte_end, digest, body).
	if len(b.Projections) > 0 {
		projTbl := "pm_projections"
		if hasContentReuse {
			projTbl = "pm_projections_effective"
		}
		pids := make([]string, len(b.Projections))
		for i, r := range b.Projections {
			pids[i] = r.ProjectionID
		}
		rows, err := tx.Query(ctx, `
			SELECT projection_id, source_id, COALESCE(parent_projection_id, ''), byte_start, byte_end, digest, body
			FROM `+projTbl+`
			WHERE scope=$1 AND projection_id = ANY($2)`, scope, pids)
		if err != nil {
			return res, fmt.Errorf("preflight pm_projections: %w", err)
		}
		for rows.Next() {
			var pid, srcID, parentID, body string
			var bStart, bEnd int
			var digest []byte
			if err := rows.Scan(&pid, &srcID, &parentID, &bStart, &bEnd, &digest, &body); err != nil {
				rows.Close()
				return res, fmt.Errorf("preflight scan pm_projections: %w", err)
			}
			want, ok := bundleProjections[pid]
			if !ok {
				continue
			}
			if srcID != want.SourceID || parentID != derefStr(want.ParentID) ||
				bStart != want.ByteStart || bEnd != want.ByteEnd ||
				!bytes.Equal(digest, want.Digest) || body != want.Body {
				rows.Close()
				return res, fmt.Errorf("%w: pm_projections %s diverged across peers", ErrSyncConflict, pid)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return res, fmt.Errorf("preflight rows pm_projections: %w", err)
		}
	}

	// Load existing local sm_threads rows touching any incoming thread_id or session_id.
	localThreadsByID := map[string]localThreadState{}
	if len(b.Threads) > 0 || len(inSessionsMap) > 0 {
		inThreadIDs := make([]string, 0, len(b.Threads))
		for _, r := range b.Threads {
			inThreadIDs = append(inThreadIDs, r.ThreadID)
		}
		inSessList := make([]string, 0, len(inSessionsMap))
		for s := range inSessionsMap {
			inSessList = append(inSessList, s)
		}
		trows, err := tx.Query(ctx, `
			SELECT thread_id, source_id, session_id, workspace, turn_count, artifact_count, updated_at
			FROM sm_threads
			WHERE scope=$1 AND (thread_id = ANY($2) OR session_id = ANY($3))`,
			scope, inThreadIDs, inSessList)
		if err != nil {
			return res, fmt.Errorf("preflight sm_threads: %w", err)
		}
		for trows.Next() {
			var lt localThreadState
			if err := trows.Scan(&lt.ThreadID, &lt.SourceID, &lt.SessionID, &lt.Workspace, &lt.TurnCount, &lt.ArtifactCount, &lt.UpdatedAt); err != nil {
				trows.Close()
				return res, fmt.Errorf("preflight scan sm_threads: %w", err)
			}
			localThreadsByID[lt.ThreadID] = lt
			if lt.SessionID != "" {
				inSessionsMap[lt.SessionID] = struct{}{}
			}
		}
		trows.Close()
		if err := trows.Err(); err != nil {
			return res, fmt.Errorf("preflight rows sm_threads: %w", err)
		}
	}

	// 3. Layer-E artifacts, hyperedges, vis specs/deltas, vis, out, fn_edges, checkpoints.
	localArtIDsBySess := map[string]map[string]bool{}
	availArts := make(map[artKey]bool, len(inArt))
	for ak := range inArt {
		availArts[ak] = true
	}
	availEdges := make(map[edgeKey]bool, len(inEdge))
	for ek := range inEdge {
		availEdges[ek] = true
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
			return res, fmt.Errorf("preflight pm_hg_artifacts: %w", err)
		}
		for rows.Next() {
			var sid, aid, kind, body, pid string
			var step int
			if err := rows.Scan(&sid, &aid, &kind, &step, &body, &pid); err != nil {
				rows.Close()
				return res, fmt.Errorf("preflight scan pm_hg_artifacts: %w", err)
			}
			if localArtIDsBySess[sid] == nil {
				localArtIDsBySess[sid] = map[string]bool{}
			}
			localArtIDsBySess[sid][aid] = true
			availArts[artKey{sess: sid, art: aid}] = true

			if want, ok := inArt[artKey{sess: sid, art: aid}]; ok {
				if kind != want.Kind || step != want.StepIdx || body != want.Body || pid != derefStr(want.ProjectionID) {
					rows.Close()
					return res, fmt.Errorf("%w: pm_hg_artifacts %s/%s diverged across peers", ErrSyncConflict, sid, aid)
				}
			} else if inSessSteps[sessStepKey{sess: sid, step: step}] {
				rows.Close()
				return res, fmt.Errorf("%w: session %s diverged at step %d (local artifact %s absent from incoming step)", ErrSyncConflict, sid, step, aid)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return res, fmt.Errorf("preflight rows pm_hg_artifacts: %w", err)
		}

		// 4. Layer-E hyperedges.
		existingSharedEdges := map[edgeKey]bool{}
		hrows, err := tx.Query(ctx, `
			SELECT session_id, edge_id, step_idx
			FROM pm_hg_hyperedges
			WHERE scope=$1 AND session_id = ANY($2)`, scope, inSessions)
		if err != nil {
			return res, fmt.Errorf("preflight pm_hg_hyperedges: %w", err)
		}
		for hrows.Next() {
			var sid, eid string
			var step int
			if err := hrows.Scan(&sid, &eid, &step); err != nil {
				hrows.Close()
				return res, fmt.Errorf("preflight scan pm_hg_hyperedges: %w", err)
			}
			ek := edgeKey{sess: sid, edge: eid}
			availEdges[ek] = true
			if wantStep, ok := inEdge[ek]; ok {
				if step != wantStep {
					hrows.Close()
					return res, fmt.Errorf("%w: pm_hg_hyperedges %s/%s step mismatch (%d vs %d)", ErrSyncConflict, sid, eid, step, wantStep)
				}
				existingSharedEdges[ek] = true
			} else if wantEdge, ok := inEdgeByStep[sessStepKey{sess: sid, step: step}]; ok && wantEdge != eid {
				hrows.Close()
				return res, fmt.Errorf("%w: session %s diverged at step %d (local edge %s vs incoming %s)", ErrSyncConflict, sid, step, eid, wantEdge)
			}
		}
		hrows.Close()
		if err := hrows.Err(); err != nil {
			return res, fmt.Errorf("preflight rows pm_hg_hyperedges: %w", err)
		}

		// Verify Layer-E internal referential integrity against availEdges / availArts.
		for _, r := range b.HGVis {
			if !availEdges[edgeKey{sess: r.SessionID, edge: r.EdgeID}] {
				return res, fmt.Errorf("%w: hg_vis references missing edge %s/%s", ErrIncompleteBundle, r.SessionID, r.EdgeID)
			}
			if !availArts[artKey{sess: r.SessionID, art: r.ArtifactID}] {
				return res, fmt.Errorf("%w: hg_vis references missing artifact %s/%s", ErrIncompleteBundle, r.SessionID, r.ArtifactID)
			}
		}
		for _, r := range b.HGVisSpecs {
			if !availEdges[edgeKey{sess: r.SessionID, edge: r.EdgeID}] {
				return res, fmt.Errorf("%w: hg_vis_specs references missing edge %s/%s", ErrIncompleteBundle, r.SessionID, r.EdgeID)
			}
			if r.BaseEdgeID != "" && !availEdges[edgeKey{sess: r.SessionID, edge: r.BaseEdgeID}] {
				return res, fmt.Errorf("%w: hg_vis_specs %s/%s references missing base_edge %s", ErrIncompleteBundle, r.SessionID, r.EdgeID, r.BaseEdgeID)
			}
		}
		for _, r := range b.HGVisDeltas {
			if !availEdges[edgeKey{sess: r.SessionID, edge: r.EdgeID}] {
				return res, fmt.Errorf("%w: hg_vis_deltas references missing edge %s/%s", ErrIncompleteBundle, r.SessionID, r.EdgeID)
			}
			if !availArts[artKey{sess: r.SessionID, art: r.ArtifactID}] {
				return res, fmt.Errorf("%w: hg_vis_deltas references missing artifact %s/%s", ErrIncompleteBundle, r.SessionID, r.ArtifactID)
			}
		}
		for _, r := range b.HGOut {
			if !availEdges[edgeKey{sess: r.SessionID, edge: r.EdgeID}] {
				return res, fmt.Errorf("%w: hg_out references missing edge %s/%s", ErrIncompleteBundle, r.SessionID, r.EdgeID)
			}
			if !availArts[artKey{sess: r.SessionID, art: r.ArtifactID}] {
				return res, fmt.Errorf("%w: hg_out references missing artifact %s/%s", ErrIncompleteBundle, r.SessionID, r.ArtifactID)
			}
		}
		for _, r := range b.HGFnEdges {
			if !availArts[artKey{sess: r.SessionID, art: r.CallID}] || !availArts[artKey{sess: r.SessionID, art: r.ReturnID}] {
				return res, fmt.Errorf("%w: hg_fn_edges references missing call/return %s/%s->%s", ErrIncompleteBundle, r.SessionID, r.CallID, r.ReturnID)
			}
		}
		for _, r := range b.HGCheckpoints {
			if !availArts[artKey{sess: r.SessionID, art: r.SummaryArtifactID}] {
				return res, fmt.Errorf("%w: hg_checkpoints %s/%s references missing summary artifact %s", ErrIncompleteBundle, r.SessionID, r.CheckpointID, r.SummaryArtifactID)
			}
			if r.LastMessageRef != "" && !availArts[artKey{sess: r.SessionID, art: r.LastMessageRef}] {
				return res, fmt.Errorf("%w: hg_checkpoints %s/%s references missing last_message_ref %s", ErrIncompleteBundle, r.SessionID, r.CheckpointID, r.LastMessageRef)
			}
			for _, fref := range r.FrontierRefs {
				if fref != "" && !availArts[artKey{sess: r.SessionID, art: fref}] {
					return res, fmt.Errorf("%w: hg_checkpoints %s/%s references missing frontier artifact %s", ErrIncompleteBundle, r.SessionID, r.CheckpointID, fref)
				}
			}
		}

		// Verify vis specs, vis deltas, and legacy pm_hg_vis exact match for any shared existing edges.
		if len(existingSharedEdges) > 0 {
			var hasSpecs, hasDeltas bool
			if err := tx.QueryRow(ctx, `SELECT to_regclass('pm_hg_vis_specs') IS NOT NULL, to_regclass('pm_hg_vis_deltas') IS NOT NULL`).Scan(&hasSpecs, &hasDeltas); err != nil {
				return res, fmt.Errorf("preflight check compact vis tables: %w", err)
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
					return res, fmt.Errorf("preflight pm_hg_vis_specs: %w", err)
				}
				for srows.Next() {
					var r HGVisSpecRow
					if err := srows.Scan(&r.SessionID, &r.EdgeID, &r.BaseEdgeID, &r.IncludeBaseOut); err != nil {
						srows.Close()
						return res, fmt.Errorf("preflight scan pm_hg_vis_specs: %w", err)
					}
					ek := edgeKey{sess: r.SessionID, edge: r.EdgeID}
					if existingSharedEdges[ek] {
						curSpec[ek] = r
					}
				}
				srows.Close()
				if err := srows.Err(); err != nil {
					return res, fmt.Errorf("preflight rows pm_hg_vis_specs: %w", err)
				}
				for ek := range existingSharedEdges {
					aSpec, hasA := curSpec[ek]
					bSpec, hasB := inSpec[ek]
					if hasA != hasB || (hasA && (aSpec.BaseEdgeID != bSpec.BaseEdgeID || aSpec.IncludeBaseOut != bSpec.IncludeBaseOut)) {
						return res, fmt.Errorf("%w: pm_hg_vis_specs %s/%s diverged", ErrSyncConflict, ek.sess, ek.edge)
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
					return res, fmt.Errorf("preflight pm_hg_vis_deltas: %w", err)
				}
				for drows.Next() {
					var sid, eid, aid, op string
					if err := drows.Scan(&sid, &eid, &aid, &op); err != nil {
						drows.Close()
						return res, fmt.Errorf("preflight scan pm_hg_vis_deltas: %w", err)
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
					return res, fmt.Errorf("preflight rows pm_hg_vis_deltas: %w", err)
				}
				for ek := range existingSharedEdges {
					aMap := curDeltaByEdge[ek]
					bMap := inDeltaByEdge[ek]
					if len(aMap) != len(bMap) {
						return res, fmt.Errorf("%w: pm_hg_vis_deltas %s/%s size mismatch (%d vs %d)", ErrSyncConflict, ek.sess, ek.edge, len(aMap), len(bMap))
					}
					for aid, op := range aMap {
						if bMap[aid] != op {
							return res, fmt.Errorf("%w: pm_hg_vis_deltas %s/%s/%s diverged", ErrSyncConflict, ek.sess, ek.edge, aid)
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
				return res, fmt.Errorf("preflight pm_hg_vis: %w", err)
			}
			for vrows.Next() {
				var sid, eid, aid string
				if err := vrows.Scan(&sid, &eid, &aid); err != nil {
					vrows.Close()
					return res, fmt.Errorf("preflight scan pm_hg_vis: %w", err)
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
				return res, fmt.Errorf("preflight rows pm_hg_vis: %w", err)
			}
			for ek := range existingSharedEdges {
				aSet := curVis[ek]
				bSet := inVis[ek]
				if len(aSet) != len(bSet) {
					return res, fmt.Errorf("%w: pm_hg_vis %s/%s set mismatch (%d vs %d)", ErrSyncConflict, ek.sess, ek.edge, len(aSet), len(bSet))
				}
				for aid := range aSet {
					if !bSet[aid] {
						return res, fmt.Errorf("%w: pm_hg_vis %s/%s diverged on artifact %s", ErrSyncConflict, ek.sess, ek.edge, aid)
					}
				}
			}

			// Verify pm_hg_out exact set match for edges present on both peers.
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
				return res, fmt.Errorf("preflight pm_hg_out: %w", err)
			}
			for orows.Next() {
				var sid, eid, aid string
				if err := orows.Scan(&sid, &eid, &aid); err != nil {
					orows.Close()
					return res, fmt.Errorf("preflight scan pm_hg_out: %w", err)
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
				return res, fmt.Errorf("preflight rows pm_hg_out: %w", err)
			}
			for ek := range existingSharedEdges {
				aSet := curOut[ek]
				bSet := inOut[ek]
				if len(aSet) != len(bSet) {
					return res, fmt.Errorf("%w: pm_hg_out %s/%s set mismatch (%d vs %d)", ErrSyncConflict, ek.sess, ek.edge, len(aSet), len(bSet))
				}
				for aid := range aSet {
					if !bSet[aid] {
						return res, fmt.Errorf("%w: pm_hg_out %s/%s diverged on artifact %s", ErrSyncConflict, ek.sess, ek.edge, aid)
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
				return res, fmt.Errorf("preflight pm_hg_checkpoints: %w", err)
			}
			for crows.Next() {
				var sid, cid, sumArt, lastRef string
				var rev int
				var sumSHA, covSHA []byte
				if err := crows.Scan(&sid, &cid, &rev, &sumArt, &sumSHA, &covSHA, &lastRef); err != nil {
					crows.Close()
					return res, fmt.Errorf("preflight scan pm_hg_checkpoints: %w", err)
				}
				if want, ok := inCP[cpKey{sess: sid, id: cid}]; ok {
					if rev != want.Revision || sumArt != want.SummaryArtifactID || lastRef != want.LastMessageRef ||
						!bytes.Equal(sumSHA, want.SummarySHA256) || !bytes.Equal(covSHA, want.CoveredSubgraphHash) {
						crows.Close()
						return res, fmt.Errorf("%w: pm_hg_checkpoints %s/%s diverged", ErrSyncConflict, sid, cid)
					}
				}
			}
			crows.Close()
			if err := crows.Err(); err != nil {
				return res, fmt.Errorf("preflight rows pm_hg_checkpoints: %w", err)
			}
		}
	}

	// 5. Layer-D entries: same (doc_id, revision, eid) must never carry divergent body or status.
	if len(b.Entries) > 0 {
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
			return res, fmt.Errorf("preflight pm_entries: %w", err)
		}
		for erows.Next() {
			var doc, eid, body, status string
			var rev int
			if err := erows.Scan(&doc, &rev, &eid, &body, &status); err != nil {
				erows.Close()
				return res, fmt.Errorf("preflight scan pm_entries: %w", err)
			}
			if want, ok := inEntry[entryKey{doc: doc, rev: rev, eid: eid}]; ok {
				if body != want.Body || status != want.Status {
					erows.Close()
					return res, fmt.Errorf("%w: pm_entries %s@%d#%s diverged across peers", ErrSyncConflict, doc, rev, eid)
				}
			}
		}
		erows.Close()
		if err := erows.Err(); err != nil {
			return res, fmt.Errorf("preflight rows pm_entries: %w", err)
		}
	}

	// ---- Phase C: Coherent Thread Head Planning (Same-Session Fast-Forward / No-Regression) ----
	for _, r := range b.Threads {
		lt, exists := localThreadsByID[r.ThreadID]
		if !exists {
			if r.SessionID != "" {
				_, _, unionLen := compareArtSets(localArtIDsBySess[r.SessionID], bundleArtIDsBySess[r.SessionID])
				if unionLen != r.ArtifactCount {
					return res, fmt.Errorf("%w: new thread %s session %s merged artifacts=%d != head artifact_count=%d",
						ErrSyncConflict, r.ThreadID, r.SessionID, unionLen, r.ArtifactCount)
				}
			}
			res.threadActions[r.ThreadID] = threadActionInsert
			continue
		}

		// Same Layer-E session: artifacts are append-only, so head MUST agree with the
		// merged artifact set regardless of clock skew (mtime ties / earlier long / newer short).
		if r.SessionID != "" && lt.SessionID == r.SessionID {
			localSet := localArtIDsBySess[r.SessionID]
			bundleSet := bundleArtIDsBySess[r.SessionID]
			if len(localSet) != lt.ArtifactCount {
				return res, fmt.Errorf("%w: local thread %s session %s metadata artifact_count=%d != persisted %d",
					ErrSyncConflict, lt.ThreadID, lt.SessionID, lt.ArtifactCount, len(localSet))
			}
			if store.NormalizeWorkspacePath(lt.Workspace) != store.NormalizeWorkspacePath(r.Workspace) {
				return res, fmt.Errorf("%w: thread %s session %s workspace diverged (%q vs %q)",
					ErrSyncConflict, r.ThreadID, r.SessionID, lt.Workspace, r.Workspace)
			}
			localSubBundle, bundleSubLocal, unionLen := compareArtSets(localSet, bundleSet)
			switch {
			case localSubBundle && bundleSubLocal:
				// Identical artifact set in the same session.
				if lt.SourceID != r.SourceID || lt.TurnCount != r.TurnCount || lt.ArtifactCount != r.ArtifactCount {
					return res, fmt.Errorf("%w: thread %s session %s same artifact set (%d) with conflicting head (%s vs %s)",
						ErrSyncConflict, r.ThreadID, r.SessionID, len(localSet), lt.SourceID, r.SourceID)
				}
				res.threadActions[r.ThreadID] = threadActionKeepLocal

			case localSubBundle && !bundleSubLocal:
				// Verifiable linear fast-forward: incoming strictly extends local in the same session.
				if unionLen != r.ArtifactCount || r.TurnCount < lt.TurnCount {
					return res, fmt.Errorf("%w: thread %s session %s non-monotonic fast-forward (local turns=%d arts=%d vs incoming turns=%d arts=%d union=%d)",
						ErrSyncConflict, r.ThreadID, r.SessionID, lt.TurnCount, lt.ArtifactCount, r.TurnCount, r.ArtifactCount, unionLen)
				}
				res.threadActions[r.ThreadID] = threadActionFastForward

			case bundleSubLocal && !localSubBundle:
				// Incoming is a strict prefix of local in the same session: NEVER regress head backward!
				if lt.TurnCount < r.TurnCount || unionLen != lt.ArtifactCount {
					return res, fmt.Errorf("%w: thread %s session %s conflicting shorter prefix metadata (local turns=%d arts=%d vs incoming turns=%d arts=%d)",
						ErrSyncConflict, r.ThreadID, r.SessionID, lt.TurnCount, lt.ArtifactCount, r.TurnCount, r.ArtifactCount)
				}
				res.threadActions[r.ThreadID] = threadActionKeepLocal

			default:
				// Incomparable artifact sets under the same session_id would mix two branches.
				return res, fmt.Errorf("%w: thread %s session %s incomparable artifact sets (local=%d incoming=%d union=%d)",
					ErrSyncConflict, r.ThreadID, r.SessionID, len(localSet), len(bundleSet), unionLen)
			}
			continue
		}

		// Disjoint Layer-E sessions (e.g., real rewind creating a new generation session, or
		// full rewrite / workspace reassignment): preserve LWW by updated_at and verify post-merge
		// artifact count matches the selected session's head.
		if r.UpdatedAt.After(lt.UpdatedAt) {
			if r.SessionID != "" {
				_, _, unionLen := compareArtSets(localArtIDsBySess[r.SessionID], bundleArtIDsBySess[r.SessionID])
				if unionLen != r.ArtifactCount {
					return res, fmt.Errorf("%w: thread %s switch to session %s merged artifacts=%d != head artifact_count=%d",
						ErrSyncConflict, r.ThreadID, r.SessionID, unionLen, r.ArtifactCount)
				}
			}
			res.threadActions[r.ThreadID] = threadActionUpdate
		} else {
			res.threadActions[r.ThreadID] = threadActionKeepLocal
		}
	}

	// Ensure no retained local thread head has its active session silently mutated by incoming artifacts.
	for tid, lt := range localThreadsByID {
		act, hasAct := res.threadActions[tid]
		if hasAct && (act == threadActionUpdate || act == threadActionFastForward) {
			continue
		}
		if lt.SessionID == "" || len(bundleArtIDsBySess[lt.SessionID]) == 0 {
			continue
		}
		_, _, unionLen := compareArtSets(localArtIDsBySess[lt.SessionID], bundleArtIDsBySess[lt.SessionID])
		if unionLen != lt.ArtifactCount {
			return res, fmt.Errorf("%w: bundle would mutate retained thread %s active session %s artifacts (%d -> %d) without advancing head",
				ErrSyncConflict, tid, lt.SessionID, lt.ArtifactCount, unionLen)
		}
	}

	return res, nil
}
