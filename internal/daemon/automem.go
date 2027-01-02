package daemon

import (
	"context"
	"errors"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
)

// AutoMemoryReport summarizes one background Feynman auto-distill & auto-link pass.
type AutoMemoryReport struct {
	DistilledThreads   int
	CommittedMemories  int
	LinkedDocs         int
	CommittedLinks     int
	PendingStrongLinks int
	RefreshedBrief     bool
	BudgetPaused       bool
	PauseReason        string
}

// startAutoMemoryLoop runs the background Feynman pipeline when the watcher and
// LLM are enabled: settled sessions are distilled into durable Layer-D memories,
// and same-workspace inferred associations commit directly as non-closure-propagating
// `related` links without polluting formal Cl_T dependency closures or requiring review.
func startAutoMemoryLoop(ctx context.Context, s *store.Store, llmSvc *llm.Service) {
	go func() {
		// Defer first background pass so startup stays snappy and low-power.
		initTimer := time.NewTimer(30 * time.Second)
		defer initTimer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-initTimer.C:
		}
		_, _ = RunAutoMemoryPass(ctx, s, llmSvc, 2, 4, 45*time.Second)

		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, _ = RunAutoMemoryPass(ctx, s, llmSvc, 2, 4, 45*time.Second)
			}
		}
	}()
}

// RunAutoMemoryPass executes one bounded, idempotent auto-distill + auto-link +
// auto-commit pass over settled sessions and unlinked Layer-D memories.
func RunAutoMemoryPass(
	ctx context.Context,
	s *store.Store,
	llmSvc *llm.Service,
	maxThreads int,
	maxLinkDocs int,
	idleAfter time.Duration,
) (AutoMemoryReport, error) {
	var rep AutoMemoryReport
	if maxThreads <= 0 {
		maxThreads = 2
	}
	if maxLinkDocs <= 0 {
		maxLinkDocs = 4
	}
	cutoff := time.Now().Add(-idleAfter)

	if drainRep, err := llmSvc.DrainPendingProposals(ctx); err == nil {
		rep.CommittedMemories += drainRep.CommittedMemories
		rep.CommittedLinks += drainRep.CommittedLinks
	}

	// 1. Auto-distill recent settled visible sessions not yet distilled since last update.
	tRows, err := s.DB().Query(ctx, `
		SELECT t.thread_id
		FROM sm_threads t
		JOIN pm_sources src ON src.scope=t.scope AND src.source_id=t.source_id
		WHERE t.scope=$1
		  AND NOT src.withdrawn
		  AND t.artifact_count > 0
		  AND t.updated_at <= $2
		  AND NOT EXISTS (
			SELECT 1 FROM sm_jobs j
			WHERE j.scope=t.scope AND j.kind='llm_distill' AND j.target=t.thread_id
			  AND j.status='done' AND j.updated_at >= t.updated_at
		  )
		ORDER BY t.updated_at DESC
		LIMIT $3`, s.Scope(), cutoff, maxThreads)
	if err != nil {
		return rep, err
	}
	var threadIDs []string
	for tRows.Next() {
		var tid string
		if tRows.Scan(&tid) == nil {
			threadIDs = append(threadIDs, tid)
		}
	}
	tRows.Close()

	for _, tid := range threadIDs {
		if ctx.Err() != nil {
			return rep, ctx.Err()
		}
		passCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
		_, mems, derr := llmSvc.DistillAndCommit(passCtx, tid)
		cancel()
		if errors.Is(derr, llm.ErrLLMBudgetExceeded) {
			rep.BudgetPaused = true
			rep.PauseReason = derr.Error()
			return rep, nil
		}
		if derr != nil {
			continue
		}
		rep.DistilledThreads++
		rep.CommittedMemories += len(mems)
	}

	// 2. Auto-link recent visible Layer-D memories that have not yet run llm_links.
	// Fetch a small ordered candidate window without calling per-row PL/pgSQL
	// pm_entry_reason over all 8K+ docs, then verify Visible_T in one MVCC-cached batch.
	candLimit := max(maxLinkDocs*8, 32)
	mRows, err := s.DB().Query(ctx, `
		SELECT d.doc_id, d.head_revision, e.eid
		FROM pm_documents d
		JOIN pm_entries e ON e.scope=d.scope AND e.doc_id=d.doc_id AND e.revision=d.head_revision
		LEFT JOIN sm_memory_meta mm ON mm.scope=e.scope AND mm.doc=e.doc_id AND mm.revision=e.revision AND mm.eid=e.eid
		WHERE d.scope=$1
		  AND e.status='active'
		  AND NOT EXISTS (
			SELECT 1 FROM sm_jobs j
			WHERE j.scope=d.scope AND j.kind='llm_links' AND j.target=d.doc_id AND j.status='done'
		  )
		ORDER BY COALESCE(mm.created_at, now()) DESC, d.doc_id DESC
		LIMIT $2`, s.Scope(), candLimit)
	if err != nil {
		return rep, err
	}
	var candAnchors []pgstore.Anchor
	for mRows.Next() {
		var a pgstore.Anchor
		if mRows.Scan(&a.Doc, &a.Revision, &a.EID) == nil {
			candAnchors = append(candAnchors, a)
		}
	}
	mRows.Close()

	var docs []string
	if len(candAnchors) > 0 {
		reasons, rerr := s.EntryReasonsBatch(ctx, candAnchors)
		if rerr != nil {
			return rep, rerr
		}
		for _, a := range candAnchors {
			if reasons[a] == "" {
				docs = append(docs, a.Doc)
				if len(docs) >= maxLinkDocs {
					break
				}
			}
		}
	}

	for _, doc := range docs {
		if ctx.Err() != nil {
			return rep, ctx.Err()
		}
		passCtx, cancel := context.WithTimeout(ctx, 75*time.Second)
		committed, _, lerr := llmSvc.SuggestAndCommitLinks(passCtx, doc)
		cancel()
		if errors.Is(lerr, llm.ErrLLMBudgetExceeded) {
			rep.BudgetPaused = true
			rep.PauseReason = lerr.Error()
			break
		}
		if lerr != nil {
			continue
		}
		rep.LinkedDocs++
		rep.CommittedLinks += len(committed)
	}

	// 3. Auto-refresh today's Working Memory when new Layer-D knowledge landed.
	if !rep.BudgetPaused && (rep.CommittedMemories > 0 || rep.CommittedLinks > 0) {
		briefCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		if _, berr := llmSvc.RefreshWorkingMemory(briefCtx, ""); berr == nil {
			rep.RefreshedBrief = true
		} else if errors.Is(berr, llm.ErrLLMBudgetExceeded) {
			rep.BudgetPaused = true
			rep.PauseReason = berr.Error()
		}
		cancel()
	}
	return rep, nil
}
