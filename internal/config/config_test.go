package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/pi-dal/smashmem/internal/config"
)

func TestEnsureSavedCreatesAndPreservesConfigInHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SMASHMEM_HOME", home)

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.HomeDir != home {
		t.Fatalf("expected HomeDir=%s, got %s", home, cfg.HomeDir)
	}

	if err := config.EnsureSaved(cfg); err != nil {
		t.Fatalf("EnsureSaved: %v", err)
	}
	cfgPath := filepath.Join(home, "config.json")
	info, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("expected config.json to be created at %s: %v", cfgPath, err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions on config.json, got %o", info.Mode().Perm())
	}

	// Modify and Save, then verify EnsureSaved does NOT overwrite user edits.
	cfg.APIAddr = "127.0.0.1:19999"
	cfg.LLM.Enabled = true
	cfg.LLM.Model = "qwen2.5:14b"
	if err := config.Save(cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := config.EnsureSaved(config.Default()); err != nil {
		t.Fatalf("EnsureSaved second pass: %v", err)
	}

	reloaded, err := config.Load()
	if err != nil {
		t.Fatalf("reload Load: %v", err)
	}
	if reloaded.APIAddr != "127.0.0.1:19999" || !reloaded.LLM.Enabled || reloaded.LLM.Model != "qwen2.5:14b" {
		t.Fatalf("expected saved values preserved, got %+v", reloaded)
	}
}

func TestAtifDirDefaultAndEnvOverride(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SMASHMEM_HOME", home)
	t.Setenv("SMASHMEM_ATIF_DIR", "")

	def := config.Default()
	want := filepath.Join(home, "atif")
	if def.Sources.AtifDir != want {
		t.Fatalf("Default().Sources.AtifDir = %q, want %q", def.Sources.AtifDir, want)
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Sources.AtifDir != want {
		t.Fatalf("Load().Sources.AtifDir = %q, want %q", cfg.Sources.AtifDir, want)
	}

	// Empty atif_dir in config.json must fall back to <home_dir>/atif.
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"home_dir":"`+home+`","sources":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg2, err := config.Load()
	if err != nil {
		t.Fatalf("Load fallback: %v", err)
	}
	if cfg2.Sources.AtifDir != want {
		t.Fatalf("Load() empty atif_dir = %q, want %q", cfg2.Sources.AtifDir, want)
	}

	// SMASHMEM_ATIF_DIR overrides config.json and default.
	override := filepath.Join(t.TempDir(), "custom-atif")
	t.Setenv("SMASHMEM_ATIF_DIR", override)
	cfg3, err := config.Load()
	if err != nil {
		t.Fatalf("Load override: %v", err)
	}
	if cfg3.Sources.AtifDir != override {
		t.Fatalf("Load() SMASHMEM_ATIF_DIR = %q, want %q", cfg3.Sources.AtifDir, override)
	}
}
