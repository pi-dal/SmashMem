---
name: smashmem
description: Recall verified project decisions, search raw past agent sessions, trace provenance, or save explicit user conventions via SmashMem (pull-only, zero hooks).
---

# SmashMem (Pull-Only Agent Memory)

SmashMem captures and distills local coding-agent sessions (`pi`, `codex`, `claude`, `agy`, `atif`) out-of-band in the background. There are **no hooks** and **no startup context dumps** — query it only when past context materially helps.

## Core Rules

1. **Pull-Only**: Skip SmashMem on routine coding turns. Query only when prior architectural decisions, recurring bugs, or historical rationale matter, or when the user asks to recall/trace/remember.
2. **Isolate by `workspace`**: Always pass the current project root as `workspace` (e.g. `"/abs/path/to/repo"`) to prevent cross-project noise. Set `all_workspaces: true` only when searching across repositories.
3. **Never Dump Chatter**: Background watchers already ingest and distill sessions automatically. Call `smash_remember` **only** when the user explicitly states a durable decision, convention, correction, or withdrawal.

## 4 Lite MCP Tools (`http://127.0.0.1:14343/mcp`, `smashmem mcp`, or Magpie `mcp__magpie`)

> In **Magpie / Pi `codemode`**, these 4 tools are already mounted under `mcp__magpie` as `smashmem__recall`, `smashmem__raw`, `smashmem__trace`, and `smashmem__remember`.

- **`smash_recall`** — Search or list verified Layer-D memories (`query`, `workspace`, `unit_type`, `limit`). Automatically verifies SMASH dependency closure `Cl_T`: inlines required dependencies when healthy, and withholds broken closures fail-closed.
- **`smash_raw`** — Search raw Layer-M0 session transcripts (`query`, `workspace`, `verbatim`, `cursor`). Defaults to 320-byte `excerpt` mode to save context; pass `verbatim: true` only for the specific projection you need in full.
- **`smash_trace`** — Inspect causal provenance for a memory `doc` or `thread_id` (`target`, `mode`: `closure` | `history` | `backtrace` | `blast_radius` | `contrasts`).
- **`smash_remember`** — Explicitly write (`action: "add"`), link (`action: "link"`, `link_kind`: `requires|corrects|supplements|supersedes|related`), or withdraw (`action: "withdraw"`) a Layer-D memory with `workspace`.

## CLI Fallback (when MCP is not attached)

```bash
smashmem memories search --workspace . "<query>"
smashmem memories list --workspace . --limit 10
smashmem m0-search --workspace . "<query>"
smashmem graph closure <doc_id>
smashmem memories add --workspace . --type decision --title "<title>" "<body>"
```
