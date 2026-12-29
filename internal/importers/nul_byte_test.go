package importers_test

import (
	"context"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestImporterSanitizesNulBytesForPostgresText(t *testing.T) {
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

	s := store.New(pool, "nul-byte-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	raw := []byte("{\"msg\":\"hello\x00world\"}\n")
	mgr := importers.NewManager(s, config.SourcesConfig{})
	err = mgr.IngestSession(ctx, &importers.NormalizedSession{
		ThreadID:   "nul-1",
		SourceKind: "pi",
		Title:      "Binary tool output with NUL",
		Workspace:  "/tmp/ws",
		StartedAt:  time.Now(),
		UpdatedAt:  time.Now(),
		RawBody:    raw,
		Turns: []importers.Turn{
			{Step: 1, Role: "user", Kind: pgstore.HGMessage, Body: "Check output"},
			{Step: 2, Role: "tool_return", Kind: pgstore.HGToolReturn, Body: "before\x00after", Entities: []string{"ent\x00name"}},
		},
	})
	if err != nil {
		t.Fatalf("IngestSession failed on NUL byte: %v", err)
	}
}
