package llm

import (
	"context"
	"errors"
	"fmt"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/pi-dal/smashmem/internal/store"
)

// DrainReport summarizes an automatic pass over legacy pending proposals in sm_proposals.
type DrainReport struct {
	CommittedMemories int `json:"committed_memories"`
	CommittedLinks    int `json:"committed_links"`
	Rejected          int `json:"rejected"`
}

// DistillAndCommit distills grounded Layer-D memories from a session thread and commits
// them immediately without requiring manual proposal review.
func (svc *Service) DistillAndCommit(ctx context.Context, threadID string) ([]store.Proposal, []store.Memory, error) {
	props, err := svc.DistillThread(ctx, threadID)
	if err != nil {
		return nil, nil, err
	}
	var resolvedProps []store.Proposal
	var committedMems []store.Memory
	for _, p := range props {
		res, mem, rerr := svc.store.ResolveProposal(ctx, p.ProposalID, true)
		if rerr == nil && mem != nil {
			resolvedProps = append(resolvedProps, res)
			committedMems = append(committedMems, *mem)
			continue
		}
		if rerr != nil && !errors.Is(rerr, store.ErrProposalAlreadyResolved) {
			_, _, _ = svc.store.ResolveProposal(ctx, p.ProposalID, false)
		}
	}
	return resolvedProps, committedMems, nil
}

// SuggestAndCommitLinks infers semantic associations for doc and commits valid same-workspace
// edges directly as non-closure-propagating `related` links (Policy 1a), preserving inferred
// semantic rationale in sm_proposals for Graph provenance without polluting formal Cl_T closure.
func (svc *Service) SuggestAndCommitLinks(ctx context.Context, doc string) ([]store.Proposal, *store.Memory, error) {
	props, err := svc.SuggestLinks(ctx, doc)
	if err != nil {
		return nil, nil, err
	}
	committed, _ := svc.CommitLinkProposals(ctx, props)
	cur, gerr := svc.store.GetMemory(ctx, doc, 0, "e1")
	if gerr != nil {
		return committed, nil, nil
	}
	return committed, &cur, nil
}

// CommitLinkProposals commits a batch of pending link proposals under Policy 1a:
// same-workspace unlinked pairs are downgraded to `related` and approved; cross-workspace,
// withdrawn, or already-linked proposals are rejected so zero pending items remain.
func (svc *Service) CommitLinkProposals(ctx context.Context, props []store.Proposal) (committed []store.Proposal, rejected int) {
	for _, p := range props {
		if ctx.Err() != nil {
			return committed, rejected
		}
		res, ok := svc.commitLinkProposal1A(ctx, p)
		if ok {
			committed = append(committed, res)
		} else {
			rejected++
		}
	}
	return committed, rejected
}

func (svc *Service) commitLinkProposal1A(ctx context.Context, p store.Proposal) (store.Proposal, bool) {
	reject := func() (store.Proposal, bool) {
		rej, _, _ := svc.store.ResolveProposal(ctx, p.ProposalID, false)
		return rej, false
	}
	if p.Kind != "link" || p.LinkSrc == "" || p.LinkDst == "" || p.LinkSrc == p.LinkDst {
		return reject()
	}
	src, err1 := svc.store.GetMemory(ctx, p.LinkSrc, 0, "e1")
	dst, err2 := svc.store.GetMemory(ctx, p.LinkDst, 0, "e1")
	if err1 != nil || err2 != nil || !src.Visible || src.Status != "active" || !dst.Visible || dst.Status != "active" {
		return reject()
	}
	if workspacesConflict(svc.resolveMemoryWorkspace(ctx, src), svc.resolveMemoryWorkspace(ctx, dst)) {
		return reject()
	}
	for _, l := range src.Links {
		if l.Dst.Doc == dst.Doc {
			return reject()
		}
	}
	for _, l := range dst.Links {
		if l.Dst.Doc == src.Doc && l.Kind == pgstore.Related {
			return reject()
		}
	}

	if p.LinkKind != pgstore.Related {
		title := fmt.Sprintf("%s --%s--> %s", p.LinkSrc, pgstore.Related, p.LinkDst)
		_, _ = svc.store.DB().Exec(ctx, `
			UPDATE sm_proposals
			SET link_kind = $3, title = $4
			WHERE scope = $1 AND proposal_id = $2 AND status = 'pending'`,
			svc.store.Scope(), p.ProposalID, pgstore.Related, title)
	}
	res, mem, rerr := svc.store.ResolveProposal(ctx, p.ProposalID, true)
	if rerr != nil || mem == nil {
		if !errors.Is(rerr, store.ErrProposalAlreadyResolved) {
			return reject()
		}
		return res, false
	}
	return res, true
}

// DrainPendingProposals resolves all pending proposals in sm_proposals under Policy 1a so legacy
// review queues drain cleanly to zero without manual approval or formal closure pollution.
func (svc *Service) DrainPendingProposals(ctx context.Context) (DrainReport, error) {
	var rep DrainReport
	seen := map[string]bool{}
	for {
		if ctx.Err() != nil {
			return rep, ctx.Err()
		}
		pending, err := svc.store.ListProposals(ctx, "pending", 100)
		if err != nil {
			return rep, err
		}
		if len(pending) == 0 {
			return rep, nil
		}
		progressed := false
		for _, p := range pending {
			if ctx.Err() != nil {
				return rep, ctx.Err()
			}
			if seen[p.ProposalID] {
				continue
			}
			seen[p.ProposalID] = true
			progressed = true

			if p.Kind == "link" {
				if _, ok := svc.commitLinkProposal1A(ctx, p); ok {
					rep.CommittedLinks++
				} else {
					rep.Rejected++
				}
				continue
			}

			if IsEphemeralStatusMemory(p.Title, p.Body) {
				_, _, _ = svc.store.ResolveProposal(ctx, p.ProposalID, false)
				rep.Rejected++
				continue
			}
			_, mem, rerr := svc.store.ResolveProposal(ctx, p.ProposalID, true)
			if rerr == nil && mem != nil {
				rep.CommittedMemories++
			} else {
				if !errors.Is(rerr, store.ErrProposalAlreadyResolved) {
					_, _, _ = svc.store.ResolveProposal(ctx, p.ProposalID, false)
				}
				rep.Rejected++
			}
		}
		if !progressed {
			return rep, nil
		}
	}
}
