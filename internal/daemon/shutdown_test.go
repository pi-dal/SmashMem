package daemon_test

import (
	"context"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/daemon"
)

func TestInstanceCloseWithProgressStopsEngineInOrder(t *testing.T) {
	// Nil receiver must be a safe no-op with zero bogus stage emissions.
	var nilInst *daemon.Instance
	nilCalls := 0
	nilInst.CloseWithProgress(func(step int, stage string) {
		nilCalls++
	})
	if nilCalls != 0 {
		t.Fatalf("expected 0 progress callbacks on nil Instance, got %d", nilCalls)
	}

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

	cfg := config.Default()
	cfg.HomeDir = t.TempDir()
	cfg.DSN = pool.Config().ConnString()
	cfg.APIAddr = "127.0.0.1:0"
	cfg.Sources.WatchEnabled = true

	inst, err := daemon.Start(ctx, cfg, true)
	if err != nil {
		t.Fatalf("daemon.Start: %v", err)
	}

	client := &http.Client{Timeout: 2 * time.Second}
	healthURL := "http://" + inst.Addr + "/health"
	resp, err := client.Get(healthURL)
	if err != nil {
		t.Fatalf("GET /health before shutdown: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK before shutdown, got %d", resp.StatusCode)
	}

	var steps []int
	var stages []string
	inst.CloseWithProgress(func(step int, stage string) {
		steps = append(steps, step)
		stages = append(stages, stage)
	})

	wantSteps := []int{0, 1, 2, 3}
	if !reflect.DeepEqual(steps, wantSteps) {
		t.Fatalf("CloseWithProgress steps = %v, want %v (stages=%q)", steps, wantSteps, stages)
	}
	for i, s := range stages {
		if s == "" {
			t.Fatalf("stage %d reported empty label", i)
		}
	}

	// HTTP server must no longer accept requests after CloseWithProgress returns.
	if resp, err := client.Get(healthURL); err == nil {
		resp.Body.Close()
		t.Fatalf("expected HTTP server at %s to be closed after CloseWithProgress", healthURL)
	}
}
