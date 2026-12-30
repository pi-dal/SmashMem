package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestWorkspaceIsolation(t *testing.T) {
	srv, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srv.Stop)

	ctx := context.Background()
	pool, cleanup, err := srv.Schema(ctx)
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	t.Cleanup(cleanup)

	s := store.New(pool, "ws-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	// 1. Seed two threads from different workspaces with M0 projections.
	seedThread := func(threadID, srcID, projID, ws, body string) {
		t.Helper()
		raw := []byte(body)
		if err := s.PG().PutSource(ctx, s.Scope(), srcID, raw); err != nil {
			t.Fatalf("PutSource %s: %v", srcID, err)
		}
		if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
			ID:          projID,
			Source:      srcID,
			Start:       0,
			End:         len(raw),
			Body:        body,
			BranchState: pgstore.BranchActive,
		}); err != nil {
			t.Fatalf("PutProjection %s: %v", projID, err)
		}
		if err := s.UpsertThread(ctx, store.Thread{
			ThreadID:      threadID,
			SourceKind:    "agy",
			SourceID:      srcID,
			SessionID:     "sess-" + threadID,
			Title:         threadID,
			Workspace:     ws,
			TurnCount:     1,
			ArtifactCount: 1,
			StartedAt:     time.Now().UTC(),
			UpdatedAt:     time.Now().UTC(),
		}); err != nil {
			t.Fatalf("UpsertThread %s: %v", threadID, err)
		}
	}

	wsSmash := "/Users/dev/Developer/SmashMem"
	wsBio := "/Users/dev/Developer/BioChemistry"
	seedThread("th-smash", "src-smash", "proj-smash", wsSmash, "repeatable_token smashmem closure isolation")
	seedThread("th-bio", "src-bio", "proj-bio", wsBio, "repeatable_token biochemistry enzyme chorus")

	// Memory 1: Workspace inferred automatically from manifest projection -> sm_threads.
	mSmash, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:          "mem-smash",
		Title:        "SmashMem Isolation",
		Body:         "repeatable_token use REPEATABLE READ in SmashMem",
		UnitType:     "decision",
		ProjectionID: "proj-smash",
	})
	if err != nil {
		t.Fatalf("AddMemory smash: %v", err)
	}
	if mSmash.Workspace != wsSmash {
		t.Fatalf("expected inferred workspace %q, got %q", wsSmash, mSmash.Workspace)
	}

	// Memory 2: Workspace inferred from ThreadID -> sm_threads.
	mBio, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:          "mem-bio",
		Title:        "Bio Chorus Render",
		Body:         "repeatable_token render 4K enzyme chorus",
		UnitType:     "fact",
		ThreadID:     "th-bio",
		ProjectionID: "proj-bio",
	})
	if err != nil {
		t.Fatalf("AddMemory bio: %v", err)
	}
	if mBio.Workspace != wsBio {
		t.Fatalf("expected thread workspace %q, got %q", wsBio, mBio.Workspace)
	}

	// Memory 3: Explicit workspace passed directly on standalone authored memory (subdirectory of SmashMem).
	mSub, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:       "mem-smash-sub",
		Title:     "SmashMem MCP Lite",
		Body:      "repeatable_token expose 4 compact MCP tools",
		UnitType:  "decision",
		Workspace: wsSmash + "/internal/mcp",
	})
	if err != nil {
		t.Fatalf("AddMemory sub: %v", err)
	}
	if mSub.Workspace != wsSmash+"/internal/mcp" {
		t.Fatalf("expected explicit workspace, got %q", mSub.Workspace)
	}

	// 2. ListMemoriesWithOpts isolates to SmashMem workspace (including subdirectory), excluding BioChemistry!
	gotList, err := s.ListMemoriesWithOpts(ctx, store.ListMemoriesOptions{
		Workspace: wsSmash,
		Limit:     10,
	})
	if err != nil {
		t.Fatalf("ListMemoriesWithOpts list: %v", err)
	}
	if len(gotList) != 2 {
		t.Fatalf("expected 2 SmashMem memories, got %d: %+v", len(gotList), gotList)
	}
	for _, m := range gotList {
		if m.Doc == "mem-bio" {
			t.Fatalf("cross-workspace memory mem-bio leaked into SmashMem recall")
		}
	}

	// FTS query with Workspace filter also excludes BioChemistry even though both match repeatable_token.
	gotSearch, err := s.ListMemoriesWithOpts(ctx, store.ListMemoriesOptions{
		Query:     "repeatable_token",
		Workspace: wsSmash,
		Limit:     10,
	})
	if err != nil {
		t.Fatalf("ListMemoriesWithOpts search: %v", err)
	}
	if len(gotSearch) != 2 {
		t.Fatalf("expected 2 SmashMem FTS hits, got %d", len(gotSearch))
	}

	// AllWorkspaces=true returns all 3.
	gotAll, err := s.ListMemoriesWithOpts(ctx, store.ListMemoriesOptions{
		Query:         "repeatable_token",
		Workspace:     wsSmash,
		AllWorkspaces: true,
		Limit:         10,
	})
	if err != nil {
		t.Fatalf("ListMemoriesWithOpts all: %v", err)
	}
	if len(gotAll) != 3 {
		t.Fatalf("expected 3 memories with AllWorkspaces=true, got %d", len(gotAll))
	}

	// 3. SearchM0Paged with Workspace filter excludes BioChemistry M0 projections.
	m0Res, err := s.SearchM0Paged(ctx, store.M0SearchRequest{
		Query:     "repeatable_token",
		Workspace: wsSmash,
		Limit:     10,
	})
	if err != nil {
		t.Fatalf("SearchM0Paged workspace: %v", err)
	}
	if len(m0Res.Hits) != 1 || m0Res.Hits[0].ProjectionID != "proj-smash" {
		t.Fatalf("expected only proj-smash in workspace M0 search, got %+v", m0Res.Hits)
	}
}
