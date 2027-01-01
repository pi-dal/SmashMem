package store_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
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
	"github.com/pi-dal/smashmem/internal/store"
)

// referenceEvaluateWriteGuard executes the canonical SQL pm_entry_reason reference
// inside a single REPEATABLE READ snapshot for exact parity verification.
func referenceEvaluateWriteGuard(ctx context.Context, pool *pgxpool.Pool, scope string, req store.GuardCheckRequest) (store.GuardCheckResponse, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return store.GuardCheckResponse{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
		SELECT d.doc_id, d.head_revision, e.eid, e.body, pm_entry_reason($1, e.doc_id, e.revision, e.eid)
		FROM pm_documents d
		JOIN pm_entries e ON e.scope=d.scope AND e.doc_id=d.doc_id AND e.revision=d.head_revision
		WHERE d.scope=$1 AND e.status='active'
		ORDER BY d.doc_id ASC, e.eid ASC`, scope)
	if err != nil {
		return store.GuardCheckResponse{}, err
	}
	var gs guard.Store
	for rows.Next() {
		var doc, eid, body string
		var rev int
		var reason *string
		if err := rows.Scan(&doc, &rev, &eid, &body, &reason); err != nil {
			rows.Close()
			return store.GuardCheckResponse{}, err
		}
		gs.Records = append(gs.Records, guard.Record{
			ID:    doc,
			Text:  body,
			Valid: reason == nil,
		})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return store.GuardCheckResponse{}, err
	}

	lrows, err := tx.Query(ctx, `
		SELECT l.doc_id, l.kind, l.dst_doc
		FROM pm_links l
		JOIN pm_documents d ON d.scope=l.scope AND d.doc_id=l.doc_id AND d.head_revision=l.revision
		WHERE l.scope=$1
		ORDER BY l.doc_id ASC, l.src_eid ASC, l.kind ASC, l.dst_doc ASC, l.dst_revision ASC, l.dst_eid ASC`, scope)
	if err != nil {
		return store.GuardCheckResponse{}, err
	}
	for lrows.Next() {
		var src, kind, dst string
		if err := lrows.Scan(&src, &kind, &dst); err != nil {
			lrows.Close()
			return store.GuardCheckResponse{}, err
		}
		gs.Links = append(gs.Links, guard.Link{Source: src, Kind: kind, Target: dst})
	}
	lrows.Close()
	if err := lrows.Err(); err != nil {
		return store.GuardCheckResponse{}, err
	}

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
	var wids []string
	for id := range wmap {
		wids = append(wids, id)
	}
	sort.Strings(wids)
	return store.GuardCheckResponse{
		Allowed:  !verdict.Blocked,
		Blocks:   verdict.Blocks,
		Notices:  notices,
		Withheld: wids,
		Checked:  len(gs.Records),
	}, nil
}

func assertGuardParity(t *testing.T, label string, got, want store.GuardCheckResponse) {
	t.Helper()
	if got.Allowed != want.Allowed {
		t.Fatalf("%s: Allowed=%v want %v (got blocks=%+v want blocks=%+v)", label, got.Allowed, want.Allowed, got.Blocks, want.Blocks)
	}
	if got.Checked != want.Checked {
		t.Fatalf("%s: Checked=%d want %d", label, got.Checked, want.Checked)
	}
	gotW := append([]string(nil), got.Withheld...)
	wantW := append([]string(nil), want.Withheld...)
	sort.Strings(gotW)
	sort.Strings(wantW)
	if strings.Join(gotW, ",") != strings.Join(wantW, ",") {
		t.Fatalf("%s: Withheld=%v want %v", label, gotW, wantW)
	}
	if len(got.Blocks) != len(want.Blocks) {
		t.Fatalf("%s: Blocks=%+v want %+v", label, got.Blocks, want.Blocks)
	}
	for i := range got.Blocks {
		if got.Blocks[i].Call != want.Blocks[i].Call {
			t.Fatalf("%s: Block[%d].Call=%d want %d", label, i, got.Blocks[i].Call, want.Blocks[i].Call)
		}
		gt := append([]string(nil), got.Blocks[i].Triggers...)
		wt := append([]string(nil), want.Blocks[i].Triggers...)
		sort.Strings(gt)
		sort.Strings(wt)
		if strings.Join(gt, ",") != strings.Join(wt, ",") {
			t.Fatalf("%s: Block[%d].Triggers=%v want %v", label, i, gt, wt)
		}
	}
	gotN := make(map[string]guard.Notice, len(got.Notices))
	for _, n := range got.Notices {
		gotN[n.RecordID] = n
	}
	wantN := make(map[string]guard.Notice, len(want.Notices))
	for _, n := range want.Notices {
		wantN[n.RecordID] = n
	}
	if len(gotN) != len(wantN) {
		t.Fatalf("%s: Notices len=%d want %d (got=%+v want=%+v)", label, len(gotN), len(wantN), got.Notices, want.Notices)
	}
	for id, wn := range wantN {
		gn, ok := gotN[id]
		if !ok {
			t.Fatalf("%s: missing notice for %s", label, id)
		}
		if gn.Reason != wn.Reason || strings.Join(gn.Governs, ",") != strings.Join(wn.Governs, ",") || strings.Join(gn.Entities, ",") != strings.Join(wn.Entities, ",") {
			t.Fatalf("%s: notice[%s]=%+v want %+v", label, id, gn, wn)
		}
	}
}

func TestEvaluateWriteGuardParityComprehensive(t *testing.T) {
	srv, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srv.Stop)

	ctx := context.Background()
	pool, cleanup, err := srv.Schema(ctx)
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	t.Cleanup(cleanup)

	scopeA := store.New(pool, "guard-scope-a")
	scopeB := store.New(pool, "guard-scope-b")
	if err := scopeA.Migrate(ctx); err != nil {
		t.Fatalf("Migrate scopeA: %v", err)
	}
	if err := scopeB.Migrate(ctx); err != nil {
		t.Fatalf("Migrate scopeB: %v", err)
	}

	// 1. Seed inline source + healthy memory + nested projection memory.
	inlineRaw := []byte("policy: write config/prod.yaml requires verified approval\nchild: edit config/app.yaml\n")
	if err := scopeA.PG().PutSource(ctx, scopeA.Scope(), "src-inline", inlineRaw); err != nil {
		t.Fatalf("PutSource inline: %v", err)
	}
	if err := scopeA.PG().PutProjection(ctx, scopeA.Scope(), pgstore.Projection{
		ID: "proj-inline-root", Source: "src-inline", Start: 0, End: len(inlineRaw), Body: string(inlineRaw),
	}); err != nil {
		t.Fatalf("PutProjection root: %v", err)
	}
	if err := scopeA.PG().PutProjection(ctx, scopeA.Scope(), pgstore.Projection{
		ID: "proj-inline-nested", Source: "src-inline", Parent: "proj-inline-root", Start: 0, End: 56, Body: string(inlineRaw[:56]),
	}); err != nil {
		t.Fatalf("PutProjection nested: %v", err)
	}

	// 2. Seed chunked (>= 64 KiB) source with a cross-chunk projection.
	chunkedRaw := bytes.Repeat([]byte("0123456789abcdef"), 9000) // 144,000 bytes -> 3 chunks (64K, 64K, 16K)
	if err := scopeA.PG().PutSource(ctx, scopeA.Scope(), "src-chunked", chunkedRaw); err != nil {
		t.Fatalf("PutSource chunked: %v", err)
	}
	crossStart := pgstore.DefaultSourceChunkSize - 48
	crossEnd := pgstore.DefaultSourceChunkSize + 72
	if err := scopeA.PG().PutProjection(ctx, scopeA.Scope(), pgstore.Projection{
		ID: "proj-cross-chunk", Source: "src-chunked", Start: crossStart, End: crossEnd, Body: string(chunkedRaw[crossStart:crossEnd]),
	}); err != nil {
		t.Fatalf("PutProjection cross-chunk: %v", err)
	}

	// 3. Seed memories:
	//    - mem-inline (healthy inline)
	//    - mem-nested (nested projection, governs write config/prod.yaml)
	//    - mem-chunked (cross-chunk projection, governs bash deploy-prod)
	//    - mem-dep-child --requires--> mem-chunked (governs edit infra/deploy.tf)
	//    - mem-rel-sibling --related--> mem-chunked (must NOT be poisoned by related)
	//    - mem-rev-manifest (uses pm_manifest ONLY, no pm_entry_manifest rows)
	//    - mem-multi-eid (two active eids at head: e1 valid, e2 missing projection -> doc poisoned)
	//    - mem-dangling (requires nonexistent doc -> poisoned by missing link target)
	if _, err := scopeA.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-inline", Title: "Inline", Body: "write config/safe.yaml allowed", ProjectionID: "proj-inline-root",
	}); err != nil {
		t.Fatalf("AddMemory mem-inline: %v", err)
	}
	if _, err := scopeA.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-nested", Title: "Nested", Body: "write config/prod.yaml strictly governed", ProjectionID: "proj-inline-nested",
	}); err != nil {
		t.Fatalf("AddMemory mem-nested: %v", err)
	}
	mChunked, err := scopeA.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-chunked", Title: "Chunked", Body: "bash deploy-prod must verify cluster", ProjectionID: "proj-cross-chunk",
	})
	if err != nil {
		t.Fatalf("AddMemory mem-chunked: %v", err)
	}
	if _, err := scopeA.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-dep-child", Title: "Dep Child", Body: "edit infra/deploy.tf follows deploy policy", ProjectionID: "proj-inline-root",
		Links: []pgstore.Link{{
			Src: "e1", Kind: pgstore.Requires,
			Dst: pgstore.Anchor{Doc: mChunked.Doc, Revision: mChunked.Revision, EID: mChunked.EID},
		}},
	}); err != nil {
		t.Fatalf("AddMemory mem-dep-child: %v", err)
	}
	if _, err := scopeA.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-rel-sibling", Title: "Rel Sibling", Body: "write notes/readme.md unrelated", ProjectionID: "proj-inline-root",
		Links: []pgstore.Link{{
			Src: "e1", Kind: pgstore.Related,
			Dst: pgstore.Anchor{Doc: mChunked.Doc, Revision: mChunked.Revision, EID: mChunked.EID},
		}},
	}); err != nil {
		t.Fatalf("AddMemory mem-rel-sibling: %v", err)
	}

	// Revision-level manifest fallback (no pm_entry_manifest).
	if _, err := scopeA.PG().Commit(ctx, scopeA.Scope(), "mem-rev-manifest",
		[]pgstore.Entry{{EID: "e1", Body: "bash migrate-db fallback manifest", Status: "active"}},
		nil,
		[]string{"proj-cross-chunk"},
	); err != nil {
		t.Fatalf("Commit mem-rev-manifest: %v", err)
	}

	// Multi-eid doc: e1 backed by valid proj-inline-root, e2 backed by missing projection -> conjunctive invalid.
	if _, err := scopeA.PG().CommitEntries(ctx, scopeA.Scope(), "mem-multi-eid",
		[]pgstore.EntrySpec{
			{EID: "e1", Body: "edit secrets/key.env valid eid", Status: "active", Manifest: []string{"proj-inline-root"}},
			{EID: "e2", Body: "edit secrets/key.env broken eid", Status: "active", Manifest: []string{"proj-does-not-exist"}},
		},
		nil,
	); err != nil {
		t.Fatalf("CommitEntries mem-multi-eid: %v", err)
	}

	// Dangling requires link -> doc must be withheld in Task/Dependency guards.
	if _, err := scopeA.PG().Commit(ctx, scopeA.Scope(), "mem-dangling",
		[]pgstore.Entry{{EID: "e1", Body: "write ops/dangling.conf requires missing", Status: "active"}},
		[]pgstore.Link{{
			Src: "e1", Kind: pgstore.Requires,
			Dst: pgstore.Anchor{Doc: "mem-ghost", Revision: 1, EID: "e1"},
		}},
		[]string{"proj-inline-root"},
	); err != nil {
		t.Fatalf("Commit mem-dangling: %v", err)
	}

	// Seed scopeB with identical doc IDs and immediately withdraw its source to ensure zero cross-scope leakage.
	if err := scopeB.PG().PutSource(ctx, scopeB.Scope(), "src-inline", inlineRaw); err != nil {
		t.Fatalf("scopeB PutSource: %v", err)
	}
	if err := scopeB.PG().PutProjection(ctx, scopeB.Scope(), pgstore.Projection{
		ID: "proj-inline-root", Source: "src-inline", Start: 0, End: len(inlineRaw), Body: string(inlineRaw),
	}); err != nil {
		t.Fatalf("scopeB PutProjection: %v", err)
	}
	if _, err := scopeB.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-inline", Title: "ScopeB Inline", Body: "write config/safe.yaml scopeB", ProjectionID: "proj-inline-root",
	}); err != nil {
		t.Fatalf("scopeB AddMemory: %v", err)
	}
	if err := scopeB.PG().WithdrawSource(ctx, scopeB.Scope(), "src-inline"); err != nil {
		t.Fatalf("scopeB WithdrawSource: %v", err)
	}

	requests := []struct {
		name string
		req  store.GuardCheckRequest
	}{
		{
			name: "pi-write-safe",
			req: store.GuardCheckRequest{
				Tools:     map[string]guard.Mode{"write": guard.Write},
				IdentArgs: []string{"path"},
				Calls:     []guard.Call{{Tool: "write", Args: map[string]any{"path": "config/safe.yaml"}}},
			},
		},
		{
			name: "pi-write-prod-nested",
			req: store.GuardCheckRequest{
				Tools:     map[string]guard.Mode{"write": guard.Write},
				IdentArgs: []string{"path"},
				Calls:     []guard.Call{{Tool: "write", Args: map[string]any{"path": "config/prod.yaml"}}},
			},
		},
		{
			name: "pi-bash-chunked",
			req: store.GuardCheckRequest{
				Tools:     map[string]guard.Mode{"bash": guard.Write},
				IdentArgs: []string{"command"},
				Calls:     []guard.Call{{Tool: "bash", Args: map[string]any{"command": "deploy-prod"}}},
			},
		},
		{
			name: "pi-edit-dep-child",
			req: store.GuardCheckRequest{
				Tools:     map[string]guard.Mode{"edit": guard.Write},
				IdentArgs: []string{"path"},
				Calls:     []guard.Call{{Tool: "edit", Args: map[string]any{"path": "infra/deploy.tf"}}},
			},
		},
		{
			name: "pi-edit-multi-eid-poisoned",
			req: store.GuardCheckRequest{
				Tools:     map[string]guard.Mode{"edit": guard.Write},
				IdentArgs: []string{"path"},
				Calls:     []guard.Call{{Tool: "edit", Args: map[string]any{"path": "secrets/key.env"}}},
			},
		},
		{
			name: "pi-write-dangling",
			req: store.GuardCheckRequest{
				Tools:     map[string]guard.Mode{"write": guard.Write},
				IdentArgs: []string{"path"},
				Calls:     []guard.Call{{Tool: "write", Args: map[string]any{"path": "ops/dangling.conf"}}},
			},
		},
		{
			name: "pi-bash-rev-manifest",
			req: store.GuardCheckRequest{
				Tools:     map[string]guard.Mode{"bash": guard.Write},
				IdentArgs: []string{"command"},
				Calls:     []guard.Call{{Tool: "bash", Args: map[string]any{"command": "migrate-db"}}},
			},
		},
		{
			name: "record-kind",
			req: store.GuardCheckRequest{
				Kind:      guard.RecordKind,
				Tools:     map[string]guard.Mode{"edit": guard.Write},
				IdentArgs: []string{"path"},
				Calls:     []guard.Call{{Tool: "edit", Args: map[string]any{"path": "infra/deploy.tf"}}},
			},
		},
		{
			name: "dependency-kind",
			req: store.GuardCheckRequest{
				Kind:      guard.Dependency,
				Tools:     map[string]guard.Mode{"edit": guard.Write},
				IdentArgs: []string{"path"},
				Calls:     []guard.Call{{Tool: "edit", Args: map[string]any{"path": "infra/deploy.tf"}}},
			},
		},
		{
			name: "policy-block-unknown-tool",
			req: store.GuardCheckRequest{
				Tools:  map[string]guard.Mode{"write": guard.Write},
				Calls:  []guard.Call{{Tool: "unknown_tool", Args: map[string]any{}}},
				Policy: guard.Policy{BlockUnknownTools: true},
			},
		},
	}

	verifyAll := func(phase string) {
		t.Helper()
		for _, tc := range requests {
			got, err := scopeA.EvaluateWriteGuard(ctx, tc.req)
			if err != nil {
				t.Fatalf("%s/%s EvaluateWriteGuard: %v", phase, tc.name, err)
			}
			want, err := referenceEvaluateWriteGuard(ctx, pool, scopeA.Scope(), tc.req)
			if err != nil {
				t.Fatalf("%s/%s reference: %v", phase, tc.name, err)
			}
			assertGuardParity(t, phase+"/"+tc.name, got, want)
		}
		// Verify scopeB stays blocked independently.
		bReq := requests[0].req
		gotB, err := scopeB.EvaluateWriteGuard(ctx, bReq)
		if err != nil {
			t.Fatalf("%s/scopeB: %v", phase, err)
		}
		wantB, err := referenceEvaluateWriteGuard(ctx, pool, scopeB.Scope(), bReq)
		if err != nil {
			t.Fatalf("%s/scopeB ref: %v", phase, err)
		}
		assertGuardParity(t, phase+"/scopeB", gotB, wantB)
		if gotB.Allowed {
			t.Fatalf("%s/scopeB: expected withdrawn scopeB to block", phase)
		}
	}

	// Phase 1: Cold & warm parity (scopeA healthy except mem-multi-eid + mem-dangling).
	verifyAll("cold")
	verifyAll("warm")

	// Phase 2: Withdraw chunked source -> mem-chunked, mem-dep-child, mem-rev-manifest MUST immediately block.
	if err := scopeA.PG().WithdrawSource(ctx, scopeA.Scope(), "src-chunked"); err != nil {
		t.Fatalf("WithdrawSource src-chunked: %v", err)
	}
	verifyAll("after-withdraw-chunked")
	depResp, err := scopeA.EvaluateWriteGuard(ctx, requests[3].req)
	if err != nil || depResp.Allowed {
		t.Fatalf("expected mem-dep-child to be immediately blocked after src-chunked withdrawal, got %+v err=%v", depResp, err)
	}

	// Phase 3: Create a second chunked source, warm it, then tamper pm_source_chunks.data directly -> immediate drift detection!
	tamperRaw := bytes.Repeat([]byte("abcdefgh12345678"), 9000)
	if err := scopeA.PG().PutSource(ctx, scopeA.Scope(), "src-chunk-tamper", tamperRaw); err != nil {
		t.Fatalf("PutSource src-chunk-tamper: %v", err)
	}
	if err := scopeA.PG().PutProjection(ctx, scopeA.Scope(), pgstore.Projection{
		ID: "proj-chunk-tamper", Source: "src-chunk-tamper", Start: crossStart, End: crossEnd, Body: string(tamperRaw[crossStart:crossEnd]),
	}); err != nil {
		t.Fatalf("PutProjection proj-chunk-tamper: %v", err)
	}
	if _, err := scopeA.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-chunk-tamper", Title: "Chunk Tamper", Body: "write cluster/tamper.yaml strict", ProjectionID: "proj-chunk-tamper",
	}); err != nil {
		t.Fatalf("AddMemory mem-chunk-tamper: %v", err)
	}
	tamperReq := store.GuardCheckRequest{
		Tools:     map[string]guard.Mode{"write": guard.Write},
		IdentArgs: []string{"path"},
		Calls:     []guard.Call{{Tool: "write", Args: map[string]any{"path": "cluster/tamper.yaml"}}},
	}
	warmTamper, err := scopeA.EvaluateWriteGuard(ctx, tamperReq)
	if err != nil || !warmTamper.Allowed {
		t.Fatalf("expected warm mem-chunk-tamper allowed before drift, got %+v err=%v", warmTamper, err)
	}
	// Flip 1 byte in chunk 1 of src-chunk-tamper (same byte_length, different content -> sha256 mismatch!).
	var chunkHash []byte
	if err := pool.QueryRow(ctx, `
		SELECT chunk_sha256 FROM pm_source_chunk_refs
		WHERE scope=$1 AND source_id='src-chunk-tamper' AND chunk_idx=1`, scopeA.Scope()).Scan(&chunkHash); err != nil {
		t.Fatalf("find chunk 1: %v", err)
	}
	corruptChunk := make([]byte, pgstore.DefaultSourceChunkSize)
	copy(corruptChunk, tamperRaw[pgstore.DefaultSourceChunkSize:2*pgstore.DefaultSourceChunkSize])
	corruptChunk[0] ^= 0xff
	if _, err := pool.Exec(ctx, `UPDATE pm_source_chunks SET data = $3 WHERE scope=$1 AND chunk_sha256=$2`, scopeA.Scope(), chunkHash, corruptChunk); err != nil {
		t.Fatalf("tamper chunk: %v", err)
	}
	gotDrift, err := scopeA.EvaluateWriteGuard(ctx, tamperReq)
	if err != nil {
		t.Fatalf("EvaluateWriteGuard after chunk tamper: %v", err)
	}
	wantDrift, err := referenceEvaluateWriteGuard(ctx, pool, scopeA.Scope(), tamperReq)
	if err != nil {
		t.Fatalf("reference after chunk tamper: %v", err)
	}
	assertGuardParity(t, "after-chunk-tamper", gotDrift, wantDrift)
	if gotDrift.Allowed {
		t.Fatalf("expected chunk tamper to immediately block, got Allowed=true")
	}

	// Phase 4: Tamper inline pm_sources.body -> must immediately block both mem-inline and mem-nested!
	if _, err := pool.Exec(ctx, `ALTER TABLE pm_sources DISABLE TRIGGER USER`); err != nil {
		t.Fatalf("disable trigger: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE pm_sources SET body = convert_to('CORRUPTED INLINE BYTES', 'UTF8') WHERE scope=$1 AND source_id='src-inline'`, scopeA.Scope()); err != nil {
		t.Fatalf("tamper inline source: %v", err)
	}
	if _, err := pool.Exec(ctx, `ALTER TABLE pm_sources ENABLE TRIGGER USER`); err != nil {
		t.Fatalf("enable trigger: %v", err)
	}
	verifyAll("after-inline-tamper")

	// Phase 5: Canceled context MUST fail closed (return error, never Allowed=true).
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	resCancel, errCancel := scopeA.EvaluateWriteGuard(cancelCtx, requests[0].req)
	if errCancel == nil {
		t.Fatalf("expected error on canceled context, got nil (res=%+v)", resCancel)
	}
	if resCancel.Allowed {
		t.Fatalf("canceled context must never return Allowed=true")
	}
}

func TestEvaluateWriteGuardConcurrencyAndSnapshotConsistency(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	// Seed 20 memories with chain links so readers exercise real graph + batch verification.
	var srcIDs []string
	var prevDoc string
	for i := 0; i < 20; i++ {
		doc := fmt.Sprintf("mem-conc-%02d", i)
		var links []pgstore.Link
		if prevDoc != "" && i%4 == 0 {
			links = []pgstore.Link{{
				Src: "e1", Kind: pgstore.Requires,
				Dst: pgstore.Anchor{Doc: prevDoc, Revision: 1, EID: "e1"},
			}}
		}
		m, err := s.AddMemory(ctx, store.AddMemoryInput{
			Doc:   doc,
			Title: doc,
			Body:  fmt.Sprintf("write svc/item-%02d.yaml policy", i),
			Links: links,
		})
		if err != nil {
			t.Fatalf("AddMemory %s: %v", doc, err)
		}
		for _, sid := range m.ProjectionSources {
			srcIDs = append(srcIDs, sid)
			break
		}
		prevDoc = doc
	}

	req := store.GuardCheckRequest{
		Tools:     map[string]guard.Mode{"write": guard.Write},
		IdentArgs: []string{"path"},
		Calls:     []guard.Call{{Tool: "write", Args: map[string]any{"path": "svc/item-04.yaml"}}},
	}

	// Warm check must allow before withdrawal.
	initRes, err := s.EvaluateWriteGuard(ctx, req)
	if err != nil || !initRes.Allowed {
		t.Fatalf("initial guard: allowed=%v err=%v", initRes.Allowed, err)
	}

	// Run 8 concurrent reader goroutines while withdrawing item-03 (required by item-04)
	// and inserting new memories concurrently.
	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	stopCh := make(chan struct{})
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopCh:
					return
				default:
				}
				res, err := s.EvaluateWriteGuard(ctx, req)
				if err != nil {
					if !errors.Is(err, context.Canceled) {
						errCh <- err
					}
					return
				}
				if res.Checked < 20 {
					errCh <- fmt.Errorf("snapshot saw fewer than 20 records: %d", res.Checked)
					return
				}
			}
		}()
	}

	// Concurrently add 5 new memories and withdraw item-03's source.
	for i := 0; i < 5; i++ {
		if _, err := s.AddMemory(ctx, store.AddMemoryInput{
			Doc:  fmt.Sprintf("mem-live-add-%d", i),
			Body: fmt.Sprintf("write svc/new-%d.yaml", i),
		}); err != nil {
			t.Fatalf("concurrent AddMemory: %v", err)
		}
	}
	if err := s.PG().WithdrawSource(ctx, s.Scope(), srcIDs[3]); err != nil {
		t.Fatalf("WithdrawSource item-03: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	close(stopCh)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent reader error: %v", err)
	}

	// Immediately after withdrawal completes, EvaluateWriteGuard MUST block item-04 (requires item-03).
	afterRes, err := s.EvaluateWriteGuard(ctx, req)
	if err != nil {
		t.Fatalf("post-withdraw guard: %v", err)
	}
	if afterRes.Allowed {
		t.Fatalf("expected item-04 blocked immediately after item-03 withdrawal, got Allowed=true")
	}
}

func TestEvaluateWriteGuardScale8523LatencyAndParity(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	pool := s.DB()
	scope := s.Scope()

	const totalRecords = 8523
	const numInlineSources = 120
	const numChunkedSources = 24

	// 1. Seed 120 inline sources + 24 chunked (>= 64 KiB) sources.
	inlineBodies := make([][]byte, numInlineSources)
	for i := 0; i < numInlineSources; i++ {
		b := []byte(fmt.Sprintf("inline-source-%03d %s\n", i, strings.Repeat("alpha beta gamma delta ", 160)))
		inlineBodies[i] = b
		if err := s.PG().PutSource(ctx, scope, fmt.Sprintf("src-in-%03d", i), b); err != nil {
			t.Fatalf("PutSource inline %d: %v", i, err)
		}
	}
	chunkedBodies := make([][]byte, numChunkedSources)
	for i := 0; i < numChunkedSources; i++ {
		// 140 KiB each -> 3 chunks (64K, 64K, ~12K); projections span chunk 0/1 boundary.
		prefix := fmt.Sprintf("chunked-src-%03d-", i)
		b := bytes.Repeat([]byte(prefix+"0123456789abcdef"), 4500)
		chunkedBodies[i] = b
		if err := s.PG().PutSource(ctx, scope, fmt.Sprintf("src-ch-%03d", i), b); err != nil {
			t.Fatalf("PutSource chunked %d: %v", i, err)
		}
	}

	// 2. Bulk-insert 8,523 projections, documents, revisions, entries, entry manifests, and 200 links.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin seed tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	projRows := make([][]any, 0, totalRecords)
	docRows := make([][]any, 0, totalRecords)
	revRows := make([][]any, 0, totalRecords)
	entryRows := make([][]any, 0, totalRecords)
	emRows := make([][]any, 0, totalRecords)
	manRows := make([][]any, 0, totalRecords)

	for i := 0; i < totalRecords; i++ {
		docID := fmt.Sprintf("mem-%05d", i)
		projID := fmt.Sprintf("proj-%05d", i)
		var srcID string
		var start, end int
		var digest [32]byte
		var pbody string
		if i%5 == 0 {
			ci := i % numChunkedSources
			srcID = fmt.Sprintf("src-ch-%03d", ci)
			start = pgstore.DefaultSourceChunkSize - 32 - (i % 16)
			end = pgstore.DefaultSourceChunkSize + 48 + (i % 16)
			win := chunkedBodies[ci][start:end]
			digest = sha256.Sum256(win)
			pbody = string(win)
		} else {
			ii := i % numInlineSources
			srcID = fmt.Sprintf("src-in-%03d", ii)
			start = (i % 20) * 16
			end = start + 128
			win := inlineBodies[ii][start:end]
			digest = sha256.Sum256(win)
			pbody = string(win)
		}

		body := fmt.Sprintf("workspace rule %05d: keep snapshot isolation intact", i)
		if i == 42 {
			body = "bash deploy-staging requires clean verification"
		} else if i == 43 {
			body = "write config/target.yaml follows deploy-staging policy"
		} else if i == 8500 {
			body = "edit pkg/critical.go guarded by chunked proof"
		}

		projRows = append(projRows, []any{scope, projID, srcID, nil, start, end, digest[:], pbody, false, "active"})
		docRows = append(docRows, []any{scope, docID, 1})
		revRows = append(revRows, []any{scope, docID, 1})
		entryRows = append(entryRows, []any{scope, docID, 1, "e1", body, "active"})
		emRows = append(emRows, []any{scope, docID, 1, "e1", projID})
		manRows = append(manRows, []any{scope, docID, 1, projID})
	}

	copyTable := func(name string, cols []string, rows [][]any) {
		t.Helper()
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{name}, cols, pgx.CopyFromRows(rows)); err != nil {
			t.Fatalf("CopyFrom %s: %v", name, err)
		}
	}
	copyTable("pm_projections", []string{"scope", "projection_id", "source_id", "parent_projection_id", "byte_start", "byte_end", "digest", "body", "is_meta", "branch_state"}, projRows)
	copyTable("pm_documents", []string{"scope", "doc_id", "head_revision"}, docRows)
	copyTable("pm_revisions", []string{"scope", "doc_id", "revision"}, revRows)
	copyTable("pm_entries", []string{"scope", "doc_id", "revision", "eid", "body", "status"}, entryRows)
	copyTable("pm_entry_manifest", []string{"scope", "doc_id", "revision", "eid", "projection_id"}, emRows)
	copyTable("pm_manifest", []string{"scope", "doc_id", "revision", "projection_id"}, manRows)

	// Add 200 typed dependency links including mem-00043 --requires--> mem-00042.
	linkRows := [][]any{
		{scope, "mem-00043", 1, "e1", pgstore.Requires, "mem-00042", 1, "e1"},
	}
	for i := 100; i < 299; i++ {
		kind := pgstore.Requires
		if i%3 == 1 {
			kind = pgstore.Supplements
		} else if i%3 == 2 {
			kind = pgstore.Related
		}
		linkRows = append(linkRows, []any{scope, fmt.Sprintf("mem-%05d", i+1), 1, "e1", kind, fmt.Sprintf("mem-%05d", i), 1, "e1"})
	}
	copyTable("pm_links", []string{"scope", "doc_id", "revision", "src_eid", "kind", "dst_doc", "dst_revision", "dst_eid"}, linkRows)
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit seed tx: %v", err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE`); err != nil {
		t.Fatalf("ANALYZE: %v", err)
	}

	piReq := store.GuardCheckRequest{
		Tools:     map[string]guard.Mode{"write": guard.Write},
		IdentArgs: []string{"path"},
		Calls:     []guard.Call{{Tool: "write", Args: map[string]any{"path": "config/target.yaml"}}},
	}

	// Measure reference SQL pm_entry_reason once for parity & baseline logging.
	refStart := time.Now()
	wantHealthy, err := referenceEvaluateWriteGuard(ctx, pool, scope, piReq)
	refDur := time.Since(refStart)
	if err != nil {
		t.Fatalf("referenceEvaluateWriteGuard: %v", err)
	}

	// Measure cold call.
	coldStart := time.Now()
	gotCold, err := s.EvaluateWriteGuard(ctx, piReq)
	coldDur := time.Since(coldStart)
	if err != nil {
		t.Fatalf("EvaluateWriteGuard cold: %v", err)
	}
	assertGuardParity(t, "scale-8523-cold", gotCold, wantHealthy)

	// Measure 20 warm calls for P50 / P95 / max.
	const runs = 20
	durs := make([]time.Duration, runs)
	for i := 0; i < runs; i++ {
		t0 := time.Now()
		got, err := s.EvaluateWriteGuard(ctx, piReq)
		durs[i] = time.Since(t0)
		if err != nil {
			t.Fatalf("EvaluateWriteGuard warm %d: %v", i, err)
		}
		if !got.Allowed || got.Checked != totalRecords {
			t.Fatalf("warm %d unexpected: allowed=%v checked=%d", i, got.Allowed, got.Checked)
		}
	}
	sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
	p50 := durs[runs/2]
	p95 := durs[(runs*95)/100]
	maxD := durs[runs-1]

	// Withdraw src-in-042 (backs mem-00042, which mem-00043 requires) and measure immediate post-withdrawal call.
	if err := s.PG().WithdrawSource(ctx, scope, "src-in-042"); err != nil {
		t.Fatalf("WithdrawSource src-in-042: %v", err)
	}
	wdStart := time.Now()
	gotWD, err := s.EvaluateWriteGuard(ctx, piReq)
	wdDur := time.Since(wdStart)
	if err != nil {
		t.Fatalf("EvaluateWriteGuard post-withdraw: %v", err)
	}
	wantWD, err := referenceEvaluateWriteGuard(ctx, pool, scope, piReq)
	if err != nil {
		t.Fatalf("reference post-withdraw: %v", err)
	}
	assertGuardParity(t, "scale-8523-post-withdraw", gotWD, wantWD)
	if gotWD.Allowed {
		t.Fatalf("expected post-withdraw call to block config/target.yaml via mem-00043->mem-00042")
	}

	t.Logf("WRITE_GUARD_SCALE_8523 records=%d ref_sql_ms=%.2f cold_ms=%.2f warm_p50_ms=%.2f warm_p95_ms=%.2f warm_max_ms=%.2f post_withdraw_ms=%.2f withheld=%d",
		totalRecords,
		float64(refDur.Microseconds())/1000.0,
		float64(coldDur.Microseconds())/1000.0,
		float64(p50.Microseconds())/1000.0,
		float64(p95.Microseconds())/1000.0,
		float64(maxD.Microseconds())/1000.0,
		float64(wdDur.Microseconds())/1000.0,
		len(gotWD.Withheld),
	)

	// Target: normal <50ms, P95 <150ms (well below Pi 1200ms default timeout).
	// Allow generous headroom under -race detector while still strictly failing on unoptimized ~1-2s baseline.
	if p95 > 400*time.Millisecond {
		t.Fatalf("EvaluateWriteGuard warm P95=%v exceeds 400ms ceiling (cold=%v p50=%v max=%v)", p95, coldDur, p50, maxD)
	}
}
