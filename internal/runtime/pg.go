package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pi-dal/smashmem/internal/config"
)

// ErrNoPostgres is returned when neither an external DSN nor local PostgreSQL binaries exist.
var ErrNoPostgres = errors.New("smashmem: set SMASHMEM_DSN or install postgresql@16 (initdb and pg_ctl)")

// PGInstance manages either an external PostgreSQL DSN or a local ~/.smashmem/pgdata cluster.
type PGInstance struct {
	DSN     string
	Managed bool
	dataDir string
	pgCtl   string
	started bool
	pool    *pgxpool.Pool
}

// Start ensures PostgreSQL is reachable and returns an open pgxpool.Pool.
func Start(ctx context.Context, cfg config.Config) (*PGInstance, error) {
	if cfg.DSN != "" {
		pool, err := pgxpool.New(ctx, cfg.DSN)
		if err != nil {
			return nil, fmt.Errorf("connect external postgres: %w", err)
		}
		if err := pool.Ping(ctx); err != nil {
			pool.Close()
			return nil, fmt.Errorf("ping external postgres: %w", err)
		}
		return &PGInstance{DSN: cfg.DSN, Managed: false, pool: pool}, nil
	}

	initdb, pgCtl, err := findPGBinaries()
	if err != nil {
		return nil, err
	}
	dataDir := cfg.PGDataDir()
	if err := os.MkdirAll(filepath.Dir(dataDir), 0o700); err != nil {
		return nil, err
	}

	if _, err := os.Stat(filepath.Join(dataDir, "PG_VERSION")); errors.Is(err, os.ErrNotExist) {
		cmd := exec.Command(initdb, "-D", dataDir, "-U", "smashmem", "--auth=trust", "-E", "UTF8", "--no-locale")
		if out, err := cmd.CombinedOutput(); err != nil {
			return nil, fmt.Errorf("initdb %s: %w\n%s", dataDir, err, string(out))
		}
	}

	started := false
	statusCmd := exec.Command(pgCtl, "-D", dataDir, "status")
	if err := statusCmd.Run(); err != nil {
		logFile := filepath.Join(cfg.HomeDir, "postgres.log")
		opts := fmt.Sprintf("-c listen_addresses=127.0.0.1 -p %d -c unix_socket_directories='' -c synchronous_commit=off", cfg.PGPort)
		startCmd := exec.Command(pgCtl, "-D", dataDir, "-o", opts, "-l", logFile, "-w", "-t", "60", "start")
		if out, err := startCmd.CombinedOutput(); err != nil {
			logBytes, _ := os.ReadFile(logFile)
			return nil, fmt.Errorf("pg_ctl start: %w\n%s\n%s", err, string(out), string(logBytes))
		}
		started = true
	}

	dsn := fmt.Sprintf("postgres://smashmem@127.0.0.1:%d/postgres?sslmode=disable", cfg.PGPort)
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		if started {
			exec.Command(pgCtl, "-D", dataDir, "-m", "fast", "-w", "stop").Run()
		}
		return nil, fmt.Errorf("pgxpool.New: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		if started {
			exec.Command(pgCtl, "-D", dataDir, "-m", "fast", "-w", "stop").Run()
		}
		return nil, fmt.Errorf("ping managed postgres: %w", err)
	}
	return &PGInstance{
		DSN:     dsn,
		Managed: true,
		dataDir: dataDir,
		pgCtl:   pgCtl,
		started: started,
		pool:    pool,
	}, nil
}

// Pool returns the underlying pgxpool.Pool.
func (p *PGInstance) Pool() *pgxpool.Pool { return p.pool }

// Version returns the PostgreSQL server_version string.
func (p *PGInstance) Version(ctx context.Context) (string, error) {
	var v string
	err := p.pool.QueryRow(ctx, "SHOW server_version").Scan(&v)
	return v, err
}

// Stop closes the pool and stops the managed cluster only if this instance started it.
func (p *PGInstance) Stop() {
	if p == nil {
		return
	}
	if p.pool != nil {
		p.pool.Close()
	}
	if p.Managed && p.started && p.pgCtl != "" && p.dataDir != "" {
		exec.Command(p.pgCtl, "-D", p.dataDir, "-m", "fast", "-w", "stop").Run()
	}
}

func findPGBinaries() (string, string, error) {
	if initdb, err1 := exec.LookPath("initdb"); err1 == nil {
		if pgCtl, err2 := exec.LookPath("pg_ctl"); err2 == nil {
			return initdb, pgCtl, nil
		}
	}
	candidates := []string{
		"/opt/homebrew/opt/postgresql@16/bin",
		"/opt/homebrew/opt/postgresql@17/bin",
		"/opt/homebrew/bin",
		"/usr/local/opt/postgresql@16/bin",
		"/usr/local/bin",
	}
	for _, dir := range candidates {
		initdb := filepath.Join(dir, "initdb")
		pgCtl := filepath.Join(dir, "pg_ctl")
		if _, err1 := os.Stat(initdb); err1 == nil {
			if _, err2 := os.Stat(pgCtl); err2 == nil {
				return initdb, pgCtl, nil
			}
		}
	}
	return "", "", fmt.Errorf("%w (checked PATH and %s)", ErrNoPostgres, strings.Join(candidates, ", "))
}
