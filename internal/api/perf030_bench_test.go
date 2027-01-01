package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/core/guard"
	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pi-dal/smashmem/internal/api"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/store"
)

type perf030Fixture struct {
	srvPG            *pgtest.Server
	pool             *pgxpool.Pool
	store            *store.Store
	ts               *httptest.Server
	megaThreadID     string
	megaSessionID    string
	megaSources      []string
	longToolStepID   string
	tailSearchNeedle string
	midSearchNeedle  string
	totalArtifacts   int
	totalMsgArts     int
	totalToolArts    int
	smashStepCount   int
	activeDHeads     int
	citingDepSource  string
}

func (f *perf030Fixture) newFreshStoreAndServer(t *testing.T) (*store.Store, *httptest.Server) {
	t.Helper()
	freshStore := store.New(f.pool, f.store.Scope())
	cfg := config.Default()
	imp := importers.NewManager(freshStore, cfg.Sources)
	srv := httptest.NewServer(api.New(cfg, freshStore, imp, nil, "16.15").Handler())
	t.Cleanup(srv.Close)
	return freshStore, srv
}

// seedPerf030RealisticDataset builds a realistic O(n) synthetic pgtest database matching production shape:
//   - 1 mega thread with 30,000 artifacts across 12 incremental chunked M0 sources (content-addressed 64 KiB chunks),
//     long tool outputs (~18 KiB), mixed Chinese/English UTF-8 text (including around 4096B truncation boundary),
//     shared content-addressed bodies (pm_artifact_bodies / pm_projection_bodies) + inline bodies,
//     multi-artifact steps (2-3 artifacts sharing step_idx), depth-1 child projections, and SmashMem tool calls.
//   - 24 normal threads (~144 steps) + 6 medium threads (~450-1600 steps) for realistic multi-session index depth.
//   - 8,585 active head Layer-D memories + 350 historical revisions + 600 typed links (mixed inline & chunked M0 sources,
//     including 8 active head memories citing projections across prefix/middle/latest sources of the 30k mega session).
func seedPerf030RealisticDataset(t *testing.T) *perf030Fixture {
	t.Helper()
	seedStart := time.Now()
	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srvPG.Stop)

	ctx := context.Background()
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	t.Cleanup(cleanup)

	const scope = "perf030-bench"
	s := store.New(pool, scope)
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	fix := &perf030Fixture{
		srvPG:            srvPG,
		pool:             pool,
		store:            s,
		megaThreadID:     "pi:perf030-mega-30k",
		megaSessionID:    "sess-mega-30k",
		tailSearchNeedle: "TAIL_ANCHOR_28403_深层尾部检索命中",
		midSearchNeedle:  "MID_NEEDLE_15001_中文性能定位",
		totalArtifacts:   30000,
		activeDHeads:     8585,
	}

	// Build 30,000 artifacts across 12 incremental M0 sources (2,500 artifacts per append).
	const numIncSources = 12
	const artsPerSource = 2500
	const chunkSize = pgstore.DefaultSourceChunkSize // 65536

	// Pre-build reusable realistic tool bodies so shared content reuse (pm_artifact_bodies / pm_projection_bodies)
	// reflects real repeated tool calls/outputs alongside unique bodies.
	repeatedToolCalls := []string{
		`bash {"command":"git status -sb && go vet ./..."}`,
		`read_file {"path":"internal/store/thread_activity.go","start_line":1,"end_line":120}`,
		`rg {"pattern":"verifyThreadSessionAdmitted","path":"internal/"}`,
		`bash {"command":"go test -count=1 ./internal/store -run TestFastVisibility"}`,
	}
	repeatedToolReturns := []string{
		"## perf/v0.1.30-session-latency\nok\tgithub.com/pi-dal/smashmem/internal/store\t0.412s\n构建与静态检查通过，无额外警告。",
		"internal/store/thread_activity.go:81:func (s *Store) verifyThreadSessionAdmitted(ctx context.Context, threadID string) (Thread, error) {\ninternal/store/thread_activity.go:159:\tt, err := s.verifyThreadSessionAdmitted(ctx, threadID)",
	}
	// ~18.5 KiB multi-line mixed ZH/EN long tool output with UTF-8 multi-byte chars crossing byte 4096.
	var longToolBuilder strings.Builder
	longToolBuilder.WriteString("LONG_TOOL_HEADER_诊断开始: PostgreSQL EXPLAIN ANALYZE BUFFERS 采样报告\n")
	for ln := 1; ln <= 230; ln++ {
		fmt.Fprintf(&longToolBuilder, "line-%03d: -> Index Scan using pm_hg_artifacts_scope_sess_step_idx (actual time=0.%03d..1.%03d rows=60 loops=1) 缓冲区命中 shared hit=%d 汉字边界测试\n",
			ln, ln%997, (ln*7)%997, 12+ln)
	}
	baseLongToolOutput := longToolBuilder.String() // ~31 KiB

	var rawTranscript bytes.Buffer
	incEndOffsets := make([]int, numIncSources)
	incSources := make([]string, numIncSources)
	for k := 0; k < numIncSources; k++ {
		incSources[k] = fmt.Sprintf("src-mega-30k-inc-%02d", k)
	}
	fix.megaSources = incSources

	type projSpec struct {
		id          string
		sourceID    string
		parent      any
		start       int
		end         int
		digest      []byte
		body        string
		useShared   bool
		bodySHA     []byte
	}
	type artSpec struct {
		sessionID string
		id        string
		kind      string
		step      int
		body      string
		useShared bool
		bodySHA   []byte
		projID    string
	}

	projBodies := make(map[string]string, 24000)
	artBodies := make(map[string]string, 20000)
	projs := make([]projSpec, 0, 38500)
	arts := make([]artSpec, 0, 38500)

	registerProj := func(ps projSpec) {
		if ps.useShared {
			sum := sha256.Sum256([]byte(ps.body))
			ps.bodySHA = sum[:]
			projBodies[string(ps.bodySHA)] = ps.body
		}
		projs = append(projs, ps)
	}
	registerArt := func(as artSpec) {
		if as.useShared {
			sum := sha256.Sum256([]byte(as.body))
			as.bodySHA = sum[:]
			artBodies[string(as.bodySHA)] = as.body
		}
		arts = append(arts, as)
	}

	stepNum := 0
	subIdx := 0
	var megaCitingProjIDs []string

	for i := 0; i < fix.totalArtifacts; i++ {
		srcIdx := i / artsPerSource
		srcID := incSources[srcIdx]

		// Realistic multi-artifact steps: every 5th step groups 2 or 3 artifacts at the same step_idx!
		if i == 0 || (i%7 != 2 && i%11 != 4) {
			stepNum++
			subIdx = 0
		} else {
			subIdx++
		}

		var kind, roleTag, body string
		useShared := i%10 < 7 // 70% content-reuse shared table, 30% legacy inline column

		switch i % 4 {
		case 0:
			kind = string(pgstore.HGMessage)
			roleTag = "user"
			fix.totalMsgArts++
			if i == 15000 {
				body = fmt.Sprintf("用户提问 #%05d: 请检查长会话延迟瓶颈 %s 并保持严格 MVCC 快照语义。", i+1, fix.midSearchNeedle)
			} else if i%24 == 0 {
				body = "请继续验证当前模块的分页偏移与撤回一致性，确保零旧正文泄露。"
			} else {
				body = fmt.Sprintf("User turn %05d (步骤 %d): inspect latency & buffer hits for batch-%03d", i+1, stepNum, i/60)
			}
		case 1:
			kind = string(pgstore.HGToolCall)
			roleTag = "tool_call"
			fix.totalToolArts++
			if i < 18000 && i%1000 == 1 {
				// 18 genuine SmashMem tool calls across the session
				fix.smashStepCount++
				if i%2000 == 1 {
					body = fmt.Sprintf(`smash_recall {"query":"session visibility gate batch %d","workspace":"/tmp/ws-perf030"}`, i)
				} else {
					body = fmt.Sprintf(`bash {"command":"smashmem memories search --json 'closure latency %d'"}`, i)
				}
			} else if i%3 == 0 {
				body = repeatedToolCalls[(i/4)%len(repeatedToolCalls)]
			} else {
				body = fmt.Sprintf(`read_file {"path":"internal/store/module_%03d.go","start_line":%d,"end_line":%d}`, i%120, (i%50)+1, (i%50)+80)
			}
		case 2:
			kind = string(pgstore.HGToolReturn)
			roleTag = "tool_return"
			fix.totalToolArts++
			if i%20 == 2 {
				// Long tool output (~31 KiB) — ~1,500 such steps -> ~46 MB total session payload!
				tail := fmt.Sprintf("LONG_TOOL_FOOTER_step_%05d", i+1)
				if i == 28402 {
					tail = tail + " " + fix.tailSearchNeedle
				}
				body = baseLongToolOutput + tail
				if fix.longToolStepID == "" {
					fix.longToolStepID = fmt.Sprintf("art-mega-s%05d-%02d", stepNum, subIdx)
				}
			} else if i%3 == 1 {
				body = repeatedToolReturns[(i/4)%len(repeatedToolReturns)]
			} else {
				body = fmt.Sprintf("ok\tpkg/component_%03d\t0.%03ds (记录 %05d 验证通过)", i%90, (i*13)%999, i+1)
			}
		default:
			kind = string(pgstore.HGMessage)
			roleTag = "assistant"
			fix.totalMsgArts++
			body = fmt.Sprintf("Assistant 结论 %05d: 已核实 step=%d 的快照读边界与缓存命中率 (sub=%d)。", i+1, stepNum, subIdx)
		}

		rawLine := fmt.Sprintf("[%s step=%d] %s\n", roleTag, stepNum, body)
		start := rawTranscript.Len()
		rawTranscript.WriteString(rawLine)
		end := rawTranscript.Len()
		if (i+1)%artsPerSource == 0 {
			incEndOffsets[srcIdx] = end
		}

		rootPID := fmt.Sprintf("proj-mega-s%05d-%02d", stepNum, subIdx)
		artID := fmt.Sprintf("art-mega-s%05d-%02d", stepNum, subIdx)
		sum := sha256.Sum256(rawTranscript.Bytes()[start:end])

		registerProj(projSpec{
			id:        rootPID,
			sourceID:  srcID,
			parent:    nil,
			start:     start,
			end:       end,
			digest:    sum[:],
			body:      rawLine,
			useShared: useShared,
		})

		artPID := rootPID
		// Every 1500th artifact attaches to a depth-1 child projection (modeling >96 KiB split projections).
		if i%1500 == 2 && end-start > 128 {
			childPID := rootPID + "-c0"
			cEnd := start + 128
			cText := string(rawTranscript.Bytes()[start:cEnd])
			cSum := sha256.Sum256(rawTranscript.Bytes()[start:cEnd])
			registerProj(projSpec{
				id:        childPID,
				sourceID:  srcID,
				parent:    rootPID,
				start:     start,
				end:       cEnd,
				digest:    cSum[:],
				body:      cText,
				useShared: true,
			})
			artPID = childPID
		}

		registerArt(artSpec{
			sessionID: fix.megaSessionID,
			id:        artID,
			kind:      kind,
			step:      stepNum,
			body:      body,
			useShared: useShared,
			projID:    artPID,
		})

		if i == 100 || i == 4000 || i == 12500 || i == 19000 || i == 25500 || i == 29900 {
			megaCitingProjIDs = append(megaCitingProjIDs, artPID)
		}
	}

	fullRaw := rawTranscript.Bytes()

	// Deduplicate 64 KiB chunks across all 12 incremental M0 sources in O(n).
	type chunkRow struct {
		sha []byte
		len int
		dat []byte
	}
	uniqueChunks := make(map[string]chunkRow, len(fullRaw)/chunkSize+16)
	var sourceRows [][]any
	var chunkRefRows [][]any
	var threadSourceRows [][]any
	now := time.Now().UTC()

	for k := 0; k < numIncSources; k++ {
		srcID := incSources[k]
		srcLen := incEndOffsets[k]
		srcBytes := fullRaw[:srcLen]
		fullSum := sha256.Sum256(srcBytes)
		sourceRows = append(sourceRows, []any{
			scope, srcID, nil, false, pgstore.SourceStorageChunked, srcLen, fullSum[:],
		})
		threadSourceRows = append(threadSourceRows, []any{
			scope, fix.megaThreadID, fix.megaSessionID, srcID, "/tmp/ws-perf030", now,
		})
		cIdx := 0
		for off := 0; off < srcLen; off += chunkSize {
			cEnd := min(off+chunkSize, srcLen)
			blk := srcBytes[off:cEnd]
			cSum := sha256.Sum256(blk)
			key := string(cSum[:])
			if _, exists := uniqueChunks[key]; !exists {
				cp := make([]byte, len(blk))
				copy(cp, blk)
				uniqueChunks[key] = chunkRow{sha: cSum[:], len: len(cp), dat: cp}
			}
			chunkRefRows = append(chunkRefRows, []any{
				scope, srcID, cIdx, cSum[:], off, cEnd,
			})
			cIdx++
		}
	}

	// Add 24 normal sessions (~140 steps) + 6 medium sessions (~600 steps) so B-tree indexes have realistic multi-session distribution.
	var extraThreads []store.Thread
	for ti := 0; ti < 30; ti++ {
		nSteps := 144
		if ti >= 24 {
			nSteps = 620
		}
		tid := fmt.Sprintf("codex:bg-thread-%02d", ti)
		srcID := fmt.Sprintf("src-bg-%02d", ti)
		sessID := fmt.Sprintf("sess-bg-%02d", ti)
		var buf bytes.Buffer
		type bgSpan struct {
			start, end int
			line, body string
			kind       string
		}
		bgSpans := make([]bgSpan, nSteps)
		for st := 1; st <= nSteps; st++ {
			kind := string(pgstore.HGMessage)
			role := "user"
			if st%4 == 2 {
				kind = string(pgstore.HGToolCall)
				role = "tool_call"
			} else if st%4 == 3 {
				kind = string(pgstore.HGToolReturn)
				role = "tool_return"
			} else if st%4 == 0 {
				role = "assistant"
			}
			b := fmt.Sprintf("background thread %02d step %04d payload summary", ti, st)
			ln := fmt.Sprintf("[%s step=%d] %s\n", role, st, b)
			s0 := buf.Len()
			buf.WriteString(ln)
			bgSpans[st-1] = bgSpan{start: s0, end: buf.Len(), line: ln, body: b, kind: kind}
		}
		rawBG := buf.Bytes()
		if len(rawBG) >= chunkSize {
			bgSum := sha256.Sum256(rawBG)
			sourceRows = append(sourceRows, []any{scope, srcID, nil, false, pgstore.SourceStorageChunked, len(rawBG), bgSum[:]})
			cIdx := 0
			for off := 0; off < len(rawBG); off += chunkSize {
				cEnd := min(off+chunkSize, len(rawBG))
				blk := rawBG[off:cEnd]
				cSum := sha256.Sum256(blk)
				key := string(cSum[:])
				if _, exists := uniqueChunks[key]; !exists {
					cp := make([]byte, len(blk))
					copy(cp, blk)
					uniqueChunks[key] = chunkRow{sha: cSum[:], len: len(cp), dat: cp}
				}
				chunkRefRows = append(chunkRefRows, []any{scope, srcID, cIdx, cSum[:], off, cEnd})
				cIdx++
			}
		} else {
			sourceRows = append(sourceRows, []any{scope, srcID, rawBG, false, pgstore.SourceStorageInline, nil, nil})
		}
		threadSourceRows = append(threadSourceRows, []any{scope, tid, sessID, srcID, "/tmp/ws-bg", now})
		for st, sp := range bgSpans {
			pid := fmt.Sprintf("proj-bg-%02d-%04d", ti, st+1)
			aid := fmt.Sprintf("art-bg-%02d-%04d", ti, st+1)
			sum := sha256.Sum256(rawBG[sp.start:sp.end])
			registerProj(projSpec{
				id: pid, sourceID: srcID, parent: nil, start: sp.start, end: sp.end,
				digest: sum[:], body: sp.line, useShared: true,
			})
			registerArt(artSpec{
				sessionID: sessID, id: aid, kind: sp.kind, step: st + 1,
				body: sp.body, useShared: true, projID: pid,
			})
		}
		extraThreads = append(extraThreads, store.Thread{
			ThreadID:      tid,
			SourceKind:    "codex",
			SourceID:      srcID,
			SessionID:     sessID,
			Title:         fmt.Sprintf("Background engineering session %02d", ti),
			Workspace:     "/tmp/ws-bg",
			TurnCount:     nSteps / 2,
			ArtifactCount: nSteps,
			StartedAt:     now.Add(-time.Duration(ti+2) * time.Hour),
			UpdatedAt:     now.Add(-time.Duration(ti+1) * time.Minute),
		})
	}

	// Seed Layer-D: 8,585 active head memories + 350 historical revisions + 600 typed links
	// backed by 140 inline M0 sources + 28 chunked M0 sources + 6 citations onto mega-30k projections.
	const numDInlineSrc = 140
	const numDChunkedSrc = 28
	dInlineBodies := make([][]byte, numDInlineSrc)
	for i := 0; i < numDInlineSrc; i++ {
		b := []byte(fmt.Sprintf("d-inline-src-%03d %s\n", i, strings.Repeat("verified architecture constraint snapshot ", 90)))
		dInlineBodies[i] = b
		srcID := fmt.Sprintf("src-d-in-%03d", i)
		if i == 0 {
			fix.citingDepSource = srcID
		}
		sourceRows = append(sourceRows, []any{scope, srcID, b, false, pgstore.SourceStorageInline, nil, nil})
	}
	dChunkedBodies := make([][]byte, numDChunkedSrc)
	for i := 0; i < numDChunkedSrc; i++ {
		b := bytes.Repeat([]byte(fmt.Sprintf("d-chunked-%02d-0123456789abcdef", i)), 4800) // ~139 KiB -> 3 chunks
		dChunkedBodies[i] = b
		srcID := fmt.Sprintf("src-d-ch-%03d", i)
		bgSum := sha256.Sum256(b)
		sourceRows = append(sourceRows, []any{scope, srcID, nil, false, pgstore.SourceStorageChunked, len(b), bgSum[:]})
		cIdx := 0
		for off := 0; off < len(b); off += chunkSize {
			cEnd := min(off+chunkSize, len(b))
			blk := b[off:cEnd]
			cSum := sha256.Sum256(blk)
			key := string(cSum[:])
			if _, exists := uniqueChunks[key]; !exists {
				cp := make([]byte, len(blk))
				copy(cp, blk)
				uniqueChunks[key] = chunkRow{sha: cSum[:], len: len(cp), dat: cp}
			}
			chunkRefRows = append(chunkRefRows, []any{scope, srcID, cIdx, cSum[:], off, cEnd})
			cIdx++
		}
	}

	docRows := make([][]any, 0, fix.activeDHeads)
	revRows := make([][]any, 0, fix.activeDHeads+350)
	entryRows := make([][]any, 0, fix.activeDHeads+350)
	emRows := make([][]any, 0, fix.activeDHeads+350)
	manRows := make([][]any, 0, fix.activeDHeads+350)
	metaRows := make([][]any, 0, fix.activeDHeads)

	for i := 0; i < fix.activeDHeads; i++ {
		docID := fmt.Sprintf("mem-d-%05d", i)
		headRev := 1
		if i < 350 {
			headRev = 2
		}

		var pid string
		if i >= 10 && i < 10+len(megaCitingProjIDs) {
			// Active head memories directly citing projections of sess-mega-30k across prefix/mid/tail sources!
			pid = megaCitingProjIDs[i-10]
		} else {
			pid = fmt.Sprintf("proj-d-%05d", i)
			if i%5 == 0 {
				ci := i % numDChunkedSrc
				srcID := fmt.Sprintf("src-d-ch-%03d", ci)
				st := chunkSize - 40 - (i % 20)
				en := chunkSize + 56 + (i % 20)
				win := dChunkedBodies[ci][st:en]
				sum := sha256.Sum256(win)
				registerProj(projSpec{
					id: pid, sourceID: srcID, parent: nil, start: st, end: en,
					digest: sum[:], body: string(win), useShared: true,
				})
			} else {
				ii := i % numDInlineSrc
				srcID := fmt.Sprintf("src-d-in-%03d", ii)
				st := (i % 16) * 24
				en := st + 120
				win := dInlineBodies[ii][st:en]
				sum := sha256.Sum256(win)
				registerProj(projSpec{
					id: pid, sourceID: srcID, parent: nil, start: st, end: en,
					digest: sum[:], body: string(win), useShared: i%2 == 0,
				})
			}
		}

		docRows = append(docRows, []any{scope, docID, headRev})
		if headRev == 2 {
			oldBody := fmt.Sprintf("historical revision 1 for %s", docID)
			revRows = append(revRows, []any{scope, docID, 1})
			entryRows = append(entryRows, []any{scope, docID, 1, "e1", oldBody, "active"})
			emRows = append(emRows, []any{scope, docID, 1, "e1", pid})
			manRows = append(manRows, []any{scope, docID, 1, pid})
		}

		body := fmt.Sprintf("architectural invariant %05d: keep MVCC snapshot reads isolated (项目记忆规则 %05d)", i, i)
		switch i {
		case 0:
			body = "bash deploy-cluster requires verified snapshot prerequisite"
		case 1:
			body = "write config/prod-cluster.yaml follows deploy-cluster prerequisite"
		case 10:
			body = "edit internal/store/session.go distilled from mega session prefix"
		}
		revRows = append(revRows, []any{scope, docID, headRev})
		entryRows = append(entryRows, []any{scope, docID, headRev, "e1", body, "active"})
		emRows = append(emRows, []any{scope, docID, headRev, "e1", pid})
		manRows = append(manRows, []any{scope, docID, headRev, pid})
		metaRows = append(metaRows, []any{
			scope, docID, headRev, "e1", fmt.Sprintf("Memory %05d", i), "decision", 0.7,
			[]string{"perf", "mvcc"}, "manual", "/tmp/ws-perf030", now,
		})
	}

	// 600 typed dependency links (including mem-d-00001 -> mem-d-00000 and citing memory mem-d-00010 -> mem-d-00000).
	revOf := func(idx int) int {
		if idx < 350 {
			return 2
		}
		return 1
	}
	linkRows := make([][]any, 0, 600)
	linkRows = append(linkRows,
		[]any{scope, "mem-d-00001", revOf(1), "e1", pgstore.Requires, "mem-d-00000", revOf(0), "e1"},
		[]any{scope, "mem-d-00010", revOf(10), "e1", pgstore.Requires, "mem-d-00000", revOf(0), "e1"},
	)
	for i := 50; i < 648; i++ {
		kind := pgstore.Requires
		switch i % 4 {
		case 1:
			kind = pgstore.Supplements
		case 2:
			kind = pgstore.Corrects
		case 3:
			kind = pgstore.Related
		}
		linkRows = append(linkRows, []any{
			scope, fmt.Sprintf("mem-d-%05d", i+1), revOf(i+1), "e1",
			kind, fmt.Sprintf("mem-d-%05d", i), revOf(i), "e1",
		})
	}

	// Bulk-copy everything inside ONE transaction.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin bulk seed tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	copyTbl := func(name string, cols []string, rows [][]any) {
		t.Helper()
		if len(rows) == 0 {
			return
		}
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{name}, cols, pgx.CopyFromRows(rows)); err != nil {
			t.Fatalf("CopyFrom %s (%d rows): %v", name, len(rows), err)
		}
	}

	chunkRows := make([][]any, 0, len(uniqueChunks))
	for _, cr := range uniqueChunks {
		chunkRows = append(chunkRows, []any{scope, cr.sha, cr.len, cr.dat})
	}
	projBodyRows := make([][]any, 0, len(projBodies))
	for shaKey, b := range projBodies {
		projBodyRows = append(projBodyRows, []any{scope, []byte(shaKey), b})
	}
	artBodyRows := make([][]any, 0, len(artBodies))
	for shaKey, b := range artBodies {
		artBodyRows = append(artBodyRows, []any{scope, []byte(shaKey), b})
	}
	projRows := make([][]any, 0, len(projs))
	for _, ps := range projs {
		if ps.useShared {
			projRows = append(projRows, []any{scope, ps.id, ps.sourceID, ps.parent, ps.start, ps.end, ps.digest, nil, ps.bodySHA, false, "active"})
		} else {
			projRows = append(projRows, []any{scope, ps.id, ps.sourceID, ps.parent, ps.start, ps.end, ps.digest, ps.body, nil, false, "active"})
		}
	}
	artRows := make([][]any, 0, len(arts))
	for _, as := range arts {
		if as.useShared {
			artRows = append(artRows, []any{scope, as.sessionID, as.id, as.kind, as.step, nil, as.bodySHA, []string{}, as.projID})
		} else {
			artRows = append(artRows, []any{scope, as.sessionID, as.id, as.kind, as.step, as.body, nil, []string{}, as.projID})
		}
	}

	copyTbl("pm_sources", []string{"scope", "source_id", "body", "withdrawn", "storage_mode", "body_bytes", "body_sha256"}, sourceRows)
	copyTbl("pm_source_chunks", []string{"scope", "chunk_sha256", "byte_length", "data"}, chunkRows)
	copyTbl("pm_source_chunk_refs", []string{"scope", "source_id", "chunk_idx", "chunk_sha256", "byte_start", "byte_end"}, chunkRefRows)
	copyTbl("pm_projection_bodies", []string{"scope", "body_sha256", "body"}, projBodyRows)
	copyTbl("pm_projections", []string{"scope", "projection_id", "source_id", "parent_projection_id", "byte_start", "byte_end", "digest", "body", "body_sha256", "is_meta", "branch_state"}, projRows)
	copyTbl("pm_artifact_bodies", []string{"scope", "body_sha256", "body"}, artBodyRows)
	copyTbl("pm_hg_artifacts", []string{"scope", "session_id", "artifact_id", "kind", "step_idx", "body", "body_sha256", "entities", "projection_id"}, artRows)
	copyTbl("pm_documents", []string{"scope", "doc_id", "head_revision"}, docRows)
	copyTbl("pm_revisions", []string{"scope", "doc_id", "revision"}, revRows)
	copyTbl("pm_entries", []string{"scope", "doc_id", "revision", "eid", "body", "status"}, entryRows)
	copyTbl("pm_entry_manifest", []string{"scope", "doc_id", "revision", "eid", "projection_id"}, emRows)
	copyTbl("pm_manifest", []string{"scope", "doc_id", "revision", "projection_id"}, manRows)
	copyTbl("pm_links", []string{"scope", "doc_id", "revision", "src_eid", "kind", "dst_doc", "dst_revision", "dst_eid"}, linkRows)
	copyTbl("sm_memory_meta", []string{"scope", "doc", "revision", "eid", "title", "unit_type", "importance", "labels", "origin", "workspace", "created_at"}, metaRows)
	copyTbl("sm_thread_sources", []string{"scope", "thread_id", "session_id", "source_id", "workspace", "created_at"}, threadSourceRows)

	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit bulk seed tx: %v", err)
	}

	// Upsert mega thread + background threads + 3 live AgentHits on mega thread.
	if err := s.UpsertThread(ctx, store.Thread{
		ThreadID:      fix.megaThreadID,
		SourceKind:    "pi",
		SourceID:      incSources[len(incSources)-1],
		SessionID:     fix.megaSessionID,
		Title:         "Mega 30k-step mixed ZH/EN performance investigation",
		Workspace:     "/tmp/ws-perf030",
		TurnCount:     fix.totalArtifacts / 2,
		ArtifactCount: fix.totalArtifacts,
		StartedAt:     now.Add(-6 * time.Hour),
		UpdatedAt:     now,
	}); err != nil {
		t.Fatalf("UpsertThread mega: %v", err)
	}
	for _, bg := range extraThreads {
		if err := s.UpsertThread(ctx, bg); err != nil {
			t.Fatalf("UpsertThread %s: %v", bg.ThreadID, err)
		}
	}
	for hi := 0; hi < 3; hi++ {
		if _, err := s.RecordAgentHit(ctx, store.AgentHitInput{
			Agent:        "pi",
			Transport:    "mcp",
			Action:       "smash_recall",
			Outcome:      "hit",
			Workspace:    "/tmp/ws-perf030",
			ThreadID:     fix.megaThreadID,
			SessionID:    fix.megaSessionID,
			Query:        fmt.Sprintf("snapshot latency probe %d", hi+1),
			MatchedDocs:  []string{"mem-d-00010"},
			PayloadBytes: 512,
			DurationMs:   3.4,
		}); err != nil {
			t.Fatalf("RecordAgentHit %d: %v", hi, err)
		}
	}

	if _, err := pool.Exec(ctx, `VACUUM ANALYZE`); err != nil {
		t.Fatalf("VACUUM ANALYZE: %v", err)
	}

	cfg := config.Default()
	imp := importers.NewManager(s, cfg.Sources)
	fix.ts = httptest.NewServer(api.New(cfg, s, imp, nil, "16.15").Handler())
	t.Cleanup(fix.ts.Close)

	t.Logf("PERF030_SEED_OK elapsed=%s raw_transcript_mb=%.2f mega_artifacts=%d total_projs=%d unique_chunks=%d chunk_refs=%d shared_art_bodies=%d shared_proj_bodies=%d active_d_heads=%d",
		time.Since(seedStart).Round(time.Millisecond),
		float64(len(fullRaw))/(1024*1024),
		fix.totalArtifacts, len(projs), len(uniqueChunks), len(chunkRefRows),
		len(artBodyRows), len(projBodyRows), fix.activeDHeads,
	)
	return fix
}

type latencyDist struct {
	Name      string
	Samples   int
	ColdMs    float64
	P50Ms     float64
	P95Ms     float64
	MaxMs     float64
	RespBytes int
	AllocsOp  uint64
	BytesOp   uint64
}

func percentileMs(durs []time.Duration, pct int) float64 {
	if len(durs) == 0 {
		return 0
	}
	cp := append([]time.Duration(nil), durs...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	idx := (len(cp) * pct) / 100
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return float64(cp[idx].Microseconds()) / 1000.0
}

func measureHTTPEndpoint(t *testing.T, coldSrv, warmSrv *httptest.Server, name, method, path string, reqBody []byte, warmRuns int) (latencyDist, []byte) {
	t.Helper()
	client := &http.Client{Timeout: 30 * time.Second}
	doOnce := func(baseURL string) (int, []byte, time.Duration, uint64, uint64) {
		var bodyReader io.Reader
		if reqBody != nil {
			bodyReader = bytes.NewReader(reqBody)
		}
		req, err := http.NewRequest(method, baseURL+path, bodyReader)
		if err != nil {
			t.Fatalf("%s NewRequest: %v", name, err)
		}
		if reqBody != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		var m0, m1 runtime.MemStats
		runtime.ReadMemStats(&m0)
		t0 := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s %s: %v", name, method, path, err)
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		dur := time.Since(t0)
		runtime.ReadMemStats(&m1)
		if err != nil {
			t.Fatalf("%s read body: %v", name, err)
		}
		return resp.StatusCode, b, dur, m1.Mallocs - m0.Mallocs, m1.TotalAlloc - m0.TotalAlloc
	}

	codeCold, bodyCold, coldDur, _, _ := doOnce(coldSrv.URL)
	if codeCold != 200 {
		t.Fatalf("%s cold status=%d body=%s", name, codeCold, string(bodyCold))
	}

	// Prime warmSrv once before collecting warm steady-state distribution if coldSrv != warmSrv.
	if coldSrv != warmSrv {
		codePrime, bodyPrime, _, _, _ := doOnce(warmSrv.URL)
		if codePrime != 200 {
			t.Fatalf("%s prime status=%d body=%s", name, codePrime, string(bodyPrime))
		}
	}

	durs := make([]time.Duration, warmRuns)
	var sumAllocs, sumBytes uint64
	var lastBody []byte
	for i := 0; i < warmRuns; i++ {
		code, b, d, al, by := doOnce(warmSrv.URL)
		if code != 200 {
			t.Fatalf("%s warm[%d] status=%d body=%s", name, i, code, string(b))
		}
		durs[i] = d
		sumAllocs += al
		sumBytes += by
		lastBody = b
	}

	return latencyDist{
		Name:      name,
		Samples:   warmRuns,
		ColdMs:    float64(coldDur.Microseconds()) / 1000.0,
		P50Ms:     percentileMs(durs, 50),
		P95Ms:     percentileMs(durs, 95),
		MaxMs:     percentileMs(durs, 100),
		RespBytes: len(lastBody),
		AllocsOp:  sumAllocs / uint64(max(1, warmRuns)),
		BytesOp:   sumBytes / uint64(max(1, warmRuns)),
	}, bodyCold
}

func runExplainAnalyze(ctx context.Context, t *testing.T, pool *pgxpool.Pool, label, sqlText string, args ...any) string {
	t.Helper()
	rows, err := pool.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+sqlText, args...)
	if err != nil {
		t.Fatalf("EXPLAIN %s: %v", label, err)
	}
	defer rows.Close()
	var sb strings.Builder
	fmt.Fprintf(&sb, "=== EXPLAIN (ANALYZE, BUFFERS): %s ===\n", label)
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan explain %s: %v", label, err)
		}
		sb.WriteString(line)
		sb.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows explain %s: %v", label, err)
	}
	return sb.String()
}

func TestPerf030Realistic30kAndGuard8585Profile(t *testing.T) {
	if os.Getenv("SMASHMEM_PERF030_BENCH") != "1" {
		t.Skip("set SMASHMEM_PERF030_BENCH=1 to run full 30k-step + 8585-head benchmark & EXPLAIN profiler")
	}
	ctx := context.Background()
	fix := seedPerf030RealisticDataset(t)
	scope := fix.store.Scope()

	var explainReport strings.Builder

	// 1. Index order verification: (step_idx DESC, artifact_id ASC) vs lightweight base-table page 1 & deep page vs baseline effective view CTE!
	explainReport.WriteString(runExplainAnalyze(ctx, t, fix.pool,
		"Baseline ThreadStepsPage effective CTE (page 1, limit 60, no search)",
		`WITH ordered AS (
			SELECT
				artifact_id, kind, step_idx, COALESCE(projection_id, '') AS projection_id,
				octet_length(body) AS body_bytes,
				CASE WHEN body = '' THEN 0 ELSE length(body) - length(replace(body, E'\n', '')) + 1 END AS body_lines,
				CASE WHEN $6 > 0 AND kind IN ('tool_call', 'tool_return') AND octet_length(body) > $6 THEN left(body, $6) ELSE body END AS body_text,
				(row_number() OVER (ORDER BY step_idx ASC, artifact_id ASC) - 1)::int AS global_idx
			FROM pm_hg_artifacts_effective
			WHERE scope=$1 AND session_id=$2
		),
		filtered AS (
			SELECT * FROM ordered
			WHERE ($3::bool OR kind NOT IN ('tool_call', 'tool_return'))
			  AND ($4 = '' OR body_text ILIKE $5 OR kind ILIKE $5)
		)
		SELECT artifact_id, kind, step_idx, projection_id, body_bytes, body_lines, body_text, global_idx,
		       COUNT(*) OVER ()::int AS filtered_total
		FROM filtered
		ORDER BY global_idx ASC
		LIMIT $7 OFFSET $8`,
		scope, fix.megaSessionID, true, "", "%%", 4096, 60, 0,
	))

	explainReport.WriteString(runExplainAnalyze(ctx, t, fix.pool,
		"Lightweight base-table ID+order locate with existing (step_idx DESC, artifact_id ASC) index (page 1, limit 60)",
		`SELECT artifact_id, kind, step_idx, COALESCE(projection_id, '') AS projection_id
		FROM pm_hg_artifacts
		WHERE scope=$1 AND session_id=$2
		ORDER BY step_idx ASC, artifact_id ASC
		LIMIT $3 OFFSET $4`,
		scope, fix.megaSessionID, 60, 0,
	))

	explainReport.WriteString(runExplainAnalyze(ctx, t, fix.pool,
		"Lightweight base-table ID+order locate with existing index (deep page offset 15000, limit 60)",
		`SELECT artifact_id, kind, step_idx, COALESCE(projection_id, '') AS projection_id
		FROM pm_hg_artifacts
		WHERE scope=$1 AND session_id=$2
		ORDER BY step_idx ASC, artifact_id ASC
		LIMIT $3 OFFSET $4`,
		scope, fix.megaSessionID, 60, 15000,
	))

	explainReport.WriteString(runExplainAnalyze(ctx, t, fix.pool,
		"Baseline SmashStepCount full effective tool_call ILIKE scan",
		`SELECT body FROM pm_hg_artifacts_effective
		WHERE scope=$1 AND session_id=$2 AND kind='tool_call'
		  AND (body ILIKE '%smash_%' OR body ILIKE '%smashmem%')`,
		scope, fix.megaSessionID,
	))

	// 2. End-to-end HTTP API Cold vs Warm (N=20 warm runs) across all key endpoints.
	const warmRuns = 20
	var results []latencyDist

	// Endpoint A: First 60 steps with preview_bytes=4096 & include_thread=1 (each cold measurement uses a brand-new Store instance so projCache/sessionCache are cold; PG shared_buffers warmed after initial PG read, plus we measure initial first-ever call!)
	_, coldSrvSteps1 := fix.newFreshStoreAndServer(t)
	dSteps1, steps1Body := measureHTTPEndpoint(t, coldSrvSteps1, fix.ts,
		"GET /steps (first 60, preview=4096, include_thread=1)",
		http.MethodGet,
		fmt.Sprintf("/api/v1/threads/%s/steps?offset=0&limit=60&preview_bytes=4096&include_thread=1", fix.megaThreadID),
		nil, warmRuns,
	)
	results = append(results, dSteps1)

	var page1Parsed store.ThreadStepsPageResult
	if err := json.Unmarshal(steps1Body, &page1Parsed); err != nil {
		t.Fatalf("unmarshal page1: %v", err)
	}
	if len(page1Parsed.Steps) != 60 || page1Parsed.TotalSteps != fix.totalArtifacts || page1Parsed.SmashStepCount != fix.smashStepCount {
		t.Fatalf("unexpected page1 counts: steps=%d total=%d smashSteps=%d (want %d)",
			len(page1Parsed.Steps), page1Parsed.TotalSteps, page1Parsed.SmashStepCount, fix.smashStepCount)
	}
	revTok := page1Parsed.RevisionToken

	// Endpoint B: Deep page (offset=15000, limit=60)
	_, coldSrvDeep := fix.newFreshStoreAndServer(t)
	dStepsDeep, _ := measureHTTPEndpoint(t, coldSrvDeep, fix.ts,
		"GET /steps (deep offset=15000, limit=60, preview=4096)",
		http.MethodGet,
		fmt.Sprintf("/api/v1/threads/%s/steps?offset=15000&limit=60&preview_bytes=4096", fix.megaThreadID),
		nil, warmRuns,
	)
	results = append(results, dStepsDeep)

	// Endpoint C: Messages-only filter (include_tools=0)
	_, coldSrvNoTools := fix.newFreshStoreAndServer(t)
	dStepsNoTools, _ := measureHTTPEndpoint(t, coldSrvNoTools, fix.ts,
		"GET /steps (include_tools=0, offset=0, limit=60)",
		http.MethodGet,
		fmt.Sprintf("/api/v1/threads/%s/steps?offset=0&limit=60&include_tools=0&preview_bytes=4096", fix.megaThreadID),
		nil, warmRuns,
	)
	results = append(results, dStepsNoTools)

	// Endpoint D: Truncated-tail search (needle past byte 30KB in step ~28403!)
	_, coldSrvSearch := fix.newFreshStoreAndServer(t)
	dStepsSearch, searchBody := measureHTTPEndpoint(t, coldSrvSearch, fix.ts,
		"GET /steps (search truncated tail q=TAIL_ANCHOR_28403)",
		http.MethodGet,
		fmt.Sprintf("/api/v1/threads/%s/steps?offset=0&limit=60&preview_bytes=4096&q=TAIL_ANCHOR_28403", fix.megaThreadID),
		nil, 10,
	)
	var searchParsed store.ThreadStepsPageResult
	if err := json.Unmarshal(searchBody, &searchParsed); err != nil || searchParsed.FilteredSteps != 1 {
		t.Fatalf("expected truncated tail search FilteredSteps=1, got %+v err=%v", searchParsed.FilteredSteps, err)
	}
	results = append(results, dStepsSearch)

	// Endpoint E: Unchanged /activity 3.5s desktop poll
	_, coldSrvAct := fix.newFreshStoreAndServer(t)
	dActivityUnch, actBody := measureHTTPEndpoint(t, coldSrvAct, fix.ts,
		"GET /activity (unchanged since_token poll)",
		http.MethodGet,
		fmt.Sprintf("/api/v1/threads/%s/activity?since_token=%s", fix.megaThreadID, revTok),
		nil, warmRuns,
	)
	var actParsed store.ThreadActivityResult
	if err := json.Unmarshal(actBody, &actParsed); err != nil || !actParsed.Unchanged {
		t.Fatalf("expected unchanged=true on /activity poll, got %+v err=%v", actParsed, err)
	}
	results = append(results, dActivityUnch)

	// Endpoint F: Single-step full untruncated detail (/steps/{step_id})
	_, coldSrvDetail := fix.newFreshStoreAndServer(t)
	dStepDetail, detailBody := measureHTTPEndpoint(t, coldSrvDetail, fix.ts,
		"GET /steps/{step_id} (on-demand 31KB full tool body)",
		http.MethodGet,
		fmt.Sprintf("/api/v1/threads/%s/steps/%s", fix.megaThreadID, fix.longToolStepID),
		nil, warmRuns,
	)
	var detailParsed store.ThreadStepDetailResult
	if err := json.Unmarshal(detailBody, &detailParsed); err != nil || detailParsed.Step.BodyTruncated || detailParsed.Step.BodyBytes < 25000 {
		t.Fatalf("expected full untruncated step detail >=25KB, got truncated=%v bytes=%d err=%v",
			detailParsed.Step.BodyTruncated, detailParsed.Step.BodyBytes, err)
	}
	results = append(results, dStepDetail)

	// Endpoint G: Write Guard check over 8,585 active D heads + mixed chunked/inline + 600 links
	guardPayload, _ := json.Marshal(store.GuardCheckRequest{
		Tools:     map[string]guard.Mode{"write": guard.Write, "edit": guard.Write, "bash": guard.Write},
		IdentArgs: []string{"path", "command"},
		Calls:     []guard.Call{{Tool: "write", Args: map[string]any{"path": "config/prod-cluster.yaml"}}},
	})
	_, coldSrvGuard := fix.newFreshStoreAndServer(t)
	dGuard, guardBody := measureHTTPEndpoint(t, coldSrvGuard, fix.ts,
		"POST /guard/check (8585 active D heads + chunked/inline + 600 links)",
		http.MethodPost,
		"/api/v1/guard/check",
		guardPayload, warmRuns,
	)
	var guardParsed store.GuardCheckResponse
	if err := json.Unmarshal(guardBody, &guardParsed); err != nil || !guardParsed.Allowed || guardParsed.Checked != fix.activeDHeads {
		t.Fatalf("expected guard Allowed=true Checked=%d, got %+v err=%v", fix.activeDHeads, guardParsed, err)
	}
	results = append(results, dGuard)

	// 3. Direct Store-level stage profiling (Go allocs & sub-stage timings without HTTP loopback overhead)
	t0 := time.Now()
	_, err := fix.store.ThreadActivity(ctx, fix.megaThreadID, revTok, 40)
	warmStoreActMs := float64(time.Since(t0).Microseconds()) / 1000.0
	if err != nil {
		t.Fatalf("store.ThreadActivity: %v", err)
	}
	warmProf := fix.store.LastSessionStageProfile()
	warmGuardProf := fix.store.LastGuardStageProfile()

	t0 = time.Now()
	_, err = fix.store.ThreadStepsPage(ctx, fix.megaThreadID, store.ThreadStepsPageOptions{
		Offset: 0, Limit: 60, IncludeTools: true, PreviewBytes: 4096, IncludeThread: true,
	})
	warmStoreStepsMs := float64(time.Since(t0).Microseconds()) / 1000.0
	if err != nil {
		t.Fatalf("store.ThreadStepsPage: %v", err)
	}

	t0 = time.Now()
	_, err = fix.store.EvaluateWriteGuard(ctx, store.GuardCheckRequest{
		Tools:     map[string]guard.Mode{"write": guard.Write, "edit": guard.Write, "bash": guard.Write},
		IdentArgs: []string{"path", "command"},
		Calls:     []guard.Call{{Tool: "write", Args: map[string]any{"path": "config/prod-cluster.yaml"}}},
	})
	warmStoreGuardMs := float64(time.Since(t0).Microseconds()) / 1000.0
	if err != nil {
		t.Fatalf("store.EvaluateWriteGuard: %v", err)
	}

	// 4. Concurrent 4-way request overlap benchmark (Desktop opening/scrolling + 3.5s /activity poll + step expand simultaneously).
	overlapPaths := []string{
		fmt.Sprintf("/api/v1/threads/%s/steps?offset=0&limit=60&preview_bytes=4096&include_thread=1", fix.megaThreadID),
		fmt.Sprintf("/api/v1/threads/%s/activity?since_token=%s", fix.megaThreadID, revTok),
		fmt.Sprintf("/api/v1/threads/%s/steps?offset=1200&limit=60&preview_bytes=4096", fix.megaThreadID),
		fmt.Sprintf("/api/v1/threads/%s/steps/%s", fix.megaThreadID, fix.longToolStepID),
	}
	const overlapRounds = 10
	overlapWallDurs := make([]time.Duration, overlapRounds)
	overlapIndivDurs := make([]time.Duration, 0, overlapRounds*len(overlapPaths))
	httpClient := &http.Client{Timeout: 30 * time.Second}
	for r := 0; r < overlapRounds; r++ {
		var wg sync.WaitGroup
		indiv := make([]time.Duration, len(overlapPaths))
		errs := make([]error, len(overlapPaths))
		burstStart := time.Now()
		for pi, p := range overlapPaths {
			wg.Add(1)
			go func(idx int, urlPath string) {
				defer wg.Done()
				reqStart := time.Now()
				resp, reqErr := httpClient.Get(fix.ts.URL + urlPath)
				if reqErr != nil {
					errs[idx] = reqErr
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != 200 {
					errs[idx] = fmt.Errorf("status %d on %s", resp.StatusCode, urlPath)
					return
				}
				indiv[idx] = time.Since(reqStart)
			}(pi, p)
		}
		wg.Wait()
		overlapWallDurs[r] = time.Since(burstStart)
		for idx, e := range errs {
			if e != nil {
				t.Fatalf("overlap round %d req %d: %v", r, idx, e)
			}
			overlapIndivDurs = append(overlapIndivDurs, indiv[idx])
		}
	}
	poolStat := fix.pool.Stat()

	explainReport.WriteString(runExplainAnalyze(ctx, t, fix.pool,
		"Optimized exact per-row MVCC tuple scan on pm_projections (12 backing sources, 30k projs, zero aggregate hash)",
		`SELECT xmin, cmin, ctid
		FROM pm_projections
		WHERE scope = $1 AND source_id = ANY($2)`,
		scope, fix.megaSources,
	))

	explainReport.WriteString(runExplainAnalyze(ctx, t, fix.pool,
		"Optimized live W^up_T citing active head entries query (12 backing sources across 8,585 D heads)",
		`WITH colliding_real_sources AS MATERIALIZED (
			SELECT sc.source_id
			FROM pm_sources sc
			WHERE sc.scope = $1
			  AND EXISTS (
			      SELECT 1 FROM pm_hg_artifacts ax
			      WHERE ax.scope = sc.scope AND ax.session_id = $3 AND ax.projection_id = sc.source_id
			  )
		)
		SELECT DISTINCT e.doc_id, e.revision, e.eid
		FROM pm_documents d
		JOIN pm_entries e ON e.scope = d.scope AND e.doc_id = d.doc_id AND e.revision = d.head_revision AND e.status = 'active'
		JOIN pm_entry_manifest em ON em.scope = e.scope AND em.doc_id = e.doc_id AND em.revision = e.revision AND em.eid = e.eid
		JOIN pm_projections p ON p.scope = em.scope AND p.projection_id = em.projection_id
		WHERE d.scope = $1
		  AND (
		      p.source_id = ANY($2)
		      OR p.projection_id = ANY($2)
		      OR p.source_id IN (SELECT source_id FROM colliding_real_sources)
		      OR (
		          NOT EXISTS (SELECT 1 FROM pm_sources s0 WHERE s0.scope = p.scope AND s0.source_id = p.source_id)
		          AND EXISTS (SELECT 1 FROM pm_hg_artifacts ax WHERE ax.scope = p.scope AND ax.session_id = $3 AND ax.projection_id = p.source_id)
		      )
		  )`,
		scope, fix.megaSources, fix.megaSessionID,
	))

	// Format report and optionally save to SMASHMEM_PERF030_OUT if set.
	var rep strings.Builder
	fmt.Fprintf(&rep, "=== PERF-030 BENCHMARK REPORT (30,000 steps / 12 chunked inc sources / shared+inline / 8,585 D heads / 600 links) ===\n")
	fmt.Fprintf(&rep, "Cache Notes: Cold = brand-new Store instance (empty projCache/session caches) on live pgtest cluster; Warm = steady-state Store over %d sequential HTTP requests.\n\n", warmRuns)
	fmt.Fprintf(&rep, "%-66s | %9s | %9s | %9s | %9s | %9s | %9s | %10s\n",
		"Endpoint", "Cold(ms)", "WarmP50", "WarmP95", "WarmMax", "RespBytes", "Allocs/op", "AllocB/op")
	rep.WriteString(strings.Repeat("-", 146) + "\n")
	for _, r := range results {
		fmt.Fprintf(&rep, "%-66s | %9.2f | %9.2f | %9.2f | %9.2f | %9d | %9d | %10d\n",
			r.Name, r.ColdMs, r.P50Ms, r.P95Ms, r.MaxMs, r.RespBytes, r.AllocsOp, r.BytesOp)
	}
	fmt.Fprintf(&rep, "\nDirect Store Warm Timings (no HTTP): ThreadActivity=%.2fms  ThreadStepsPage(60)=%.2fms  EvaluateWriteGuard(8585)=%.2fms\n",
		warmStoreActMs, warmStoreStepsMs, warmStoreGuardMs)
	fmt.Fprintf(&rep, "Warm Session Verify Stage Profile: WarmHit=%v Header=%.2fms ArtStats=%.2fms BackingStamp=%.2fms ColdVerify=%.2fms HeadCite=%.2fms CitedClosure=%.2fms\n",
		warmProf.WarmHit,
		float64(warmProf.HeaderUs)/1000.0,
		float64(warmProf.ArtStatsUs)/1000.0,
		float64(warmProf.BackingStampUs)/1000.0,
		float64(warmProf.ColdVerifyUs)/1000.0,
		float64(warmProf.HeadCiteUs)/1000.0,
		float64(warmProf.CitedClosureUs)/1000.0,
	)
	fmt.Fprintf(&rep, "Warm Write Guard Stage Profile: BodyHits=%d BodyMisses=%d Entries=%.2fms BodyHydrate=%.2fms Reasons=%.2fms Links=%.2fms GuardEval=%.2fms\n",
		warmGuardProf.BodyHits, warmGuardProf.BodyMisses,
		float64(warmGuardProf.EntriesUs)/1000.0,
		float64(warmGuardProf.BodyHydrateUs)/1000.0,
		float64(warmGuardProf.ReasonsUs)/1000.0,
		float64(warmGuardProf.LinksUs)/1000.0,
		float64(warmGuardProf.EvalUs)/1000.0,
	)
	fmt.Fprintf(&rep, "Concurrent 4-Way Request Overlap (%d bursts x 4 endpoints): BurstWallP50=%.2fms BurstWallP95=%.2fms PerReqP50=%.2fms PerReqP95=%.2fms PoolTotalConns=%d PoolAcquireCount=%d\n\n",
		overlapRounds,
		percentileMs(overlapWallDurs, 50), percentileMs(overlapWallDurs, 95),
		percentileMs(overlapIndivDurs, 50), percentileMs(overlapIndivDurs, 95),
		poolStat.TotalConns(), poolStat.AcquireCount(),
	)
	rep.WriteString(explainReport.String())

	// Also test index ASC/ASC vs DESC/ASC comparison inside an isolated rolled-back tx so we measure exact index difference without mutating schema!
	idxTx, err := fix.pool.Begin(ctx)
	if err == nil {
		defer func() { _ = idxTx.Rollback(context.Background()) }()
		_, _ = idxTx.Exec(ctx, `CREATE INDEX perf030_tmp_asc_idx ON pm_hg_artifacts (scope, session_id, step_idx ASC, artifact_id ASC)`)
		var ascPlan strings.Builder
		ascPlan.WriteString("=== EXPLAIN (ANALYZE, BUFFERS): Hypothetical (step_idx ASC, artifact_id ASC) index (page 1 & deep page 15000, rolled back) ===\n")
		for _, off := range []int{0, 15000} {
			r2, qErr := idxTx.Query(ctx, `EXPLAIN (ANALYZE, BUFFERS)
				SELECT artifact_id, kind, step_idx, COALESCE(projection_id, '') AS projection_id
				FROM pm_hg_artifacts
				WHERE scope=$1 AND session_id=$2
				ORDER BY step_idx ASC, artifact_id ASC
				LIMIT 60 OFFSET $3`, scope, fix.megaSessionID, off)
			if qErr == nil {
				fmt.Fprintf(&ascPlan, "--- offset=%d ---\n", off)
				for r2.Next() {
					var ln string
					_ = r2.Scan(&ln)
					ascPlan.WriteString(ln + "\n")
				}
				r2.Close()
			}
		}
		var idxSizeBytes int64
		_ = idxTx.QueryRow(ctx, `SELECT pg_relation_size('perf030_tmp_asc_idx')`).Scan(&idxSizeBytes)
		fmt.Fprintf(&ascPlan, "Hypothetical ASC/ASC index size on 38.8k artifacts: %d bytes (%s)\n", idxSizeBytes, hex.EncodeToString([]byte{})+fmt.Sprintf("%.2f MiB", float64(idxSizeBytes)/(1024*1024)))
		_ = idxTx.Rollback(ctx)
		rep.WriteString("\n" + ascPlan.String())
	}

	t.Log("\n" + rep.String())
	if outPath := os.Getenv("SMASHMEM_PERF030_OUT"); outPath != "" {
		if err := os.WriteFile(outPath, []byte(rep.String()), 0o644); err != nil {
			t.Fatalf("write %s: %v", outPath, err)
		}
	}
}
