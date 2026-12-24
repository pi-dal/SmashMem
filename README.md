# SmashMem

Local Three-Layer Graph Memory Workbench built in **Go + MyGo** on top of [`../SMASH`](../SMASH) (`core` + `pgstore`), modeled after Nowledge Mem's capabilities with native **Desktop App**, **CLI**, **MCP (stdio & Streamable HTTP)**, **OpenAPI 3.1 + `/docs` Explorer**, **Hybrid LLM distillation**, and **4 coding-agent session importers** (`pi`, `codex`, `claude code`, `agy`).

## Architecture: Extensible Three-Layer Graph (`M0 / E / D`)

- **Layer `M0` (Immutable Raw Sources & Projections)**: `pm_sources` & `pm_projections` with SHA-256 byte-span anchors and `Visible_T` verification.
- **Layer `E` (Execution Hypergraph)**: `pm_hg_*` tables recording multi-way `Vis(m) → Out(m)` hyperedges, paired tool calls/returns, compaction checkpoints, and `Backtrace` / `BacktraceFromEntry`.
- **Layer `D` (Cross-Session Dependency Closure)**: `pm_documents` / `pm_entries` / `pm_links` (`requires`, `corrects`, `supplements`, `supersedes`, `related`), all-or-nothing `ReadDelivery` closures `Cl_T(S)`, cross-track disclosure gate `W↑`, zero-embedding GIN `SearchFTS` (pre-`LIMIT` `Visible_T`), and deterministic tool-boundary write guard (`pledge-guard`).
- **4 Extension Registries** (`sm_*` companion tables, zero modifications to `pm_*`):
  1. **Graph Overlays** (`sm_overlays`, `sm_overlay_nodes`, `sm_overlay_edges`) — Entities, Communities, Labels, Working Memory, and user-defined overlays.
  2. **Custom Edge Vocabulary** (`sm_ext_edge_types`, `sm_ext_links`) — Custom semantic edges with `propagates_closure` toggle.
  3. **Source Adapters** (`SessionAdapter`) — Built-in `pi`, `codex` (including `.jsonl.zst`), `claude`, `agy` (SQLite read-only), plus custom adapters.
  4. **Graph Analyzers** (`GraphAnalyzer`) — Built-in `backtrace`, `blast_radius`, `drift_audit`, and `WriteGuard`.

## Quickstart

```bash
# Build both binaries (Desktop App with embedded engine + standalone CLI/MCP)
mise run build

# 1. Just launch SmashMem Desktop — it boots managed PostgreSQL 16 + HTTP API + /docs + /mcp automatically in-process!
./bin/smashmem-desktop

# Or launch the interactive TUI (also auto-boots embedded engine if Desktop/serve isn't running):
./bin/smashmem tui

# (Optional) Headless-only daemon without GUI:
./bin/smashmem serve

# 2. Inspect API in browser or CLI while Desktop (or serve) is running
open http://127.0.0.1:14343/docs
./bin/smashmem api routes
./bin/smashmem status
```

## CLI & Agent Session Import

```bash
# Check environment & 4 session paths
./bin/smashmem doctor

# Incremental import from pi, codex (.jsonl & .jsonl.zst), claude code, agy (SQLite)
./bin/smashmem import all --limit 30
./bin/smashmem import agy --limit 50

# Memories, Three-Layer Graph, Closure & Write Guard
./bin/smashmem memories add --title "PG16 Closure" --type decision --labels smash,pg "Use REPEATABLE READ for closure reproof"
./bin/smashmem memories search "REPEATABLE"
./bin/smashmem graph layers
./bin/smashmem graph closure <doc_id>
./bin/smashmem graph backtrace D:<doc_id>
./bin/smashmem guard check --tool restore_snapshot --arg cluster=db1 --ident cluster
```

## MCP Integration

- **Stdio MCP**: command `smashmem mcp`
- **Streamable HTTP MCP**: `POST http://127.0.0.1:14343/mcp`

## Verification

```bash
go vet ./...
go test -race ./...
```
