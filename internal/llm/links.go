package llm

import (
	"context"
	"encoding/json"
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

	candidates, err := svc.store.ListMemories(ctx, "", "", "", 60)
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
		out, chatErr := svc.chatWithConfig(ctx, cfg, sys, sb.String())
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
		if alreadyLinked[dstDoc+"|"+kind] || seenInBatch[dstDoc] {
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
