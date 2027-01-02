const TOKEN = document.querySelector('meta[name="smashmem-token"]')?.getAttribute("content") ?? "";
const SVG_NS = "http://www.w3.org/2000/svg";

const DEFAULTS = {
  serverUrl: "http://127.0.0.1:14343",
  authorization: "",
  recall: false,
  maxMemories: 4,
  maxBytes: 2400,
  requestTimeoutMs: 900,
  capture: false,
  skipWatchedAgents: true,
  captureTools: true,
  skipAgents: [],
};

const AGENT_NAMES = {
  claude: "Claude Code",
  codex: "Codex",
  pi: "Pi",
  agy: "Antigravity",
  opencode: "OpenCode",
  cursor: "Cursor",
  zed: "Zed",
  magpie: "Magpie Gateway",
  mcp: "MCP Client",
  atif: "Harbor ATIF",
};

// Crisp authored 1.8px-stroke vector paths for agents & memory stages (zero emoji/unicode substitutes)
const AGENT_SVG_PATHS = {
  claude: [
    ["path", { d: "M12 3.5v17" }],
    ["path", { d: "M3.5 12h17" }],
    ["path", { d: "m6 6 12 12" }],
    ["path", { d: "m18 6-12 12" }],
  ],
  codex: [
    ["circle", { cx: "12", cy: "12", r: "8.5" }],
    ["path", { d: "M12 3.5v8.5l7.2 4.2" }],
    ["path", { d: "M12 12 4.8 16.2" }],
  ],
  agy: [
    ["path", { d: "M4.8 19 12 4.8 19.2 19" }],
    ["path", { d: "M8.4 14.4c2.2-1.1 5-1.1 7.2 0" }],
  ],
  pi: [
    ["path", { d: "M5 7h14" }],
    ["path", { d: "M9 7v10c0 1.1-.5 1.9-1.5 2.4" }],
    ["path", { d: "M15 7v9.2a1.8 1.8 0 0 0 1.8 1.8h1" }],
  ],
  opencode: [
    ["rect", { x: "4", y: "5", width: "16", height: "14", rx: "3" }],
    ["path", { d: "m8.5 10 2.5 2-2.5 2" }],
    ["path", { d: "M13 14h2.8" }],
  ],
  default: [
    ["circle", { cx: "12", cy: "12", r: "8" }],
    ["path", { d: "M8.5 12h7" }],
    ["path", { d: "M12 8.5v7" }],
  ],
};

const STAGE_SVG_PATHS = {
  verified: [
    ["path", { d: "M12 3.5 5.5 6.3v5.3c0 4.3 2.8 7.8 6.5 9 3.7-1.2 6.5-4.7 6.5-9V6.3L12 3.5Z" }],
    ["path", { d: "m9.2 12.1 2 2 3.8-4" }],
  ],
  trace: [
    ["circle", { cx: "6.5", cy: "7", r: "2.3" }],
    ["circle", { cx: "17.5", cy: "8.5", r: "2.3" }],
    ["circle", { cx: "12", cy: "17.5", r: "2.3" }],
    ["path", { d: "M8.5 8.2 15.3 8.4" }],
    ["path", { d: "m7.8 9 3.1 6.4" }],
    ["path", { d: "m16.3 10.5-3.1 5" }],
  ],
  passthrough: [
    ["path", { d: "M4 12h15" }],
    ["path", { d: "m14.5 7.5 4.5 4.5-4.5 4.5" }],
  ],
  write: [
    ["path", { d: "M12 4v11" }],
    ["path", { d: "m8 11 4 4 4-4" }],
    ["path", { d: "M5 19h14" }],
  ],
};

const COPY = {
  en: {
    subtitle: "Three-layer graph memory (M0 / E / D) behind Magpie. Live pull-tool & closure recall flow.",
    tabActivity: "Memory Flow",
    tabSettings: "Settings",
    onlinePill: "Online · {mem} D · {th} threads",
    onlineReadyPill: "Online · v{ver}",
    offlinePill: "Daemon offline",
    offlineTitle: "SmashMem local service unreachable",
    offlineDesc: "Launch SmashMem Desktop or run smashmem serve on http://127.0.0.1:14343, or check Server URL in Settings.",
    openSettings: "Open Settings",
    hSummary: "Agent memory flow",
    pSummary:
      "Live requests streaming from coding agents through the workspace-isolated SmashMem gate into verified Layer-D closures, M0/E provenance, or zero-token passthroughs.",
    win7: "7 days",
    win30: "30 days",
    positiveUnit: "verified hits & traces",
    stTotal: "Total calls",
    stVerified: "Cl_T hits",
    stTrace: "M0/E traces",
    stPass: "0-hit passthrough",
    stWithheld: "Withheld",
    stWrites: "Writes / captures",
    clearFilters: "Clear filters",
    checkedSummary: "{calls} calls · {hits} hits",
    noActors: "No agent calls yet. Invoke smashmem_recall or turn on Gateway recall to watch live streamlines.",
    modeStream: "By call",
    modeStages: "Stage pipeline",
    live: "Live",
    phSearch: "Filter by memory ID, query, or workspace",
    refresh: "Refresh",
    today: "Today",
    stageVerified: "Cl_T Closure · D",
    stageTrace: "M0 / E Provenance",
    stagePass: "0-Hit / Withheld",
    stageWrite: "Writes & Capture",
    stageShortVerified: "Cl_T · D",
    stageShortTrace: "M0 / E",
    stageShortPass: "0-Hit",
    stageShortWithheld: "Withheld",
    stageShortWrite: "Write",
    facetAll: "All",
    facetVerified: "Cl_T Verified",
    facetTrace: "M0 / E Trace",
    facetPass: "0-Hit Passthrough",
    facetWithheld: "Withheld",
    facetWrite: "Writes & Capture",
    laneEmpty: "No calls in this stage",
    tagZero: "0 B passthrough",
    tagWithheld: "Withheld",
    tagSaved: "Saved D",
    tagCaptured: "Captured M0+E",
    traceMeta: "5-step execution trace · {via} · {ws}",
    st1: "Agent request",
    st2: "Workspace gate",
    st3: "Cl_T / M0 check",
    st4: "Delivered payload",
    st5: "Execution session",
    unscoped: "All workspaces",
    noThread: "Standalone tool call",
    hConnection: "Local service connection",
    pConnection:
      "Points to your running SmashMem Desktop or `smashmem serve` daemon. Tools register in Magpie’s MCP Hub as `smashmem_recall`, `smashmem_raw`, `smashmem_trace`, and `smashmem_remember`.",
    lServerUrl: "Server URL",
    lAuth: "Authorization token (optional)",
    phAuth: "Leave empty for local loopback",
    hRecall: "Gateway request recall",
    pRecall:
      "Off by default so routine turns receive zero extra tokens. When enabled, queries only verified `Cl_T` closures scoped to the request’s `cwd` workspace and leaves unmatched turns untouched.",
    lMaxMemories: "Max memories",
    lMaxBytes: "Byte ceiling",
    lTimeout: "Lookup deadline (ms)",
    hCapture: "Non-duplicate session capture",
    pCapture:
      "Exports settled replies from unmonitored Magpie clients into SmashMem M0 + E. Prompts matching API keys or credentials are skipped whole.",
    lSkipWatched: "Skip Claude Code, Codex, Pi, and Antigravity (already watched losslessly on disk by SmashMem)",
    lCaptureTools: "Include tool calls and tool outputs in captured Layer-E hyperedges",
    lSkipAgents: "Excluded agents (comma-separated)",
    save: "Save settings",
    reset: "Reset defaults",
    saved: "Settings saved to Magpie.",
    resetDone: "Defaults restored and saved.",
    unsaved: "Unsaved edits.",
    errUrl: "Enter an http://127.0.0.1, http://localhost, or https:// URL without embedded credentials.",
    errWait: "Please wait a moment before saving again.",
  },
  zh: {
    subtitle: "接入 Magpie 的三层图记忆（M0 / E / D）。按需拉取工具与项目闭合召回实时流向。",
    tabActivity: "记忆流向",
    tabSettings: "连接与设置",
    onlinePill: "已连接 · {mem} 条记忆 · {th} 个会话",
    onlineReadyPill: "已连接 · v{ver}",
    offlinePill: "服务未连接",
    offlineTitle: "未连接到本机 SmashMem 服务",
    offlineDesc: "请启动 SmashMem 桌面端或运行 smashmem serve（默认 http://127.0.0.1:14343），或在「连接与设置」中修改地址。",
    openSettings: "打开设置",
    hSummary: "Agent 记忆命中流向",
    pSummary: "实时追踪各编码 Agent 经过 SmashMem 工作区隔离门禁后的 Cl_T 闭合命中、M0/E 溯源检索、0 命中零注入直通与暂扣拦截。",
    win7: "最近 7 天",
    win30: "最近 30 天",
    positiveUnit: "次有效命中与溯源",
    stTotal: "总调用",
    stVerified: "Cl_T 闭合",
    stTrace: "M0/E 溯源",
    stPass: "0 命中直通",
    stWithheld: "闭合暂扣",
    stWrites: "写入 / 采集",
    clearFilters: "清除筛选",
    checkedSummary: "{calls} 次调用 · {hits} 次命中",
    noActors: "暂无调用记录。当 Agent 调用 smashmem_* 工具或开启网关召回后，实时流线与轨迹会在此流动。",
    modeStream: "按调用流",
    modeStages: "按阶段管线",
    live: "实时",
    phSearch: "搜索记忆 ID、提问词或工作区",
    refresh: "刷新",
    today: "今天",
    stageVerified: "Cl_T 闭合命中 · D",
    stageTrace: "M0 / E 溯源检索",
    stagePass: "0 命中 / 暂扣",
    stageWrite: "写入 / 会话采集",
    stageShortVerified: "Cl_T · D",
    stageShortTrace: "M0 / E",
    stageShortPass: "0 命中直通",
    stageShortWithheld: "闭合暂扣",
    stageShortWrite: "写入 / 采集",
    facetAll: "全部",
    facetVerified: "Cl_T 闭合",
    facetTrace: "M0/E 溯源",
    facetPass: "0 命中直通",
    facetWithheld: "闭合暂扣",
    facetWrite: "写入 / 采集",
    laneEmpty: "该阶段暂无调用",
    tagZero: "0 B 零注入直通",
    tagWithheld: "闭合暂扣",
    tagSaved: "已写入 D 层",
    tagCaptured: "已采集 M0+E",
    traceMeta: "单次调用五步轨迹 · {via} · 工作区 {ws}",
    st1: "Agent 发起",
    st2: "工作区门禁",
    st3: "Cl_T / M0 校验",
    st4: "注入返回负载",
    st5: "关联执行会话",
    unscoped: "跨工作区",
    noThread: "独立工具调用",
    hConnection: "本地服务连接",
    pConnection:
      "指向正在运行的 SmashMem 桌面端或 `smashmem serve` 守护进程。4 个精简工具会自动注册到 Magpie MCP Hub（`smashmem_recall`、`smashmem_raw`、`smashmem_trace`、`smashmem_remember`）。",
    lServerUrl: "服务地址",
    lAuth: "鉴权密钥（可选）",
    phAuth: "本机回环地址留空即可",
    hRecall: "网关请求自动召回",
    pRecall:
      "默认关闭，日常编码零额外 Token 注入。开启后仅按当前请求的 `cwd` 工作区与提问查询 `Cl_T` 闭合记忆，0 命中时原请求一字不改直通。",
    lMaxMemories: "最大召回条数",
    lMaxBytes: "字节上限",
    lTimeout: "查询超时 (ms)",
    hCapture: "去重会话补齐采集",
    pCapture: "将其他走 Magpie 的客户端完成对话写入 SmashMem M0 + E 层；命中密钥或口令特征的会话整段跳过。",
    lSkipWatched: "自动跳过 Claude Code、Codex、Pi 与 Antigravity（已由 SmashMem 原生磁盘监听无损采集）",
    lCaptureTools: "在采集的 E 层超图中保留工具调用与返回结果",
    lSkipAgents: "排除的客户端（逗号分隔）",
    save: "保存设置",
    reset: "恢复默认",
    saved: "设置已保存至 Magpie。",
    resetDone: "已恢复默认并保存。",
    unsaved: "有未保存的修改。",
    errUrl: "请输入本机 http://127.0.0.1、http://localhost 或 https:// 地址，且不要在 URL 中包含账号密码。",
    errWait: "保存过于频繁，请稍候再试。",
  },
};

const state = {
  lang: "en",
  tab: "activity",
  days: 7,
  mode: "stream",
  agent: "",
  facet: "all",
  q: "",
  online: true,
  daemonVersion: "",
  daemonStatus: null,
  summary: null,
  allAgents: [],
  hits: [],
  selectedId: null,
  autoSelectedOnce: false,
  visible: true,
  displayedCount: 0,
  lastFlowSig: "",
};

let lastSaveAt = 0;
let searchTimer = 0;
let countRaf = 0;
let activitySeq = 0;
let flowAgentRows = [];
let flowStageRows = [];

// Parent-window Magpie postMessage bridge
const parentBridge = (() => {
  if (globalThis.magpie?.ready) return globalThis.magpie;
  if (window.parent === window) return null;

  let seq = 0;
  const pending = new Map();
  const themeListeners = [];

  window.addEventListener("message", (ev) => {
    if (ev.source !== window.parent) return;
    const m = ev.data;
    if (!m || typeof m !== "object" || m.magpie !== 1) return;
    if (m.event === "theme" && m.data) {
      applyMagpieTokens(m.data);
      for (const fn of themeListeners) fn(m.data);
      return;
    }
    if (m.event === "visibility" && m.data) {
      state.visible = m.data.visible !== false;
      return;
    }
    if (m.id != null && pending.has(m.id)) {
      const { resolve, reject } = pending.get(m.id);
      pending.delete(m.id);
      if (m.error) reject(new Error(m.error));
      else resolve(m.result);
    }
  });

  function call(method, params) {
    return new Promise((resolve, reject) => {
      const id = ++seq;
      const timer = setTimeout(() => {
        if (pending.has(id)) {
          pending.delete(id);
          reject(new Error("bridge timeout"));
        }
      }, 2500);
      pending.set(id, {
        resolve: (v) => {
          clearTimeout(timer);
          resolve(v);
        },
        reject: (e) => {
          clearTimeout(timer);
          reject(e);
        },
      });
      window.parent.postMessage({ magpie: 1, id, method, ...(params ? { params } : {}) }, "*");
    });
  }

  return {
    ready: call("hello").then((th) => {
      applyMagpieTokens(th);
      return th;
    }),
    onTheme(fn) {
      themeListeners.push(fn);
    },
    options: {
      get: () => call("options.get"),
      set: (options) => call("options.set", { options }),
    },
  };
})();

function applyMagpieTokens(theme) {
  if (!theme || typeof theme !== "object") return;
  const root = document.documentElement;
  if (typeof theme.dark === "boolean") {
    root.dataset.theme = theme.dark ? "dark" : "light";
    root.style.colorScheme = theme.dark ? "dark" : "light";
  }
  if (theme.tokens && typeof theme.tokens === "object") {
    for (const [k, v] of Object.entries(theme.tokens)) {
      if (typeof v === "string" && v.trim()) {
        root.style.setProperty(`--magpie-${k}`, v.trim());
      }
    }
  }
  if (theme.wall) {
    document.body.style.background = "transparent";
  }
}

function pickLang(lang) {
  return String(lang || "").toLowerCase().startsWith("zh") ? "zh" : "en";
}

function t(key, vars = {}) {
  let str = COPY[state.lang]?.[key] ?? COPY.en[key] ?? key;
  for (const [k, v] of Object.entries(vars)) {
    str = str.replaceAll(`{${k}}`, String(v));
  }
  return str;
}

function el(tag, cls = "", text = undefined) {
  const node = document.createElement(tag);
  if (cls) node.className = cls;
  if (text !== undefined) node.textContent = text;
  return node;
}

function svgEl(tag, attrs = {}) {
  const node = document.createElementNS(SVG_NS, tag);
  for (const [k, v] of Object.entries(attrs)) {
    node.setAttribute(k, String(v));
  }
  return node;
}

function makeVectorIcon(shapes, size = 14) {
  const svg = svgEl("svg", {
    viewBox: "0 0 24 24",
    width: size,
    height: size,
    fill: "none",
    stroke: "currentColor",
    "stroke-width": "1.85",
    "stroke-linecap": "round",
    "stroke-linejoin": "round",
    "aria-hidden": "true",
  });
  for (const [tag, attrs] of shapes) {
    svg.appendChild(svgEl(tag, attrs));
  }
  return svg;
}

function agentIcon(agentId, size = 13) {
  const key = String(agentId || "").toLowerCase();
  return makeVectorIcon(AGENT_SVG_PATHS[key] || AGENT_SVG_PATHS.default, size);
}

function stageIcon(stageKey, size = 13) {
  return makeVectorIcon(STAGE_SVG_PATHS[stageKey] || STAGE_SVG_PATHS.verified, size);
}

function renderInlineCode(node, text) {
  node.textContent = "";
  for (const part of String(text).split(/(`[^`]+`)/g)) {
    if (part.startsWith("`") && part.endsWith("`") && part.length > 2) {
      node.appendChild(el("code", "", part.slice(1, -1)));
    } else if (part) {
      node.appendChild(document.createTextNode(part));
    }
  }
}

function shortWorkspace(ws) {
  if (!ws) return t("unscoped");
  const clean = String(ws).replace(/\/+$/, "");
  const parts = clean.split("/");
  return parts.at(-1) || clean;
}

function formatTime(iso) {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  return d.toLocaleTimeString(state.lang === "zh" ? "zh-CN" : "en-US", {
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
    hour12: false,
  });
}

function formatDayKey(iso) {
  if (!iso) return t("today");
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return t("today");
  const now = new Date();
  if (
    d.getFullYear() === now.getFullYear() &&
    d.getMonth() === now.getMonth() &&
    d.getDate() === now.getDate()
  ) {
    return t("today");
  }
  return `${String(d.getMonth() + 1).padStart(2, "0")}-${String(d.getDate()).padStart(2, "0")}`;
}

function formatBytes(n) {
  const b = Number(n) || 0;
  if (b <= 0) return "0 B";
  if (b < 1024) return `${b} B`;
  return `${(b / 1024).toFixed(1)} KB`;
}

function agentDisplayName(id) {
  const key = String(id || "").toLowerCase();
  return AGENT_NAMES[key] || id || "MCP";
}

function hitFacetKey(hit) {
  if (hit.outcome === "withheld" || (Array.isArray(hit.withheld_docs) && hit.withheld_docs.length > 0)) {
    return "withheld";
  }
  return hit.lane || "verified";
}

function stageShortLabel(hit) {
  const fk = hitFacetKey(hit);
  if (fk === "withheld") return t("stageShortWithheld");
  if (fk === "trace") return t("stageShortTrace");
  if (fk === "passthrough") return t("stageShortPass");
  if (fk === "write") return t("stageShortWrite");
  return t("stageShortVerified");
}

function countUp(node, target) {
  const end = Math.max(0, Number(target) || 0);
  const start = state.displayedCount;
  if (start === end) {
    node.textContent = String(end);
    return;
  }
  if (countRaf) cancelAnimationFrame(countRaf);
  if (window.matchMedia?.("(prefers-reduced-motion: reduce)").matches) {
    state.displayedCount = end;
    node.textContent = String(end);
    return;
  }
  const t0 = performance.now();
  const dur = 760;
  const tick = (now) => {
    const p = Math.min(1, (now - t0) / dur);
    const eased = p === 1 ? 1 : 1 - Math.pow(2, -10 * p);
    const cur = Math.round(start + (end - start) * eased);
    state.displayedCount = cur;
    node.textContent = String(cur);
    if (p < 1) countRaf = requestAnimationFrame(tick);
  };
  countRaf = requestAnimationFrame(tick);
}

function applyLocale(theme) {
  if (theme?.lang) state.lang = pickLang(theme.lang);
  document.documentElement.lang = state.lang === "zh" ? "zh-CN" : "en";

  document.getElementById("t-subtitle").textContent = t("subtitle");
  document.getElementById("tab-activity").textContent = t("tabActivity");
  document.getElementById("tab-settings").textContent = t("tabSettings");
  document.getElementById("t-offline-title").textContent = t("offlineTitle");
  document.getElementById("t-offline-desc").textContent = t("offlineDesc");
  document.getElementById("btn-go-settings").textContent = t("openSettings");
  document.getElementById("h-summary").textContent = t("hSummary");
  document.getElementById("p-summary").textContent = t("pSummary");
  document.getElementById("win-7").textContent = t("win7");
  document.getElementById("win-30").textContent = t("win30");
  document.getElementById("l-positive-unit").textContent = t("positiveUnit");
  document.getElementById("mode-stream").textContent = t("modeStream");
  document.getElementById("mode-stages").textContent = t("modeStages");
  document.getElementById("t-live").textContent = t("live");
  document.getElementById("f-search").placeholder = t("phSearch");
  document.getElementById("btn-refresh").textContent = t("refresh");

  document.getElementById("h-connection").textContent = t("hConnection");
  renderInlineCode(document.getElementById("p-connection"), t("pConnection"));
  document.getElementById("l-server-url").textContent = t("lServerUrl");
  document.getElementById("l-auth").textContent = t("lAuth");
  document.getElementById("f-auth").placeholder = t("phAuth");
  document.getElementById("h-recall").textContent = t("hRecall");
  renderInlineCode(document.getElementById("p-recall"), t("pRecall"));
  document.getElementById("l-max-memories").textContent = t("lMaxMemories");
  document.getElementById("l-max-bytes").textContent = t("lMaxBytes");
  document.getElementById("l-timeout").textContent = t("lTimeout");
  document.getElementById("h-capture").textContent = t("hCapture");
  document.getElementById("p-capture").textContent = t("pCapture");
  document.getElementById("l-skip-watched").textContent = t("lSkipWatched");
  document.getElementById("l-capture-tools").textContent = t("lCaptureTools");
  document.getElementById("l-skip-agents").textContent = t("lSkipAgents");
  document.getElementById("btn-save").textContent = t("save");
  document.getElementById("btn-reset").textContent = t("reset");

  renderActivity(true);
}

async function serviceApi(pathname, { method = "GET", body } = {}) {
  const res = await fetch(pathname, {
    method,
    headers: {
      accept: "application/json",
      "x-smashmem-token": TOKEN,
      ...(body ? { "content-type": "application/json" } : {}),
    },
    body: body ? JSON.stringify(body) : undefined,
  });
  if (res.status === 401) {
    const u = new URL(location.href);
    if (Date.now() - Number(u.searchParams.get("fresh") || 0) > 5000) {
      u.searchParams.set("fresh", String(Date.now()));
      location.replace(u.toString());
    }
    throw new Error("expired page token");
  }
  return await res.json();
}

async function loadActivity() {
  const reqId = ++activitySeq;
  const askedAgent = state.agent;
  const q = new URLSearchParams({ days: String(state.days), limit: "100" });
  if (askedAgent) q.set("agent", askedAgent);
  if (state.q) q.set("q", state.q);
  try {
    const res = await serviceApi(`api/activity?${q.toString()}`);
    if (reqId !== activitySeq) return;
    state.online = res.online === true;
    state.daemonVersion = typeof res.version === "string" ? res.version : "";
    state.daemonStatus = res.status ?? null;
    state.summary = res.summary ?? null;
    if (!askedAgent && Array.isArray(res.summary?.agents)) {
      state.allAgents = res.summary.agents;
    }
    state.hits = Array.isArray(res.hits) ? res.hits : [];
    if (!state.autoSelectedOnce && state.hits.length > 0) {
      const preferred = state.hits.find((h) => h.lane === "verified") || state.hits[0];
      state.selectedId = preferred?.id ?? null;
      state.autoSelectedOnce = true;
    }
  } catch {
    if (reqId !== activitySeq) return;
    state.online = false;
  }
  renderActivity(false);
}

function filteredHits() {
  if (state.facet === "all") return state.hits;
  if (state.facet === "withheld") {
    return state.hits.filter((h) => hitFacetKey(h) === "withheld");
  }
  if (state.facet === "passthrough") {
    return state.hits.filter((h) => h.lane === "passthrough" && hitFacetKey(h) !== "withheld");
  }
  return state.hits.filter((h) => h.lane === state.facet);
}

function formatDaemonLLMSummary(llm, lang = state.lang) {
  if (!llm || !llm.enabled) return "";
  const rawTok = Number(llm.today_tokens) || 0;
  const cost = Number(llm.today_cost_usd) || 0;
  const kvPct = Number(llm.today_cache_hit_pct) || 0;
  const tripped = Boolean(llm.budget_tripped);
  if (!tripped && rawTok <= 0 && cost <= 0) return "";
  const tokStr =
    rawTok >= 1_000_000
      ? `${(rawTok / 1_000_000).toFixed(1)}M`
      : rawTok >= 1_000
        ? `${(rawTok / 1_000).toFixed(1)}k`
        : String(rawTok);
  if (tripped) {
    return lang === "zh" ? `LLM ${tokStr} · 额度已挂起` : `LLM ${tokStr} tok · Budget paused`;
  }
  const kvPart = kvPct >= 0.5 ? ` · ${Math.round(kvPct)}% KV` : "";
  if (cost > 0) {
    return lang === "zh" ? `LLM ${tokStr}${kvPart} · $${cost.toFixed(2)}` : `LLM ${tokStr} tok${kvPart} · $${cost.toFixed(2)}`;
  }
  return lang === "zh" ? `LLM ${tokStr}${kvPart}` : `LLM ${tokStr} tok${kvPart}`;
}

function renderActivity(forceParticles = false) {
  const pill = document.getElementById("daemon-pill");
  const banner = document.getElementById("offline-banner");
  if (state.online) {
    pill.dataset.online = "true";
    const llmNote = formatDaemonLLMSummary(state.daemonStatus?.llm, state.lang);
    if (state.daemonStatus?.llm?.budget_tripped) {
      pill.dataset.budgetPaused = "true";
    } else {
      delete pill.dataset.budgetPaused;
    }
    if (state.daemonStatus?.stats) {
      const mem = state.daemonStatus.stats.memories_d ?? 0;
      const th = state.daemonStatus.stats.threads ?? 0;
      const baseText = t("onlinePill", { mem, th });
      pill.textContent = llmNote ? `${baseText} · ${llmNote}` : baseText;
    } else {
      const baseText = t("onlineReadyPill", { ver: state.daemonVersion || "0.1.33" });
      pill.textContent = llmNote ? `${baseText} · ${llmNote}` : baseText;
    }
    banner.hidden = true;
  } else {
    pill.dataset.online = "false";
    delete pill.dataset.budgetPaused;
    pill.textContent = t("offlinePill");
    banner.hidden = false;
  }

  const sum = state.summary || {
    total: 0,
    verified_hits: 0,
    trace_hits: 0,
    passthroughs: 0,
    withheld: 0,
    writes: 0,
    days: [],
    agents: [],
  };

  countUp(document.getElementById("m-positive"), (sum.verified_hits || 0) + (sum.trace_hits || 0));

  const inline = document.getElementById("stat-inline");
  inline.replaceChildren();
  const addStat = (label, val, cls = "") => {
    const s = el("span", cls);
    s.append(el("b", "", String(val || 0)), document.createTextNode(label));
    inline.appendChild(s);
  };
  addStat(t("stTotal"), sum.total);
  addStat(t("stVerified"), sum.verified_hits);
  addStat(t("stTrace"), sum.trace_hits);
  addStat(t("stPass"), sum.passthroughs);
  if (sum.withheld > 0) addStat(t("stWithheld"), sum.withheld, "held");
  addStat(t("stWrites"), sum.writes);

  renderDaysStrip(sum.days || []);
  renderFlowNodes(sum, forceParticles);
  renderCheckedBar(sum);
  renderFacets(sum);

  const visibleHits = filteredHits();
  const callGroups = document.getElementById("call-groups");
  const stagePipe = document.getElementById("stage-pipeline");
  if (state.mode === "stream") {
    callGroups.hidden = false;
    stagePipe.hidden = true;
    renderCallGroups(callGroups, visibleHits);
  } else {
    callGroups.hidden = true;
    stagePipe.hidden = false;
    renderStagePipeline(stagePipe, visibleHits);
  }
}

function renderDaysStrip(days) {
  const box = document.getElementById("days-strip");
  const tip = document.getElementById("day-tip");
  box.replaceChildren();
  if (!days.length) return;

  const maxCalls = Math.max(1, ...days.map((d) => d.calls || 0));
  const bars = el("div", "msk-bars");
  days.forEach((d, idx) => {
    const isNow = idx === days.length - 1;
    const col = el("span", "msk-day" + (isNow ? " now" : "") + (!d.calls ? " zero" : ""));
    const label = `${d.day} · ${d.calls || 0} calls · ${d.hits || 0} hits`;
    col.setAttribute("aria-label", label);
    const bar = el("i");
    bar.style.height = d.calls ? `${Math.max(12, Math.round((100 * d.calls) / maxCalls))}%` : "2px";
    bar.style.animationDelay = `${Math.min(idx * 16, 220)}ms`;
    col.appendChild(bar);

    col.addEventListener("pointerenter", (ev) => {
      tip.textContent = label;
      tip.hidden = false;
      positionTip(ev);
    });
    col.addEventListener("pointermove", positionTip);
    col.addEventListener("pointerleave", () => {
      tip.hidden = true;
    });
    bars.appendChild(col);
  });

  const axis = el("div", "msk-axis");
  axis.append(el("span", "", days[0].day.slice(5)), el("span", "now-label", t("today")));
  box.append(bars, axis);
}

function positionTip(ev) {
  const tip = document.getElementById("day-tip");
  if (tip.hidden) return;
  const x = Math.min(window.innerWidth - tip.offsetWidth - 12, Math.max(8, ev.clientX - tip.offsetWidth / 2));
  const y = Math.max(8, ev.clientY - 34);
  tip.style.left = `${x}px`;
  tip.style.top = `${y}px`;
}

// ==========================================================================
// Magpie Masking-aligned 3-Column Bézier Streamline Flow (.mo-flow)
// ==========================================================================
function renderFlowNodes(sum, forceParticles) {
  const agCol = document.getElementById("flow-agents");
  const stCol = document.getElementById("flow-stages");
  agCol.replaceChildren();
  stCol.replaceChildren();

  const sourceAgents =
    state.allAgents.length > 0
      ? state.allAgents
      : Array.isArray(sum.agents) && sum.agents.length > 0
        ? sum.agents
        : [
            { agent: "claude", calls: 0, hits: 0 },
            { agent: "codex", calls: 0, hits: 0 },
            { agent: "agy", calls: 0, hits: 0 },
          ];

  flowAgentRows = sourceAgents.slice(0, 5).map((ag) => {
    const active = state.agent === ag.agent;
    const dimmed = Boolean(state.agent && !active);
    const btn = el("button", "mo-node" + (dimmed ? " dim" : ""));
    btn.type = "button";
    btn.setAttribute("aria-pressed", String(active));

    const ic = el("span", "ic");
    ic.appendChild(agentIcon(ag.agent, 13));

    const tx = el("span", "tx");
    const hitCount = (ag.hits || 0) + (ag.writes || 0);
    tx.append(
      el("span", "nm", agentDisplayName(ag.agent)),
      el("span", "ct", `${ag.calls || 0} → ${hitCount}`),
    );

    btn.append(ic, tx);
    btn.addEventListener("click", () => {
      state.agent = active ? "" : ag.agent;
      state.lastFlowSig = "";
      void loadActivity();
    });
    agCol.appendChild(btn);
    return { key: ag.agent, n: ag.calls || 0, active, dimmed, el: btn };
  });

  const stageDefs = [
    { key: "verified", title: t("stageVerified"), n: sum.verified_hits || 0 },
    { key: "trace", title: t("stageTrace"), n: sum.trace_hits || 0 },
    { key: "passthrough", title: t("stagePass"), n: (sum.passthroughs || 0) + (sum.withheld || 0) },
    { key: "write", title: t("stageWrite"), n: sum.writes || 0 },
  ];

  flowStageRows = stageDefs.map((st) => {
    const active =
      state.facet === st.key || (st.key === "passthrough" && state.facet === "withheld");
    const dimmed = state.facet !== "all" && !active;
    const btn = el("button", "mo-node" + (dimmed ? " dim" : ""));
    btn.type = "button";
    btn.setAttribute("aria-pressed", String(active));

    const ic = el("span", "ic");
    ic.dataset.tone = st.key;
    ic.appendChild(stageIcon(st.key, 13));

    const tx = el("span", "tx");
    tx.append(el("span", "nm", st.title), el("span", "ct", String(st.n)));

    btn.append(ic, tx);
    btn.addEventListener("click", () => {
      state.facet = active ? "all" : st.key;
      renderActivity(true);
    });
    stCol.appendChild(btn);
    return { key: st.key, n: st.n, active, dimmed, el: btn };
  });

  const sig = `${sum.total}:${sum.verified_hits}:${sum.trace_hits}:${sum.passthroughs}:${sum.withheld}:${sum.writes}:${state.agent}:${state.facet}`;
  const shouldPulse = forceParticles || sig !== state.lastFlowSig;
  state.lastFlowSig = sig;
  requestAnimationFrame(() => drawFlowStage(shouldPulse));
}

function drawFlowStage(animateParticles = true) {
  const mid = document.getElementById("flow-mid");
  const svg = document.getElementById("flow-svg");
  if (!mid || !svg) return;

  const rect = mid.getBoundingClientRect();
  const W = Math.max(120, Math.round(rect.width || 260));
  const H = Math.max(150, Math.round(rect.height || 176));
  svg.setAttribute("viewBox", `0 0 ${W} ${H}`);
  svg.replaceChildren();

  const m = Math.round(W / 2);
  const reduced = window.matchMedia?.("(prefers-reduced-motion: reduce)").matches;
  const allowMotion = animateParticles && !reduced;

  const nodeCenterY = (rows, idx) => {
    const rowEl = rows[idx]?.el;
    if (rowEl && rect.height > 0) {
      const r = rowEl.getBoundingClientRect();
      if (r.height > 0) {
        return Math.max(14, Math.min(H - 14, r.top - rect.top + r.height / 2));
      }
    }
    const slot = 38;
    const top = (H - rows.length * slot) / 2;
    return top + (idx + 0.5) * slot;
  };

  // Draw incoming (Agent -> Gate) and outgoing (Gate -> Stage) cubic Bézier bundles
  const buildBundle = (rows, isOut) => {
    if (!rows.length) return;
    const maxN = Math.max(4, ...rows.map((r) => r.n));
    const counts = rows.map((r) => (r.n > 0 ? Math.max(2, Math.min(13, Math.round((12 * r.n) / maxN) + 1)) : 1));
    const totalStrands = counts.reduce((a, b) => a + b, 0);
    let cursor = 0;

    rows.forEach((row, idx) => {
      const k = counts[idx];
      const outerY = nodeCenterY(rows, idx);

      for (let s = 0; s < k; s++) {
        const globalJ = cursor++;
        const gateFrac = totalStrands <= 1 ? 0.5 : globalJ / (totalStrands - 1);
        const gateY = H * (0.21 + 0.58 * gateFrac);
        const fan = k <= 1 ? 0 : ((s / (k - 1)) - 0.5) * Math.min(10, k * 1.35);
        const yOuter = outerY + fan;

        const x0 = isOut ? m : 0;
        const y0 = isOut ? gateY : yOuter;
        const x1 = isOut ? W : m;
        const y1 = isOut ? yOuter : gateY;
        const cx = (x0 + x1) / 2;
        const d = `M ${x0.toFixed(1)},${y0.toFixed(1)} C ${cx.toFixed(1)},${y0.toFixed(1)} ${cx.toFixed(1)},${y1.toFixed(1)} ${x1.toFixed(1)},${y1.toFixed(1)}`;

        const baseOp = row.n === 0 ? 0.11 : isOut ? 0.42 + (0.34 * (s % 3)) / 2 : 0.18 + (0.22 * (s % 3)) / 2;
        const op = row.dimmed ? baseOp * 0.28 : row.active ? Math.min(0.92, baseOp + 0.22) : baseOp;

        const path = svgEl("path", {
          d,
          class: isOut ? "mo-th out" : "mo-th",
          "stroke-opacity": op.toFixed(2),
        });
        if (isOut) path.dataset.lane = row.key;
        svg.appendChild(path);

        // Flowing particles along active curves (round incoming requests, crisp square outgoing memories)
        const emit = allowMotion && row.n > 0 && !row.dimmed && (s === Math.floor(k / 2) || (k >= 6 && s === 0));
        if (emit) {
          const sz = isOut ? 3.2 : 3.0;
          const rx = isOut ? 0.7 : 1.5;
          const fill = isOut
            ? row.key === "write"
              ? "var(--green)"
              : row.key === "passthrough"
                ? "var(--amber)"
                : row.key === "trace"
                  ? "var(--cyan)"
                  : "var(--accent)"
            : "var(--fg)";
          const dot = svgEl("rect", {
            x: (-sz / 2).toFixed(2),
            y: (-sz / 2).toFixed(2),
            width: sz,
            height: sz,
            rx,
            fill,
            opacity: "0",
          });
          const dur = `${(1.35 + ((idx + s) % 4) * 0.22).toFixed(2)}s`;
          const begin = `${(((idx * 0.23 + s * 0.19) % 0.9) + (isOut ? 0.32 : 0)).toFixed(2)}s`;
          dot.appendChild(
            svgEl("animateMotion", {
              path: d,
              dur,
              begin,
              repeatCount: "4",
              calcMode: "spline",
              keyTimes: "0;1",
              keySplines: "0.22 1 0.36 1",
            }),
          );
          dot.appendChild(
            svgEl("animate", {
              attributeName: "opacity",
              values: "0;0.95;0.95;0",
              keyTimes: "0;0.14;0.84;1",
              dur,
              begin,
              repeatCount: "4",
            }),
          );
          svg.appendChild(dot);
        }
      }
    });
  };

  buildBundle(flowAgentRows, false);
  buildBundle(flowStageRows, true);

  // Center SmashMem Gate vertical spine + ticks + scan bar
  svg.appendChild(svgEl("line", { x1: m, y1: 6, x2: m, y2: H - 6, class: "mo-mem" }));
  for (let y = 16; y < H - 12; y += 17) {
    svg.appendChild(svgEl("line", { x1: m - 3, y1: y, x2: m + 3, y2: y, class: "mo-tick" }));
  }

  if (allowMotion) {
    const scan = svgEl("rect", {
      x: m - 1.2,
      y: 12,
      width: 2.4,
      height: 22,
      rx: 1.2,
      class: "mo-scan",
    });
    scan.appendChild(
      svgEl("animate", {
        attributeName: "y",
        values: `10;${H - 32};10`,
        dur: "2.8s",
        repeatCount: "2",
      }),
    );
    svg.appendChild(scan);
  }
}

function renderCheckedBar(sum) {
  const bar = document.getElementById("flow-checked");
  bar.replaceChildren();
  const agents = state.allAgents.length ? state.allAgents : sum.agents || [];

  const left = el("div", "msk-checked-list");
  if (!agents.length) {
    left.appendChild(el("span", "", t("noActors")));
  } else {
    for (const ag of agents) {
      const item = el("span", "msk-checked-item");
      const hitTotal = (ag.hits || 0) + (ag.writes || 0);
      item.append(
        el("b", "", agentDisplayName(ag.agent)),
        document.createTextNode(t("checkedSummary", { calls: ag.calls || 0, hits: hitTotal })),
      );
      left.appendChild(item);
    }
  }
  bar.appendChild(left);

  if (state.agent || state.facet !== "all" || state.q) {
    const clear = el("button", "link-btn", t("clearFilters"));
    clear.type = "button";
    clear.addEventListener("click", () => {
      state.agent = "";
      state.facet = "all";
      state.q = "";
      document.getElementById("f-search").value = "";
      void loadActivity();
    });
    bar.appendChild(clear);
  }
}

function renderFacets(sum) {
  const bar = document.getElementById("facets-bar");
  bar.replaceChildren();

  const facets = [
    { key: "all", tone: "all", label: t("facetAll"), count: sum.total || 0 },
    { key: "verified", tone: "verified", label: t("facetVerified"), count: sum.verified_hits || 0 },
    { key: "trace", tone: "trace", label: t("facetTrace"), count: sum.trace_hits || 0 },
    { key: "passthrough", tone: "passthrough", label: t("facetPass"), count: sum.passthroughs || 0 },
  ];
  if ((sum.withheld || 0) > 0 || state.facet === "withheld") {
    facets.push({ key: "withheld", tone: "withheld", label: t("facetWithheld"), count: sum.withheld || 0 });
  }
  facets.push({ key: "write", tone: "write", label: t("facetWrite"), count: sum.writes || 0 });

  for (const f of facets) {
    const btn = el("button", "msk-facet");
    btn.type = "button";
    const active = state.facet === f.key;
    btn.setAttribute("aria-pressed", String(active));
    const dot = el("i", "msk-fdot");
    dot.dataset.tone = f.tone;
    btn.append(dot, el("span", "", f.label), el("b", "", String(f.count)));
    btn.addEventListener("click", () => {
      state.facet = active && f.key !== "all" ? "all" : f.key;
      renderActivity(true);
    });
    bar.appendChild(btn);
  }
}

function buildDocPills(hit, limit = 3) {
  const wrap = el("span", "msk-kinds");
  if (Array.isArray(hit.withheld_docs) && hit.withheld_docs.length) {
    for (const d of hit.withheld_docs.slice(0, limit)) {
      wrap.appendChild(el("span", "doc-chip withheld", `${t("tagWithheld")}: ${d}`));
    }
    return wrap;
  }
  if (Array.isArray(hit.matched_docs) && hit.matched_docs.length) {
    const chipCls = hit.lane === "trace" ? "doc-chip trace" : hit.lane === "write" ? "doc-chip write" : "doc-chip";
    for (const d of hit.matched_docs.slice(0, limit)) {
      wrap.appendChild(el("span", chipCls, d));
    }
    if (hit.matched_docs.length > limit) {
      wrap.appendChild(el("span", "doc-chip neutral", `+${hit.matched_docs.length - limit}`));
    }
    return wrap;
  }
  if (hit.outcome === "empty") {
    wrap.appendChild(el("span", "doc-chip neutral", t("tagZero")));
  } else if (hit.outcome === "saved" || hit.outcome === "linked") {
    wrap.appendChild(el("span", "doc-chip write", t("tagSaved")));
  } else if (hit.outcome === "captured") {
    wrap.appendChild(el("span", "doc-chip write", t("tagCaptured")));
  }
  return wrap;
}

function buildConnectedSteps(hit) {
  const detail = el("div", "msk-detail");
  const head = el("div", "msk-detail-head");
  const via = hit.transport === "gateway" ? "Magpie Gateway" : "Magpie MCP Hub";
  head.appendChild(el("span", "", t("traceMeta", { via, ws: shortWorkspace(hit.workspace) })));
  detail.appendChild(head);

  const ol = el("ol", "msk-steps");
  const fk = hitFacetKey(hit);
  const isWarn = fk === "withheld" || hit.outcome === "blocked" || hit.outcome === "error";
  const isEmpty = hit.outcome === "empty";
  const docsText = hit.withheld_docs?.length
    ? `${t("tagWithheld")}: ${hit.withheld_docs.join(", ")}`
    : hit.matched_docs?.length
      ? hit.matched_docs.join(", ")
      : isEmpty
        ? t("tagZero")
        : stageShortLabel(hit);

  const steps = [
    ["", t("st1"), `${agentDisplayName(hit.agent)} · ${hit.action}`],
    [hit.workspace ? "" : "muted", t("st2"), hit.workspace || t("unscoped")],
    [isWarn ? "warn" : isEmpty ? "muted" : "", t("st3"), docsText],
    [isEmpty ? "muted" : "", t("st4"), `${formatBytes(hit.payload_bytes)} · ${Number(hit.duration_ms || 0).toFixed(1)} ms`],
    [hit.thread_id ? "" : "muted", t("st5"), hit.thread_id || t("noThread")],
  ];

  steps.forEach(([cls, title, sub], idx) => {
    const li = el("li", cls);
    li.append(el("span", "msk-sdot", String(idx + 1)), el("div", "msk-stitle", title), el("div", "msk-ssub", sub));
    ol.appendChild(li);
  });
  detail.appendChild(ol);
  return detail;
}

function renderCallGroups(container, hits) {
  container.replaceChildren();
  if (!hits.length) {
    container.appendChild(el("div", "empty-box", t("noActors")));
    return;
  }

  const groups = new Map();
  for (const hit of hits) {
    const day = formatDayKey(hit.created_at);
    if (!groups.has(day)) groups.set(day, []);
    groups.get(day).push(hit);
  }

  for (const [dayLabel, items] of groups.entries()) {
    const grp = el("section", "msk-group");
    const ghead = el("div", "msk-gday");
    ghead.append(el("span", "", dayLabel), el("span", "", String(items.length)));
    grp.appendChild(ghead);

    const rows = el("div", "msk-rows");
    for (const hit of items) {
      const expanded = state.selectedId === hit.id;
      const itemWrap = el("div", "msk-item");

      const row = el("button", "msk-row");
      row.type = "button";
      row.setAttribute("aria-expanded", String(expanded));

      const route = el("span", "msk-route");
      const agIc = el("span", "msk-ag-ic");
      agIc.appendChild(agentIcon(hit.agent, 12));
      const stageTag = el("span", "msk-stage-tag", stageShortLabel(hit));
      stageTag.dataset.lane = hitFacetKey(hit);
      route.append(agIc, el("span", "msk-ag-nm", agentDisplayName(hit.agent)), el("span", "msk-arr", "→"), stageTag);

      const summary = el("span", "msk-summary");
      summary.append(
        el("span", "msk-act", hit.action),
        el("span", "msk-q", hit.query ? `${hit.query} · ${shortWorkspace(hit.workspace)}` : shortWorkspace(hit.workspace)),
      );

      const metric = el(
        "span",
        "msk-n",
        `${formatBytes(hit.payload_bytes)} · ${Number(hit.duration_ms || 0).toFixed(1)} ms`,
      );

      const chev = el("span", "msk-chev");
      chev.appendChild(makeVectorIcon([["path", { d: "m9 6 6 6-6 6" }]], 13));

      row.append(
        el("span", "msk-time", formatTime(hit.created_at)),
        route,
        summary,
        buildDocPills(hit, 2),
        metric,
        chev,
      );

      row.addEventListener("click", () => {
        state.selectedId = expanded ? null : hit.id;
        renderCallGroups(container, hits);
      });

      itemWrap.appendChild(row);
      if (expanded) {
        itemWrap.appendChild(buildConnectedSteps(hit));
      }
      rows.appendChild(itemWrap);
    }
    grp.appendChild(rows);
    container.appendChild(grp);
  }
}

function renderStagePipeline(container, hits) {
  container.replaceChildren();
  const stages = [
    { key: "verified", title: t("stageVerified") },
    { key: "trace", title: t("stageTrace") },
    { key: "passthrough", title: t("stagePass") },
    { key: "write", title: t("stageWrite") },
  ];

  for (const st of stages) {
    const items = hits.filter((h) => h.lane === st.key);
    const col = el("section", "stage-col");
    const head = el("div", "stage-col-head");
    const titleWrap = el("div", "stage-col-title");
    const dot = el("i", "msk-fdot");
    dot.dataset.tone = st.key;
    titleWrap.append(dot, el("h3", "", st.title));
    head.append(titleWrap, el("span", "stage-col-count", String(items.length)));
    col.appendChild(head);

    const list = el("div", "stage-col-list");
    if (!items.length) {
      list.appendChild(el("div", "stage-mini-row", t("laneEmpty")));
    } else {
      for (const hit of items) {
        const btn = el("button", "stage-mini-row");
        btn.type = "button";
        const top = el("div", "stage-mini-top");
        top.append(el("strong", "", agentDisplayName(hit.agent)), el("span", "msk-time", formatTime(hit.created_at)));
        const q = el("div", "stage-mini-q", hit.query ? `${hit.action} · ${hit.query}` : `${hit.action} · ${shortWorkspace(hit.workspace)}`);
        btn.append(top, q, buildDocPills(hit, 2));
        btn.addEventListener("click", () => {
          state.selectedId = hit.id;
          state.mode = "stream";
          document.getElementById("mode-stream").setAttribute("aria-pressed", "true");
          document.getElementById("mode-stages").setAttribute("aria-pressed", "false");
          renderActivity(false);
        });
        list.appendChild(btn);
      }
    }
    col.appendChild(list);
    container.appendChild(col);
  }
}

// ==========================================================================
// Settings Form Helpers
// ==========================================================================
function setStatus(message, tone = "") {
  const node = document.getElementById("status-msg");
  node.textContent = message;
  if (tone) node.dataset.tone = tone;
  else delete node.dataset.tone;
}

function syncDisabledGroups() {
  const recallOn = document.getElementById("f-recall").checked;
  const captureOn = document.getElementById("f-capture").checked;
  const recallBox = document.getElementById("recall-controls");
  recallBox.dataset.disabled = String(!recallOn);
  for (const input of recallBox.querySelectorAll("input")) input.disabled = !recallOn;
  const captureBox = document.getElementById("capture-controls");
  captureBox.dataset.disabled = String(!captureOn);
  for (const input of captureBox.querySelectorAll("input")) input.disabled = !captureOn;
}

function populateForm(opts = {}) {
  document.getElementById("f-server-url").value =
    typeof opts.serverUrl === "string" && opts.serverUrl.trim() ? opts.serverUrl.trim() : DEFAULTS.serverUrl;
  document.getElementById("f-auth").value = typeof opts.authorization === "string" ? opts.authorization : "";
  document.getElementById("f-recall").checked = opts.recall === true;
  document.getElementById("f-max-memories").value = String(opts.maxMemories ?? DEFAULTS.maxMemories);
  document.getElementById("f-max-bytes").value = String(opts.maxBytes ?? DEFAULTS.maxBytes);
  document.getElementById("f-timeout").value = String(opts.requestTimeoutMs ?? DEFAULTS.requestTimeoutMs);
  document.getElementById("f-capture").checked = opts.capture === true;
  document.getElementById("f-skip-watched").checked = opts.skipWatchedAgents !== false;
  document.getElementById("f-capture-tools").checked = opts.captureTools !== false;
  const skipList = Array.isArray(opts.skipAgents)
    ? opts.skipAgents.join(", ")
    : typeof opts.skipAgents === "string"
      ? opts.skipAgents
      : "";
  document.getElementById("f-skip-agents").value = skipList;
  syncDisabledGroups();
}

function validateUrl(raw, allowInsecure) {
  let u;
  try {
    u = new URL(raw);
  } catch {
    return null;
  }
  if (u.username || u.password || u.search || u.hash) return null;
  const loopback =
    u.hostname === "127.0.0.1" || u.hostname === "localhost" || u.hostname === "::1" || u.hostname === "[::1]";
  if (u.protocol !== "https:" && !(u.protocol === "http:" && (loopback || allowInsecure))) return null;
  return u.toString().replace(/\/+$/, "");
}

function clamp(val, fallback, min, max) {
  const n = Number(val);
  if (!Number.isFinite(n)) return fallback;
  return Math.max(min, Math.min(max, Math.trunc(n)));
}

async function saveValues(patch, doneKey) {
  const now = Date.now();
  if (now - lastSaveAt < 1050) {
    setStatus(t("errWait"), "err");
    return;
  }
  lastSaveAt = now;
  const existing = (await parentBridge?.options?.get?.().catch(() => ({}))) ?? {};
  const next = { ...existing, ...patch };
  if (!next.authorization) delete next.authorization;
  const saved = (await parentBridge?.options?.set?.(next).catch(() => next)) ?? next;
  await serviceApi("api/options", {
    method: "POST",
    body: { serverUrl: next.serverUrl, authorization: next.authorization ?? "" },
  }).catch(() => {});
  populateForm(saved);
  setStatus(t(doneKey), "ok");
  void loadActivity();
}

function switchTab(tab) {
  state.tab = tab;
  const isAct = tab === "activity";
  document.getElementById("tab-activity").setAttribute("aria-selected", String(isAct));
  document.getElementById("tab-settings").setAttribute("aria-selected", String(!isAct));
  document.getElementById("view-activity").hidden = !isAct;
  document.getElementById("settings-form").hidden = isAct;
  if (isAct) void loadActivity();
}

async function init() {
  if (parentBridge?.ready) {
    try {
      const initialTheme = await parentBridge.ready;
      applyLocale(initialTheme);
      parentBridge.onTheme?.((th) => applyLocale(th));
      const opts = await parentBridge.options?.get?.();
      if (opts) {
        populateForm(opts);
        await serviceApi("api/options", {
          method: "POST",
          body: { serverUrl: opts.serverUrl ?? DEFAULTS.serverUrl, authorization: opts.authorization ?? "" },
        }).catch(() => {});
      } else {
        populateForm(DEFAULTS);
      }
    } catch {
      applyLocale({ lang: navigator.language });
      populateForm(DEFAULTS);
    }
  } else {
    applyLocale({ lang: navigator.language });
    populateForm(DEFAULTS);
  }

  document.getElementById("tab-activity").addEventListener("click", () => switchTab("activity"));
  document.getElementById("tab-settings").addEventListener("click", () => switchTab("settings"));
  document.getElementById("btn-go-settings").addEventListener("click", () => switchTab("settings"));

  document.getElementById("win-7").addEventListener("click", () => {
    state.days = 7;
    document.getElementById("win-7").setAttribute("aria-pressed", "true");
    document.getElementById("win-30").setAttribute("aria-pressed", "false");
    void loadActivity();
  });
  document.getElementById("win-30").addEventListener("click", () => {
    state.days = 30;
    document.getElementById("win-7").setAttribute("aria-pressed", "false");
    document.getElementById("win-30").setAttribute("aria-pressed", "true");
    void loadActivity();
  });

  document.getElementById("mode-stream").addEventListener("click", () => {
    state.mode = "stream";
    document.getElementById("mode-stream").setAttribute("aria-pressed", "true");
    document.getElementById("mode-stages").setAttribute("aria-pressed", "false");
    renderActivity(false);
  });
  document.getElementById("mode-stages").addEventListener("click", () => {
    state.mode = "stages";
    document.getElementById("mode-stream").setAttribute("aria-pressed", "false");
    document.getElementById("mode-stages").setAttribute("aria-pressed", "true");
    renderActivity(false);
  });

  document.getElementById("flow-stage").addEventListener("pointerenter", () => {
    drawFlowStage(true);
  });

  if (typeof ResizeObserver === "function") {
    const ro = new ResizeObserver(() => drawFlowStage(false));
    ro.observe(document.getElementById("flow-mid"));
  }

  document.getElementById("f-search").addEventListener("input", (ev) => {
    clearTimeout(searchTimer);
    const val = ev.target.value.trim();
    searchTimer = setTimeout(() => {
      state.q = val;
      void loadActivity();
    }, 180);
  });
  document.getElementById("btn-refresh").addEventListener("click", () => {
    state.lastFlowSig = "";
    void loadActivity();
  });

  const form = document.getElementById("settings-form");
  form.addEventListener("input", () => {
    syncDisabledGroups();
    setStatus(t("unsaved"));
  });

  form.addEventListener("submit", async (ev) => {
    ev.preventDefault();
    const existing = (await parentBridge?.options?.get?.().catch(() => ({}))) ?? {};
    const url = validateUrl(document.getElementById("f-server-url").value.trim(), existing.allowInsecureHttp === true);
    if (!url) {
      setStatus(t("errUrl"), "err");
      document.getElementById("f-server-url").focus();
      return;
    }
    const skipRaw = document.getElementById("f-skip-agents").value;
    const skipAgents = skipRaw
      .split(",")
      .map((s) => s.trim())
      .filter(Boolean);

    await saveValues(
      {
        serverUrl: url,
        authorization: document.getElementById("f-auth").value.trim(),
        recall: document.getElementById("f-recall").checked,
        maxMemories: clamp(document.getElementById("f-max-memories").value, DEFAULTS.maxMemories, 1, 15),
        maxBytes: clamp(document.getElementById("f-max-bytes").value, DEFAULTS.maxBytes, 400, 16384),
        requestTimeoutMs: clamp(document.getElementById("f-timeout").value, DEFAULTS.requestTimeoutMs, 100, 15000),
        capture: document.getElementById("f-capture").checked,
        skipWatchedAgents: document.getElementById("f-skip-watched").checked,
        captureTools: document.getElementById("f-capture-tools").checked,
        skipAgents,
      },
      "saved",
    );
  });

  document.getElementById("btn-reset").addEventListener("click", async () => {
    await saveValues({ ...DEFAULTS }, "resetDone");
  });

  await loadActivity();
  setInterval(() => {
    if (state.visible && state.tab === "activity" && !document.hidden) {
      void loadActivity();
    }
  }, 3200);
}

void init();
