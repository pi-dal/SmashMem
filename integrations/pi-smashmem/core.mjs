/**
 * Core fail-open client and Pi lifecycle handlers for pi-smashmem (Option A).
 *
 * Design invariants:
 * - Never overrides session_before_compact (leaves pi-vcc / native compaction intact).
 * - Zero overhead on routine turns (no HTTP calls on normal before_agent_start or read-only tools).
 * - Strict timeouts + circuit-breaker backoff: if smashmemd is offline or slow, Pi is unaffected.
 */

const DEFAULT_API_URL = "http://127.0.0.1:14343";
const DEFAULT_RECALL_TIMEOUT_MS = 1500;
const DEFAULT_GUARD_TIMEOUT_MS = 1200;
const DEFAULT_SYNC_TIMEOUT_MS = 2000;
const DEFAULT_SYNC_DEBOUNCE_MS = 15000;
const DEFAULT_BACKOFF_MS = 30000;
const DEFAULT_MAX_BYTES = 2000;

const MUTATING_BASH_RE =
  /\b(rm|mv|cp|chmod|chown|kill|pkill|killall|dd|truncate|tee|sed\s+-i|perl\s+-i|psql|sqlite3|mysql|drop\s+table|delete\s+from|git\s+(push|reset|checkout\s+--|clean|rebase|commit|merge|tag|branch\s+-[dD])|docker\s+(rm|rmi|stop|kill|prune)|kubectl\s+(delete|apply|patch|replace))\b|(?:^|[^0-9&])>>?\s*[^\s&]/i;

export function resolveConfig(env = process.env) {
  const apiUrl = (env.SMASHMEM_API_URL || DEFAULT_API_URL).replace(/\/+$/, "");
  const guardRaw = (env.SMASHMEM_PI_GUARD ?? "1").trim().toLowerCase();
  const guardEnabled = guardRaw !== "0" && guardRaw !== "false" && guardRaw !== "off";
  const syncRaw = (env.SMASHMEM_PI_SYNC ?? "1").trim().toLowerCase();
  const syncEnabled = syncRaw !== "0" && syncRaw !== "false" && syncRaw !== "off";
  const postCompactRaw = (env.SMASHMEM_PI_POST_COMPACT ?? "1").trim().toLowerCase();
  const postCompactEnabled =
    postCompactRaw !== "0" && postCompactRaw !== "false" && postCompactRaw !== "off";

  return {
    apiUrl,
    guardEnabled,
    syncEnabled,
    postCompactEnabled,
    recallTimeoutMs: Number(env.SMASHMEM_PI_RECALL_TIMEOUT_MS) || DEFAULT_RECALL_TIMEOUT_MS,
    guardTimeoutMs: Number(env.SMASHMEM_PI_GUARD_TIMEOUT_MS) || DEFAULT_GUARD_TIMEOUT_MS,
    syncTimeoutMs: Number(env.SMASHMEM_PI_SYNC_TIMEOUT_MS) || DEFAULT_SYNC_TIMEOUT_MS,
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

  async function postJSON(path, body, timeoutMs, extraHeaders = {}) {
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
      const resp = await fetchImpl(`${cfg.apiUrl}${path}`, {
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

  return {
    onSessionCompact(event) {
      pendingPostCompact = true;
      const summary = event?.compactionEntry?.summary;
      lastCompactSummaryHint = typeof summary === "string" ? summary.slice(0, 240) : "";
      // Non-blocking immediate sync of fresh compaction checkpoint into SmashMem.
      void triggerPiImport(true);
    },

    async onBeforeAgentStart(event, ctx) {
      if (!pendingPostCompact) return undefined;
      pendingPostCompact = false;
      const cwd = ctx?.cwd || event?.systemPromptOptions?.cwd || "";
      const promptHint =
        event?.messageType === "user" && typeof event?.prompt === "string"
          ? event.prompt
          : lastCompactSummaryHint;
      lastCompactSummaryHint = "";

      const block = await fetchWorkspaceConstraints(cwd, promptHint);
      if (!block) return undefined;
      return {
        message: {
          customType: "smashmem-post-compact",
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
          const msg = b?.reason || b?.message || (b?.record ? `record ${b.record}` : "");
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

    reset() {
      pendingPostCompact = false;
      lastCompactSummaryHint = "";
      backoffUntil = 0;
      lastSyncAt = 0;
    },
  };
}
