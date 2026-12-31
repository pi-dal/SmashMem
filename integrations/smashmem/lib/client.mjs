import { createHash } from "node:crypto";

export const DEFAULT_SERVER_URL = "http://127.0.0.1:14343";

export const DEFAULT_SKIP_PHRASES = [
  "Reply with only the title.",
  "Generate a concise, sentence-case title",
  "Describe your most recent action in 3-5 words",
  "Generate a concise title. User prompt:",
];

// Native harnesses already watched byte-for-byte on disk by SmashMem's out-of-band daemon.
const WATCHED_NATIVE_AGENTS = new Set([
  "claude",
  "claudecode",
  "codex",
  "codexcli",
  "pi",
  "picodingagent",
  "agy",
  "antigravity",
  "googleantigravity",
]);

export class SmashFailure extends Error {
  constructor(code, status = 0, detail = "") {
    super(detail ? `SmashMem ${code}: ${detail}` : `SmashMem ${code}`);
    this.code = code;
    this.status = status;
  }
}

export function agentKey(value) {
  return typeof value === "string" ? value.toLowerCase().replace(/[^a-z0-9]/g, "") : "";
}

export function keyName(value) {
  return typeof value === "string" ? value.trim().toLowerCase() : "";
}

export function isWatchedNativeAgent(agent) {
  return WATCHED_NATIVE_AGENTS.has(agentKey(agent));
}

export function isNativeBriefAgent(agent) {
  const k = agentKey(agent);
  return k === "pi" || k === "picodingagent";
}

export function sha256(...parts) {
  const h = createHash("sha256");
  for (let i = 0; i < parts.length; i++) {
    if (i > 0) h.update("\0");
    h.update(String(parts[i] ?? ""));
  }
  return h.digest("hex");
}

function parseList(raw) {
  if (Array.isArray(raw)) {
    return raw.map((x) => String(x ?? "").trim()).filter(Boolean);
  }
  if (typeof raw === "string" && raw.trim()) {
    return raw.split(/[\n,]+/).map((x) => x.trim()).filter(Boolean);
  }
  return [];
}

function clampInt(val, fallback, min, max) {
  const n = Number(val);
  if (!Number.isFinite(n)) return fallback;
  return Math.max(min, Math.min(max, Math.trunc(n)));
}

export function normalizeServerUrl(raw, allowInsecureHttp = false) {
  const str = typeof raw === "string" && raw.trim() ? raw.trim() : process.env.SMASHMEM_API_URL?.trim() || DEFAULT_SERVER_URL;
  let parsed;
  try {
    parsed = new URL(str);
  } catch {
    throw new SmashFailure("invalid", 0, "invalid serverUrl");
  }
  if (parsed.username || parsed.password || parsed.search || parsed.hash) {
    throw new SmashFailure("invalid", 0, "serverUrl must not include credentials, query, or hash");
  }
  const isLoopback = parsed.hostname === "127.0.0.1" || parsed.hostname === "localhost" || parsed.hostname === "::1" || parsed.hostname === "[::1]";
  if (parsed.protocol !== "https:" && !(parsed.protocol === "http:" && (isLoopback || allowInsecureHttp))) {
    throw new SmashFailure("invalid", 0, "non-loopback HTTP requires allowInsecureHttp=true");
  }
  return parsed.toString().replace(/\/+$/, "");
}

export function resolveOptions(raw = {}) {
  const o = raw && typeof raw === "object" ? raw : {};
  const allowInsecureHttp = o.allowInsecureHttp === true;
  const serverUrl = normalizeServerUrl(o.serverUrl, allowInsecureHttp);

  let authorization = typeof o.authorization === "string" ? o.authorization.trim() : "";
  if (!authorization && typeof process.env.SMASHMEM_API_KEY === "string" && process.env.SMASHMEM_API_KEY.trim()) {
    authorization = process.env.SMASHMEM_API_KEY.trim();
  }
  if (authorization && !/^bearer\s+/i.test(authorization)) {
    authorization = `Bearer ${authorization}`;
  }

  const skipAgents = new Set(parseList(o.skipAgents).map(agentKey).filter(Boolean));
  const skipKeys = new Set(parseList(o.skipKeys).map(keyName).filter(Boolean));
  const skipPhrases = o.skipPhrases === undefined ? DEFAULT_SKIP_PHRASES : parseList(o.skipPhrases);

  return {
    serverUrl,
    authorization,
    allowInsecureHttp,
    sessionBrief: o.sessionBrief !== false,
    briefMaxBytes: clampInt(o.briefMaxBytes, 600, 80, 16384),
    briefTimeoutMs: clampInt(o.briefTimeoutMs, 800, 50, 15000),
    recall: o.recall === true,
    recallUnscoped: o.recallUnscoped === true,
    maxMemories: clampInt(o.maxMemories, 4, 1, 15),
    maxBytes: clampInt(o.maxBytes, 2400, 400, 16384),
    requestTimeoutMs: clampInt(o.requestTimeoutMs, 900, 100, 15000),
    recallBackoffMs: clampInt(o.recallBackoffMs, 30000, 500, 300000),
    capture: o.capture === true,
    captureTools: o.captureTools !== false,
    skipWatchedAgents: o.skipWatchedAgents !== false,
    skipAgents,
    skipKeys,
    skipPhrases,
    recallRemote: o.recallRemote === true,
    captureRemote: o.captureRemote === true,
  };
}

export function serviceKey(o) {
  return sha256(o.serverUrl, o.authorization);
}

function combineSignal(parentSignal, timeoutMs) {
  const ctrl = new AbortController();
  const timer = setTimeout(() => ctrl.abort(new Error("timeout")), timeoutMs);
  const onAbort = () => ctrl.abort(parentSignal?.reason);
  if (parentSignal) {
    if (parentSignal.aborted) {
      clearTimeout(timer);
      ctrl.abort(parentSignal.reason);
    } else {
      parentSignal.addEventListener("abort", onAbort, { once: true });
    }
  }
  return {
    signal: ctrl.signal,
    done() {
      clearTimeout(timer);
      parentSignal?.removeEventListener("abort", onAbort);
    },
  };
}

export async function callMCPTool(
  options,
  toolName,
  args = {},
  { signal, timeoutMs = 15000, agent = "", transport = "mcp", session = "", thread = "" } = {},
) {
  const o = options.serverUrl ? options : resolveOptions(options);
  const headers = { "content-type": "application/json" };
  if (o.authorization) headers.authorization = o.authorization;
  if (agent) headers["x-smashmem-agent"] = String(agent);
  if (transport) headers["x-smashmem-transport"] = String(transport);
  if (session) headers["x-smashmem-session"] = String(session);
  if (thread) headers["x-smashmem-thread"] = String(thread);

  const { signal: boundSignal, done } = combineSignal(signal, timeoutMs);
  let res;
  try {
    res = await fetch(`${o.serverUrl}/mcp`, {
      method: "POST",
      headers,
      body: JSON.stringify({
        jsonrpc: "2.0",
        id: 1,
        method: "tools/call",
        params: { name: toolName, arguments: args ?? {} },
      }),
      signal: boundSignal,
    });
  } catch (err) {
    if (signal?.aborted) throw err;
    throw new SmashFailure("unavailable", 0, err?.message ?? "connection failed");
  } finally {
    done();
  }

  if (res.status === 401 || res.status === 403) {
    throw new SmashFailure("unauthorized", res.status);
  }
  if (!res.ok) {
    throw new SmashFailure("unavailable", res.status, `HTTP ${res.status}`);
  }
  let rpc;
  try {
    rpc = await res.json();
  } catch {
    throw new SmashFailure("invalid", res.status, "invalid JSON-RPC response");
  }
  if (rpc?.error) {
    throw new SmashFailure("invalid", res.status, rpc.error.message || "MCP error");
  }
  const result = rpc?.result;
  const text = Array.isArray(result?.content) ? result.content.map((c) => c?.text ?? "").join("\n").trim() : "";
  if (result?.isError) {
    throw new SmashFailure("invalid", res.status, text || "tool call failed");
  }
  return text;
}

export async function postCapture(options, payload, { signal, timeoutMs = 10000 } = {}) {
  const o = options.serverUrl ? options : resolveOptions(options);
  const headers = { "content-type": "application/json" };
  if (o.authorization) headers.authorization = o.authorization;

  const { signal: boundSignal, done } = combineSignal(signal, timeoutMs);
  let res;
  try {
    res = await fetch(`${o.serverUrl}/api/v1/threads/capture`, {
      method: "POST",
      headers,
      body: JSON.stringify(payload),
      signal: boundSignal,
    });
  } catch (err) {
    if (signal?.aborted) throw err;
    throw new SmashFailure("unavailable", 0, err?.message ?? "capture connection failed");
  } finally {
    done();
  }
  if (res.status === 401 || res.status === 403) {
    throw new SmashFailure("unauthorized", res.status);
  }
  if (!res.ok) {
    throw new SmashFailure("unavailable", res.status, `HTTP ${res.status}`);
  }
  return await res.json();
}
