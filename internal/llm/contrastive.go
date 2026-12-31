package llm

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/buildsense-ai/pledge-mem/core/knowledge"
	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/pi-dal/smashmem/internal/store"
)

type pairedToolExec struct {
	callArt  pgstore.HGArtifact
	retStep  distillStep
	toolName string
}

// tryBuildContrastiveProposals extracts $0 rewound-branch contrasts via ThreadRewoundContrasts
// and inspects Layer-E FnEdges for authentic failed -> succeeded tool pairs on the same
// tool/operation (excluding control-plane meta and inactive steps).
func (svc *Service) tryBuildContrastiveProposals(
	ctx context.Context,
	t store.Thread,
	arts []pgstore.HGArtifact,
	allSteps []distillStep,
	projMeta map[string]store.ProjectionMeta,
	excludedProjs map[string]bool,
	existing *[]memoryFingerprint,
) ([]validatedProposal, error) {
	artByID := make(map[string]pgstore.HGArtifact, len(arts))
	for _, a := range arts {
		artByID[a.ID] = a
	}

	var out []validatedProposal
	out = append(out, svc.tryBuildRewoundBranchContrastProposals(ctx, t, artByID, projMeta, excludedProjs, existing)...)

	// Guard against multi-GB / multi-minute in-memory ContrastBacktrace traversals on mega-sessions (>2000 artifacts);
	// LLM distillation still extracts grounded memories from selectDistillEvidence over the full session.
	if len(arts) > 2000 {
		return out, nil
	}

	fnEdges, err := svc.store.ThreadFnEdges(ctx, t.SessionID)
	if err != nil || len(fnEdges) < 2 {
		return out, nil
	}

	stepByArtID := make(map[string]distillStep, len(allSteps))
	for _, ds := range allSteps {
		stepByArtID[ds.artifact.ID] = ds
	}

	var failedCalls []pairedToolExec
	var succeededCalls []pairedToolExec

	for _, fe := range fnEdges {
		callArt, ok1 := artByID[fe.CallID]
		retStep, ok2 := stepByArtID[fe.ReturnID]
		if !ok1 || !ok2 || !retStep.isToolOutcome {
			continue
		}
		toolName := extractCallToolName(callArt.Body)
		if toolName == "" {
			continue
		}
		exec := pairedToolExec{
			callArt:  callArt,
			retStep:  retStep,
			toolName: toolName,
		}
		if retStep.isToolFailed {
			failedCalls = append(failedCalls, exec)
		} else if retStep.isToolSucceeded {
			succeededCalls = append(succeededCalls, exec)
		}
	}

	// Authentic applicability check: require both an explicit failed execution AND an explicit succeeded execution!
	if len(failedCalls) == 0 || len(succeededCalls) == 0 {
		return out, nil
	}

	type matchedPair struct {
		fail pairedToolExec
		ok   pairedToolExec
	}
	var pairs []matchedPair
	// Match canonical tool arguments, not shared words (e.g. region or
	// executable). A retry must start after the failed result was known.
	used := make(map[string]bool)
	for _, oc := range succeededCalls {
		for fi := len(failedCalls) - 1; fi >= 0; fi-- {
			fc := failedCalls[fi]
			if used[fc.callArt.ID] || fc.retStep.artifact.Step >= oc.callArt.Step || oc.callArt.Body != fc.callArt.Body {
				continue
			}
			used[fc.callArt.ID] = true
			pairs = append(pairs, matchedPair{fail: fc, ok: oc})
			break
		}
	}
	if len(pairs) == 0 {
		return out, nil
	}
	// Bound ContrastBacktrace work on mega-sessions (10k+ turns): prefer newest pairs across distinct tools
	// so repeated retries of the same tool never stall distillation for minutes.
	const (
		maxContrastPairsToCheck = 6
		maxToolContrastDrafts   = 3
	)
	if len(pairs) > maxContrastPairsToCheck {
		selectedPairs := make([]matchedPair, 0, maxContrastPairsToCheck)
		seenTool := map[string]bool{}
		// First pass (newest-first): one newest pair per distinct tool.
		for i := len(pairs) - 1; i >= 0 && len(selectedPairs) < maxContrastPairsToCheck; i-- {
			tn := pairs[i].ok.toolName
			if !seenTool[tn] {
				seenTool[tn] = true
				selectedPairs = append(selectedPairs, pairs[i])
			}
		}
		// Second pass (newest-first): fill remaining slots with newest pairs.
		for i := len(pairs) - 1; i >= 0 && len(selectedPairs) < maxContrastPairsToCheck; i-- {
			already := false
			for _, sp := range selectedPairs {
				if sp.ok.callArt.ID == pairs[i].ok.callArt.ID {
					already = true
					break
				}
			}
			if !already {
				selectedPairs = append(selectedPairs, pairs[i])
			}
		}
		pairs = selectedPairs
	}

	dayDate := t.UpdatedAt.UTC().Format("2006-01-02")
	if t.UpdatedAt.IsZero() || len(dayDate) != 10 {
		dayDate = time.Now().UTC().Format("2006-01-02")
	}
	dk := knowledge.DayKey{
		Scope: knowledge.Scope{
			PrincipalID:    "smashmem",
			AgentSubjectID: toOpaqueKnowledgeID(t.SourceKind, 32),
			MemoryScopeID:  toOpaqueKnowledgeID(svc.store.Scope(), 48),
		},
		Date:     dayDate,
		Timezone: "UTC",
	}
	sessOpaque := toOpaqueKnowledgeID(t.SessionID, 64)

	toolDraftsAdded := 0
	for _, pair := range pairs {
		if toolDraftsAdded >= maxToolContrastDrafts || ctx.Err() != nil {
			break
		}
		btCtx, btCancel := context.WithTimeout(ctx, 15*time.Second)
		diff, btErr := svc.store.PG().ContrastBacktrace(btCtx, svc.store.Scope(), t.SessionID, pair.ok.callArt.ID, pair.fail.callArt.ID, 16*1024)
		btCancel()
		if btErr != nil {
			continue
		}
		if len(diff.OnlyInSucceeded) == 0 && len(diff.OnlyInFailed) == 0 {
			continue
		}

		var offered []knowledge.OfferedSource
		offeredSeen := map[knowledge.Anchor]bool{}
		projToAnchor := map[string]knowledge.Anchor{}
		var unionProjs []string
		unionProjSeen := map[string]bool{}

		registerProj := func(pid string) (knowledge.Anchor, bool) {
			if pid == "" {
				return knowledge.Anchor{}, false
			}
			if a, exists := projToAnchor[pid]; exists {
				return a, true
			}
			pm, ok := projMeta[pid]
			if !ok || len(pm.DigestHex) != 64 || pm.ByteEnd <= pm.ByteStart {
				return knowledge.Anchor{}, false
			}
			a := knowledge.Anchor{
				Kind:       knowledge.AnchorKindSessionResult,
				ID:         toOpaqueKnowledgeID(pid, 64),
				Revision:   "rev_" + strings.ToLower(pm.DigestHex[:16]),
				SessionID:  sessOpaque,
				StreamID:   "main",
				ByteOffset: int64(pm.ByteStart),
				ByteLength: int64(pm.ByteEnd - pm.ByteStart),
			}
			if knowledge.ValidateAnchor(a) != nil {
				return knowledge.Anchor{}, false
			}
			projToAnchor[pid] = a
			if !offeredSeen[a] {
				offeredSeen[a] = true
				offered = append(offered, knowledge.OfferedSource{
					Anchor:      a,
					Role:        knowledge.SourceRoleOrganic,
					ContentHash: "sha256:" + strings.ToLower(pm.DigestHex),
				})
			}
			if !unionProjSeen[pid] {
				unionProjSeen[pid] = true
				unionProjs = append(unionProjs, pid)
			}
			return a, true
		}

		var posAnchors []knowledge.Anchor
		var conditions []string
		for _, a := range diff.OnlyInSucceeded {
			// In sequential linear retries (fail -> fix -> ok), fail's return precedes ok and thus enters Vis(ok);
			// never classify the failed attempt itself or any failed tool return as a positive precondition!
			if a.ID == pair.fail.callArt.ID || a.ID == pair.fail.retStep.artifact.ID {
				continue
			}
			if st, exists := stepByArtID[a.ID]; exists && st.isToolFailed {
				continue
			}
			if ka, ok := registerProj(a.ProjectionID); ok {
				posAnchors = append(posAnchors, ka)
			}
			clean := sanitizeLocalPaths(a.Body, t.Workspace, t.SourcePath)
			if clean != "" && len(conditions) < 3 {
				conditions = append(conditions, compactSingleLine(clean, 160))
			}
		}
		// Require at least one genuine distinguishing positive condition or negative pre-failure condition
		// (pure transient retries with no intervening change produce no contrastive rule).
		if len(conditions) == 0 && len(diff.OnlyInFailed) == 0 {
			continue
		}
		if ka, ok := registerProj(pair.ok.retStep.artifact.ProjectionID); ok && len(posAnchors) == 0 {
			posAnchors = append(posAnchors, ka)
		} else if ok {
			// Also include terminal verified return projection in manifest for end-to-end reproof.
			posAnchors = append(posAnchors, ka)
		}

		var negAnchors []knowledge.Anchor
		var omissions []string
		for _, a := range diff.OnlyInFailed {
			if ka, ok := registerProj(a.ProjectionID); ok {
				negAnchors = append(negAnchors, ka)
			}
			clean := sanitizeLocalPaths(a.Body, t.Workspace, t.SourcePath)
			if clean != "" && len(omissions) < 3 {
				omissions = append(omissions, "avoid when "+compactSingleLine(clean, 160))
			}
		}
		if ka, ok := registerProj(pair.fail.retStep.artifact.ProjectionID); ok {
			negAnchors = append(negAnchors, ka)
			if len(omissions) == 0 && pair.fail.retStep.cleanBody != "" {
				omissions = append(omissions, "avoid "+compactSingleLine(pair.fail.retStep.cleanBody, 160))
			}
		}

		if len(posAnchors) == 0 || len(negAnchors) == 0 || (len(conditions) == 0 && len(omissions) == 0) {
			continue
		}

		title := fmt.Sprintf("Contrastive precondition for %s", pair.ok.toolName)
		summary := fmt.Sprintf("Observed a failed and a successful run of %s. Verify these differences before inferring a cause.", pair.ok.toolName)

		draftRes, draftErr := knowledge.BuildContrastiveLearningDraft(knowledge.ContrastiveDraftSpec{
			DayKey:          dk,
			Title:           title,
			Summary:         summary,
			Conditions:      conditions,
			Omissions:       omissions,
			PositiveAnchors: posAnchors,
			NegativeAnchors: negAnchors,
			Tags:            deriveDomainLabels(pair.ok.callArt.Body + " " + strings.Join(conditions, " ")),
			Offered:         offered,
			GeneratedAt:     time.Now().UTC(),
			GeneratedBy:     "smashmem-contrast/1",
		})
		if draftErr != nil || draftRes.Entry.Status != knowledge.EntryStatusDraft {
			continue
		}
		if knowledge.ValidateWriteRequest(draftRes.WriteRequest) != nil {
			continue
		}

		sort.Strings(unionProjs)
		for i, pid := range unionProjs {
			if pid == pair.ok.retStep.artifact.ProjectionID {
				unionProjs[0], unionProjs[i] = pid, unionProjs[0]
				break
			}
		}
		fp := buildFingerprint(draftRes.Entry.Title, draftRes.Entry.Text)
		if isDuplicateFingerprint(fp, *existing) {
			continue
		}
		*existing = append(*existing, fp)

		out = append(out, validatedProposal{
			title:        draftRes.Entry.Title,
			body:         draftRes.Entry.Text,
			unitType:     "learning",
			labels:       filterProposalLabels(draftRes.Entry.Tags),
			projectionID: unionProjs[0],
			manifest:     unionProjs,
		})
		toolDraftsAdded++
	}
	return out, nil
}

// tryBuildRewoundBranchContrastProposals queries $0 deterministic Vis(m) contrasts from
// rewound/inactive session branches and converts valid drafts into grounded proposals.
func (svc *Service) tryBuildRewoundBranchContrastProposals(
	ctx context.Context,
	t store.Thread,
	artByID map[string]pgstore.HGArtifact,
	projMeta map[string]store.ProjectionMeta,
	excludedProjs map[string]bool,
	existing *[]memoryFingerprint,
) []validatedProposal {
	items, err := svc.store.ThreadRewoundContrasts(ctx, t.ThreadID)
	if err != nil || len(items) == 0 {
		return nil
	}

	var out []validatedProposal
	for _, item := range items {
		if item.Draft.Entry.Status != knowledge.EntryStatusDraft {
			continue
		}
		if knowledge.ValidateWriteRequest(item.Draft.WriteRequest) != nil {
			continue
		}

		// Collect M0 projections from active outputs first, then added/inactive/removed branch artifacts.
		var manifest []string
		seenProj := map[string]bool{}
		primaryProj := ""
		appendArts := func(ids []string, allowPrimary bool) {
			for _, aid := range ids {
				art, ok := artByID[aid]
				if !ok || art.ProjectionID == "" || seenProj[art.ProjectionID] {
					continue
				}
				if _, hasMeta := projMeta[art.ProjectionID]; !hasMeta {
					continue
				}
				seenProj[art.ProjectionID] = true
				manifest = append(manifest, art.ProjectionID)
				if allowPrimary && primaryProj == "" && !excludedProjs[art.ProjectionID] {
					primaryProj = art.ProjectionID
				}
			}
		}
		appendArts(item.ActiveOutIDs, true)
		appendArts(item.AddedVisIDs, true)
		appendArts(item.InactiveOutIDs, false)
		appendArts(item.RemovedVisIDs, false)

		// Anchor fallback: if no referenced artifact had an M0 projection, do not emit an unanchored proposal.
		if len(manifest) == 0 {
			continue
		}
		if primaryProj == "" {
			primaryProj = manifest[0]
		}
		sort.Strings(manifest)
		for i, pid := range manifest {
			if pid == primaryProj {
				manifest[0], manifest[i] = pid, manifest[0]
				break
			}
		}

		title := sanitizeLocalPaths(item.Draft.Entry.Title, t.Workspace, t.SourcePath)
		body := sanitizeLocalPaths(item.Draft.Entry.Text, t.Workspace, t.SourcePath)
		if title == "" || body == "" {
			continue
		}
		fp := buildFingerprint(title, body)
		if isDuplicateFingerprint(fp, *existing) {
			continue
		}
		*existing = append(*existing, fp)

		labels := filterProposalLabels(append(append([]string(nil), item.Draft.Entry.Tags...), "rewound-branch"))
		out = append(out, validatedProposal{
			title:        title,
			body:         body,
			unitType:     "learning",
			labels:       labels,
			projectionID: manifest[0],
			manifest:     manifest,
		})
	}
	return out
}

func extractCallToolName(body string) string {
	b := strings.TrimSpace(body)
	if b == "" {
		return ""
	}
	if sp := strings.IndexAny(b, " \t\n{"); sp > 0 {
		return strings.ToLower(strings.TrimSpace(b[:sp]))
	}
	return strings.ToLower(b)
}

func toOpaqueKnowledgeID(raw string, maxLen int) string {
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		out = "default"
	}
	if len(out) > maxLen {
		out = out[:maxLen-13] + "_" + store.SHA256Hex([]byte(out))[:12]
	}
	return out
}

func compactSingleLine(s string, maxChars int) string {
	s = strings.Join(strings.Fields(s), " ")
	rs := []rune(s)
	if len(rs) > maxChars {
		return string(rs[:maxChars-1]) + "…"
	}
	return s
}
