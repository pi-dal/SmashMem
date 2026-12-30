package store_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestLibraryM0AndArtifactsEMeaningfulNamingAndDiversification(t *testing.T) {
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

	s := store.New(pool, "naming-graph-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	// 1. Seed an agy subagent thread that had an initial unsuffixed base source
	// (src-agy-<uuid>) superseded by a newer snapshot (src-agy-<uuid>-474b44ae),
	// AND whose stored sm_threads.title is still a legacy raw UUID.
	agyUUID := "cb6e2249-a6c9-494a-adfc-30b39181bad2"
	supersededBaseSrc := "src-agy-" + agyUUID
	headAgySrc := "src-agy-" + agyUUID + "-474b44ae"
	if err := s.PG().PutSource(ctx, s.Scope(), supersededBaseSrc, []byte("old v1 payload")); err != nil {
		t.Fatal(err)
	}
	agyTranscript := "[tool_call step=1] run_command {\"CommandLine\":\"cd /Users/dev/SmashMem && go test ./pgstore\"}\n" +
		"[tool_return step=2] Command exited with code 0.\n\nCommand output:\nok github.com/buildsense-ai/pledge-mem/pgstore 1.1s\n" +
		"[assistant step=3] Verified closure SQL least-privilege isolation across all 34 gate cells.\n"
	if err := s.PG().PutSource(ctx, s.Scope(), headAgySrc, []byte(agyTranscript)); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		pid := fmt.Sprintf("proj-agy-%d", i)
		if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
			ID: pid, Source: headAgySrc, Start: 0, End: len(agyTranscript), Body: agyTranscript,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PG().PutArtifact(ctx, s.Scope(), "sess-agy-1", pgstore.HGArtifact{
		ID: "art-agy-1", Kind: pgstore.HGToolCall, Step: 1,
		Body: `run_command {"CommandLine":"cd /Users/dev/SmashMem && go test ./pgstore"}`, ProjectionID: "proj-agy-1",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().PutArtifact(ctx, s.Scope(), "sess-agy-1", pgstore.HGArtifact{
		ID: "art-agy-2", Kind: pgstore.HGToolReturn, Step: 2,
		Body: "Command exited with code 0.\n\nCommand output:\nok github.com/buildsense-ai/pledge-mem/pgstore 1.1s", ProjectionID: "proj-agy-2",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().PutArtifact(ctx, s.Scope(), "sess-agy-1", pgstore.HGArtifact{
		ID: "art-agy-3", Kind: pgstore.HGMessage, Step: 3,
		Body: "Verified closure SQL least-privilege isolation across all 34 gate cells.", ProjectionID: "proj-agy-3",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PG().AppendHyperedge(ctx, s.Scope(), "sess-agy-1", pgstore.Hyperedge{
		ID: "he-agy-1", Step: 1, Out: []string{"art-agy-1"},
		FnEdges: []pgstore.FnEdge{{CallID: "art-agy-1", ReturnID: "art-agy-2"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertThread(ctx, store.Thread{
		ThreadID:      "agy:" + agyUUID,
		SourceKind:    "agy",
		SourceID:      headAgySrc,
		SessionID:     "sess-agy-1",
		Title:         agyUUID, // legacy raw UUID!
		Workspace:     "/Users/dev/SmashMem",
		TurnCount:     3,
		ArtifactCount: 3,
		UpdatedAt:     time.Now().Add(-2 * time.Minute),
		Metadata:      map[string]any{"agent_name": "verifier"},
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Seed a newer pi session with 8 steps (mix of noisy read_file/edit JSON & boilerplate outputs)
	// to verify both human-readable Artifact labels AND multi-session diversification.
	piSrc := "src-pi-noisy-session-12345678"
	piRaw := []byte("pi transcript payload")
	if err := s.PG().PutSource(ctx, s.Scope(), piSrc, piRaw); err != nil {
		t.Fatal(err)
	}
	piArts := []struct {
		kind pgstore.HGKind
		body string
	}{
		{pgstore.HGMessage, "Refactor desktop Library and Artifacts views"},
		{pgstore.HGToolCall, `read_file {"Path":"/Users/dev/SmashMem/cmd/smashmem-desktop/view_library.go"}`},
		{pgstore.HGToolReturn, "Showing lines 1-80 of 125\npackage main\nfunc collectionPath() {}"},
		{pgstore.HGToolCall, `read_file {"Path":"/Users/dev/SmashMem/internal/store/graph3.go"}`},
		{pgstore.HGToolReturn, "Showing lines 1-80 of 758\npackage store"},
		{pgstore.HGToolCall, `edit_file {"Edits":[{"Replacement":"new code","Target":"old code"}],"Path":"/Users/dev/SmashMem/cmd/smashmem-desktop/view_library.go"}`},
		{pgstore.HGToolReturn, "Applied 2 edits (2 replacements) in /Users/dev/SmashMem/cmd/smashmem-desktop/view_library.go (+14/-4 lines)."},
		{pgstore.HGMessage, "## Summary\nUpdated **Library** and **Artifacts** naming cleanly."},
	}
	for i, pa := range piArts {
		pid := fmt.Sprintf("proj-pi-%d", i+1)
		aid := fmt.Sprintf("art-pi-%d", i+1)
		if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
			ID: pid, Source: piSrc, Start: 0, End: len(piRaw), Body: string(piRaw),
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.PG().PutArtifact(ctx, s.Scope(), "sess-pi-1", pgstore.HGArtifact{
			ID: aid, Kind: pa.kind, Step: i + 1, Body: pa.body, ProjectionID: pid,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, pair := range []struct {
		step     int
		call, rt string
	}{
		{2, "art-pi-2", "art-pi-3"},
		{4, "art-pi-4", "art-pi-5"},
		{6, "art-pi-6", "art-pi-7"},
	} {
		if err := s.PG().AppendHyperedge(ctx, s.Scope(), "sess-pi-1", pgstore.Hyperedge{
			ID:      fmt.Sprintf("he-pi-%d", pair.step),
			Step:    pair.step,
			Out:     []string{pair.call},
			FnEdges: []pgstore.FnEdge{{CallID: pair.call, ReturnID: pair.rt}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.UpsertThread(ctx, store.Thread{
		ThreadID:      "pi:noisy-1",
		SourceKind:    "pi",
		SourceID:      piSrc,
		SessionID:     "sess-pi-1",
		Title:         "Refactor desktop Library and Artifacts views",
		Workspace:     "/Users/dev/SmashMem",
		TurnCount:     8,
		ArtifactCount: 8,
		UpdatedAt:     time.Now().Add(-1 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	// --- Test A: Library (M0) ---
	libOpt := store.DefaultGraphOptions()
	libOpt.IncludeD, libOpt.IncludeE, libOpt.IncludeM0 = false, false, true
	libOpt.IncludeOverlays = []string{"__none__"}
	libGraph, err := s.BuildThreeLayerGraph(ctx, libOpt)
	if err != nil {
		t.Fatalf("BuildThreeLayerGraph(M0): %v", err)
	}
	if len(libGraph.Nodes) != 2 {
		t.Fatalf("expected superseded base src-agy-<uuid> omitted (leaving 2 head sources), got %d: %+v", len(libGraph.Nodes), libGraph.Nodes)
	}
	var agyNode store.GraphNode
	for _, n := range libGraph.Nodes {
		if n.RawID == supersededBaseSrc {
			t.Fatalf("superseded unsuffixed base source leaked into Library: %+v", n)
		}
		if n.RawID == headAgySrc {
			agyNode = n
		}
	}
	if agyNode.Label == agyUUID || strings.Contains(agyNode.Label, agyUUID) {
		t.Errorf("Library M0 leaked raw UUID as label: %q", agyNode.Label)
	}
	if !strings.Contains(agyNode.Label, "@verifier") {
		t.Errorf("expected Library M0 fallback label to surface @verifier role, got %q", agyNode.Label)
	}
	if !strings.Contains(agyNode.Subtitle, "SmashMem") {
		t.Errorf("expected Library M0 subtitle to include workspace SmashMem, got %q", agyNode.Subtitle)
	}

	// ThreadPage & GetThread must also clean legacy raw-UUID thread titles.
	thCheck, _, err := s.GetThread(ctx, "agy:"+agyUUID)
	if err != nil {
		t.Fatal(err)
	}
	if thCheck.Title == agyUUID {
		t.Errorf("GetThread returned raw UUID title %q", thCheck.Title)
	}

	// --- Test B: Artifacts (E) ---
	artOpt := store.DefaultGraphOptions()
	artOpt.IncludeD, artOpt.IncludeE, artOpt.IncludeM0 = false, true, false
	artOpt.IncludeOverlays = []string{"__none__"}
	artOpt.LimitPerLayer = 6
	artGraph, err := s.BuildThreeLayerGraph(ctx, artOpt)
	if err != nil {
		t.Fatalf("BuildThreeLayerGraph(E): %v", err)
	}
	seenSessions := map[string]bool{}
	for _, n := range artGraph.Nodes {
		sess, _ := n.Properties["session_id"].(string)
		seenSessions[sess] = true
		// Must never show raw JSON {"Edits": or wrapper boilerplate "Command exited with code 0." / "Showing lines 1-80"
		if strings.Contains(n.Label, `{"Edits"`) || strings.Contains(n.Label, `{"CommandLine"`) ||
			strings.HasPrefix(n.Label, "Command exited with code 0") || strings.HasPrefix(n.Label, "Showing lines ") {
			t.Errorf("Artifact %s has raw JSON or wrapper boilerplate label: %q", n.ID, n.Label)
		}
		if !strings.Contains(n.Subtitle, "SmashMem") {
			t.Errorf("Artifact %s subtitle missing workspace/session context: %q", n.ID, n.Subtitle)
		}
	}
	if !seenSessions["sess-pi-1"] || !seenSessions["sess-agy-1"] {
		t.Errorf("expected Artifacts LimitPerLayer=6 to diversify across both sess-pi-1 and sess-agy-1, got sessions=%v nodes=%+v", seenSessions, artGraph.Nodes)
	}

	// Fetch all 11 artifacts to inspect specific formatted labels.
	artOpt.LimitPerLayer = 20
	allArtGraph, err := s.BuildThreeLayerGraph(ctx, artOpt)
	if err != nil {
		t.Fatal(err)
	}
	byRaw := map[string]store.GraphNode{}
	for _, n := range allArtGraph.Nodes {
		byRaw[n.RawID] = n
	}
	if got := byRaw["art-pi-6"].Label; !strings.Contains(got, "edit_file") || !strings.Contains(got, "view_library.go") {
		t.Errorf("art-pi-6 (edit_file) label = %q, want edit_file + view_library.go", got)
	}
	if got := byRaw["art-agy-1"].Label; !strings.Contains(got, "run_command") || !strings.Contains(got, "go test ./pgstore") || strings.Contains(got, "cd /Users/dev") {
		t.Errorf("art-agy-1 (run_command) label = %q, want stripped cd prefix + go test ./pgstore", got)
	}
	if got := byRaw["art-agy-2"].Label; !strings.Contains(got, "pgstore") || strings.HasPrefix(got, "Command exited") {
		t.Errorf("art-agy-2 (tool_return) label = %q, want actual command output line instead of Command exited boilerplate", got)
	}
}
