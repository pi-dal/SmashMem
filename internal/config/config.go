package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	DefaultAPIAddr = "127.0.0.1:14343"
	DefaultPGPort  = 14344
	DefaultScope   = "default"
)

// LLMConfig configures the optional OpenAI-compatible Hybrid LLM distiller (including local Magpie gateway).
type LLMConfig struct {
	Enabled             bool   `json:"enabled"`
	Provider            string `json:"provider,omitempty"` // magpie | openai | ollama
	BaseURL             string `json:"base_url"`
	APIKey              string `json:"api_key"`
	Model               string `json:"model"`
	ContextWindowTokens int    `json:"context_window_tokens,omitempty"` // Optional context limit for distillation.
	AutoMemory          *bool  `json:"auto_memory,omitempty"`           // Auto-distill settled sessions & auto-link Layer D (default true when Enabled).
}

// AutoMemoryEnabled reports whether background auto-distill + auto-link +
// auto-commit into Layer D should run when the daemon watcher is active.
func (c LLMConfig) AutoMemoryEnabled() bool {
	if !c.Enabled {
		return false
	}
	if c.AutoMemory != nil {
		return *c.AutoMemory
	}
	return true
}

// SourcesConfig holds default discovery directories for agent session importers.
type SourcesConfig struct {
	PiDir             string   `json:"pi_dir"`
	CodexDir          string   `json:"codex_dir"`
	ClaudeDir         string   `json:"claude_dir"`
	AgyDir            string   `json:"agy_dir"`
	AtifDir           string   `json:"atif_dir,omitempty"`
	WatchEnabled      bool     `json:"watch_enabled"`
	ExcludeWorkspaces []string `json:"exclude_workspaces,omitempty"`
}

// SyncConfig configures cross-device three-layer memory synchronization (Folder/iCloud and/or Remote Peer HTTP).
type SyncConfig struct {
	Enabled         bool   `json:"enabled"`
	DeviceID        string `json:"device_id"`
	Mode            string `json:"mode"` // folder | remote | both
	FolderPath      string `json:"folder_path"`
	RemoteURL       string `json:"remote_url,omitempty"`
	RemoteToken     string `json:"remote_token,omitempty"`
	AutoIntervalSec int    `json:"auto_interval_sec"`
}

// Config is the persistent SmashMem configuration stored at ~/.smashmem/config.json.
type Config struct {
	HomeDir string        `json:"home_dir"`
	APIAddr string        `json:"api_addr"`
	DSN     string        `json:"dsn,omitempty"`
	PGPort  int           `json:"pg_port"`
	Scope   string        `json:"scope"`
	Sources SourcesConfig `json:"sources"`
	LLM     LLMConfig     `json:"llm"`
	Sync    SyncConfig    `json:"sync"`
}

// DefaultHome returns ~/.smashmem (or SMASHMEM_HOME when set).
func DefaultHome() string {
	if env := os.Getenv("SMASHMEM_HOME"); env != "" {
		return env
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return ".smashmem"
	}
	return filepath.Join(h, ".smashmem")
}

// DefaultICloudSyncDir returns the standard macOS iCloud Drive sync folder path.
func DefaultICloudSyncDir() string {
	userHome, _ := os.UserHomeDir()
	if runtime.GOOS == "darwin" {
		return filepath.Join(userHome, "Library", "Mobile Documents", "com~apple~CloudDocs", "SmashMemSync")
	}
	return filepath.Join(DefaultHome(), "sync")
}

func defaultDeviceID() string {
	host, _ := os.Hostname()
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".local")
	var clean strings.Builder
	for _, r := range host {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			clean.WriteRune(r)
		}
	}
	prefix := clean.String()
	if prefix == "" {
		prefix = "device"
	}
	if len(prefix) > 20 {
		prefix = prefix[:20]
	}
	var b [3]byte
	_, _ = rand.Read(b[:])
	return prefix + "-" + hex.EncodeToString(b[:])
}

// Default returns a Config populated with sensible local defaults.
func Default() Config {
	userHome, _ := os.UserHomeDir()
	home := DefaultHome()
	return Config{
		HomeDir: home,
		APIAddr: DefaultAPIAddr,
		PGPort:  DefaultPGPort,
		Scope:   DefaultScope,
		Sources: SourcesConfig{
			PiDir:        filepath.Join(userHome, ".pi", "agent", "sessions"),
			CodexDir:     filepath.Join(userHome, ".codex", "sessions"),
			ClaudeDir:    filepath.Join(userHome, ".claude", "projects"),
			AgyDir:       filepath.Join(userHome, ".gemini", "antigravity-cli"),
			AtifDir:      filepath.Join(home, "atif"),
			WatchEnabled: true,
		},
		LLM: LLMConfig{
			Enabled:  false,
			Provider: "magpie",
			BaseURL:  "http://127.0.0.1:3425/v1",
			APIKey:   "magpie",
			Model:    "auto/gpt-5.4-mini",
		},
		Sync: SyncConfig{
			Enabled:         false,
			DeviceID:        defaultDeviceID(),
			Mode:            "folder",
			FolderPath:      DefaultICloudSyncDir(),
			AutoIntervalSec: 300,
		},
	}
}

// APIBaseURL returns http://<APIAddr> or SMASHMEM_API_URL if overridden.
func (c Config) APIBaseURL() string {
	if env := os.Getenv("SMASHMEM_API_URL"); env != "" {
		return env
	}
	if c.APIAddr == "" {
		return "http://" + DefaultAPIAddr
	}
	return "http://" + c.APIAddr
}

// ConfigPath returns <HomeDir>/config.json.
func (c Config) ConfigPath() string {
	return filepath.Join(c.HomeDir, "config.json")
}

// PGDataDir returns <HomeDir>/pgdata.
func (c Config) PGDataDir() string {
	return filepath.Join(c.HomeDir, "pgdata")
}

// Load reads ~/.smashmem/config.json, overlays env vars, and fills missing defaults.
func Load() (Config, error) {
	cfg := Default()
	path := cfg.ConfigPath()
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return cfg, err
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &cfg); err != nil {
			return cfg, err
		}
	}
	if cfg.HomeDir == "" {
		cfg.HomeDir = DefaultHome()
	}
	if cfg.APIAddr == "" {
		cfg.APIAddr = DefaultAPIAddr
	}
	if cfg.PGPort <= 0 {
		cfg.PGPort = DefaultPGPort
	}
	if cfg.Scope == "" {
		cfg.Scope = DefaultScope
	}
	userHome, _ := os.UserHomeDir()
	if cfg.Sources.PiDir == "" {
		cfg.Sources.PiDir = filepath.Join(userHome, ".pi", "agent", "sessions")
	}
	if cfg.Sources.CodexDir == "" {
		cfg.Sources.CodexDir = filepath.Join(userHome, ".codex", "sessions")
	}
	if cfg.Sources.ClaudeDir == "" {
		cfg.Sources.ClaudeDir = filepath.Join(userHome, ".claude", "projects")
	}
	if cfg.Sources.AgyDir == "" {
		cfg.Sources.AgyDir = filepath.Join(userHome, ".gemini", "antigravity-cli")
	}
	if cfg.Sources.AtifDir == "" {
		cfg.Sources.AtifDir = filepath.Join(cfg.HomeDir, "atif")
	}
	if env := os.Getenv("SMASHMEM_ATIF_DIR"); env != "" {
		cfg.Sources.AtifDir = env
	}
	if env := os.Getenv("SMASHMEM_DSN"); env != "" {
		cfg.DSN = env
	} else if env := os.Getenv("PGSTORE_DSN"); env != "" {
		cfg.DSN = env
	}
	if env := os.Getenv("SMASHMEM_API_ADDR"); env != "" {
		cfg.APIAddr = env
	}
	if env := os.Getenv("SMASHMEM_LLM_API_KEY"); env != "" {
		cfg.LLM.APIKey = env
		cfg.LLM.Enabled = true
	}
	if env := os.Getenv("SMASHMEM_LLM_BASE_URL"); env != "" {
		cfg.LLM.BaseURL = env
	}
	if env := os.Getenv("SMASHMEM_LLM_MODEL"); env != "" {
		cfg.LLM.Model = env
	}
	if cfg.Sync.DeviceID == "" {
		cfg.Sync.DeviceID = defaultDeviceID()
	}
	if cfg.Sync.Mode == "" {
		cfg.Sync.Mode = "folder"
	}
	if cfg.Sync.FolderPath == "" {
		cfg.Sync.FolderPath = DefaultICloudSyncDir()
	}
	if cfg.Sync.AutoIntervalSec <= 0 {
		cfg.Sync.AutoIntervalSec = 300
	}
	if env := os.Getenv("SMASHMEM_SYNC_FOLDER"); env != "" {
		cfg.Sync.FolderPath = env
	}
	if env := os.Getenv("SMASHMEM_SYNC_REMOTE_URL"); env != "" {
		cfg.Sync.RemoteURL = env
	}
	if env := os.Getenv("SMASHMEM_SYNC_TOKEN"); env != "" {
		cfg.Sync.RemoteToken = env
	}
	return cfg, nil
}

// EnsureSaved creates ~/.smashmem and writes config.json if it does not already exist on disk.
func EnsureSaved(cfg Config) error {
	if cfg.HomeDir == "" {
		cfg.HomeDir = DefaultHome()
	}
	if _, err := os.Stat(cfg.ConfigPath()); err == nil {
		return nil
	}
	return Save(cfg)
}

// Save writes cfg to <HomeDir>/config.json with 0600 permissions.
func Save(cfg Config) error {
	if cfg.HomeDir == "" {
		cfg.HomeDir = DefaultHome()
	}
	if err := os.MkdirAll(cfg.HomeDir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := cfg.ConfigPath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, cfg.ConfigPath())
}
