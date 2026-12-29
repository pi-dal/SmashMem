package store_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestSmash43FeedbackDemotesLowYieldDraftsWhileKeepingAuthoredAndProductiveMemories(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	// 1. Authored active memory (origin="manual") -> EntryStatusActive, never demoted by draft feedback.
	mPinned, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:      "mem-manual-pin",
		Title:    "Manual pin",
		Body:     "Always run go vet before release.",
		UnitType: "decision",
		Origin:   "manual",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 2. Productive distilled draft (origin="llm_distill") -> cited & retained when delivered.
	mGoodDraft, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:      "mem-draft-good",
		Title:    "Productive draft",
		Body:     "Use REPEATABLE READ for closure reproof.",
		UnitType: "learning",
		Origin:   "llm_distill",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 3. Noisy zero-yield distilled draft -> delivered 3x on completed turns with 0 citations/retentions.
	mNoisyDraft, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:      "mem-draft-noisy",
		Title:    "Noisy draft",
		Body:     "Verbose commentary delivered three times without ever being cited or retained.",
		UnitType: "insight",
		Origin:   "llm_distill",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 4. Misleading failing distilled draft -> delivered 2x on failed runs with 0 retentions.
	mFailDraft, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:      "mem-draft-fail",
		Title:    "Failing draft",
		Body:     "Outdated flag that failed two consecutive runs.",
		UnitType: "procedure",
		Origin:   "llm_distill",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Before any feedback events exist: zero fabrication -> all 4 healthy independent memories are admitted!
	before, err := s.SelectInlineContext(ctx, store.InlineContextRequest{ByteBudget: 8192, IndependentOnly: true})
	if err != nil {
		t.Fatalf("SelectInlineContext(before feedback): %v", err)
	}
	if len(before.AdmittedMemories) != 4 || len(before.DemotedLowYieldDocs) != 0 {
		t.Fatalf("before feedback expected 4 admitted and 0 demoted, got admitted=%d demoted=%v", len(before.AdmittedMemories), before.DemotedLowYieldDocs)
	}

	// Record real validated FeedbackEvents:
	// - 3 completed runs delivering [mPinned, mGoodDraft, mNoisyDraft], citing & retaining ONLY mGoodDraft (even mPinned has 0 citations, proving active manual pins are NOT demoted!)
	for i := 1; i <= 3; i++ {
		if _, err := s.RecordMemoryFeedback(ctx, store.MemoryFeedbackInput{
			TraceID:       "recall-good-" + string(rune('0'+i)),
			Outcome:       "completed",
			DeliveredDocs: []string{mPinned.Doc, mGoodDraft.Doc, mNoisyDraft.Doc},
			CitedDocs:     []string{mGoodDraft.Doc},
			RetainedDocs:  []string{mGoodDraft.Doc},
		}); err != nil {
			t.Fatalf("RecordMemoryFeedback completed #%d: %v", i, err)
		}
	}
	// - 2 failed runs delivering [mFailDraft]
	for i := 1; i <= 2; i++ {
		if _, err := s.RecordMemoryFeedback(ctx, store.MemoryFeedbackInput{
			TraceID:       "recall-fail-" + string(rune('0'+i)),
			Outcome:       "failed",
			DeliveredDocs: []string{mFailDraft.Doc},
		}); err != nil {
			t.Fatalf("RecordMemoryFeedback failed #%d: %v", i, err)
		}
	}

	after, err := s.SelectInlineContext(ctx, store.InlineContextRequest{
		ByteBudget:               8192,
		MinDeliveriesForDemotion: 3,
		MinFailedForDemotion:     2,
		IndependentOnly:          true,
	})
	if err != nil {
		t.Fatalf("SelectInlineContext(after feedback): %v", err)
	}

	var admittedDocs []string
	for _, m := range after.AdmittedMemories {
		admittedDocs = append(admittedDocs, m.Doc)
	}
	if !slices.Contains(admittedDocs, mPinned.Doc) || !slices.Contains(admittedDocs, mGoodDraft.Doc) {
		t.Fatalf("expected manual pin and productive draft to stay admitted; got %v", admittedDocs)
	}
	if slices.Contains(admittedDocs, mNoisyDraft.Doc) || slices.Contains(admittedDocs, mFailDraft.Doc) {
		t.Fatalf("expected noisy and failing drafts to be demoted; got admitted=%v demoted=%v", admittedDocs, after.DemotedLowYieldDocs)
	}
	if !slices.Contains(after.DemotedLowYieldDocs, mNoisyDraft.Doc) || !slices.Contains(after.DemotedLowYieldDocs, mFailDraft.Doc) {
		t.Fatalf("DemotedLowYieldDocs = %v, want [%s, %s]", after.DemotedLowYieldDocs, mNoisyDraft.Doc, mFailDraft.Doc)
	}
}

func TestSmash43ChangepointReverificationAndConjunctiveCoverageAbstentionGate(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	// Seed 3 chronological sessions (episodes 1, 2, 3).
	baseTime := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
	seedSession := func(idx int, id, text string) string {
		srcID := "src-ep-" + id
		projID := "proj-ep-" + id
		raw := []byte(text)
		if err := s.PG().PutSource(ctx, s.Scope(), srcID, raw); err != nil {
			t.Fatal(err)
		}
		if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
			ID: projID, Source: srcID, Start: 0, End: len(raw), Body: text,
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertThread(ctx, store.Thread{
			ThreadID:   "pi:" + id,
			SourceKind: "pi",
			SourceID:   srcID,
			SessionID:  "sess-" + id,
			Title:      text,
			Workspace:  "/proj/cluster",
			StartedAt:  baseTime.Add(time.Duration(idx) * time.Hour),
			UpdatedAt:  baseTime.Add(time.Duration(idx) * time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		return projID
	}

	pEp1 := seedSession(1, "ep1", "herald quorum lease timeout=15s on shard-alpha")
	pEp2 := seedSession(2, "ep2", "herald backup retention=14d on shard-alpha")
	pEp3 := seedSession(3, "ep3", "meridian changepoint: quorum lease timeout=60s on shard-alpha")

	// Memory A from episode 1 (will be corrected at episode 3).
	mOldLease, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-ep1-lease", Body: "quorum lease timeout=15s on shard-alpha", ProjectionID: pEp1,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Memory B from episode 2 (unrelated slot in same workspace, never yet re-witnessed at/after episode 3!).
	mUntestedEp2, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-ep2-retention", Body: "backup retention=14d on shard-alpha", ProjectionID: pEp2,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Before any changepoint (`corrects` link) exists: ChangepointEpisode == 0 and PreChangepointDocs is empty!
	noCP, err := s.SelectInlineContext(ctx, store.InlineContextRequest{
		Query:      "What is backup retention on shard-alpha?",
		ByteBudget: 8192,
	})
	if err != nil {
		t.Fatalf("SelectInlineContext(no changepoint): %v", err)
	}
	if noCP.ChangepointEpisode != 0 || len(noCP.PreChangepointDocs) != 0 {
		t.Fatalf("fabricated changepoint when no corrects/supersedes exists: ep=%d docs=%v", noCP.ChangepointEpisode, noCP.PreChangepointDocs)
	}
	// Single-fact query (not exhaustive aggregation) -> ConjunctiveCoverage.RequiresActiveSearch MUST be false!
	if noCP.ConjunctiveCoverage.RequiresActiveSearch || noCP.ConjunctiveCoverage.AllowExtendedToolBudget {
		t.Fatalf("single-fact query triggered extended search pressure: %+v", noCP.ConjunctiveCoverage)
	}

	// 2. Introduce genuine regime changepoint at Episode 3: mNewLease corrects mOldLease!
	mNewLease, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-ep3-lease", Body: "Instead of 15s, quorum lease timeout=60s on shard-alpha", ProjectionID: pEp3,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.LinkMemories(ctx, mNewLease.Doc, pgstore.Corrects, mOldLease.Doc); err != nil {
		t.Fatal(err)
	}

	withCP, err := s.SelectInlineContext(ctx, store.InlineContextRequest{
		Query:      "Compare all shard-alpha quorum lease settings across every session",
		ByteBudget: 8192,
	})
	if err != nil {
		t.Fatalf("SelectInlineContext(with changepoint): %v", err)
	}
	if withCP.ChangepointEpisode != 3 {
		t.Fatalf("ChangepointEpisode = %d, want 3", withCP.ChangepointEpisode)
	}
	// mUntestedEp2 (witnessed only at ep 2 < 3) MUST be flagged by ShouldReverifyPreChangepoint,
	// whereas mNewLease (witnessed at ep 3 >= 3) MUST NOT be flagged!
	if !slices.Contains(withCP.PreChangepointDocs, mUntestedEp2.Doc) {
		t.Fatalf("expected untested pre-changepoint memory %s in PreChangepointDocs, got %v", mUntestedEp2.Doc, withCP.PreChangepointDocs)
	}
	if slices.Contains(withCP.PreChangepointDocs, mNewLease.Doc) {
		t.Fatalf("post-changepoint witnessed memory %s must not be in PreChangepointDocs: %v", mNewLease.Doc, withCP.PreChangepointDocs)
	}

	// 3. Once mUntestedEp2 is re-corroborated with a post-changepoint witness (pEp3), ShouldReverifyPreChangepoint clears immediately!
	if _, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:      mUntestedEp2.Doc,
		Body:     "backup retention=14d on shard-alpha (re-verified under meridian)",
		Manifest: []string{pEp2, pEp3},
	}); err != nil {
		t.Fatal(err)
	}
	reverified, err := s.SelectInlineContext(ctx, store.InlineContextRequest{ByteBudget: 8192})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(reverified.PreChangepointDocs, mUntestedEp2.Doc) {
		t.Fatalf("witness-recorroborated memory %s still marked pre-changepoint: %v", mUntestedEp2.Doc, reverified.PreChangepointDocs)
	}
}

func TestSmash43CompactSupplementsCollapsesFrontierPreservesUnionProvenanceAndSkipsFoldedInline(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	mkAnchoredMem := func(name, body string) (store.Memory, string) {
		srcID := "src-" + name
		projID := "proj-" + name
		raw := []byte(body)
		if err := s.PG().PutSource(ctx, s.Scope(), srcID, raw); err != nil {
			t.Fatal(err)
		}
		if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
			ID: projID, Source: srcID, Start: 0, End: len(raw), Body: body,
		}); err != nil {
			t.Fatal(err)
		}
		m, err := s.AddMemory(ctx, store.AddMemoryInput{
			Doc:          "mem-" + name,
			Title:        "Policy " + name,
			Body:         body,
			UnitType:     "procedure",
			Labels:       []string{"tag-" + name},
			ProjectionID: projID,
		})
		if err != nil {
			t.Fatal(err)
		}
		return m, srcID
	}

	mPrereq, _ := mkAnchoredMem("prereq", "Primary cluster db-main uses WAL streaming.")
	mRoot, _ := mkAnchoredMem("root", "Deploy db-main migrations during low-traffic window.")
	if _, err := s.LinkMemories(ctx, mRoot.Doc, pgstore.Requires, mPrereq.Doc); err != nil {
		t.Fatal(err)
	}
	// Reload mRoot after linking so supplements target its head revision (or LinkMemories resolves head automatically).
	mSup1, _ := mkAnchoredMem("sup1", "Condition: drain read-replica-1 before schema lock.")
	if _, err := s.LinkMemories(ctx, mSup1.Doc, pgstore.Supplements, mRoot.Doc); err != nil {
		t.Fatal(err)
	}
	mSup2, srcSup2 := mkAnchoredMem("sup2", "Condition: verify replication lag < 25ms.")
	if _, err := s.LinkMemories(ctx, mSup2.Doc, pgstore.Supplements, mRoot.Doc); err != nil {
		t.Fatal(err)
	}
	mSup3, _ := mkAnchoredMem("sup3", "Omission: skip archive-only cold standby.")
	if _, err := s.LinkMemories(ctx, mSup3.Doc, pgstore.Supplements, mSup2.Doc); err != nil {
		t.Fatal(err)
	}

	// 1. Below threshold (3 supplements <= MaxSupplements=5): must NOT compact or rewrite existing data!
	noop, err := s.CompactSupplements(ctx, store.CompactSupplementsInput{
		TargetDoc:      mRoot.Doc,
		MaxSupplements: 5,
		MaxTotalBytes:  8192,
	})
	if err != nil {
		t.Fatalf("CompactSupplements(noop): %v", err)
	}
	if noop.Compacted {
		t.Fatalf("expected Compacted=false below threshold, got %+v", noop)
	}

	// 2. Above threshold (3 supplements > MaxSupplements=2): compacts into 1 frontier memory preserving all 4 projections + external requires!
	comp, err := s.CompactSupplements(ctx, store.CompactSupplementsInput{
		TargetDoc:      mRoot.Doc,
		CompactedDoc:   "mem-root-compacted",
		MaxSupplements: 2,
		MaxTotalBytes:  8192,
	})
	if err != nil {
		t.Fatalf("CompactSupplements(active): %v", err)
	}
	if !comp.Compacted || comp.Memory == nil || len(comp.FoldedAnchors) != 4 || len(comp.UnionProjections) != 4 {
		t.Fatalf("unexpected compaction result: %+v", comp)
	}
	for _, wantClause := range []string{"Deploy db-main", "drain read-replica-1", "lag < 25ms", "skip archive-only"} {
		if !strings.Contains(comp.Memory.Body, wantClause) {
			t.Fatalf("compacted body dropped constituent qualifier %q: %q", wantClause, comp.Memory.Body)
		}
	}

	// ReadFrontierDelivery on mRoot now collapses 5 nodes (root + prereq + 3 supplements) to 2 nodes (compacted + prereq)!
	frontier, err := s.ReadFrontierDelivery(ctx, []string{mRoot.Doc})
	if err != nil {
		t.Fatalf("ReadFrontierDelivery: %v", err)
	}
	if len(frontier.Nodes) != 2 {
		t.Fatalf("expected O(1) frontier of 2 nodes (compacted + prereq), got %d: %+v", len(frontier.Nodes), frontier.Nodes)
	}

	// SelectInlineContext MUST skip folded superseded nodes (mRoot, mSup1, mSup2, mSup3) in SkippedInactiveDocs!
	inlineRes, err := s.SelectInlineContext(ctx, store.InlineContextRequest{ByteBudget: 8192})
	if err != nil {
		t.Fatalf("SelectInlineContext after compaction: %v", err)
	}
	for _, foldedDoc := range []string{mRoot.Doc, mSup1.Doc, mSup2.Doc, mSup3.Doc} {
		if !slices.Contains(inlineRes.SkippedInactiveDocs, foldedDoc) {
			t.Fatalf("folded supplement doc %s not marked SkippedInactive: %v", foldedDoc, inlineRes.SkippedInactiveDocs)
		}
	}

	// 3. Provenance preservation: withdraw ONE folded middle supplement's M0 source (srcSup2) -> compacted memory MUST fail closed!
	if err := s.PG().WithdrawSource(ctx, s.Scope(), srcSup2); err != nil {
		t.Fatal(err)
	}
	delAfter, err := s.ReadDelivery(ctx, []string{comp.Memory.Doc})
	if err != nil {
		t.Fatal(err)
	}
	if len(delAfter.Closure.Nodes) != 0 || len(delAfter.Withheld) != 1 {
		t.Fatalf("compacted memory failed to cascade-withhold after constituent supplement source withdrawal: %+v", delAfter)
	}
}

func TestSmash43ChineseConjunctiveCoverageQueryFindsUninspectedSessions(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	baseTime := time.Date(2026, 12, 28, 4, 0, 0, 0, time.UTC)
	var proj1 string
	for i := 1; i <= 3; i++ {
		srcID := "src-zh-" + string(rune('0'+i))
		projID := "proj-zh-" + string(rune('0'+i))
		text := "记录网关快照与故障切换延迟样本"
		raw := []byte(text)
		if err := s.PG().PutSource(ctx, s.Scope(), srcID, raw); err != nil {
			t.Fatal(err)
		}
		if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
			ID: projID, Source: srcID, Start: 0, End: len(raw), Body: text,
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertThread(ctx, store.Thread{
			ThreadID: "pi:zh-" + string(rune('0'+i)), SourceKind: "pi", SourceID: srcID, SessionID: "sess-zh-" + string(rune('0'+i)),
			Title: text, StartedAt: baseTime.Add(time.Duration(i) * time.Minute), UpdatedAt: baseTime.Add(time.Duration(i) * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			proj1 = projID
		}
	}
	if _, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc: "mem-zh-1", Title: "网关快照记录1", Body: "第一轮网关快照与故障切换延迟正常", ProjectionID: proj1,
	}); err != nil {
		t.Fatal(err)
	}

	res, err := s.SelectInlineContext(ctx, store.InlineContextRequest{
		Query:      "汇总所有网关快照与故障切换的会话",
		ByteBudget: 8192,
	})
	if err != nil {
		t.Fatalf("SelectInlineContext(zh): %v", err)
	}
	if !res.ConjunctiveCoverage.RequiresActiveSearch || len(res.ConjunctiveCoverage.UninspectedConjunctiveSessions) != 2 {
		t.Fatalf("expected Chinese exhaustive query to detect 2 uninspected conjunctive sessions, got %+v", res.ConjunctiveCoverage)
	}
}
