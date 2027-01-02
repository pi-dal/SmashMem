package store_test

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestStoreLLMUsageRecordAndWindowBreakdown(t *testing.T) {
	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srvPG.Stop)

	ctx := context.Background()
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	t.Cleanup(cleanup)

	s := store.New(pool, "usage-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	other := store.New(pool, "other-scope")

	now := time.Now().UTC().Truncate(time.Second)

	entries := []store.LLMUsageEntry{
		// Outside 5h window (10h ago) — must be excluded from 5h query, included in 24h query.
		{
			TaskKind:        "distill",
			Provider:        "magpie",
			Model:           "jiezi/gpt-5.4-mini",
			RequestedModel:  "auto/gpt-5.4-mini",
			TargetID:        "pi:old",
			Status:          "ok",
			HTTPStatus:      200,
			InputTokens:     1000,
			OutputTokens:    500,
			CacheReadTokens: 200,
			CostUSD:         0.01,
			Priced:          true,
			DurationMs:      400,
			CreatedAt:       now.Add(-10 * time.Hour),
		},
		// Inside 5h window: distill ok
		{
			TaskKind:        "distill",
			Provider:        "magpie",
			Model:           "jiezi/gpt-5.4-mini",
			RequestedModel:  "auto/gpt-5.4-mini",
			TargetID:        "pi:recent-1",
			Status:          "ok",
			HTTPStatus:      200,
			InputTokens:     2000,
			OutputTokens:    400,
			CacheReadTokens: 600,
			ReasoningTokens: 150,
			CostUSD:         0.004,
			Priced:          true,
			DurationMs:      300,
			CreatedAt:       now.Add(-2 * time.Hour),
		},
		// Inside 5h window: links error (502)
		{
			TaskKind:       "links",
			Provider:       "magpie",
			Model:          "auto/gpt-5.4-mini",
			RequestedModel: "auto/gpt-5.4-mini",
			TargetID:       "mem-1",
			Status:         "error",
			HTTPStatus:     502,
			ErrorCode:      "http_502",
			DurationMs:     100,
			CreatedAt:      now.Add(-90 * time.Minute),
		},
		// Inside 5h window: distill pre-flight budget_blocked (0 upstream HTTP call)
		{
			TaskKind:       "distill",
			Provider:       "magpie",
			Model:          "auto/gpt-5.4-mini",
			RequestedModel: "auto/gpt-5.4-mini",
			TargetID:       "pi:blocked-1",
			Status:         "budget_blocked",
			ErrorCode:      "max_tokens",
			CreatedAt:      now.Add(-45 * time.Minute),
		},
		// Inside 5h window: ask ok
		{
			TaskKind:       "ask",
			Provider:       "magpie",
			Model:          "jiezi/gpt-5.4-mini",
			RequestedModel: "auto/gpt-5.4-mini",
			TargetID:       "mem-1@1#e1",
			Status:         "ok",
			HTTPStatus:     200,
			InputTokens:    800,
			OutputTokens:   200,
			CostUSD:        0.002,
			Priced:         true,
			DurationMs:     500,
			CreatedAt:      now.Add(-10 * time.Minute),
		},
	}
	for i, e := range entries {
		if err := s.RecordLLMUsage(ctx, e); err != nil {
			t.Fatalf("RecordLLMUsage[%d]: %v", i, err)
		}
	}
	// Other scope must stay isolated.
	if err := other.RecordLLMUsage(ctx, store.LLMUsageEntry{
		TaskKind:     "ask",
		Status:       "ok",
		InputTokens:  99999,
		OutputTokens: 99999,
		CostUSD:      99.0,
		Priced:       true,
		CreatedAt:    now.Add(-5 * time.Minute),
	}); err != nil {
		t.Fatalf("other.RecordLLMUsage: %v", err)
	}

	got5h, err := s.QueryLLMUsage(ctx, now.Add(-5*time.Hour))
	if err != nil {
		t.Fatalf("QueryLLMUsage 5h: %v", err)
	}
	if got5h.Calls != 3 || got5h.Errors != 1 || got5h.BudgetBlocked != 1 {
		t.Fatalf("5h counts = calls:%d errors:%d blocked:%d, want 3/1/1", got5h.Calls, got5h.Errors, got5h.BudgetBlocked)
	}
	if got5h.InputTokens != 2800 || got5h.OutputTokens != 600 || got5h.TotalTokens != 3400 {
		t.Fatalf("5h tokens = in:%d out:%d total:%d, want 2800/600/3400", got5h.InputTokens, got5h.OutputTokens, got5h.TotalTokens)
	}
	if got5h.CacheReadTokens != 600 || got5h.ReasoningTokens != 150 {
		t.Fatalf("5h cache/reasoning = %d/%d, want 600/150", got5h.CacheReadTokens, got5h.ReasoningTokens)
	}
	if !got5h.Priced || math.Abs(got5h.CostUSD-0.006) > 1e-9 {
		t.Fatalf("5h cost = (%v, %f), want (true, 0.006)", got5h.Priced, got5h.CostUSD)
	}
	if !got5h.LastCallAt.Equal(now.Add(-10 * time.Minute)) {
		t.Fatalf("5h LastCallAt = %v, want %v", got5h.LastCallAt, now.Add(-10*time.Minute))
	}

	// Deterministic 4-task breakdown: distill, links, brief, ask
	if len(got5h.ByTask) != 4 {
		t.Fatalf("len(ByTask) = %d, want 4", len(got5h.ByTask))
	}
	byTask := map[string]store.LLMTaskUsage{}
	for _, row := range got5h.ByTask {
		byTask[row.Task] = row
	}
	if d := byTask["distill"]; d.Calls != 1 || d.BudgetBlocked != 1 || d.TotalTokens != 2400 || math.Abs(d.AvgLatencyMs-300) > 1e-6 {
		t.Fatalf("distill row = %+v", d)
	}
	if l := byTask["links"]; l.Calls != 1 || l.Errors != 1 || l.TotalTokens != 0 {
		t.Fatalf("links row = %+v", l)
	}
	if b := byTask["brief"]; b.Calls != 0 || b.TotalTokens != 0 {
		t.Fatalf("brief row = %+v", b)
	}
	if a := byTask["ask"]; a.Calls != 1 || a.TotalTokens != 1000 || math.Abs(a.CostUSD-0.002) > 1e-9 {
		t.Fatalf("ask row = %+v", a)
	}
}

func TestStoreLLMUsageCacheWriteHitPctAndAgentCacheImpact(t *testing.T) {
	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srvPG.Stop)

	ctx := context.Background()
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	t.Cleanup(cleanup)

	s := store.New(pool, "kv-cache-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	// OpenAI-inclusive prompt_tokens=2000 with 1200 cache_read and 300 cache_write -> 1200/2000 = 60.0% cache hit.
	if err := s.RecordLLMUsage(ctx, store.LLMUsageEntry{
		TaskKind:         "distill",
		Provider:         "magpie",
		Model:            "auto/claude-sonnet-5-5",
		Status:           "ok",
		HTTPStatus:       200,
		InputTokens:      2000,
		OutputTokens:     500,
		CacheReadTokens:  1200,
		CacheWriteTokens: 300,
		ReasoningTokens:  400,
		CostUSD:          0.008,
		Priced:           true,
		CreatedAt:        now.Add(-20 * time.Minute),
	}); err != nil {
		t.Fatalf("RecordLLMUsage: %v", err)
	}

	got, err := s.QueryLLMUsage(ctx, now.Add(-1*time.Hour))
	if err != nil {
		t.Fatalf("QueryLLMUsage: %v", err)
	}
	if got.CacheReadTokens != 1200 || got.CacheWriteTokens != 300 || got.ReasoningTokens != 400 {
		t.Fatalf("got cache/reasoning = read:%d write:%d reasoning:%d, want 1200/300/400",
			got.CacheReadTokens, got.CacheWriteTokens, got.ReasoningTokens)
	}
	if math.Abs(got.CacheHitPct-60.0) > 0.05 {
		t.Fatalf("got.CacheHitPct = %.2f, want 60.0", got.CacheHitPct)
	}
	if math.Abs(got.ByTask[0].CacheHitPct-60.0) > 0.05 || got.ByTask[0].CacheWriteTokens != 300 {
		t.Fatalf("distill task cache stats = %+v, want write=300 hitPct=60.0", got.ByTask[0])
	}

	// Record external agent context checks: 3 zero-byte passthroughs + 1 sticky verified brief (480 B) -> 75.0% zero-byte passthrough.
	for i := 0; i < 3; i++ {
		if _, err := s.RecordAgentHit(ctx, store.AgentHitInput{
			Agent:        "claude",
			Transport:    "gateway",
			Action:       "smash_recall",
			Outcome:      "empty",
			PayloadBytes: 0,
		}); err != nil {
			t.Fatalf("RecordAgentHit passthrough: %v", err)
		}
	}
	if _, err := s.RecordAgentHit(ctx, store.AgentHitInput{
		Agent:        "codex",
		Transport:    "gateway",
		Action:       "smash_recall",
		Outcome:      "hit",
		MatchedDocs:  []string{"mem-1"},
		PayloadBytes: 480,
	}); err != nil {
		t.Fatalf("RecordAgentHit sticky: %v", err)
	}

	impact, err := s.QueryAgentCacheImpact(ctx, now.Add(-1*time.Hour))
	if err != nil {
		t.Fatalf("QueryAgentCacheImpact: %v", err)
	}
	if impact.TotalChecks != 4 || impact.ZeroBytePassthroughs != 3 || impact.StickyInjections != 1 || impact.AvgInjectedBytes != 480 {
		t.Fatalf("unexpected AgentCacheImpact: %+v", impact)
	}
	if math.Abs(impact.PassthroughPct-75.0) > 0.05 {
		t.Fatalf("impact.PassthroughPct = %.2f, want 75.0", impact.PassthroughPct)
	}
}
