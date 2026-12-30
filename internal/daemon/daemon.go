package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/pi-dal/smashmem/internal/api"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/runtime"
	"github.com/pi-dal/smashmem/internal/store"
	"github.com/pi-dal/smashmem/internal/syncer"
)

// Instance is a running in-process SmashMem backend (managed PG16 + SMASH store + importers + sync + HTTP/MCP server).
// Both `smashmem serve` (headless CLI) and `smashmem-desktop` (embedded desktop app) share this exact engine.
type Instance struct {
	Addr      string
	PGVersion string
	PG        *runtime.PGInstance
	Store     *store.Store
	Importers *importers.Manager
	LLM       *llm.Service
	Syncer    *syncer.Service
	httpSrv   *http.Server
	cancel    context.CancelFunc
}

// Start initializes PostgreSQL (managed or external DSN), runs idempotent pm_* + sm_* migrations,
// optionally starts the session directory watcher, and serves HTTP REST + /openapi.json + /docs + /mcp.
func Start(parentCtx context.Context, cfg config.Config, watch bool) (*Instance, error) {
	if err := config.EnsureSaved(cfg); err != nil {
		return nil, fmt.Errorf("init config %s: %w", cfg.ConfigPath(), err)
	}
	ctx, cancel := context.WithCancel(parentCtx)

	pg, err := runtime.Start(ctx, cfg)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("start postgres: %w", err)
	}

	pgVer, _ := pg.Version(ctx)
	s := store.New(pg.Pool(), cfg.Scope)
	if err := s.Migrate(ctx); err != nil {
		pg.Stop()
		cancel()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}

	imp := importers.NewManager(s, cfg.Sources)
	if watch {
		_ = imp.StartWatcher(ctx)
	}
	llmSvc := llm.New(s, cfg.LLM)
	if watch && cfg.LLM.AutoMemoryEnabled() {
		startAutoMemoryLoop(ctx, s, llmSvc)
	}
	syncSvc := syncer.New(s, cfg.Sync)
	syncSvc.StartLoop(ctx)
	apiSrv := api.New(cfg, s, imp, llmSvc, pgVer)
	apiSrv.SetSyncer(syncSvc)

	ln, err := net.Listen("tcp", cfg.APIAddr)
	if err != nil {
		syncSvc.StopLoop()
		imp.StopWatcher()
		pg.Stop()
		cancel()
		return nil, fmt.Errorf("listen %s: %w", cfg.APIAddr, err)
	}

	httpSrv := &http.Server{
		Handler:           apiSrv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			// Logged by caller if needed; server closes cleanly via Close().
		}
	}()

	return &Instance{
		Addr:      ln.Addr().String(),
		PGVersion: pgVer,
		PG:        pg,
		Store:     s,
		Importers: imp,
		LLM:       llmSvc,
		Syncer:    syncSvc,
		httpSrv:   httpSrv,
		cancel:    cancel,
	}, nil
}

// Close gracefully stops the HTTP server, background watcher, sync loop, and managed PostgreSQL cluster.
func (d *Instance) Close() {
	if d == nil {
		return
	}
	if d.cancel != nil {
		d.cancel()
	}
	if d.Syncer != nil {
		d.Syncer.StopLoop()
	}
	if d.httpSrv != nil {
		shutCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		_ = d.httpSrv.Shutdown(shutCtx)
		cancel()
	}
	if d.Importers != nil {
		d.Importers.StopWatcher()
	}
	if d.PG != nil {
		d.PG.Stop()
	}
}
