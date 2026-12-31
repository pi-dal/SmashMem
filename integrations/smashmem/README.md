<p align="center">
  <img src="page/icon.png" alt="SmashMem" width="80" height="80" />
</p>

<h1 align="center">SmashMem Plugin for Magpie (<code>tools-smashmem</code>)</h1>

Brings [SmashMem](../../README.md)'s three-layer graph memory (`M0 / E / D`) into [Magpie](https://usemagpie.ai) in one zero-dependency package, without installing per-harness hooks or dumping global Working Memory bundles into every prompt.

## What You Get

1. **4 Pull-Only Closure-Verified Tools (`smashmem__recall`, `smashmem__raw`, `smashmem__trace`, `smashmem__remember`)**:
   - Served automatically on Magpie's `/mcp/magpie/tools` and Magpie's Library MCP Hub across every connected agent (`claude`, `codex`, `agy`, `pi`, `opencode`, `zed`, `dsh`, `kimi`, `alma`, …).
   - Default overhead in Magpie's Lazy MCP Hub is near zero.
2. **Seamless Workspace Micro-Briefing (`sessionBrief: true` by default, `briefMaxBytes: 600`)**:
   - Injects a compact `<smashmem-workspace-brief>` (top `Cl_T` closure-verified memories for `ctx.cwd`, capped at `600` UTF-8 bytes) onto the **first user turn** once per session (`1` gateway request on Turn 1, `0` requests on Turn 2..N with byte-identical Prompt Cache replay).
   - Skips unbound requests (no `cwd`), `$HOME`, 0-memory workspaces (`0` bytes injected and cached per session), Pi (`pi-smashmem` already briefs in-process), and any conversation that already carries `<smashmem-workspace-brief>` or `<smashmem-reference>`.
3. **Opt-In Precision Per-Turn Gateway Recall (`recall: false` by default)**:
   - Off out of the box so Turn 2..N receive **0 dynamic per-turn mutations**.
   - When turned on in **Plugins › SmashMem**, `onRequest` takes precedence over `sessionBrief` and queries `Cl_T` closure-verified memories matching `ctx.cwd` and `ctx.query`, capped at `maxBytes` (`2400` B default).
   - Zero-hit turns pass through untouched; matched blocks use sticky per-turn caching so Anthropic/OpenAI Prompt Cache prefixes remain byte-identical across tool loops.
4. **Opt-In Non-Duplicate Conversation Capture (`capture: false` by default)**:
   - Automatically skips `claude`, `codex`, `pi`, and `agy` (`skipWatchedAgents: true`) since SmashMem's native background watcher already ingests their local files with byte-span SHA-256 anchors.
   - Captures settled turns from any other Magpie client via `POST /api/v1/threads/capture` into M0 + E, skipping credential-bearing conversations whole.
5. **Live Agent Hit Kanban (`Plugins › SmashMem`, port `3519`)**:
   - Modeled on Magpie's `Insights › Masking` view with a loopback `127.0.0.1` page service guarded by a per-boot cryptographic token.
   - Streams 4 dynamic lanes (`Cl_T Verified Hits`, `M0 / E Provenance`, `0-Hit & Withheld`, `Writes & Capture`) plus a 5-step execution trace drawer for any agent call.

## Install

Start `SmashMem.app` (`smashmem-desktop`) or `smashmem serve` (`http://127.0.0.1:14343`), then load the plugin into Magpie:

```bash
# Directly from GitHub (recommended)
magpie plugin add github:pi-dal/SmashMem

# Or from a local checkout
magpie plugin add /path/to/SmashMem/integrations/smashmem
```

Or via SmashMem CLI (also syncs the 6-line SmashMem guidance block into Magpie Library Instructions):

```bash
smashmem agent install --magpie
```
