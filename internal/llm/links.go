package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/pi-dal/smashmem/internal/store"
)

type linkDraft struct {
	DstDoc string `json:"dst_doc"`
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
	score  int
}

var (
	kvSlotRe    = regexp.MustCompile(`([a-z0-9_.-]{2,40})\s*=\s*([a-z0-9_./:-]{1,40})`)
	techIdentRe = regexp.MustCompile(`[a-zA-Z0-9]+(?:[_-][a-zA-Z0-9]+)+`)
)

// SuggestLinks proposes typed SMASH edges (requires/corrects/supplements/related) as pending proposals in sm_proposals
// based strictly on explicit semantic and evolutionary evidence (never shared source/adapter labels like "pi"),
// while preserving Visible_T, closure independence, manual approval, write-guard integrity, and D->E->M0 backtrace.
func (svc *Service) SuggestLinks(ctx context.Context, doc string) ([]store.Proposal, error) {
	src, err := svc.store.GetMemory(ctx, doc, 0, "e1")
	if err != nil {
		return nil, err
	}
	if !src.Visible || src.Status != "active" {
		return nil, store.ErrMemoryWithdrawn
	}

	cfg := svc.configSnapshot()
	configured := isLLMConfigured(cfg)
	if configured {
		ok, err := svc.independent(ctx, src)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("link suggestions require an independent, verified memory")
		}
	} else {
		del, err := svc.store.ReadDelivery(ctx, []string{src.ID})
		if err != nil {
			return nil, err
		}
		if len(del.Withheld) > 0 {
			return nil, store.ErrMemoryWithdrawn
		}
	}

	candidates, err := svc.selectLinkCandidates(ctx, src)
	if err != nil {
		return nil, err
	}
	var others []store.Memory
	othersByDoc := map[string]store.Memory{}
	for _, c := range candidates {
		if c.Doc == src.Doc || !c.Visible || c.Status != "active" || strings.TrimSpace(c.Body) == "" {
			continue
		}
		if configured {
			ok, err := svc.independent(ctx, c)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
		} else {
			del, err := svc.store.ReadDelivery(ctx, []string{c.ID})
			if err != nil || len(del.Withheld) > 0 {
				continue
			}
		}
		others = append(others, c)
		othersByDoc[c.Doc] = c
	}
	if len(others) == 0 {
		return nil, nil
	}

	alreadyLinked, err := svc.loadExistingLinkPairs(ctx, src, others)
	if err != nil {
		return nil, err
	}

	mode := "offline-deterministic"
	var validated []linkDraft

	if configured {
		var sb strings.Builder
		fmt.Fprintf(&sb, "Source memory %s (%s): %s\n\nCandidate target memories:\n",
			src.Doc, sanitizeLocalPaths(src.Title, "", ""), sanitizeLocalPaths(src.Body, "", ""))
		for _, o := range others {
			fmt.Fprintf(&sb, "- %s (%s): %s\n",
				o.Doc, sanitizeLocalPaths(o.Title, "", ""), sanitizeLocalPaths(o.Body, "", ""))
		}
		sys := `Identify up to 3 valid SMASH typed links from the source memory to candidate target memories based strictly on explicit semantic dependencies, prerequisites, boundary qualifiers, or evolutionary overrides. Never propose links merely from shared tags/labels. Allowed kinds: requires, corrects, supplements, related. Return ONLY JSON array: [{"dst_doc":"...","kind":"...","reason":"..."}].`
		out, chatErr := svc.chatForTask(ctx, cfg, "links", doc, sys, sb.String())
		if errors.Is(chatErr, ErrLLMBudgetExceeded) {
			_ = svc.store.RecordJob(ctx, store.Job{
				Kind:      "llm_links",
				Status:    "skipped",
				Target:    doc,
				Summary:   "deferred: " + chatErr.Error(),
				ErrorText: "budget_exceeded",
			})
			return nil, chatErr
		}
		if chatErr == nil {
			var rawDrafts []linkDraft
			if json.Unmarshal([]byte(extractJSONBlock(out)), &rawDrafts) == nil {
				mode = "hybrid-llm"
				validated = svc.validateLinkDrafts(ctx, src, rawDrafts, othersByDoc, alreadyLinked)
			} else {
				mode = "fallback-deterministic"
				validated = svc.inferSemanticEvolutionaryLinks(ctx, src, others, alreadyLinked)
			}
		} else {
			mode = "fallback-deterministic"
			validated = svc.inferSemanticEvolutionaryLinks(ctx, src, others, alreadyLinked)
		}
	} else {
		validated = svc.inferSemanticEvolutionaryLinks(ctx, src, others, alreadyLinked)
	}

	var created []store.Proposal
	for _, d := range validated {
		p, addErr := svc.store.AddProposal(ctx, store.Proposal{
			Kind:     "link",
			Title:    fmt.Sprintf("%s --%s--> %s", src.Doc, d.Kind, d.DstDoc),
			Body:     d.Reason,
			LinkSrc:  src.Doc,
			LinkKind: d.Kind,
			LinkDst:  d.DstDoc,
		})
		if addErr == nil {
			created = append(created, p)
		}
	}
	_ = svc.store.RecordJob(ctx, store.Job{
		Kind:    "llm_links",
		Status:  "done",
		Target:  doc,
		Summary: fmt.Sprintf("proposals=%d mode=%s", len(created), mode),
	})
	return created, nil
}

func (svc *Service) loadExistingLinkPairs(ctx context.Context, src store.Memory, others []store.Memory) (map[string]bool, error) {
	seen := map[string]bool{}
	for _, l := range src.Links {
		seen[l.Dst.Doc+"|"+l.Kind] = true
		seen[l.Dst.Doc+"|*"] = true
	}
	for _, o := range others {
		for _, l := range o.Links {
			if l.Dst.Doc == src.Doc && l.Kind == pgstore.Related {
				seen[o.Doc+"|"+pgstore.Related] = true
			}
		}
	}
	pending, err := svc.store.ListProposals(ctx, "pending", 100)
	if err != nil {
		return nil, err
	}
	for _, p := range pending {
		if p.Kind == "link" && p.LinkSrc == src.Doc {
			seen[p.LinkDst+"|"+p.LinkKind] = true
			seen[p.LinkDst+"|*"] = true
		}
	}
	return seen, nil
}

func (svc *Service) wouldCreateClosureCycle(ctx context.Context, srcDoc, kind, dstDoc string) bool {
	// In SMASH ReadClosure:
	// - src --requires--> dst expands src => dst (cycle iff dst's closure already reaches src).
	// - src --corrects/supplements/supersedes--> dst expands dst => src (cycle iff src's closure already reaches dst).
	checkSeed, forbiddenNode := "", ""
	switch kind {
	case pgstore.Requires:
		checkSeed, forbiddenNode = dstDoc, srcDoc
	case pgstore.Corrects, pgstore.Supplements, pgstore.Supersedes:
		checkSeed, forbiddenNode = srcDoc, dstDoc
	default:
		return false
	}
	del, err := svc.store.ReadDelivery(ctx, []string{checkSeed})
	if err != nil || len(del.Withheld) > 0 {
		return true
	}
	for _, n := range del.Closure.Nodes {
		if n.Anchor.Doc == forbiddenNode {
			return true
		}
	}
	return false
}

func (svc *Service) validateLinkDrafts(
	ctx context.Context,
	src store.Memory,
	raw []linkDraft,
	othersByDoc map[string]store.Memory,
	alreadyLinked map[string]bool,
) []linkDraft {
	srcText := linkEvidenceText(src)
	srcToks := tokenSet(contentTokens(srcText))
	srcIdents := extractTechnicalIdents(srcText)
	srcWS := svc.resolveMemoryWorkspace(ctx, src)

	var out []linkDraft
	seenInBatch := map[string]bool{}

	for _, d := range raw {
		dstDoc := strings.TrimSpace(d.DstDoc)
		kind := strings.ToLower(strings.TrimSpace(d.Kind))
		reason := sanitizeLocalPaths(d.Reason, "", "")
		if dstDoc == "" || dstDoc == src.Doc || reason == "" {
			continue
		}
		switch kind {
		case pgstore.Requires, pgstore.Corrects, pgstore.Supplements, pgstore.Related:
		default:
			continue
		}
		if strings.Contains(strings.ToLower(reason), "shared label") {
			continue
		}
		dst, ok := othersByDoc[dstDoc]
		if !ok {
			continue
		}
		if workspacesConflict(srcWS, svc.resolveMemoryWorkspace(ctx, dst)) {
			continue
		}
		if alreadyLinked[dstDoc+"|*"] || alreadyLinked[dstDoc+"|"+kind] || seenInBatch[dstDoc] {
			continue
		}
		if svc.wouldCreateClosureCycle(ctx, src.Doc, kind, dstDoc) {
			continue
		}

		// Semantic grounding gate: src and dst must share technical identifiers, explicit doc citation, or >=2 content tokens.
		dstText := linkEvidenceText(dst)
		dstToks := tokenSet(contentTokens(dstText))
		dstIdents := extractTechnicalIdents(dstText)
		explicitCite := strings.Contains(srcText, dst.Doc) || strings.Contains(dstText, src.Doc)
		if !explicitCite && setOverlapCount(srcIdents, dstIdents) == 0 && setOverlapCount(srcToks, dstToks) < 2 {
			continue
		}

		seenInBatch[dstDoc] = true
		out = append(out, linkDraft{
			DstDoc: dstDoc,
			Kind:   kind,
			Reason: reason,
		})
		if len(out) >= 3 {
			break
		}
	}
	return out
}

func (svc *Service) inferSemanticEvolutionaryLinks(
	ctx context.Context,
	src store.Memory,
	others []store.Memory,
	alreadyLinked map[string]bool,
) []linkDraft {
	// Build corpus document frequency across src + others to identify high-specificity domain tokens.
	docFreq := map[string]int{}
	srcText := linkEvidenceText(src)
	srcLow := strings.ToLower(srcText)
	srcToks := tokenSet(contentTokens(srcText))
	for tok := range srcToks {
		docFreq[tok]++
	}
	otherToks := make([]map[string]bool, len(others))
	for i, o := range others {
		ot := tokenSet(contentTokens(linkEvidenceText(o)))
		otherToks[i] = ot
		for tok := range ot {
			docFreq[tok]++
		}
	}

	srcIdents := extractTechnicalIdents(srcText)
	srcKV := extractKVSlots(srcLow)
	srcSources := sourceSetOf(src)

	var candidates []linkDraft
	for i, dst := range others {
		if alreadyLinked[dst.Doc+"|*"] {
			continue
		}
		dstText := linkEvidenceText(dst)
		dstLow := strings.ToLower(dstText)
		dstToks := otherToks[i]
		dstIdents := extractTechnicalIdents(dstText)
		dstKV := extractKVSlots(dstLow)

		sharedIdents := intersectSorted(srcIdents, dstIdents)
		sharedContent := intersectSpecificTokens(srcToks, dstToks, docFreq, len(others)+1)
		explicitCite := strings.Contains(srcText, dst.Doc)

		// Without explicit doc reference, shared technical identifiers, or >=2 specific domain tokens, do not link.
		if !explicitCite && len(sharedIdents) == 0 && len(sharedContent) < 2 {
			continue
		}

		sameLineage := (src.ThreadID != "" && src.ThreadID == dst.ThreadID) || hasSourceOverlap(srcSources, sourceSetOf(dst))
		srcNotOlder := !src.CreatedAt.Before(dst.CreatedAt)

		// Evaluate all three typed relation hypotheses and choose the strongest grounded evidence (Bayes max-score).
		var best linkDraft
		tryPick := func(kind, reason string, score int) {
			if score > best.score && !svc.wouldCreateClosureCycle(ctx, src.Doc, kind, dst.Doc) {
				best = linkDraft{DstDoc: dst.Doc, Kind: kind, Reason: reason, score: score}
			}
		}
		if k, r, sc := evaluateCorrectsEvidence(srcLow, dstLow, srcKV, dstKV, sharedIdents, sharedContent, srcNotOlder, sameLineage); sc > 0 {
			tryPick(k, r, sc)
		}
		if k, r, sc := evaluateRequiresEvidence(srcText, srcLow, dst, dstLow, srcKV, dstKV, sharedIdents, sharedContent); sc > 0 {
			tryPick(k, r, sc)
		}
		if k, r, sc := evaluateSupplementsEvidence(srcLow, dst, sharedIdents, sharedContent, srcNotOlder, sameLineage); sc > 0 {
			tryPick(k, r, sc)
		}
		if best.score > 0 {
			candidates = append(candidates, best)
			continue
		}

		// 4. Strong multi-entity semantic + execution-lineage association (`related`), never from labels:
		if len(sharedIdents) >= 2 && len(sharedContent) >= 3 && (sameLineage || jaccardSimilarity(srcToks, dstToks) >= 0.35) {
			if !alreadyLinked[dst.Doc+"|"+pgstore.Related] {
				candidates = append(candidates, linkDraft{
					DstDoc: dst.Doc,
					Kind:   pgstore.Related,
					Reason: fmt.Sprintf("semantic entity co-reference (%s)", strings.Join(limitStrings(sharedIdents, 3), ", ")),
					score:  30 + len(sharedIdents)*5,
				})
			}
		}
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].score > candidates[j].score
	})
	if len(candidates) > 3 {
		candidates = candidates[:3]
	}
	return candidates
}

func evaluateCorrectsEvidence(
	srcLow, dstLow string,
	srcKV, dstKV map[string]string,
	sharedIdents, sharedContent []string,
	srcNotOlder, sameLineage bool,
) (string, string, int) {
	if !srcNotOlder {
		return "", "", 0
	}
	overrideCues := []string{
		"instead of ", "replaces ", "replaced ", "deprecated", "override", "changed from ",
		"rather than ", "do not use ", "fixed from ", "supersedes ", "不再", "改为", "改成", "替代", "取代", "废弃",
	}
	hasOverrideCue := containsAnyCue(srcLow, overrideCues)

	// Check explicit key=oldVal -> key=newVal transition or negated value from dst cited inside an override clause.
	var changedSlots []string
	agreedSlots := 0
	for k, oldVal := range dstKV {
		if newVal, ok := srcKV[k]; ok {
			if newVal != oldVal {
				changedSlots = append(changedSlots, fmt.Sprintf("%s: %s -> %s", k, oldVal, newVal))
			} else {
				agreedSlots++
			}
		} else if hasOverrideCue && clauseContainsLiteral(srcLow, overrideCues, k+"="+oldVal) {
			changedSlots = append(changedSlots, fmt.Sprintf("%s=%s overridden", k, oldVal))
		}
	}
	if len(changedSlots) > 0 && (hasOverrideCue || len(sharedIdents) >= 1) {
		anchors := sharedIdents
		if len(anchors) == 0 {
			anchors = sharedContent
		}
		score := 95 + len(changedSlots)*10
		if sameLineage {
			score += 8
		}
		return pgstore.Corrects, fmt.Sprintf("evolutionary parameter override on %s (%s)",
			strings.Join(limitStrings(anchors, 2), ", "), strings.Join(limitStrings(changedSlots, 2), "; ")), score
	}
	if agreedSlots > 0 {
		return "", "", 0
	}

	// Explicit override language citing >=2 shared domain symbols / technical identifiers from dst.
	if hasOverrideCue && (len(sharedIdents) >= 2 || (len(sharedIdents) >= 1 && len(sharedContent) >= 2)) {
		// Make sure the override clause actually references dst's specific concept rather than an unrelated clause.
		if clauseMentionsAny(srcLow, []string{"instead of", "rather than", "replaces", "changed from", "override", "不再", "替代", "改为"}, dstLow) {
			score := 85 + len(sharedIdents)*5
			if sameLineage {
				score += 6
			}
			return pgstore.Corrects, fmt.Sprintf("explicit evolutionary correction on %s",
				strings.Join(limitStrings(append(sharedIdents, sharedContent...), 3), ", ")), score
		}
	}
	return "", "", 0
}

func evaluateRequiresEvidence(
	srcText, srcLow string,
	dst store.Memory,
	dstLow string,
	srcKV, dstKV map[string]string,
	sharedIdents, sharedContent []string,
) (string, string, int) {
	if strings.Contains(srcText, dst.Doc) {
		return pgstore.Requires, fmt.Sprintf("explicitly cites prerequisite memory %s", dst.Doc), 100
	}

	hasReqCue := containsAnyCue(srcLow, []string{
		"requires ", "require ", "prerequisite", "depends on ", "before running", "before snapshot",
		"must verify ", "after verifying ", "first verify", "依赖", "前提", "必须先",
	})
	if !hasReqCue {
		return "", "", 0
	}

	// Verify that dst defines the invariant / precondition (e.g. matching key=val invariant or prerequisite identifier in src's requires clause).
	var matchedInvariants []string
	for k, v := range dstKV {
		kv := k + "=" + v
		if srcKV[k] == v || strings.Contains(srcLow, kv) {
			matchedInvariants = append(matchedInvariants, kv)
		}
	}
	if len(matchedInvariants) > 0 && (len(sharedIdents) >= 1 || len(sharedContent) >= 2) {
		return pgstore.Requires, fmt.Sprintf("requires invariant %s defined in %s",
			strings.Join(limitStrings(matchedInvariants, 2), ", "), dst.Doc), 90 + len(matchedInvariants)*6
	}

	if (dst.UnitType == "decision" || strings.Contains(dstLow, "invariant") || strings.Contains(dstLow, "must ")) &&
		(len(sharedIdents) >= 2 || (len(sharedIdents) >= 1 && len(sharedContent) >= 3)) &&
		clauseMentionsAny(srcLow, []string{"requires", "prerequisite", "depends on", "verifying", "依赖", "前提"}, dstLow) {
		return pgstore.Requires, fmt.Sprintf("depends on prerequisite invariant (%s)",
			strings.Join(limitStrings(append(sharedIdents, sharedContent...), 3), ", ")), 80 + len(sharedIdents)*4
	}
	return "", "", 0
}

func linkEvidenceText(m store.Memory) string {
	return localReportURL.ReplaceAllString(m.Title+"\n"+m.Body, "")
}

func evaluateSupplementsEvidence(
	srcLow string,
	dst store.Memory,
	sharedIdents, sharedContent []string,
	srcNotOlder, sameLineage bool,
) (string, string, int) {
	if !srcNotOlder {
		return "", "", 0
	}
	hasQualCue := containsAnyCue(srcLow, []string{
		"conditions:", "omissions:", "when ", "unless ", "except ", "only if ", "only when ",
		"in addition", "qualifier", "当", "除非", "例外", "补充",
	})
	if !hasQualCue {
		return "", "", 0
	}
	if len(sharedIdents) >= 1 && len(sharedContent) >= 2 {
		score := 65 + len(sharedIdents)*5 + len(sharedContent)*2
		if sameLineage {
			score += 6
		}
		if dst.UnitType == "decision" || dst.UnitType == "fact" {
			score += 4
		}
		return pgstore.Supplements, fmt.Sprintf("adds boundary qualifier on %s",
			strings.Join(limitStrings(append(sharedIdents, sharedContent...), 3), ", ")), score
	}
	return "", "", 0
}

func extractTechnicalIdents(text string) map[string]bool {
	out := map[string]bool{}
	for _, m := range techIdentRe.FindAllString(strings.ToLower(text), -1) {
		m = strings.Trim(m, "_-")
		if len(m) >= 4 && m != "session-distill" {
			out[m] = true
		}
	}
	for _, kv := range kvSlotRe.FindAllStringSubmatch(strings.ToLower(text), -1) {
		if len(kv) >= 2 && len(kv[1]) >= 3 {
			out[kv[1]] = true
		}
	}
	return out
}

func extractKVSlots(lowText string) map[string]string {
	out := map[string]string{}
	for _, m := range kvSlotRe.FindAllStringSubmatch(lowText, -1) {
		if len(m) == 3 {
			out[m[1]] = strings.Trim(m[2], ".,;)")
		}
	}
	return out
}

func intersectSorted(a, b map[string]bool) []string {
	var out []string
	for k := range a {
		if b[k] {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func intersectSpecificTokens(a, b map[string]bool, df map[string]int, totalDocs int) []string {
	var out []string
	maxDF := max(2, (totalDocs*3)/4)
	for k := range a {
		if !b[k] || len(k) < 3 {
			continue
		}
		if totalDocs <= 3 || df[k] <= maxDF || strings.ContainsAny(k, "_-0123456789") {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func sourceSetOf(m store.Memory) map[string]bool {
	s := map[string]bool{}
	for _, src := range m.ProjectionSources {
		if src != "" {
			s[src] = true
		}
	}
	return s
}

func hasSourceOverlap(a, b map[string]bool) bool {
	for k := range a {
		if b[k] {
			return true
		}
	}
	return false
}

func containsAnyCue(low string, cues []string) bool {
	for _, c := range cues {
		if strings.Contains(low, c) {
			return true
		}
	}
	return false
}

func clauseContainsLiteral(srcLow string, cues []string, literal string) bool {
	for _, cue := range cues {
		idx := strings.Index(srcLow, cue)
		if idx < 0 {
			continue
		}
		window := srcLow[idx:]
		if sep := strings.IndexAny(window, ";\n。；"); sep > 0 {
			window = window[:sep]
		} else if len(window) > 96 {
			window = window[:96]
		}
		if strings.Contains(window, literal) {
			return true
		}
	}
	return false
}

func clauseMentionsAny(srcLow string, cues []string, dstLow string) bool {
	dstSet := tokenSet(contentTokens(dstLow))
	for _, cue := range cues {
		idx := strings.Index(srcLow, cue)
		if idx < 0 {
			continue
		}
		// Inspect the local clause around the cue (up to next semicolon/newline or 96 bytes) so an override
		// clause ("Instead of timeout=10s...") only matches targets mentioned in that clause.
		window := srcLow[idx:]
		if sep := strings.IndexAny(window, ";\n。；"); sep > 0 {
			window = window[:sep]
		} else if len(window) > 96 {
			window = window[:96]
		}
		for _, tok := range contentTokens(window) {
			if tok != strings.TrimSpace(cue) && dstSet[tok] && len(tok) >= 4 {
				return true
			}
		}
	}
	return false
}

func limitStrings(ss []string, n int) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range ss {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
		if len(out) >= n {
			break
		}
	}
	return out
}

var ftsLexemeRe = regexp.MustCompile(`[a-z0-9]{3,32}`)

// buildLinkFTSQuery builds a safe PostgreSQL 'simple' OR tsquery from the source memory's
// highest-signal technical identifiers and distinctive alphanumeric terms.
func buildLinkFTSQuery(src store.Memory) string {
	srcText := linkEvidenceText(src)
	seen := map[string]bool{}
	var terms []string
	add := func(tok string) {
		tok = strings.ToLower(strings.TrimSpace(tok))
		if len(tok) < 3 || len(tok) > 32 || commonStopwords[tok] || seen[tok] {
			return
		}
		seen[tok] = true
		terms = append(terms, tok)
	}

	// 1. Prioritize components of technical identifiers (e.g. wal_archiving, inventory-db).
	idents := extractTechnicalIdents(srcText)
	identList := make([]string, 0, len(idents))
	for id := range idents {
		identList = append(identList, id)
	}
	sort.Slice(identList, func(i, j int) bool {
		if len(identList[i]) != len(identList[j]) {
			return len(identList[i]) > len(identList[j])
		}
		return identList[i] < identList[j]
	})
	for _, id := range identList {
		for _, part := range ftsLexemeRe.FindAllString(strings.ToLower(id), -1) {
			add(part)
			if len(terms) >= 8 {
				break
			}
		}
		if len(terms) >= 8 {
			break
		}
	}

	// 2. Fill remaining slots (up to 12) with longest distinctive alphanumeric tokens.
	var extra []string
	extraSeen := map[string]bool{}
	for _, tok := range ftsLexemeRe.FindAllString(strings.ToLower(srcText), -1) {
		if len(tok) < 4 || commonStopwords[tok] || seen[tok] || extraSeen[tok] {
			continue
		}
		extraSeen[tok] = true
		extra = append(extra, tok)
	}
	sort.Slice(extra, func(i, j int) bool {
		if len(extra[i]) != len(extra[j]) {
			return len(extra[i]) > len(extra[j])
		}
		return extra[i] < extra[j]
	})
	for _, tok := range extra {
		if len(terms) >= 12 {
			break
		}
		add(tok)
	}
	if len(terms) == 0 {
		return ""
	}
	return strings.Join(terms, " | ")
}

func workspacesConflict(a, b string) bool {
	na := store.NormalizeWorkspacePath(a)
	nb := store.NormalizeWorkspacePath(b)
	if na == "" || nb == "" {
		return false
	}
	return !store.MatchesWorkspace(na, nb) && !store.MatchesWorkspace(nb, na)
}

func (svc *Service) resolveMemoryWorkspace(ctx context.Context, src store.Memory) string {
	if ws := store.NormalizeWorkspacePath(src.Workspace); ws != "" {
		return ws
	}
	if src.ThreadID != "" {
		var ws string
		if err := svc.store.DB().QueryRow(ctx,
			`SELECT workspace FROM sm_threads WHERE scope=$1 AND thread_id=$2 AND workspace <> '' LIMIT 1`,
			svc.store.Scope(), src.ThreadID).Scan(&ws); err == nil && strings.TrimSpace(ws) != "" {
			return store.NormalizeWorkspacePath(ws)
		}
	}
	var ws string
	_ = svc.store.DB().QueryRow(ctx, `
		SELECT t.workspace
		FROM pm_entry_manifest em
		JOIN pm_projections p ON p.scope=em.scope AND p.projection_id=em.projection_id
		JOIN sm_threads t ON t.scope=p.scope AND t.source_id=p.source_id
		WHERE em.scope=$1 AND em.doc_id=$2 AND em.revision=$3 AND em.eid=$4 AND t.workspace <> ''
		LIMIT 1`, svc.store.Scope(), src.Doc, src.Revision, src.EID).Scan(&ws)
	return store.NormalizeWorkspacePath(ws)
}

// selectLinkCandidates combines three complementary pools — GIN full-text OR search across full history,
// same-workspace project neighbors, and recent global fallback — enforcing workspace isolation whenever
// the source memory is bound to a workspace, then re-ranking locally by technical identifier and
// bilingual (ASCII + CJK bigram) token overlap.
func (svc *Service) selectLinkCandidates(ctx context.Context, src store.Memory) ([]store.Memory, error) {
	const (
		ftsLimit       = 35
		workspaceLimit = 25
		recentLimit    = 20
		maxCandidates  = 36
	)

	srcWS := svc.resolveMemoryWorkspace(ctx, src)
	byDoc := map[string]store.Memory{}
	ftsHits := map[string]bool{}
	wsHits := map[string]bool{}

	addDoc := func(docID string, markFTS, markWS bool) {
		if docID == "" || docID == src.Doc {
			return
		}
		if markFTS {
			ftsHits[docID] = true
		}
		if markWS {
			wsHits[docID] = true
		}
		if _, exists := byDoc[docID]; exists {
			return
		}
		m, err := svc.store.GetMemory(ctx, docID, 0, "e1")
		if err != nil || !m.Visible || m.Status != "active" || strings.TrimSpace(m.Body) == "" {
			return
		}
		if workspacesConflict(srcWS, svc.resolveMemoryWorkspace(ctx, m)) {
			return
		}
		byDoc[docID] = m
	}

	// Pool 1: Cross-time GIN FTS OR query over pm_entries.body_tsv.
	if tsq := buildLinkFTSQuery(src); tsq != "" {
		rows, err := svc.store.DB().Query(ctx, `
			SELECT d.doc_id
			FROM pm_documents d
			JOIN pm_entries e ON e.scope=d.scope AND e.doc_id=d.doc_id AND e.revision=d.head_revision
			WHERE d.scope=$1
			  AND d.doc_id <> $2
			  AND e.status='active'
			  AND e.body_tsv @@ to_tsquery('simple', $3)
			  AND pm_entry_reason($1, e.doc_id, e.revision, e.eid) IS NULL
			ORDER BY ts_rank_cd(e.body_tsv, to_tsquery('simple', $3)) DESC, d.doc_id DESC
			LIMIT $4`, svc.store.Scope(), src.Doc, tsq, ftsLimit)
		if err == nil {
			var docIDs []string
			for rows.Next() {
				var id string
				if rows.Scan(&id) == nil {
					docIDs = append(docIDs, id)
				}
			}
			rows.Close()
			for _, id := range docIDs {
				addDoc(id, true, false)
			}
		}
	}

	// Pool 2: Same-workspace neighbors (captures CJK/project-scoped history even without shared ASCII FTS lexemes).
	if srcWS != "" {
		rows, err := svc.store.DB().Query(ctx, `
			SELECT d.doc_id
			FROM pm_documents d
			JOIN pm_entries e ON e.scope=d.scope AND e.doc_id=d.doc_id AND e.revision=d.head_revision
			JOIN sm_memory_meta mm ON mm.scope=e.scope AND mm.doc=e.doc_id AND mm.revision=e.revision AND mm.eid=e.eid
			JOIN sm_threads t ON t.scope=mm.scope AND t.thread_id=mm.thread_id
			WHERE d.scope=$1
			  AND d.doc_id <> $2
			  AND e.status='active'
			  AND t.workspace=$3
			  AND pm_entry_reason($1, e.doc_id, e.revision, e.eid) IS NULL
			ORDER BY mm.created_at DESC, d.doc_id DESC
			LIMIT $4`, svc.store.Scope(), src.Doc, srcWS, workspaceLimit)
		if err == nil {
			var docIDs []string
			for rows.Next() {
				var id string
				if rows.Scan(&id) == nil {
					docIDs = append(docIDs, id)
				}
			}
			rows.Close()
			for _, id := range docIDs {
				addDoc(id, false, true)
			}
		}
	}

	// Pool 3: Recent fallback (workspace-isolated when srcWS is set).
	recent, err := svc.store.ListMemoriesWithOpts(ctx, store.ListMemoriesOptions{
		Workspace:     srcWS,
		AllWorkspaces: srcWS == "",
		Limit:         recentLimit,
	})
	if err != nil {
		if len(byDoc) == 0 {
			return nil, err
		}
	} else {
		for _, m := range recent {
			if m.Doc == "" || m.Doc == src.Doc || !m.Visible || m.Status != "active" || strings.TrimSpace(m.Body) == "" {
				continue
			}
			if workspacesConflict(srcWS, svc.resolveMemoryWorkspace(ctx, m)) {
				continue
			}
			if _, exists := byDoc[m.Doc]; !exists {
				byDoc[m.Doc] = m
			}
		}
	}

	if len(byDoc) == 0 {
		return nil, nil
	}

	// Re-rank merged candidates locally by technical identifier + bilingual token overlap.
	srcText := linkEvidenceText(src)
	srcToks := tokenSet(contentTokens(srcText))
	srcIdents := extractTechnicalIdents(srcText)

	type scoredCand struct {
		mem   store.Memory
		score int
	}
	scored := make([]scoredCand, 0, len(byDoc))
	for _, m := range byDoc {
		dstText := linkEvidenceText(m)
		sc := setOverlapCount(srcIdents, extractTechnicalIdents(dstText))*6 +
			setOverlapCount(srcToks, tokenSet(contentTokens(dstText)))*2
		if wsHits[m.Doc] {
			sc += 3
		}
		if ftsHits[m.Doc] {
			sc += 2
		}
		scored = append(scored, scoredCand{mem: m, score: sc})
	}
	sort.Slice(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		if !scored[i].mem.CreatedAt.Equal(scored[j].mem.CreatedAt) {
			return scored[i].mem.CreatedAt.After(scored[j].mem.CreatedAt)
		}
		return scored[i].mem.Doc > scored[j].mem.Doc
	})
	if len(scored) > maxCandidates {
		scored = scored[:maxCandidates]
	}
	out := make([]store.Memory, 0, len(scored))
	for _, sc := range scored {
		out = append(out, sc.mem)
	}
	return out, nil
}
