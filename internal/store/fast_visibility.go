package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"sync"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/jackc/pgx/v5"
)

const maxProjVerifyCacheEntries = 250_000

// verifiedProjKey binds a cached SHA-256 byte-span proof to PostgreSQL's live
// MVCC tuple versions (xmin + ctid) for pm_projections, pm_sources, and (for
// chunked sources) every overlapping pm_source_chunk_refs + pm_source_chunks
// tuple. Any UPDATE/DELETE (including direct SQL body or chunk tampering / drift
// or withdrawal) changes the MVCC stamp, guaranteeing a cache miss and live
// SHA-256 re-verification. s.withdrawn is always checked live in SQL and never
// relies on the cache.
type verifiedProjKey struct {
	scope        string
	projectionID string
	projXmin     string
	projCmin     string
	projCtid     string
	projTuple    exactTupleMVCC
	sourceID     string
	sourceXmin   string
	sourceCmin   string
	sourceCtid   string
	sourceTuple  exactTupleMVCC
	storageMode  string
	chunkStamp   string
}

type projVerifyCache struct {
	mu      sync.RWMutex
	entries map[verifiedProjKey]string // "" = verified valid; "drift" = verified mismatched
}

func newProjVerifyCache() *projVerifyCache {
	return &projVerifyCache{
		entries: make(map[verifiedProjKey]string, 4096),
	}
}

func (c *projVerifyCache) get(k verifiedProjKey) (string, bool) {
	if c == nil {
		return "", false
	}
	c.mu.RLock()
	v, ok := c.entries[k]
	c.mu.RUnlock()
	return v, ok
}

func (c *projVerifyCache) set(k verifiedProjKey, reason string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if len(c.entries) >= maxProjVerifyCacheEntries {
		c.entries = make(map[verifiedProjKey]string, 4096)
	}
	c.entries[k] = reason
	c.mu.Unlock()
}

type queryRunner interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func minNonEmptyReason(cur, next string) string {
	if next == "" {
		return cur
	}
	if cur == "" || next < cur {
		return next
	}
	return cur
}

func hasSourceChunkSchemaWithRunner(ctx context.Context, q queryRunner) (bool, error) {
	rows, err := q.Query(ctx, `
		SELECT to_regclass('pm_source_chunks') IS NOT NULL
		   AND to_regclass('pm_source_chunk_refs') IS NOT NULL
		   AND EXISTS (
		       SELECT 1
		       FROM pg_attribute
		       WHERE attrelid = 'pm_sources'::regclass
		         AND attname = 'storage_mode'
		         AND NOT attisdropped
		   )`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var ok bool
	if rows.Next() {
		if err := rows.Scan(&ok); err != nil {
			return false, err
		}
	}
	return ok, rows.Err()
}

type fetchedProjMeta struct {
	pid         string
	srcID       string
	start       int
	end         int
	digest      []byte
	pXmin       string
	pCmin       string
	pCtid       string
	pTuple      exactTupleMVCC
	hasSrc      bool
	withdrawn   bool
	sXmin       string
	sCmin       string
	sCtid       string
	sTuple      exactTupleMVCC
	storageMode string
	bodyBytes   int
	bodyIsNull  bool
	bodySHA     []byte
}

// verifyFetchedRootProjections verifies pre-fetched depth-0 projection + source metadata
// rows inside snapshot q, deduplicating per-source full-chunk MVCC stamps on cache hits
// while preserving exact overlapping-chunk fallback and SHA-256 verification on cache misses.
func (s *Store) verifyFetchedRootProjections(ctx context.Context, q queryRunner, metaRows []fetchedProjMeta) (map[string]string, error) {
	if q == nil {
		q = s.db
	}
	reasons := make(map[string]string, len(metaRows))
	if len(metaRows) == 0 {
		return reasons, nil
	}

	type uncachedProj struct {
		id       string
		sourceID string
		start    int
		end      int
		digest   []byte
		key      verifiedProjKey
	}
	type chunkedProj struct {
		id       string
		sourceID string
		start    int
		end      int
		digest   []byte
		baseKey  verifiedProjKey
		refs     []chunkRefMeta
		key      verifiedProjKey
		fullKey  verifiedProjKey
		hasFull  bool
	}

	var uncachedInline []uncachedProj
	needInlineSources := map[string]struct{}{}
	var chunkedList []chunkedProj
	needChunkedSources := map[string]int{}

	for _, mr := range metaRows {
		if !mr.hasSrc {
			reasons[mr.pid] = "missing"
			continue
		}
		if mr.withdrawn {
			reasons[mr.pid] = "withdrawn"
			continue
		}
		switch mr.storageMode {
		case pgstore.SourceStorageInline:
			if mr.bodyIsNull {
				reasons[mr.pid] = "drift"
				continue
			}
			key := verifiedProjKey{
				scope:        s.scope,
				projectionID: mr.pid,
				projXmin:     mr.pXmin,
				projCmin:     mr.pCmin,
				projCtid:     mr.pCtid,
				projTuple:    mr.pTuple,
				sourceID:     mr.srcID,
				sourceXmin:   mr.sXmin,
				sourceCmin:   mr.sCmin,
				sourceCtid:   mr.sCtid,
				sourceTuple:  mr.sTuple,
				storageMode:  pgstore.SourceStorageInline,
			}
			if cached, ok := s.projCache.get(key); ok {
				reasons[mr.pid] = cached
				continue
			}
			uncachedInline = append(uncachedInline, uncachedProj{
				id:       mr.pid,
				sourceID: mr.srcID,
				start:    mr.start,
				end:      mr.end,
				digest:   mr.digest,
				key:      key,
			})
			needInlineSources[mr.srcID] = struct{}{}
		case pgstore.SourceStorageChunked:
			if !mr.bodyIsNull || mr.bodyBytes < 0 || len(mr.bodySHA) != 32 || mr.start < 0 || mr.end <= mr.start || mr.end > mr.bodyBytes {
				reasons[mr.pid] = "drift"
				continue
			}
			chunkedList = append(chunkedList, chunkedProj{
				id:       mr.pid,
				sourceID: mr.srcID,
				start:    mr.start,
				end:      mr.end,
				digest:   mr.digest,
				baseKey: verifiedProjKey{
					scope:        s.scope,
					projectionID: mr.pid,
					projXmin:     mr.pXmin,
					projCmin:     mr.pCmin,
					projCtid:     mr.pCtid,
					projTuple:    mr.pTuple,
					sourceID:     mr.srcID,
					sourceXmin:   mr.sXmin,
					sourceCmin:   mr.sCmin,
					sourceCtid:   mr.sCtid,
					sourceTuple:  mr.sTuple,
					storageMode:  pgstore.SourceStorageChunked,
				},
			})
			needChunkedSources[mr.srcID] = mr.bodyBytes
		default:
			reasons[mr.pid] = "drift"
		}
	}

	if len(uncachedInline) > 0 {
		bySource := make(map[string][]uncachedProj, len(needInlineSources))
		srcList := make([]string, 0, len(needInlineSources))
		for _, up := range uncachedInline {
			if _, ok := bySource[up.sourceID]; !ok {
				srcList = append(srcList, up.sourceID)
			}
			bySource[up.sourceID] = append(bySource[up.sourceID], up)
		}
		const chunkSize = 48
		for i := 0; i < len(srcList); i += chunkSize {
			batch := srcList[i:min(i+chunkSize, len(srcList))]
			srows, err := q.Query(ctx, `
				SELECT source_id, withdrawn, body
				FROM pm_sources
				WHERE scope=$1 AND source_id = ANY($2)`, s.scope, batch)
			if err != nil {
				return nil, err
			}
			for srows.Next() {
				var sid string
				var withdrawn bool
				var body []byte
				if err := srows.Scan(&sid, &withdrawn, &body); err != nil {
					srows.Close()
					return nil, err
				}
				for _, up := range bySource[sid] {
					if withdrawn {
						reasons[up.id] = "withdrawn"
						continue
					}
					reason := "drift"
					if body != nil && up.start >= 0 && up.end >= up.start && up.end <= len(body) {
						sum := sha256.Sum256(body[up.start:up.end])
						if bytes.Equal(sum[:], up.digest) {
							reason = ""
						}
					}
					reasons[up.id] = reason
					s.projCache.set(up.key, reason)
				}
			}
			srows.Close()
			if err := srows.Err(); err != nil {
				return nil, err
			}
		}
	}

	if len(chunkedList) > 0 {
		var uncachedChunked []chunkedProj
		neededHashesMap := map[string][]byte{}

		if len(chunkedList) <= 64 {
			// Small batch fast path (e.g. CitedClosure / page checks): fetch ONLY overlapping
			// chunk refs via pm_source_chunk_refs_range instead of pulling thousands of refs
			// across multi-MB chunked sources.
			ords := make([]int, len(chunkedList))
			sids := make([]string, len(chunkedList))
			starts := make([]int, len(chunkedList))
			ends := make([]int, len(chunkedList))
			for i, cp := range chunkedList {
				ords[i] = i
				sids[i] = cp.sourceID
				starts[i] = cp.start
				ends[i] = cp.end
			}
			refsByOrd := make([][]chunkRefMeta, len(chunkedList))
			rrows, err := q.Query(ctx, `
				SELECT req.ord, r.chunk_idx, r.chunk_sha256, r.byte_start, r.byte_end,
					r.xmin::text, r.cmin::text, r.ctid::text,
					COALESCE(c.byte_length, -1),
					COALESCE(c.xmin::text, ''), COALESCE(c.cmin::text, ''), COALESCE(c.ctid::text, '')
				FROM unnest($2::int[], $3::text[], $4::int[], $5::int[]) AS req(ord, sid, p_start, p_end)
				JOIN pm_source_chunk_refs r
				  ON r.scope = $1 AND r.source_id = req.sid AND r.byte_end > req.p_start AND r.byte_start < req.p_end
				LEFT JOIN pm_source_chunks c
				  ON c.scope = r.scope AND c.chunk_sha256 = r.chunk_sha256
				ORDER BY req.ord ASC, r.chunk_idx ASC`, s.scope, ords, sids, starts, ends)
			if err != nil {
				return nil, err
			}
			for rrows.Next() {
				var ord int
				var rm chunkRefMeta
				if err := rrows.Scan(&ord, &rm.idx, &rm.sha, &rm.byteStart, &rm.byteEnd, &rm.rXmin, &rm.rCmin, &rm.rCtid, &rm.cByteLen, &rm.cXmin, &rm.cCmin, &rm.cCtid); err != nil {
					rrows.Close()
					return nil, err
				}
				if ord >= 0 && ord < len(refsByOrd) {
					refsByOrd[ord] = append(refsByOrd[ord], rm)
				}
			}
			rrows.Close()
			if err := rrows.Err(); err != nil {
				return nil, err
			}

			for i := range chunkedList {
				cp := chunkedList[i]
				overlap := refsByOrd[i]
				cursor := cp.start
				prevIdx := -1
				metaOK := true
				stampHash := sha256.New()
				for _, rm := range overlap {
					if prevIdx >= 0 && rm.idx != prevIdx+1 {
						metaOK = false
						break
					}
					if rm.byteStart > cursor || rm.byteEnd <= cursor {
						metaOK = false
						break
					}
					if rm.cXmin == "" || rm.cByteLen != (rm.byteEnd-rm.byteStart) {
						metaOK = false
						break
					}
					writeChunkRefStamp(stampHash, rm)
					cursor = min(cp.end, rm.byteEnd)
					prevIdx = rm.idx
				}
				if !metaOK || cursor != cp.end || len(overlap) == 0 {
					reasons[cp.id] = "drift"
					continue
				}
				var sum [32]byte
				stampHash.Sum(sum[:0])
				key := cp.baseKey
				key.chunkStamp = hex.EncodeToString(sum[:])
				if cached, ok := s.projCache.get(key); ok {
					reasons[cp.id] = cached
					continue
				}
				cp.refs = overlap
				cp.key = key
				uncachedChunked = append(uncachedChunked, cp)
				for _, rm := range overlap {
					k := string(rm.sha)
					if _, exists := neededHashesMap[k]; !exists {
						neededHashesMap[k] = rm.sha
					}
				}
			}
		} else {
			srcList := make([]string, 0, len(needChunkedSources))
			for sid := range needChunkedSources {
				srcList = append(srcList, sid)
			}
			refsBySource := make(map[string][]chunkRefMeta, len(srcList))
			rrows, err := q.Query(ctx, `
				SELECT r.source_id, r.chunk_idx, r.chunk_sha256, r.byte_start, r.byte_end,
					r.xmin::text, r.cmin::text, r.ctid::text,
					COALESCE(c.byte_length, -1),
					COALESCE(c.xmin::text, ''), COALESCE(c.cmin::text, ''), COALESCE(c.ctid::text, '')
				FROM pm_source_chunk_refs r
				LEFT JOIN pm_source_chunks c ON c.scope = r.scope AND c.chunk_sha256 = r.chunk_sha256
				WHERE r.scope = $1 AND r.source_id = ANY($2)
				ORDER BY r.source_id ASC, r.chunk_idx ASC`, s.scope, srcList)
			if err != nil {
				return nil, err
			}
			for rrows.Next() {
				var sid string
				var rm chunkRefMeta
				if err := rrows.Scan(&sid, &rm.idx, &rm.sha, &rm.byteStart, &rm.byteEnd, &rm.rXmin, &rm.rCmin, &rm.rCtid, &rm.cByteLen, &rm.cXmin, &rm.cCmin, &rm.cCtid); err != nil {
					rrows.Close()
					return nil, err
				}
				refsBySource[sid] = append(refsBySource[sid], rm)
			}
			rrows.Close()
			if err := rrows.Err(); err != nil {
				return nil, err
			}

			refsMonotonic := make(map[string]bool, len(refsBySource))
			fullSourceStamp := make(map[string]string, len(refsBySource))
			for sid, list := range refsBySource {
				mono := true
				wantBytes := needChunkedSources[sid]
				fullOK := wantBytes > 0 && len(list) > 0
				fullCursor := 0
				fullHasher := sha256.New()
				for j, rm := range list {
					if j > 0 && (rm.byteStart < list[j-1].byteStart || rm.byteEnd < list[j-1].byteEnd) {
						mono = false
					}
					if fullOK {
						if rm.idx != j || rm.byteStart != fullCursor || rm.byteEnd <= fullCursor || rm.cXmin == "" || rm.cByteLen != (rm.byteEnd-rm.byteStart) {
							fullOK = false
						} else {
							writeChunkRefStamp(fullHasher, rm)
							fullCursor = rm.byteEnd
						}
					}
				}
				refsMonotonic[sid] = mono
				if fullOK && fullCursor == wantBytes {
					var sum [32]byte
					fullHasher.Sum(sum[:0])
					fullSourceStamp[sid] = "full:" + hex.EncodeToString(sum[:])
				}
			}

			for i := range chunkedList {
				cp := chunkedList[i]
				if fStamp := fullSourceStamp[cp.sourceID]; fStamp != "" {
					fKey := cp.baseKey
					fKey.chunkStamp = fStamp
					if cached, ok := s.projCache.get(fKey); ok {
						reasons[cp.id] = cached
						continue
					}
					cp.fullKey = fKey
					cp.hasFull = true
				}

				allRefs := refsBySource[cp.sourceID]
				mono := refsMonotonic[cp.sourceID]
				startIdx := 0
				if mono && len(allRefs) > 0 {
					startIdx = sort.Search(len(allRefs), func(k int) bool {
						return allRefs[k].byteEnd > cp.start
					})
				}
				var overlap []chunkRefMeta
				cursor := cp.start
				prevIdx := -1
				metaOK := true
				var stampHash = sha256.New()
				if cp.hasFull {
					stampHash = nil
				}
				for j := startIdx; j < len(allRefs); j++ {
					rm := allRefs[j]
					if rm.byteEnd <= cp.start {
						continue
					}
					if rm.byteStart >= cp.end {
						if mono {
							break
						}
						continue
					}
					if prevIdx >= 0 && rm.idx != prevIdx+1 {
						metaOK = false
						break
					}
					if rm.byteStart > cursor || rm.byteEnd <= cursor {
						metaOK = false
						break
					}
					if rm.cXmin == "" || rm.cByteLen != (rm.byteEnd-rm.byteStart) {
						metaOK = false
						break
					}
					if stampHash != nil {
						writeChunkRefStamp(stampHash, rm)
					}
					overlap = append(overlap, rm)
					cursor = min(cp.end, rm.byteEnd)
					prevIdx = rm.idx
				}
				if !metaOK || cursor != cp.end || len(overlap) == 0 {
					reasons[cp.id] = "drift"
					continue
				}
				if cp.hasFull {
					cp.key = cp.fullKey
					cp.hasFull = false
				} else {
					var sum [32]byte
					stampHash.Sum(sum[:0])
					key := cp.baseKey
					key.chunkStamp = hex.EncodeToString(sum[:])
					if cached, ok := s.projCache.get(key); ok {
						reasons[cp.id] = cached
						continue
					}
					cp.key = key
				}
				cp.refs = overlap
				uncachedChunked = append(uncachedChunked, cp)
				for _, rm := range overlap {
					k := string(rm.sha)
					if _, exists := neededHashesMap[k]; !exists {
						neededHashesMap[k] = rm.sha
					}
				}
			}
		}

		if len(uncachedChunked) > 0 {
			hashList := make([][]byte, 0, len(neededHashesMap))
			for _, h := range neededHashesMap {
				hashList = append(hashList, h)
			}
			verifiedChunks := make(map[string][]byte, len(hashList))
			const chunkBatch = 64
			for i := 0; i < len(hashList); i += chunkBatch {
				batch := hashList[i:min(i+chunkBatch, len(hashList))]
				crows, err := q.Query(ctx, `
					SELECT chunk_sha256, data
					FROM pm_source_chunks
					WHERE scope = $1 AND chunk_sha256 = ANY($2)`, s.scope, batch)
				if err != nil {
					return nil, err
				}
				for crows.Next() {
					var h, data []byte
					if err := crows.Scan(&h, &data); err != nil {
						crows.Close()
						return nil, err
					}
					sum := sha256.Sum256(data)
					if bytes.Equal(sum[:], h) {
						verifiedChunks[string(h)] = data
					}
				}
				crows.Close()
				if err := crows.Err(); err != nil {
					return nil, err
				}
			}

			multiHasher := sha256.New()
			for _, cp := range uncachedChunked {
				reason := "drift"
				if len(cp.refs) == 1 {
					rm := cp.refs[0]
					data, exists := verifiedChunks[string(rm.sha)]
					sStart := max(cp.start, rm.byteStart)
					sEnd := min(cp.end, rm.byteEnd)
					if exists && len(data) == (rm.byteEnd-rm.byteStart) && (sEnd-sStart) == (cp.end-cp.start) {
						sum := sha256.Sum256(data[sStart-rm.byteStart : sEnd-rm.byteStart])
						if bytes.Equal(sum[:], cp.digest) {
							reason = ""
						}
					}
				} else {
					multiHasher.Reset()
					written := 0
					ok := true
					for _, rm := range cp.refs {
						data, exists := verifiedChunks[string(rm.sha)]
						if !exists || len(data) != (rm.byteEnd-rm.byteStart) {
							ok = false
							break
						}
						sStart := max(cp.start, rm.byteStart)
						sEnd := min(cp.end, rm.byteEnd)
						slice := data[sStart-rm.byteStart : sEnd-rm.byteStart]
						_, _ = multiHasher.Write(slice)
						written += len(slice)
					}
					if ok && written == (cp.end-cp.start) {
						var sum [32]byte
						multiHasher.Sum(sum[:0])
						if bytes.Equal(sum[:], cp.digest) {
							reason = ""
						}
					}
				}
				reasons[cp.id] = reason
				s.projCache.set(cp.key, reason)
				if cp.hasFull {
					s.projCache.set(cp.fullKey, reason)
				}
			}
		}
	}

	return reasons, nil
}

// projectionReasonsBatch evaluates pm_projection_reason(s.scope, pid) for every
// unique projection ID in projIDs without repeatedly detoasting pm_sources.body
// or pm_source_chunks.data. Root projections whose MVCC tuple stamps were already
// verified against SHA-256 reuse the cryptographic proof after checking live
// s.withdrawn; uncached root projections load each unique source/chunk once and
// verify SHA-256 in Go; nested parent_projection_id chains delegate to live
// pm_projection_reason.
func (s *Store) projectionReasonsBatch(ctx context.Context, q queryRunner, projIDs []string) (map[string]string, error) {
	if q == nil {
		q = s.db
	}
	reasons := make(map[string]string, len(projIDs))
	unique := make([]string, 0, len(projIDs))
	seen := make(map[string]struct{}, len(projIDs))
	for _, id := range projIDs {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
		reasons[id] = "missing"
	}
	if len(unique) == 0 {
		return reasons, nil
	}

	hasChunkSchema, err := s.hasSourceChunkSchemaCached(ctx, q)
	if err != nil {
		return nil, err
	}

	var nestedIDs []string
	metaRows := make([]fetchedProjMeta, 0, len(unique))

	var rows pgx.Rows
	if hasChunkSchema {
		rows, err = q.Query(ctx, `
			SELECT p.projection_id, p.source_id, p.parent_projection_id,
				p.byte_start, p.byte_end, p.digest, p.xmin::text, p.cmin::text, p.ctid::text,
				(s.source_id IS NOT NULL) AS has_src,
				COALESCE(s.withdrawn, true) AS withdrawn,
				COALESCE(s.xmin::text, '') AS s_xmin,
				COALESCE(s.cmin::text, '') AS s_cmin,
				COALESCE(s.ctid::text, '') AS s_ctid,
				COALESCE(s.storage_mode, 'inline') AS storage_mode,
				COALESCE(s.body_bytes, -1) AS body_bytes,
				(s.body IS NULL) AS body_is_null,
				COALESCE(s.body_sha256, ''::bytea) AS body_sha256
			FROM pm_projections p
			LEFT JOIN pm_sources s ON s.scope=p.scope AND s.source_id=p.source_id
			WHERE p.scope=$1 AND p.projection_id = ANY($2)`, s.scope, unique)
	} else {
		rows, err = q.Query(ctx, `
			SELECT p.projection_id, p.source_id, p.parent_projection_id,
				p.byte_start, p.byte_end, p.digest, p.xmin::text, p.cmin::text, p.ctid::text,
				(s.source_id IS NOT NULL) AS has_src,
				COALESCE(s.withdrawn, true) AS withdrawn,
				COALESCE(s.xmin::text, '') AS s_xmin,
				COALESCE(s.cmin::text, '') AS s_cmin,
				COALESCE(s.ctid::text, '') AS s_ctid,
				'inline'::text AS storage_mode,
				-1::int AS body_bytes,
				(s.body IS NULL) AS body_is_null,
				''::bytea AS body_sha256
			FROM pm_projections p
			LEFT JOIN pm_sources s ON s.scope=p.scope AND s.source_id=p.source_id
			WHERE p.scope=$1 AND p.projection_id = ANY($2)`, s.scope, unique)
	}
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var mr fetchedProjMeta
		var parentID *string
		if err := rows.Scan(&mr.pid, &mr.srcID, &parentID, &mr.start, &mr.end, &mr.digest, &mr.pXmin, &mr.pCmin, &mr.pCtid,
			&mr.hasSrc, &mr.withdrawn, &mr.sXmin, &mr.sCmin, &mr.sCtid, &mr.storageMode, &mr.bodyBytes, &mr.bodyIsNull, &mr.bodySHA); err != nil {
			rows.Close()
			return nil, err
		}
		if parentID != nil {
			nestedIDs = append(nestedIDs, mr.pid)
			continue
		}
		metaRows = append(metaRows, mr)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rootReasons, err := s.verifyFetchedRootProjections(ctx, q, metaRows)
	if err != nil {
		return nil, err
	}
	for pid, r := range rootReasons {
		reasons[pid] = r
	}

	// Delegate nested projection chains to live SQL pm_projection_reason so
	// parent chain integrity and depth limit semantics stay identical to kernel.
	if len(nestedIDs) > 0 {
		nrows, err := q.Query(ctx, `
			SELECT pid, COALESCE(pm_projection_reason($1, pid), '')
			FROM unnest($2::text[]) AS pid`, s.scope, nestedIDs)
		if err != nil {
			return nil, err
		}
		for nrows.Next() {
			var pid, r string
			if err := nrows.Scan(&pid, &r); err != nil {
				nrows.Close()
				return nil, err
			}
			reasons[pid] = r
		}
		nrows.Close()
		if err := nrows.Err(); err != nil {
			return nil, err
		}
	}

	return reasons, nil
}

// entryReasonsBatch evaluates pm_entry_reason(s.scope, doc, rev, eid) in batch
// for any slice of anchors, matching PostgreSQL's pm_entry_reason and
// pm_revision_reason semantics identically while avoiding repeated TOAST detoasts.
func (s *Store) entryReasonsBatch(ctx context.Context, q queryRunner, anchors []pgstore.Anchor) (map[pgstore.Anchor]string, error) {
	if q == nil {
		q = s.db
	}
	out := make(map[pgstore.Anchor]string, len(anchors))
	if len(anchors) == 0 {
		return out, nil
	}

	type docRev struct {
		doc string
		rev int
	}

	unique := make([]pgstore.Anchor, 0, len(anchors))
	docSet := make(map[string]struct{}, len(anchors))
	revSet := make(map[docRev]struct{}, len(anchors))
	for _, a := range anchors {
		if _, seen := out[a]; seen {
			continue
		}
		out[a] = "missing"
		unique = append(unique, a)
		docSet[a.Doc] = struct{}{}
		revSet[docRev{a.Doc, a.Revision}] = struct{}{}
	}

	docs := make([]string, 0, len(docSet))
	for d := range docSet {
		docs = append(docs, d)
	}

	// 1. Check which requested anchors actually exist in pm_entries.
	entryExists := make(map[pgstore.Anchor]bool, len(unique))
	erows, err := q.Query(ctx, `
		SELECT doc_id, revision, eid
		FROM pm_entries
		WHERE scope=$1 AND doc_id = ANY($2)`, s.scope, docs)
	if err != nil {
		return nil, err
	}
	for erows.Next() {
		var a pgstore.Anchor
		if err := erows.Scan(&a.Doc, &a.Revision, &a.EID); err != nil {
			erows.Close()
			return nil, err
		}
		if _, wanted := out[a]; wanted {
			entryExists[a] = true
		}
	}
	erows.Close()
	if err := erows.Err(); err != nil {
		return nil, err
	}

	// 2. Load pm_entry_manifest for all relevant docs/revisions.
	revHasEntryManifest := make(map[docRev]bool, len(revSet))
	entryProjs := make(map[pgstore.Anchor][]string, len(unique))
	var allProjIDs []string

	mrows, err := q.Query(ctx, `
		SELECT doc_id, revision, eid, projection_id
		FROM pm_entry_manifest
		WHERE scope=$1 AND doc_id = ANY($2)`, s.scope, docs)
	if err != nil {
		return nil, err
	}
	for mrows.Next() {
		var a pgstore.Anchor
		var pid string
		if err := mrows.Scan(&a.Doc, &a.Revision, &a.EID, &pid); err != nil {
			mrows.Close()
			return nil, err
		}
		dr := docRev{a.Doc, a.Revision}
		if _, wantedRev := revSet[dr]; !wantedRev {
			continue
		}
		revHasEntryManifest[dr] = true
		if entryExists[a] {
			entryProjs[a] = append(entryProjs[a], pid)
			allProjIDs = append(allProjIDs, pid)
		}
	}
	mrows.Close()
	if err := mrows.Err(); err != nil {
		return nil, err
	}

	// 3. For revisions with no pm_entry_manifest rows, check pm_revisions + pm_manifest
	// (matching pm_revision_reason).
	var fallbackDocs []string
	fallbackDocSet := map[string]struct{}{}
	for _, a := range unique {
		if !entryExists[a] {
			continue
		}
		dr := docRev{a.Doc, a.Revision}
		if !revHasEntryManifest[dr] {
			if _, ok := fallbackDocSet[a.Doc]; !ok {
				fallbackDocSet[a.Doc] = struct{}{}
				fallbackDocs = append(fallbackDocs, a.Doc)
			}
		}
	}
	revExists := map[docRev]bool{}
	revProjs := map[docRev][]string{}
	if len(fallbackDocs) > 0 {
		rrows, err := q.Query(ctx, `
			SELECT doc_id, revision FROM pm_revisions
			WHERE scope=$1 AND doc_id = ANY($2)`, s.scope, fallbackDocs)
		if err != nil {
			return nil, err
		}
		for rrows.Next() {
			var dr docRev
			if err := rrows.Scan(&dr.doc, &dr.rev); err != nil {
				rrows.Close()
				return nil, err
			}
			revExists[dr] = true
		}
		rrows.Close()
		if err := rrows.Err(); err != nil {
			return nil, err
		}

		pmrows, err := q.Query(ctx, `
			SELECT doc_id, revision, projection_id FROM pm_manifest
			WHERE scope=$1 AND doc_id = ANY($2)`, s.scope, fallbackDocs)
		if err != nil {
			return nil, err
		}
		for pmrows.Next() {
			var dr docRev
			var pid string
			if err := pmrows.Scan(&dr.doc, &dr.rev, &pid); err != nil {
				pmrows.Close()
				return nil, err
			}
			if _, wantedRev := revSet[dr]; wantedRev {
				revProjs[dr] = append(revProjs[dr], pid)
				allProjIDs = append(allProjIDs, pid)
			}
		}
		pmrows.Close()
		if err := pmrows.Err(); err != nil {
			return nil, err
		}
	}

	// 4. Verify all referenced projections in one batch.
	projReasons, err := s.projectionReasonsBatch(ctx, q, allProjIDs)
	if err != nil {
		return nil, err
	}

	// 5. Compute exact per-entry reason matching pm_entry_reason / pm_revision_reason.
	for _, a := range unique {
		if !entryExists[a] {
			out[a] = "missing"
			continue
		}
		dr := docRev{a.Doc, a.Revision}
		var pids []string
		if revHasEntryManifest[dr] {
			pids = entryProjs[a]
			if len(pids) == 0 {
				out[a] = "missing"
				continue
			}
		} else {
			if !revExists[dr] {
				out[a] = "missing"
				continue
			}
			pids = revProjs[dr]
			if len(pids) == 0 {
				out[a] = "missing"
				continue
			}
		}
		r := ""
		for _, pid := range pids {
			pr, exists := projReasons[pid]
			if !exists {
				pr = "missing"
			}
			r = minNonEmptyReason(r, pr)
		}
		out[a] = r
	}
	return out, nil
}

// headEntryReasonsBatch evaluates pm_entry_reason(s.scope, doc, head_rev, eid)
// in batch for anchors already verified to exist on current head revisions
// within the same REPEATABLE READ snapshot q. It avoids re-scanning historical
// revisions and sending large doc_id parameter arrays while matching
// pm_entry_reason and pm_revision_reason semantics identically.
func (s *Store) headEntryReasonsBatch(ctx context.Context, q queryRunner, anchors []pgstore.Anchor) (map[pgstore.Anchor]string, error) {
	if q == nil {
		q = s.db
	}
	out := make(map[pgstore.Anchor]string, len(anchors))
	if len(anchors) == 0 {
		return out, nil
	}

	type docRev struct {
		doc string
		rev int
	}

	unique := make([]pgstore.Anchor, 0, len(anchors))
	revSet := make(map[docRev]struct{}, len(anchors))
	for _, a := range anchors {
		if _, seen := out[a]; seen {
			continue
		}
		out[a] = "missing"
		unique = append(unique, a)
		revSet[docRev{a.Doc, a.Revision}] = struct{}{}
	}

	// 1. Load pm_entry_manifest rows for all current head revisions in this scope.
	//    Note: includes non-active sibling eids on head revisions so revHasEntryManifest
	//    matches EXISTS (SELECT 1 FROM pm_entry_manifest WHERE doc_id AND revision).
	revHasEntryManifest := make(map[docRev]bool, len(revSet))
	entryProjs := make(map[pgstore.Anchor][]string, len(unique))
	allProjIDs := make([]string, 0, len(unique))

	mrows, err := q.Query(ctx, `
		SELECT em.doc_id, em.revision, em.eid, em.projection_id
		FROM pm_documents d
		JOIN pm_entry_manifest em
		  ON em.scope=d.scope AND em.doc_id=d.doc_id AND em.revision=d.head_revision
		WHERE d.scope=$1`, s.scope)
	if err != nil {
		return nil, err
	}
	for mrows.Next() {
		var a pgstore.Anchor
		var pid string
		if err := mrows.Scan(&a.Doc, &a.Revision, &a.EID, &pid); err != nil {
			mrows.Close()
			return nil, err
		}
		dr := docRev{a.Doc, a.Revision}
		if _, wantedRev := revSet[dr]; !wantedRev {
			continue
		}
		revHasEntryManifest[dr] = true
		if _, wantedEntry := out[a]; wantedEntry {
			entryProjs[a] = append(entryProjs[a], pid)
			allProjIDs = append(allProjIDs, pid)
		}
	}
	mrows.Close()
	if err := mrows.Err(); err != nil {
		return nil, err
	}

	// 2. Fallback to pm_revisions + pm_manifest for head revisions without pm_entry_manifest rows.
	var fallbackDocs []string
	fallbackDocSet := map[string]struct{}{}
	for _, a := range unique {
		dr := docRev{a.Doc, a.Revision}
		if !revHasEntryManifest[dr] {
			if _, ok := fallbackDocSet[a.Doc]; !ok {
				fallbackDocSet[a.Doc] = struct{}{}
				fallbackDocs = append(fallbackDocs, a.Doc)
			}
		}
	}
	revExists := map[docRev]bool{}
	revProjs := map[docRev][]string{}
	if len(fallbackDocs) > 0 {
		rrows, err := q.Query(ctx, `
			SELECT doc_id, revision FROM pm_revisions
			WHERE scope=$1 AND doc_id = ANY($2)`, s.scope, fallbackDocs)
		if err != nil {
			return nil, err
		}
		for rrows.Next() {
			var dr docRev
			if err := rrows.Scan(&dr.doc, &dr.rev); err != nil {
				rrows.Close()
				return nil, err
			}
			revExists[dr] = true
		}
		rrows.Close()
		if err := rrows.Err(); err != nil {
			return nil, err
		}

		pmrows, err := q.Query(ctx, `
			SELECT doc_id, revision, projection_id FROM pm_manifest
			WHERE scope=$1 AND doc_id = ANY($2)`, s.scope, fallbackDocs)
		if err != nil {
			return nil, err
		}
		for pmrows.Next() {
			var dr docRev
			var pid string
			if err := pmrows.Scan(&dr.doc, &dr.rev, &pid); err != nil {
				pmrows.Close()
				return nil, err
			}
			if _, wantedRev := revSet[dr]; wantedRev {
				revProjs[dr] = append(revProjs[dr], pid)
				allProjIDs = append(allProjIDs, pid)
			}
		}
		pmrows.Close()
		if err := pmrows.Err(); err != nil {
			return nil, err
		}
	}

	// 3. Batch-verify every referenced projection in the same snapshot.
	projReasons, err := s.projectionReasonsBatch(ctx, q, allProjIDs)
	if err != nil {
		return nil, err
	}

	// 4. Resolve per-entry reason matching pm_entry_reason / pm_revision_reason.
	for _, a := range unique {
		dr := docRev{a.Doc, a.Revision}
		var pids []string
		if revHasEntryManifest[dr] {
			pids = entryProjs[a]
			if len(pids) == 0 {
				out[a] = "missing"
				continue
			}
		} else {
			if !revExists[dr] {
				out[a] = "missing"
				continue
			}
			pids = revProjs[dr]
			if len(pids) == 0 {
				out[a] = "missing"
				continue
			}
		}
		r := ""
		for _, pid := range pids {
			pr, exists := projReasons[pid]
			if !exists {
				pr = "missing"
			}
			r = minNonEmptyReason(r, pr)
		}
		out[a] = r
	}
	return out, nil
}

// countClosureVisibleFast computes the exact same count as
// s.pg.CountClosureAware(ctx, s.scope, "") inside a single REPEATABLE READ
// snapshot, replacing O(N) sequential per-entry SQL traversals with 2 batch
// queries + MVCC-cached projection verification + in-memory closure staging.
func (s *Store) countClosureVisibleFast(ctx context.Context) (int, error) {
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	type docEID struct {
		doc string
		eid string
	}
	type entryInfo struct {
		status  string
		bodyLen int
	}

	headRev := make(map[string]int, 1024)
	drows, err := tx.Query(ctx, `SELECT doc_id, head_revision FROM pm_documents WHERE scope=$1`, s.scope)
	if err != nil {
		return 0, err
	}
	for drows.Next() {
		var doc string
		var rev int
		if err := drows.Scan(&doc, &rev); err != nil {
			drows.Close()
			return 0, err
		}
		headRev[doc] = rev
	}
	drows.Close()
	if err := drows.Err(); err != nil {
		return 0, err
	}
	if len(headRev) == 0 {
		return 0, nil
	}

	entries := make(map[pgstore.Anchor]entryInfo, len(headRev)*2)
	headStatus := make(map[docEID]string, len(headRev))
	activeHeads := make([]pgstore.Anchor, 0, len(headRev))

	erows, err := tx.Query(ctx, `
		SELECT doc_id, revision, eid, status, octet_length(body)
		FROM pm_entries
		WHERE scope=$1`, s.scope)
	if err != nil {
		return 0, err
	}
	for erows.Next() {
		var a pgstore.Anchor
		var info entryInfo
		if err := erows.Scan(&a.Doc, &a.Revision, &a.EID, &info.status, &info.bodyLen); err != nil {
			erows.Close()
			return 0, err
		}
		entries[a] = info
		if hr, ok := headRev[a.Doc]; ok && hr == a.Revision {
			headStatus[docEID{a.Doc, a.EID}] = info.status
			if info.status == "active" {
				activeHeads = append(activeHeads, a)
			}
		}
	}
	erows.Close()
	if err := erows.Err(); err != nil {
		return 0, err
	}
	if len(activeHeads) == 0 {
		return 0, nil
	}

	// Build exact adjacency lists matching pgstore/closure.go stage() lines 5 & 6.
	type edge struct {
		kind string
		src  pgstore.Anchor
		dst  pgstore.Anchor
	}
	localEdges := make(map[pgstore.Anchor][]edge, 1024)
	incomingHeadEdges := make(map[docEID][]edge, 1024)

	lrows, err := tx.Query(ctx, `
		SELECT doc_id, revision, src_eid, kind, dst_doc, dst_revision, dst_eid
		FROM pm_links
		WHERE scope=$1 AND kind IN ('requires', 'corrects', 'supplements', 'supersedes')`, s.scope)
	if err != nil {
		return 0, err
	}
	for lrows.Next() {
		var doc, srcEID, kind, dstDoc, dstEID string
		var rev, dstRev int
		if err := lrows.Scan(&doc, &rev, &srcEID, &kind, &dstDoc, &dstRev, &dstEID); err != nil {
			lrows.Close()
			return 0, err
		}
		src := pgstore.Anchor{Doc: doc, Revision: rev, EID: srcEID}
		dst := pgstore.Anchor{Doc: dstDoc, Revision: dstRev, EID: dstEID}
		e := edge{kind: kind, src: src, dst: dst}
		// Line 5a: outgoing requires/corrects/supplements/supersedes in u's revision.
		localEdges[src] = append(localEdges[src], e)
		// Line 5b: local incoming corrects/supplements/supersedes within the same doc@rev.
		if kind != "requires" && dst.Doc == doc && dst.Revision == rev {
			localEdges[dst] = append(localEdges[dst], e)
		}
		// Line 6: incoming corrects/supplements/supersedes from current head revision of any doc.
		if kind != "requires" && headRev[doc] == rev {
			incomingHeadEdges[docEID{dstDoc, dstEID}] = append(incomingHeadEdges[docEID{dstDoc, dstEID}], e)
		}
	}
	lrows.Close()
	if err := lrows.Err(); err != nil {
		return 0, err
	}

	// Collect all entries reachable from activeHeads and verify their manifests in one batch.
	allReferenced := make([]pgstore.Anchor, 0, len(activeHeads))
	refSeen := make(map[pgstore.Anchor]struct{}, len(activeHeads))
	addRef := func(a pgstore.Anchor) {
		if _, ok := refSeen[a]; ok {
			return
		}
		refSeen[a] = struct{}{}
		allReferenced = append(allReferenced, a)
	}
	for _, a := range activeHeads {
		addRef(a)
	}
	for _, list := range localEdges {
		for _, e := range list {
			addRef(e.src)
			addRef(e.dst)
		}
	}
	for _, list := range incomingHeadEdges {
		for _, e := range list {
			addRef(e.src)
			addRef(e.dst)
		}
	}

	entryReasons, err := s.entryReasonsBatch(ctx, tx, allReferenced)
	if err != nil {
		return 0, err
	}

	b := pgstore.DefaultBudgets()
	countable := 0
	var boundaryVerify []pgstore.Anchor

	for _, seed := range activeHeads {
		// Fast path: isolated entry with no mandatory edges.
		if len(localEdges[seed]) == 0 && len(incomingHeadEdges[docEID{seed.Doc, seed.EID}]) == 0 {
			info, ok := entries[seed]
			er, hasReason := entryReasons[seed]
			if !ok || info.status != "active" || !hasReason || er != "" {
				continue
			}
			if info.bodyLen > b.DocumentBytes {
				continue
			}
			if info.bodyLen > b.EncodedBytes/2 {
				boundaryVerify = append(boundaryVerify, seed)
				continue
			}
			countable++
			continue
		}

		// Exact BFS matching pgstore/closure.go stage() + closureCountable().
		queued := make(map[pgstore.Anchor]bool, 8)
		queue := make([]pgstore.Anchor, 0, 8)
		edgeSet := make(map[edge]struct{}, 8)
		docBytes := 0
		ok := true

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
			continue
		}
		for qi := 0; qi < len(queue) && ok; qi++ {
			u := queue[qi]
			info, exists := entries[u]
			if !exists {
				ok = false
				break
			}
			if st, hasHead := headStatus[docEID{u.Doc, u.EID}]; !hasHead || st != "active" {
				ok = false
				break
			}
			if er, hasReason := entryReasons[u]; !hasReason || er != "" {
				ok = false
				break
			}
			docBytes += info.bodyLen
			if docBytes > b.DocumentBytes {
				ok = false
				break
			}
			for _, e := range localEdges[u] {
				if _, dup := edgeSet[e]; !dup {
					if len(edgeSet) >= b.Edges {
						ok = false
						break
					}
					edgeSet[e] = struct{}{}
				}
				if !enqueue(e.src) || !enqueue(e.dst) {
					ok = false
					break
				}
			}
			if !ok {
				break
			}
			for _, e := range incomingHeadEdges[docEID{u.Doc, u.EID}] {
				if _, dup := edgeSet[e]; !dup {
					if len(edgeSet) >= b.Edges {
						ok = false
						break
					}
					edgeSet[e] = struct{}{}
				}
				if !enqueue(e.src) || !enqueue(e.dst) {
					ok = false
					break
				}
			}
		}
		if !ok {
			continue
		}
		// Conservative JSON encoded-size check: only delegate to kernel Closure()
		// in the rare case where total body+structure bytes approach EncodedBytes.
		estEncoded := docBytes + len(queued)*160 + len(edgeSet)*160
		if estEncoded > b.EncodedBytes/2 {
			boundaryVerify = append(boundaryVerify, seed)
			continue
		}
		countable++
	}

	if err := tx.Rollback(ctx); err != nil && err != pgx.ErrTxClosed {
		return 0, fmt.Errorf("rollback count snapshot: %w", err)
	}

	for _, seed := range boundaryVerify {
		if _, err := s.pg.ReadClosure(ctx, s.scope, []pgstore.Anchor{seed}, b); err == nil {
			countable++
		}
	}
	return countable, nil
}

// admittedProjectionsFast evaluates pgstore.Gate(GateEntryAware) in batch for
// any slice of projection IDs inside one REPEATABLE READ snapshot. It enforces
// both Visible_T (live withdrawn + MVCC-cached SHA-256) and W^up_T (every active
// head entry citing any backing projection or source key must have a healthy
// mandatory closure under DefaultGateLimits().Closure), matching GateEntryAware
// semantics while avoiding repeated PL/pgSQL TOAST detoasting.
func (s *Store) admittedProjectionsFast(ctx context.Context, unique []string) (map[string]bool, error) {
	ok := make(map[string]bool, len(unique))
	if len(unique) == 0 {
		return ok, nil
	}

	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 1. Verify Visible_T for all unique candidate projections in one batch.
	reasons, err := s.projectionReasonsBatch(ctx, tx, unique)
	if err != nil {
		return nil, err
	}
	validIDs := make([]string, 0, len(unique))
	for _, id := range unique {
		if r, exists := reasons[id]; exists && r == "" {
			validIDs = append(validIDs, id)
		}
	}
	if len(validIDs) == 0 {
		return ok, nil
	}

	// 2. Collect backing keys (projection_id + source_id across ancestor chain)
	// for every valid candidate projection in a single recursive query.
	krows, err := tx.Query(ctx, `
		WITH RECURSIVE chain(root_id, projection_id, source_id, parent, depth) AS (
			SELECT projection_id, projection_id, source_id, parent_projection_id, 0
			FROM pm_projections
			WHERE scope=$1 AND projection_id = ANY($2)
			UNION ALL
			SELECT c.root_id, p.projection_id, p.source_id, p.parent_projection_id, c.depth + 1
			FROM pm_projections p
			JOIN chain c ON p.scope=$1 AND p.projection_id = c.parent
			WHERE c.depth < 16
		)
		SELECT root_id, projection_id, source_id FROM chain`, s.scope, validIDs)
	if err != nil {
		return nil, err
	}
	projKeys := make(map[string][]string, len(validIDs))
	allKeysSet := map[string]struct{}{}
	for krows.Next() {
		var rootID, pid, sid string
		if err := krows.Scan(&rootID, &pid, &sid); err != nil {
			krows.Close()
			return nil, err
		}
		projKeys[rootID] = append(projKeys[rootID], pid, sid)
		allKeysSet[pid] = struct{}{}
		allKeysSet[sid] = struct{}{}
	}
	krows.Close()
	if err := krows.Err(); err != nil {
		return nil, err
	}
	allKeys := make([]string, 0, len(allKeysSet))
	for k := range allKeysSet {
		allKeys = append(allKeys, k)
	}

	// 3. Find all active head entries whose manifest cites any backing key
	// (matching entryCitingEntries in pgstore/optimizations.go). Drive from the
	// small active-head manifest (~10K rows) rather than scanning pm_projections (~1.5M rows).
	keyToEntries := map[string][]pgstore.Anchor{}
	citedSet := map[pgstore.Anchor]struct{}{}
	if len(allKeys) > 0 {
		crows, err := tx.Query(ctx, `
			WITH entry_cites AS (
				SELECT e.doc_id, e.revision, e.eid, p.projection_id, p.source_id
				FROM pm_documents d
				JOIN pm_entries e ON e.scope=d.scope AND e.doc_id=d.doc_id AND e.revision=d.head_revision AND e.status='active'
				JOIN pm_entry_manifest em ON em.scope=e.scope AND em.doc_id=e.doc_id AND em.revision=e.revision AND em.eid=e.eid
				JOIN pm_projections p ON p.scope=em.scope AND p.projection_id=em.projection_id
				WHERE d.scope=$1 AND (p.projection_id = ANY($2) OR p.source_id = ANY($2))
			),
			rev_cites AS (
				SELECT e.doc_id, e.revision, e.eid, p.projection_id, p.source_id
				FROM pm_documents d
				JOIN pm_entries e ON e.scope=d.scope AND e.doc_id=d.doc_id AND e.revision=d.head_revision AND e.status='active'
				JOIN pm_manifest dm ON dm.scope=e.scope AND dm.doc_id=e.doc_id AND dm.revision=e.revision
				JOIN pm_projections p ON p.scope=dm.scope AND p.projection_id=dm.projection_id
				WHERE d.scope=$1
					AND NOT EXISTS (
						SELECT 1 FROM pm_entry_manifest x
						WHERE x.scope=e.scope AND x.doc_id=e.doc_id AND x.revision=e.revision
					)
					AND (p.projection_id = ANY($2) OR p.source_id = ANY($2))
			)
			SELECT DISTINCT doc_id, revision, eid, projection_id, source_id FROM (
				SELECT * FROM entry_cites
				UNION ALL
				SELECT * FROM rev_cites
			) u`, s.scope, allKeys)
		if err != nil {
			return nil, err
		}
		for crows.Next() {
			var a pgstore.Anchor
			var pid, sid string
			if err := crows.Scan(&a.Doc, &a.Revision, &a.EID, &pid, &sid); err != nil {
				crows.Close()
				return nil, err
			}
			citedSet[a] = struct{}{}
			if _, ok := allKeysSet[pid]; ok {
				keyToEntries[pid] = append(keyToEntries[pid], a)
			}
			if _, ok := allKeysSet[sid]; ok {
				keyToEntries[sid] = append(keyToEntries[sid], a)
			}
		}
		crows.Close()
		if err := crows.Err(); err != nil {
			return nil, err
		}
	}

	// Fast path: no citing entries at all -> every Visible_T candidate is admitted.
	if len(citedSet) == 0 {
		for _, id := range validIDs {
			ok[id] = true
		}
		return ok, nil
	}

	// 4. Evaluate closure health for every unique cited entry inside the same snapshot
	// using targeted frontier BFS (when <=64 seeds) or batch scope preload.
	entryHealthy, err := s.verifyCitedClosuresTx(ctx, tx, citedSet)
	if err != nil {
		return nil, err
	}
	if err := tx.Rollback(ctx); err != nil && err != pgx.ErrTxClosed {
		return nil, fmt.Errorf("rollback gate snapshot: %w", err)
	}

	// 5. Admit each valid projection iff EVERY entry citing any of its backing keys is healthy.
	for _, id := range validIDs {
		admitted := true
		for _, k := range projKeys[id] {
			for _, e := range keyToEntries[k] {
				if !entryHealthy[e] {
					admitted = false
					break
				}
			}
			if !admitted {
				break
			}
		}
		ok[id] = admitted
	}
	return ok, nil
}

// EntryReasonsBatch evaluates pm_entry_reason in batch using MVCC-verified
// projection caching. Empty string means Visible_T.
func (s *Store) EntryReasonsBatch(ctx context.Context, anchors []pgstore.Anchor) (map[pgstore.Anchor]string, error) {
	return s.entryReasonsBatch(ctx, s.db, anchors)
}

// WarmVisibilityCache asynchronously populates the MVCC-bound SHA-256 cache for
// active head memories so the first /status, Memories, and Diary Graph requests
// after daemon boot avoid cold TOAST decompression latency.
func (s *Store) WarmVisibilityCache(ctx context.Context) {
	rows, err := s.db.Query(ctx, `
		SELECT d.doc_id, d.head_revision, e.eid
		FROM pm_documents d
		JOIN pm_entries e ON e.scope=d.scope AND e.doc_id=d.doc_id AND e.revision=d.head_revision
		WHERE d.scope=$1 AND e.status='active'`, s.scope)
	if err != nil {
		return
	}
	var anchors []pgstore.Anchor
	for rows.Next() {
		var a pgstore.Anchor
		if rows.Scan(&a.Doc, &a.Revision, &a.EID) == nil {
			anchors = append(anchors, a)
		}
	}
	rows.Close()
	if len(anchors) > 0 {
		_, _ = s.entryReasonsBatch(ctx, s.db, anchors)
	}
}
