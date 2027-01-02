# Changelog

All notable changes to **SmashMem** — the local SMASH hypergraph memory engine, MyGo + Sunbeam macOS desktop app, Bubble Tea TUI, `smashmem` CLI, MCP server, and Magpie / Pi integrations — are documented here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [0.1.33] — 2027-01-01

### Added
- Extracted a dedicated Magpie-style **Settings → Usage & Limits** tab in the desktop client with active-model quota filtering.
- Surfaced SmashMem and external-agent KV-cache and reasoning token telemetry across the CLI, desktop UI, and Magpie plugin.

### Security & Fixed
- Hardened provider secret isolation, cold-start model pricing lookups, concurrent state access, and rolling quota-reset bounds across the LLM client, HTTP API, CLI, and desktop app.

## [0.1.32] — 2027-01-01

### Changed
- Defaulted the Source drill-down view to **Memory Graph** and eliminated $O(N^2)$ ReAct graph layout stalls.

## [0.1.31] — 2027-01-01

### Added
- Rendered Source and provenance drill-down views directly as SMASH ReAct hypergraphs.

### Changed
- Replaced the manual proposal review queue across Desktop and TUI with closure-verified direct commits.

## [0.1.30] — 2027-01-01

### Performance
- Eliminated steady-frame recomputation and GPU overdraw on 8,500-node Diary graphs and batched cold session verification while preserving nullable parent semantics.

### Fixed
- Preserved empty-string `source_id` / `projection_id` parity in Write Guard and fast visibility checks, prevented multi-seed closure budget starvation, and failed closed on empty `parent_projection_id`.

## [0.1.29] — 2026-12-31

### Performance
- Eliminated FTS `N+1` hydration, scoped graph link scans, and cancelled superseded desktop search queries.

### Fixed
- Pinned SMASH `5c7d6d7a`; made incremental ingestion atomic with exact-rewind isolation and workspace-scoped `thread_sources`.
- Hardened `v4` sync bundles to export in a single read-only snapshot, verify `thread_sources` prefix/workspace coverage and head monotonicity pre-write, and atomically reject divergent incremental merges.

## [0.1.28] — 2026-12-31

### Performance
- Added `M0` 64 KiB source-chunk deduplication, lightweight thread-list projections, scoped status caching, and progressive graph loading.

## [0.1.27] — 2026-12-31

### Performance
- Pinned SMASH `eae2b42c` and switched ingestion, graph reads, cross-device sync, and database maintenance to compact session visibility.

## [0.1.26] — 2026-12-31

### Added
- Added rich Markdown rendering and live mouse-hover feedback in `smashmem tui`.

## [0.1.25] — 2026-12-30

### Changed
- Overhauled `smashmem tui` layout alignment, mouse navigation, and interactive workflows.

## [0.1.24] — 2026-12-30

### Changed
- Enforced durable-only Feynman distillation, workspace-isolated memory links, safe strong-edge approval boundaries, and append-only `cleanup-links` (`pi-smashmem` `0.2.0`).

## [0.1.23] — 2026-12-30

### Added
- Added automatic workspace micro-briefings, native Pi tools, and proactive agent recall/remember guidance across Pi and Magpie.

## [0.1.22] — 2026-12-30

### Performance
- Added a 60-second per-file watcher cooldown on actively streaming transcripts to eliminate CPU spikes and `pm_hg_vis` write storms.

## [0.1.21] — 2026-12-30

### Performance
- Defaulted desktop launch to Diary Graph, enabled low-energy idle App Nap, indexed `automem` queries, and reduced graph GPU overdraw.

## [0.1.20] — 2026-12-30

### Added
- Removed the 20/64 node caps on Session and Memory graphs using batched SQL queries and a 3,000-orbit 60 fps galaxy layout.

## [0.1.19] — 2026-12-30

### Fixed
- Added a dynamic zoom-out floor, stable cluster separation physics, HUD zoom controls, and zoom-adaptive node sizing for 8,500+ node graphs.

## [0.1.18] — 2026-12-30

### Performance
- Introduced MVCC-cached visibility and indexed queries (30–300× query speedup), parallel kernel boot, and 60 fps rendering at 8,500+ graph nodes.

## [0.1.17] — 2026-12-30

### Performance & Fixed
- Batched `admittedProjections`, fast-pathed `ThreadRewoundContrasts`, bounded `ContrastBacktrace` on mega-sessions (>2,000 artifacts), and added `--distill-timeout` / `--force-brief` flags.

## [0.1.16] — 2026-12-30

### Added
- Added a Sunbeam shutdown progress screen and desktop Feynman backfill controls.

## [0.1.15] — 2026-12-30

### Fixed
- Recorded CLI and Pi extension recall hits, backfilled transcript tool calls, probed fast `/health` non-blockingly in Magpie, and added a root `package.json` for `github:pi-dal/SmashMem` installs.

## [0.1.14] — 2026-12-30

### Added
- Added pull-only Lite MCP mode, the Magpie plugin (`magpie-plugin.json`), Masking-style memory flow tracing, standalone `pi-smashmem` extension, concurrent Feynman backfill CLI, GIN FTS + workspace-neighbor link candidate recall, and Codex archived/checkpoint thread import.

## [0.1.10 – 0.1.13] — 2026-12-29 to 2026-12-30

### Added
- Merged all sessions onto a unified unpaginated orbital ReAct canvas with focus-blur (`0.1.10`), added background Feynman auto-distill/link loop and execution vs inferred edge styling (`0.1.11`), parsed Antigravity subagent briefs and improved Library/Artifact naming (`0.1.12`), and colored dense Diary clusters by community with isolated unlinked halos (`0.1.13`).

## [0.1.9] — 2026-12-29

### Added
- Added Apple Developer ID Application signing, notarization, and ticket stapling for universal macOS CLI and `SmashMem.app` releases.

## [0.1.5 – 0.1.8] — 2026-12-29

### Added
- Redesigned Graph around Sunbeam 2D/3D clustering with a kernel boot screen and contrastive distillation (`0.1.5`), aligned Graph with `$0` `D_det` session directories and NUL-byte sanitization (`0.1.6`), unified the 3-layer Session/Memory/Diary ReAct orbital hypergraph (`0.1.7`), and added execution thumbnails plus ATIF/branch/delegation ingestion (`0.1.8`).

## [0.1.1 – 0.1.4] — 2026-12-24 to 2026-12-25

### Added & Fixed
- Fixed Antigravity (`agy`) protobuf/FTS turn parsing and added 3-layer cross-device sync over iCloud/Folder and Remote Peers (`0.1.1`).
- Resolved 10 store/sync correctness audit findings including append cursors, fail-closed redaction, atomic proposals, and closure guards (`0.1.2`).
- Aligned desktop navigation, knowledge readers, and AI workspace with Nowledge Mem and wired verified SMASH provenance lineage (`0.1.3`–`0.1.4`).

## [0.1.0] — 2026-12-24

### Added
- Initial release of **SmashMem**: pure-Go MyGo + Sunbeam desktop client (`Home`, `Threads`, `Memories`, `Guard`, `API`, `Graph`), interactive `smashmem tui`, local Magpie gateway auto-discovery and searchable model catalog, session importers for Pi / Codex / Claude Code / Antigravity, MIT license, and universal macOS packaging (`scripts/package-release.sh`).

[0.1.33]: https://github.com/pi-dal/SmashMem/compare/v0.1.32...v0.1.33
[0.1.32]: https://github.com/pi-dal/SmashMem/compare/v0.1.31...v0.1.32
[0.1.31]: https://github.com/pi-dal/SmashMem/compare/v0.1.30...v0.1.31
[0.1.30]: https://github.com/pi-dal/SmashMem/compare/v0.1.29...v0.1.30
[0.1.29]: https://github.com/pi-dal/SmashMem/compare/v0.1.28...v0.1.29
[0.1.28]: https://github.com/pi-dal/SmashMem/compare/v0.1.27...v0.1.28
[0.1.27]: https://github.com/pi-dal/SmashMem/compare/v0.1.26...v0.1.27
[0.1.26]: https://github.com/pi-dal/SmashMem/compare/v0.1.25...v0.1.26
[0.1.25]: https://github.com/pi-dal/SmashMem/compare/v0.1.24...v0.1.25
[0.1.24]: https://github.com/pi-dal/SmashMem/compare/v0.1.23...v0.1.24
[0.1.23]: https://github.com/pi-dal/SmashMem/compare/v0.1.22...v0.1.23
[0.1.22]: https://github.com/pi-dal/SmashMem/compare/v0.1.21...v0.1.22
[0.1.21]: https://github.com/pi-dal/SmashMem/compare/v0.1.20...v0.1.21
[0.1.20]: https://github.com/pi-dal/SmashMem/compare/v0.1.19...v0.1.20
[0.1.19]: https://github.com/pi-dal/SmashMem/compare/v0.1.18...v0.1.19
[0.1.18]: https://github.com/pi-dal/SmashMem/compare/v0.1.17...v0.1.18
[0.1.17]: https://github.com/pi-dal/SmashMem/compare/v0.1.16...v0.1.17
[0.1.16]: https://github.com/pi-dal/SmashMem/compare/v0.1.15...v0.1.16
[0.1.15]: https://github.com/pi-dal/SmashMem/compare/v0.1.14...v0.1.15
[0.1.14]: https://github.com/pi-dal/SmashMem/compare/v0.1.13...v0.1.14
[0.1.9]: https://github.com/pi-dal/SmashMem/compare/v0.1.8...v0.1.9
[0.1.0]: https://github.com/pi-dal/SmashMem/releases/tag/v0.1.0
