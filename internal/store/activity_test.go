package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestAgentHitTelemetryAndThreadCorrelation(t *testing.T) {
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

	s := store.New(pool, "activity-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	// Seed an active Claude Code thread in /repo/alpha containing one SmashMem tool_call step.
	raw := []byte("[user step=1] Check closure rules\n[tool_call step=2] mcp__smashmem__smash_recall {\"query\":\"closure\",\"workspace\":\"/repo/alpha\"}\n[tool_return step=3] [smash_recall] 1 memories (workspace=/repo/alpha)\n1. mem-alpha [decision] Closure gate (closure:ok)\n")
	if err := s.PG().PutSource(ctx, s.Scope(), "src-claude-1", raw); err != nil {
		t.Fatalf("PutSource: %v", err)
	}
	p1End := 34
	p2End := 127
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-c-1", Source: "src-claude-1", Start: 0, End: p1End, Body: string(raw[:p1End])})
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-c-2", Source: "src-claude-1", Start: p1End, End: p2End, Body: string(raw[p1End:p2End])})
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-c-3", Source: "src-claude-1", Start: p2End, End: len(raw), Body: string(raw[p2End:])})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-claude-1", pgstore.HGArtifact{ID: "a1", Kind: pgstore.HGMessage, Step: 1, Body: "Check closure rules", ProjectionID: "p-c-1"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-claude-1", pgstore.HGArtifact{ID: "a2", Kind: pgstore.HGToolCall, Step: 2, Body: `mcp__smashmem__smash_recall {"query":"closure","workspace":"/repo/alpha"}`, ProjectionID: "p-c-2"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-claude-1", pgstore.HGArtifact{ID: "a3", Kind: pgstore.HGToolReturn, Step: 3, Body: "[smash_recall] 1 memories\n1. mem-alpha [decision] Closure gate (closure:ok)", ProjectionID: "p-c-3"})

	now := time.Now().UTC()
	if err := s.UpsertThread(ctx, store.Thread{
		ThreadID:      "claude-sess-1",
		SourceKind:    "claude",
		SourceID:      "src-claude-1",
		SessionID:     "sess-claude-1",
		Title:         "Check closure rules",
		Workspace:     "/repo/alpha",
		TurnCount:     1,
		ArtifactCount: 3,
		StartedAt:     now.Add(-2 * time.Minute),
		UpdatedAt:     now,
	}); err != nil {
		t.Fatalf("UpsertThread: %v", err)
	}

	// 1. Record a verified Cl_T hit without explicit ThreadID; store should correlate it to claude-sess-1 via (agent, workspace).
	hit1, err := s.RecordAgentHit(ctx, store.AgentHitInput{
		Agent:        "claude-code",
		Transport:    "mcp",
		Action:       "smash_recall",
		Outcome:      "hit",
		Workspace:    "/repo/alpha",
		Query:        "closure",
		MatchedDocs:  []string{"mem-alpha"},
		PayloadBytes: 412,
		DurationMs:   3.8,
	})
	if err != nil {
		t.Fatalf("RecordAgentHit hit1: %v", err)
	}
	if hit1.Lane != "verified" {
		t.Fatalf("expected lane=verified, got %q", hit1.Lane)
	}
	if hit1.Agent != "claude" {
		t.Fatalf("expected normalized agent=claude, got %q", hit1.Agent)
	}
	if hit1.ThreadID != "claude-sess-1" {
		t.Fatalf("expected auto-correlated thread_id=claude-sess-1, got %q", hit1.ThreadID)
	}

	// 2. Record a 0-hit gateway passthrough, a withheld recall, an M0 raw trace, and a memory write.
	_, err = s.RecordAgentHit(ctx, store.AgentHitInput{
		Agent:        "codex",
		Transport:    "gateway",
		Action:       "smash_recall",
		Outcome:      "empty",
		Workspace:    "/repo/beta",
		Query:        "unrelated styling tweak",
		PayloadBytes: 0,
		DurationMs:   1.2,
	})
	if err != nil {
		t.Fatalf("RecordAgentHit empty: %v", err)
	}
	_, err = s.RecordAgentHit(ctx, store.AgentHitInput{
		Agent:        "claude",
		Transport:    "mcp",
		Action:       "smash_recall",
		Outcome:      "withheld",
		Workspace:    "/repo/alpha",
		Query:        "withdrawn migration",
		WithheldDocs: []string{"mem-secret"},
		PayloadBytes: 96,
		DurationMs:   2.4,
	})
	if err != nil {
		t.Fatalf("RecordAgentHit withheld: %v", err)
	}
	_, err = s.RecordAgentHit(ctx, store.AgentHitInput{
		Agent:        "agy",
		Transport:    "mcp",
		Action:       "smash_raw",
		Outcome:      "hit",
		Workspace:    "/repo/alpha",
		Query:        "pgstore gate",
		MatchedDocs:  []string{"p-c-1"},
		PayloadBytes: 318,
		DurationMs:   4.1,
	})
	if err != nil {
		t.Fatalf("RecordAgentHit raw: %v", err)
	}
	_, err = s.RecordAgentHit(ctx, store.AgentHitInput{
		Agent:        "opencode",
		Transport:    "gateway",
		Action:       "capture",
		Outcome:      "captured",
		Workspace:    "/repo/beta",
		ThreadID:     "magpie-opencode-1",
		Query:        "Captured 4 turns",
		MatchedDocs:  []string{"src-magpie-1"},
		PayloadBytes: 1280,
		DurationMs:   7.5,
	})
	if err != nil {
		t.Fatalf("RecordAgentHit capture: %v", err)
	}

	// 3. Query Kanban feed & summary.
	feed, err := s.ListAgentHits(ctx, store.AgentHitQuery{Days: 7, Limit: 20})
	if err != nil {
		t.Fatalf("ListAgentHits: %v", err)
	}
	if feed.Summary.Total != 5 {
		t.Fatalf("expected total=5, got %d", feed.Summary.Total)
	}
	if feed.Summary.VerifiedHits != 1 || feed.Summary.TraceHits != 1 || feed.Summary.Passthroughs != 1 || feed.Summary.Withheld != 1 || feed.Summary.Writes != 1 {
		t.Fatalf("unexpected summary counts: %+v", feed.Summary)
	}
	if len(feed.Summary.Days) != 7 {
		t.Fatalf("expected 7 daily buckets, got %d", len(feed.Summary.Days))
	}
	if len(feed.Summary.Agents) < 4 {
		t.Fatalf("expected >=4 agents in summary, got %+v", feed.Summary.Agents)
	}

	// 4. Filter by thread_id and verify ThreadPage reports SmashMem call count + step detection.
	threadFeed, err := s.ListAgentHits(ctx, store.AgentHitQuery{ThreadID: "claude-sess-1", Limit: 10})
	if err != nil {
		t.Fatalf("ListAgentHits by thread: %v", err)
	}
	if len(threadFeed.Hits) != 2 {
		t.Fatalf("expected 2 correlated hits for claude-sess-1, got %d", len(threadFeed.Hits))
	}

	threads, _, err := s.ThreadPage(ctx, "", "", 10, 0)
	if err != nil {
		t.Fatalf("ThreadPage: %v", err)
	}
	if len(threads) != 1 || threads[0].SmashCallCount < 1 {
		t.Fatalf("expected claude-sess-1 SmashCallCount >= 1, got %+v", threads)
	}

	if !store.IsSmashMemToolCall("mcp__smashmem__smash_recall", `{"query":"closure"}`) {
		t.Fatalf("expected mcp__smashmem__smash_recall to be recognized as SmashMem call")
	}
	if !store.IsSmashMemToolCall("bash", `{"cmd":"smashmem memories search closure"}`) {
		t.Fatalf("expected smashmem CLI in bash to be recognized as SmashMem call")
	}
	if store.IsSmashMemToolCall("bash", `{"cmd":"go test ./..."}`) {
		t.Fatalf("expected ordinary go test bash call not to be marked as SmashMem call")
	}
}

func TestAgentHitSanitizationEmptyWorkspaceAndWildcardFilter(t *testing.T) {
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

	s := store.New(pool, "activity-hardening-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	// Seed an empty-workspace thread and a sibling-prefix thread (/repo/a vs /repo/alpha)
	now := time.Now().UTC()
	for _, tc := range []struct {
		tid, src, ws string
	}{
		{"claude-empty-ws", "src-empty", ""},
		{"claude-prefix-ws", "src-prefix", "/repo/a"},
	} {
		_ = s.PG().PutSource(ctx, s.Scope(), tc.src, []byte("[user step=1] hi\n"))
		_ = s.UpsertThread(ctx, store.Thread{
			ThreadID: tc.tid, SourceKind: "claude", SourceID: tc.src, SessionID: tc.tid,
			Title: "Test", Workspace: tc.ws, TurnCount: 1, ArtifactCount: 1,
			StartedAt: now.Add(-time.Minute), UpdatedAt: now,
		})
	}

	// 1. Secret tokens in query must be scrubbed, and neither empty-ws nor /repo/a may match /repo/alpha!
	hit, err := s.RecordAgentHit(ctx, store.AgentHitInput{
		Agent:     "claude",
		Transport: "gateway",
		Action:    "smash_recall",
		Outcome:   "hit",
		Workspace: "/repo/alpha",
		Query:     "Check OPENAI_API_KEY=sk-secret1234567890abcdef and Bearer ghp_9876543210abcdefghij",
	})
	if err != nil {
		t.Fatalf("RecordAgentHit: %v", err)
	}
	if hit.ThreadID != "" {
		t.Fatalf("expected no correlation to empty-ws or /repo/a thread, got %q", hit.ThreadID)
	}
	if containsAny(hit.Query, "sk-secret1234567890", "ghp_9876543210") {
		t.Fatalf("expected credentials scrubbed from hit.Query, got %q", hit.Query)
	}

	// 2. Wildcard '%' in search query must match literal '%' rather than every row, and filtered Summary matches agent filter.
	_, _ = s.RecordAgentHit(ctx, store.AgentHitInput{
		Agent: "codex", Transport: "mcp", Action: "smash_recall", Outcome: "empty",
		Workspace: "/repo/alpha", Query: "plain words without percent",
	})
	pctFeed, err := s.ListAgentHits(ctx, store.AgentHitQuery{Days: 7, Query: "100%"})
	if err != nil {
		t.Fatalf("ListAgentHits literal percent: %v", err)
	}
	if len(pctFeed.Hits) != 0 {
		t.Fatalf("expected 0 hits for literal '100%%', got %d", len(pctFeed.Hits))
	}

	claudeFeed, err := s.ListAgentHits(ctx, store.AgentHitQuery{Days: 7, Agent: "claude"})
	if err != nil {
		t.Fatalf("ListAgentHits agent=claude: %v", err)
	}
	if claudeFeed.Summary.Total != 1 {
		t.Fatalf("expected filtered Summary.Total=1 for agent=claude, got %d", claudeFeed.Summary.Total)
	}
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if len(sub) > 0 && len(s) >= len(sub) {
			for i := 0; i+len(sub) <= len(s); i++ {
				if s[i:i+len(sub)] == sub {
					return true
				}
			}
		}
	}
	return false
}
