package llm_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestDistillRejectsEphemeralStatusNoiseAndAcceptsDurableDecisions(t *testing.T) {
	ctx := context.Background()
	s := openLLMTestStore(t, "feynman-ephemeral")

	line1 := "[user step=1] Verify worker_pool retry policy and report.\n"
	line2 := "[assistant step=2] Focused verification passed with 18/18 tests. Decision: keep retry_backoff_ms=500 for worker_pool so burst retries never saturate PostgreSQL.\n"
	raw := []byte(line1 + line2)
	if err := s.PG().PutSource(ctx, s.Scope(), "src-eph-1", raw); err != nil {
		t.Fatal(err)
	}
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-eph-1", Source: "src-eph-1", Start: 0, End: len(line1), Body: line1})
	_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-eph-2", Source: "src-eph-1", Start: len(line1), End: len(raw), Body: line2})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-eph-1", pgstore.HGArtifact{ID: "a-eph-1", Kind: pgstore.HGMessage, Step: 1, Body: line1, ProjectionID: "p-eph-1"})
	_ = s.PG().PutArtifact(ctx, s.Scope(), "sess-eph-1", pgstore.HGArtifact{ID: "a-eph-2", Kind: pgstore.HGMessage, Step: 2, Body: line2, ProjectionID: "p-eph-2"})
	_ = s.UpsertThread(ctx, store.Thread{
		ThreadID: "pi:eph-1", SourceKind: "pi", SourceID: "src-eph-1", SessionID: "sess-eph-1",
		Title: "Verify worker_pool retry policy", Workspace: "/Users/dev/RepoA",
		TurnCount: 2, ArtifactCount: 2, UpdatedAt: time.Now(),
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]any{
			"choices": []map[string]any{{
				"message": map[string]string{
					"content": `[
						{"title":"Focused verification passed","body":"Focused verification passed with 18/18 tests.","unit_type":"fact","evidence_ids":["p-eph-2"]},
						{"title":"Exact reply completed","body":"Assistant complied with exact reply request.","unit_type":"fact","evidence_ids":["p-eph-2"]},
						{"title":"Worker pool retry backoff policy","body":"Keep retry_backoff_ms=500 for worker_pool so burst retries never saturate PostgreSQL.","unit_type":"decision","evidence_ids":["p-eph-2"]}
					]`,
				},
			}},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	svc := llm.New(s, config.LLMConfig{Enabled: true, BaseURL: srv.URL, APIKey: "test", Model: "catsco/deepseek-flash"})
	props, err := svc.DistillThread(ctx, "pi:eph-1")
	if err != nil {
		t.Fatalf("DistillThread: %v", err)
	}
	if len(props) != 1 {
		t.Fatalf("expected only 1 durable proposal (2 ephemeral noise items rejected), got %d: %+v", len(props), props)
	}
	if props[0].UnitType != "decision" {
		t.Fatalf("expected decision proposal, got %+v", props[0])
	}
}

func TestSuggestLinksBlocksCrossWorkspaceClosureEdges(t *testing.T) {
	ctx := context.Background()
	s := openLLMTestStore(t, "feynman-crossws")

	// Seed threads in two distinct workspaces so memories have explicit workspaces.
	for _, tc := range []struct {
		tid, sid, sess, ws string
	}{
		{"pi:ws-a", "src-ws-a", "sess-ws-a", "/Users/dev/ProjectAlpha"},
		{"pi:ws-b", "src-ws-b", "sess-ws-b", "/Users/dev/ProjectBeta"},
	} {
		raw := []byte("workspace " + tc.ws + "\n")
		_ = s.PG().PutSource(ctx, s.Scope(), tc.sid, raw)
		_ = s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{ID: "p-" + tc.sid, Source: tc.sid, Start: 0, End: len(raw), Body: string(raw)})
		_ = s.UpsertThread(ctx, store.Thread{
			ThreadID: tc.tid, SourceKind: "pi", SourceID: tc.sid, SessionID: tc.sess,
			Title: tc.ws, Workspace: tc.ws, TurnCount: 1, ArtifactCount: 1, UpdatedAt: time.Now(),
		})
	}

	memA, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:          "mem-alpha-lease",
		Title:        "Cluster sync lease_ttl_seconds in ProjectAlpha",
		Body:         "ProjectAlpha requires lease_ttl_seconds=30 for cluster_sync_worker.",
		UnitType:     "decision",
		ThreadID:     "pi:ws-a",
		Workspace:    "/Users/dev/ProjectAlpha",
		ProjectionID: "p-src-ws-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	memB, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:          "mem-beta-lease",
		Title:        "Cluster sync lease_ttl_seconds in ProjectBeta",
		Body:         "Instead of lease_ttl_seconds=30, set lease_ttl_seconds=120 for cluster_sync_worker; requires lease_ttl_seconds prerequisite.",
		UnitType:     "decision",
		ThreadID:     "pi:ws-b",
		Workspace:    "/Users/dev/ProjectBeta",
		ProjectionID: "p-src-ws-b",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Even offline or with LLM proposing a cross-workspace corrects/requires link, cross-workspace links must be rejected.
	offlineSvc := llm.New(s, config.LLMConfig{Enabled: false})
	props, err := offlineSvc.SuggestLinks(ctx, memB.Doc)
	if err != nil {
		t.Fatalf("offline SuggestLinks: %v", err)
	}
	for _, p := range props {
		if p.LinkDst == memA.Doc {
			t.Fatalf("cross-workspace link between ProjectBeta and ProjectAlpha must be blocked, got %+v", p)
		}
	}
}
