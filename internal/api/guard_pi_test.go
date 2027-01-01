package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/api"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestGuardCheckEndpointPiPluginPayloadFormat(t *testing.T) {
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

	s := store.New(pool, "api-guard-pi")
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	mgr := importers.NewManager(s, config.SourcesConfig{})
	apiSrv := api.New(config.Default(), s, mgr, nil, "test")
	ts := httptest.NewServer(apiSrv.Handler())
	t.Cleanup(ts.Close)

	// Seed a chunked source + cross-chunk projection + dependent memory governed by Pi's `write` tool.
	raw := bytes.Repeat([]byte("pi-guard-chunk-payload-"), 6000) // ~138 KiB -> chunked
	if err := s.PG().PutSource(ctx, s.Scope(), "src-pi-chunked", raw); err != nil {
		t.Fatalf("PutSource: %v", err)
	}
	if err := s.PG().PutProjection(ctx, s.Scope(), pgstore.Projection{
		ID:     "proj-pi-cross",
		Source: "src-pi-chunked",
		Start:  pgstore.DefaultSourceChunkSize - 30,
		End:    pgstore.DefaultSourceChunkSize + 50,
		Body:   string(raw[pgstore.DefaultSourceChunkSize-30 : pgstore.DefaultSourceChunkSize+50]),
	}); err != nil {
		t.Fatalf("PutProjection: %v", err)
	}
	mBase, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:          "mem-pi-base",
		Title:        "Prod config guard",
		Body:         "write config/prod.toml requires verified M0 proof",
		ProjectionID: "proj-pi-cross",
	})
	if err != nil {
		t.Fatalf("AddMemory: %v", err)
	}

	// Exact JSON payload produced by integrations/pi-smashmem/core.mjs buildGuardPayload("write", { path: "config/prod.toml" }).
	piPayload := map[string]any{
		"tools":      map[string]string{"write": "write"},
		"ident_args": []string{"path"},
		"calls": []map[string]any{
			{"tool": "write", "args": map[string]any{"path": "config/prod.toml"}},
		},
	}

	postGuard := func(reqCtx context.Context) (int, store.GuardCheckResponse, error) {
		body, _ := json.Marshal(piPayload)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, ts.URL+"/api/v1/guard/check", bytes.NewReader(body))
		if err != nil {
			return 0, store.GuardCheckResponse{}, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-SmashMem-Agent", "pi")
		req.Header.Set("X-SmashMem-Transport", "pi-ext")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, store.GuardCheckResponse{}, err
		}
		defer resp.Body.Close()
		var out store.GuardCheckResponse
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out, nil
	}

	// 1. Healthy cross-chunk source -> allowed.
	code, res, err := postGuard(ctx)
	if err != nil || code != 200 || !res.Allowed || res.Checked != 1 {
		t.Fatalf("healthy Pi guard check = (%d, %+v, %v), want (200, allowed=true, checked=1)", code, res, err)
	}

	// 2. Withdraw source -> immediately blocked with exact trigger mem-pi-base.
	if err := s.PG().WithdrawSource(ctx, s.Scope(), "src-pi-chunked"); err != nil {
		t.Fatalf("WithdrawSource: %v", err)
	}
	code, res, err = postGuard(ctx)
	if err != nil || code != 200 || res.Allowed || len(res.Blocks) != 1 {
		t.Fatalf("withdrawn Pi guard check = (%d, %+v, %v), want (200, allowed=false, 1 block)", code, res, err)
	}
	if len(res.Blocks[0].Triggers) != 1 || res.Blocks[0].Triggers[0] != mBase.Doc {
		t.Fatalf("expected trigger %q, got %+v", mBase.Doc, res.Blocks[0].Triggers)
	}
}
