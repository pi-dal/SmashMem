package store

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"hash"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/jackc/pgx/v5"
)

// SessionStageProfile records microsecond stage timings of one session verification pass.
type SessionStageProfile struct {
	HeaderUs       int64
	ArtStatsUs     int64
	BackingStampUs int64
	ColdVerifyUs   int64
	HeadCiteUs     int64
	CitedClosureUs int64
	WarmHit        bool
}

// LastSessionStageProfile returns the stage breakdown of the most recent verifyThreadSessionTx call on this Store.
func (s *Store) LastSessionStageProfile() SessionStageProfile {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastSessProf
}

const (
	maxSessionVisCacheEntries   = 512
	targetedClosureMaxSeedCount = 64
)

var (
	binFmt3 = pgx.QueryResultFormats{
		pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
	}
	binFmt5ArtCold = pgx.QueryResultFormats{
		pgx.TextFormatCode, pgx.TextFormatCode,
		pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
	}
	binFmt12ChunkRefs = pgx.QueryResultFormats{
		pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
		pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
		pgx.BinaryFormatCode,
		pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
	}
)

// exactTupleMVCC captures the exact 14-byte physical PostgreSQL MVCC tuple coordinates
// (xmin, cmin, ctid) of one heap tuple. Because every row is verified 1-to-1 by exact
// struct equality (NEVER via BIT_XOR or non-exact aggregate hashes), it is provably free
// of hash collisions, even-multiplicity cancellation, and same-transaction multi-update aliasing.
type exactTupleMVCC struct {
	block  uint32
	offset uint16
	pad    uint16
	cmin   uint32
	xmin   uint32
}

func decodeExactTupleMVCC(xb, cb, tb []byte) (exactTupleMVCC, bool) {
	if len(xb) != 4 || len(cb) != 4 || len(tb) != 6 {
		return exactTupleMVCC{}, false
	}
	return exactTupleMVCC{
		block:  binary.BigEndian.Uint32(tb[0:4]),
		offset: binary.BigEndian.Uint16(tb[4:6]),
		cmin:   binary.BigEndian.Uint32(cb[0:4]),
		xmin:   binary.BigEndian.Uint32(xb[0:4]),
	}, true
}

func decodeInt32BE(b []byte) (int32, bool) {
	if len(b) != 4 {
		return 0, false
	}
	return int32(binary.BigEndian.Uint32(b)), true
}

func lessTupleCTID(a, b exactTupleMVCC) bool {
	if a.block != b.block {
		return a.block < b.block
	}
	return a.offset < b.offset
}

func sortTupleSliceByCTID(s []exactTupleMVCC) {
	sort.Slice(s, func(i, j int) bool { return lessTupleCTID(s[i], s[j]) })
}

// matchExactTupleSetBinaryRows verifies an exact 1-to-1 bijection between the live MVCC
// binary wire columns (xmin, cmin, ctid) in rows.RawValues() and the strictly CTID-sorted
// slice expected, with ZERO per-row heap allocations in both PostgreSQL and Go.
func matchExactTupleSetBinaryRows(rows pgx.Rows, expected []exactTupleMVCC) (bool, error) {
	defer rows.Close()
	n := len(expected)
	if n == 0 {
		hasAny := rows.Next()
		rows.Close()
		return !hasAny && rows.Err() == nil, rows.Err()
	}

	matched := true
	cyclic := true
	startIdx := 0
	count := 0
	var seenBits []uint64

	markSeen := func(idx int) bool {
		w := idx >> 6
		bit := uint64(1) << (uint(idx) & 63)
		if (seenBits[w] & bit) != 0 {
			return false
		}
		seenBits[w] |= bit
		return true
	}

	findExact := func(t exactTupleMVCC) int {
		pos := sort.Search(n, func(i int) bool {
			if expected[i].block != t.block {
				return expected[i].block >= t.block
			}
			return expected[i].offset >= t.offset
		})
		if pos < n && expected[pos] == t {
			return pos
		}
		return -1
	}

	for rows.Next() {
		if !matched {
			continue
		}
		if count >= n {
			matched = false
			continue
		}
		rv := rows.RawValues()
		if len(rv) < 3 {
			matched = false
			continue
		}
		tup, ok := decodeExactTupleMVCC(rv[0], rv[1], rv[2])
		if !ok {
			matched = false
			continue
		}
		if count == 0 {
			if expected[0] == tup {
				startIdx = 0
			} else {
				idx := findExact(tup)
				if idx < 0 {
					matched = false
					continue
				}
				startIdx = idx
			}
			count = 1
			continue
		}
		if cyclic {
			wantIdx := startIdx + count
			if wantIdx >= n {
				wantIdx -= n
			}
			if expected[wantIdx] == tup {
				count++
				continue
			}
			cyclic = false
			seenBits = make([]uint64, (n+63)>>6)
			for j := 0; j < count; j++ {
				prevIdx := startIdx + j
				if prevIdx >= n {
					prevIdx -= n
				}
				markSeen(prevIdx)
			}
		}
		idx := findExact(tup)
		if idx < 0 || !markSeen(idx) {
			matched = false
			continue
		}
		count++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	return matched && count == n, nil
}

type exactSourceProof struct {
	sourceID    string
	storageMode string
	bodyBytes   int
	bodyIsNull  bool
	hasBodySHA  bool
	bodySHA     [32]byte
	tuple       exactTupleMVCC
}

type exactChunkRefProof struct {
	sourceOrd int32
	chunkIdx  int32
	byteStart int32
	byteEnd   int32
	cByteLen  int32
	chunkSHA  [32]byte
	rTuple    exactTupleMVCC
	hasChunk  bool
	cTuple    exactTupleMVCC
}

// exactSessionMVCCProof binds an intermediate SHA-256 Visible_T proof for a session
// to the exact 1-to-1 physical MVCC tuple sets (xmin, cmin, ctid) of every row in
// pm_hg_artifacts, pm_sources, pm_projections, pm_source_chunk_refs, and pm_source_chunks.
//
// Zero aggregate hashes or BIT_XOR fingerprints are used. It NEVER caches a final allow
// decision, has no TTL, checks pm_sources.withdrawn live in tx, and evaluates Layer-D
// W^up_T citing entries & closures 100% live in tx on every call.
type exactSessionMVCCProof struct {
	stats          sessionArtifactStats
	artTuples      []exactTupleMVCC
	sourceIDs      []string
	ancestorIDs    []string
	sources        []exactSourceProof
	projTuples     []exactTupleMVCC
	hasChunkSchema bool
	hasChunkedSrc  bool
	chunkRefs      []exactChunkRefProof
}

type sessionVisCacheKey struct {
	scope     string
	sessionID string
}

type sessionVisCache struct {
	mu      sync.RWMutex
	entries map[sessionVisCacheKey]*exactSessionMVCCProof
}

func newSessionVisCache() *sessionVisCache {
	return &sessionVisCache{
		entries: make(map[sessionVisCacheKey]*exactSessionMVCCProof, 64),
	}
}

func (c *sessionVisCache) get(scope, sessionID string) (*exactSessionMVCCProof, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.RLock()
	v, ok := c.entries[sessionVisCacheKey{scope: scope, sessionID: sessionID}]
	c.mu.RUnlock()
	return v, ok
}

func (c *sessionVisCache) set(scope, sessionID string, p *exactSessionMVCCProof) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if len(c.entries) >= maxSessionVisCacheEntries {
		c.entries = make(map[sessionVisCacheKey]*exactSessionMVCCProof, 64)
	}
	c.entries[sessionVisCacheKey{scope: scope, sessionID: sessionID}] = p
	c.mu.Unlock()
}

type chunkRefMeta struct {
	idx       int
	sha       []byte
	byteStart int
	byteEnd   int
	rXmin     string
	rCmin     string
	rCtid     string
	cByteLen  int
	cXmin     string
	cCmin     string
	cCtid     string
}

func writeChunkRefStamp(h hash.Hash, rm chunkRefMeta) {
	var buf [128]byte
	b := buf[:0]
	b = strconv.AppendInt(b, int64(rm.idx), 10)
	b = append(b, ':')
	b = strconv.AppendInt(b, int64(rm.byteStart), 10)
	b = append(b, ':')
	b = strconv.AppendInt(b, int64(rm.byteEnd), 10)
	b = append(b, ':')
	_, _ = h.Write(b)
	var shaHex [64]byte
	n := hex.Encode(shaHex[:], rm.sha)
	_, _ = h.Write(shaHex[:n])
	b = buf[:0]
	b = append(b, ':')
	b = append(b, rm.rXmin...)
	b = append(b, ':')
	b = append(b, rm.rCmin...)
	b = append(b, ':')
	b = append(b, rm.rCtid...)
	b = append(b, ':')
	b = append(b, rm.cXmin...)
	b = append(b, ':')
	b = append(b, rm.cCmin...)
	b = append(b, ':')
	b = append(b, rm.cCtid...)
	b = append(b, '|')
	_, _ = h.Write(b)
}

func (s *Store) beginReadOnlySnapshot(ctx context.Context) (pgx.Tx, error) {
	return s.db.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
}

const liveHeadCitingEntriesSQL = `
	WITH fallback_heads AS MATERIALIZED (
		SELECT d.doc_id, d.head_revision
		FROM pm_documents d
		WHERE d.scope = $1
		  AND NOT EXISTS (
		      SELECT 1 FROM pm_entry_manifest x
		      WHERE x.scope = d.scope AND x.doc_id = d.doc_id AND x.revision = d.head_revision
		  )
	),
	colliding_real_sources AS MATERIALIZED (
		SELECT sc.source_id
		FROM pm_sources sc
		WHERE sc.scope = $1
		  AND EXISTS (
		      SELECT 1 FROM pm_hg_artifacts ax
		      WHERE ax.scope = sc.scope AND ax.session_id = $4 AND ax.projection_id = sc.source_id
		  )
	)
	SELECT DISTINCT doc_id, revision, eid FROM (
		SELECT e.doc_id, e.revision, e.eid
		FROM pm_documents d
		JOIN pm_entries e ON e.scope = d.scope AND e.doc_id = d.doc_id AND e.revision = d.head_revision AND e.status = 'active'
		JOIN pm_entry_manifest em ON em.scope = e.scope AND em.doc_id = e.doc_id AND em.revision = e.revision AND em.eid = e.eid
		JOIN pm_projections p ON p.scope = em.scope AND p.projection_id = em.projection_id
		WHERE d.scope = $1
		  AND (
		      p.source_id = ANY($2)
		      OR p.projection_id = ANY($2)
		      OR p.source_id = ANY($3)
		      OR p.source_id IN (SELECT source_id FROM colliding_real_sources)
		      OR (
		          NOT EXISTS (SELECT 1 FROM pm_sources s0 WHERE s0.scope = p.scope AND s0.source_id = p.source_id)
		          AND EXISTS (SELECT 1 FROM pm_hg_artifacts ax WHERE ax.scope = p.scope AND ax.session_id = $4 AND ax.projection_id = p.source_id)
		      )
		  )
		UNION ALL
		SELECT e.doc_id, e.revision, e.eid
		FROM fallback_heads fh
		JOIN pm_entries e ON e.scope = $1 AND e.doc_id = fh.doc_id AND e.revision = fh.head_revision AND e.status = 'active'
		JOIN pm_manifest dm ON dm.scope = e.scope AND dm.doc_id = e.doc_id AND dm.revision = e.revision
		JOIN pm_projections p ON p.scope = dm.scope AND p.projection_id = dm.projection_id
		WHERE p.source_id = ANY($2)
		   OR p.projection_id = ANY($2)
		   OR p.source_id = ANY($3)
		   OR p.source_id IN (SELECT source_id FROM colliding_real_sources)
		   OR (
		       NOT EXISTS (SELECT 1 FROM pm_sources s0 WHERE s0.scope = p.scope AND s0.source_id = p.source_id)
		       AND EXISTS (SELECT 1 FROM pm_hg_artifacts ax WHERE ax.scope = p.scope AND ax.session_id = $4 AND ax.projection_id = p.source_id)
		   )
	) u`

func (s *Store) verifyLiveSessionWUpTx(ctx context.Context, tx pgx.Tx, sessionID string, sourceIDs, ancestorIDs []string, prof *SessionStageProfile) error {
	if len(sourceIDs) == 0 {
		return nil
	}
	if ancestorIDs == nil {
		ancestorIDs = []string{}
	}
	th := time.Now()
	citeRows, err := tx.Query(ctx, liveHeadCitingEntriesSQL, s.scope, sourceIDs, ancestorIDs, sessionID)
	if err != nil {
		return err
	}
	var citedSet map[pgstore.Anchor]struct{}
	var ca pgstore.Anchor
	_, err = pgx.ForEachRow(citeRows, []any{&ca.Doc, &ca.Revision, &ca.EID}, func() error {
		if citedSet == nil {
			citedSet = make(map[pgstore.Anchor]struct{}, 8)
		}
		citedSet[ca] = struct{}{}
		return nil
	})
	if prof != nil {
		prof.HeadCiteUs = time.Since(th).Microseconds()
	}
	if err != nil {
		return err
	}
	if len(citedSet) == 0 {
		return nil
	}
	tcc := time.Now()
	healthyMap, err := s.verifyCitedClosuresTx(ctx, tx, citedSet)
	if prof != nil {
		prof.CitedClosureUs = time.Since(tcc).Microseconds()
	}
	if err != nil {
		return err
	}
	for a := range citedSet {
		if !healthyMap[a] {
			return ErrThreadWithheld
		}
	}
	return nil
}

// verifyThreadSessionTx reads sm_threads and verifies complete session admission
// (header + sm_thread_sources non-withdrawal + Visible_T across all artifacts &
// ancestor chains + Layer-D W^up_T citing closures) inside the caller's single
// REPEATABLE READ READ ONLY snapshot tx.
func (s *Store) verifyThreadSessionTx(ctx context.Context, tx pgx.Tx, threadID string, hasReuse bool) (Thread, sessionArtifactStats, error) {
	var prof SessionStageProfile
	defer func() {
		s.mu.Lock()
		s.lastSessProf = prof
		s.mu.Unlock()
	}()
	t0 := time.Now()
	var t Thread
	var meta []byte
	var prefixWithdrawn bool
	err := tx.QueryRow(ctx, `
		SELECT t.thread_id, t.source_kind, t.source_id, t.session_id, t.title, t.workspace, t.source_path,
			t.turn_count, t.artifact_count, t.favorite, t.started_at, t.updated_at, t.imported_at, t.metadata,
			EXISTS (
				SELECT 1 FROM sm_thread_sources ts
				LEFT JOIN pm_sources ws ON ws.scope = ts.scope AND ws.source_id = ts.source_id
				WHERE ts.scope = t.scope AND ts.thread_id = t.thread_id AND ts.session_id = t.session_id
				  AND (ws.source_id IS NULL OR ws.withdrawn)
			) AS prefix_withdrawn
		FROM sm_threads t
		WHERE t.scope = $1 AND t.thread_id = $2
		  AND EXISTS (
		      SELECT 1 FROM pm_sources s
		      WHERE s.scope = t.scope AND s.source_id = t.source_id AND NOT s.withdrawn
		  )`, s.scope, threadID).Scan(
		&t.ThreadID, &t.SourceKind, &t.SourceID, &t.SessionID, &t.Title, &t.Workspace,
		&t.SourcePath, &t.TurnCount, &t.ArtifactCount, &t.Favorite, &t.StartedAt, &t.UpdatedAt, &t.ImportedAt,
		&meta, &prefixWithdrawn,
	)
	prof.HeaderUs = time.Since(t0).Microseconds()
	if err != nil {
		return Thread{}, sessionArtifactStats{}, err
	}
	if prefixWithdrawn {
		return Thread{}, sessionArtifactStats{}, ErrThreadWithheld
	}
	_ = json.Unmarshal(meta, &t.Metadata)
	t.Title = CleanInlineSkillTitle(t.Title)

	if proof, ok := s.sessVisCache.get(s.scope, t.SessionID); ok {
		hit, stats, err := s.verifyWarmSessionExactTx(ctx, tx, t.SessionID, proof, &prof)
		if err != nil {
			return Thread{}, sessionArtifactStats{}, err
		}
		if hit {
			prof.WarmHit = true
			return t, stats, nil
		}
	}

	stats, err := s.coldVerifySessionTx(ctx, tx, t.SessionID, hasReuse, &prof)
	if err != nil {
		return Thread{}, sessionArtifactStats{}, err
	}
	return t, stats, nil
}

func (s *Store) verifyWarmSessionExactTx(
	ctx context.Context,
	tx pgx.Tx,
	sessionID string,
	proof *exactSessionMVCCProof,
	prof *SessionStageProfile,
) (bool, sessionArtifactStats, error) {
	curHasChunk, err := s.hasSourceChunkSchemaCached(ctx, tx)
	if err != nil {
		return false, sessionArtifactStats{}, err
	}
	if curHasChunk != proof.hasChunkSchema {
		return false, sessionArtifactStats{}, nil
	}
	if proof.stats.totalSteps == 0 {
		ta := time.Now()
		var hasAny bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pm_hg_artifacts WHERE scope = $1 AND session_id = $2)`, s.scope, sessionID).Scan(&hasAny); err != nil {
			return false, sessionArtifactStats{}, err
		}
		if prof != nil {
			prof.ArtStatsUs = time.Since(ta).Microseconds()
		}
		if hasAny {
			return false, sessionArtifactStats{}, nil
		}
		return true, proof.stats, nil
	}

	// 1. Verify every pm_hg_artifacts row 1-to-1 using zero-alloc binary RawValues (xmin, cmin, ctid).
	ta := time.Now()
	artRows, err := tx.Query(ctx, `
		SELECT xmin, cmin, ctid
		FROM pm_hg_artifacts
		WHERE scope = $1 AND session_id = $2`, binFmt3, s.scope, sessionID)
	if err != nil {
		return false, sessionArtifactStats{}, err
	}
	artOK, err := matchExactTupleSetBinaryRows(artRows, proof.artTuples)
	if prof != nil {
		prof.ArtStatsUs = time.Since(ta).Microseconds()
	}
	if err != nil || !artOK {
		return false, sessionArtifactStats{}, err
	}

	// 2. Verify every pm_sources row 1-to-1 + live withdrawn flag.
	tb := time.Now()
	binSrcFmt := pgx.QueryResultFormats{
		pgx.TextFormatCode, pgx.BinaryFormatCode, pgx.TextFormatCode,
		pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
		pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
	}
	var srcRows pgx.Rows
	if proof.hasChunkSchema {
		srcRows, err = tx.Query(ctx, `
			SELECT source_id, withdrawn, COALESCE(storage_mode, 'inline'),
			       COALESCE(body_bytes, -1), (body IS NULL), COALESCE(body_sha256, ''::bytea),
			       xmin, cmin, ctid
			FROM pm_sources
			WHERE scope = $1 AND source_id = ANY($2)
			ORDER BY source_id ASC`, binSrcFmt, s.scope, proof.sourceIDs)
	} else {
		srcRows, err = tx.Query(ctx, `
			SELECT source_id, withdrawn, 'inline'::text,
			       -1::int, (body IS NULL), ''::bytea,
			       xmin, cmin, ctid
			FROM pm_sources
			WHERE scope = $1 AND source_id = ANY($2)
			ORDER BY source_id ASC`, binSrcFmt, s.scope, proof.sourceIDs)
	}
	if err != nil {
		return false, sessionArtifactStats{}, err
	}
	srcOK := true
	anyWithdrawn := false
	srcIdx := 0
	for srcRows.Next() {
		rv := srcRows.RawValues()
		if len(rv) < 9 {
			srcOK = false
			continue
		}
		if len(rv[1]) == 1 && rv[1][0] != 0 {
			anyWithdrawn = true
		}
		if !srcOK {
			continue
		}
		if srcIdx >= len(proof.sources) {
			srcOK = false
			continue
		}
		exp := proof.sources[srcIdx]
		srcIdx++
		bBytes, okB := decodeInt32BE(rv[3])
		bNull := len(rv[4]) == 1 && rv[4][0] != 0
		tup, okT := decodeExactTupleMVCC(rv[6], rv[7], rv[8])
		if !okB || !okT || string(rv[0]) != exp.sourceID || string(rv[2]) != exp.storageMode || int(bBytes) != exp.bodyBytes || bNull != exp.bodyIsNull || tup != exp.tuple {
			srcOK = false
			continue
		}
		if exp.hasBodySHA {
			if len(rv[5]) != 32 {
				srcOK = false
				continue
			}
			var gotSHA [32]byte
			copy(gotSHA[:], rv[5])
			if gotSHA != exp.bodySHA {
				srcOK = false
				continue
			}
		} else if len(rv[5]) != 0 {
			srcOK = false
			continue
		}
	}
	srcRows.Close()
	if err := srcRows.Err(); err != nil {
		return false, sessionArtifactStats{}, err
	}
	if srcIdx != len(proof.sources) {
		srcOK = false
	}

	// 3. Verify every pm_projections row 1-to-1 using zero-alloc binary RawValues (xmin, cmin, ctid).
	projRows, err := tx.Query(ctx, `
		SELECT xmin, cmin, ctid
		FROM pm_projections
		WHERE scope = $1 AND source_id = ANY($2)`, binFmt3, s.scope, proof.sourceIDs)
	if err != nil {
		return false, sessionArtifactStats{}, err
	}
	projOK, err := matchExactTupleSetBinaryRows(projRows, proof.projTuples)
	if err != nil {
		return false, sessionArtifactStats{}, err
	}
	if projOK && anyWithdrawn {
		if prof != nil {
			prof.BackingStampUs = time.Since(tb).Microseconds()
		}
		return false, sessionArtifactStats{}, ErrThreadWithheld
	}
	if !srcOK || !projOK || anyWithdrawn {
		if prof != nil {
			prof.BackingStampUs = time.Since(tb).Microseconds()
		}
		return false, sessionArtifactStats{}, nil
	}

	// 4. Verify every pm_source_chunk_refs + pm_source_chunks row 1-to-1 (zero-alloc binary RawValues).
	if proof.hasChunkSchema && proof.hasChunkedSrc {
		cRows, err := tx.Query(ctx, `
			SELECT u.ord::int4, r.chunk_idx::int4, r.byte_start::int4, r.byte_end::int4, r.chunk_sha256,
			       r.xmin, r.cmin, r.ctid,
			       COALESCE(c.byte_length, -1)::int4,
			       c.xmin, c.cmin, c.ctid
			FROM unnest($2::text[]) WITH ORDINALITY AS u(sid, ord)
			JOIN pm_source_chunk_refs r ON r.scope = $1 AND r.source_id = u.sid
			LEFT JOIN pm_source_chunks c ON c.scope = r.scope AND c.chunk_sha256 = r.chunk_sha256
			ORDER BY u.ord ASC, r.chunk_idx ASC`, binFmt12ChunkRefs, s.scope, proof.sourceIDs)
		if err != nil {
			return false, sessionArtifactStats{}, err
		}
		chunksOK := true
		cIdx := 0
		for cRows.Next() {
			if !chunksOK {
				continue
			}
			if cIdx >= len(proof.chunkRefs) {
				chunksOK = false
				continue
			}
			rv := cRows.RawValues()
			if len(rv) < 12 {
				chunksOK = false
				continue
			}
			exp := proof.chunkRefs[cIdx]
			cIdx++
			ord, ok0 := decodeInt32BE(rv[0])
			chunkIdx, ok1 := decodeInt32BE(rv[1])
			bStart, ok2 := decodeInt32BE(rv[2])
			bEnd, ok3 := decodeInt32BE(rv[3])
			cByteLen, ok4 := decodeInt32BE(rv[8])
			rTup, okR := decodeExactTupleMVCC(rv[5], rv[6], rv[7])
			if !ok0 || !ok1 || !ok2 || !ok3 || !ok4 || !okR ||
				ord != exp.sourceOrd || chunkIdx != exp.chunkIdx || bStart != exp.byteStart || bEnd != exp.byteEnd ||
				cByteLen != exp.cByteLen || rTup != exp.rTuple || len(rv[4]) != 32 {
				chunksOK = false
				continue
			}
			var gotSHA [32]byte
			copy(gotSHA[:], rv[4])
			if gotSHA != exp.chunkSHA {
				chunksOK = false
				continue
			}
			if exp.hasChunk {
				cTup, okC := decodeExactTupleMVCC(rv[9], rv[10], rv[11])
				if !okC || cTup != exp.cTuple {
					chunksOK = false
					continue
				}
			} else if rv[9] != nil || rv[10] != nil || rv[11] != nil {
				chunksOK = false
				continue
			}
		}
		cRows.Close()
		if err := cRows.Err(); err != nil {
			return false, sessionArtifactStats{}, err
		}
		if cIdx != len(proof.chunkRefs) || !chunksOK {
			if prof != nil {
				prof.BackingStampUs = time.Since(tb).Microseconds()
			}
			return false, sessionArtifactStats{}, nil
		}
	}
	if prof != nil {
		prof.BackingStampUs = time.Since(tb).Microseconds()
	}

	// 5. Evaluate live Layer-D W^up_T citing entries & closures inside tx.
	if err := s.verifyLiveSessionWUpTx(ctx, tx, sessionID, proof.sourceIDs, proof.ancestorIDs, prof); err != nil {
		return false, sessionArtifactStats{}, err
	}
	return true, proof.stats, nil
}

func (s *Store) coldVerifySessionTx(
	ctx context.Context,
	tx pgx.Tx,
	sessionID string,
	hasReuse bool,
	prof *SessionStageProfile,
) (sessionArtifactStats, error) {
	tc := time.Now()

	// 1. Single scan of pm_hg_artifacts collecting exact counts, deduplicated projection IDs,
	// and exact per-row MVCC tuples via zero-alloc binary RawValues.
	arows, err := tx.Query(ctx, `
		SELECT kind, COALESCE(projection_id, ''), xmin, cmin, ctid
		FROM pm_hg_artifacts
		WHERE scope = $1 AND session_id = $2`, binFmt5ArtCold, s.scope, sessionID)
	if err != nil {
		return sessionArtifactStats{}, err
	}
	var stats sessionArtifactStats
	var artTuples []exactTupleMVCC
	seenDirectPID := make(map[string]struct{}, 1024)
	directPIDs := make([]string, 0, 1024)
	for arows.Next() {
		rv := arows.RawValues()
		if len(rv) < 5 {
			continue
		}
		stats.totalSteps++
		if string(rv[0]) == "tool_call" || string(rv[0]) == "tool_return" {
			stats.toolCount++
		} else {
			stats.msgCount++
		}
		if len(rv[1]) == 0 {
			stats.emptyProjCount++
		} else if stats.emptyProjCount == 0 {
			if _, dup := seenDirectPID[string(rv[1])]; !dup {
				pid := string(rv[1])
				seenDirectPID[pid] = struct{}{}
				directPIDs = append(directPIDs, pid)
			}
		}
		if tup, ok := decodeExactTupleMVCC(rv[2], rv[3], rv[4]); ok {
			artTuples = append(artTuples, tup)
		}
	}
	arows.Close()
	if err := arows.Err(); err != nil {
		return sessionArtifactStats{}, err
	}
	if stats.emptyProjCount > 0 {
		return sessionArtifactStats{}, ErrThreadWithheld
	}
	sortTupleSliceByCTID(artTuples)

	hasChunkSchema, err := s.hasSourceChunkSchemaCached(ctx, tx)
	if err != nil {
		return sessionArtifactStats{}, err
	}

	if stats.totalSteps == 0 {
		s.sessVisCache.set(s.scope, sessionID, &exactSessionMVCCProof{
			stats:          stats,
			hasChunkSchema: hasChunkSchema,
		})
		if prof != nil {
			prof.ColdVerifyUs = time.Since(tc).Microseconds()
		}
		return stats, nil
	}

	// 2. Flat batch fetch of direct projections + iterative ancestor hop walk (depth < 16)
	// avoiding 30k-row WITH RECURSIVE WorkTable materialization while preserving exact depth < 16 fail-closed semantics.
	metaRows := make([]fetchedProjMeta, 0, len(directPIDs))
	seenChainPID := make(map[string]struct{}, len(directPIDs))
	srcSet := map[string]struct{}{}
	ancSet := map[string]struct{}{}
	depth1Parents := map[string]struct{}{}
	hasChunkedSrc := false

	frontier := directPIDs
	for depth := 0; len(frontier) > 0; depth++ {
		if depth >= 16 {
			return sessionArtifactStats{}, ErrThreadWithheld
		}
		var rows pgx.Rows
		if hasChunkSchema {
			rows, err = tx.Query(ctx, `
				SELECT p.projection_id, p.parent_projection_id,
				       p.source_id, p.byte_start, p.byte_end, p.digest,
				       p.xmin::text, p.cmin::text, p.ctid::text,
				       (src.source_id IS NOT NULL) AS has_src,
				       COALESCE(src.withdrawn, true) AS withdrawn,
				       COALESCE(src.xmin::text, '') AS s_xmin,
				       COALESCE(src.cmin::text, '') AS s_cmin,
				       COALESCE(src.ctid::text, '') AS s_ctid,
				       COALESCE(src.storage_mode, 'inline') AS storage_mode,
				       COALESCE(src.body_bytes, -1) AS body_bytes,
				       (src.body IS NULL) AS body_is_null,
				       COALESCE(src.body_sha256, ''::bytea) AS body_sha256
				FROM pm_projections p
				LEFT JOIN pm_sources src ON src.scope = p.scope AND src.source_id = p.source_id
				WHERE p.scope = $1 AND p.projection_id = ANY($2)`, s.scope, frontier)
		} else {
			rows, err = tx.Query(ctx, `
				SELECT p.projection_id, p.parent_projection_id,
				       p.source_id, p.byte_start, p.byte_end, p.digest,
				       p.xmin::text, p.cmin::text, p.ctid::text,
				       (src.source_id IS NOT NULL) AS has_src,
				       COALESCE(src.withdrawn, true) AS withdrawn,
				       COALESCE(src.xmin::text, '') AS s_xmin,
				       COALESCE(src.cmin::text, '') AS s_cmin,
				       COALESCE(src.ctid::text, '') AS s_ctid,
				       'inline'::text AS storage_mode,
				       -1::int AS body_bytes,
				       (src.body IS NULL) AS body_is_null,
				       ''::bytea AS body_sha256
				FROM pm_projections p
				LEFT JOIN pm_sources src ON src.scope = p.scope AND src.source_id = p.source_id
				WHERE p.scope = $1 AND p.projection_id = ANY($2)`, s.scope, frontier)
		}
		if err != nil {
			return sessionArtifactStats{}, err
		}

		foundCount := 0
		failedEarly := false
		var nextFrontier []string
		nextSeen := map[string]struct{}{}
		var hopParents []string

		for rows.Next() {
			var mr fetchedProjMeta
			var parentID *string
			if err := rows.Scan(
				&mr.pid, &parentID,
				&mr.srcID, &mr.start, &mr.end, &mr.digest,
				&mr.pXmin, &mr.pCmin, &mr.pCtid,
				&mr.hasSrc, &mr.withdrawn, &mr.sXmin, &mr.sCmin, &mr.sCtid,
				&mr.storageMode, &mr.bodyBytes, &mr.bodyIsNull, &mr.bodySHA,
			); err != nil {
				rows.Close()
				return sessionArtifactStats{}, err
			}
			foundCount++
			if !mr.hasSrc || mr.withdrawn || (depth == 15 && parentID != nil) {
				failedEarly = true
				break
			}
			if depth == 0 && len(mr.digest) == 32 {
				stats.m0Anchored = true
			}
			if depth > 0 {
				ancSet[mr.pid] = struct{}{}
			}
			if mr.storageMode == pgstore.SourceStorageChunked {
				hasChunkedSrc = true
			}
			srcSet[mr.srcID] = struct{}{}
			mr.digest = append([]byte(nil), mr.digest...)
			mr.bodySHA = append([]byte(nil), mr.bodySHA...)
			seenChainPID[mr.pid] = struct{}{}
			metaRows = append(metaRows, mr)
			if parentID != nil {
				hopParents = append(hopParents, *parentID)
				ancSet[*parentID] = struct{}{}
				if depth == 0 {
					depth1Parents[*parentID] = struct{}{}
				}
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return sessionArtifactStats{}, err
		}
		if failedEarly || foundCount != len(frontier) {
			return sessionArtifactStats{}, ErrThreadWithheld
		}
		for _, pid := range hopParents {
			if _, seen := seenChainPID[pid]; !seen {
				if _, qd := nextSeen[pid]; !qd {
					nextSeen[pid] = struct{}{}
					nextFrontier = append(nextFrontier, pid)
				}
			}
		}
		frontier = nextFrontier
	}

	// Ensure no projection chain (including chains reusing nodes loaded at depth 0) exceeds depth 15 or cycles.
	if len(depth1Parents) > 0 {
		var depthExceeded bool
		ancCheckList := make([]string, 0, len(depth1Parents))
		for aid := range depth1Parents {
			ancCheckList = append(ancCheckList, aid)
		}
		if err := tx.QueryRow(ctx, `
			WITH RECURSIVE anc_chain(cur_id, parent_id, found, depth) AS (
				SELECT a_id, p.parent_projection_id, (p.projection_id IS NOT NULL), 1
				FROM unnest($2::text[]) AS u(a_id)
				LEFT JOIN pm_projections p ON p.scope = $1 AND p.projection_id = u.a_id
				UNION ALL
				SELECT c.parent_id, p.parent_projection_id, (p.projection_id IS NOT NULL), c.depth + 1
				FROM anc_chain c
				LEFT JOIN pm_projections p ON p.scope = $1 AND p.projection_id = c.parent_id
				WHERE c.found AND c.parent_id IS NOT NULL AND c.depth < 15
			)
			SELECT COALESCE(BOOL_OR(NOT found OR (depth = 15 AND parent_id IS NOT NULL)), false)
			FROM anc_chain`, s.scope, ancCheckList).Scan(&depthExceeded); err != nil {
			return sessionArtifactStats{}, err
		}
		if depthExceeded {
			return sessionArtifactStats{}, ErrThreadWithheld
		}
	}

	reasons, err := s.verifyFetchedRootProjections(ctx, tx, metaRows)
	if err != nil {
		return sessionArtifactStats{}, err
	}
	for _, mr := range metaRows {
		if reasons[mr.pid] != "" {
			return sessionArtifactStats{}, ErrThreadWithheld
		}
	}

	if stats.toolCount > 0 {
		smashCnt, err := s.computeSessionSmashStepCountTx(ctx, tx, sessionID, hasReuse)
		if err != nil {
			return sessionArtifactStats{}, err
		}
		stats.smashStepCount = smashCnt
	}

	sourceIDs := make([]string, 0, len(srcSet))
	for sid := range srcSet {
		sourceIDs = append(sourceIDs, sid)
	}
	sort.Strings(sourceIDs)

	ancestorIDs := make([]string, 0, len(ancSet))
	for aid := range ancSet {
		ancestorIDs = append(ancestorIDs, aid)
	}
	sort.Strings(ancestorIDs)

	// 3. Capture exact per-row MVCC tuple arrays for pm_sources, pm_projections, and pm_source_chunk_refs
	// via zero-alloc binary RawValues.
	binSrcFmt := pgx.QueryResultFormats{
		pgx.TextFormatCode, pgx.BinaryFormatCode, pgx.TextFormatCode,
		pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
		pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
	}
	var srcRows pgx.Rows
	if hasChunkSchema {
		srcRows, err = tx.Query(ctx, `
			SELECT source_id, withdrawn, COALESCE(storage_mode, 'inline'),
			       COALESCE(body_bytes, -1), (body IS NULL), COALESCE(body_sha256, ''::bytea),
			       xmin, cmin, ctid
			FROM pm_sources
			WHERE scope = $1 AND source_id = ANY($2)
			ORDER BY source_id ASC`, binSrcFmt, s.scope, sourceIDs)
	} else {
		srcRows, err = tx.Query(ctx, `
			SELECT source_id, withdrawn, 'inline'::text,
			       -1::int, (body IS NULL), ''::bytea,
			       xmin, cmin, ctid
			FROM pm_sources
			WHERE scope = $1 AND source_id = ANY($2)
			ORDER BY source_id ASC`, binSrcFmt, s.scope, sourceIDs)
	}
	if err != nil {
		return sessionArtifactStats{}, err
	}
	sources := make([]exactSourceProof, 0, len(sourceIDs))
	anyWithdrawn := false
	for srcRows.Next() {
		rv := srcRows.RawValues()
		if len(rv) < 9 {
			continue
		}
		if len(rv[1]) == 1 && rv[1][0] != 0 {
			anyWithdrawn = true
		}
		bBytes, _ := decodeInt32BE(rv[3])
		bNull := len(rv[4]) == 1 && rv[4][0] != 0
		tup, _ := decodeExactTupleMVCC(rv[6], rv[7], rv[8])
		sp := exactSourceProof{
			sourceID:    string(rv[0]),
			storageMode: string(rv[2]),
			bodyBytes:   int(bBytes),
			bodyIsNull:  bNull,
			tuple:       tup,
		}
		if len(rv[5]) == 32 {
			sp.hasBodySHA = true
			copy(sp.bodySHA[:], rv[5])
		}
		sources = append(sources, sp)
	}
	srcRows.Close()
	if err := srcRows.Err(); err != nil {
		return sessionArtifactStats{}, err
	}
	if anyWithdrawn {
		return sessionArtifactStats{}, ErrThreadWithheld
	}

	pRows, err := tx.Query(ctx, `
		SELECT xmin, cmin, ctid
		FROM pm_projections
		WHERE scope = $1 AND source_id = ANY($2)`, binFmt3, s.scope, sourceIDs)
	if err != nil {
		return sessionArtifactStats{}, err
	}
	projTuples := make([]exactTupleMVCC, 0, len(metaRows))
	for pRows.Next() {
		rv := pRows.RawValues()
		if len(rv) >= 3 {
			if tup, ok := decodeExactTupleMVCC(rv[0], rv[1], rv[2]); ok {
				projTuples = append(projTuples, tup)
			}
		}
	}
	pRows.Close()
	if err := pRows.Err(); err != nil {
		return sessionArtifactStats{}, err
	}
	sortTupleSliceByCTID(projTuples)

	var chunkRefs []exactChunkRefProof
	if hasChunkSchema && hasChunkedSrc {
		cRows, err := tx.Query(ctx, `
			SELECT u.ord::int4, r.chunk_idx::int4, r.byte_start::int4, r.byte_end::int4, r.chunk_sha256,
			       r.xmin, r.cmin, r.ctid,
			       COALESCE(c.byte_length, -1)::int4,
			       c.xmin, c.cmin, c.ctid
			FROM unnest($2::text[]) WITH ORDINALITY AS u(sid, ord)
			JOIN pm_source_chunk_refs r ON r.scope = $1 AND r.source_id = u.sid
			LEFT JOIN pm_source_chunks c ON c.scope = r.scope AND c.chunk_sha256 = r.chunk_sha256
			ORDER BY u.ord ASC, r.chunk_idx ASC`, binFmt12ChunkRefs, s.scope, sourceIDs)
		if err != nil {
			return sessionArtifactStats{}, err
		}
		for cRows.Next() {
			rv := cRows.RawValues()
			if len(rv) < 12 {
				continue
			}
			ord, _ := decodeInt32BE(rv[0])
			chunkIdx, _ := decodeInt32BE(rv[1])
			bStart, _ := decodeInt32BE(rv[2])
			bEnd, _ := decodeInt32BE(rv[3])
			cByteLen, _ := decodeInt32BE(rv[8])
			rTup, _ := decodeExactTupleMVCC(rv[5], rv[6], rv[7])
			cp := exactChunkRefProof{
				sourceOrd: ord,
				chunkIdx:  chunkIdx,
				byteStart: bStart,
				byteEnd:   bEnd,
				cByteLen:  cByteLen,
				rTuple:    rTup,
			}
			if len(rv[4]) == 32 {
				copy(cp.chunkSHA[:], rv[4])
			}
			if cTup, ok := decodeExactTupleMVCC(rv[9], rv[10], rv[11]); ok {
				cp.hasChunk = true
				cp.cTuple = cTup
			}
			chunkRefs = append(chunkRefs, cp)
		}
		cRows.Close()
		if err := cRows.Err(); err != nil {
			return sessionArtifactStats{}, err
		}
	}

	if prof != nil {
		prof.ColdVerifyUs = time.Since(tc).Microseconds()
	}

	s.sessVisCache.set(s.scope, sessionID, &exactSessionMVCCProof{
		stats:          stats,
		artTuples:      artTuples,
		sourceIDs:      sourceIDs,
		ancestorIDs:    ancestorIDs,
		sources:        sources,
		projTuples:     projTuples,
		hasChunkSchema: hasChunkSchema,
		hasChunkedSrc:  hasChunkedSrc,
		chunkRefs:      chunkRefs,
	})

	if err := s.verifyLiveSessionWUpTx(ctx, tx, sessionID, sourceIDs, ancestorIDs, prof); err != nil {
		return sessionArtifactStats{}, err
	}
	return stats, nil
}

// verifyCitedClosuresTx evaluates entryClosureHealthy under DefaultGateLimits().Closure
// for every seed in citedSet inside the caller's REPEATABLE READ snapshot tx.
// For small cited sets (<= 64), it uses a targeted batched frontier BFS touching only
// reachable entries and incident links instead of scanning all scope documents/entries/links.
func (s *Store) verifyCitedClosuresTx(ctx context.Context, tx pgx.Tx, citedSet map[pgstore.Anchor]struct{}) (map[pgstore.Anchor]bool, error) {
	entryHealthy := make(map[pgstore.Anchor]bool, len(citedSet))
	if len(citedSet) == 0 {
		return entryHealthy, nil
	}

	type docEID struct {
		doc string
		eid string
	}
	type docRev struct {
		doc string
		rev int
	}
	type entryMeta struct {
		exists     bool
		bodyLen    int
		headActive bool
	}
	type closureEdge struct {
		kind string
		src  pgstore.Anchor
		dst  pgstore.Anchor
	}

	b := pgstore.DefaultGateLimits().Closure
	entries := map[pgstore.Anchor]entryMeta{}
	localEdges := map[pgstore.Anchor][]closureEdge{}
	incomingHeadEdges := map[docEID][]closureEdge{}

	useScopePreload := len(citedSet) > targetedClosureMaxSeedCount
	if !useScopePreload {
		loadedRevs := map[docRev]bool{}
		loadedInc := map[docEID]bool{}
		frontier := make([]pgstore.Anchor, 0, len(citedSet))
		for a := range citedSet {
			frontier = append(frontier, a)
		}
		maxVisited := len(citedSet) * (b.Nodes + 2)

		for len(frontier) > 0 && len(entries) <= maxVisited {
			docs := make([]string, len(frontier))
			revs := make([]int, len(frontier))
			eids := make([]string, len(frontier))
			for i, a := range frontier {
				docs[i], revs[i], eids[i] = a.Doc, a.Revision, a.EID
			}
			erows, err := tx.Query(ctx, `
				WITH req AS (
					SELECT d_id, rev, e_id
					FROM unnest($2::text[], $3::int[], $4::text[]) AS u(d_id, rev, e_id)
				)
				SELECT r.d_id, r.rev, r.e_id,
				       (e.doc_id IS NOT NULL) AS entry_exists,
				       COALESCE(octet_length(e.body), 0) AS body_len,
				       (COALESCE(he.status, '') = 'active') AS head_active
				FROM req r
				LEFT JOIN pm_entries e
				  ON e.scope = $1 AND e.doc_id = r.d_id AND e.revision = r.rev AND e.eid = r.e_id
				LEFT JOIN pm_documents d
				  ON d.scope = $1 AND d.doc_id = r.d_id
				LEFT JOIN pm_entries he
				  ON he.scope = d.scope AND he.doc_id = d.doc_id AND he.revision = d.head_revision AND he.eid = r.e_id`,
				s.scope, docs, revs, eids)
			if err != nil {
				return nil, err
			}
			var activeFrontier []pgstore.Anchor
			var needRevDocs []string
			var needRevNums []int
			var needIncDocs []string
			var needIncEIDs []string
			for erows.Next() {
				var a pgstore.Anchor
				var em entryMeta
				if err := erows.Scan(&a.Doc, &a.Revision, &a.EID, &em.exists, &em.bodyLen, &em.headActive); err != nil {
					erows.Close()
					return nil, err
				}
				entries[a] = em
				if !em.exists || !em.headActive {
					continue
				}
				activeFrontier = append(activeFrontier, a)
				dr := docRev{doc: a.Doc, rev: a.Revision}
				if !loadedRevs[dr] {
					loadedRevs[dr] = true
					needRevDocs = append(needRevDocs, dr.doc)
					needRevNums = append(needRevNums, dr.rev)
				}
				de := docEID{doc: a.Doc, eid: a.EID}
				if !loadedInc[de] {
					loadedInc[de] = true
					needIncDocs = append(needIncDocs, de.doc)
					needIncEIDs = append(needIncEIDs, de.eid)
				}
			}
			erows.Close()
			if err := erows.Err(); err != nil {
				return nil, err
			}

			if len(needRevDocs) > 0 {
				lrows, err := tx.Query(ctx, `
					SELECT l.doc_id, l.revision, l.src_eid, l.kind, l.dst_doc, l.dst_revision, l.dst_eid
					FROM unnest($2::text[], $3::int[]) AS rq(d_id, rev)
					JOIN pm_links l ON l.scope = $1 AND l.doc_id = rq.d_id AND l.revision = rq.rev
					WHERE l.kind IN ('requires', 'corrects', 'supplements', 'supersedes')`,
					s.scope, needRevDocs, needRevNums)
				if err != nil {
					return nil, err
				}
				for lrows.Next() {
					var doc, srcEID, kind, dstDoc, dstEID string
					var rev, dstRev int
					if err := lrows.Scan(&doc, &rev, &srcEID, &kind, &dstDoc, &dstRev, &dstEID); err != nil {
						lrows.Close()
						return nil, err
					}
					src := pgstore.Anchor{Doc: doc, Revision: rev, EID: srcEID}
					dst := pgstore.Anchor{Doc: dstDoc, Revision: dstRev, EID: dstEID}
					ce := closureEdge{kind: kind, src: src, dst: dst}
					localEdges[src] = append(localEdges[src], ce)
					if kind != "requires" && dst.Doc == doc && dst.Revision == rev {
						localEdges[dst] = append(localEdges[dst], ce)
					}
				}
				lrows.Close()
				if err := lrows.Err(); err != nil {
					return nil, err
				}
			}

			if len(needIncDocs) > 0 {
				irows, err := tx.Query(ctx, `
					SELECT l.doc_id, l.revision, l.src_eid, l.kind, l.dst_doc, l.dst_revision, l.dst_eid
					FROM unnest($2::text[], $3::text[]) AS rq(dd, de)
					JOIN pm_links l ON l.scope = $1 AND l.dst_doc = rq.dd AND l.dst_eid = rq.de
					JOIN pm_documents d ON d.scope = l.scope AND d.doc_id = l.doc_id AND d.head_revision = l.revision
					WHERE l.kind IN ('corrects', 'supplements', 'supersedes')`,
					s.scope, needIncDocs, needIncEIDs)
				if err != nil {
					return nil, err
				}
				for irows.Next() {
					var doc, srcEID, kind, dstDoc, dstEID string
					var rev, dstRev int
					if err := irows.Scan(&doc, &rev, &srcEID, &kind, &dstDoc, &dstRev, &dstEID); err != nil {
						irows.Close()
						return nil, err
					}
					src := pgstore.Anchor{Doc: doc, Revision: rev, EID: srcEID}
					dst := pgstore.Anchor{Doc: dstDoc, Revision: dstRev, EID: dstEID}
					incomingHeadEdges[docEID{doc: dstDoc, eid: dstEID}] = append(
						incomingHeadEdges[docEID{doc: dstDoc, eid: dstEID}],
						closureEdge{kind: kind, src: src, dst: dst},
					)
				}
				irows.Close()
				if err := irows.Err(); err != nil {
					return nil, err
				}
			}

			nextSet := map[pgstore.Anchor]struct{}{}
			var nextFrontier []pgstore.Anchor
			pushNext := func(a pgstore.Anchor) {
				if _, seen := entries[a]; seen {
					return
				}
				if _, dup := nextSet[a]; dup {
					return
				}
				nextSet[a] = struct{}{}
				nextFrontier = append(nextFrontier, a)
			}
			for _, u := range activeFrontier {
				for _, ce := range localEdges[u] {
					pushNext(ce.src)
					pushNext(ce.dst)
				}
				for _, ce := range incomingHeadEdges[docEID{doc: u.Doc, eid: u.EID}] {
					pushNext(ce.src)
					pushNext(ce.dst)
				}
			}
			frontier = nextFrontier
		}
		if len(frontier) > 0 && len(citedSet) > 1 {
			// An oversized closure on one seed exhausted the pooled targeted budget while
			// unexpanded frontier nodes remain; fall back to scope preload so sibling
			// healthy seeds in the batch still get their hop-2+ entries evaluated.
			useScopePreload = true
			clear(entries)
			clear(localEdges)
			clear(incomingHeadEdges)
		}
	}
	if useScopePreload {
		headRev := make(map[string]int, 1024)
		drows, err := tx.Query(ctx, `SELECT doc_id, head_revision FROM pm_documents WHERE scope=$1`, s.scope)
		if err != nil {
			return nil, err
		}
		for drows.Next() {
			var doc string
			var rev int
			if err := drows.Scan(&doc, &rev); err != nil {
				drows.Close()
				return nil, err
			}
			headRev[doc] = rev
		}
		drows.Close()
		if err := drows.Err(); err != nil {
			return nil, err
		}

		type rawEntry struct {
			status  string
			bodyLen int
		}
		rawEntries := make(map[pgstore.Anchor]rawEntry, len(headRev)*2)
		headStatus := make(map[docEID]string, len(headRev))
		erows, err := tx.Query(ctx, `SELECT doc_id, revision, eid, status, octet_length(body) FROM pm_entries WHERE scope=$1`, s.scope)
		if err != nil {
			return nil, err
		}
		for erows.Next() {
			var a pgstore.Anchor
			var re rawEntry
			if err := erows.Scan(&a.Doc, &a.Revision, &a.EID, &re.status, &re.bodyLen); err != nil {
				erows.Close()
				return nil, err
			}
			rawEntries[a] = re
			if hr, ok := headRev[a.Doc]; ok && hr == a.Revision {
				headStatus[docEID{doc: a.Doc, eid: a.EID}] = re.status
			}
		}
		erows.Close()
		if err := erows.Err(); err != nil {
			return nil, err
		}
		for a, re := range rawEntries {
			entries[a] = entryMeta{
				exists:     true,
				bodyLen:    re.bodyLen,
				headActive: headStatus[docEID{doc: a.Doc, eid: a.EID}] == "active",
			}
		}

		lrows, err := tx.Query(ctx, `
			SELECT doc_id, revision, src_eid, kind, dst_doc, dst_revision, dst_eid
			FROM pm_links
			WHERE scope=$1 AND kind IN ('requires', 'corrects', 'supplements', 'supersedes')`, s.scope)
		if err != nil {
			return nil, err
		}
		for lrows.Next() {
			var doc, srcEID, kind, dstDoc, dstEID string
			var rev, dstRev int
			if err := lrows.Scan(&doc, &rev, &srcEID, &kind, &dstDoc, &dstRev, &dstEID); err != nil {
				lrows.Close()
				return nil, err
			}
			src := pgstore.Anchor{Doc: doc, Revision: rev, EID: srcEID}
			dst := pgstore.Anchor{Doc: dstDoc, Revision: dstRev, EID: dstEID}
			ce := closureEdge{kind: kind, src: src, dst: dst}
			localEdges[src] = append(localEdges[src], ce)
			if kind != "requires" && dst.Doc == doc && dst.Revision == rev {
				localEdges[dst] = append(localEdges[dst], ce)
			}
			if kind != "requires" && headRev[doc] == rev {
				incomingHeadEdges[docEID{doc: dstDoc, eid: dstEID}] = append(incomingHeadEdges[docEID{doc: dstDoc, eid: dstEID}], ce)
			}
		}
		lrows.Close()
		if err := lrows.Err(); err != nil {
			return nil, err
		}
	}

	stagedNodes := make(map[pgstore.Anchor][]pgstore.Anchor, len(citedSet))
	stagedEdges := make(map[pgstore.Anchor][]pgstore.Edge, len(citedSet))
	stagedOK := make(map[pgstore.Anchor]bool, len(citedSet))
	needBoundary := map[pgstore.Anchor]bool{}
	proofNeedSet := map[pgstore.Anchor]struct{}{}

	for seed := range citedSet {
		queued := make(map[pgstore.Anchor]bool, 8)
		queue := make([]pgstore.Anchor, 0, 8)
		edgeSet := make(map[closureEdge]struct{}, 8)
		docBytes := 0
		healthy := true
		enqueue := func(a pgstore.Anchor) bool {
			if queued[a] {
				return true
			}
			if len(queued) >= b.Nodes {
				return false
			}
			queued[a] = true
			queue = append(queue, a)
			return true
		}
		if !enqueue(seed) {
			stagedOK[seed] = false
			continue
		}
		for qi := 0; qi < len(queue) && healthy; qi++ {
			u := queue[qi]
			em, ok := entries[u]
			if !ok || !em.exists || !em.headActive {
				healthy = false
				break
			}
			docBytes += em.bodyLen
			if docBytes > b.DocumentBytes {
				healthy = false
				break
			}
			for _, ce := range localEdges[u] {
				if _, dup := edgeSet[ce]; !dup {
					if len(edgeSet) >= b.Edges {
						healthy = false
						break
					}
					edgeSet[ce] = struct{}{}
				}
				if !enqueue(ce.src) || !enqueue(ce.dst) {
					healthy = false
					break
				}
			}
			if !healthy {
				break
			}
			for _, ce := range incomingHeadEdges[docEID{doc: u.Doc, eid: u.EID}] {
				if _, dup := edgeSet[ce]; !dup {
					if len(edgeSet) >= b.Edges {
						healthy = false
						break
					}
					edgeSet[ce] = struct{}{}
				}
				if !enqueue(ce.src) || !enqueue(ce.dst) {
					healthy = false
					break
				}
			}
		}
		stagedOK[seed] = healthy
		if healthy {
			stagedNodes[seed] = queue
			for _, a := range queue {
				proofNeedSet[a] = struct{}{}
			}
			if docBytes+len(queue)*160+len(edgeSet)*160 > b.EncodedBytes/2 {
				needBoundary[seed] = true
				es := make([]pgstore.Edge, 0, len(edgeSet))
				for ce := range edgeSet {
					es = append(es, pgstore.Edge{Kind: ce.kind, Src: ce.src, Dst: ce.dst})
				}
				stagedEdges[seed] = es
			}
		}
	}

	proofList := make([]pgstore.Anchor, 0, len(proofNeedSet))
	for a := range proofNeedSet {
		proofList = append(proofList, a)
	}
	entryReasons, err := s.entryReasonsBatch(ctx, tx, proofList)
	if err != nil {
		return nil, err
	}

	for seed := range citedSet {
		if !stagedOK[seed] {
			entryHealthy[seed] = false
			continue
		}
		allValid := true
		for _, a := range stagedNodes[seed] {
			if entryReasons[a] != "" {
				allValid = false
				break
			}
		}
		entryHealthy[seed] = allValid
	}

	if len(needBoundary) > 0 {
		for seed := range needBoundary {
			if entryHealthy[seed] {
				ok, err := s.verifyClosureEncodedBudgetTx(ctx, tx, seed, stagedNodes[seed], stagedEdges[seed], b)
				if err != nil {
					return nil, err
				}
				if !ok {
					entryHealthy[seed] = false
				}
			}
		}
	}
	return entryHealthy, nil
}

func anchorLess(a, b pgstore.Anchor) bool {
	if a.Doc != b.Doc {
		return a.Doc < b.Doc
	}
	if a.Revision != b.Revision {
		return a.Revision < b.Revision
	}
	return a.EID < b.EID
}

// verifyClosureEncodedBudgetTx checks the rare EncodedBytes boundary case inside
// the exact same REPEATABLE READ snapshot tx without opening a separate transaction.
func (s *Store) verifyClosureEncodedBudgetTx(ctx context.Context, tx pgx.Tx, seed pgstore.Anchor, nodes []pgstore.Anchor, edges []pgstore.Edge, b pgstore.Budgets) (bool, error) {
	docs := make([]string, len(nodes))
	revs := make([]int, len(nodes))
	eids := make([]string, len(nodes))
	for i, a := range nodes {
		docs[i], revs[i], eids[i] = a.Doc, a.Revision, a.EID
	}
	rows, err := tx.Query(ctx, `
		WITH req AS (
			SELECT d_id, rev, e_id
			FROM unnest($2::text[], $3::int[], $4::text[]) AS u(d_id, rev, e_id)
		)
		SELECT e.doc_id, e.revision, e.eid, e.body, d.head_revision, he.status
		FROM req r
		JOIN pm_entries e ON e.scope=$1 AND e.doc_id=r.d_id AND e.revision=r.rev AND e.eid=r.e_id
		JOIN pm_documents d ON d.scope=$1 AND d.doc_id=r.d_id
		JOIN pm_entries he ON he.scope=d.scope AND he.doc_id=d.doc_id AND he.revision=d.head_revision AND he.eid=r.e_id`,
		s.scope, docs, revs, eids)
	if err != nil {
		return false, err
	}
	cl := pgstore.Closure{
		Seeds: []pgstore.Anchor{seed},
		Nodes: make([]pgstore.Node, 0, len(nodes)),
		Edges: append([]pgstore.Edge(nil), edges...),
	}
	for rows.Next() {
		var n pgstore.Node
		if err := rows.Scan(&n.Anchor.Doc, &n.Anchor.Revision, &n.Anchor.EID, &n.Body, &n.HeadRevision, &n.HeadStatus); err != nil {
			rows.Close()
			return false, err
		}
		cl.Nodes = append(cl.Nodes, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	sort.Slice(cl.Nodes, func(i, j int) bool { return anchorLess(cl.Nodes[i].Anchor, cl.Nodes[j].Anchor) })
	sort.Slice(cl.Edges, func(i, j int) bool {
		if cl.Edges[i].Src != cl.Edges[j].Src {
			return anchorLess(cl.Edges[i].Src, cl.Edges[j].Src)
		}
		if cl.Edges[i].Dst != cl.Edges[j].Dst {
			return anchorLess(cl.Edges[i].Dst, cl.Edges[j].Dst)
		}
		return cl.Edges[i].Kind < cl.Edges[j].Kind
	})
	enc, err := json.Marshal(cl)
	if err != nil {
		return false, err
	}
	return len(enc) <= b.EncodedBytes, nil
}
