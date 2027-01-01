package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/buildsense-ai/pledge-mem/core/knowledge"
	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/jackc/pgx/v5"
)

type MemoryFeedbackInput struct {
	EventID       string   `json:"event_id,omitempty"`
	TraceID       string   `json:"trace_id,omitempty"`
	Kind          string   `json:"kind,omitempty"`
	Outcome       string   `json:"outcome"` // completed | failed | cancelled
	DeliveredDocs []string `json:"delivered_docs"`
	CitedDocs     []string `json:"cited_docs,omitempty"`
	RetainedDocs  []string `json:"retained_docs,omitempty"`
}

type InlineContextRequest struct {
	Query                    string `json:"query,omitempty"`
	ByteBudget               int    `json:"byte_budget,omitempty"`
	MinDeliveriesForDemotion int    `json:"min_deliveries_for_demotion,omitempty"`
	MinFailedForDemotion     int    `json:"min_failed_for_demotion,omitempty"`
	IndependentOnly          bool   `json:"independent_only,omitempty"`
	DeltaSpine               bool   `json:"delta_spine,omitempty"`
}

type InlineContextResult struct {
	AdmittedMemories    []Memory                             `json:"admitted_memories"`
	DemotedLowYieldDocs []string                             `json:"demoted_low_yield_docs"`
	SkippedInactiveDocs []string                             `json:"skipped_inactive_docs"`
	DeferredBudgetDocs  []string                             `json:"deferred_budget_docs"`
	PreChangepointDocs  []string                             `json:"pre_changepoint_docs"`
	ChangepointEpisode  int                                  `json:"changepoint_episode,omitempty"`
	CurrentEpisode      int                                  `json:"current_episode,omitempty"`
	UsedBytes           int                                  `json:"used_bytes"`
	BudgetBytes         int                                  `json:"budget_bytes"`
	InlineReceipt       knowledge.InlineSelectionReceipt     `json:"inline_receipt"`
	CoverageReceipt     knowledge.EpistemicCoverageReceipt   `json:"coverage_receipt"`
	ConjunctiveCoverage knowledge.ConjunctiveCoverageReceipt `json:"conjunctive_coverage"`
}

type CompactSupplementsInput struct {
	TargetDoc      string `json:"target_doc"`
	CompactedDoc   string `json:"compacted_doc,omitempty"`
	CompactedTitle string `json:"compacted_title,omitempty"`
	CompactedBody  string `json:"compacted_body,omitempty"`
	MaxSupplements int    `json:"max_supplements,omitempty"`
	MaxTotalBytes  int    `json:"max_total_bytes,omitempty"`
}

type CompactSupplementsResult struct {
	Compacted        bool             `json:"compacted"`
	Memory           *Memory          `json:"memory,omitempty"`
	CompactedAnchor  pgstore.Anchor   `json:"compacted_anchor,omitempty"`
	FoldedAnchors    []pgstore.Anchor `json:"folded_anchors"`
	UnionProjections []string         `json:"union_projections"`
}

// KnowledgeEntryAnchor maps a SmashMem Layer-D memory revision deterministically 1-to-1
// onto core/knowledge's typed akd-/akr-/ake- identity domain for FeedbackEvent & SelectInlineEntries.
func KnowledgeEntryAnchor(scope string, m Memory) knowledge.Anchor {
	docHex := SHA256Hex([]byte(scope + "\x00" + m.Doc))[:24]
	revHex := SHA256Hex([]byte(fmt.Sprintf("%s@%d#%s", m.Doc, m.Revision, m.EID)))
	eidHex := SHA256Hex([]byte(m.Doc + "#" + m.EID))[:24]
	return knowledge.Anchor{
		Kind:       knowledge.AnchorKindKnowledgeEntry,
		DocumentID: "akd-" + docHex,
		Revision:   "akr-" + revHex,
		ID:         "ake-" + eidHex,
	}
}

// RecordFeedback validates and persists canonical core/knowledge FeedbackEvents idempotently.
func (s *Store) RecordFeedback(ctx context.Context, events []knowledge.FeedbackEvent) (knowledge.FeedbackResponse, error) {
	if len(events) == 0 || len(events) > knowledge.MaxFeedbackEvents {
		return knowledge.FeedbackResponse{}, fmt.Errorf("feedback events count must be in 1..%d", knowledge.MaxFeedbackEvents)
	}
	for _, ev := range events {
		if err := knowledge.ValidateFeedbackEvent(ev); err != nil {
			return knowledge.FeedbackResponse{}, err
		}
	}
	outcomes := make([]knowledge.FeedbackOutcome, 0, len(events))
	for _, ev := range events {
		raw, err := json.Marshal(ev)
		if err != nil {
			return knowledge.FeedbackResponse{}, err
		}
		tag, err := s.db.Exec(ctx, `
			INSERT INTO sm_feedback_events (scope, event_id, trace_id, kind, outcome, occurred_at_ms, payload)
			VALUES ($1,$2,$3,$4,$5,$6,$7)
			ON CONFLICT (scope, event_id) DO NOTHING`,
			s.scope, ev.EventID, ev.TraceID, ev.Kind, ev.Outcome, ev.OccurredAtMS, raw)
		if err != nil {
			return knowledge.FeedbackResponse{}, err
		}
		outcomes = append(outcomes, knowledge.FeedbackOutcome{
			EventID: ev.EventID,
			Applied: tag.RowsAffected() > 0,
		})
	}
	return knowledge.FeedbackResponse{
		SchemaVersion:  1,
		ClaimSemantics: "client_claimed_explicit_refs",
		Outcomes:       outcomes,
	}, nil
}

// RecordMemoryFeedback constructs a canonical core/knowledge.FeedbackEvent from real Layer-D memory deliveries.
func (s *Store) RecordMemoryFeedback(ctx context.Context, in MemoryFeedbackInput) (knowledge.FeedbackResponse, error) {
	if len(in.DeliveredDocs) == 0 {
		return knowledge.FeedbackResponse{}, errors.New("delivered_docs must not be empty")
	}
	outcome := strings.TrimSpace(in.Outcome)
	if outcome == "" {
		outcome = "completed"
	}
	kind := strings.TrimSpace(in.Kind)
	if kind == "" {
		kind = "native_recall"
	}
	eventID := strings.TrimSpace(in.EventID)
	if eventID == "" {
		eventID = NewID("fbev")
	}
	traceID := strings.TrimSpace(in.TraceID)
	if traceID == "" {
		traceID = "recall-" + eventID
	} else if !strings.HasPrefix(traceID, "recall-") {
		traceID = "recall-" + traceID
	}

	citedSet := map[string]bool{}
	for _, d := range in.CitedDocs {
		if a, err := s.ParseOrResolveAnchor(ctx, d); err == nil {
			citedSet[a.Doc] = true
		}
	}
	retainedSet := map[string]bool{}
	if outcome == "completed" {
		for _, d := range in.RetainedDocs {
			if a, err := s.ParseOrResolveAnchor(ctx, d); err == nil {
				retainedSet[a.Doc] = true
			}
		}
	}

	var obs []knowledge.FeedbackSource
	var del []knowledge.FeedbackDelivered
	var cited []string
	var retained []string
	seenDoc := map[string]bool{}

	for _, rawDoc := range in.DeliveredDocs {
		anc, err := s.ParseOrResolveAnchor(ctx, rawDoc)
		if err != nil || seenDoc[anc.Doc] {
			continue
		}
		m, err := s.GetMemory(ctx, anc.Doc, anc.Revision, anc.EID)
		if err != nil || !m.Visible {
			continue
		}
		seenDoc[anc.Doc] = true
		ka := KnowledgeEntryAnchor(s.scope, m)
		fs := knowledge.FeedbackSource{
			Disclosure: "text",
			Anchor:     ka,
		}
		ref, err := knowledge.FeedbackRef(fs)
		if err != nil {
			return knowledge.FeedbackResponse{}, err
		}
		fs.Ref = ref
		obs = append(obs, fs)
		del = append(del, knowledge.FeedbackDelivered{Ref: ref, Disclosure: "text"})
		if citedSet[anc.Doc] {
			cited = append(cited, ref)
		}
		if retainedSet[anc.Doc] {
			retained = append(retained, ref)
		}
	}
	if len(obs) == 0 {
		return knowledge.FeedbackResponse{}, errors.New("no visible delivered memories resolved for feedback")
	}

	ev := knowledge.FeedbackEvent{
		EventID:           eventID,
		TraceID:           traceID,
		Kind:              kind,
		Outcome:           outcome,
		OccurredAtMS:      time.Now().UnixMilli(),
		Observed:          obs,
		Delivered:         del,
		Cited:             cited,
		Retained:          retained,
		CitationSemantics: "explicit_ref_match_not_causal_use",
		DeliverySemantics: "submitted_in_model_input",
		RetainedSemantics: "final_explicit_ref_match_not_semantic_adoption",
		Lifecycle:         "turn_local_no_carryover",
	}
	return s.RecordFeedback(ctx, []knowledge.FeedbackEvent{ev})
}

func (s *Store) loadFeedbackEvents(ctx context.Context, limit int) ([]knowledge.FeedbackEvent, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.db.Query(ctx, `SELECT payload FROM sm_feedback_events WHERE scope=$1 ORDER BY occurred_at_ms DESC LIMIT $2`,
		s.scope, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []knowledge.FeedbackEvent
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var ev knowledge.FeedbackEvent
		if err := json.Unmarshal(raw, &ev); err == nil {
			if knowledge.ValidateFeedbackEvent(ev) == nil {
				events = append(events, ev)
			}
		}
	}
	return events, rows.Err()
}

// SelectInlineContext runs Step-0 atomic memory selection (core/knowledge.SelectInlineEntries),
// witness-scoped post-changepoint checks (core/knowledge.ShouldReverifyPreChangepoint),
// and conjunctive blind-spot coverage receipts (core/knowledge.BuildConjunctiveCoverageReceipt)
// strictly from live, non-fabricated M0/E/D state.
func (s *Store) SelectInlineContext(ctx context.Context, req InlineContextRequest) (InlineContextResult, error) {
	mems, err := s.ListMemories(ctx, "", "", "", 200)
	if err != nil {
		return InlineContextResult{}, err
	}

	// Identify active visible head supersedes / corrects links so folded supplement chains and overridden slots
	// transition to EntryStatusSuperseded for Step-0 inline selection AND mark authentic changepoints.
	visibleMemByDoc := make(map[string]Memory, len(mems))
	for _, m := range mems {
		if m.Visible && m.Status == "active" {
			visibleMemByDoc[m.Doc] = m
		}
	}
	supersededDocs := map[string]bool{}
	conflictDocs := map[string]bool{}
	var changepointModifierDocs []string
	if err := s.forEachDiaryLink(ctx, func(src, kind string, dst pgstore.Anchor) {
		if _, srcActive := visibleMemByDoc[src]; !srcActive {
			return
		}
		switch kind {
		case pgstore.Supersedes:
			supersededDocs[dst.Doc] = true
			conflictDocs[src] = true
			changepointModifierDocs = append(changepointModifierDocs, src)
		case pgstore.Corrects:
			supersededDocs[dst.Doc] = true
			conflictDocs[src] = true
			changepointModifierDocs = append(changepointModifierDocs, src)
		}
	}); err != nil {
		return InlineContextResult{}, err
	}

	var candidates []knowledge.InlineCandidate
	eidToMem := map[string]Memory{}
	activeFrontierCount := 0

	for _, m := range mems {
		if !m.Visible || m.Status != "active" {
			continue
		}
		del, err := s.ReadDelivery(ctx, []string{m.ID})
		if err != nil || len(del.Withheld) > 0 {
			continue
		}
		isSuperseded := supersededDocs[m.Doc]
		if !isSuperseded && req.IndependentOnly {
			if len(del.Closure.Nodes) != 1 || del.Closure.Nodes[0].Anchor.String() != m.ID {
				// Note: a memory with incoming corrects/supplements or outgoing requires has >1 closure nodes;
				// automated unpreviewed Step-0 prompts admit only single-node independent memories.
				continue
			}
		}

		ka := KnowledgeEntryAnchor(s.scope, m)
		status := knowledge.EntryStatusActive
		switch {
		case isSuperseded:
			status = knowledge.EntryStatusSuperseded
		case m.Origin == "llm_distill":
			status = knowledge.EntryStatusDraft
		default:
			status = knowledge.EntryStatusActive
		}
		if status != knowledge.EntryStatusSuperseded {
			activeFrontierCount++
		}
		ke := knowledge.Entry{
			ID:     ka.ID,
			Title:  m.Title,
			Text:   m.Body,
			Status: status,
		}
		eidToMem[ka.ID] = m
		candidates = append(candidates, knowledge.InlineCandidate{
			Anchor: ka,
			Entry:  ke,
		})
	}

	// Chronological visible sessions 1..N for authentic episode indexing & coverage receipts.
	sourceToEp, threadToEp, totalSessions, err := s.loadChronologicalEpisodes(ctx)
	if err != nil {
		return InlineContextResult{}, err
	}

	episodesOfMemory := func(m Memory) []int {
		epSet := map[int]bool{}
		for _, srcID := range m.ProjectionSources {
			if ep := sourceToEp[srcID]; ep > 0 {
				epSet[ep] = true
			}
		}
		if m.ThreadID != "" {
			if ep := threadToEp[m.ThreadID]; ep > 0 {
				epSet[ep] = true
			}
		}
		out := make([]int, 0, len(epSet))
		for ep := range epSet {
			out = append(out, ep)
		}
		sort.Ints(out)
		return out
	}

	// Authentic changepoint detection: strictly >0 iff an active visible corrects/supersedes modifier maps to a session episode.
	changepointEp := 0
	for _, modDoc := range changepointModifierDocs {
		if modMem, ok := visibleMemByDoc[modDoc]; ok {
			for _, ep := range episodesOfMemory(modMem) {
				if ep > changepointEp {
					changepointEp = ep
				}
			}
		}
	}
	preChangepointDocSet := map[string]bool{}
	if changepointEp > 0 && totalSessions >= changepointEp {
		for _, c := range candidates {
			if c.Entry.Status == knowledge.EntryStatusSuperseded {
				continue
			}
			m, ok := eidToMem[c.Entry.ID]
			if !ok || preChangepointDocSet[m.Doc] {
				continue
			}
			eps := episodesOfMemory(m)
			if len(eps) > 0 && knowledge.ShouldReverifyPreChangepoint(eps, changepointEp, totalSessions) {
				// Fail-closed post-changepoint check: without verified post-changepoint environment/tool_result
				// witnesses, VerifyPostChangepointSupportAt returns false, confirming reverification is required.
				if !knowledge.VerifyPostChangepointSupportAt(m.Doc, s.scope, changepointEp, totalSessions, 0, nil, nil) {
					preChangepointDocSet[m.Doc] = true
				}
			}
		}
	}

	byteBudget := req.ByteBudget
	if req.DeltaSpine {
		if byteBudget <= 0 || byteBudget > defaultDeltaSpineBudget {
			byteBudget = defaultDeltaSpineBudget
		}
		spineRank := func(m Memory) int {
			switch {
			case conflictDocs[m.Doc]:
				return 0
			case preChangepointDocSet[m.Doc]:
				return 1
			case m.UnitType == "preference" || m.UnitType == "decision" || m.UnitType == "correction" ||
				containsString(m.Labels, "conflict") || containsString(m.Labels, "correction") ||
				containsString(m.Labels, "preference") || containsString(m.Labels, "spine"):
				return 2
			case m.UnitType == "procedure":
				return 3
			default:
				return 4
			}
		}
		sort.SliceStable(candidates, func(i, j int) bool {
			mi := eidToMem[candidates[i].Entry.ID]
			mj := eidToMem[candidates[j].Entry.ID]
			return spineRank(mi) < spineRank(mj)
		})
	}

	events, err := s.loadFeedbackEvents(ctx, 200)
	if err != nil {
		return InlineContextResult{}, err
	}

	receipt, err := knowledge.SelectInlineEntries(candidates, events, knowledge.InlineBudgetPolicy{
		ByteBudget:               byteBudget,
		MinDeliveriesForDemotion: req.MinDeliveriesForDemotion,
		MinFailedForDemotion:     req.MinFailedForDemotion,
	})
	if err != nil {
		return InlineContextResult{}, err
	}

	res := InlineContextResult{
		AdmittedMemories:    make([]Memory, 0, len(receipt.Admitted)),
		DemotedLowYieldDocs: make([]string, 0, len(receipt.DemotedLowYield)),
		SkippedInactiveDocs: make([]string, 0, len(receipt.SkippedInactive)),
		DeferredBudgetDocs:  make([]string, 0, len(receipt.DeferredBudget)),
		PreChangepointDocs:  []string{},
		ChangepointEpisode:  changepointEp,
		CurrentEpisode:      totalSessions,
		UsedBytes:           receipt.UsedBytes,
		BudgetBytes:         receipt.BudgetBytes,
		InlineReceipt:       receipt,
	}
	for _, c := range receipt.Admitted {
		if m, ok := eidToMem[c.Entry.ID]; ok {
			res.AdmittedMemories = append(res.AdmittedMemories, m)
		}
	}
	for _, eid := range receipt.DemotedLowYield {
		if m, ok := eidToMem[eid]; ok {
			res.DemotedLowYieldDocs = append(res.DemotedLowYieldDocs, m.Doc)
		}
	}
	for _, eid := range receipt.SkippedInactive {
		if m, ok := eidToMem[eid]; ok {
			res.SkippedInactiveDocs = append(res.SkippedInactiveDocs, m.Doc)
		}
	}
	for _, eid := range receipt.DeferredBudget {
		if m, ok := eidToMem[eid]; ok {
			res.DeferredBudgetDocs = append(res.DeferredBudgetDocs, m.Doc)
		}
	}
	for doc := range preChangepointDocSet {
		res.PreChangepointDocs = append(res.PreChangepointDocs, doc)
	}
	sort.Strings(res.PreChangepointDocs)

	// Step-0 session set backed by AdmittedMemories.
	step0EpSet := map[int]bool{}
	for _, m := range res.AdmittedMemories {
		for _, ep := range episodesOfMemory(m) {
			step0EpSet[ep] = true
		}
	}
	var step0Sessions []int
	for ep := range step0EpSet {
		step0Sessions = append(step0Sessions, ep)
	}
	sort.Ints(step0Sessions)

	var conjHitSessions []int
	isExhaustive := false
	if q := strings.TrimSpace(req.Query); q != "" {
		isExhaustive = isExhaustiveAggregationIntent(q)
		conjHitSessions, _ = s.findConjunctiveHitEpisodes(ctx, q, sourceToEp)
	}

	res.ConjunctiveCoverage = knowledge.BuildConjunctiveCoverageReceipt(knowledge.ConjunctiveCoverageInput{
		TotalSessions:                totalSessions,
		ConjunctiveHitSessions:       conjHitSessions,
		Step0Sessions:                step0Sessions,
		TotalActiveSlots:             activeFrontierCount,
		Step0DeliveredSlots:          len(res.AdmittedMemories),
		IsExhaustiveAggregationQuery: isExhaustive,
	})
	res.CoverageReceipt = knowledge.BuildCoverageReceipt(
		totalSessions,
		res.ConjunctiveCoverage.ConjunctiveHitCount,
		res.ConjunctiveCoverage.Step0CoveredHitCount,
		activeFrontierCount,
		len(res.AdmittedMemories),
		len(res.PreChangepointDocs),
	)
	return res, nil
}

func (s *Store) loadChronologicalEpisodes(ctx context.Context) (sourceToEp map[string]int, threadToEp map[string]int, total int, err error) {
	sourceToEp = map[string]int{}
	threadToEp = map[string]int{}
	rows, err := s.db.Query(ctx, `
		SELECT t.thread_id, t.source_id
		FROM sm_threads t
		WHERE t.scope=$1
		  AND EXISTS (SELECT 1 FROM pm_sources s WHERE s.scope=t.scope AND s.source_id=t.source_id AND NOT s.withdrawn)
		ORDER BY t.started_at ASC, t.thread_id ASC`, s.scope)
	if err != nil {
		return nil, nil, 0, err
	}
	defer rows.Close()
	ep := 0
	for rows.Next() {
		var tid, sid string
		if err := rows.Scan(&tid, &sid); err != nil {
			return nil, nil, 0, err
		}
		ep++
		threadToEp[tid] = ep
		if sid != "" {
			sourceToEp[sid] = ep
		}
	}
	return sourceToEp, threadToEp, ep, rows.Err()
}

var queryTermRe = regexp.MustCompile(`[A-Za-z0-9_-]{3,48}`)

var queryStopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "from": true, "that": true, "this": true,
	"what": true, "when": true, "where": true, "which": true, "who": true, "how": true, "why": true,
	"all": true, "every": true, "across": true, "each": true, "many": true, "total": true, "count": true,
	"summarize": true, "summary": true, "compare": true, "list": true, "show": true, "history": true,
	"session": true, "sessions": true, "memory": true, "memories": true, "are": true, "was": true,
	"were": true, "have": true, "has": true, "had": true, "does": true, "did": true, "measuring": true,
	"settings": true, "recorded": true, "about": true, "into": true, "over": true,
}

var cjkQueryStopReplacer = strings.NewReplacer(
	"汇总", " ", "统计", " ", "所有", " ", "全部", " ", "历次", " ", "每个", " ",
	"多少次", " ", "多少", " ", "会话", " ", "记录", " ", "对比", " ", "比较", " ",
	"列出", " ", "查看", " ", "查询", " ", "什么", " ", "哪些", " ", "怎么", " ",
	"的", " ", "与", " ", "和", " ", "及", " ", "在", " ", "中", " ", "了", " ",
)

func extractConjunctiveSearchTerms(rawQuery string) (tsQuery string, cjkTerms []string) {
	seen := map[string]bool{}
	var asciiTerms []string
	for _, m := range queryTermRe.FindAllString(strings.ToLower(rawQuery), 16) {
		m = strings.Trim(m, "_-")
		if len(m) < 3 || queryStopwords[m] || seen[m] {
			continue
		}
		seen[m] = true
		if strings.Contains(m, "-") {
			asciiTerms = append(asciiTerms, `"`+m+`"`)
		} else {
			asciiTerms = append(asciiTerms, m)
		}
		if len(asciiTerms) >= 5 {
			break
		}
	}

	cleanedCJK := cjkQueryStopReplacer.Replace(rawQuery)
	var cur []rune
	flushRun := func() {
		if len(cur) >= 2 {
			seg := string(cur)
			if len(cur) <= 4 {
				if !seen[seg] {
					seen[seg] = true
					cjkTerms = append(cjkTerms, seg)
				}
			} else {
				// Split longer CJK noun compounds into 2-char edge bigrams for conjunctive recall without full segmentation dictionary.
				head := string(cur[:2])
				tail := string(cur[len(cur)-2:])
				for _, sub := range []string{head, tail} {
					if !seen[sub] {
						seen[sub] = true
						cjkTerms = append(cjkTerms, sub)
					}
				}
			}
		}
		cur = cur[:0]
	}
	for _, r := range cleanedCJK {
		if unicode.Is(unicode.Han, r) {
			cur = append(cur, r)
		} else if len(cur) > 0 {
			flushRun()
		}
	}
	if len(cur) > 0 {
		flushRun()
	}
	if len(cjkTerms) > 4 {
		cjkTerms = cjkTerms[:4]
	}
	return strings.Join(asciiTerms, " "), cjkTerms
}

func (s *Store) findConjunctiveHitEpisodes(ctx context.Context, rawQuery string, sourceToEp map[string]int) ([]int, error) {
	tsQuery, cjkTerms := extractConjunctiveSearchTerms(rawQuery)
	if (tsQuery == "" && len(cjkTerms) == 0) || len(sourceToEp) == 0 {
		return nil, nil
	}

	hasReuse, err := s.pg.HasContentReuseSchema(ctx)
	if err != nil {
		return nil, err
	}
	projTbl := "pm_projections"
	if hasReuse {
		projTbl = "pm_projections_effective"
	}

	// Each session's M0 source satisfies the conjunctive query iff every extracted ASCII term AND every extracted CJK term
	// appears across that session's Visible_T projections!
	asciiMatchedSources := map[string]bool{}
	if tsQuery != "" {
		var asciiSQL string
		if hasReuse {
			asciiSQL = `
				WITH matched AS (
					SELECT p.source_id, p.projection_id
					FROM pm_projection_bodies pb
					JOIN pm_projections p ON p.scope=pb.scope AND p.body_sha256=pb.body_sha256
					WHERE pb.scope=$1
					  AND NOT p.is_meta
					  AND p.branch_state = 'active'
					  AND pb.body_tsv @@ websearch_to_tsquery('simple', $2)
					UNION ALL
					SELECT p.source_id, p.projection_id
					FROM pm_projections p
					WHERE p.scope=$1
					  AND p.body_sha256 IS NULL
					  AND NOT p.is_meta
					  AND p.branch_state = 'active'
					  AND p.body_tsv @@ websearch_to_tsquery('simple', $2)
				)
				SELECT DISTINCT source_id
				FROM matched
				WHERE pm_projection_reason($1, projection_id) IS NULL`
		} else {
			asciiSQL = `
				SELECT DISTINCT p.source_id
				FROM pm_projections p
				WHERE p.scope=$1
				  AND NOT p.is_meta
				  AND p.branch_state = 'active'
				  AND p.body_tsv @@ websearch_to_tsquery('simple', $2)
				  AND pm_projection_reason($1, p.projection_id) IS NULL`
		}
		rows, err := s.db.Query(ctx, asciiSQL, s.scope, tsQuery)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var sid string
			if err := rows.Scan(&sid); err != nil {
				rows.Close()
				return nil, err
			}
			asciiMatchedSources[sid] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	cjkMatchedSources := map[string]int{}
	for _, term := range cjkTerms {
		rows, err := s.db.Query(ctx, `
			SELECT DISTINCT p.source_id
			FROM `+projTbl+` p
			WHERE p.scope=$1
			  AND NOT p.is_meta
			  AND p.branch_state = 'active'
			  AND strpos(p.body, $2) > 0
			  AND pm_projection_reason($1, p.projection_id) IS NULL`,
			s.scope, term)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var sid string
			if err := rows.Scan(&sid); err != nil {
				rows.Close()
				return nil, err
			}
			cjkMatchedSources[sid]++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	epSet := map[int]bool{}
	for sid, ep := range sourceToEp {
		if ep <= 0 {
			continue
		}
		if tsQuery != "" && !asciiMatchedSources[sid] {
			continue
		}
		if len(cjkTerms) > 0 && cjkMatchedSources[sid] < len(cjkTerms) {
			continue
		}
		epSet[ep] = true
	}
	var out []int
	for ep := range epSet {
		out = append(out, ep)
	}
	sort.Ints(out)
	return out, nil
}

func isExhaustiveAggregationIntent(q string) bool {
	low := " " + strings.ToLower(strings.TrimSpace(q)) + " "
	for _, kw := range []string{
		" all ", " every ", " across ", " how many ", " count ", " total ", " timeline ",
		" summarize all ", " compare all ", " throughout ", "所有", "全部", "多少", "汇总", "统计", "历次", "每个",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

// CompactSupplements folds an active transitive supplements chain rooted at in.TargetDoc into a single
// frontier Layer-D memory via pgstore.CompactSupplementChain when MaxSupplements or MaxTotalBytes is exceeded,
// preserving the exact union of constituent M0 projections and external requires links with zero data rewrite below threshold.
func (s *Store) CompactSupplements(ctx context.Context, in CompactSupplementsInput) (CompactSupplementsResult, error) {
	targetDoc := strings.TrimSpace(in.TargetDoc)
	if targetDoc == "" {
		return CompactSupplementsResult{}, errors.New("target_doc is required")
	}
	targetAnchor, err := s.ParseOrResolveAnchor(ctx, targetDoc)
	if err != nil {
		return CompactSupplementsResult{}, err
	}
	rootMem, err := s.GetMemory(ctx, targetAnchor.Doc, targetAnchor.Revision, targetAnchor.EID)
	if err != nil {
		return CompactSupplementsResult{}, err
	}
	if !rootMem.Visible || rootMem.Status != "active" {
		return CompactSupplementsResult{}, ErrMemoryWithdrawn
	}

	maxSup := in.MaxSupplements
	if maxSup <= 0 {
		maxSup = 3
	}
	maxBytes := in.MaxTotalBytes

	// Gather active visible transitive supplements in deterministic order to build a non-fabricated union summary if needed.
	clusterMems, err := s.collectActiveSupplementCluster(ctx, targetAnchor)
	if err != nil {
		return CompactSupplementsResult{}, err
	}

	compactedBody := strings.TrimSpace(in.CompactedBody)
	var unionLabels []string
	seenLbl := map[string]bool{}
	for _, l := range rootMem.Labels {
		if !seenLbl[l] {
			seenLbl[l] = true
			unionLabels = append(unionLabels, l)
		}
	}
	var bodyParts []string
	bodyParts = append(bodyParts, strings.TrimSpace(rootMem.Body))
	for _, sm := range clusterMems {
		if sm.Doc == rootMem.Doc && sm.Revision == rootMem.Revision && sm.EID == rootMem.EID {
			continue
		}
		if txt := strings.TrimSpace(sm.Body); txt != "" {
			bodyParts = append(bodyParts, "- "+txt)
		}
		for _, l := range sm.Labels {
			if !seenLbl[l] {
				seenLbl[l] = true
				unionLabels = append(unionLabels, l)
			}
		}
	}
	if compactedBody == "" {
		compactedBody = strings.Join(bodyParts, "\n")
	}
	compactedDoc := strings.TrimSpace(in.CompactedDoc)
	if compactedDoc == "" {
		compactedDoc = NewID("mem-compact")
	}
	compactedTitle := strings.TrimSpace(in.CompactedTitle)
	if compactedTitle == "" {
		compactedTitle = rootMem.Title
	}

	pgRes, err := s.pg.CompactSupplementChain(ctx, s.scope, pgstore.SupplementChainCompaction{
		Target:         targetAnchor,
		CompactedDoc:   compactedDoc,
		CompactedEID:   "e1",
		CompactedBody:  compactedBody,
		MaxSupplements: maxSup,
		MaxTotalBytes:  maxBytes,
	})
	if err != nil {
		var we *pgstore.WithheldError
		if errors.As(err, &we) {
			return CompactSupplementsResult{}, ErrMemoryWithdrawn
		}
		return CompactSupplementsResult{}, err
	}
	if !pgRes.Compacted {
		return CompactSupplementsResult{
			Compacted:        false,
			FoldedAnchors:    pgRes.FoldedAnchors,
			UnionProjections: pgRes.UnionProjections,
		}, nil
	}

	_, err = s.db.Exec(ctx, `INSERT INTO sm_memory_meta (scope, doc, revision, eid, title, unit_type, importance, labels, origin, thread_id, workspace)
		VALUES ($1,$2,$3,'e1',$4,$5,$6,$7,'supplement_compaction',$8,$9)
		ON CONFLICT (scope, doc, revision, eid) DO UPDATE SET
			title=EXCLUDED.title, unit_type=EXCLUDED.unit_type, importance=EXCLUDED.importance,
			labels=EXCLUDED.labels, origin=EXCLUDED.origin,
			workspace=CASE WHEN EXCLUDED.workspace <> '' THEN EXCLUDED.workspace ELSE sm_memory_meta.workspace END`,
		s.scope, compactedDoc, pgRes.Revision, compactedTitle, rootMem.UnitType, rootMem.Importance, normalizeLabels(unionLabels), rootMem.ThreadID, rootMem.Workspace)
	if err != nil {
		return CompactSupplementsResult{}, err
	}
	created, err := s.GetMemory(ctx, compactedDoc, pgRes.Revision, "e1")
	if err != nil {
		return CompactSupplementsResult{}, err
	}
	return CompactSupplementsResult{
		Compacted:        true,
		Memory:           &created,
		CompactedAnchor:  pgRes.CompactedAnchor,
		FoldedAnchors:    pgRes.FoldedAnchors,
		UnionProjections: pgRes.UnionProjections,
	}, nil
}

func (s *Store) collectActiveSupplementCluster(ctx context.Context, target pgstore.Anchor) ([]Memory, error) {
	visited := map[pgstore.Anchor]bool{target: true}
	queue := []pgstore.Anchor{target}
	var out []Memory

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]

		m, err := s.GetMemory(ctx, cur.Doc, cur.Revision, cur.EID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if err == nil && m.Visible {
			out = append(out, m)
		}

		rows, err := s.db.Query(ctx, `
			SELECT l.doc_id, l.revision, l.src_eid
			FROM pm_links l
			JOIN pm_documents d ON d.scope=l.scope AND d.doc_id=l.doc_id AND d.head_revision=l.revision
			JOIN pm_entries e ON e.scope=l.scope AND e.doc_id=l.doc_id AND e.revision=l.revision AND e.eid=l.src_eid AND e.status='active'
			WHERE l.scope=$1 AND l.kind='supplements' AND l.dst_doc=$2 AND l.dst_eid=$3
			ORDER BY l.doc_id, l.revision, l.src_eid`,
			s.scope, cur.Doc, cur.EID)
		if err != nil {
			return nil, err
		}
		var next []pgstore.Anchor
		for rows.Next() {
			var a pgstore.Anchor
			if err := rows.Scan(&a.Doc, &a.Revision, &a.EID); err != nil {
				rows.Close()
				return nil, err
			}
			next = append(next, a)
		}
		rows.Close()
		for _, a := range next {
			if !visited[a] {
				visited[a] = true
				queue = append(queue, a)
			}
		}
	}
	return out, nil
}

// ReadFrontierDelivery resolves seed docs onto SMASH's O(1) active supersession frontier (ReadClosureFrontier).
func (s *Store) ReadFrontierDelivery(ctx context.Context, docs []string) (pgstore.Closure, error) {
	seeds := make([]pgstore.Anchor, 0, len(docs))
	for _, doc := range docs {
		a, err := s.ParseOrResolveAnchor(ctx, doc)
		if err != nil {
			return pgstore.Closure{}, err
		}
		seeds = append(seeds, a)
	}
	return s.pg.ReadClosureFrontier(ctx, s.scope, seeds, pgstore.DefaultBudgets())
}
