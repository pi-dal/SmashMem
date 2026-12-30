import crypto from "node:crypto";
import fs from "node:fs";
import http from "node:http";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { resolveOptions } from "./lib/client.mjs";

const ROOT = path.dirname(fileURLToPath(import.meta.url));
export const DEFAULT_PAGE_PORT = 3519;
const TOKEN = crypto.randomBytes(32).toString("hex");
const TOKEN_HEADER = "x-smashmem-token";

let instance = null;
let starting = null;
let runtimeOptions = {};
let statusCache = { url: "", data: null, updatedAt: 0, inflight: null };

function refreshStatusBackground(opts) {
  const now = Date.now();
  if (statusCache.url === opts.serverUrl && now - statusCache.updatedAt < 30000) {
    return;
  }
  if (statusCache.inflight) return;
  statusCache.inflight = fetchBackendJson(opts, "/status", 18000)
    .then((st) => {
      statusCache = { url: opts.serverUrl, data: st, updatedAt: Date.now(), inflight: null };
    })
    .catch(() => {
      statusCache.inflight = null;
    });
}

function clamp(value, fallback, min, max) {
  if (value == null || value === "") return fallback;
  const n = Number(value);
  if (!Number.isFinite(n)) return fallback;
  return Math.min(Math.max(Math.floor(n), min), max);
}

function json(res, status, body) {
  const text = JSON.stringify(body);
  res.writeHead(status, {
    "content-type": "application/json; charset=utf-8",
    "cache-control": "no-store",
    "x-content-type-options": "nosniff",
  });
  res.end(text);
}

function staticFile(relPath, type) {
  return { file: path.join(ROOT, relPath), type };
}

const STATIC = new Map([
  ["/", staticFile("ui/index.html", "text/html; charset=utf-8")],
  ["/index.html", staticFile("ui/index.html", "text/html; charset=utf-8")],
  ["/app.js", staticFile("ui/app.js", "text/javascript; charset=utf-8")],
  ["/style.css", staticFile("ui/style.css", "text/css; charset=utf-8")],
  ["/icon.png", staticFile("page/icon.png", "image/png")],
]);

function securityHeaders(res, port) {
  const origin = `http://127.0.0.1:${port}`;
  res.setHeader(
    "content-security-policy",
    [
      `default-src 'self' ${origin}`,
      `script-src 'self' ${origin}`,
      `style-src 'self' ${origin}`,
      `img-src 'self' data: ${origin}`,
      `connect-src 'self' ${origin}`,
      "base-uri 'none'",
      "form-action 'none'",
    ].join("; "),
  );
  res.setHeader("referrer-policy", "no-referrer");
  res.setHeader("x-content-type-options", "nosniff");
}

function parseUrl(req) {
  try {
    return new URL(req.url ?? "/", "http://127.0.0.1");
  } catch {
    return null;
  }
}

function originAllowed(req) {
  const origin = req.headers.origin;
  if (!origin || origin === "null") return true;
  try {
    const u = new URL(origin);
    return u.hostname === "127.0.0.1" || u.hostname === "localhost" || u.hostname === "::1" || u.hostname === "[::1]";
  } catch {
    return false;
  }
}

function applyCors(req, res) {
  const origin = req.headers.origin;
  const allow = !origin || origin === "null" ? "null" : originAllowed(req) ? origin : "null";
  res.setHeader("access-control-allow-origin", allow);
  res.setHeader("access-control-allow-headers", `content-type, accept, ${TOKEN_HEADER}`);
  res.setHeader("access-control-allow-methods", "GET, POST, OPTIONS");
  res.setHeader("vary", "Origin");
}

function tokenOK(req) {
  const got = Buffer.from(String(req.headers[TOKEN_HEADER] ?? ""));
  const want = Buffer.from(TOKEN);
  return got.length === want.length && crypto.timingSafeEqual(got, want);
}

function readJson(req, limit = 1 << 18) {
  return new Promise((resolve, reject) => {
    let bytes = 0;
    const chunks = [];
    req.on("data", (chunk) => {
      bytes += chunk.length;
      if (bytes > limit) {
        reject(new Error("request body too large"));
        req.destroy();
        return;
      }
      chunks.push(chunk);
    });
    req.on("end", () => {
      try {
        resolve(chunks.length ? JSON.parse(Buffer.concat(chunks).toString("utf8")) : {});
      } catch {
        reject(new Error("invalid JSON"));
      }
    });
    req.on("error", reject);
  });
}

async function fetchBackendJson(opts, pathname, timeoutMs = 3500) {
  const ctrl = new AbortController();
  const timer = setTimeout(() => ctrl.abort(new Error("timeout")), timeoutMs);
  const headers = { accept: "application/json" };
  if (opts.authorization) headers.authorization = opts.authorization;
  try {
    const res = await fetch(`${opts.serverUrl}${pathname}`, {
      method: "GET",
      headers,
      signal: ctrl.signal,
    });
    if (!res.ok) {
      throw new Error(`HTTP ${res.status}`);
    }
    return await res.json();
  } finally {
    clearTimeout(timer);
  }
}

async function handleApi(req, res, url) {
  if (url.pathname === "/api/options" && req.method === "POST") {
    try {
      const body = await readJson(req);
      const patch = {};
      if (body && typeof body === "object" && !Array.isArray(body)) {
        if ("serverUrl" in body) patch.serverUrl = body.serverUrl;
        if ("authorization" in body) patch.authorization = body.authorization;
        if ("allowInsecureHttp" in body) patch.allowInsecureHttp = body.allowInsecureHttp;
      }
      const candidate = { ...runtimeOptions, ...patch };
      const resolved = resolveOptions(candidate);
      runtimeOptions = candidate;
      return json(res, 200, { ok: true, serverUrl: resolved.serverUrl });
    } catch (err) {
      return json(res, 400, { ok: false, error: String(err?.message ?? err) });
    }
  }

  if (url.pathname === "/api/activity" && req.method === "GET") {
    let opts;
    try {
      opts = resolveOptions(runtimeOptions);
    } catch (err) {
      return json(res, 200, { ok: true, online: false, error: String(err?.message ?? err), summary: null, hits: [] });
    }
    const q = new URLSearchParams();
    q.set("days", String(clamp(url.searchParams.get("days"), 7, 1, 30)));
    q.set("limit", String(clamp(url.searchParams.get("limit"), 60, 1, 200)));
    for (const key of ["agent", "workspace", "lane", "q"]) {
      const val = (url.searchParams.get(key) ?? "").trim();
      if (val) q.set(key, val);
    }

    try {
      const [health, feed] = await Promise.all([
        fetchBackendJson(opts, "/health", 2500),
        fetchBackendJson(opts, `/api/v1/activity/hits?${q.toString()}`, 5000),
      ]);
      refreshStatusBackground(opts);
      const cached = statusCache.url === opts.serverUrl ? statusCache.data : null;
      return json(res, 200, {
        ok: true,
        online: true,
        serverUrl: opts.serverUrl,
        version: health?.version ?? cached?.version ?? "",
        status: cached,
        summary: feed?.summary ?? null,
        hits: Array.isArray(feed?.hits) ? feed.hits : [],
      });
    } catch (err) {
      return json(res, 200, {
        ok: true,
        online: false,
        serverUrl: opts.serverUrl,
        error: String(err?.message ?? err),
        summary: null,
        hits: [],
      });
    }
  }

  return json(res, 404, { ok: false, error: "not found" });
}

function createServer(bound) {
  return http.createServer((req, res) => {
    const port = bound.port;
    const host = String(req.headers.host ?? "");
    const allowedHosts = new Set([`127.0.0.1:${port}`, `localhost:${port}`, `[::1]:${port}`]);
    if (!allowedHosts.has(host) || !originAllowed(req)) {
      res.writeHead(403).end();
      return;
    }
    const url = parseUrl(req);
    if (!url) {
      res.writeHead(400).end();
      return;
    }
    if (url.pathname.startsWith("/api/")) {
      applyCors(req, res);
      if (req.method === "OPTIONS") {
        res.writeHead(204, { "access-control-max-age": "600" }).end();
        return;
      }
      if (req.method !== "GET" && req.method !== "POST") {
        res.writeHead(405).end();
        return;
      }
      if (!tokenOK(req)) {
        json(res, 401, { ok: false, error: "unauthorized — reload SmashMem page" });
        return;
      }
      securityHeaders(res, port);
      void handleApi(req, res, url);
      return;
    }

    const file = STATIC.get(url.pathname);
    if (!file) {
      res.writeHead(404).end();
      return;
    }
    try {
      let body = fs.readFileSync(file.file);
      if (file.type.startsWith("text/html")) {
        body = Buffer.from(
          body.toString("utf8").replace("<head>", `<head>\n  <meta name="smashmem-token" content="${TOKEN}">`),
          "utf8",
        );
      }
      securityHeaders(res, port);
      res.writeHead(200, {
        "content-type": file.type,
        "cache-control": "no-store",
      });
      res.end(body);
    } catch {
      res.writeHead(500).end();
    }
  });
}

const FAST_RETRY_MS = 500;
const FAST_RETRY_LIMIT = 20;
const SLOW_RETRY_MS = 5000;

export function startService(options = {}, retry = {}) {
  runtimeOptions = { ...runtimeOptions, ...options };
  if (instance) return instance;
  if (starting) return starting;

  const port = clamp(options.pagePort, DEFAULT_PAGE_PORT, 0, 65535);
  const bound = { port };
  const server = createServer(bound);
  const fastMs = retry.fastMs ?? FAST_RETRY_MS;
  const fastLimit = retry.fastLimit ?? FAST_RETRY_LIMIT;
  const slowMs = retry.slowMs ?? SLOW_RETRY_MS;
  let attempts = 0;
  let retryTimer = null;
  let slowRetryLogged = false;
  let settle;
  const ready = new Promise((resolve, reject) => {
    settle = { resolve, reject };
  });
  ready.catch(() => {});
  const current = { port, ready, server, stopped: false, cancel: null };
  starting = current;

  const clearRetry = () => {
    if (retryTimer) {
      clearTimeout(retryTimer);
      retryTimer = null;
    }
  };
  current.cancel = () => {
    clearRetry();
    settle.resolve(0);
  };
  const scheduleRetry = (delayMs) => {
    if (current.stopped || retryTimer) return;
    retryTimer = setTimeout(() => {
      retryTimer = null;
      if (current.stopped) return;
      try {
        server.listen(port, "127.0.0.1");
      } catch (err) {
        onError(err);
      }
    }, delayMs);
    retryTimer.unref?.();
  };
  const onListening = () => {
    server.off("error", onError);
    server.off("listening", onListening);
    clearRetry();
    if (current.stopped) {
      try {
        server.close();
      } catch {}
      settle.resolve(0);
      return;
    }
    bound.port = server.address()?.port ?? port;
    instance = { port: bound.port, server, ready };
    if (starting === current) starting = null;
    settle.resolve(bound.port);
  };
  const onError = (err) => {
    if (!current.stopped && err?.code === "EADDRINUSE") {
      if (attempts < fastLimit) {
        attempts += 1;
        scheduleRetry(fastMs);
        return;
      }
      if (!slowRetryLogged) {
        slowRetryLogged = true;
        console.warn(`[smashmem] page service port ${port} busy, retrying in background`);
      }
      scheduleRetry(slowMs);
      return;
    }
    clearRetry();
    server.off("error", onError);
    server.off("listening", onListening);
    if (starting === current) starting = null;
    settle.reject(err);
  };
  server.on("error", onError);
  server.on("listening", onListening);
  server.listen(port, "127.0.0.1");
  return current;
}

export function stopService() {
  if (starting) {
    starting.stopped = true;
    starting.cancel?.();
  }
  for (const target of [instance, starting]) {
    if (target?.server) {
      try {
        target.server.close();
      } catch {}
    }
  }
  instance = null;
  starting = null;
  statusCache = { url: "", data: null, updatedAt: 0, inflight: null };
}
