package daemon

import (
	"context"
	"time"

	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
)

// AutoMemoryReport summarizes one background Feynman auto-distill & auto-link pass.
type AutoMemoryReport struct {
	DistilledThreads  int
	CommittedMemories int
	LinkedDocs        int
	CommittedLinks    int
	RefreshedBrief    bool
}

// startAutoMemoryLoop runs the background Feynman pipeline when the watcher and
// LLM are enabled: settled sessions are automatically distilled into Layer D,
// validated typed SMASH edges (requires/corrects/supplements/related) are built
// automatically, and Working Memory refreshes with zero manual approval bottleneck.
func startAutoMemoryLoop(ctx context.Context, s *store.Store, llmSvc *llm.Service) {
	go func() {
		// Short initial delay so startup stays snappy and interactive.
		initTimer := time.NewTimer(15 * time.Second)
		defer initTimer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-initTimer.C:
		}
		_, _ = RunAutoMemoryPass(ctx, s, llmSvc, 2, 4, 45*time.Second)

		ticker := time.NewTicker(90 * time.Second)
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
		props, derr := llmSvc.DistillThread(passCtx, tid)
		cancel()
		if derr != nil {
			continue
		}
		rep.DistilledThreads++
		for _, prop := range props {
			if _, mem, rerr := s.ResolveProposal(ctx, prop.ProposalID, true); rerr == nil && mem != nil {
				rep.CommittedMemories++
			}
		}
	}

	// 2. Auto-link recent visible Layer-D memories that have not yet run llm_links.
	mRows, err := s.DB().Query(ctx, `
		SELECT d.doc_id
		FROM pm_documents d
		JOIN pm_entries e ON e.scope=d.scope AND e.doc_id=d.doc_id AND e.revision=d.head_revision
		LEFT JOIN sm_memory_meta mm ON mm.scope=e.scope AND mm.doc=e.doc_id AND mm.revision=e.revision AND mm.eid=e.eid
		WHERE d.scope=$1
		  AND e.status='active'
		  AND pm_entry_reason($1, e.doc_id, e.revision, e.eid) IS NULL
		  AND NOT EXISTS (
			SELECT 1 FROM sm_jobs j
			WHERE j.scope=d.scope AND j.kind='llm_links' AND j.target=d.doc_id AND j.status='done'
		  )
		ORDER BY COALESCE(mm.created_at, now()) DESC, d.doc_id DESC
		LIMIT $2`, s.Scope(), maxLinkDocs)
	if err != nil {
		return rep, err
	}
	var docs []string
	for mRows.Next() {
		var doc string
		if mRows.Scan(&doc) == nil {
			docs = append(docs, doc)
		}
	}
	mRows.Close()

	for _, doc := range docs {
		if ctx.Err() != nil {
			return rep, ctx.Err()
		}
		passCtx, cancel := context.WithTimeout(ctx, 75*time.Second)
		props, lerr := llmSvc.SuggestLinks(passCtx, doc)
		cancel()
		if lerr != nil {
			continue
		}
		rep.LinkedDocs++
		for _, prop := range props {
			if _, _, rerr := s.ResolveProposal(ctx, prop.ProposalID, true); rerr == nil {
				rep.CommittedLinks++
			}
		}
	}

	// 3. Auto-refresh today's Working Memory when new Layer-D knowledge landed.
	if rep.CommittedMemories > 0 || rep.CommittedLinks > 0 {
		briefCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		if _, berr := llmSvc.RefreshWorkingMemory(briefCtx, ""); berr == nil {
			rep.RefreshedBrief = true
		}
		cancel()
	}
	return rep, nil
}
