---
name: smashmem
description: Recall Cl_T-verified workspace decisions, search raw past agent sessions, trace provenance, and proactively distill durable decisions or preferences via SmashMem.
---

# SmashMem (Workspace Memory & Session Provenance)

SmashMem indexes local coding-agent sessions (`pi`, `codex`, `claude`, `agy`, `atif`) in the background and serves `Cl_T` closure-verified Layer-D memories plus raw Layer-M0 session provenance.

## Behavioral Triggers & Rules

1. **Workspace Micro-Brief (`<smashmem-workspace-brief>`)**: When present (via `smash_recall` with `compact: true`), treat those `Cl_T`-verified items as active project constraints; do not re-fetch them unless you need full body/dependencies.
2. **Proactive Recall (1 targeted call, skip routine turns)**: When resuming prior work, checking architecture rationale, reviewing releases, or debugging a recurring issue, call `smash_recall` / `smashmem__recall` (pass `workspace`) — or `smash_raw` / `smashmem__raw` for past session transcripts.
3. **Proactive Remember (do not wait to be asked)**: When a durable architectural decision, root-cause fix, or user preference/correction is established, call `smash_recall` / `smashmem__recall` first to deduplicate, then `smash_remember` / `smashmem__remember` (`add`, or `link` with `corrects`/`supersedes`, or `withdraw`) 1 atomic memory scoped to `workspace`. Never dump chatter.
4. **Isolate by `workspace`**: Always pass the project root as `workspace` (e.g. `"/abs/path/to/repo"`). Set `all_workspaces: true` only for cross-repo search.

## 4 Lite Tools (Direct / Pi Native `smash_*` & Magpie `smashmem__*`)

> Direct MCP (`http://127.0.0.1:14343/mcp`, `smashmem mcp`) and Pi native tools expose `smash_*`; **Magpie** mounts them as `smashmem__*`.

- **`smash_recall` / `smashmem__recall`** — Search/list Layer-D memories (`query`, `workspace`, `all_workspaces`, `unit_type`, `limit`, `compact`). Verifies `Cl_T` closure fail-closed (`compact: true` prioritizes `decision`/`preference`/`procedure` into 1-line index entries and omits withheld closures).
- **`smash_raw` / `smashmem__raw`** — Search raw Layer-M0 transcripts (`query`, `workspace`, `verbatim`, `exclude_source_id`, `cursor`, `limit`). Defaults to 320B `excerpt`; use `verbatim: true` only when needed.
- **`smash_trace` / `smashmem__trace`** — Trace provenance (`target`, `mode`: `closure` | `history` | `backtrace` | `blast_radius` | `contrasts`, `artifact_id`).
- **`smash_remember` / `smashmem__remember`** — Write (`add`), link (`link`, `link_kind`: `requires|corrects|supplements|supersedes|related`), or withdraw (`withdraw`) an atomic Layer-D memory with `workspace`.

## CLI Fallback (when MCP is not attached)

```bash
smashmem memories search --workspace . "<query>"
smashmem memories list --workspace . --limit 10
smashmem m0-search --workspace . "<query>"
smashmem graph closure <doc_id>
smashmem memories add --workspace . --type decision --title "<title>" "<body>"
```
