package daemon

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
)

// FeynmanOptions configures a full or bounded batch import + Feynman
// (distill -> auto-commit -> suggest-links -> auto-commit -> working memory brief) pass.
type FeynmanOptions struct {
	Sources        []string
	Workers        int
	SkipImport     bool
	SkipDistill    bool
	SkipLinks      bool
	ForceBrief     bool
	DistillTimeout time.Duration
	MaxThreads     int
	MaxLinkDocs    int
	IdleAfter      time.Duration
	Progress       func(FeynmanProgress)
	LogError       func(phase, target string, err error)
}

// FeynmanProgress describes a point-in-time progress snapshot during RunFeynmanBackfill.
type FeynmanProgress struct {
	Phase             string
	Source            string
	Done              int
	Total             int
	CommittedMemories int
	CommittedLinks    int
	Skipped           int
	Errors            int
	Elapsed           time.Duration
}

// FeynmanReport summarizes a completed RunFeynmanBackfill run.
type FeynmanReport struct {
	StartedAt         time.Time                 `json:"started_at"`
	DurationMs        float64                   `json:"duration_ms"`
	Sources           []string                  `json:"sources"`
	Model             string                    `json:"model"`
	Imports           map[string]importers.ImportReport `json:"imports,omitempty"`
	TotalThreadsFound int                       `json:"total_threads_found"`
	DistilledThreads  int                       `json:"distilled_threads"`
	DistillErrors     int                       `json:"distill_errors"`
	CommittedMemories int                       `json:"committed_memories"`
	TotalLinkDocs     int                       `json:"total_link_docs"`
	LinkedDocs        int                       `json:"linked_docs"`
	LinkSkipped       int                       `json:"link_skipped"`
	LinkErrors        int                       `json:"link_errors"`
	CommittedLinks    int                       `json:"committed_links"`
	RefreshedBrief    bool                      `json:"refreshed_brief"`
}

// RunFeynmanBackfill imports all pending sessions across the configured sources and runs
// concurrent, resumable Feynman distillation and SMASH link synthesis.
func RunFeynmanBackfill(
	ctx context.Context,
	s *store.Store,
	imp *importers.Manager,
	llmSvc *llm.Service,
	opts FeynmanOptions,
) (FeynmanReport, error) {
	start := time.Now()
	sources := normalizeFeynmanSources(opts.Sources)
	workers := opts.Workers
	if workers <= 0 {
		workers = 8
	}
	if workers > 32 {
		workers = 32
	}

	modelName, _ := llmSvc.Status()["model"].(string)
	rep := FeynmanReport{
		StartedAt: start,
		Sources:   sources,
		Model:     modelName,
		Imports:   map[string]importers.ImportReport{},
	}

	emit := func(p FeynmanProgress) {
		if opts.Progress != nil {
			p.Elapsed = time.Since(start)
			opts.Progress(p)
		}
	}

	// Phase 1: Import all sessions across requested sources (limit=0 means unlimited).
	if !opts.SkipImport && imp != nil {
		for i, src := range sources {
			if ctx.Err() != nil {
				rep.DurationMs = float64(time.Since(start).Milliseconds())
				return rep, ctx.Err()
			}
			emit(FeynmanProgress{Phase: "import", Source: src, Done: i, Total: len(sources)})
			ir, err := imp.Import(ctx, src, 0)
			if err != nil {
				return rep, fmt.Errorf("import %s: %w", src, err)
			}
			rep.Imports[src] = ir
			emit(FeynmanProgress{Phase: "import", Source: src, Done: i + 1, Total: len(sources), Errors: ir.Errors})
		}
	}

	// Phase 2: Query undistilled visible threads across requested sources, interleaved round-robin.
	var threadIDs []string
	if !opts.SkipDistill && ctx.Err() == nil {
		var err error
		threadIDs, err = listUndistilledThreads(ctx, s, sources, opts.IdleAfter, opts.MaxThreads)
		if err != nil {
			return rep, fmt.Errorf("list undistilled threads: %w", err)
		}
		rep.TotalThreadsFound = len(threadIDs)
	}

	if len(threadIDs) > 0 {
		var (
			doneCount    atomic.Int64
			distilledCnt atomic.Int64
			errCnt       atomic.Int64
			memCommitted atomic.Int64
		)
		jobs := make(chan string, len(threadIDs))
		for _, tid := range threadIDs {
			jobs <- tid
		}
		close(jobs)

		distillTimeout := opts.DistillTimeout
		if distillTimeout <= 0 {
			distillTimeout = 120 * time.Second
		}
		var wg sync.WaitGroup
		nWorkers := min(workers, len(threadIDs))
		for i := 0; i < nWorkers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for tid := range jobs {
					if ctx.Err() != nil {
						return
					}
					callCtx, cancel := context.WithTimeout(ctx, distillTimeout)
					props, derr := llmSvc.DistillThread(callCtx, tid)
					cancel()
					if derr != nil {
						errCnt.Add(1)
						if opts.LogError != nil {
							opts.LogError("distill", tid, derr)
						}
					} else {
						distilledCnt.Add(1)
						for _, prop := range props {
							if _, mem, rerr := s.ResolveProposal(ctx, prop.ProposalID, true); rerr == nil && mem != nil {
								memCommitted.Add(1)
							}
						}
					}
					d := int(doneCount.Add(1))
					if d == 1 || d%10 == 0 || d == len(threadIDs) {
						emit(FeynmanProgress{
							Phase:             "distill",
							Done:              d,
							Total:             len(threadIDs),
							CommittedMemories: int(memCommitted.Load()),
							Errors:            int(errCnt.Load()),
						})
					}
				}
			}()
		}
		wg.Wait()
		rep.DistilledThreads = int(distilledCnt.Load())
		rep.DistillErrors = int(errCnt.Load())
		rep.CommittedMemories = int(memCommitted.Load())
	}

	// Phase 3: Auto-link visible active Layer-D docs that have not yet run llm_links.
	if !opts.SkipLinks && ctx.Err() == nil {
		docs, err := listUnlinkedDocs(ctx, s, opts.MaxLinkDocs)
		if err != nil {
			return rep, fmt.Errorf("list unlinked docs: %w", err)
		}
		rep.TotalLinkDocs = len(docs)

		if len(docs) > 0 {
			var (
				doneCount     atomic.Int64
				linkedCnt     atomic.Int64
				skippedCnt    atomic.Int64
				errCnt        atomic.Int64
				linkCommitted atomic.Int64
				resolveMu     sync.Mutex
			)
			jobs := make(chan string, len(docs))
			for _, doc := range docs {
				jobs <- doc
			}
			close(jobs)

			var wg sync.WaitGroup
			nWorkers := min(workers, len(docs))
			for i := 0; i < nWorkers; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for doc := range jobs {
						if ctx.Err() != nil {
							return
						}
						callCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
						props, lerr := llmSvc.SuggestLinks(callCtx, doc)
						cancel()
						if lerr != nil {
							if strings.Contains(lerr.Error(), "independent, verified memory") {
								skippedCnt.Add(1)
							} else {
								errCnt.Add(1)
							}
						} else {
							linkedCnt.Add(1)
							if len(props) > 0 {
								resolveMu.Lock()
								for _, prop := range props {
									if _, _, rerr := s.ResolveProposal(ctx, prop.ProposalID, true); rerr == nil {
										linkCommitted.Add(1)
									}
								}
								resolveMu.Unlock()
							}
						}
						d := int(doneCount.Add(1))
						if d == 1 || d%25 == 0 || d == len(docs) {
							emit(FeynmanProgress{
								Phase:             "links",
								Done:              d,
								Total:             len(docs),
								CommittedMemories: rep.CommittedMemories,
								CommittedLinks:    int(linkCommitted.Load()),
								Skipped:           int(skippedCnt.Load()),
								Errors:            int(errCnt.Load()),
							})
						}
					}
				}()
			}
			wg.Wait()
			rep.LinkedDocs = int(linkedCnt.Load())
			rep.LinkSkipped = int(skippedCnt.Load())
			rep.LinkErrors = int(errCnt.Load())
			rep.CommittedLinks = int(linkCommitted.Load())
		}
	}

	// Phase 4: Refresh today's Working Memory brief when new knowledge landed or forced.
	if ctx.Err() == nil && (opts.ForceBrief || rep.CommittedMemories > 0 || rep.CommittedLinks > 0) {
		briefCtx, cancel := context.WithTimeout(ctx, 180*time.Second)
		if _, berr := llmSvc.RefreshWorkingMemory(briefCtx, ""); berr == nil {
			rep.RefreshedBrief = true
		} else if opts.LogError != nil {
			opts.LogError("brief", "today", berr)
		}
		cancel()
		emit(FeynmanProgress{
			Phase:             "brief",
			Done:              1,
			Total:             1,
			CommittedMemories: rep.CommittedMemories,
			CommittedLinks:    rep.CommittedLinks,
		})
	}

	rep.DurationMs = float64(time.Since(start).Milliseconds())
	return rep, ctx.Err()
}

func normalizeFeynmanSources(in []string) []string {
	if len(in) == 0 {
		return []string{"claude", "codex", "agy", "pi"}
	}
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		s = strings.ToLower(strings.TrimSpace(s))
		if s == "" || seen[s] {
			continue
		}
		if s == "all" {
			return []string{"claude", "codex", "agy", "pi"}
		}
		seen[s] = true
		out = append(out, s)
	}
	if len(out) == 0 {
		return []string{"claude", "codex", "agy", "pi"}
	}
	return out
}

func listUndistilledThreads(ctx context.Context, s *store.Store, sources []string, idleAfter time.Duration, maxThreads int) ([]string, error) {
	cutoff := time.Now().Add(-idleAfter)
	perSource := make([][]string, len(sources))
	for i, src := range sources {
		rows, err := s.DB().Query(ctx, `
			SELECT t.thread_id
			FROM sm_threads t
			JOIN pm_sources ps ON ps.scope=t.scope AND ps.source_id=t.source_id
			WHERE t.scope=$1
			  AND t.source_kind=$2
			  AND NOT ps.withdrawn
			  AND t.artifact_count > 0
			  AND t.updated_at <= $3
			  AND NOT EXISTS (
				SELECT 1 FROM sm_jobs j
				WHERE j.scope=t.scope AND j.kind='llm_distill' AND j.target=t.thread_id
				  AND j.status='done' AND j.updated_at >= t.updated_at
			  )
			ORDER BY t.updated_at DESC`, s.Scope(), src, cutoff)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var tid string
			if rows.Scan(&tid) == nil {
				perSource[i] = append(perSource[i], tid)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	// Interleave round-robin across sources so claude/codex/agy/pi all make immediate progress.
	var out []string
	for idx := 0; ; idx++ {
		added := false
		for _, list := range perSource {
			if idx < len(list) {
				out = append(out, list[idx])
				added = true
				if maxThreads > 0 && len(out) >= maxThreads {
					return out, nil
				}
			}
		}
		if !added {
			break
		}
	}
	return out, nil
}

func listUnlinkedDocs(ctx context.Context, s *store.Store, maxDocs int) ([]string, error) {
	q := `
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
		ORDER BY COALESCE(mm.created_at, now()) DESC, d.doc_id DESC`
	var args []any
	args = append(args, s.Scope())
	if maxDocs > 0 {
		q += " LIMIT $2"
		args = append(args, maxDocs)
	}
	rows, err := s.DB().Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var docs []string
	for rows.Next() {
		var doc string
		if rows.Scan(&doc) == nil {
			docs = append(docs, doc)
		}
	}
	return docs, rows.Err()
}
