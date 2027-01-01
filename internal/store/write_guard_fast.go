package store

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/buildsense-ai/pledge-mem/core/guard"
	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/jackc/pgx/v5"
)

const maxEntryBodyMVCCCacheEntries = 65_536

// GuardStageProfile records microsecond stage timings of one EvaluateWriteGuard pass.
type GuardStageProfile struct {
	EntriesUs     int64
	BodyHydrateUs int64
	ReasonsUs     int64
	LinksUs       int64
	EvalUs        int64
	BodyHits      int
	BodyMisses    int
	WarmProofHit  bool
}

// LastGuardStageProfile returns the stage breakdown of the most recent EvaluateWriteGuard call on this Store.
func (s *Store) LastGuardStageProfile() GuardStageProfile {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastGuardProf
}

type entryBodyMVCCKey struct {
	scope string
	doc   string
	rev   int32
	eid   string
	tuple exactTupleMVCC
}

type entryBodyMVCCCache struct {
	mu      sync.RWMutex
	entries map[entryBodyMVCCKey]string
}

func newEntryBodyMVCCCache() *entryBodyMVCCCache {
	return &entryBodyMVCCCache{
		entries: make(map[entryBodyMVCCKey]string, 2048),
	}
}

type exactTuplePair struct {
	first  exactTupleMVCC
	second exactTupleMVCC
}

type exactGuardSourceSlot struct {
	exists      bool
	withdrawn   bool
	storageMode string
	bodyBytes   int
	bodyIsNull  bool
	hasBodySHA  bool
	bodySHA     [32]byte
	tuple       exactTupleMVCC
}

type exactProjSlotProof struct {
	exists bool
	tuple  exactTupleMVCC
}

// exactGuardMVCCProof binds an immutable read-only guard.Store (Records + Links)
// to the exact 1-to-1 physical PostgreSQL MVCC tuple coordinates (xmin, cmin, ctid)
// of every row in pm_documents, active head pm_entries, pm_entry_manifest,
// fallback pm_revisions + pm_manifest, referenced pm_projections chains (including
// missing-projection slots), referenced pm_sources (with live withdrawn check),
// pm_source_chunk_refs + pm_source_chunks, and active head pm_links.
//
// Zero aggregate hashes or BIT_XOR fingerprints are used. Full SMASH/core/guard
// evaluation (Evaluate, NoticesFor, Withheld) runs over all records on every call.
type exactGuardMVCCProof struct {
	docEntryPairs     []exactTuplePair
	emTuples          []exactTupleMVCC
	fallbackDocs      []string
	fallbackRevTuples []exactTupleMVCC
	fallbackManTuples []exactTupleMVCC
	chainProjIDs      []string
	chainProjSlots    []exactProjSlotProof
	sourceIDs         []string
	sourceSlots       []exactGuardSourceSlot
	hasChunkSchema    bool
	chunkedSourceIDs  []string
	chunkRefs         []exactChunkRefProof
	linkTuples        []exactTupleMVCC
	records           []guard.Record
	links             []guard.Link
}

type guardMVCCProofCache struct {
	mu    sync.RWMutex
	proof *exactGuardMVCCProof
}

func newGuardMVCCProofCache() *guardMVCCProofCache {
	return &guardMVCCProofCache{}
}

func (c *guardMVCCProofCache) get() *exactGuardMVCCProof {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	p := c.proof
	c.mu.RUnlock()
	return p
}

func (c *guardMVCCProofCache) set(p *exactGuardMVCCProof) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.proof = p
	c.mu.Unlock()
}

var (
	binFmtGuard6 = pgx.QueryResultFormats{
		pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
		pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
	}
	binFmtGuardProjSlot4 = pgx.QueryResultFormats{
		pgx.BinaryFormatCode,
		pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
	}
	binFmtGuardActiveEntries = pgx.QueryResultFormats{
		pgx.TextFormatCode, pgx.BinaryFormatCode, pgx.TextFormatCode,
		pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
		pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
	}
	binFmtGuardProjFetchChunk = pgx.QueryResultFormats{
		pgx.TextFormatCode,
		pgx.BinaryFormatCode, pgx.TextFormatCode, pgx.TextFormatCode,
		pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
		pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
		pgx.BinaryFormatCode, pgx.BinaryFormatCode,
		pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
		pgx.TextFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
	}
	binFmtGuardProjFetchLegacy = pgx.QueryResultFormats{
		pgx.TextFormatCode,
		pgx.BinaryFormatCode, pgx.TextFormatCode, pgx.TextFormatCode,
		pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
		pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
		pgx.BinaryFormatCode, pgx.BinaryFormatCode,
		pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
		pgx.BinaryFormatCode,
	}
	binFmtGuardEMCold = pgx.QueryResultFormats{
		pgx.TextFormatCode, pgx.BinaryFormatCode, pgx.TextFormatCode, pgx.TextFormatCode,
		pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
	}
	binFmtGuardLinksCold = pgx.QueryResultFormats{
		pgx.TextFormatCode, pgx.TextFormatCode, pgx.TextFormatCode,
		pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
	}
)

type activeGuardEntry struct {
	anchor      pgstore.Anchor
	docTuple    exactTupleMVCC
	key         entryBodyMVCCKey
	body        string
	hasFirstPID bool
	firstPID    string
	extraPIDs   []string
}

func (s *Store) evaluateWriteGuardFast(ctx context.Context, req GuardCheckRequest) (GuardCheckResponse, error) {
	var prof GuardStageProfile
	defer func() {
		s.mu.Lock()
		s.lastGuardProf = prof
		s.mu.Unlock()
	}()

	tx, err := s.beginReadOnlySnapshot(ctx)
	if err != nil {
		return GuardCheckResponse{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var gs guard.Store
	matchedWarm := false

	if proof := s.guardProofCache.get(); proof != nil {
		ok, err := s.verifyWarmGuardProofTx(ctx, tx, proof, &prof)
		if err != nil {
			return GuardCheckResponse{}, err
		}
		if ok {
			matchedWarm = true
			prof.WarmProofHit = true
			prof.BodyHits = len(proof.records)
			gs.Records = proof.records
			gs.Links = proof.links
		}
	}

	if !matchedWarm {
		built, err := s.buildExactGuardProofTx(ctx, tx, &prof)
		if err != nil {
			return GuardCheckResponse{}, err
		}
		s.guardProofCache.set(built)
		gs.Records = built.records
		gs.Links = built.links
	}

	if err := tx.Rollback(ctx); err != nil && err != pgx.ErrTxClosed {
		return GuardCheckResponse{}, err
	}

	te := time.Now()
	kind := req.Kind
	if kind == "" {
		kind = guard.Task
	}
	tools := req.Tools
	if len(tools) == 0 {
		tools = map[string]guard.Mode{}
		for _, c := range req.Calls {
			tools[c.Tool] = guard.Write
		}
	}
	cfg := guard.Config{
		Kind:      kind,
		Tools:     tools,
		IdentArgs: req.IdentArgs,
		Policy:    req.Policy,
	}
	verdict := guard.Evaluate(gs, cfg, req.Calls)
	notices := guard.NoticesFor(gs, tools)
	wmap := guard.Withheld(gs)
	wids := make([]string, 0, len(wmap))
	for id := range wmap {
		wids = append(wids, id)
	}
	sort.Strings(wids)
	prof.EvalUs = time.Since(te).Microseconds()

	return GuardCheckResponse{
		Allowed:  !verdict.Blocked,
		Blocks:   verdict.Blocks,
		Notices:  notices,
		Withheld: wids,
		Checked:  len(gs.Records),
	}, nil
}

func (s *Store) verifyWarmGuardProofTx(
	ctx context.Context,
	tx pgx.Tx,
	proof *exactGuardMVCCProof,
	prof *GuardStageProfile,
) (bool, error) {
	curHasChunk, err := s.hasSourceChunkSchemaCached(ctx, tx)
	if err != nil {
		return false, err
	}
	if curHasChunk != proof.hasChunkSchema {
		return false, nil
	}

	// 1. Verify exact 1-to-1 ordered (d.tuple, e.tuple) pairs of active head entries.
	t0 := time.Now()
	erows, err := tx.Query(ctx, `
		SELECT d.xmin, d.cmin, d.ctid, e.xmin, e.cmin, e.ctid
		FROM pm_documents d
		JOIN pm_entries e ON e.scope = d.scope AND e.doc_id = d.doc_id AND e.revision = d.head_revision
		WHERE d.scope = $1 AND e.status = 'active'
		ORDER BY d.doc_id ASC, e.eid ASC`, binFmtGuard6, s.scope)
	if err != nil {
		return false, err
	}
	eOK := true
	eIdx := 0
	for erows.Next() {
		if !eOK {
			continue
		}
		if eIdx >= len(proof.docEntryPairs) {
			eOK = false
			continue
		}
		rv := erows.RawValues()
		if len(rv) < 6 {
			eOK = false
			continue
		}
		dt, ok1 := decodeExactTupleMVCC(rv[0], rv[1], rv[2])
		et, ok2 := decodeExactTupleMVCC(rv[3], rv[4], rv[5])
		exp := proof.docEntryPairs[eIdx]
		eIdx++
		if !ok1 || !ok2 || dt != exp.first || et != exp.second {
			eOK = false
		}
	}
	erows.Close()
	if err := erows.Err(); err != nil {
		return false, err
	}
	if prof != nil {
		prof.EntriesUs = time.Since(t0).Microseconds()
	}
	if !eOK || eIdx != len(proof.docEntryPairs) {
		return false, nil
	}

	// 2. Verify exact 1-to-1 head pm_entry_manifest (+ fallback pm_revisions / pm_manifest),
	// referenced pm_projections chain slots, pm_sources (live withdrawn), and pm_source_chunk_refs/chunks.
	tr := time.Now()
	emRows, err := tx.Query(ctx, `
		SELECT em.xmin, em.cmin, em.ctid
		FROM pm_documents d
		JOIN pm_entry_manifest em
		  ON em.scope = d.scope AND em.doc_id = d.doc_id AND em.revision = d.head_revision
		WHERE d.scope = $1`, binFmt3, s.scope)
	if err != nil {
		return false, err
	}
	emOK, err := matchExactTupleSetBinaryRows(emRows, proof.emTuples)
	if err != nil || !emOK {
		if prof != nil {
			prof.ReasonsUs = time.Since(tr).Microseconds()
		}
		return false, err
	}

	if len(proof.fallbackDocs) > 0 {
		rRows, err := tx.Query(ctx, `
			SELECT xmin, cmin, ctid
			FROM pm_revisions
			WHERE scope = $1 AND doc_id = ANY($2)`, binFmt3, s.scope, proof.fallbackDocs)
		if err != nil {
			return false, err
		}
		rOK, err := matchExactTupleSetBinaryRows(rRows, proof.fallbackRevTuples)
		if err != nil || !rOK {
			if prof != nil {
				prof.ReasonsUs = time.Since(tr).Microseconds()
			}
			return false, err
		}

		dmRows, err := tx.Query(ctx, `
			SELECT dm.xmin, dm.cmin, dm.ctid
			FROM pm_documents d
			JOIN pm_manifest dm
			  ON dm.scope = d.scope AND dm.doc_id = d.doc_id AND dm.revision = d.head_revision
			WHERE d.scope = $1 AND d.doc_id = ANY($2)`, binFmt3, s.scope, proof.fallbackDocs)
		if err != nil {
			return false, err
		}
		dmOK, err := matchExactTupleSetBinaryRows(dmRows, proof.fallbackManTuples)
		if err != nil || !dmOK {
			if prof != nil {
				prof.ReasonsUs = time.Since(tr).Microseconds()
			}
			return false, err
		}
	}

	if len(proof.chainProjIDs) > 0 {
		pRows, err := tx.Query(ctx, `
			SELECT (p.projection_id IS NOT NULL), p.xmin, p.cmin, p.ctid
			FROM unnest($2::text[]) WITH ORDINALITY AS u(pid, ord)
			LEFT JOIN pm_projections p ON p.scope = $1 AND p.projection_id = u.pid
			ORDER BY u.ord ASC`, binFmtGuardProjSlot4, s.scope, proof.chainProjIDs)
		if err != nil {
			return false, err
		}
		pOK := true
		pIdx := 0
		for pRows.Next() {
			if !pOK {
				continue
			}
			if pIdx >= len(proof.chainProjSlots) {
				pOK = false
				continue
			}
			rv := pRows.RawValues()
			if len(rv) < 4 {
				pOK = false
				continue
			}
			exists := len(rv[0]) == 1 && rv[0][0] != 0
			exp := proof.chainProjSlots[pIdx]
			pIdx++
			if exists != exp.exists {
				pOK = false
				continue
			}
			if exists {
				pt, okT := decodeExactTupleMVCC(rv[1], rv[2], rv[3])
				if !okT || pt != exp.tuple {
					pOK = false
				}
			}
		}
		pRows.Close()
		if err := pRows.Err(); err != nil {
			return false, err
		}
		if !pOK || pIdx != len(proof.chainProjSlots) {
			if prof != nil {
				prof.ReasonsUs = time.Since(tr).Microseconds()
			}
			return false, nil
		}
	}

	if len(proof.sourceIDs) > 0 {
		binSrcFmt := pgx.QueryResultFormats{
			pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.TextFormatCode,
			pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
			pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
		}
		var srcRows pgx.Rows
		if proof.hasChunkSchema {
			srcRows, err = tx.Query(ctx, `
				SELECT (s.source_id IS NOT NULL), COALESCE(s.withdrawn, false), COALESCE(s.storage_mode, 'inline'),
				       COALESCE(s.body_bytes, -1)::int4, (s.body IS NULL), COALESCE(s.body_sha256, ''::bytea),
				       s.xmin, s.cmin, s.ctid
				FROM unnest($2::text[]) WITH ORDINALITY AS u(sid, ord)
				LEFT JOIN pm_sources s ON s.scope = $1 AND s.source_id = u.sid
				ORDER BY u.ord ASC`, binSrcFmt, s.scope, proof.sourceIDs)
		} else {
			srcRows, err = tx.Query(ctx, `
				SELECT (s.source_id IS NOT NULL), COALESCE(s.withdrawn, false), 'inline'::text,
				       -1::int4, (s.body IS NULL), ''::bytea,
				       s.xmin, s.cmin, s.ctid
				FROM unnest($2::text[]) WITH ORDINALITY AS u(sid, ord)
				LEFT JOIN pm_sources s ON s.scope = $1 AND s.source_id = u.sid
				ORDER BY u.ord ASC`, binSrcFmt, s.scope, proof.sourceIDs)
		}
		if err != nil {
			return false, err
		}
		srcOK := true
		sIdx := 0
		for srcRows.Next() {
			if !srcOK {
				continue
			}
			if sIdx >= len(proof.sourceSlots) {
				srcOK = false
				continue
			}
			rv := srcRows.RawValues()
			if len(rv) < 9 {
				srcOK = false
				continue
			}
			exists := len(rv[0]) == 1 && rv[0][0] != 0
			exp := proof.sourceSlots[sIdx]
			sIdx++
			if exists != exp.exists {
				srcOK = false
				continue
			}
			if !exists {
				continue
			}
			withdrawn := len(rv[1]) == 1 && rv[1][0] != 0
			bBytes, okB := decodeInt32BE(rv[3])
			bNull := len(rv[4]) == 1 && rv[4][0] != 0
			tup, okT := decodeExactTupleMVCC(rv[6], rv[7], rv[8])
			if !okB || !okT || withdrawn != exp.withdrawn || string(rv[2]) != exp.storageMode ||
				int(bBytes) != exp.bodyBytes || bNull != exp.bodyIsNull || tup != exp.tuple {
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
			return false, err
		}
		if !srcOK || sIdx != len(proof.sourceSlots) {
			if prof != nil {
				prof.ReasonsUs = time.Since(tr).Microseconds()
			}
			return false, nil
		}
	}

	if proof.hasChunkSchema && len(proof.chunkedSourceIDs) > 0 {
		cRows, err := tx.Query(ctx, `
			SELECT u.ord::int4, r.chunk_idx::int4, r.byte_start::int4, r.byte_end::int4, r.chunk_sha256,
			       r.xmin, r.cmin, r.ctid,
			       COALESCE(c.byte_length, -1)::int4,
			       c.xmin, c.cmin, c.ctid
			FROM unnest($2::text[]) WITH ORDINALITY AS u(sid, ord)
			JOIN pm_source_chunk_refs r ON r.scope = $1 AND r.source_id = u.sid
			LEFT JOIN pm_source_chunks c ON c.scope = r.scope AND c.chunk_sha256 = r.chunk_sha256
			ORDER BY u.ord ASC, r.chunk_idx ASC`, binFmt12ChunkRefs, s.scope, proof.chunkedSourceIDs)
		if err != nil {
			return false, err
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
			return false, err
		}
		if !chunksOK || cIdx != len(proof.chunkRefs) {
			if prof != nil {
				prof.ReasonsUs = time.Since(tr).Microseconds()
			}
			return false, nil
		}
	}
	if prof != nil {
		prof.ReasonsUs = time.Since(tr).Microseconds()
	}

	// 3. Verify exact 1-to-1 ordered pm_links on head revisions.
	tl := time.Now()
	lRows, err := tx.Query(ctx, `
		SELECT l.xmin, l.cmin, l.ctid
		FROM pm_links l
		JOIN pm_documents d ON d.scope = l.scope AND d.doc_id = l.doc_id AND d.head_revision = l.revision
		WHERE l.scope = $1
		ORDER BY l.doc_id ASC, l.src_eid ASC, l.kind ASC, l.dst_doc ASC, l.dst_revision ASC, l.dst_eid ASC`,
		binFmt3, s.scope)
	if err != nil {
		return false, err
	}
	lOK := true
	lIdx := 0
	for lRows.Next() {
		if !lOK {
			continue
		}
		if lIdx >= len(proof.linkTuples) {
			lOK = false
			continue
		}
		rv := lRows.RawValues()
		if len(rv) < 3 {
			lOK = false
			continue
		}
		lt, okT := decodeExactTupleMVCC(rv[0], rv[1], rv[2])
		exp := proof.linkTuples[lIdx]
		lIdx++
		if !okT || lt != exp {
			lOK = false
		}
	}
	lRows.Close()
	if err := lRows.Err(); err != nil {
		return false, err
	}
	if prof != nil {
		prof.LinksUs = time.Since(tl).Microseconds()
	}
	if !lOK || lIdx != len(proof.linkTuples) {
		return false, nil
	}

	return true, nil
}

func (s *Store) buildExactGuardProofTx(
	ctx context.Context,
	tx pgx.Tx,
	prof *GuardStageProfile,
) (*exactGuardMVCCProof, error) {
	t0 := time.Now()
	rows, err := tx.Query(ctx, `
		SELECT d.doc_id, d.head_revision::int4, e.eid,
		       d.xmin, d.cmin, d.ctid,
		       e.xmin, e.cmin, e.ctid
		FROM pm_documents d
		JOIN pm_entries e ON e.scope = d.scope AND e.doc_id = d.doc_id AND e.revision = d.head_revision
		WHERE d.scope = $1 AND e.status = 'active'
		ORDER BY d.doc_id ASC, e.eid ASC`, binFmtGuardActiveEntries, s.scope)
	if err != nil {
		return nil, err
	}

	entries := make([]activeGuardEntry, 0, 2048)
	docEntryPairs := make([]exactTuplePair, 0, 2048)
	anchorIdx := make(map[pgstore.Anchor]int, 2048)
	var missIdx []int

	s.entryBodyCache.mu.RLock()
	for rows.Next() {
		rv := rows.RawValues()
		if len(rv) < 9 {
			continue
		}
		rev32, okR := decodeInt32BE(rv[1])
		dTup, okD := decodeExactTupleMVCC(rv[3], rv[4], rv[5])
		eTup, okE := decodeExactTupleMVCC(rv[6], rv[7], rv[8])
		if !okR || !okD || !okE {
			continue
		}
		doc := string(rv[0])
		eid := string(rv[2])
		anc := pgstore.Anchor{Doc: doc, Revision: int(rev32), EID: eid}
		k := entryBodyMVCCKey{scope: s.scope, doc: doc, rev: rev32, eid: eid, tuple: eTup}
		body, hit := s.entryBodyCache.entries[k]
		idx := len(entries)
		entries = append(entries, activeGuardEntry{
			anchor:   anc,
			docTuple: dTup,
			key:      k,
			body:     body,
		})
		docEntryPairs = append(docEntryPairs, exactTuplePair{first: dTup, second: eTup})
		anchorIdx[anc] = idx
		if hit {
			if prof != nil {
				prof.BodyHits++
			}
		} else {
			if prof != nil {
				prof.BodyMisses++
			}
			missIdx = append(missIdx, idx)
		}
	}
	s.entryBodyCache.mu.RUnlock()
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if prof != nil {
		prof.EntriesUs = time.Since(t0).Microseconds()
	}

	if len(missIdx) > 0 {
		tb := time.Now()
		mDocs := make([]string, len(missIdx))
		mRevs := make([]int32, len(missIdx))
		mEIDs := make([]string, len(missIdx))
		mOrds := make([]int32, len(missIdx))
		for j, idx := range missIdx {
			mDocs[j] = entries[idx].anchor.Doc
			mRevs[j] = int32(entries[idx].anchor.Revision)
			mEIDs[j] = entries[idx].anchor.EID
			mOrds[j] = int32(idx)
		}
		brows, err := tx.Query(ctx, `
			SELECT req.ord, e.body
			FROM unnest($2::int4[], $3::text[], $4::int4[], $5::text[]) AS req(ord, doc_id, rev, eid)
			JOIN pm_entries e
			  ON e.scope = $1 AND e.doc_id = req.doc_id AND e.revision = req.rev AND e.eid = req.eid`,
			s.scope, mOrds, mDocs, mRevs, mEIDs)
		if err != nil {
			return nil, err
		}
		for brows.Next() {
			var ord int32
			var body string
			if err := brows.Scan(&ord, &body); err != nil {
				brows.Close()
				return nil, err
			}
			if int(ord) >= 0 && int(ord) < len(entries) {
				entries[ord].body = body
			}
		}
		brows.Close()
		if err := brows.Err(); err != nil {
			return nil, err
		}

		s.entryBodyCache.mu.Lock()
		if len(s.entryBodyCache.entries)+len(missIdx) > maxEntryBodyMVCCCacheEntries {
			s.entryBodyCache.entries = make(map[entryBodyMVCCKey]string, len(entries))
			for i := range entries {
				s.entryBodyCache.entries[entries[i].key] = entries[i].body
			}
		} else {
			for _, idx := range missIdx {
				s.entryBodyCache.entries[entries[idx].key] = entries[idx].body
			}
		}
		s.entryBodyCache.mu.Unlock()
		if prof != nil {
			prof.BodyHydrateUs = time.Since(tb).Microseconds()
		}
	}

	tr := time.Now()
	hasChunkSchema, err := s.hasSourceChunkSchemaCached(ctx, tx)
	if err != nil {
		return nil, err
	}

	type docRev struct {
		doc string
		rev int
	}
	wantedRevs := make(map[docRev]struct{}, len(entries))
	for i := range entries {
		wantedRevs[docRev{doc: entries[i].anchor.Doc, rev: entries[i].anchor.Revision}] = struct{}{}
	}

	// Scan head pm_entry_manifest rows + capture exact emTuples.
	revHasEntryManifest := make(map[docRev]bool, len(wantedRevs))
	emTuples := make([]exactTupleMVCC, 0, len(entries))
	seenManifestPID := make(map[string]struct{}, len(entries))
	manifestPIDs := make([]string, 0, len(entries))

	addManifestPID := func(pid string) {
		if _, dup := seenManifestPID[pid]; !dup {
			seenManifestPID[pid] = struct{}{}
			manifestPIDs = append(manifestPIDs, pid)
		}
	}

	emRows, err := tx.Query(ctx, `
		SELECT em.doc_id, em.revision::int4, em.eid, em.projection_id,
		       em.xmin, em.cmin, em.ctid
		FROM pm_documents d
		JOIN pm_entry_manifest em
		  ON em.scope = d.scope AND em.doc_id = d.doc_id AND em.revision = d.head_revision
		WHERE d.scope = $1`, binFmtGuardEMCold, s.scope)
	if err != nil {
		return nil, err
	}
	for emRows.Next() {
		rv := emRows.RawValues()
		if len(rv) < 7 {
			continue
		}
		rev32, okR := decodeInt32BE(rv[1])
		emTup, okT := decodeExactTupleMVCC(rv[4], rv[5], rv[6])
		if !okR || !okT {
			continue
		}
		emTuples = append(emTuples, emTup)
		doc := string(rv[0])
		dr := docRev{doc: doc, rev: int(rev32)}
		if _, wanted := wantedRevs[dr]; !wanted {
			continue
		}
		revHasEntryManifest[dr] = true
		anc := pgstore.Anchor{Doc: doc, Revision: int(rev32), EID: string(rv[2])}
		if idx, ok := anchorIdx[anc]; ok {
			pid := string(rv[3])
			if !entries[idx].hasFirstPID {
				entries[idx].hasFirstPID = true
				entries[idx].firstPID = pid
			} else {
				entries[idx].extraPIDs = append(entries[idx].extraPIDs, pid)
			}
			addManifestPID(pid)
		}
	}
	emRows.Close()
	if err := emRows.Err(); err != nil {
		return nil, err
	}
	sortTupleSliceByCTID(emTuples)

	// Fallback pm_revisions + pm_manifest for head revisions with no pm_entry_manifest rows.
	var fallbackDocs []string
	fallbackDocSet := map[string]struct{}{}
	for i := range entries {
		dr := docRev{doc: entries[i].anchor.Doc, rev: entries[i].anchor.Revision}
		if !revHasEntryManifest[dr] {
			if _, seen := fallbackDocSet[dr.doc]; !seen {
				fallbackDocSet[dr.doc] = struct{}{}
				fallbackDocs = append(fallbackDocs, dr.doc)
			}
		}
	}
	sort.Strings(fallbackDocs)
	revExists := map[docRev]bool{}
	revProjs := map[docRev][]string{}
	var fallbackRevTuples, fallbackManTuples []exactTupleMVCC

	if len(fallbackDocs) > 0 {
		rRows, err := tx.Query(ctx, `
			SELECT doc_id, revision::int4, xmin, cmin, ctid
			FROM pm_revisions
			WHERE scope = $1 AND doc_id = ANY($2)`,
			pgx.QueryResultFormats{pgx.TextFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode},
			s.scope, fallbackDocs)
		if err != nil {
			return nil, err
		}
		for rRows.Next() {
			rv := rRows.RawValues()
			if len(rv) < 5 {
				continue
			}
			rev32, okR := decodeInt32BE(rv[1])
			rTup, okT := decodeExactTupleMVCC(rv[2], rv[3], rv[4])
			if okR && okT {
				revExists[docRev{doc: string(rv[0]), rev: int(rev32)}] = true
				fallbackRevTuples = append(fallbackRevTuples, rTup)
			}
		}
		rRows.Close()
		if err := rRows.Err(); err != nil {
			return nil, err
		}
		sortTupleSliceByCTID(fallbackRevTuples)

		dmRows, err := tx.Query(ctx, `
			SELECT dm.doc_id, dm.revision::int4, ''::text, dm.projection_id,
			       dm.xmin, dm.cmin, dm.ctid
			FROM pm_documents d
			JOIN pm_manifest dm
			  ON dm.scope = d.scope AND dm.doc_id = d.doc_id AND dm.revision = d.head_revision
			WHERE d.scope = $1 AND d.doc_id = ANY($2)`, binFmtGuardEMCold, s.scope, fallbackDocs)
		if err != nil {
			return nil, err
		}
		for dmRows.Next() {
			rv := dmRows.RawValues()
			if len(rv) < 7 {
				continue
			}
			rev32, okR := decodeInt32BE(rv[1])
			dmTup, okT := decodeExactTupleMVCC(rv[4], rv[5], rv[6])
			if !okR || !okT {
				continue
			}
			fallbackManTuples = append(fallbackManTuples, dmTup)
			dr := docRev{doc: string(rv[0]), rev: int(rev32)}
			if _, wanted := wantedRevs[dr]; wanted {
				pid := string(rv[3])
				revProjs[dr] = append(revProjs[dr], pid)
				addManifestPID(pid)
			}
		}
		dmRows.Close()
		if err := dmRows.Err(); err != nil {
			return nil, err
		}
		sortTupleSliceByCTID(fallbackManTuples)
	}

	// Walk ONLY referenced manifestPIDs (+ any parent_projection_id ancestors up to depth 16) via indexed unnest lookup,
	// never full-scanning unrelated session projections in pm_projections!
	chainProjIDs := make([]string, 0, len(manifestPIDs))
	chainProjSlotMap := make(map[string]exactProjSlotProof, len(manifestPIDs))
	seenChainPID := make(map[string]struct{}, len(manifestPIDs))
	metaRows := make([]fetchedProjMeta, 0, len(manifestPIDs))
	projReasons := make(map[string]string, len(manifestPIDs))
	srcSet := map[string]struct{}{}
	chunkedSrcSet := map[string]struct{}{}
	var nestedSeedIDs []string

	frontier := manifestPIDs
	for depth := 0; len(frontier) > 0 && depth <= 16; depth++ {
		for _, pid := range frontier {
			if _, seen := seenChainPID[pid]; !seen {
				seenChainPID[pid] = struct{}{}
				chainProjIDs = append(chainProjIDs, pid)
			}
		}
		var pRows pgx.Rows
		if hasChunkSchema {
			pRows, err = tx.Query(ctx, `
				SELECT u.pid,
				       (p.projection_id IS NOT NULL) AS has_proj,
				       COALESCE(p.source_id, ''), p.parent_projection_id,
				       COALESCE(p.byte_start, 0)::int4, COALESCE(p.byte_end, 0)::int4, COALESCE(p.digest, ''::bytea),
				       p.xmin, p.cmin, p.ctid,
				       (s.source_id IS NOT NULL) AS has_src,
				       COALESCE(s.withdrawn, true) AS withdrawn,
				       s.xmin, s.cmin, s.ctid,
				       COALESCE(s.storage_mode, 'inline'),
				       COALESCE(s.body_bytes, -1)::int4,
				       (s.body IS NULL) AS body_is_null,
				       COALESCE(s.body_sha256, ''::bytea)
				FROM unnest($2::text[]) AS u(pid)
				LEFT JOIN pm_projections p ON p.scope = $1 AND p.projection_id = u.pid
				LEFT JOIN pm_sources s ON s.scope = p.scope AND s.source_id = p.source_id`,
				binFmtGuardProjFetchChunk, s.scope, frontier)
		} else {
			pRows, err = tx.Query(ctx, `
				SELECT u.pid,
				       (p.projection_id IS NOT NULL) AS has_proj,
				       COALESCE(p.source_id, ''), p.parent_projection_id,
				       COALESCE(p.byte_start, 0)::int4, COALESCE(p.byte_end, 0)::int4, COALESCE(p.digest, ''::bytea),
				       p.xmin, p.cmin, p.ctid,
				       (s.source_id IS NOT NULL) AS has_src,
				       COALESCE(s.withdrawn, true) AS withdrawn,
				       s.xmin, s.cmin, s.ctid,
				       (s.body IS NULL) AS body_is_null
				FROM unnest($2::text[]) AS u(pid)
				LEFT JOIN pm_projections p ON p.scope = $1 AND p.projection_id = u.pid
				LEFT JOIN pm_sources s ON s.scope = p.scope AND s.source_id = p.source_id`,
				binFmtGuardProjFetchLegacy, s.scope, frontier)
		}
		if err != nil {
			return nil, err
		}
		minPCols := 16
		if hasChunkSchema {
			minPCols = 19
		}
		var nextFrontier []string
		nextSeen := map[string]struct{}{}
		for pRows.Next() {
			rv := pRows.RawValues()
			if len(rv) < minPCols {
				continue
			}
			pid := string(rv[0])
			hasProj := len(rv[1]) == 1 && rv[1][0] != 0
			if !hasProj {
				chainProjSlotMap[pid] = exactProjSlotProof{exists: false}
				if depth == 0 {
					projReasons[pid] = "missing"
				}
				continue
			}
			pTup, _ := decodeExactTupleMVCC(rv[7], rv[8], rv[9])
			chainProjSlotMap[pid] = exactProjSlotProof{exists: true, tuple: pTup}

			srcID := string(rv[2])
			hasParent := rv[3] != nil
			parentID := string(rv[3])
			hasSrc := len(rv[10]) == 1 && rv[10][0] != 0
			srcSet[srcID] = struct{}{}
			if hasChunkSchema && hasSrc && string(rv[15]) == pgstore.SourceStorageChunked {
				chunkedSrcSet[srcID] = struct{}{}
			}

			if hasParent {
				if depth == 0 {
					nestedSeedIDs = append(nestedSeedIDs, pid)
				}
				if _, seen := seenChainPID[parentID]; !seen {
					if _, qd := nextSeen[parentID]; !qd {
						nextSeen[parentID] = struct{}{}
						nextFrontier = append(nextFrontier, parentID)
					}
				}
				continue
			}
			if depth > 0 {
				// Ancestor reached root; pm_projection_reason on nestedSeedIDs verifies full chain,
				// while chainProjSlotMap + srcSet track its exact MVCC dependencies!
				continue
			}

			bStart, _ := decodeInt32BE(rv[4])
			bEnd, _ := decodeInt32BE(rv[5])
			withdrawn := len(rv[11]) == 1 && rv[11][0] != 0
			var sTup exactTupleMVCC
			if hasSrc {
				sTup, _ = decodeExactTupleMVCC(rv[12], rv[13], rv[14])
			}
			mr := fetchedProjMeta{
				pid:       pid,
				srcID:     srcID,
				start:     int(bStart),
				end:       int(bEnd),
				digest:    append([]byte(nil), rv[6]...),
				pTuple:    pTup,
				hasSrc:    hasSrc,
				withdrawn: withdrawn,
				sTuple:    sTup,
			}
			if hasChunkSchema {
				mr.storageMode = string(rv[15])
				bBytes, _ := decodeInt32BE(rv[16])
				mr.bodyBytes = int(bBytes)
				mr.bodyIsNull = len(rv[17]) == 1 && rv[17][0] != 0
				mr.bodySHA = append([]byte(nil), rv[18]...)
			} else {
				mr.storageMode = pgstore.SourceStorageInline
				mr.bodyBytes = -1
				mr.bodyIsNull = len(rv[15]) == 1 && rv[15][0] != 0
			}
			metaRows = append(metaRows, mr)
		}
		pRows.Close()
		if err := pRows.Err(); err != nil {
			return nil, err
		}
		frontier = nextFrontier
	}

	sort.Strings(chainProjIDs)
	chainProjSlots := make([]exactProjSlotProof, len(chainProjIDs))
	for i, pid := range chainProjIDs {
		chainProjSlots[i] = chainProjSlotMap[pid]
	}

	rootReasons, err := s.verifyFetchedRootProjections(ctx, tx, metaRows)
	if err != nil {
		return nil, err
	}
	for pid, r := range rootReasons {
		projReasons[pid] = r
	}

	if len(nestedSeedIDs) > 0 {
		nrows, err := tx.Query(ctx, `
			SELECT pid, COALESCE(pm_projection_reason($1, pid), '')
			FROM unnest($2::text[]) AS pid`, s.scope, nestedSeedIDs)
		if err != nil {
			return nil, err
		}
		for nrows.Next() {
			var pid, r string
			if err := nrows.Scan(&pid, &r); err != nil {
				nrows.Close()
				return nil, err
			}
			projReasons[pid] = r
		}
		nrows.Close()
		if err := nrows.Err(); err != nil {
			return nil, err
		}
	}

	// Capture exact per-row MVCC proofs for referenced pm_sources and chunked sources.
	sourceIDs := make([]string, 0, len(srcSet))
	for sid := range srcSet {
		sourceIDs = append(sourceIDs, sid)
	}
	sort.Strings(sourceIDs)

	var sourceSlots []exactGuardSourceSlot
	if len(sourceIDs) > 0 {
		binSrcFmt := pgx.QueryResultFormats{
			pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.TextFormatCode,
			pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
			pgx.BinaryFormatCode, pgx.BinaryFormatCode, pgx.BinaryFormatCode,
		}
		var srcRows pgx.Rows
		if hasChunkSchema {
			srcRows, err = tx.Query(ctx, `
				SELECT (s.source_id IS NOT NULL), COALESCE(s.withdrawn, false), COALESCE(s.storage_mode, 'inline'),
				       COALESCE(s.body_bytes, -1)::int4, (s.body IS NULL), COALESCE(s.body_sha256, ''::bytea),
				       s.xmin, s.cmin, s.ctid
				FROM unnest($2::text[]) WITH ORDINALITY AS u(sid, ord)
				LEFT JOIN pm_sources s ON s.scope = $1 AND s.source_id = u.sid
				ORDER BY u.ord ASC`, binSrcFmt, s.scope, sourceIDs)
		} else {
			srcRows, err = tx.Query(ctx, `
				SELECT (s.source_id IS NOT NULL), COALESCE(s.withdrawn, false), 'inline'::text,
				       -1::int4, (s.body IS NULL), ''::bytea,
				       s.xmin, s.cmin, s.ctid
				FROM unnest($2::text[]) WITH ORDINALITY AS u(sid, ord)
				LEFT JOIN pm_sources s ON s.scope = $1 AND s.source_id = u.sid
				ORDER BY u.ord ASC`, binSrcFmt, s.scope, sourceIDs)
		}
		if err != nil {
			return nil, err
		}
		sourceSlots = make([]exactGuardSourceSlot, 0, len(sourceIDs))
		for srcRows.Next() {
			rv := srcRows.RawValues()
			if len(rv) < 9 {
				continue
			}
			exists := len(rv[0]) == 1 && rv[0][0] != 0
			if !exists {
				sourceSlots = append(sourceSlots, exactGuardSourceSlot{exists: false})
				continue
			}
			withdrawn := len(rv[1]) == 1 && rv[1][0] != 0
			bBytes, _ := decodeInt32BE(rv[3])
			bNull := len(rv[4]) == 1 && rv[4][0] != 0
			tup, _ := decodeExactTupleMVCC(rv[6], rv[7], rv[8])
			sp := exactGuardSourceSlot{
				exists:      true,
				withdrawn:   withdrawn,
				storageMode: string(rv[2]),
				bodyBytes:   int(bBytes),
				bodyIsNull:  bNull,
				tuple:       tup,
			}
			if len(rv[5]) == 32 {
				sp.hasBodySHA = true
				copy(sp.bodySHA[:], rv[5])
			}
			sourceSlots = append(sourceSlots, sp)
		}
		srcRows.Close()
		if err := srcRows.Err(); err != nil {
			return nil, err
		}
	}

	chunkedSourceIDs := make([]string, 0, len(chunkedSrcSet))
	for sid := range chunkedSrcSet {
		chunkedSourceIDs = append(chunkedSourceIDs, sid)
	}
	sort.Strings(chunkedSourceIDs)

	var chunkRefs []exactChunkRefProof
	if hasChunkSchema && len(chunkedSourceIDs) > 0 {
		cRows, err := tx.Query(ctx, `
			SELECT u.ord::int4, r.chunk_idx::int4, r.byte_start::int4, r.byte_end::int4, r.chunk_sha256,
			       r.xmin, r.cmin, r.ctid,
			       COALESCE(c.byte_length, -1)::int4,
			       c.xmin, c.cmin, c.ctid
			FROM unnest($2::text[]) WITH ORDINALITY AS u(sid, ord)
			JOIN pm_source_chunk_refs r ON r.scope = $1 AND r.source_id = u.sid
			LEFT JOIN pm_source_chunks c ON c.scope = r.scope AND c.chunk_sha256 = r.chunk_sha256
			ORDER BY u.ord ASC, r.chunk_idx ASC`, binFmt12ChunkRefs, s.scope, chunkedSourceIDs)
		if err != nil {
			return nil, err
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
			return nil, err
		}
	}

	records := make([]guard.Record, len(entries))
	for i := range entries {
		dr := docRev{doc: entries[i].anchor.Doc, rev: entries[i].anchor.Revision}
		isValid := false
		if revHasEntryManifest[dr] {
			if entries[i].hasFirstPID {
				if r, ok := projReasons[entries[i].firstPID]; ok && r == "" {
					allOK := true
					for _, pid := range entries[i].extraPIDs {
						if r2, ok2 := projReasons[pid]; !ok2 || r2 != "" {
							allOK = false
							break
						}
					}
					isValid = allOK
				}
			}
		} else if revExists[dr] {
			pids := revProjs[dr]
			if len(pids) > 0 {
				allOK := true
				for _, pid := range pids {
					if r2, ok2 := projReasons[pid]; !ok2 || r2 != "" {
						allOK = false
						break
					}
				}
				isValid = allOK
			}
		}
		records[i] = guard.Record{
			ID:    entries[i].anchor.Doc,
			Text:  entries[i].body,
			Valid: isValid,
		}
	}
	if prof != nil {
		prof.ReasonsUs = time.Since(tr).Microseconds()
	}

	// Read active head links + exact link MVCC tuples in canonical order.
	tl := time.Now()
	lRows, err := tx.Query(ctx, `
		SELECT l.doc_id, l.kind, l.dst_doc, l.xmin, l.cmin, l.ctid
		FROM pm_links l
		JOIN pm_documents d ON d.scope = l.scope AND d.doc_id = l.doc_id AND d.head_revision = l.revision
		WHERE l.scope = $1
		ORDER BY l.doc_id ASC, l.src_eid ASC, l.kind ASC, l.dst_doc ASC, l.dst_revision ASC, l.dst_eid ASC`,
		binFmtGuardLinksCold, s.scope)
	if err != nil {
		return nil, err
	}
	var links []guard.Link
	var linkTuples []exactTupleMVCC
	for lRows.Next() {
		rv := lRows.RawValues()
		if len(rv) < 6 {
			continue
		}
		lt, okT := decodeExactTupleMVCC(rv[3], rv[4], rv[5])
		if !okT {
			continue
		}
		links = append(links, guard.Link{
			Source: string(rv[0]),
			Kind:   string(rv[1]),
			Target: string(rv[2]),
		})
		linkTuples = append(linkTuples, lt)
	}
	lRows.Close()
	if err := lRows.Err(); err != nil {
		return nil, err
	}
	if prof != nil {
		prof.LinksUs = time.Since(tl).Microseconds()
	}

	return &exactGuardMVCCProof{
		docEntryPairs:     docEntryPairs,
		emTuples:          emTuples,
		fallbackDocs:      fallbackDocs,
		fallbackRevTuples: fallbackRevTuples,
		fallbackManTuples: fallbackManTuples,
		chainProjIDs:      chainProjIDs,
		chainProjSlots:    chainProjSlots,
		sourceIDs:         sourceIDs,
		sourceSlots:       sourceSlots,
		hasChunkSchema:    hasChunkSchema,
		chunkedSourceIDs:  chunkedSourceIDs,
		chunkRefs:         chunkRefs,
		linkTuples:        linkTuples,
		records:           records,
		links:             links,
	}, nil
}
