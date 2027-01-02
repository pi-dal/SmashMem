package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/pi-dal/smashmem/internal/agentkit"
	"github.com/pi-dal/smashmem/internal/api"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/daemon"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/mcp"
	"github.com/pi-dal/smashmem/internal/runtime"
	"github.com/pi-dal/smashmem/internal/store"
	"github.com/pi-dal/smashmem/internal/syncer"
	"github.com/pi-dal/smashmem/internal/tui"
)

var version = "0.1.32"

const usageText = `SmashMem CLI — Three-Layer Graph Memory System (M0 / E / D) built on SMASH.

Usage:
  smashmem [global flags] <command> [args]

Global flags:
  --api-url <url>   Override smashmemd API URL (default http://127.0.0.1:14343)
  --json            Emit raw JSON output

Commands:
  tui               Launch interactive terminal UI (auto-starts embedded PG16 if daemon offline)
  serve             Run smashmemd (managed PostgreSQL 16 + REST + /openapi.json + /docs + HTTP MCP)
  status            Show daemon health, PostgreSQL version, and 3-layer counts
  doctor            Verify PostgreSQL, daemon reachability, and pi/codex/claude/agy/atif paths
  import            Import agent sessions (all|pi|codex|claude|agy|atif)
  memories          Memory operations (list|search|add|show|history|link|withdraw)
  threads           Imported session operations (list|show)
  m0-search         Pre-LIMIT gated cursor-paged M0 FTS / timeline scan
  sql               Run read-only closure SQL over v_active_d and v_visible_m0
  backtrace         Hierarchical cross-compaction / cross-subagent E-layer backtrace
  graph             Three-layer graph (layers|closure|backtrace|blast|drift|overlays|edge-types)
  guard             Run SMASH deterministic write guard (check)
  working-memory    Daily Working Memory briefing (show|refresh|set)
  llm               Hybrid LLM operations (status|usage|limit|magpie|use-magpie|distill|suggest-links|feynman)
  sync              Cross-device memory sync (status|now|export|import)
  db                Database storage maintenance (compact-vis|rehydrate-vis|restore-vis-backup|compact-sources|rehydrate-sources|compact-content|rehydrate-content)
  config            Show or initialize ~/.smashmem/config.json (show|init|path)
  api               Inspect HTTP API (routes|spec|logs)
  mcp               Serve MCP JSON-RPC 2.0 over stdio (4-tool Lite default; --full for all tools)
  agent             Zero-hook agent integration (status|mcp-config|install)
  version           Print SmashMem version
`

type cliOpts struct {
	apiURL  string
	rawJSON bool
}

func main() {
	cfg, err := config.Load()
	if err != nil {
		fatalf("load config: %v", err)
	}
	opts := cliOpts{apiURL: cfg.APIBaseURL()}

	args := os.Args[1:]
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		switch {
		case args[0] == "-h" || args[0] == "--help":
			fmt.Print(usageText)
			return
		case args[0] == "-V" || args[0] == "--version":
			fmt.Printf("smashmem %s\n", version)
			return
		case args[0] == "--json" || args[0] == "-j":
			opts.rawJSON = true
			args = args[1:]
		case args[0] == "--api-url" && len(args) >= 2:
			opts.apiURL = args[1]
			args = args[2:]
		case strings.HasPrefix(args[0], "--api-url="):
			opts.apiURL = strings.TrimPrefix(args[0], "--api-url=")
			args = args[1:]
		default:
			fatalf("unknown global flag %q", args[0])
		}
	}
	if len(args) == 0 {
		fmt.Print(usageText)
		return
	}

	cmd := args[0]
	rest := args[1:]
	// Allow trailing --json flag on subcommands too.
	filtered := make([]string, 0, len(rest))
	for _, a := range rest {
		if a == "--json" || a == "-j" {
			opts.rawJSON = true
			continue
		}
		filtered = append(filtered, a)
	}
	rest = filtered

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch cmd {
	case "tui":
		override := ""
		if opts.apiURL != cfg.APIBaseURL() {
			override = opts.apiURL
		}
		if err := tui.Run(ctx, cfg, override); err != nil {
			fatalf("tui: %v", err)
		}
	case "serve":
		runServe(ctx, cfg, rest)
	case "mcp":
		runMCP(ctx, cfg, rest)
	case "agent":
		runAgent(opts, rest)
	case "status":
		printResult(opts, mustAPI(opts, http.MethodGet, "/status", nil))
	case "doctor":
		runDoctor(cfg, opts)
	case "import":
		runImport(opts, rest)
	case "memories", "m":
		runMemories(opts, rest)
	case "threads", "t":
		runThreads(opts, rest)
	case "m0-search":
		runM0Search(opts, rest)
	case "sql":
		runClosureSQL(opts, rest)
	case "backtrace":
		runBacktrace(opts, rest)
	case "graph", "g":
		runGraph(opts, rest)
	case "guard":
		runGuard(opts, rest)
	case "working-memory", "wm":
		runWorkingMemory(opts, rest)
	case "llm":
		runLLM(ctx, cfg, opts, rest)
	case "sync":
		runSync(ctx, cfg, opts, rest)
	case "db":
		runDB(ctx, cfg, opts, rest)
	case "config":
		runConfig(cfg, opts, rest)
	case "api":
		runAPIInspect(opts, rest)
	case "version":
		fmt.Printf("smashmem %s\n", version)
	case "help":
		fmt.Print(usageText)
	default:
		fatalf("unknown command %q (run 'smashmem --help')", cmd)
	}
}

func runServe(ctx context.Context, cfg config.Config, args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", cfg.APIAddr, "HTTP listen address")
	watch := fs.Bool("watch", cfg.Sources.WatchEnabled, "Enable background session directory watcher")
	_ = fs.Parse(args)
	cfg.APIAddr = *addr

	inst, err := daemon.Start(ctx, cfg, *watch)
	if err != nil {
		fatalf("start smashmemd: %v", err)
	}
	defer inst.Close()

	fmt.Fprintf(os.Stderr, "smashmemd listening on http://%s (docs: http://%s/docs, pg: %s)\n", inst.Addr, inst.Addr, inst.PGVersion)
	<-ctx.Done()
}

func runMCP(ctx context.Context, cfg config.Config, args []string) {
	fs := flag.NewFlagSet("mcp", flag.ExitOnError)
	full := fs.Bool("full", false, "Expose full debug MCP tool catalog instead of 4-tool Lite agent profile")
	profile := fs.String("profile", string(mcp.ProfileLite), "MCP profile (lite|full)")
	_ = fs.Parse(args)

	prof := mcp.Profile(*profile)
	if *full {
		prof = mcp.ProfileFull
	}

	pg, err := runtime.Start(ctx, cfg)
	if err != nil {
		fatalf("mcp postgres: %v", err)
	}
	defer pg.Stop()

	s := store.New(pg.Pool(), cfg.Scope)
	if err := s.Migrate(ctx); err != nil {
		fatalf("mcp migrate: %v", err)
	}
	imp := importers.NewManager(s, cfg.Sources)
	llmSvc := llm.New(s, cfg.LLM)
	srv := mcp.NewWithProfile(s, imp, llmSvc, prof)
	if err := srv.ServeStdio(ctx, os.Stdin, os.Stdout); err != nil && !errors.Is(err, context.Canceled) {
		fatalf("mcp stdio: %v", err)
	}
}

func runDoctor(cfg config.Config, opts cliOpts) {
	checks := map[string]any{
		"home_dir": cfg.HomeDir,
		"api_url":  opts.apiURL,
		"sources": map[string]bool{
			"pi":     pathExists(cfg.Sources.PiDir),
			"codex":  pathExists(cfg.Sources.CodexDir),
			"claude": pathExists(cfg.Sources.ClaudeDir),
			"agy":    pathExists(cfg.Sources.AgyDir),
			"atif":   pathExists(cfg.Sources.AtifDir),
		},
	}
	if health, err := callAPI(opts, http.MethodGet, "/health", nil); err == nil {
		checks["daemon_reachable"] = true
		checks["daemon_health"] = health
		if resp, err := callAPI(opts, http.MethodGet, "/status", nil); err == nil {
			checks["daemon_status"] = resp
		} else {
			checks["daemon_status_error"] = err.Error()
		}
	} else {
		checks["daemon_reachable"] = false
		checks["daemon_error"] = err.Error()
	}
	printResult(opts, checks)
}

func runImport(opts cliOpts, args []string) {
	limit := 25
	src := "all"
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--limit" && i+1 < len(args):
			_, _ = fmt.Sscanf(args[i+1], "%d", &limit)
			i++
		case strings.HasPrefix(args[i], "--limit="):
			_, _ = fmt.Sscanf(strings.TrimPrefix(args[i], "--limit="), "%d", &limit)
		case !strings.HasPrefix(args[i], "-"):
			src = args[i]
		}
	}
	printResult(opts, mustAPI(opts, http.MethodPost, "/api/v1/import", map[string]any{
		"source": src,
		"limit":  limit,
	}))
}

func runMemories(opts cliOpts, args []string) {
	if len(args) == 0 {
		args = []string{"list"}
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "list":
		fs := flag.NewFlagSet("memories list", flag.ExitOnError)
		limit := fs.Int("limit", 30, "Limit")
		unitType := fs.String("type", "", "Filter unit_type")
		label := fs.String("label", "", "Filter label")
		workspace := fs.String("workspace", "", "Filter project workspace path (use . for cwd)")
		_ = fs.Parse(rest)
		ws := resolveCLIWorkspace(*workspace)
		q := fmt.Sprintf("/api/v1/memories?limit=%d&unit_type=%s&label=%s&workspace=%s",
			*limit, url.QueryEscape(*unitType), url.QueryEscape(*label), url.QueryEscape(ws))
		printResult(opts, mustAPI(opts, http.MethodGet, q, nil))
	case "search":
		fs := flag.NewFlagSet("memories search", flag.ExitOnError)
		workspace := fs.String("workspace", "", "Filter project workspace path (use . for cwd)")
		unitType := fs.String("type", "", "Filter unit_type")
		limit := fs.Int("limit", 30, "Limit")
		_ = fs.Parse(rest)
		if len(fs.Args()) == 0 {
			fatalf("usage: smashmem memories search [--workspace .] <query>")
		}
		ws := resolveCLIWorkspace(*workspace)
		q := fmt.Sprintf("/api/v1/memories?q=%s&workspace=%s&unit_type=%s&limit=%d",
			url.QueryEscape(strings.Join(fs.Args(), " ")), url.QueryEscape(ws), url.QueryEscape(*unitType), *limit)
		printResult(opts, mustAPI(opts, http.MethodGet, q, nil))
	case "add":
		fs := flag.NewFlagSet("memories add", flag.ExitOnError)
		title := fs.String("title", "", "Title")
		unitType := fs.String("type", "fact", "Unit type")
		labels := fs.String("labels", "", "Comma-separated labels")
		doc := fs.String("doc", "", "Optional explicit doc ID")
		workspace := fs.String("workspace", "", "Optional workspace path (use . for cwd)")
		_ = fs.Parse(rest)
		body := strings.TrimSpace(strings.Join(fs.Args(), " "))
		if body == "" {
			fatalf("usage: smashmem memories add [--title T] [--type decision] [--workspace .] [--labels a,b] <body>")
		}
		var lbls []string
		if *labels != "" {
			for _, l := range strings.Split(*labels, ",") {
				if l = strings.TrimSpace(l); l != "" {
					lbls = append(lbls, l)
				}
			}
		}
		ws := resolveCLIWorkspace(*workspace)
		printResult(opts, mustAPI(opts, http.MethodPost, "/api/v1/memories", map[string]any{
			"doc": *doc, "title": *title, "body": body, "unit_type": *unitType, "labels": lbls, "workspace": ws, "origin": "cli",
		}))
	case "show":
		if len(rest) == 0 {
			fatalf("usage: smashmem memories show <doc>")
		}
		printResult(opts, mustAPI(opts, http.MethodGet, "/api/v1/memories/"+url.PathEscape(rest[0]), nil))
	case "history":
		if len(rest) == 0 {
			fatalf("usage: smashmem memories history <doc>")
		}
		printResult(opts, mustAPI(opts, http.MethodGet, "/api/v1/memories/"+url.PathEscape(rest[0])+"/history", nil))
	case "link":
		if len(rest) < 3 {
			fatalf("usage: smashmem memories link <src_doc> <requires|corrects|supplements|supersedes|related> <dst_doc>")
		}
		printResult(opts, mustAPI(opts, http.MethodPost, "/api/v1/memories/"+url.PathEscape(rest[0])+"/links", map[string]any{
			"kind": rest[1], "dst_doc": rest[2],
		}))
	case "withdraw":
		if len(rest) == 0 {
			fatalf("usage: smashmem memories withdraw <doc>")
		}
		printResult(opts, mustAPI(opts, http.MethodDelete, "/api/v1/memories/"+url.PathEscape(rest[0]), nil))
	default:
		fatalf("unknown memories subcommand %q", sub)
	}
}

func runThreads(opts cliOpts, args []string) {
	if len(args) == 0 {
		args = []string{"list"}
	}
	switch args[0] {
	case "list":
		fs := flag.NewFlagSet("threads list", flag.ExitOnError)
		src := fs.String("source", "", "Filter pi|codex|claude|agy|atif")
		q := fs.String("q", "", "Search query")
		limit := fs.Int("limit", 30, "Limit")
		_ = fs.Parse(args[1:])
		p := fmt.Sprintf("/api/v1/threads?source=%s&q=%s&limit=%d", url.QueryEscape(*src), url.QueryEscape(*q), *limit)
		printResult(opts, mustAPI(opts, http.MethodGet, p, nil))
	case "show":
		if len(args) < 2 {
			fatalf("usage: smashmem threads show <thread_id>")
		}
		printResult(opts, mustAPI(opts, http.MethodGet, "/api/v1/threads/"+url.PathEscape(args[1]), nil))
	default:
		fatalf("unknown threads subcommand %q", args[0])
	}
}

func runM0Search(opts cliOpts, args []string) {
	fs := flag.NewFlagSet("m0-search", flag.ExitOnError)
	verbatim := fs.Bool("verbatim", false, "Return verbatim M0 projection bodies instead of excerpts")
	workspace := fs.String("workspace", "", "Filter sessions to project workspace path (use . for cwd)")
	limit := fs.Int("limit", 20, "Page size limit")
	cursor := fs.String("cursor", "", "Opaque pagination cursor")
	excludeSource := fs.String("exclude-source", "", "Exclude a live self-session source ID")
	includeMeta := fs.Bool("include-meta", false, "Include control-plane is_meta projections")
	includeInactive := fs.Bool("include-inactive", false, "Include inactive rewound-branch projections")
	fromSeq := fs.Int64("from-seq", 0, "Minimum sequence number")
	toSeq := fs.Int64("to-seq", 0, "Maximum sequence number")
	excerptBytes := fs.Int("excerpt-bytes", 0, "Excerpt byte cap (default 320)")
	_ = fs.Parse(args)

	mode := "excerpt"
	if *verbatim {
		mode = "verbatim"
	}
	req := store.M0SearchRequest{
		Query:           strings.TrimSpace(strings.Join(fs.Args(), " ")),
		Workspace:       resolveCLIWorkspace(*workspace),
		FromSeq:         *fromSeq,
		ToSeq:           *toSeq,
		Limit:           *limit,
		Cursor:          *cursor,
		IncludeMeta:     *includeMeta,
		IncludeInactive: *includeInactive,
		ExcludeSourceID: *excludeSource,
		DisclosureMode:  mode,
		ExcerptBytes:    *excerptBytes,
	}
	printResult(opts, mustAPI(opts, http.MethodPost, "/api/v1/m0/search", req))
}

func resolveCLIWorkspace(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return ""
	}
	if v == "." {
		if wd, err := os.Getwd(); err == nil {
			return wd
		}
	}
	if abs, err := filepath.Abs(store.NormalizeWorkspacePath(v)); err == nil {
		return abs
	}
	return store.NormalizeWorkspacePath(v)
}

func runClosureSQL(opts cliOpts, args []string) {
	if len(args) == 0 || strings.TrimSpace(strings.Join(args, " ")) == "" {
		fatalf(`usage: smashmem sql "<SELECT ...>"`)
	}
	query := strings.TrimSpace(strings.Join(args, " "))
	printResult(opts, mustAPI(opts, http.MethodPost, "/api/v1/graph/closure-sql", store.ClosureSQLRequest{SQL: query}))
}

func runBacktrace(opts cliOpts, args []string) {
	fs := flag.NewFlagSet("backtrace", flag.ExitOnError)
	budget := fs.Int("budget", 24576, "Byte budget for hierarchical backtrace")
	depth := fs.Int("depth", 4, "Maximum subagent delegation depth")
	entities := fs.String("entities", "", "Comma-separated query entities")
	_ = fs.Parse(args)
	pos := fs.Args()
	if len(pos) < 2 {
		fatalf("usage: smashmem backtrace <session_id> <output_artifact_id> [--budget 24576] [--depth 4]")
	}
	var entList []string
	if *entities != "" {
		for _, e := range strings.Split(*entities, ",") {
			if e = strings.TrimSpace(e); e != "" {
				entList = append(entList, e)
			}
		}
	}
	printResult(opts, mustAPI(opts, http.MethodPost, "/api/v1/graph/backtrace", store.BacktraceRequest{
		SessionID:          pos[0],
		OutputArtifactID:   pos[1],
		QueryEntities:      entList,
		ByteBudget:         *budget,
		MaxDelegationDepth: *depth,
	}))
}

func runGraph(opts cliOpts, args []string) {
	if len(args) == 0 {
		args = []string{"layers"}
	}
	switch args[0] {
	case "layers":
		layers := flag.NewFlagSet("graph layers", flag.ExitOnError)
		focus := layers.String("focus", "", "Prioritize a graph node ID")
		q := layers.String("q", "", "Filter graph nodes")
		_ = layers.Parse(args[1:])
		query := url.Values{"focus": {*focus}, "q": {*q}}
		printResult(opts, mustAPI(opts, http.MethodGet, "/api/v1/graph/layers?"+query.Encode(), nil))
	case "closure":
		if len(args) < 2 {
			fatalf("usage: smashmem graph closure <doc1> [doc2...]")
		}
		printResult(opts, mustAPI(opts, http.MethodPost, "/api/v1/graph/closure", map[string]any{"docs": args[1:]}))
	case "backtrace":
		if len(args) < 2 {
			fatalf("usage: smashmem graph backtrace <node_id>")
		}
		printResult(opts, mustAPI(opts, http.MethodPost, "/api/v1/graph/analyzers/backtrace/run", map[string]any{"node_id": args[1]}))
	case "blast":
		if len(args) < 2 {
			fatalf("usage: smashmem graph blast <node_id>")
		}
		printResult(opts, mustAPI(opts, http.MethodPost, "/api/v1/graph/analyzers/blast_radius/run", map[string]any{"node_id": args[1]}))
	case "drift":
		printResult(opts, mustAPI(opts, http.MethodPost, "/api/v1/graph/analyzers/drift_audit/run", map[string]any{}))
	case "overlays":
		printResult(opts, mustAPI(opts, http.MethodGet, "/api/v1/graph/overlays", nil))
	case "edge-types":
		printResult(opts, mustAPI(opts, http.MethodGet, "/api/v1/graph/edge-types", nil))
	default:
		fatalf("unknown graph subcommand %q", args[0])
	}
}

func runGuard(opts cliOpts, args []string) {
	if len(args) == 0 || args[0] != "check" {
		fatalf("usage: smashmem guard check --tool <name> [--arg k=v] [--ident k]")
	}
	fs := flag.NewFlagSet("guard check", flag.ExitOnError)
	tool := fs.String("tool", "", "Tool name")
	argKV := fs.String("arg", "", "Comma-separated key=value arguments")
	idents := fs.String("ident", "", "Comma-separated identifier arg keys")
	_ = fs.Parse(args[1:])
	if *tool == "" {
		fatalf("--tool is required")
	}
	callArgs := map[string]any{}
	if *argKV != "" {
		for _, pair := range strings.Split(*argKV, ",") {
			if k, v, ok := strings.Cut(pair, "="); ok {
				callArgs[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
	}
	var identList []string
	if *idents != "" {
		for _, k := range strings.Split(*idents, ",") {
			if k = strings.TrimSpace(k); k != "" {
				identList = append(identList, k)
			}
		}
	}
	printResult(opts, mustAPI(opts, http.MethodPost, "/api/v1/guard/check", map[string]any{
		"tools":      map[string]string{*tool: "write"},
		"ident_args": identList,
		"calls":      []map[string]any{{"tool": *tool, "args": callArgs}},
	}))
}

func runWorkingMemory(opts cliOpts, args []string) {
	if len(args) == 0 || args[0] == "show" {
		printResult(opts, mustAPI(opts, http.MethodGet, "/api/v1/working-memory", nil))
		return
	}
	switch args[0] {
	case "refresh":
		printResult(opts, mustAPI(opts, http.MethodPost, "/api/v1/working-memory/refresh", map[string]any{}))
	case "set":
		content := strings.Join(args[1:], " ")
		printResult(opts, mustAPI(opts, http.MethodPut, "/api/v1/working-memory", map[string]any{"content": content}))
	default:
		fatalf("unknown working-memory subcommand %q", args[0])
	}
}

func runLLM(ctx context.Context, cfg config.Config, opts cliOpts, args []string) {
	if len(args) == 0 || args[0] == "status" {
		st := mustAPI(opts, http.MethodGet, "/status", nil)
		if m, ok := st.(map[string]any); ok {
			printResult(opts, m["llm"])
			return
		}
		printResult(opts, st)
		return
	}
	switch args[0] {
	case "magpie":
		printResult(opts, mustAPI(opts, http.MethodGet, "/api/v1/llm/magpie", nil))
	case "usage":
		if err := execLLMUsage(opts, args[1:], os.Stdout); err != nil {
			fatalf("llm usage: %v", err)
		}
	case "limit", "limits":
		if err := execLLMLimit(opts, args[1:], os.Stdout); err != nil {
			fatalf("llm limit: %v", err)
		}
	case "use-magpie":
		model := ""
		if len(args) >= 2 {
			model = args[1]
		}
		printResult(opts, mustAPI(opts, http.MethodPost, "/api/v1/llm/magpie/connect", map[string]any{"model": model}))
	case "distill":
		if len(args) < 2 {
			fatalf("usage: smashmem llm distill <thread_id>")
		}
		printResult(opts, mustAPI(opts, http.MethodPost, "/api/v1/llm/distill/"+url.PathEscape(args[1]), map[string]any{}))
	case "suggest-links":
		if len(args) < 2 {
			fatalf("usage: smashmem llm suggest-links <doc>")
		}
		printResult(opts, mustAPI(opts, http.MethodPost, "/api/v1/llm/suggest-links/"+url.PathEscape(args[1]), map[string]any{}))
	case "feynman":
		runLLMFeynman(ctx, cfg, opts, args[1:])
	case "cleanup-links":
		runLLMCleanupLinks(ctx, cfg, opts, args[1:])
	default:
		fatalf("unknown llm subcommand %q", args[0])
	}
}

func runLLMCleanupLinks(ctx context.Context, cfg config.Config, opts cliOpts, args []string) {
	fs := flag.NewFlagSet("llm cleanup-links", flag.ExitOnError)
	dryRun := fs.Bool("dry-run", false, "Preview cleanup counts without writing new revisions")
	withdrawEphemeral := fs.Bool("withdraw-ephemeral", false, "Also withdraw transient LLM status noise memories")
	_ = fs.Parse(args)

	pg, err := runtime.Start(ctx, cfg)
	if err != nil {
		fatalf("llm cleanup-links postgres: %v", err)
	}
	defer pg.Stop()

	s := store.New(pg.Pool(), cfg.Scope)
	rep, err := daemon.CleanupInferredClosureLinks(ctx, s, daemon.CleanupOptions{
		DryRun:            *dryRun,
		WithdrawEphemeral: *withdrawEphemeral,
	})
	if err != nil {
		printResult(opts, rep)
		fatalf("llm cleanup-links: %v", err)
	}
	printResult(opts, rep)
}

func execLLMUsage(opts cliOpts, args []string, w io.Writer) error {
	fs := flag.NewFlagSet("llm usage", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	period := fs.String("period", "today", "Time window: 5h | today | 7d | 30d")
	refresh := fs.Bool("refresh", false, "Bypass short TTL cache and re-read Magpie gateway")
	jsonFlag := fs.Bool("json", false, "Emit raw JSON output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 && !strings.HasPrefix(fs.Arg(0), "-") {
		*period = fs.Arg(0)
	}
	q := url.Values{}
	q.Set("period", *period)
	if *refresh {
		q.Set("refresh", "1")
	}
	res, err := callAPI(opts, http.MethodGet, "/api/v1/llm/usage?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	raw, _ := json.Marshal(res)
	if opts.rawJSON || *jsonFlag {
		var pretty bytes.Buffer
		_ = json.Indent(&pretty, raw, "", "  ")
		pretty.WriteByte('\n')
		_, _ = w.Write(pretty.Bytes())
		return nil
	}
	var snap llm.UsageSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return err
	}
	renderCLILLMUsage(w, snap)
	return nil
}

func execLLMLimit(opts cliOpts, args []string, w io.Writer) error {
	fs := flag.NewFlagSet("llm limit", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	window := fs.String("window", "", "Budget window: off | 5h | day | week | month")
	tokensRaw := fs.String("tokens", "", "Token ceiling for window (e.g. 500000, 500k, 2m; 0 clears)")
	costRaw := fs.String("cost", "", "USD ceiling for window (e.g. 2.50; 0 clears)")
	stopPct := fs.Int("stop-at-pct", 0, "Magpie subscription window stop-loss % (0..100; 0 clears)")
	provider := fs.String("provider", "", "Magpie subscription provider filter (\"\", \"any\", or provider id)")
	off := fs.Bool("off", false, "Disable all LLM budget guardrails")
	jsonFlag := fs.Bool("json", false, "Emit raw JSON output")
	if err := fs.Parse(args); err != nil {
		return err
	}

	setFlags := map[string]bool{}
	fs.Visit(func(f *flag.Flag) {
		setFlags[f.Name] = true
	})
	mutating := *off || setFlags["window"] || setFlags["tokens"] || setFlags["cost"] || setFlags["stop-at-pct"] || setFlags["provider"]
	if !mutating {
		return execLLMUsage(cliOpts{apiURL: opts.apiURL, rawJSON: opts.rawJSON || *jsonFlag}, []string{"--period", "today"}, w)
	}
	if setFlags["stop-at-pct"] && (*stopPct < 0 || *stopPct > 100) {
		return fmt.Errorf("invalid --stop-at-pct %d (must be between 0 and 100)", *stopPct)
	}

	cfgRes, err := callAPI(opts, http.MethodGet, "/api/v1/config", nil)
	if err != nil {
		return err
	}
	cfgRaw, _ := json.Marshal(cfgRes)
	var curCfg config.Config
	_ = json.Unmarshal(cfgRaw, &curCfg)
	lim := curCfg.LLM.Limits.Normalize()

	if *off {
		lim = config.LLMLimitsConfig{
			Enabled:         false,
			Window:          "off",
			MaxTokens:       0,
			MaxCostUSD:      0,
			StopAtWindowPct: 0,
			QuotaProvider:   "",
		}
	} else {
		if setFlags["window"] {
			lim.Window = *window
		}
		if setFlags["tokens"] {
			tok, perr := parseHumanTokensCLI(*tokensRaw)
			if perr != nil {
				return perr
			}
			lim.MaxTokens = tok
		}
		if setFlags["cost"] {
			usd, perr := strconv.ParseFloat(strings.TrimPrefix(strings.TrimSpace(*costRaw), "$"), 64)
			if perr != nil || math.IsNaN(usd) || math.IsInf(usd, 0) || usd < 0 {
				return fmt.Errorf("invalid --cost %q", *costRaw)
			}
			lim.MaxCostUSD = usd
		}
		if setFlags["stop-at-pct"] {
			lim.StopAtWindowPct = *stopPct
		}
		if setFlags["provider"] {
			lim.QuotaProvider = *provider
		}
		// If user passes a positive --tokens or --cost without --window after a previous --off / Window="off",
		// automatically re-enable the default daily periodic window.
		if !setFlags["window"] && (lim.Window == "off" || lim.Window == "") &&
			((setFlags["tokens"] && lim.MaxTokens > 0) || (setFlags["cost"] && lim.MaxCostUSD > 0)) {
			lim.Window = "day"
		}
		lim = lim.Normalize()
		lim.Enabled = (lim.Window != "off" && (lim.MaxTokens > 0 || lim.MaxCostUSD > 0)) || lim.StopAtWindowPct > 0
	}

	res, err := callAPI(opts, http.MethodPut, "/api/v1/config/llm/limits", lim)
	if err != nil {
		return err
	}
	raw, _ := json.Marshal(res)
	if opts.rawJSON || *jsonFlag {
		var pretty bytes.Buffer
		_ = json.Indent(&pretty, raw, "", "  ")
		pretty.WriteByte('\n')
		_, _ = w.Write(pretty.Bytes())
		return nil
	}
	var snap llm.UsageSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return err
	}
	renderCLILLMUsage(w, snap)
	return nil
}

func parseHumanTokensCLI(raw string) (int64, error) {
	s := strings.ToLower(strings.TrimSpace(strings.ReplaceAll(raw, ",", "")))
	if s == "" || s == "off" || s == "none" {
		return 0, nil
	}
	mult := 1.0
	switch {
	case strings.HasSuffix(s, "k"):
		mult = 1_000
		s = strings.TrimSpace(strings.TrimSuffix(s, "k"))
	case strings.HasSuffix(s, "m"):
		mult = 1_000_000
		s = strings.TrimSpace(strings.TrimSuffix(s, "m"))
	}
	val, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val < 0 || val*mult > float64(math.MaxInt64/2) {
		return 0, fmt.Errorf("invalid token limit %q", raw)
	}
	return int64(val * mult), nil
}

func formatIntCommasCLI(n int64) string {
	neg := n < 0
	if neg {
		n = -n
	}
	s := strconv.FormatInt(n, 10)
	if len(s) <= 3 {
		if neg {
			return "-" + s
		}
		return s
	}
	var out []byte
	rem := len(s) % 3
	if rem > 0 {
		out = append(out, s[:rem]...)
		if len(s) > rem {
			out = append(out, ',')
		}
	}
	for i := rem; i < len(s); i += 3 {
		out = append(out, s[i:i+3]...)
		if i+3 < len(s) {
			out = append(out, ',')
		}
	}
	if neg {
		return "-" + string(out)
	}
	return string(out)
}

func renderCLILLMUsage(w io.Writer, snap llm.UsageSnapshot) {
	costLabel := "unpriced"
	if snap.Totals.Priced {
		costLabel = fmt.Sprintf("$%.4f", snap.Totals.CostUSD)
	}
	fmt.Fprintf(w, "LLM Usage (%s · %s · model=%s · source=%s)\n", snap.Period, snap.Provider, snap.Model, snap.Source)
	fmt.Fprintf(w, "  Tokens:   %s total (%s input, %s output, %s reasoning)\n",
		formatIntCommasCLI(snap.Totals.TotalTokens),
		formatIntCommasCLI(snap.Totals.InputTokens),
		formatIntCommasCLI(snap.Totals.OutputTokens),
		formatIntCommasCLI(snap.Totals.ReasoningTokens))
	fmt.Fprintf(w, "  KV Cache: %.1f%% hit (%s read, %s write)\n",
		snap.Totals.CacheHitPct,
		formatIntCommasCLI(snap.Totals.CacheReadTokens),
		formatIntCommasCLI(snap.Totals.CacheWriteTokens))
	fmt.Fprintf(w, "  Calls:    %s (%s errors, %s budget-blocked) · Cost: %s\n",
		formatIntCommasCLI(snap.Totals.Calls),
		formatIntCommasCLI(snap.Totals.Errors),
		formatIntCommasCLI(snap.Totals.BudgetBlocked),
		costLabel)

	fmt.Fprintln(w, "\n  By Task:")
	for _, row := range snap.ByTask {
		rowCost := "—"
		if row.Priced {
			rowCost = fmt.Sprintf("$%.4f", row.CostUSD)
		}
		kvStr := "—"
		if row.CacheReadTokens > 0 {
			kvStr = fmt.Sprintf("%.0f%%", row.CacheHitPct)
		}
		fmt.Fprintf(w, "    %-8s  calls=%-5d blocked=%-4d tokens=%-10s kv=%-4s cost=%-9s avg=%.0fms\n",
			row.Task, row.Calls, row.BudgetBlocked, formatIntCommasCLI(row.TotalTokens), kvStr, rowCost, row.AvgLatencyMs)
	}

	if snap.GatewayCache != nil || len(snap.PeerAgents) > 0 || (snap.AgentImpact != nil && snap.AgentImpact.TotalChecks > 0) {
		if snap.GatewayCache != nil {
			gw := snap.GatewayCache
			fmt.Fprintf(w, "\n  External Agent KV Cache (Magpie Gateway · %.1f%% hit · %s read, %s write):\n",
				gw.CacheHitPct,
				formatIntCommasCLI(gw.CacheReadTokens),
				formatIntCommasCLI(gw.CacheWriteTokens))
		} else {
			fmt.Fprintln(w, "\n  External Agent KV Cache:")
		}
		for _, peer := range snap.PeerAgents {
			fmt.Fprintf(w, "    %-14s %5.1f%% hit (%s read, %s uncached, %s calls)\n",
				peer.Name,
				peer.CacheHitPct,
				formatIntCommasCLI(peer.CacheReadTokens),
				formatIntCommasCLI(peer.InputTokens),
				formatIntCommasCLI(peer.Calls))
		}
		if snap.AgentImpact != nil && snap.AgentImpact.TotalChecks > 0 {
			imp := snap.AgentImpact
			fmt.Fprintf(w, "    Prefix Guard   %5.1f%% 0-byte passthrough (%d/%d checks; %d sticky briefs, avg %d B)\n",
				imp.PassthroughPct,
				imp.ZeroBytePassthroughs,
				imp.TotalChecks,
				imp.StickyInjections,
				imp.AvgInjectedBytes)
		}
	}

	if len(snap.Quotas) > 0 {
		fmt.Fprintln(w, "\n  Magpie Subscription Windows:")
		for _, q := range snap.Quotas {
			for _, win := range q.Windows {
				resetTxt := ""
				if !win.ResetsAt.IsZero() {
					resetTxt = " (resets " + win.ResetsAt.In(time.Local).Format("01-02 15:04") + ")"
				}
				fmt.Fprintf(w, "    %-14s %-10s %.0f%% used%s\n", q.Name, win.Name, win.UsedPct, resetTxt)
			}
		}
	}

	b := snap.Budget
	guardState := "Off"
	if b.Enabled {
		guardState = "Within limit"
		if b.Tripped {
			guardState = "PAUSED (" + b.TripReason + ")"
		}
	}
	fmt.Fprintf(w, "\n  Budget Guard: %s (window=%s", guardState, b.Window)
	if b.MaxTokens > 0 {
		fmt.Fprintf(w, ", tokens=%s/%s", formatIntCommasCLI(b.UsedTokens), formatIntCommasCLI(b.MaxTokens))
	}
	if b.MaxCostUSD > 0 {
		fmt.Fprintf(w, ", usd=$%.4f/$%.4f", b.UsedCostUSD, b.MaxCostUSD)
	}
	if b.StopAtWindowPct > 0 {
		fmt.Fprintf(w, ", subscription_stop=%d%%", b.StopAtWindowPct)
	}
	fmt.Fprintln(w, ")")
	if b.Tripped && b.TripMessage != "" {
		fmt.Fprintf(w, "  Notice: %s\n", b.TripMessage)
	}
}

func runLLMFeynman(ctx context.Context, cfg config.Config, opts cliOpts, args []string) {
	fs := flag.NewFlagSet("llm feynman", flag.ExitOnError)
	sourcesCSV := fs.String("sources", "claude,codex,agy,pi", "Comma-separated sources (claude,codex,agy,pi)")
	workers := fs.Int("workers", 8, "Concurrent LLM workers (1-32)")
	model := fs.String("model", "", "Override LLM model ID (e.g. catsco/deepseek-flash)")
	baseURL := fs.String("base-url", "", "Override LLM base URL")
	skipImport := fs.Bool("skip-import", false, "Skip session import phase")
	importOnly := fs.Bool("import-only", false, "Only run full session import (skip distill & links)")
	skipLinks := fs.Bool("skip-links", false, "Skip SuggestLinks phase")
	forceBrief := fs.Bool("force-brief", false, "Always refresh today's Working Memory brief")
	distillTimeout := fs.Duration("distill-timeout", 120*time.Second, "Per-thread timeout for DistillThread")
	maxThreads := fs.Int("max-threads", 0, "Optional cap on threads to distill (0 = all)")
	maxLinks := fs.Int("max-links", 0, "Optional cap on docs to link (0 = all)")
	_ = fs.Parse(args)

	if strings.TrimSpace(*model) != "" {
		cfg.LLM.Model = strings.TrimSpace(*model)
		cfg.LLM.Enabled = true
	}
	if strings.TrimSpace(*baseURL) != "" {
		cfg.LLM.BaseURL = strings.TrimSpace(*baseURL)
		cfg.LLM.Enabled = true
	}
	var sources []string
	for _, s := range strings.Split(*sourcesCSV, ",") {
		if s = strings.TrimSpace(s); s != "" {
			sources = append(sources, s)
		}
	}

	pg, err := runtime.Start(ctx, cfg)
	if err != nil {
		fatalf("llm feynman postgres: %v", err)
	}
	defer pg.Stop()

	s := store.New(pg.Pool(), cfg.Scope)
	if err := s.Migrate(ctx); err != nil {
		fatalf("llm feynman migrate: %v", err)
	}
	imp := importers.NewManager(s, cfg.Sources)
	llmSvc := llm.New(s, cfg.LLM)
	if cfg.LLM.Enabled {
		if applied, _, aerr := llmSvc.ApplyConfigWithLimits(ctx, cfg.LLM); aerr == nil {
			cfg.LLM = applied
		}
	}

	rep, err := daemon.RunFeynmanBackfill(ctx, s, imp, llmSvc, daemon.FeynmanOptions{
		Sources:        sources,
		Workers:        *workers,
		SkipImport:     *skipImport,
		SkipDistill:    *importOnly,
		SkipLinks:      *skipLinks || *importOnly,
		ForceBrief:     *forceBrief,
		DistillTimeout: *distillTimeout,
		MaxThreads:     *maxThreads,
		MaxLinkDocs:    *maxLinks,
		Progress: func(p daemon.FeynmanProgress) {
			fmt.Fprintf(os.Stderr, "[feynman] phase=%s src=%s %d/%d mems=+%d links=+%d skip=%d err=%d elapsed=%s\n",
				p.Phase, p.Source, p.Done, p.Total, p.CommittedMemories, p.CommittedLinks, p.Skipped, p.Errors, p.Elapsed.Round(time.Second))
		},
		LogError: func(phase, target string, err error) {
			fmt.Fprintf(os.Stderr, "[feynman] ERROR phase=%s target=%s: %v\n", phase, target, err)
		},
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		printResult(opts, rep)
		fatalf("llm feynman: %v", err)
	}
	printResult(opts, rep)
}

func runSync(ctx context.Context, cfg config.Config, opts cliOpts, args []string) {
	sub := "status"
	if len(args) > 0 {
		sub = args[0]
	}
	switch sub {
	case "status":
		printResult(opts, mustAPI(opts, http.MethodGet, "/api/v1/sync/status", nil))
	case "now":
		printResult(opts, mustAPI(opts, http.MethodPost, "/api/v1/sync/now", map[string]any{}))
	case "export":
		if len(args) < 2 {
			fatalf("usage: smashmem sync export <output.smashsync.json.gz>")
		}
		pg, err := runtime.Start(ctx, cfg)
		if err != nil {
			fatalf("sync export postgres: %v", err)
		}
		defer pg.Stop()
		s := store.New(pg.Pool(), cfg.Scope)
		if err := s.Migrate(ctx); err != nil {
			fatalf("sync migrate: %v", err)
		}
		n, err := syncer.New(s, cfg.Sync).ExportFile(ctx, args[1])
		if err != nil {
			fatalf("sync export: %v", err)
		}
		printResult(opts, map[string]any{"exported_file": args[1], "bytes": n})
	case "import":
		if len(args) < 2 {
			fatalf("usage: smashmem sync import <input.smashsync.json.gz>")
		}
		pg, err := runtime.Start(ctx, cfg)
		if err != nil {
			fatalf("sync import postgres: %v", err)
		}
		defer pg.Stop()
		s := store.New(pg.Pool(), cfg.Scope)
		if err := s.Migrate(ctx); err != nil {
			fatalf("sync migrate: %v", err)
		}
		ms, err := syncer.New(s, cfg.Sync).ImportFile(ctx, args[1])
		if err != nil {
			fatalf("sync import: %v", err)
		}
		printResult(opts, ms)
	default:
		fatalf("unknown sync subcommand %q (expected status|now|export|import)", sub)
	}
}

func runDB(ctx context.Context, cfg config.Config, opts cliOpts, args []string) {
	if len(args) == 0 {
		fatalf("usage: smashmem db <compact-vis|rehydrate-vis|restore-vis-backup|compact-sources|rehydrate-sources|compact-content|rehydrate-content> [flags]")
	}
	sub := args[0]
	rest := args[1:]

	pg, err := runtime.Start(ctx, cfg)
	if err != nil {
		fatalf("db postgres: %v", err)
	}
	defer pg.Stop()

	s := store.New(pg.Pool(), cfg.Scope)
	out, err := executeDBCommand(ctx, s, sub, rest)
	if err != nil {
		fatalf("db %s: %v", sub, err)
	}
	printResult(opts, out)
}

func executeDBCommand(ctx context.Context, s *store.Store, sub string, rest []string) (any, error) {
	switch sub {
	case "compact-vis":
		fs := flag.NewFlagSet("db compact-vis", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		apply := fs.Bool("apply", false, "Apply compaction changes (default is read-only dry-run)")
		prune := fs.Bool("prune", false, "After verified backfill, delete redundant rows from pm_hg_vis")
		vacuumFull := fs.Bool("vacuum-full", false, "Run VACUUM FULL pm_hg_vis after --prune to reclaim OS disk space")
		swap := fs.Bool("swap", false, "After verified backfill, atomically swap pm_hg_vis (maintenance window; avoids DELETE WAL)")
		dropBackup := fs.Bool("drop-backup", false, "Drop pm_hg_vis_legacy_backup immediately after --swap (default keeps backup)")
		scope := fs.String("scope", "", "Optional scope filter (empty = all scopes)")
		session := fs.String("session", "", "Optional session_id filter")
		minRows := fs.Int("min-vis-rows", 2, "Minimum explicit pm_hg_vis rows per session to consider")
		maxSessions := fs.Int("max-sessions", 0, "Optional batch cap on number of sessions (0 = all)")
		if err := fs.Parse(rest); err != nil {
			return nil, err
		}

		if (*prune || *vacuumFull || *swap || *dropBackup) && !*apply {
			return nil, errors.New("--prune, --vacuum-full, --swap, and --drop-backup require --apply")
		}
		if *prune && *swap {
			return nil, errors.New("choose either --prune or --swap, not both")
		}
		if *vacuumFull && !*prune {
			return nil, errors.New("--vacuum-full requires --prune")
		}
		if *dropBackup && !*swap {
			return nil, errors.New("--drop-backup requires --swap")
		}
		if *swap && (strings.TrimSpace(*scope) != "" || strings.TrimSpace(*session) != "" || *maxSessions > 0) {
			return nil, errors.New("--swap rewrites pm_hg_vis for the entire database and cannot be combined with --scope, --session, or --max-sessions; run filtered --apply backfill batches first, then run --apply --swap without filters")
		}
		rep, err := s.PG().CompactHistoricalVis(ctx, pgstore.CompactVisOptions{
			Scope:       *scope,
			SessionID:   *session,
			MinVisRows:  *minRows,
			MaxSessions: *maxSessions,
			DryRun:      !*apply,
			PruneLegacy: *apply && *prune,
			VacuumFull:  *apply && *prune && *vacuumFull,
		})
		if err != nil {
			return nil, err
		}
		if *apply && *swap {
			swapRep, err := s.PG().SwapCompactedVisTable(ctx, *dropBackup)
			if err != nil {
				return nil, fmt.Errorf("swap: %w", err)
			}
			return map[string]any{
				"compaction": rep,
				"swap":       swapRep,
			}, nil
		}
		return rep, nil
	case "rehydrate-vis":
		fs := flag.NewFlagSet("db rehydrate-vis", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		apply := fs.Bool("apply", false, "Confirm rehydrating compact vis specs back into pm_hg_vis for legacy rollback")
		scope := fs.String("scope", "", "Optional scope filter (empty = all scopes)")
		session := fs.String("session", "", "Optional session_id filter")
		if err := fs.Parse(rest); err != nil {
			return nil, err
		}
		if !*apply {
			return nil, errors.New("rehydrate-vis writes expanded rows into pm_hg_vis; pass --apply to confirm")
		}
		return s.PG().RehydrateHistoricalVis(ctx, *scope, *session)
	case "restore-vis-backup":
		fs := flag.NewFlagSet("db restore-vis-backup", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		apply := fs.Bool("apply", false, "Confirm swapping pm_hg_vis_legacy_backup back into pm_hg_vis")
		if err := fs.Parse(rest); err != nil {
			return nil, err
		}
		if !*apply {
			return nil, errors.New("restore-vis-backup replaces pm_hg_vis with pm_hg_vis_legacy_backup; pass --apply to confirm")
		}
		if err := s.PG().RestoreSwappedVisBackup(ctx); err != nil {
			return nil, err
		}
		return map[string]any{"restored": true, "table": "pm_hg_vis"}, nil
	case "compact-sources":
		fs := flag.NewFlagSet("db compact-sources", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		apply := fs.Bool("apply", false, "Apply 64 KiB M0 source chunk compaction (default is read-only dry-run)")
		scope := fs.String("scope", "", "Optional scope filter (empty = all scopes)")
		sourceID := fs.String("source", "", "Optional source_id filter")
		minBytes := fs.Int("min-bytes", pgstore.DefaultSourceChunkSize, "Minimum inline byte size to compact (default 65536)")
		maxSources := fs.Int("max-sources", 0, "Optional batch cap on number of sources (0 = all)")
		pruneOrphans := fs.Bool("prune-orphans", false, "Prune unreferenced pm_source_chunks rows after compaction")
		vacuumFull := fs.Bool("vacuum-full", false, "Run VACUUM FULL pm_sources after compaction to reclaim OS disk space")
		if err := fs.Parse(rest); err != nil {
			return nil, err
		}
		if (*pruneOrphans || *vacuumFull) && !*apply {
			return nil, errors.New("--prune-orphans and --vacuum-full require --apply")
		}
		if *vacuumFull && (strings.TrimSpace(*scope) != "" || strings.TrimSpace(*sourceID) != "" || *maxSources > 0) {
			return nil, errors.New("--vacuum-full rewrites pm_sources for the entire database and cannot be combined with --scope, --source, or --max-sources")
		}
		return s.PG().CompactHistoricalSources(ctx, pgstore.CompactSourcesOptions{
			Scope:             *scope,
			SourceID:          *sourceID,
			MinBytes:          *minBytes,
			MaxSources:        *maxSources,
			DryRun:            !*apply,
			PruneOrphanChunks: *apply && *pruneOrphans,
			VacuumFull:        *apply && *vacuumFull,
		})
	case "rehydrate-sources":
		fs := flag.NewFlagSet("db rehydrate-sources", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		apply := fs.Bool("apply", false, "Apply verified rollback from chunked M0 sources back into inline pm_sources.body (default is dry-run)")
		scope := fs.String("scope", "", "Optional scope filter (empty = all scopes)")
		sourceID := fs.String("source", "", "Optional source_id filter")
		maxSources := fs.Int("max-sources", 0, "Optional batch cap on number of sources (0 = all)")
		pruneOrphans := fs.Bool("prune-orphans", false, "Prune pm_source_chunks rows no longer referenced by any source")
		if err := fs.Parse(rest); err != nil {
			return nil, err
		}
		if *pruneOrphans && !*apply {
			return nil, errors.New("--prune-orphans requires --apply")
		}
		return s.PG().RehydrateHistoricalSources(ctx, pgstore.RehydrateSourcesOptions{
			Scope:             *scope,
			SourceID:          *sourceID,
			MaxSources:        *maxSources,
			DryRun:            !*apply,
			PruneOrphanChunks: *apply && *pruneOrphans,
		})
	case "compact-content":
		fs := flag.NewFlagSet("db compact-content", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		apply := fs.Bool("apply", false, "Apply per-scope shared content compaction for projections and/or artifacts (default is read-only dry-run)")
		scope := fs.String("scope", "", "Optional scope filter (empty = all scopes)")
		target := fs.String("target", pgstore.ContentTargetAll, "Target tables: all|projections|artifacts")
		batchSize := fs.Int("batch-size", 5000, "Rows per verified transactional batch")
		maxRows := fs.Int("max-rows", 0, "Optional per-table cap per run (0 = all candidates)")
		pruneOrphans := fs.Bool("prune-orphans", false, "Prune unreferenced shared body rows after compaction")
		vacuumFull := fs.Bool("vacuum-full", false, "Run VACUUM FULL on compacted tables after compaction to reclaim OS disk space")
		if err := fs.Parse(rest); err != nil {
			return nil, err
		}
		if (*pruneOrphans || *vacuumFull) && !*apply {
			return nil, errors.New("--prune-orphans and --vacuum-full require --apply")
		}
		if *vacuumFull && (strings.TrimSpace(*scope) != "" || *maxRows > 0) {
			return nil, errors.New("--vacuum-full rewrites whole tables and cannot be combined with --scope or --max-rows")
		}
		return s.PG().CompactHistoricalContent(ctx, pgstore.CompactContentOptions{
			Scope:             *scope,
			Target:            *target,
			BatchSize:         *batchSize,
			MaxRows:           *maxRows,
			DryRun:            !*apply,
			PruneOrphanBodies: *apply && *pruneOrphans,
			VacuumFull:        *apply && *vacuumFull,
		})
	case "rehydrate-content":
		fs := flag.NewFlagSet("db rehydrate-content", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		apply := fs.Bool("apply", false, "Apply verified rollback from shared content back into inline pm_projections.body / pm_hg_artifacts.body (default is dry-run)")
		scope := fs.String("scope", "", "Optional scope filter (empty = all scopes)")
		target := fs.String("target", pgstore.ContentTargetAll, "Target tables: all|projections|artifacts")
		batchSize := fs.Int("batch-size", 5000, "Rows per verified transactional batch")
		maxRows := fs.Int("max-rows", 0, "Optional per-table cap per run (0 = all candidates)")
		pruneOrphans := fs.Bool("prune-orphans", false, "Prune unreferenced shared body rows after rehydration")
		if err := fs.Parse(rest); err != nil {
			return nil, err
		}
		if *pruneOrphans && !*apply {
			return nil, errors.New("--prune-orphans requires --apply")
		}
		return s.PG().RehydrateHistoricalContent(ctx, pgstore.RehydrateContentOptions{
			Scope:             *scope,
			Target:            *target,
			BatchSize:         *batchSize,
			MaxRows:           *maxRows,
			DryRun:            !*apply,
			PruneOrphanBodies: *apply && *pruneOrphans,
		})
	default:
		return nil, fmt.Errorf("unknown db subcommand %q (expected compact-vis|rehydrate-vis|restore-vis-backup|compact-sources|rehydrate-sources|compact-content|rehydrate-content)", sub)
	}
}

func runConfig(cfg config.Config, opts cliOpts, args []string) {
	sub := "show"
	if len(args) > 0 {
		sub = args[0]
	}
	switch sub {
	case "path":
		fmt.Println(cfg.ConfigPath())
	case "init":
		if err := config.Save(cfg); err != nil {
			fatalf("save config: %v", err)
		}
		printResult(opts, map[string]any{"config_path": cfg.ConfigPath(), "saved": true})
	case "show":
		_ = config.EnsureSaved(cfg)
		safe := cfg
		if safe.LLM.APIKey != "" {
			safe.LLM.APIKey = "********"
		}
		printResult(opts, map[string]any{"config_path": cfg.ConfigPath(), "config": safe})
	default:
		fatalf("unknown config subcommand %q (expected show|init|path)", sub)
	}
}

func runAPIInspect(opts cliOpts, args []string) {
	if len(args) == 0 || args[0] == "routes" {
		printResult(opts, mustAPI(opts, http.MethodGet, "/api/v1/endpoints", nil))
		return
	}
	switch args[0] {
	case "spec":
		printResult(opts, mustAPI(opts, http.MethodGet, "/openapi.json", nil))
	case "logs":
		printResult(opts, mustAPI(opts, http.MethodGet, "/api/v1/audit/requests", nil))
	default:
		fatalf("unknown api subcommand %q (expected routes|spec|logs)", args[0])
	}
}

func runAgent(opts cliOpts, args []string) {
	sub := "status"
	if len(args) > 0 {
		sub = args[0]
	}
	rest := []string{}
	if len(args) > 1 {
		rest = args[1:]
	}

	switch sub {
	case "status":
		skillDirs := agentkit.DefaultSkillDirs()
		skills := map[string]bool{}
		for _, d := range skillDirs {
			p := filepath.Join(d, "smashmem", "SKILL.md")
			skills[p] = pathExists(p)
		}
		_, err := callAPI(opts, http.MethodGet, "/health", nil)
		printResult(opts, map[string]any{
			"mode":              "pull-only (zero-hook)",
			"hooks_installed":   0,
			"mcp_lite_http_url": strings.TrimRight(opts.apiURL, "/") + "/mcp",
			"mcp_full_http_url": strings.TrimRight(opts.apiURL, "/") + "/mcp/full",
			"daemon_reachable":  err == nil,
			"skills":            skills,
		})
	case "mcp-config":
		fs := flag.NewFlagSet("agent mcp-config", flag.ExitOnError)
		stdio := fs.Bool("stdio", false, "Emit stdio command config instead of Streamable HTTP URL")
		full := fs.Bool("full", false, "Point to Full debug tool catalog instead of 4-tool Lite profile")
		bin := fs.String("bin", "", "Explicit smashmem binary path for --stdio")
		_ = fs.Parse(rest)
		transport := "http"
		if *stdio {
			transport = "stdio"
		}
		raw, err := agentkit.MCPConfigJSON(opts.apiURL, transport, *bin, *full)
		if err != nil {
			fatalf("mcp-config: %v", err)
		}
		fmt.Println(string(raw))
	case "install":
		fs := flag.NewFlagSet("agent install", flag.ExitOnError)
		skillDir := fs.String("skill-dir", "", "Override target skills directory (default ~/.agents/skills)")
		mcpFile := fs.String("mcp-file", "", "Optional JSON MCP config file to merge smashmem into")
		useMagpie := fs.Bool("magpie", false, "Install SmashMem native Magpie plugin (tools + gateway hooks + settings page)")
		syncInstructions := fs.Bool("instructions", true, "Sync 6-line seamless SmashMem guidance into Magpie Library Instructions when --magpie is used")
		magpiePluginDir := fs.String("magpie-plugin-dir", "", "Path to integrations/smashmem directory (auto-detected when omitted)")
		full := fs.Bool("full", false, "Use Full debug MCP catalog instead of 4-tool Lite profile")
		_ = fs.Parse(rest)

		var dirs []string
		if strings.TrimSpace(*skillDir) != "" {
			dirs = []string{strings.TrimSpace(*skillDir)}
		}
		installed, err := agentkit.InstallSkill(dirs)
		if err != nil {
			fatalf("install skill: %v", err)
		}
		res := map[string]any{
			"mode":             "pull-only (zero-hook)",
			"installed_skills": installed,
			"mcp_url":          strings.TrimRight(opts.apiURL, "/") + "/mcp",
		}
		if *full {
			res["mcp_url"] = strings.TrimRight(opts.apiURL, "/") + "/mcp/full"
		}
		if strings.TrimSpace(*mcpFile) != "" {
			p := store.NormalizeWorkspacePath(*mcpFile)
			if err := agentkit.MergeMCPConfigFile(p, opts.apiURL, *full); err != nil {
				fatalf("merge mcp-file %s: %v", p, err)
			}
			res["merged_mcp_file"] = p
		}
		if *useMagpie {
			pDir := resolveMagpiePluginDir(*magpiePluginDir)
			if pDir != "" {
				cmd := exec.Command("magpie", "plugin", "add", pDir)
				out, err := cmd.CombinedOutput()
				if err != nil {
					fatalf("magpie plugin add %s: %v (%s)", pDir, err, strings.TrimSpace(string(out)))
				}
				res["magpie_plugin_installed"] = pDir
				res["magpie_output"] = strings.TrimSpace(string(out))
			} else {
				mcpURL := res["mcp_url"].(string)
				cmd := exec.Command("magpie", "library", "mcp", "add", "smashmem", mcpURL, "--local")
				out, err := cmd.CombinedOutput()
				if err != nil {
					fatalf("magpie library mcp add: %v (%s)", err, strings.TrimSpace(string(out)))
				}
				res["magpie_registered"] = true
				res["magpie_output"] = strings.TrimSpace(string(out))
			}
			if *syncInstructions {
				curOut, err := exec.Command("magpie", "library", "instructions").Output()
				if err == nil {
					merged := agentkit.MergeInstructionsText(string(curOut))
					setCmd := exec.Command("magpie", "library", "instructions", "set", "-")
					setCmd.Stdin = strings.NewReader(merged)
					if setOut, serr := setCmd.CombinedOutput(); serr == nil {
						res["magpie_instructions_synced"] = true
					} else {
						res["magpie_instructions_error"] = strings.TrimSpace(string(setOut))
					}
				}
			}
		}
		printResult(opts, res)
	default:
		fatalf("unknown agent subcommand %q (expected status|mcp-config|install)", sub)
	}
}

func resolveMagpiePluginDir(override string) string {
	if strings.TrimSpace(override) != "" {
		p := store.NormalizeWorkspacePath(override)
		if pathExists(filepath.Join(p, "package.json")) {
			if abs, err := filepath.Abs(p); err == nil {
				return abs
			}
			return p
		}
	}
	var candidates []string
	if wd, err := os.Getwd(); err == nil {
		candidates = append(candidates, filepath.Join(wd, "integrations", "smashmem"))
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(exeDir, "integrations", "smashmem"),
			filepath.Join(exeDir, "..", "integrations", "smashmem"),
		)
	}
	for _, c := range candidates {
		if pathExists(filepath.Join(c, "package.json")) {
			if abs, err := filepath.Abs(c); err == nil {
				return abs
			}
			return c
		}
	}
	return ""
}

func mustAPI(opts cliOpts, method, path string, body any) any {
	out, err := callAPI(opts, method, path, body)
	if err != nil {
		fatalf("%s %s: %v", method, path, err)
	}
	return out
}

func callAPI(opts cliOpts, method, path string, body any) (any, error) {
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, strings.TrimRight(opts.apiURL, "/")+path, rdr)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-SmashMem-Transport", "cli")
	if callerAgent, callerSess := currentCallerIdentity(); callerAgent != "" {
		req.Header.Set("X-SmashMem-Agent", callerAgent)
		if callerSess != "" {
			req.Header.Set("X-SmashMem-Session", callerSess)
		}
	}
	if wd, err := os.Getwd(); err == nil && wd != "" {
		req.Header.Set("X-SmashMem-Workspace", wd)
	}
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := api.ClientForJob(client, path).Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot reach smashmemd at %s (start with 'smashmem serve'): %w", opts.apiURL, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		if resp.StatusCode >= 300 {
			return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(raw))
		}
		return string(raw), nil
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(raw))
	}
	return parsed, nil
}

func printResult(_ cliOpts, v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func pathExists(p string) bool {
	if p == "" {
		return false
	}
	_, err := os.Stat(p)
	return err == nil
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "smashmem: "+format+"\n", args...)
	os.Exit(1)
}
