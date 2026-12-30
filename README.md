# SmashMem

English · [中文](README.zh-CN.md)

Local graph memory workbench for coding agents on macOS — captures local agent sessions out-of-band, tracks project decisions with byte-level provenance, and serves pull-only recall across Desktop, TUI, CLI, HTTP, and MCP.

## How It Works

Most agent memory tools inject prompt hooks on every turn or search flat vector chunks without knowing whether a past note was superseded or retracted. SmashMem stays out of the agent hot path and organizes local history as a three-layer causal graph (`D → E → M0`) on PostgreSQL:

- **Zero-hook background capture**: Watches local session stores for **Claude Code**, **OpenAI Codex**, **Pi**, **Google Antigravity (`agy`)**, and **Harbor ATIF** in the background — no agent hooks and no startup context dumps.
- **Layer `D` (Decisions & Memories)**: Project-scoped decisions, facts, preferences, plans, insights, and procedures connected by typed links (`requires`, `corrects`, `supplements`, `supersedes`, `related`). Reads verify dependency closure fail-closed: required dependencies are delivered inline, while broken or withdrawn dependencies withhold the stale claim and state why.
- **Layer `E` (Execution Hypergraph)**: Session-scoped model turns, paired tool calls and returns, compaction checkpoints, rewound branches, and subagent delegations — enabling causal backtraces and deterministic write-guard checks before destructive tool calls.
- **Layer `M0` (Immutable Raw Sources)**: Lossless, SHA-256 byte-anchored session transcripts searchable via PostgreSQL full-text search without embeddings.

## Usage

### 1. Start the Workbench

Launching the Desktop app, TUI, or headless daemon automatically initializes and boots a managed PostgreSQL cluster in `~/.smashmem/pgdata` (port `14344`) and serves the local API, OpenAPI explorer (`/docs`), and MCP endpoint (`/mcp`) on `127.0.0.1:14343`:

```bash
# Launch native macOS Desktop workbench (menu bar tray + embedded engine)
open /Applications/SmashMem.app

# Or launch the interactive terminal UI (auto-starts embedded engine if offline)
smashmem tui

# Or run the headless daemon
smashmem serve
```

### 2. Import Sessions, Query Memories, and Trace Provenance

```bash
# Verify daemon reachability and discovered local agent session directories
smashmem doctor

# Incrementally import sessions from all 5 built-in adapters (or target one: claude|codex|pi|agy|atif)
smashmem import all --limit 30

# Record a project-scoped decision and search verified Layer-D memories
smashmem memories add --workspace . --type decision --title "PG16 Closure" --labels smash,pg \
  "Use REPEATABLE READ transactions when reproving dependency closures."
smashmem memories search --workspace . "REPEATABLE READ"

# Search raw Layer-M0 session transcripts (320-byte excerpts by default; pass --verbatim for full turns)
smashmem m0-search --workspace . "REPEATABLE READ"

# Inspect dependency closure, D -> E -> M0 provenance backtrace, and deterministic write guard
smashmem graph closure <doc_id>
smashmem graph backtrace D:<doc_id>
smashmem guard check --tool restore_snapshot --arg cluster=db1 --ident cluster
```

### 3. Connect Coding Agents (Zero-Hook Lite MCP)

Install the pull-only agent skill (`~/.agents/skills/smashmem/SKILL.md`) and inspect or register the 4-tool Lite MCP endpoint:

```bash
smashmem agent install
smashmem agent mcp-config
```

Output:

```json
{
  "mcpServers": {
    "smashmem": {
      "url": "http://127.0.0.1:14343/mcp"
    }
  }
}
```

You can also merge directly into an MCP config file (`smashmem agent install --mcp-file <path>`), install the native Magpie plugin [`integrations/smashmem`](integrations/smashmem) (`magpie plugin add ./integrations/smashmem` or `smashmem agent install --magpie` for Magpie MCP Hub tools, the `Plugins › SmashMem` live memory-flow stage & settings page, and opt-in gateway recall/capture), or run stdio MCP without a running daemon (`smashmem mcp`).

#### Optional Thin Pi Extension: `pi-smashmem`

If you use [Pi](https://github.com/earendil-works/pi) (including alongside `pi-vcc` for local JSONL compaction), you can install the standalone zero-dependency, fail-open extension [`pi-smashmem`](integrations/pi-smashmem) ([npm](https://www.npmjs.com/package/pi-smashmem)):

```bash
pi install npm:pi-smashmem
```

It never overrides `session_before_compact` (`pi-vcc` / Pi native compaction stays in charge) and adds only three Pi-exclusive hooks: one-shot post-compaction re-pinning of closure-verified Layer-D workspace constraints (`≤ 2000 B`), debounced non-blocking session import sync on `session_compact` / `agent_settled`, and deterministic `WriteGuard` checks on local write tools (`write` / `edit` / mutating `bash`). When `smashmemd` is offline, it fails open with zero impact on Pi.

## Install

### Prerequisites

- **macOS 13.0+** (Apple Silicon or Intel) for `SmashMem.app`
- **PostgreSQL 16 or 17** installed locally so `initdb` and `pg_ctl` are available for the managed `~/.smashmem/pgdata` cluster — or set `SMASHMEM_DSN` to an external PostgreSQL 16+ database:

```bash
brew install postgresql@16
```

### Prebuilt macOS Binaries

Download the Developer ID-signed and Apple-notarized universal archives from [GitHub Releases](https://github.com/pi-dal/SmashMem/releases):

- **Desktop App**: unzip `smashmem-desktop-<version>-darwin-universal.zip` and move `SmashMem.app` to `/Applications`.
- **CLI & MCP Binary**: extract `smashmem-<version>-darwin-universal.tar.gz` onto your `PATH`:

```bash
tar -xzf smashmem-*-darwin-universal.tar.gz
install -m 0755 smashmem ~/.local/bin/smashmem
smashmem version
```

### Build from Source

Building from source requires Go `1.27.5` and a sibling checkout of the SMASH kernel (`pledge-mem`). See [CONTRIBUTING.md](CONTRIBUTING.md) for source setup and `mise` tasks.

## Reference

### Lite MCP Tools

`POST http://127.0.0.1:14343/mcp` (HTTP) and `smashmem mcp` (stdio) expose a compact 4-tool **Lite** profile (~400 schema tokens). Append `/full` (`POST http://127.0.0.1:14343/mcp/full`) or pass `--full` (`smashmem mcp --full`) for the full debug and admin tool catalog.

| Tool | Purpose | Key Arguments |
| --- | --- | --- |
| `smash_recall` | Search or list Layer-D memories with fail-closed closure verification (`Cl_T`) and inline dependencies | `query`, `workspace`, `all_workspaces`, `unit_type`, `limit` |
| `smash_raw` | Search raw Layer-M0 session transcripts (`320B` excerpts by default) | `query`, `workspace`, `verbatim`, `exclude_source_id`, `cursor`, `limit` |
| `smash_trace` | Inspect dependency closure, revision history, `D → E → M0` backtrace, blast radius, or rewound branch contrasts | `target`, `mode` (`closure` \| `history` \| `backtrace` \| `blast_radius` \| `contrasts`), `artifact_id` |
| `smash_remember` | Explicitly add, link, or withdraw a Layer-D memory when instructed by the user | `action` (`add` \| `link` \| `withdraw`), `body`, `title`, `unit_type`, `workspace`, `doc`, `link_kind`, `dst_doc` |

### Session Importers

| Source ID | Agent / Format | Default Discovery Path |
| --- | --- | --- |
| `agy` | Google Antigravity (read-only SQLite + Protobuf) | `~/.gemini/antigravity-cli` |
| `atif` | Harbor ATIF-v1.8 (JSON / Tree-JSONL) | `~/.smashmem/atif` (or `$SMASHMEM_ATIF_DIR`) |
| `claude` | Claude Code (JSONL) | `~/.claude/projects/*/*.jsonl` |
| `codex` | OpenAI Codex (JSONL & `.jsonl.zst`, incl. archived sessions & compaction checkpoints) | `~/.codex/sessions/**/*.jsonl[.zst]` & sibling `archived_sessions` |
| `pi` | Pi Coding Agent (JSONL) | `~/.pi/agent/sessions/**/*.jsonl` |

### CLI Commands

Global flags: `--api-url <url>` (default `http://127.0.0.1:14343`), `--json` (`-j`).

| Command | Summary |
| --- | --- |
| `smashmem tui` | Interactive terminal workbench (Home, Graph, Memories, Threads, Guard, API) |
| `smashmem serve [--addr] [--watch]` | Run headless `smashmemd` daemon (managed PG + REST + `/docs` + `/mcp`) |
| `smashmem status` / `doctor` | Check daemon health, PostgreSQL version, layer counts, and importer paths |
| `smashmem import [all\|agy\|atif\|claude\|codex\|pi] [--limit N]` | Run incremental session import |
| `smashmem memories <list\|search\|add\|show\|history\|link\|withdraw>` | Manage Layer-D memories and typed dependency links (alias: `m`) |
| `smashmem threads <list\|show>` | List and inspect imported coding-agent sessions (alias: `t`) |
| `smashmem m0-search [--workspace .] [--verbatim] <query>` | Cursor-paged, pre-`LIMIT` visibility-gated full-text search over raw `M0` |
| `smashmem graph <layers\|closure\|backtrace\|blast\|drift\|overlays\|edge-types>` | Query the 3-layer graph, closures, overlays, and built-in analyzers (alias: `g`) |
| `smashmem backtrace <session_id> <artifact_id>` | Hierarchical cross-compaction and cross-subagent Layer-E backtrace |
| `smashmem sql "<SELECT ...>"` | Run read-only closure SQL over `v_active_d` and `v_visible_m0` |
| `smashmem guard check --tool <name> [--arg k=v] [--ident k]` | Evaluate deterministic `pledge-guard` checks for write tools |
| `smashmem working-memory <show\|refresh\|set>` | View, refresh, or update the daily Working Memory briefing (alias: `wm`) |
| `smashmem llm <status\|magpie\|use-magpie\|distill\|suggest-links\|feynman>` | Optional OpenAI-compatible / Magpie session distillation, link suggestion, and backfill |
| `smashmem sync <status\|now\|export\|import>` | Cross-device three-layer sync via folder/iCloud or remote HTTP peer |
| `smashmem agent <status\|mcp-config\|install>` | Zero-hook skill installer and MCP configuration generator |
| `smashmem config <show\|init\|path>` | Inspect or initialize `~/.smashmem/config.json` |
| `smashmem api <routes\|spec\|logs>` | Inspect registered HTTP endpoints, OpenAPI 3.1 JSON, and local request audit log |
| `smashmem mcp [--full]` | Run stdio MCP JSON-RPC 2.0 server directly against managed/configured PostgreSQL |

### HTTP API & Configuration

- **Interactive API Docs**: While Desktop or `smashmem serve` is running, open `http://127.0.0.1:14343/docs` (OpenAPI 3.1 spec at `http://127.0.0.1:14343/openapi.json`, or run `smashmem api spec`).
- **Configuration File**: `~/.smashmem/config.json` (override home directory with `SMASHMEM_HOME`). Key environment overrides: `SMASHMEM_DSN` (or `PGSTORE_DSN`), `SMASHMEM_API_ADDR`, `SMASHMEM_API_URL`, `SMASHMEM_LLM_BASE_URL`, `SMASHMEM_LLM_API_KEY`, `SMASHMEM_LLM_MODEL`, `SMASHMEM_SYNC_FOLDER`, `SMASHMEM_SYNC_REMOTE_URL`, `SMASHMEM_SYNC_TOKEN`.

## Caveats

- **macOS-only Desktop UI**: `SmashMem.app` (`smashmem-desktop`) is a native macOS 13+ app built with MyGo ([`PRODUCT.md`](PRODUCT.md), [`DESIGN.md`](DESIGN.md)). The CLI, TUI, headless server, and MCP server are pure Go (`CGO_ENABLED=0`).
- **Local PostgreSQL binaries required unless `SMASHMEM_DSN` is set**: Managed database startup looks for `initdb` and `pg_ctl` on `PATH` or standard Homebrew paths (`postgresql@16` / `postgresql@17`).
- **Exact full-text retrieval, optional LLM**: Search uses PostgreSQL `tsvector` GIN indexes rather than vector embeddings; background LLM distillation (`llm.enabled`) is off by default until connected to Magpie, OpenAI, or Ollama.
- **Localhost trust model**: `smashmemd` binds to `127.0.0.1:14343` without authentication on local REST/MCP routes and sets permissive CORS headers for local tooling. Do not bind `api_addr` to a public interface without an authenticating proxy.
- **Source builds depend on a sibling `SMASH` repo**: Because [`go.mod`](go.mod) uses local `replace` paths to `../SMASH`, `go install github.com/pi-dal/smashmem/...@latest` will not work standalone; use [GitHub Releases](https://github.com/pi-dal/SmashMem/releases) unless hacking on both repos.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) for source build instructions, `pm_*` / `sm_*` schema internals, extension registries (`SessionAdapter`, `GraphAnalyzer`, overlays, custom edges), test verification, and macOS notarization scripts.

## License

[MIT](LICENSE) © pi-dal
