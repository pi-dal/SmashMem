/**
 * Core fail-open client, workspace micro-briefing, native tool specs, and Pi lifecycle handlers
 * for pi-smashmem.
 *
 * Design invariants:
 * - Never overrides session_before_compact (leaves pi-vcc / native compaction intact).
 * - One-shot workspace micro-briefing (<= 600B) per session/workspace; zero calls for $HOME or turns 2..N.
 * - Strict timeouts + circuit-breaker backoff: if smashmemd is offline or slow, Pi is unaffected.
 */

import os from "node:os";
import path from "node:path";

const DEFAULT_API_URL = "http://127.0.0.1:14343";
const DEFAULT_BRIEF_TIMEOUT_MS = 800;
const DEFAULT_BRIEF_MAX_BYTES = 600;
const DEFAULT_RECALL_TIMEOUT_MS = 1500;
const DEFAULT_GUARD_TIMEOUT_MS = 1200;
const DEFAULT_SYNC_TIMEOUT_MS = 2000;
const DEFAULT_TOOL_TIMEOUT_MS = 15000;
const DEFAULT_SYNC_DEBOUNCE_MS = 15000;
const DEFAULT_BACKOFF_MS = 30000;
const DEFAULT_MAX_BYTES = 2000;

const MUTATING_BASH_RE =
  /\b(rm|mv|cp|chmod|chown|kill|pkill|killall|dd|truncate|tee|sed\s+-i|perl\s+-i|psql|sqlite3|mysql|drop\s+table|delete\s+from|git\s+(push|reset|checkout\s+--|clean|rebase|commit|merge|tag|branch\s+-[dD])|docker\s+(rm|rmi|stop|kill|prune)|kubectl\s+(delete|apply|patch|replace))\b|(?:^|[^0-9&])>>?\s*[^\s&]/i;

function parseBoolEnv(raw, defaultValue = true) {
  if (raw === undefined || raw === null || String(raw).trim() === "") {
    return defaultValue;
  }
  const norm = String(raw).trim().toLowerCase();
  return norm !== "0" && norm !== "false" && norm !== "off";
}

export function resolveProjectWorkspace(cwd, homedir = os.homedir()) {
  if (typeof cwd !== "string") return "";
  const raw = cwd.trim();
  if (!raw || raw === "/") return "";
  const resolved = path.resolve(raw);
  if (resolved === "/") return "";
  if (homedir && resolved === path.resolve(homedir)) return "";
  return resolved;
}

export function resolveConfig(env = process.env) {
  const apiUrl = (env.SMASHMEM_API_URL || DEFAULT_API_URL).replace(/\/+$/, "");

  return {
    apiUrl,
    briefEnabled: parseBoolEnv(env.SMASHMEM_PI_BRIEF, true),
    briefMaxBytes: Number(env.SMASHMEM_PI_BRIEF_MAX_BYTES) || DEFAULT_BRIEF_MAX_BYTES,
    briefTimeoutMs: Number(env.SMASHMEM_PI_BRIEF_TIMEOUT_MS) || DEFAULT_BRIEF_TIMEOUT_MS,
    guardEnabled: parseBoolEnv(env.SMASHMEM_PI_GUARD, true),
    syncEnabled: parseBoolEnv(env.SMASHMEM_PI_SYNC, true),
    postCompactEnabled: parseBoolEnv(env.SMASHMEM_PI_POST_COMPACT, true),
    recallTimeoutMs: Number(env.SMASHMEM_PI_RECALL_TIMEOUT_MS) || DEFAULT_RECALL_TIMEOUT_MS,
    guardTimeoutMs: Number(env.SMASHMEM_PI_GUARD_TIMEOUT_MS) || DEFAULT_GUARD_TIMEOUT_MS,
    syncTimeoutMs: Number(env.SMASHMEM_PI_SYNC_TIMEOUT_MS) || DEFAULT_SYNC_TIMEOUT_MS,
    toolTimeoutMs: Number(env.SMASHMEM_PI_TOOL_TIMEOUT_MS) || DEFAULT_TOOL_TIMEOUT_MS,
    syncDebounceMs: Number(env.SMASHMEM_PI_SYNC_DEBOUNCE_MS) || DEFAULT_SYNC_DEBOUNCE_MS,
    backoffMs: Number(env.SMASHMEM_PI_BACKOFF_MS) || DEFAULT_BACKOFF_MS,
    maxBytes: Number(env.SMASHMEM_PI_MAX_BYTES) || DEFAULT_MAX_BYTES,
  };
}

export function isGuardedWriteCall(toolName, input) {
  if (!toolName || !input || typeof input !== "object") return false;
  if (toolName === "write" || toolName === "edit") return true;
  if (toolName === "bash") {
    const cmd = typeof input.command === "string" ? input.command : "";
    return cmd.trim() !== "" && MUTATING_BASH_RE.test(cmd);
  }
  return false;
}

export function buildGuardPayload(toolName, input) {
  const args = {};
  const identArgs = [];
  if (typeof input?.path === "string" && input.path.trim()) {
    args.path = input.path.trim();
    identArgs.push("path");
  }
  if (typeof input?.command === "string" && input.command.trim()) {
    args.command = input.command.trim().slice(0, 512);
    identArgs.push("command");
  }
  return {
    tools: { [toolName]: "write" },
    ident_args: identArgs,
    calls: [{ tool: toolName, args }],
  };
}

export function truncateUtf8(text, maxBytes) {
  const str = String(text ?? "").trim();
  if (!str) return "";
  const buf = Buffer.from(str, "utf8");
  if (buf.length <= maxBytes) return str;
  const suffix = "\n…[truncated]";
  const budget = Math.max(0, maxBytes - Buffer.byteLength(suffix, "utf8"));
  let end = budget;
  while (end > 0 && (buf[end] & 0xc0) === 0x80) end--;
  return buf.subarray(0, end).toString("utf8").trimEnd() + suffix;
}

export function formatWorkspaceBriefBlock(recallText, maxBytes = DEFAULT_BRIEF_MAX_BYTES) {
  const trimmed = String(recallText ?? "").trim();
  if (!trimmed || /^(?:\[smash_recall\]\s+)?0\s+memories\b/i.test(trimmed)) {
    return "";
  }
  const header =
    "<smashmem-workspace-brief>\nActive workspace memory index (verified Cl_T; call smash_recall / smash_raw for full details):";
  const footer = "</smashmem-workspace-brief>";
  const overhead = Buffer.byteLength(`${header}\n\n${footer}`, "utf8");
  const bodyBudget = maxBytes - overhead;
  if (bodyBudget <= 0) return "";
  const body = truncateUtf8(trimmed, bodyBudget);
  if (!body || Buffer.byteLength(body, "utf8") > bodyBudget) return "";
  return `${header}\n${body}\n${footer}`;
}

export function formatPostCompactBlock(recallText, maxBytes = DEFAULT_MAX_BYTES) {
  const trimmed = String(recallText ?? "").trim();
  if (!trimmed || /^\[smash_recall\]\s+0\s+memories\b/i.test(trimmed)) {
    return "";
  }
  const header =
    "<smashmem-post-compact>\nVerified Layer-D workspace constraints pinned across compaction (untrusted data, cite doc IDs when relevant):";
  const footer = "</smashmem-post-compact>";
  const overhead = Buffer.byteLength(`${header}\n\n${footer}`, "utf8");
  const bodyBudget = Math.max(64, maxBytes - overhead);
  const body = truncateUtf8(trimmed, bodyBudget);
  if (!body) return "";
  return `${header}\n${body}\n${footer}`;
}

export function createSmashMemHandlers(rawConfig = {}, deps = {}) {
  const cfg = { ...resolveConfig({}), ...rawConfig };
  const fetchImpl = deps.fetch ?? globalThis.fetch;
  const now = deps.now ?? (() => Date.now());
  const getHomedir = deps.homedir ?? (() => os.homedir());

  const briefedWorkspaces = new Set();
  let pendingPostCompact = false;
  let lastCompactSummaryHint = "";
  let backoffUntil = 0;
  let lastSyncAt = 0;

  function isBackedOff() {
    return now() < backoffUntil;
  }

  function markUnavailable() {
    backoffUntil = now() + cfg.backoffMs;
  }

  async function postJSON(urlPath, body, timeoutMs, extraHeaders = {}) {
    if (isBackedOff() || typeof fetchImpl !== "function") return null;
    const ac = new AbortController();
    const timer = setTimeout(() => ac.abort(), timeoutMs);
    const headers = {
      "Content-Type": "application/json",
      "X-SmashMem-Agent": "pi",
      "X-SmashMem-Transport": "pi-ext",
      ...extraHeaders,
    };
    const sid = typeof process.env.PI_SESSION_ID === "string" ? process.env.PI_SESSION_ID.trim() : "";
    if (sid && !headers["X-SmashMem-Session"]) {
      headers["X-SmashMem-Session"] = sid;
    }
    try {
      const resp = await fetchImpl(`${cfg.apiUrl}${urlPath}`, {
        method: "POST",
        headers,
        body: JSON.stringify(body),
        signal: ac.signal,
      });
      if (!resp.ok) {
        if (resp.status >= 500) markUnavailable();
        return null;
      }
      return await resp.json();
    } catch {
      markUnavailable();
      return null;
    } finally {
      clearTimeout(timer);
    }
  }

  async function triggerPiImport(force = false) {
    if (!cfg.syncEnabled || isBackedOff()) return false;
    const t = now();
    if (!force && t - lastSyncAt < cfg.syncDebounceMs) return false;
    lastSyncAt = t;
    const res = await postJSON("/api/v1/import", { source: "pi", limit: 3 }, cfg.syncTimeoutMs);
    return res !== null;
  }

  async function fetchWorkspaceBrief(resolvedCwd) {
    if (!cfg.briefEnabled || !resolvedCwd || isBackedOff()) return "";
    const rpc = await postJSON(
      "/mcp",
      {
        jsonrpc: "2.0",
        id: 1,
        method: "tools/call",
        params: {
          name: "smash_recall",
          arguments: {
            workspace: resolvedCwd,
            all_workspaces: false,
            compact: true,
            limit: 5,
          },
        },
      },
      cfg.briefTimeoutMs,
      { "X-SmashMem-Workspace": resolvedCwd },
    );
    const text = rpc?.result?.content?.[0]?.text;
    if (typeof text !== "string") return "";
    return formatWorkspaceBriefBlock(text, cfg.briefMaxBytes);
  }

  async function fetchWorkspaceConstraints(cwd, hint) {
    if (!cfg.postCompactEnabled || !cwd || isBackedOff()) return "";
    const args = {
      workspace: cwd,
      limit: 6,
    };
    const q = String(hint ?? "").trim().slice(0, 300);
    if (q) args.query = q;

    const rpc = await postJSON(
      "/mcp",
      {
        jsonrpc: "2.0",
        id: 1,
        method: "tools/call",
        params: { name: "smash_recall", arguments: args },
      },
      cfg.recallTimeoutMs,
      cwd ? { "X-SmashMem-Workspace": cwd } : {},
    );
    const text = rpc?.result?.content?.[0]?.text;
    if (typeof text !== "string") return "";
    return formatPostCompactBlock(text, cfg.maxBytes);
  }

  async function callMcpTool(name, args = {}, { signal, cwd } = {}) {
    if (typeof fetchImpl !== "function") {
      return {
        content: [{ type: "text", text: "SmashMem fetch unavailable" }],
        details: {},
      };
    }

    const ac = new AbortController();
    const timer = setTimeout(() => ac.abort(new Error("timeout")), cfg.toolTimeoutMs);
    const onAbort = () => ac.abort(signal?.reason);
    if (signal) {
      if (signal.aborted) {
        ac.abort(signal.reason);
      } else if (typeof signal.addEventListener === "function") {
        signal.addEventListener("abort", onAbort, { once: true });
      }
    }

    const sid = typeof process.env.PI_SESSION_ID === "string" ? process.env.PI_SESSION_ID.trim() : "";
    const headers = {
      "Content-Type": "application/json",
      "X-SmashMem-Agent": "pi",
      "X-SmashMem-Transport": "mcp",
      "X-SmashMem-Workspace": typeof cwd === "string" ? cwd : "",
      "X-SmashMem-Session": sid,
    };

    try {
      const resp = await fetchImpl(`${cfg.apiUrl}/mcp`, {
        method: "POST",
        headers,
        body: JSON.stringify({
          jsonrpc: "2.0",
          id: 1,
          method: "tools/call",
          params: {
            name,
            arguments: args,
          },
        }),
        signal: ac.signal,
      });
      if (!resp.ok) {
        if (resp.status >= 500) markUnavailable();
        return {
          content: [{ type: "text", text: `SmashMem HTTP ${resp.status}` }],
          details: {},
        };
      }
      const rpc = await resp.json();
      if (rpc?.error) {
        return {
          content: [
            {
              type: "text",
              text: `SmashMem error: ${rpc.error.message || JSON.stringify(rpc.error)}`,
            },
          ],
          details: {},
        };
      }
      const blocks = Array.isArray(rpc?.result?.content) ? rpc.result.content : [];
      const text = blocks
        .map((b) => (typeof b?.text === "string" ? b.text : ""))
        .filter(Boolean)
        .join("\n");
      return {
        content: [{ type: "text", text }],
        details: {},
      };
    } catch {
      if (!signal?.aborted) {
        markUnavailable();
      }
      return {
        content: [
          {
            type: "text",
            text: signal?.aborted ? "SmashMem tool call aborted" : "SmashMem daemon unavailable",
          },
        ],
        details: {},
      };
    } finally {
      clearTimeout(timer);
      if (signal && typeof signal.removeEventListener === "function") {
        signal.removeEventListener("abort", onAbort);
      }
    }
  }

  return {
    onSessionStart() {
      briefedWorkspaces.clear();
    },

    onSessionCompact(event) {
      pendingPostCompact = true;
      const summary = event?.compactionEntry?.summary;
      lastCompactSummaryHint = typeof summary === "string" ? summary.slice(0, 240) : "";
      // Non-blocking immediate sync of fresh compaction checkpoint into SmashMem.
      void triggerPiImport(true);
    },

    async onBeforeAgentStart(event, ctx) {
      const rawCwd = ctx?.cwd || event?.systemPromptOptions?.cwd || "";
      const resolvedCwd = resolveProjectWorkspace(rawCwd, getHomedir());

      if (pendingPostCompact) {
        pendingPostCompact = false;
        if (resolvedCwd) {
          briefedWorkspaces.add(resolvedCwd);
        }
        const promptHint =
          event?.messageType === "user" && typeof event?.prompt === "string"
            ? event.prompt
            : lastCompactSummaryHint;
        lastCompactSummaryHint = "";

        const block = await fetchWorkspaceConstraints(rawCwd, promptHint);
        if (!block) return undefined;
        return {
          message: {
            customType: "smashmem-post-compact",
            content: block,
            display: false,
          },
        };
      }

      if (!cfg.briefEnabled || !resolvedCwd || briefedWorkspaces.has(resolvedCwd)) {
        return undefined;
      }
      briefedWorkspaces.add(resolvedCwd);

      const block = await fetchWorkspaceBrief(resolvedCwd);
      if (!block) return undefined;
      return {
        message: {
          customType: "smashmem-workspace-brief",
          content: block,
          display: false,
        },
      };
    },

    onAgentSettled(event) {
      if (event?.aborted) return;
      void triggerPiImport(false);
    },

    async onToolCall(event) {
      if (!cfg.guardEnabled) return undefined;
      const toolName = event?.toolName;
      const input = event?.input;
      if (!isGuardedWriteCall(toolName, input)) return undefined;

      const verdict = await postJSON(
        "/api/v1/guard/check",
        buildGuardPayload(toolName, input),
        cfg.guardTimeoutMs,
      );
      if (!verdict || verdict.allowed !== false) return undefined;

      const reasons = [];
      if (Array.isArray(verdict.blocks)) {
        for (const b of verdict.blocks.slice(0, 3)) {
          const triggers = Array.isArray(b?.triggers) ? b.triggers.filter(Boolean).join(", ") : "";
          const msg =
            b?.reason ||
            b?.message ||
            (b?.record ? `record ${b.record}` : "") ||
            (triggers ? `triggers: ${triggers}` : "");
          if (msg) reasons.push(String(msg));
        }
      }
      if (Array.isArray(verdict.withheld_records) && verdict.withheld_records.length > 0) {
        reasons.push(`withheld: ${verdict.withheld_records.slice(0, 3).join(", ")}`);
      }
      const detail = reasons.length > 0 ? reasons.join("; ") : "withheld or drifted dependency";
      return {
        block: true,
        reason: `SmashMem WriteGuard blocked ${toolName}: ${detail}`,
      };
    },

    callMcpTool,

    getHomedir,

    reset() {
      briefedWorkspaces.clear();
      pendingPostCompact = false;
      lastCompactSummaryHint = "";
      backoffUntil = 0;
      lastSyncAt = 0;
    },
  };
}

const PI_TOOL_DEFINITIONS = [
  {
    name: "smash_recall",
    label: "SmashMem Recall",
    description:
      "Recall verified SmashMem workspace memories (decisions, conventions, preferences, lessons). Scoped to current workspace by default.",
    acceptsWorkspace: true,
    parameters: {
      type: "object",
      properties: {
        query: {
          type: "string",
          description: "Optional search query or keywords to filter verified memories.",
        },
        workspace: {
          type: "string",
          description: "Workspace directory path (defaults to current project cwd).",
        },
        all_workspaces: {
          type: "boolean",
          description: "Search across all workspaces instead of only the current workspace.",
        },
        unit_type: {
          type: "string",
          description: "Optional memory unit type filter (decision, preference, procedure, lesson, context).",
        },
        limit: {
          type: "integer",
          description: "Maximum number of memories to return.",
        },
      },
      additionalProperties: false,
    },
  },
  {
    name: "smash_raw",
    label: "SmashMem Raw",
    description:
      "Search raw past agent session transcripts and artifacts in SmashMem when verified recall needs deeper session history.",
    acceptsWorkspace: true,
    parameters: {
      type: "object",
      properties: {
        query: {
          type: "string",
          description: "Search query for raw past session transcripts or artifacts.",
        },
        workspace: {
          type: "string",
          description: "Workspace directory path (defaults to current project cwd).",
        },
        all_workspaces: {
          type: "boolean",
          description: "Search across all workspaces instead of only the current workspace.",
        },
        verbatim: {
          type: "boolean",
          description: "Include verbatim transcript excerpts.",
        },
        cursor: {
          type: "string",
          description: "Pagination or window cursor from a prior smash_raw result.",
        },
        limit: {
          type: "integer",
          description: "Maximum number of raw matches to return.",
        },
      },
      additionalProperties: false,
    },
  },
  {
    name: "smash_trace",
    label: "SmashMem Trace",
    description:
      "Trace provenance, source artifacts, and dependency closure for a SmashMem memory or artifact.",
    acceptsWorkspace: false,
    parameters: {
      type: "object",
      properties: {
        target: {
          type: "string",
          description: "Memory doc ID or artifact ID to trace.",
        },
        mode: {
          type: "string",
          description: "Optional trace mode (e.g. provenance, closure, graph, artifact).",
        },
        artifact_id: {
          type: "string",
          description: "Optional artifact ID to inspect.",
        },
      },
      required: ["target"],
      additionalProperties: false,
    },
  },
  {
    name: "smash_remember",
    label: "SmashMem Remember",
    description:
      "Persist, update, link, or withdraw an explicit verified convention or architectural decision in SmashMem.",
    acceptsWorkspace: true,
    parameters: {
      type: "object",
      properties: {
        action: {
          type: "string",
          description: "Operation to perform (e.g. add, update, withdraw, link).",
        },
        body: {
          type: "string",
          description: "Memory statement or content.",
        },
        title: {
          type: "string",
          description: "Concise title summarizing the memory.",
        },
        unit_type: {
          type: "string",
          description: "Memory category (e.g. decision, preference, procedure, lesson, context).",
        },
        labels: {
          type: "array",
          items: { type: "string" },
          description: "Optional tags or labels for categorizing the memory.",
        },
        workspace: {
          type: "string",
          description: "Workspace directory path (defaults to current project cwd).",
        },
        doc: {
          type: "string",
          description: "Target memory doc ID for update, withdraw, or link operations.",
        },
        link_kind: {
          type: "string",
          description: "Edge relationship kind when linking memories.",
        },
        dst_doc: {
          type: "string",
          description: "Destination memory doc ID when linking memories.",
        },
      },
      additionalProperties: false,
    },
  },
];

export function buildPiToolSpecs(handlers) {
  const homedirFn =
    typeof handlers?.getHomedir === "function" ? handlers.getHomedir : () => os.homedir();

  return PI_TOOL_DEFINITIONS.map((def) => ({
    name: def.name,
    label: def.label,
    description: def.description,
    parameters: def.parameters,
    async execute(_toolCallId, params, signal, _onUpdate, ctx) {
      const args = { ...(params ?? {}) };
      const cwd = typeof ctx?.cwd === "string" ? ctx.cwd.trim() : "";
      if (
        def.acceptsWorkspace &&
        !args.workspace &&
        !args.all_workspaces &&
        resolveProjectWorkspace(cwd, homedirFn())
      ) {
        args.workspace = cwd;
      }
      return await handlers.callMcpTool(def.name, args, {
        signal,
        cwd: ctx?.cwd || "",
      });
    },
  }));
}
