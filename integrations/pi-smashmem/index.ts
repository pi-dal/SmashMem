/**
 * pi-smashmem — Thin, fail-open Pi extension complementing pi-vcc and Magpie.
 *
 * Responsibilities (strictly Pi-exclusive leverage points):
 * 1. Post-compaction Layer-D constraint re-pinning (once after session_compact; never overrides pi-vcc).
 * 2. Immediate non-blocking Pi session sync into SmashMem on session_compact and agent_settled.
 * 3. Deterministic SMASH WriteGuard check on local write tool calls (write / edit / mutating bash).
 *
 * All network calls have strict timeouts and fail open when smashmemd is offline.
 */

import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";
import { createSmashMemHandlers, resolveConfig } from "./core.mjs";

export default function piSmashMemExtension(pi: ExtensionAPI) {
  const handlers = createSmashMemHandlers(resolveConfig(process.env));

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
}
