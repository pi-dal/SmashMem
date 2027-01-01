package store

import (
	"cmp"
	"context"
	"crypto/sha256"
	"hash"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/jackc/pgx/v5"
)

const (
	coldDirectSmallThreshold = 64
	coldHintSampleSize       = 64
	coldPKFetchBatchSize     = 1024
	coldChunkFetchBatchSize  = 512
	coldParallelBytesMin     = 256 * 1024
	coldParallelJobsMin      = 256
)

var (
	binFmt7ArtCold = pgx.QueryResultFormats{
		pgx.TextFormatCode,   // kind
		pgx.TextFormatCode,   // COALESCE(projection_id, '')
		pgx.BinaryFormatCode, // xmin
		pgx.BinaryFormatCode, // cmin
		pgx.BinaryFormatCode, // ctid
		pgx.BinaryFormatCode, // COALESCE(body_sha256, ''::bytea)
		pgx.TextFormatCode,   // inline smash candidate tool_call body (or '')
	}
	binFmt9ProjCold = pgx.QueryResultFormats{
		pgx.TextFormatCode,   // projection_id
		pgx.TextFormatCode,   // source_id
		pgx.TextFormatCode,   // parent_projection_id (nil in RawValues iff SQL NULL)
		pgx.BinaryFormatCode, // byte_start::int4
		pgx.BinaryFormatCode, // byte_end::int4
		pgx.BinaryFormatCode, // digest
		pgx.BinaryFormatCode, // xmin
		pgx.BinaryFormatCode, // cmin
		pgx.BinaryFormatCode, // ctid
	}
	binFmt10SrcCold = pgx.QueryResultFormats{
		pgx.TextFormatCode,   // source_id
		pgx.BinaryFormatCode, // withdrawn
		pgx.TextFormatCode,   // COALESCE(storage_mode, 'inline')
		pgx.BinaryFormatCode, // COALESCE(body_bytes, -1)::int4
		pgx.BinaryFormatCode, // (body IS NULL)
		pgx.BinaryFormatCode, // COALESCE(body_sha256, ''::bytea)
		pgx.BinaryFormatCode, // xmin
		pgx.BinaryFormatCode, // cmin
		pgx.BinaryFormatCode, // ctid
		pgx.BinaryFormatCode, // inline body when storage_mode='inline' and not withdrawn
	}
	binFmt2BytesCold = pgx.QueryResultFormats{
		pgx.BinaryFormatCode,
		pgx.BinaryFormatCode,
	}
	binFmt2BytesTextCold = pgx.QueryResultFormats{
		pgx.BinaryFormatCode, // body_sha256
		pgx.TextFormatCode,   // body
	}
)

func cmpTupleCTID(a, b exactTupleMVCC) int {
	if c := cmp.Compare(a.block, b.block); c != 0 {
		return c
	}
	return cmp.Compare(a.offset, b.offset)
}

type coldRawProjSpan struct {
	pidEnd    int
	parentEnd int
	srcIdx    int32
	start     int32
	end       int32
	digestLen uint8
	hasParent bool
	digest    [32]byte
}

type coldProjSourceTuple struct {
	srcIdx int32
	tup    exactTupleMVCC
}

type coldProjNode struct {
	pid        string
	sourceID   string
	parentID   string
	start      int32
	end        int32
	sourceOrd  int32
	digestLen  uint8
	hasParent  bool
	seenDirect bool
	visited    bool
	isAncestor bool
	digest     [32]byte
}

type coldProjVerifyJob struct {
	sourceOrd   int32
	start       int32
	end         int32
	firstRefPos int32 // -1 for inline sources
	lastRefPos  int32 // -1 for inline sources
	digest      [32]byte
}

type coldSourceChunkLayout struct {
	refStart    int32
	refEnd      int32
	monotonic   bool
	uniformStep int32 // >0 when contiguous 0..bodyBytes fixed-step chunks with valid cByteLen & hasChunk
}

// coldVerifySessionTx performs full single-snapshot Repeatable Read Visible_T + W^up_T
// verification for a session when no warm exactSessionMVCCProof hit is available.
//
// Invariants preserved:
//   - Executes strictly inside caller's ReadOnly Repeatable Read snapshot tx (zero extra DB connections).
//   - Exact 1-to-1 SHA-256 verification of every overlapped chunk and every direct + ancestor projection span.
//   - Exact 1-to-1 MVCC tuple capture (xmin, cmin, ctid) for pm_hg_artifacts, pm_sources,
//     pm_projections, pm_source_chunk_refs, and pm_source_chunks (never approximate fingerprints,
//     never cached allow verdicts).
//   - Fail-closed on empty/missing projections, ancestor depth >= 16 or cycles, missing/withdrawn/drifted
//     sources, non-contiguous/tampered shared chunks, and unhealthy Layer-D W^up_T citing closures.
func (s *Store) coldVerifySessionTx(
	ctx context.Context,
	tx pgx.Tx,
	sessionID string,
	hasReuse bool,
	prof *SessionStageProfile,
) (sessionArtifactStats, error) {
	tc := time.Now()

	hasChunkSchema, err := s.hasSourceChunkSchemaCached(ctx, tx)
	if err != nil {
		return sessionArtifactStats{}, err
	}

	// 1. Single binary-format scan of pm_hg_artifacts collecting exact counts, projection IDs
	// into one contiguous string buffer, exact MVCC tuples, and deduplicated tool_call body_sha256
	// counts (avoiding any full scan or TOAST decompression of non-tool_call pm_artifact_bodies).
	var artSQL string
	if hasReuse {
		artSQL = `
			SELECT kind, COALESCE(projection_id, ''), xmin, cmin, ctid,
			       COALESCE(body_sha256, ''::bytea),
			       CASE
			           WHEN kind = 'tool_call' AND body IS NOT NULL AND (body ILIKE '%smash_%' OR body ILIKE '%smashmem%')
			           THEN body
			           ELSE ''
			       END
			FROM pm_hg_artifacts
			WHERE scope = $1 AND session_id = $2`
	} else {
		artSQL = `
			SELECT kind, COALESCE(projection_id, ''), xmin, cmin, ctid,
			       ''::bytea,
			       CASE
			           WHEN kind = 'tool_call' AND body IS NOT NULL AND (body ILIKE '%smash_%' OR body ILIKE '%smashmem%')
			           THEN body
			           ELSE ''
			       END
			FROM pm_hg_artifacts
			WHERE scope = $1 AND session_id = $2`
	}

	arows, err := tx.Query(ctx, artSQL, binFmt7ArtCold, s.scope, sessionID)
	if err != nil {
		return sessionArtifactStats{}, err
	}

	var stats sessionArtifactStats
	artTuples := make([]exactTupleMVCC, 0, 256)
	artPIDBytes := make([]byte, 0, 4096)
	artPIDEnds := make([]int, 0, 256)
	var toolSHACounts map[[32]byte]int

	for arows.Next() {
		rv := arows.RawValues()
		if len(rv) < 7 {
			continue
		}
		stats.totalSteps++
		isToolCall := string(rv[0]) == "tool_call"
		if isToolCall || string(rv[0]) == "tool_return" {
			stats.toolCount++
		} else {
			stats.msgCount++
		}
		if len(rv[1]) == 0 {
			stats.emptyProjCount++
		} else if stats.emptyProjCount == 0 {
			artPIDBytes = append(artPIDBytes, rv[1]...)
			artPIDEnds = append(artPIDEnds, len(artPIDBytes))
		}
		if isToolCall && stats.emptyProjCount == 0 {
			if hasReuse && len(rv[5]) == 32 {
				var bsha [32]byte
				copy(bsha[:], rv[5])
				if toolSHACounts == nil {
					toolSHACounts = make(map[[32]byte]int, 64)
				}
				toolSHACounts[bsha]++
			}
			if len(rv[6]) > 0 && IsSmashMemToolCall("", string(rv[6])) {
				stats.smashStepCount++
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
	slices.SortFunc(artTuples, cmpTupleCTID)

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

	artPIDBlob := string(artPIDBytes)
	artPIDAt := func(i int) string {
		start := 0
		if i > 0 {
			start = artPIDEnds[i-1]
		}
		return artPIDBlob[start:artPIDEnds[i]]
	}
	nArts := len(artPIDEnds)

	// 2. Load pm_projections once in binary format (simultaneously capturing projTuples for hinted sources)
	// and walk direct + ancestor projection chains in memory up to depth < 16.
	internedSources := make([]string, 0, 16)
	sourceIdxByName := make(map[string]int32, 16)
	internSource := func(b []byte) (string, int32) {
		if idx, ok := sourceIdxByName[string(b)]; ok {
			return internedSources[idx], idx
		}
		s := string(b)
		idx := int32(len(internedSources))
		internedSources = append(internedSources, s)
		sourceIdxByName[s] = idx
		return s, idx
	}

	var nodes []coldProjNode
	var pidToIdx map[string]int32
	hintedSourceSet := make(map[string]bool, 16)
	var hintedProjTuples []coldProjSourceTuple

	appendProjRowsFromQuery := func(prows pgx.Rows, recordTuples bool, capHint int) error {
		defer prows.Close()
		rawSpans := make([]coldRawProjSpan, 0, capHint)
		strBytes := make([]byte, 0, capHint*22)
		if recordTuples && hintedProjTuples == nil {
			hintedProjTuples = make([]coldProjSourceTuple, 0, capHint)
		}
		for prows.Next() {
			rv := prows.RawValues()
			if len(rv) < 9 {
				continue
			}
			_, srcIdx := internSource(rv[1])
			bStart, okS := decodeInt32BE(rv[3])
			bEnd, okE := decodeInt32BE(rv[4])
			tup, okT := decodeExactTupleMVCC(rv[6], rv[7], rv[8])
			if !okS || !okE || !okT {
				continue
			}
			strBytes = append(strBytes, rv[0]...)
			pidEnd := len(strBytes)
			hasParent := rv[2] != nil
			if hasParent {
				strBytes = append(strBytes, rv[2]...)
			}
			parentEnd := len(strBytes)

			sp := coldRawProjSpan{
				pidEnd:    pidEnd,
				parentEnd: parentEnd,
				srcIdx:    srcIdx,
				start:     bStart,
				end:       bEnd,
				hasParent: hasParent,
			}
			if len(rv[5]) == 32 {
				sp.digestLen = 32
				copy(sp.digest[:], rv[5])
			} else if len(rv[5]) > 0 {
				sp.digestLen = uint8(min(len(rv[5]), 255))
			}
			rawSpans = append(rawSpans, sp)
			if recordTuples {
				hintedProjTuples = append(hintedProjTuples, coldProjSourceTuple{
					srcIdx: srcIdx,
					tup:    tup,
				})
			}
		}
		prows.Close()
		if err := prows.Err(); err != nil {
			return err
		}
		if len(rawSpans) == 0 {
			return nil
		}

		blob := string(strBytes)
		if nodes == nil {
			nodes = make([]coldProjNode, 0, len(rawSpans))
			pidToIdx = make(map[string]int32, len(rawSpans))
		} else {
			nodes = slices.Grow(nodes, len(rawSpans))
		}
		prevEnd := 0
		for _, sp := range rawSpans {
			pid := blob[prevEnd:sp.pidEnd]
			parentID := ""
			if sp.hasParent && sp.parentEnd > sp.pidEnd {
				parentID = blob[sp.pidEnd:sp.parentEnd]
			}
			prevEnd = sp.parentEnd
			if _, exists := pidToIdx[pid]; exists {
				continue
			}
			idx := int32(len(nodes))
			nodes = append(nodes, coldProjNode{
				pid:       pid,
				sourceID:  internedSources[sp.srcIdx],
				parentID:  parentID,
				hasParent: sp.hasParent,
				start:     sp.start,
				end:       sp.end,
				digestLen: sp.digestLen,
				digest:    sp.digest,
			})
			pidToIdx[pid] = idx
		}
		return nil
	}

	fetchMissingByPIDs := func(missing []string) error {
		for off := 0; off < len(missing); off += coldPKFetchBatchSize {
			batch := missing[off:min(off+coldPKFetchBatchSize, len(missing))]
			prows, qErr := tx.Query(ctx, `
				SELECT projection_id, source_id, parent_projection_id,
				       byte_start::int4, byte_end::int4, digest,
				       xmin, cmin, ctid
				FROM pm_projections
				WHERE scope = $1 AND projection_id = ANY($2)`,
				binFmt9ProjCold, s.scope, batch)
			if qErr != nil {
				return qErr
			}
			if err := appendProjRowsFromQuery(prows, false, len(batch)); err != nil {
				return err
			}
		}
		return nil
	}

	if nArts <= coldDirectSmallThreshold {
		seenSample := make(map[string]struct{}, nArts)
		directUnique := make([]string, 0, nArts)
		for i := 0; i < nArts; i++ {
			pid := artPIDAt(i)
			if _, dup := seenSample[pid]; !dup {
				seenSample[pid] = struct{}{}
				directUnique = append(directUnique, pid)
			}
		}
		if pidToIdx == nil {
			pidToIdx = make(map[string]int32, len(directUnique))
		}
		if err := fetchMissingByPIDs(directUnique); err != nil {
			return sessionArtifactStats{}, err
		}
	} else {
		samplePIDs := make([]string, 0, coldHintSampleSize+2)
		samplePIDs = append(samplePIDs, artPIDAt(0))
		step := max(1, nArts/coldHintSampleSize)
		for idx := step; idx < nArts-1; idx += step {
			samplePIDs = append(samplePIDs, artPIDAt(idx))
		}
		samplePIDs = append(samplePIDs, artPIDAt(nArts-1))

		hrows, qErr := tx.Query(ctx, `
			SELECT DISTINCT source_id
			FROM pm_projections
			WHERE scope = $1 AND projection_id = ANY($2)`, s.scope, samplePIDs)
		if qErr != nil {
			return sessionArtifactStats{}, qErr
		}
		hintSources := make([]string, 0, 16)
		for hrows.Next() {
			var sid string
			if err := hrows.Scan(&sid); err != nil {
				hrows.Close()
				return sessionArtifactStats{}, err
			}
			hintSources = append(hintSources, sid)
			hintedSourceSet[sid] = true
		}
		hrows.Close()
		if err := hrows.Err(); err != nil {
			return sessionArtifactStats{}, err
		}

		if len(hintSources) > 0 {
			prows, pErr := tx.Query(ctx, `
				SELECT projection_id, source_id, parent_projection_id,
				       byte_start::int4, byte_end::int4, digest,
				       xmin, cmin, ctid
				FROM pm_projections
				WHERE scope = $1 AND source_id = ANY($2)`,
				binFmt9ProjCold, s.scope, hintSources)
			if pErr != nil {
				return sessionArtifactStats{}, pErr
			}
			if err := appendProjRowsFromQuery(prows, true, nArts); err != nil {
				return sessionArtifactStats{}, err
			}
		}
		if pidToIdx == nil {
			pidToIdx = make(map[string]int32, nArts)
		}

		var missingDirect []string
		var missingDirectSet map[string]struct{}
		for i := 0; i < nArts; i++ {
			pid := artPIDAt(i)
			if _, ok := pidToIdx[pid]; !ok {
				if missingDirectSet == nil {
					missingDirectSet = make(map[string]struct{}, 64)
				}
				if _, dup := missingDirectSet[pid]; !dup {
					missingDirectSet[pid] = struct{}{}
					missingDirect = append(missingDirect, pid)
				}
			}
		}
		if len(missingDirect) > 0 {
			if err := fetchMissingByPIDs(missingDirect); err != nil {
				return sessionArtifactStats{}, err
			}
		}
	}

	// Ensure any unhinted parent_projection_id ancestors up to 15 hops are fetched before walking chains.
	checkedNodes := 0
	for hop := 0; hop < 15 && checkedNodes < len(nodes); hop++ {
		limit := len(nodes)
		var missingParents []string
		var missingSet map[string]struct{}
		for i := checkedNodes; i < limit; i++ {
			if !nodes[i].hasParent {
				continue
			}
			parentID := nodes[i].parentID
			if _, ok := pidToIdx[parentID]; !ok {
				if missingSet == nil {
					missingSet = make(map[string]struct{}, 16)
				}
				if _, dup := missingSet[parentID]; !dup {
					missingSet[parentID] = struct{}{}
					missingParents = append(missingParents, parentID)
				}
			}
		}
		checkedNodes = limit
		if len(missingParents) == 0 {
			break
		}
		beforeLen := len(nodes)
		if err := fetchMissingByPIDs(missingParents); err != nil {
			return sessionArtifactStats{}, err
		}
		if len(nodes) == beforeLen {
			// Remaining missing parents do not exist in pm_projections; chain walk will fail closed if reached.
			break
		}
	}

	// Walk every session artifact's projection chain (depth 0..15; depth >= 16 or missing node fails closed).
	// Only SQL NULL (hasParent == false) terminates a chain; non-NULL empty string ('') is resolved by ID ''.
	visitedCount := 0
	for i := 0; i < nArts; i++ {
		pid := artPIDAt(i)
		idx, ok := pidToIdx[pid]
		if !ok {
			return sessionArtifactStats{}, ErrThreadWithheld
		}
		cur := &nodes[idx]
		if cur.seenDirect {
			continue
		}
		cur.seenDirect = true
		if cur.digestLen == 32 {
			stats.m0Anchored = true
		}
		if !cur.visited {
			cur.visited = true
			visitedCount++
		}
		depth := 0
		for cur.hasParent {
			depth++
			if depth >= 16 {
				return sessionArtifactStats{}, ErrThreadWithheld
			}
			pIdx, exists := pidToIdx[cur.parentID]
			if !exists {
				return sessionArtifactStats{}, ErrThreadWithheld
			}
			cur = &nodes[pIdx]
			cur.isAncestor = true
			if !cur.visited {
				cur.visited = true
				visitedCount++
			}
		}
	}

	// Collect exact sorted sourceIDs and ancestorIDs from visited chain projections only.
	actualSrcIdxUsed := make([]bool, len(internedSources))
	var ancestorIDs []string
	for i := range nodes {
		if !nodes[i].visited {
			continue
		}
		actualSrcIdxUsed[sourceIdxByName[nodes[i].sourceID]] = true
		if nodes[i].isAncestor {
			ancestorIDs = append(ancestorIDs, nodes[i].pid)
		}
	}
	slices.Sort(ancestorIDs)

	sourceIDs := make([]string, 0, len(internedSources))
	for idx, used := range actualSrcIdxUsed {
		if used {
			sourceIDs = append(sourceIDs, internedSources[idx])
		}
	}
	slices.Sort(sourceIDs)

	sourceOrdByName := make(map[string]int32, len(sourceIDs))
	for ord, sid := range sourceIDs {
		sourceOrdByName[sid] = int32(ord)
	}
	for i := range nodes {
		if nodes[i].visited {
			nodes[i].sourceOrd = sourceOrdByName[nodes[i].sourceID]
		}
	}

	// Assemble exact projTuples across all backing sourceIDs.
	projTuples := make([]exactTupleMVCC, 0, max(visitedCount, len(hintedProjTuples)))
	for _, pt := range hintedProjTuples {
		if actualSrcIdxUsed[pt.srcIdx] {
			projTuples = append(projTuples, pt.tup)
		}
	}
	var unhintedSources []string
	for _, sid := range sourceIDs {
		if !hintedSourceSet[sid] {
			unhintedSources = append(unhintedSources, sid)
		}
	}
	if len(unhintedSources) > 0 {
		pRows, err := tx.Query(ctx, `
			SELECT xmin, cmin, ctid
			FROM pm_projections
			WHERE scope = $1 AND source_id = ANY($2)`, binFmt3, s.scope, unhintedSources)
		if err != nil {
			return sessionArtifactStats{}, err
		}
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
	}
	slices.SortFunc(projTuples, cmpTupleCTID)

	// 3. Query pm_sources once in binary format (capturing exactSourceProof + inline source bodies).
	var srcRows pgx.Rows
	if hasChunkSchema {
		srcRows, err = tx.Query(ctx, `
			SELECT source_id, withdrawn, COALESCE(storage_mode, 'inline'),
			       COALESCE(body_bytes, -1)::int4, (body IS NULL), COALESCE(body_sha256, ''::bytea),
			       xmin, cmin, ctid,
			       CASE WHEN COALESCE(storage_mode, 'inline') = 'inline' AND NOT withdrawn THEN body ELSE NULL END
			FROM pm_sources
			WHERE scope = $1 AND source_id = ANY($2)
			ORDER BY source_id ASC`, binFmt10SrcCold, s.scope, sourceIDs)
	} else {
		srcRows, err = tx.Query(ctx, `
			SELECT source_id, withdrawn, 'inline'::text,
			       -1::int4, (body IS NULL), ''::bytea,
			       xmin, cmin, ctid,
			       CASE WHEN NOT withdrawn THEN body ELSE NULL END
			FROM pm_sources
			WHERE scope = $1 AND source_id = ANY($2)
			ORDER BY source_id ASC`, binFmt10SrcCold, s.scope, sourceIDs)
	}
	if err != nil {
		return sessionArtifactStats{}, err
	}

	sources := make([]exactSourceProof, 0, len(sourceIDs))
	inlineBodies := make([][]byte, len(sourceIDs))
	anyWithdrawn := false
	hasChunkedSrc := false
	sourceInvalid := false

	for srcRows.Next() {
		rv := srcRows.RawValues()
		if len(rv) < 10 {
			sourceInvalid = true
			continue
		}
		ord := len(sources)
		if ord >= len(sourceIDs) {
			sourceInvalid = true
			continue
		}
		if len(rv[1]) == 1 && rv[1][0] != 0 {
			anyWithdrawn = true
		}
		bBytes, okB := decodeInt32BE(rv[3])
		bNull := len(rv[4]) == 1 && rv[4][0] != 0
		tup, okT := decodeExactTupleMVCC(rv[6], rv[7], rv[8])
		if !okB || !okT {
			sourceInvalid = true
		}
		sp := exactSourceProof{
			sourceID:    string(rv[0]),
			storageMode: string(rv[2]),
			bodyBytes:   int(bBytes),
			bodyIsNull:  bNull,
			tuple:       tup,
		}
		if sp.sourceID != sourceIDs[ord] {
			sourceInvalid = true
		}
		if len(rv[5]) == 32 {
			sp.hasBodySHA = true
			copy(sp.bodySHA[:], rv[5])
		} else if len(rv[5]) != 0 {
			sourceInvalid = true
		}

		if !anyWithdrawn {
			switch sp.storageMode {
			case pgstore.SourceStorageInline:
				if sp.bodyIsNull || rv[9] == nil {
					sourceInvalid = true
				} else {
					inlineBodies[ord] = append([]byte(nil), rv[9]...)
				}
			case pgstore.SourceStorageChunked:
				if !hasChunkSchema || !sp.bodyIsNull || sp.bodyBytes < 0 || !sp.hasBodySHA {
					sourceInvalid = true
				} else {
					hasChunkedSrc = true
				}
			default:
				sourceInvalid = true
			}
		}
		sources = append(sources, sp)
	}
	srcRows.Close()
	if err := srcRows.Err(); err != nil {
		return sessionArtifactStats{}, err
	}
	if anyWithdrawn || sourceInvalid || len(sources) != len(sourceIDs) {
		return sessionArtifactStats{}, ErrThreadWithheld
	}

	// 4. Query pm_source_chunk_refs LEFT JOIN pm_source_chunks once in binary format, building both
	// exactChunkRefProof and per-source chunk layouts without any duplicate SQL query or text decoding.
	var chunkRefs []exactChunkRefProof
	layouts := make([]coldSourceChunkLayout, len(sourceIDs))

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
		chunkRefs = make([]exactChunkRefProof, 0, 256)
		hasRefs := make([]bool, len(sourceIDs))
		badRefRow := false
		for cRows.Next() {
			rv := cRows.RawValues()
			if len(rv) < 12 {
				badRefRow = true
				continue
			}
			ord, ok0 := decodeInt32BE(rv[0])
			chunkIdx, ok1 := decodeInt32BE(rv[1])
			bStart, ok2 := decodeInt32BE(rv[2])
			bEnd, ok3 := decodeInt32BE(rv[3])
			cByteLen, ok4 := decodeInt32BE(rv[8])
			rTup, okR := decodeExactTupleMVCC(rv[5], rv[6], rv[7])
			if !ok0 || !ok1 || !ok2 || !ok3 || !ok4 || !okR || ord < 1 || int(ord) > len(sourceIDs) || len(rv[4]) != 32 {
				badRefRow = true
				continue
			}
			cp := exactChunkRefProof{
				sourceOrd: ord,
				chunkIdx:  chunkIdx,
				byteStart: bStart,
				byteEnd:   bEnd,
				cByteLen:  cByteLen,
				rTuple:    rTup,
			}
			copy(cp.chunkSHA[:], rv[4])
			if cTup, okC := decodeExactTupleMVCC(rv[9], rv[10], rv[11]); okC {
				cp.hasChunk = true
				cp.cTuple = cTup
			} else if rv[9] != nil || rv[10] != nil || rv[11] != nil {
				badRefRow = true
				continue
			}
			pos := int32(len(chunkRefs))
			chunkRefs = append(chunkRefs, cp)
			ord0 := int(ord - 1)
			if !hasRefs[ord0] {
				hasRefs[ord0] = true
				layouts[ord0].refStart = pos
			}
			layouts[ord0].refEnd = pos + 1
		}
		cRows.Close()
		if err := cRows.Err(); err != nil {
			return sessionArtifactStats{}, err
		}
		if badRefRow {
			return sessionArtifactStats{}, ErrThreadWithheld
		}

		for ord0, sp := range sources {
			if sp.storageMode != pgstore.SourceStorageChunked {
				continue
			}
			lay := &layouts[ord0]
			refs := chunkRefs[lay.refStart:lay.refEnd]
			if len(refs) == 0 {
				continue
			}
			mono := true
			uniformOK := sp.bodyBytes > 0
			step0 := refs[0].byteEnd - refs[0].byteStart
			if step0 <= 0 {
				uniformOK = false
			}
			var cursor int32
			for j := range refs {
				rm := &refs[j]
				if j > 0 && (rm.byteStart < refs[j-1].byteStart || rm.byteEnd < refs[j-1].byteEnd) {
					mono = false
				}
				if uniformOK {
					span := rm.byteEnd - rm.byteStart
					stepMatch := (j < len(refs)-1 && span == step0) || (j == len(refs)-1 && span > 0 && span <= step0)
					if rm.chunkIdx != int32(j) || rm.byteStart != cursor || !stepMatch || !rm.hasChunk || rm.cByteLen != span {
						uniformOK = false
					} else {
						cursor = rm.byteEnd
					}
				}
			}
			lay.monotonic = mono
			if uniformOK && int(cursor) == sp.bodyBytes {
				lay.uniformStep = step0
			}
		}
	}

	// 5. Build compact verification jobs for every visited projection, validating span bounds & chunk
	// contiguity identically to pm_projection_reason / pm_source_slice and marking overlapped chunk refs.
	verifyJobs := make([]coldProjVerifyJob, 0, visitedCount)
	var refOverlapDiff []int32
	if len(chunkRefs) > 0 {
		refOverlapDiff = make([]int32, len(chunkRefs)+1)
	}

	for i := range nodes {
		n := &nodes[i]
		if !n.visited {
			continue
		}
		if n.digestLen != 32 || n.start < 0 {
			return sessionArtifactStats{}, ErrThreadWithheld
		}
		sp := &sources[n.sourceOrd]
		if sp.storageMode == pgstore.SourceStorageInline {
			body := inlineBodies[n.sourceOrd]
			if n.end < n.start || int(n.end) > len(body) {
				return sessionArtifactStats{}, ErrThreadWithheld
			}
			verifyJobs = append(verifyJobs, coldProjVerifyJob{
				sourceOrd:   n.sourceOrd,
				start:       n.start,
				end:         n.end,
				firstRefPos: -1,
				lastRefPos:  -1,
				digest:      n.digest,
			})
			continue
		}

		// Chunked source projection
		if n.end <= n.start || int(n.end) > sp.bodyBytes {
			return sessionArtifactStats{}, ErrThreadWithheld
		}
		lay := layouts[n.sourceOrd]
		if lay.refEnd <= lay.refStart {
			return sessionArtifactStats{}, ErrThreadWithheld
		}

		var firstPos, lastPos int32
		if lay.uniformStep > 0 {
			firstPos = lay.refStart + (n.start / lay.uniformStep)
			lastPos = lay.refStart + ((n.end - 1) / lay.uniformStep)
		} else {
			refs := chunkRefs[lay.refStart:lay.refEnd]
			startIdx := 0
			if lay.monotonic {
				lo, hi := 0, len(refs)
				for lo < hi {
					mid := int(uint(lo+hi) >> 1)
					if refs[mid].byteEnd <= n.start {
						lo = mid + 1
					} else {
						hi = mid
					}
				}
				startIdx = lo
			}
			cursor := n.start
			prevChunkIdx := int32(-1)
			firstRel := int32(-1)
			lastRel := int32(-1)
			for j := startIdx; j < len(refs); j++ {
				rm := &refs[j]
				if rm.byteEnd <= n.start {
					continue
				}
				if rm.byteStart >= n.end {
					if lay.monotonic {
						break
					}
					continue
				}
				if prevChunkIdx >= 0 && rm.chunkIdx != prevChunkIdx+1 {
					return sessionArtifactStats{}, ErrThreadWithheld
				}
				if rm.byteStart > cursor || rm.byteEnd <= cursor {
					return sessionArtifactStats{}, ErrThreadWithheld
				}
				if !rm.hasChunk || rm.cByteLen != (rm.byteEnd-rm.byteStart) {
					return sessionArtifactStats{}, ErrThreadWithheld
				}
				if firstRel < 0 {
					firstRel = int32(j)
				}
				lastRel = int32(j)
				cursor = min(n.end, rm.byteEnd)
				prevChunkIdx = rm.chunkIdx
			}
			if firstRel < 0 || cursor != n.end {
				return sessionArtifactStats{}, ErrThreadWithheld
			}
			firstPos = lay.refStart + firstRel
			lastPos = lay.refStart + lastRel
		}

		refOverlapDiff[firstPos]++
		refOverlapDiff[lastPos+1]--
		verifyJobs = append(verifyJobs, coldProjVerifyJob{
			sourceOrd:   n.sourceOrd,
			start:       n.start,
			end:         n.end,
			firstRefPos: firstPos,
			lastRefPos:  lastPos,
			digest:      n.digest,
		})
	}

	// 6. Fetch unique overlapped pm_source_chunks into one contiguous arena and verify exact SHA-256
	// for every overlapped chunk and every visited projection window.
	var refToChunkID []int32
	var chunkData [][]byte

	if len(chunkRefs) > 0 {
		refToChunkID = make([]int32, len(chunkRefs))
		shaToChunkID := make(map[[32]byte]int32, 256)
		uniqueSHAs := make([][32]byte, 0, 256)
		expectedChunkLen := make([]int32, 0, 256)
		totalArenaBytes := 0

		var activeOverlap int32
		for pos := range chunkRefs {
			activeOverlap += refOverlapDiff[pos]
			if activeOverlap <= 0 {
				refToChunkID[pos] = -1
				continue
			}
			rm := &chunkRefs[pos]
			if !rm.hasChunk || rm.cByteLen <= 0 || rm.cByteLen != (rm.byteEnd-rm.byteStart) {
				return sessionArtifactStats{}, ErrThreadWithheld
			}
			cid, exists := shaToChunkID[rm.chunkSHA]
			if !exists {
				cid = int32(len(uniqueSHAs))
				shaToChunkID[rm.chunkSHA] = cid
				uniqueSHAs = append(uniqueSHAs, rm.chunkSHA)
				expectedChunkLen = append(expectedChunkLen, rm.cByteLen)
				totalArenaBytes += int(rm.cByteLen)
			} else if expectedChunkLen[cid] != rm.cByteLen {
				return sessionArtifactStats{}, ErrThreadWithheld
			}
			refToChunkID[pos] = cid
		}

		numUniqueChunks := len(uniqueSHAs)
		if numUniqueChunks > 0 {
			chunkArena := make([]byte, totalArenaBytes)
			chunkData = make([][]byte, numUniqueChunks)
			chunkLoaded := make([]bool, numUniqueChunks)
			shaParamArena := make([]byte, numUniqueChunks*32)
			shaParams := make([][]byte, numUniqueChunks)
			for i, h := range uniqueSHAs {
				sl := shaParamArena[i*32 : (i+1)*32]
				copy(sl, h[:])
				shaParams[i] = sl
			}

			arenaCursor := 0
			loadedCount := 0
			chunkFetchFailed := false

			for off := 0; off < numUniqueChunks && !chunkFetchFailed; off += coldChunkFetchBatchSize {
				batch := shaParams[off:min(off+coldChunkFetchBatchSize, numUniqueChunks)]
				crows, qErr := tx.Query(ctx, `
					SELECT chunk_sha256, data
					FROM pm_source_chunks
					WHERE scope = $1 AND chunk_sha256 = ANY($2)`,
					binFmt2BytesCold, s.scope, batch)
				if qErr != nil {
					return sessionArtifactStats{}, qErr
				}
				for crows.Next() {
					rv := crows.RawValues()
					if len(rv) < 2 || len(rv[0]) != 32 || rv[1] == nil {
						chunkFetchFailed = true
						break
					}
					var h [32]byte
					copy(h[:], rv[0])
					cid, ok := shaToChunkID[h]
					if !ok || chunkLoaded[cid] {
						continue
					}
					wantLen := int(expectedChunkLen[cid])
					if len(rv[1]) != wantLen || arenaCursor+wantLen > len(chunkArena) {
						chunkFetchFailed = true
						break
					}
					dst := chunkArena[arenaCursor : arenaCursor+wantLen]
					copy(dst, rv[1])
					arenaCursor += wantLen
					chunkData[cid] = dst
					chunkLoaded[cid] = true
					loadedCount++
				}
				crows.Close()
				if err := crows.Err(); err != nil {
					return sessionArtifactStats{}, err
				}
			}
			if chunkFetchFailed || loadedCount != numUniqueChunks {
				return sessionArtifactStats{}, ErrThreadWithheld
			}

			// Exact SHA-256 verification of all unique overlapped chunks.
			chunkWorkers := 1
			if totalArenaBytes >= coldParallelBytesMin {
				chunkWorkers = min(max(1, runtime.GOMAXPROCS(0)), 8, numUniqueChunks)
			}
			if chunkWorkers == 1 {
				for cid := 0; cid < numUniqueChunks; cid++ {
					if sha256.Sum256(chunkData[cid]) != uniqueSHAs[cid] {
						return sessionArtifactStats{}, ErrThreadWithheld
					}
				}
			} else {
				var failed atomic.Bool
				var wg sync.WaitGroup
				perWorker := (numUniqueChunks + chunkWorkers - 1) / chunkWorkers
				for w := 0; w < chunkWorkers; w++ {
					lo := w * perWorker
					if lo >= numUniqueChunks {
						break
					}
					hi := min(lo+perWorker, numUniqueChunks)
					wg.Add(1)
					go func(startID, endID int) {
						defer wg.Done()
						for cid := startID; cid < endID; cid++ {
							if (cid-startID)&7 == 0 && failed.Load() {
								return
							}
							if sha256.Sum256(chunkData[cid]) != uniqueSHAs[cid] {
								failed.Store(true)
								return
							}
						}
					}(lo, hi)
				}
				wg.Wait()
				if failed.Load() {
					return sessionArtifactStats{}, ErrThreadWithheld
				}
			}
		}
	}

	// Exact SHA-256 verification of every visited projection window across inline and chunked sources.
	verifyJobSlice := func(jobs []coldProjVerifyJob, stopFlag *atomic.Bool) bool {
		var multiHasher hash.Hash
		for idx := range jobs {
			if stopFlag != nil && (idx&31) == 0 && stopFlag.Load() {
				return false
			}
			job := &jobs[idx]
			if job.firstRefPos < 0 {
				body := inlineBodies[job.sourceOrd]
				if sha256.Sum256(body[job.start:job.end]) != job.digest {
					return false
				}
				continue
			}
			if job.firstRefPos == job.lastRefPos {
				rm := &chunkRefs[job.firstRefPos]
				data := chunkData[refToChunkID[job.firstRefPos]]
				if sha256.Sum256(data[job.start-rm.byteStart:job.end-rm.byteStart]) != job.digest {
					return false
				}
				continue
			}
			if multiHasher == nil {
				multiHasher = sha256.New()
			} else {
				multiHasher.Reset()
			}
			var written int32
			for pos := job.firstRefPos; pos <= job.lastRefPos; pos++ {
				rm := &chunkRefs[pos]
				data := chunkData[refToChunkID[pos]]
				s0 := max(job.start, rm.byteStart)
				s1 := min(job.end, rm.byteEnd)
				slice := data[s0-rm.byteStart : s1-rm.byteStart]
				_, _ = multiHasher.Write(slice)
				written += s1 - s0
			}
			if written != (job.end - job.start) {
				return false
			}
			var sum [32]byte
			multiHasher.Sum(sum[:0])
			if sum != job.digest {
				return false
			}
		}
		return true
	}

	jobWorkers := 1
	if len(verifyJobs) >= coldParallelJobsMin {
		jobWorkers = min(max(1, runtime.GOMAXPROCS(0)), 8, len(verifyJobs)/64)
		if jobWorkers < 1 {
			jobWorkers = 1
		}
	}
	if jobWorkers == 1 {
		if !verifyJobSlice(verifyJobs, nil) {
			return sessionArtifactStats{}, ErrThreadWithheld
		}
	} else {
		var failed atomic.Bool
		var wg sync.WaitGroup
		perWorker := (len(verifyJobs) + jobWorkers - 1) / jobWorkers
		for w := 0; w < jobWorkers; w++ {
			lo := w * perWorker
			if lo >= len(verifyJobs) {
				break
			}
			hi := min(lo+perWorker, len(verifyJobs))
			wg.Add(1)
			go func(sub []coldProjVerifyJob) {
				defer wg.Done()
				if !verifyJobSlice(sub, &failed) {
					failed.Store(true)
				}
			}(verifyJobs[lo:hi])
		}
		wg.Wait()
		if failed.Load() {
			return sessionArtifactStats{}, ErrThreadWithheld
		}
	}

	// 7. Probe only the deduplicated tool_call body_sha256 primary keys in pm_artifact_bodies
	// (never scanning or detoasting unrelated message / tool_return TOAST rows).
	if len(toolSHACounts) > 0 {
		numToolSHAs := len(toolSHACounts)
		toolSHAArena := make([]byte, numToolSHAs*32)
		toolSHAParams := make([][]byte, 0, numToolSHAs)
		cursor := 0
		for sha := range toolSHACounts {
			sl := toolSHAArena[cursor : cursor+32]
			copy(sl, sha[:])
			cursor += 32
			toolSHAParams = append(toolSHAParams, sl)
		}
		for off := 0; off < len(toolSHAParams); off += coldPKFetchBatchSize {
			batch := toolSHAParams[off:min(off+coldPKFetchBatchSize, len(toolSHAParams))]
			srows, qErr := tx.Query(ctx, `
				SELECT body_sha256, body
				FROM pm_artifact_bodies
				WHERE scope = $1 AND body_sha256 = ANY($2)
				  AND (body ILIKE '%smash_%' OR body ILIKE '%smashmem%')`,
				binFmt2BytesTextCold, s.scope, batch)
			if qErr != nil {
				return sessionArtifactStats{}, qErr
			}
			for srows.Next() {
				rv := srows.RawValues()
				if len(rv) < 2 || len(rv[0]) != 32 || len(rv[1]) == 0 {
					continue
				}
				if IsSmashMemToolCall("", string(rv[1])) {
					var k [32]byte
					copy(k[:], rv[0])
					stats.smashStepCount += toolSHACounts[k]
				}
			}
			srows.Close()
			if err := srows.Err(); err != nil {
				return sessionArtifactStats{}, err
			}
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
