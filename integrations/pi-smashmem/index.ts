/**
 * pi-smashmem — Seamless, fail-open Pi extension complementing pi-vcc and Magpie.
 *
 * Responsibilities:
 * 1. One-shot workspace micro-briefing (<= 600B) on first turn in a real project workspace (skips $HOME).
 * 2. Direct top-level Pi native tools: smash_recall, smash_raw, smash_trace, smash_remember.
 * 3. Post-compaction Layer-D constraint re-pinning (once after session_compact; never overrides pi-vcc).
 * 4. Immediate non-blocking Pi session sync into SmashMem on session_compact and agent_settled.
 * 5. Deterministic SMASH WriteGuard check on local write tool calls (write / edit / mutating bash).
 *
 * All network calls have strict timeouts and fail open when smashmemd is offline.
 */

import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";
import { buildPiToolSpecs, createSmashMemHandlers, resolveConfig } from "./core.mjs";

export default function piSmashMemExtension(pi: ExtensionAPI) {
  const handlers = createSmashMemHandlers(resolveConfig(process.env));

  pi.on("session_start", () => {
    handlers.onSessionStart();
  });

  pi.on("session_compact", (event) => {
    handlers.onSessionCompact(event);
  });

  pi.on("before_agent_start", async (event, ctx) => {
    return await handlers.onBeforeAgentStart(event, ctx);
  });

  pi.on("agent_settled", (event) => {
    handlers.onAgentSettled(event);
  });

  pi.on("tool_call", async (event) => {
    return await handlers.onToolCall(event);
  });

  pi.on("session_shutdown", () => {
    handlers.reset();
  });

  for (const spec of buildPiToolSpecs(handlers)) {
    pi.registerTool({
      name: spec.name,
      label: spec.label,
      description: spec.description,
      parameters: Type.Unsafe(spec.parameters),
      execute: spec.execute,
    });
  }
}
