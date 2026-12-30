# `pi-smashmem`

Thin, zero-dependency, fail-open [Pi](https://github.com/earendil-works/pi) extension for [SmashMem](https://github.com/pi-dal/SmashMem).

Designed to complement `pi-vcc` (local JSONL compaction & same-session recall) and SmashMem's Magpie/MCP tools without duplicating either.

## What It Does (Pi-Exclusive Hooks Only)
1. **Post-Compaction Layer-D Constraint Re-Pinning** (`session_compact` → next `before_agent_start`):
   - Never overrides `session_before_compact` (`pi-vcc` / Pi native compaction stays in charge).
   - Fires **once** on the turn immediately following compaction (zero bytes / zero HTTP calls on routine turns, preserving Prompt Cache prefixes).
   - Queries workspace-scoped, closure-verified Layer-D memories via `smash_recall` (`≤ 2000 B`, `1.5s` timeout) and pins them as a hidden custom message.
2. **Immediate Checkpoint & Settled-Turn Sync** (`session_compact`, `agent_settled`):
   - Debounced, fire-and-forget `POST /api/v1/import` (`{ source: "pi", limit: 3 }`) so fresh compaction checkpoints and settled turns land in SmashMem immediately.
3. **Deterministic Local WriteGuard** (`tool_call`):
   - Inspects only `write`, `edit`, and mutating `bash` commands (read-only commands incur 0 HTTP calls).
   - Calls `POST /api/v1/guard/check` (`1.2s` timeout) and blocks **only** when SMASH explicitly returns `allowed === false`.

## Fail-Open Guarantee
Every network request uses a strict abort timeout and a 30s circuit-breaker backoff. If `smashmemd` / SmashMem Desktop is offline or slow, Pi runs completely unaffected.

## Install

### From npm (recommended)
```bash
pi install npm:pi-smashmem
```

Or add `"npm:pi-smashmem"` to `packages` in `~/.pi/agent/settings.json`.

### From local checkout
```bash
ln -s /path/to/SmashMem/integrations/pi-smashmem ~/.pi/agent/extensions/pi-smashmem
```

## Environment Variables
- `SMASHMEM_API_URL` (default `http://127.0.0.1:14343`)
- `SMASHMEM_PI_GUARD` (`1` default, `0` to disable `tool_call` WriteGuard)
- `SMASHMEM_PI_POST_COMPACT` (`1` default, `0` to disable post-compaction constraint re-pinning)
- `SMASHMEM_PI_SYNC` (`1` default, `0` to disable immediate import ping)
- `SMASHMEM_PI_MAX_BYTES` (`2000` default)
