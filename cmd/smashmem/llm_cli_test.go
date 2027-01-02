package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/buildsense-ai/pledge-mem/pgstore/pgtest"
	"github.com/pi-dal/smashmem/internal/api"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestCLILLMUsageAndLimit(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SMASHMEM_HOME", home)
	t.Setenv("SMASHMEM_MAGPIE_BIN", "/nonexistent-magpie-bin")

	srvPG, err := pgtest.Start()
	if err != nil {
		t.Fatalf("pgtest.Start: %v", err)
	}
	t.Cleanup(srvPG.Stop)
	ctx := context.Background()
	pool, cleanup, err := srvPG.Schema(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)

	s := store.New(pool, "cli-usage-test")
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	_ = s.RecordLLMUsage(ctx, store.LLMUsageEntry{
		TaskKind:     "distill",
		Provider:     "magpie",
		Model:        "auto/gpt-5.4-mini",
		Status:       "ok",
		InputTokens:  12000,
		OutputTokens: 3000,
		CostUSD:      0.025,
		Priced:       true,
		DurationMs:   420,
	})

	cfg := config.Default()
	cfg.HomeDir = home
	cfg.LLM.Enabled = true
	cfg.LLM.Provider = "magpie"
	imp := importers.NewManager(s, cfg.Sources)
	llmSvc := llm.New(s, cfg.LLM)
	httpSrv := api.New(cfg, s, imp, llmSvc, "16.16")
	ts := httptest.NewServer(httpSrv.Handler())
	t.Cleanup(ts.Close)

	opts := cliOpts{apiURL: ts.URL}

	// 1. Set daily 500k token limit + 80% subscription stop-loss via shorthand.
	var buf bytes.Buffer
	if err := execLLMLimit(opts, []string{"--window", "day", "--tokens", "500k", "--stop-at-pct", "80"}, &buf); err != nil {
		t.Fatalf("execLLMLimit set: %v", err)
	}
	if out := buf.String(); !strings.Contains(out, "500000") && !strings.Contains(out, "500,000") && !strings.Contains(out, "500.0k") {
		t.Fatalf("expected 500k limit in CLI output, got:\n%s", out)
	}

	// 2. --window off disables periodic cap while keeping StopAtWindowPct=80 active.
	buf.Reset()
	if err := execLLMLimit(cliOpts{apiURL: ts.URL, rawJSON: true}, []string{"--window", "off"}, &buf); err != nil {
		t.Fatalf("execLLMLimit --window off: %v", err)
	}
	var snapAfterWinOff llm.UsageSnapshot
	if err := json.Unmarshal(buf.Bytes(), &snapAfterWinOff); err != nil {
		t.Fatalf("decode JSON limit output: %v", err)
	}
	if snapAfterWinOff.Budget.Window != "off" || snapAfterWinOff.Budget.StopAtWindowPct != 80 || !snapAfterWinOff.Budget.Enabled {
		t.Fatalf("expected Window=off with StopAtWindowPct=80 still active, got %+v", snapAfterWinOff.Budget)
	}

	// 3. --off disables all guardrails including StopAtWindowPct.
	buf.Reset()
	if err := execLLMLimit(cliOpts{apiURL: ts.URL, rawJSON: true}, []string{"--off"}, &buf); err != nil {
		t.Fatalf("execLLMLimit --off: %v", err)
	}
	var snapAfterOff llm.UsageSnapshot
	if err := json.Unmarshal(buf.Bytes(), &snapAfterOff); err != nil {
		t.Fatalf("decode JSON --off output: %v", err)
	}
	if snapAfterOff.Budget.Enabled || snapAfterOff.Budget.StopAtWindowPct != 0 {
		t.Fatalf("expected --off to clear all guardrails, got %+v", snapAfterOff.Budget)
	}

	// 4. smashmem llm usage --period today prints human summary and task breakdown.
	buf.Reset()
	if err := execLLMUsage(opts, []string{"--period", "today"}, &buf); err != nil {
		t.Fatalf("execLLMUsage: %v", err)
	}
	text := buf.String()
	for _, want := range []string{"distill", "links", "brief", "ask", "15,000"} {
		if !strings.Contains(text, want) {
			t.Fatalf("CLI usage output missing %q:\n%s", want, text)
		}
	}
}
