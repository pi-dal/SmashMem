package main

import (
	"context"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/egoist/mygo/ui"
	"github.com/pi-dal/smashmem/internal/api"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestDesktopAgentHitKanbanAndThreadTraceCalls(t *testing.T) {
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

	s := store.New(pool, "desktop-trace-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	// Seed a workspace memory + two sessions:
	// 1. claude:trace-1 (invoked SmashMem via MCP smash_recall + live hit telemetry)
	// 2. codex:plain-1  (did NOT invoke SmashMem)
	_, err = s.AddMemory(ctx, store.AddMemoryInput{
		Doc:       "mem-rr-gate",
		Title:     "REPEATABLE READ Closure Gate",
		Body:      "Run every Cl_T closure check inside a REPEATABLE READ transaction.",
		UnitType:  "decision",
		Workspace: "/projects/SmashMem",
		Origin:    "test",
	})
	if err != nil {
		t.Fatalf("AddMemory: %v", err)
	}

	l1 := "[user step=1] Verify closure isolation in internal/mcp\n"
	l2 := "[tool_call step=2] smash_recall {\"query\":\"REPEATABLE READ\",\"workspace\":\"/projects/SmashMem\"}\n"
	l3 := "[tool_return step=3] [smash_recall] 1 memories (workspace=/projects/SmashMem)\n1. mem-rr-gate [decision] REPEATABLE READ Closure Gate (closure:ok)\n"
	l4 := "[assistant step=4] Confirmed `mem-rr-gate` requires REPEATABLE READ snapshot isolation.\n"
	raw1 := []byte(l1 + l2 + l3 + l4)
	_ = s.PG().PutSource(ctx, s.Scope(), "src-claude-t1", raw1)
	o1 := len(l1)
	o2 := o1 + len(l2)
	o3 := o2 + len(l3)
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-t1-1", Source: "src-claude-t1", Start: 0, End: o1, Body: l1})
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-t1-2", Source: "src-claude-t1", Start: o1, End: o2, Body: l2})
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-t1-3", Source: "src-claude-t1", Start: o2, End: o3, Body: l3})
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-t1-4", Source: "src-claude-t1", Start: o3, End: len(raw1), Body: l4})

	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-claude-t1", pgstore.HGArtifact{ID: "a-t1-1", Kind: pgstore.HGMessage, Step: 1, Body: "Verify closure isolation in internal/mcp", ProjectionID: "p-t1-1"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-claude-t1", pgstore.HGArtifact{ID: "a-t1-2", Kind: pgstore.HGToolCall, Step: 2, Body: `smash_recall {"query":"REPEATABLE READ","workspace":"/projects/SmashMem"}`, ProjectionID: "p-t1-2"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-claude-t1", pgstore.HGArtifact{ID: "a-t1-3", Kind: pgstore.HGToolReturn, Step: 3, Body: "[smash_recall] 1 memories (workspace=/projects/SmashMem)\n1. mem-rr-gate [decision] REPEATABLE READ Closure Gate (closure:ok)", ProjectionID: "p-t1-3"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-claude-t1", pgstore.HGArtifact{ID: "a-t1-4", Kind: pgstore.HGMessage, Step: 4, Body: "Confirmed `mem-rr-gate` requires REPEATABLE READ snapshot isolation.", ProjectionID: "p-t1-4"})

	now := time.Now().UTC()
	_ = s.UpsertThread(ctx, store.Thread{
		ThreadID: "claude:trace-1", SourceKind: "claude", SourceID: "src-claude-t1", SessionID: "sess-claude-t1",
		Title: "Verify closure isolation in internal/mcp", Workspace: "/projects/SmashMem",
		TurnCount: 2, ArtifactCount: 4, StartedAt: now.Add(-4 * time.Minute), UpdatedAt: now,
	})

	raw2 := []byte("[user step=1] Fix typo in README\n[assistant step=2] Fixed typo.\n")
	_ = s.PG().PutSource(ctx, s.Scope(), "src-codex-p1", raw2)
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-p1-1", Source: "src-codex-p1", Start: 0, End: 33, Body: string(raw2[:33])})
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-p1-2", Source: "src-codex-p1", Start: 33, End: len(raw2), Body: string(raw2[33:])})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-codex-p1", pgstore.HGArtifact{ID: "a-p1-1", Kind: pgstore.HGMessage, Step: 1, Body: "Fix typo in README", ProjectionID: "p-p1-1"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-codex-p1", pgstore.HGArtifact{ID: "a-p1-2", Kind: pgstore.HGMessage, Step: 2, Body: "Fixed typo.", ProjectionID: "p-p1-2"})
	_ = s.UpsertThread(ctx, store.Thread{
		ThreadID: "codex:plain-1", SourceKind: "codex", SourceID: "src-codex-p1", SessionID: "sess-codex-p1",
		Title: "Fix typo in README", Workspace: "/projects/Docs",
		TurnCount: 1, ArtifactCount: 2, StartedAt: now.Add(-6 * time.Minute), UpdatedAt: now.Add(-5 * time.Minute),
	})

	// Seed structured AgentHit events across Kanban lanes
	_, _ = s.RecordAgentHit(ctx, store.AgentHitInput{
		Agent: "claude", Transport: "mcp", Action: "smash_recall", Outcome: "hit",
		Workspace: "/projects/SmashMem", ThreadID: "claude:trace-1",
		Query: "REPEATABLE READ", MatchedDocs: []string{"mem-rr-gate"}, PayloadBytes: 428, DurationMs: 3.4,
	})
	_, _ = s.RecordAgentHit(ctx, store.AgentHitInput{
		Agent: "agy", Transport: "mcp", Action: "smash_raw", Outcome: "hit",
		Workspace: "/projects/SmashMem", Query: "pgstore gate", MatchedDocs: []string{"p-t1-1"}, PayloadBytes: 312, DurationMs: 4.1,
	})
	_, _ = s.RecordAgentHit(ctx, store.AgentHitInput{
		Agent: "codex", Transport: "gateway", Action: "smash_recall", Outcome: "empty",
		Workspace: "/projects/Docs", Query: "Fix typo in README", PayloadBytes: 0, DurationMs: 1.1,
	})
	_, _ = s.RecordAgentHit(ctx, store.AgentHitInput{
		Agent: "opencode", Transport: "gateway", Action: "capture", Outcome: "captured",
		Workspace: "/projects/SmashMem", Query: "Explain hyperedges", MatchedDocs: []string{"magpie-opencode-1"}, PayloadBytes: 640, DurationMs: 5.9,
	})
	// Seed multi-day cadence so the 7-day vertical bar strip reflects multi-day activity
	_, _ = pool.Exec(ctx, `
		INSERT INTO sm_agent_hits (scope, agent, transport, action, lane, outcome, workspace, query, matched_docs, payload_bytes, duration_ms, created_at)
		VALUES
			($1, 'claude', 'mcp', 'smash_recall', 'verified', 'hit', '/projects/SmashMem', 'snapshot isolation', ARRAY['mem-rr-gate'], 410, 3.1, now() - interval '3 days'),
			($1, 'claude', 'mcp', 'smash_trace', 'trace', 'hit', '/projects/SmashMem', 'mem-rr-gate', ARRAY['mem-rr-gate'], 290, 2.8, now() - interval '2 days'),
			($1, 'agy', 'mcp', 'smash_recall', 'verified', 'hit', '/projects/SmashMem', 'pgstore closure', ARRAY['mem-rr-gate'], 380, 3.6, now() - interval '1 day'),
			($1, 'codex', 'mcp', 'smash_raw', 'trace', 'hit', '/projects/SmashMem', 'hyperedge step', ARRAY['p-t1-1'], 260, 2.4, now() - interval '1 day')
	`, s.Scope())

	cfg := config.Default()
	imp := importers.NewManager(s, cfg.Sources)
	llmSvc := llm.New(s, cfg.LLM)
	ts := httptest.NewServer(api.New(cfg, s, imp, llmSvc, "16.15").Handler())
	t.Cleanup(ts.Close)

	a := newApplication(ts.URL)
	a.skillRoot = t.TempDir()
	tt := ui.NewTester(a.view, 1280, 780)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	tt.SetDark(false)
	a.refreshAll()
	waitCondition(t, tt, func() bool { return a.online })

	captureDir := os.Getenv("SMASHMEM_CAPTURE_DIR")

	// 1. Navigate to Agents page -> verify Masking-style Bézier Flow Stage + Flowing Call Stream + Connected 5-Step Pipeline render in Light & Dark!
	a.selectPage(pageAgents)
	waitCondition(t, tt, func() bool { return len(a.agentHitFeed.Hits) >= 4 })
	if a.agentHitFeed.Hits[0].CreatedAt.Before(a.agentHitFeed.Hits[len(a.agentHitFeed.Hits)-1].CreatedAt) {
		t.Fatalf("expected agentHitFeed.Hits ordered chronologically newest-first, got first=%v last=%v",
			a.agentHitFeed.Hits[0].CreatedAt, a.agentHitFeed.Hits[len(a.agentHitFeed.Hits)-1].CreatedAt)
	}
	tt.Frame()

	for _, expected := range []string{
		"Agent memory flow",
		"Cl_T Closure · D",
		"M0 / E Trace",
		"0-Hit / Withheld",
		"Writes & Capture",
		"Workspace Gate",
		"mem-rr-gate",
	} {
		if !tt.HasText(expected) {
			t.Fatalf("Agents Flow view missing expected text %q", expected)
		}
	}
	checkSurface(t, tt, "agents-kanban-light", false)
	savePNG(t, captureDir, "desktop-agents-kanban-light.png", tt)
	tt.SetDark(true)
	tt.Frame()
	checkSurface(t, tt, "agents-kanban-dark", true)
	savePNG(t, captureDir, "desktop-agents-kanban-dark.png", tt)

	// 2. Navigate to Threads directory -> verify SmashMem call badge appears on claude:trace-1!
	tt.SetDark(false)
	a.selectPage(pageThreads)
	waitCondition(t, tt, func() bool { return len(a.threads) == 2 })
	tt.Frame()
	if !tt.HasText("SmashMem · 1 call") {
		t.Fatalf("Threads directory should badge thread that called SmashMem")
	}
	savePNG(t, captureDir, "desktop-threads-list-light.png", tt)

	// 3. Open claude:trace-1 execution trace -> verify connected 4-stage SmashMem trace pipeline & step badge!
	var traceThread, plainThread store.Thread
	for _, th := range a.threads {
		if th.ThreadID == "claude:trace-1" {
			traceThread = th
		} else if th.ThreadID == "codex:plain-1" {
			plainThread = th
		}
	}
	a.navigate(location{page: pageThreads, thread: &traceThread})
	waitCondition(t, tt, func() bool { return a.threadVerified && len(a.threadSteps) == 4 })
	tt.Frame()

	for _, expected := range []string{
		"SmashMem · 1 call",
		"SmashMem calls in this trace",
		"Workspace Gate",
		"Cl_T / M0 Gate",
		"mem-rr-gate",
	} {
		if !tt.HasText(expected) {
			t.Fatalf("Active thread trace missing expected SmashMem pipeline indicator %q", expected)
		}
	}
	checkSurface(t, tt, "thread-trace-called-light", false)
	savePNG(t, captureDir, "desktop-thread-trace-called-light.png", tt)
	tt.SetDark(true)
	tt.Frame()
	checkSurface(t, tt, "thread-trace-called-dark", true)
	savePNG(t, captureDir, "desktop-thread-trace-called-dark.png", tt)

	// 4. Open codex:plain-1 execution trace -> verify honest "No SmashMem calls" indicator!
	tt.SetDark(false)
	a.navigate(location{page: pageThreads, thread: &plainThread})
	waitCondition(t, tt, func() bool { return a.threadVerified && len(a.threadSteps) == 2 })
	tt.Frame()
	if !tt.HasText("No SmashMem calls") {
		t.Fatalf("Thread without SmashMem invocation should explicitly show 'No SmashMem calls'")
	}

	// 5. Verify 1040x680 minimum window width + live motion clock + concurrent refreshAgents & shutdown() under -race!
	tt.SetSize(1040, 680)
	tt.SetPreferences(ui.Preferences{ReduceMotion: false})
	a.startLiveActivityPoller()
	a.selectPage(pageAgents)
	a.agentHitAgent = "claude"
	a.refreshCurrentPage()
	a.agentHitAgent = ""
	a.refreshCurrentPage()
	waitCondition(t, tt, func() bool { return len(a.agentHitFeed.Hits) >= 4 })
	tt.Frame()
	checkSurface(t, tt, "agents-flow-1040x680", false)
	a.shutdown()
}
