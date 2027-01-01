package syncer_test

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/store"
	"github.com/pi-dal/smashmem/internal/syncer"
)

func openSyncTestStores(t *testing.T, scope string) (*store.Store, *store.Store) {
	t.Helper()
	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srvPG.Stop)
	ctx := context.Background()
	poolA, cleanA, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanA)
	poolB, cleanB, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanB)
	sA := store.New(poolA, scope)
	sB := store.New(poolB, scope)
	if err := sA.Migrate(ctx); err != nil {
		t.Fatalf("Migrate A: %v", err)
	}
	if err := sB.Migrate(ctx); err != nil {
		t.Fatalf("Migrate B: %v", err)
	}
	return sA, sB
}

func TestSyncChunkedSourcesBundleV3RoundTripAndLegacyRejection(t *testing.T) {
	ctx := context.Background()
	sA, sB := openSyncTestStores(t, "sync-chunk-scope")

	// Write two >=64KiB versions sharing chunk 0 and chunk 1 in sA.
	v1 := make([]byte, 140*1024)
	for i := range v1 {
		v1[i] = byte('A' + ((i*31 + i/257) % 26))
	}
	v2 := append(append([]byte(nil), v1...), []byte("\n[turn-tail] verified cross-device sync chunk tail\n")...)

	if err := sA.PG().PutSource(ctx, sA.Scope(), "src-chunk-v1", v1); err != nil {
		t.Fatal(err)
	}
	if err := sA.PG().PutSource(ctx, sA.Scope(), "src-chunk-v2", v2); err != nil {
		t.Fatal(err)
	}
	if err := sA.PG().WithdrawSource(ctx, sA.Scope(), "src-chunk-v1"); err != nil {
		t.Fatal(err)
	}
	if err := sA.PG().PutProjection(ctx, sA.Scope(), pgstore.Projection{
		ID: "p-v2-cross", Source: "src-chunk-v2",
		Start: pgstore.DefaultSourceChunkSize - 20, End: pgstore.DefaultSourceChunkSize + 40,
		Body: "sync cross chunk projection",
	}); err != nil {
		t.Fatal(err)
	}

	svcA := syncer.New(sA, config.SyncConfig{DeviceID: "dev-a"})
	svcB := syncer.New(sB, config.SyncConfig{DeviceID: "dev-b"})

	bundle, err := svcA.ExportBundle(ctx)
	if err != nil {
		t.Fatalf("ExportBundle(chunked): %v", err)
	}
	if bundle.Version != syncer.BundleVersionChunkedSources {
		t.Fatalf("expected BundleVersionChunkedSources %d for chunked sources, got %d", syncer.BundleVersionChunkedSources, bundle.Version)
	}
	if len(bundle.SourceChunks) == 0 || len(bundle.SourceManifests) == 0 {
		t.Fatalf("expected deduplicated SourceChunks and SourceManifests in v3 bundle, got chunks=%d manifests=%d",
			len(bundle.SourceChunks), len(bundle.SourceManifests))
	}
	// Ensure no placeholder body was exported on chunked SourceRows.
	for _, sr := range bundle.Sources {
		if sr.StorageMode == pgstore.SourceStorageChunked && len(sr.Body) != 0 {
			t.Fatalf("chunked SourceRow %s must not carry placeholder body (%d B)", sr.SourceID, len(sr.Body))
		}
	}

	// Downgrading version to v2 with chunked sources must be rejected fail-closed.
	badV2 := bundle
	badV2.Version = syncer.BundleVersionCompactVis
	if _, err := svcB.ApplyBundle(ctx, badV2); err == nil {
		t.Fatalf("expected v2 bundle carrying chunked sources to be rejected")
	}

	// Valid v3 ApplyBundle merges into sB with exact bytes, dedup chunks, withdrawn flag, and verifiable projection.
	if _, err := svcB.ApplyBundle(ctx, bundle); err != nil {
		t.Fatalf("ApplyBundle(v3): %v", err)
	}
	got1, wd1, err := sB.PG().GetSourceBody(ctx, sB.Scope(), "src-chunk-v1")
	if err != nil || !wd1 || !bytes.Equal(got1, v1) {
		t.Fatalf("synced src-chunk-v1 mismatch: len=%d wd=%v err=%v", len(got1), wd1, err)
	}
	got2, wd2, err := sB.PG().GetSourceBody(ctx, sB.Scope(), "src-chunk-v2")
	if err != nil || wd2 || !bytes.Equal(got2, v2) {
		t.Fatalf("synced src-chunk-v2 mismatch: len=%d wd=%v err=%v", len(got2), wd2, err)
	}
	var reason *string
	if err := sB.DB().QueryRow(ctx, `SELECT pm_projection_reason($1, 'p-v2-cross')`, sB.Scope()).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	if reason != nil {
		t.Fatalf("synced cross-chunk projection failed verification: %s", *reason)
	}

	// Corrupt a chunk in sA -> ExportBundle MUST fail closed rather than emitting broken bundle.
	if _, err := sA.DB().Exec(ctx, `
		UPDATE pm_source_chunks
		SET data = set_byte(data, 0, get_byte(data, 0) # 1)
		WHERE scope = $1 AND chunk_sha256 = (
			SELECT chunk_sha256 FROM pm_source_chunk_refs WHERE scope = $1 AND source_id = 'src-chunk-v2' AND chunk_idx = 0
		)`, sA.Scope()); err != nil {
		t.Fatal(err)
	}
	if _, err := svcA.ExportBundle(ctx); err == nil {
		t.Fatalf("expected ExportBundle to fail closed on corrupted chunked source")
	}
	_ = fmt.Sprint("verified")
}
