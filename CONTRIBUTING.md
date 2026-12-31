# Contributing to SmashMem

This guide covers building SmashMem from source, internal storage architecture, extension points, test verification, and macOS release packaging.

## Prerequisites

- **Go `1.27.5`** (managed via [`mise.toml`](mise.toml): `mise install`)
- **PostgreSQL 16 or 17** (`brew install postgresql@16`) so `initdb` and `pg_ctl` are available for managed local clusters and tests (or set `SMASHMEM_DSN` / `PGSTORE_DSN`)
- **Sibling `SMASH` checkout**: [`go.mod`](go.mod) resolves `github.com/buildsense-ai/pledge-mem/core` and `github.com/buildsense-ai/pledge-mem/pgstore` via local `replace` directives pointing to `../SMASH/.worktrees/issue-46/{core,pgstore}`

## Build & Run Tasks

All development tasks are defined in [`mise.toml`](mise.toml):

```bash
# Build ./bin/smashmem and ./bin/smashmem-desktop
mise run build

# Run headless daemon (managed PG + HTTP API + /docs + /mcp)
mise run serve

# Launch interactive terminal UI
mise run tui

# Launch native macOS Desktop workbench
mise run desktop
```

## Storage & Extension Architecture

SmashMem layers companion `sm_*` tables ([`internal/store/sm_schema.sql`](internal/store/sm_schema.sql)) alongside unmodified SMASH kernel `pm_*` tables:

- **Layer `M0` (`pm_sources`, `pm_projections`)**: Immutable raw session bytes, SHA-256 byte-span projections, `tsvector` GIN full-text search, and pre-`LIMIT` `Visible_T` filtering. Oversized turns (>96 KiB) keep exact root byte spans and split searchable text into depth-1 child projections.
- **Layer `E` (`pm_hg_*`)**: Execution hypergraph recording multi-way `Vis(m) → Out(m)` hyperedges, paired tool calls/returns (`pm_hg_fn_edges`), grounded compaction checkpoints (`pm_hg_checkpoints`), rewound branches (`branch_state`), and subagent delegations (`pm_hg_delegations`).
- **Layer `D` (`pm_documents`, `pm_entries`, `pm_links`, `pm_entry_manifest`)**: Cross-session memories, typed dependency edges (`requires`, `corrects`, `supplements`, `supersedes`, `related`), all-or-nothing `ReadDelivery` closures `Cl_T(S)`, cross-track disclosure gate `W↑`, and deterministic tool-boundary write guard (`pledge-guard`).

### Four Extension Registries

 Companion `sm_*` tables and Go interfaces extend the graph without altering `pm_*` invariants:

| Registry | Code / Tables | Built-ins & Constraints |
| --- | --- | --- |
| **Graph Overlays** | `sm_overlays`, `sm_overlay_nodes`, `sm_overlay_edges` ([`internal/store/extensions.go`](internal/store/extensions.go)) | Entities, Communities, Labels, Working Memory, and custom overlays anchored to `D`, `E`, or `M0`. |
| **Custom Edge Vocabulary** | `sm_ext_edge_types`, `sm_ext_links` ([`internal/store/extensions.go`](internal/store/extensions.go)) | Custom directed/weighted cross-layer edges. `propagates_closure=true` is restricted to SMASH's 4 core closure-propagating link kinds (`requires`, `corrects`, `supplements`, `supersedes`). |
| **Source Adapters** | `importers.SessionAdapter` ([`internal/importers/adapter.go`](internal/importers/adapter.go)) | `agy`, `atif`, `claude`, `codex`, `pi`, plus custom adapters registered via `Manager.Register`. |
| **Graph Analyzers** | `store.GraphAnalyzer` ([`internal/store/extensions.go`](internal/store/extensions.go)) | `backtrace`, `blast_radius`, `drift_audit`, and `rewound_contrasts` (registered via `Store.RegisterAnalyzer`). |

## Verification

Run static checks and the race-enabled test suite before opening a PR or packaging a release:

```bash
mise run vet    # go vet ./...
mise run test   # go test -race ./...
```

For Desktop UI changes (`cmd/smashmem-desktop`), verify both light and dark Sunbeam themes, the `1040 × 680` minimum window size, mixed Chinese/English titles, and synthetic fixtures (see [`PRODUCT.md`](PRODUCT.md) and [`DESIGN.md`](DESIGN.md)).

## Release Packaging & Notarization (macOS)

[`scripts/package-release.sh`](scripts/package-release.sh) builds universal (`darwin/arm64` + `darwin/amd64`) binaries for both `smashmem` and `SmashMem.app`, signs them with `Developer ID Application`, and notarizes/staples via `xcrun notarytool` (or `asc`):

```bash
# Local unsigned / ad-hoc packaging check
SKIP_NOTARIZE=1 ./scripts/package-release.sh 0.1.24

# Signed & Apple-notarized release artifacts in ./dist/
REQUIRE_DEVELOPER_ID=1 ./scripts/package-release.sh 0.1.24
```
