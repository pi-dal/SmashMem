import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { homedir } from "node:os";
import { dirname, join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

import plugin from "./index.mjs";
import { startService, stopService } from "./service.mjs";
import { onRequest, onResponse, reset } from "./smashmem.hooks.mjs";

const __dirname = dirname(fileURLToPath(import.meta.url));

test("page sandbox contract: zero inline scripts, zero network calls in boot trampoline, zero undeclared magpie.read permissions", () => {
  const repoRoot = join(__dirname, "..", "..");
  const rootPkg = JSON.parse(readFileSync(join(repoRoot, "package.json"), "utf8"));
  assert.equal(rootPkg.main, "./integrations/smashmem/index.mjs");
  assert.equal(rootPkg.magpie.hooks, "./integrations/smashmem/smashmem.hooks.mjs");
  assert.equal(rootPkg.magpie.icon, "integrations/smashmem/page/icon.png");
  assert.equal(rootPkg.magpie.page.file, "integrations/smashmem/page/index.html");
  assert.equal(rootPkg.magpie.options.sessionBrief, true);
  assert.equal(rootPkg.magpie.options.briefMaxBytes, 600);

  const pkg = JSON.parse(readFileSync(join(__dirname, "package.json"), "utf8"));
  const html = readFileSync(join(__dirname, "page", "index.html"), "utf8");
  const bootJs = readFileSync(join(__dirname, "page", "boot.js"), "utf8");
  const uiHtml = readFileSync(join(__dirname, "ui", "index.html"), "utf8");

  assert.equal(pkg.magpie.icon, "page/icon.png");
  assert.equal(pkg.magpie.options.sessionBrief, true);
  assert.equal(pkg.magpie.options.briefMaxBytes, 600);
  assert.equal(pkg.magpie.page.icon, "page/icon.png");
  assert.equal(pkg.magpie.page.file, "page/index.html");
  assert.deepEqual(pkg.magpie.page.service, { port: 3519, option: "pagePort" });
  assert.equal(pkg.magpie.permissions, undefined);
  assert.match(html, /<script src="_magpie\/bridge\.js"><\/script>/);
  assert.doesNotMatch(html, /<script(?![^>]*\bsrc=)[^>]*>/i);
  assert.doesNotMatch(uiHtml, /<script(?![^>]*\bsrc=)[^>]*>/i);
  assert.doesNotMatch(bootJs, /\bfetch\s*\(|\bXMLHttpRequest\b|\bWebSocket\b|\bmagpie\.read\s*\(/);
});

function mockFetch(handler) {
  const original = globalThis.fetch;
  globalThis.fetch = handler;
  return () => {
    globalThis.fetch = original;
  };
}

test("index.mjs exports strictly one default OpenCode/Magpie plugin with 4 compact tools", async () => {
  assert.equal(plugin.id, "smashmem");
  assert.equal(typeof plugin.server, "function");

  let lastCall = null;
  const restore = mockFetch(async (url, init) => {
    lastCall = { url: String(url), headers: init.headers, body: JSON.parse(init.body) };
    return new Response(
      JSON.stringify({
        jsonrpc: "2.0",
        id: 1,
        result: {
          content: [{ type: "text", text: "[smash_recall] 1 memories (workspace=~/Developer/SmashMem)\n1. mem-1 [decision] Repeatability (closure:ok)" }],
        },
      }),
      { status: 200, headers: { "content-type": "application/json" } },
    );
  });

  try {
    const hooks = await plugin.server({}, { serverUrl: "http://127.0.0.1:14343", pagePort: 0 });
    assert.deepEqual(Object.keys(hooks.tool), ["recall", "raw", "trace", "remember"]);

    const out = await hooks.tool.recall.execute(
      { query: "closure", workspace: "/Users/dev/SmashMem" },
      { agent: "claude", sessionID: "sess-claude-9" },
    );
    assert.match(out, /\[smash_recall\] 1 memories/);
    assert.equal(lastCall.url, "http://127.0.0.1:14343/mcp");
    assert.equal(lastCall.headers["x-smashmem-agent"], "claude");
    assert.equal(lastCall.headers["x-smashmem-transport"], "mcp");
    assert.equal(lastCall.headers["x-smashmem-session"], "sess-claude-9");
    assert.equal(lastCall.body.params.name, "smash_recall");
    assert.equal(lastCall.body.params.arguments.workspace, "/Users/dev/SmashMem");
  } finally {
    stopService();
    restore();
  }
});

test("gateway hook defaults to recall=false and skips unbound cwd, $HOME cwd, or sessionBrief=false (zero automatic requests and zero prompt injection)", async () => {
  reset();
  let fetchCount = 0;
  const restore = mockFetch(async () => {
    fetchCount++;
    throw new Error("should not fetch when unbound, $HOME, or sessionBrief=false");
  });
  try {
    // 1. Unbound request (omitted/empty cwd) -> 0 requests, 0 injection
    const unboundReports = [];
    const unboundRes = await onRequest(
      { model: "claude-sonnet", messages: [{ role: "user", content: "Fix bug" }] },
      {
        origin: "magpie-key",
        protocol: "chat",
        agent: "codex",
        query: "Fix bug",
        options: { serverUrl: "http://127.0.0.1:14343" },
        report: (code) => unboundReports.push(code),
      },
    );
    assert.equal(unboundRes, undefined);
    assert.equal(fetchCount, 0);
    assert.deepEqual(unboundReports, ["unbound"]);

    // 2. $HOME cwd -> 0 requests, 0 injection
    const homeReports = [];
    const homeRes = await onRequest(
      { model: "claude-sonnet", messages: [{ role: "user", content: "Fix bug" }] },
      {
        origin: "magpie-key",
        protocol: "chat",
        agent: "claude",
        cwd: homedir(),
        query: "Fix bug",
        options: { serverUrl: "http://127.0.0.1:14343" },
        report: (code) => homeReports.push(code),
      },
    );
    assert.equal(homeRes, undefined);
    assert.equal(fetchCount, 0);
    assert.deepEqual(homeReports, ["unbound"]);

    // 3. Explicit sessionBrief=false on a project cwd -> 0 requests, 0 injection
    const disabledReports = [];
    const disabledRes = await onRequest(
      { model: "claude-sonnet", messages: [{ role: "user", content: "Fix bug" }] },
      {
        origin: "magpie-key",
        protocol: "chat",
        agent: "codex",
        cwd: "/Users/dev/SmashMem",
        query: "Fix bug",
        options: { serverUrl: "http://127.0.0.1:14343", sessionBrief: false },
        report: (code) => disabledReports.push(code),
      },
    );
    assert.equal(disabledRes, undefined);
    assert.equal(fetchCount, 0);
    assert.deepEqual(disabledReports, ["skipped"]);
  } finally {
    restore();
  }
});

test("default sessionBrief=true injects capped <smashmem-workspace-brief> on Turn 1 and replays from cache with 0 network calls on Turn 2..N", async () => {
  reset();
  const calls = [];
  const longMemoryLines = [
    "[smash_recall] 3 memories (workspace=/Users/dev/repo)",
    "1. mem-1 [decision] Repeatable Read Closure (closure:ok) — Always wrap closure checks in REPEATABLE READ transaction snapshots.",
    "2. mem-2 [convention] Package Tooling (closure:ok) — Use pnpm for Node packages and uv for Python scripts across the workspace.",
    "3. mem-3 [architecture] Layer E Hyperedges (closure:ok) — Pair every tool_call and tool_return into a single atomic hyperedge span with SHA-256 byte anchors and strict parent lineage verification so context never drifts across sessions or subagents.",
    "4. mem-4 [fact] Extra overflow details that exceed the 600-byte micro-brief cap and must be cleanly truncated at UTF-8 boundary without breaking closing XML tags or corrupting multibyte characters like 闭合校验记忆图谱.",
  ].join("\n");

  const restore = mockFetch(async (url, init) => {
    calls.push({
      url: String(url),
      headers: init.headers,
      body: JSON.parse(init.body),
    });
    return new Response(
      JSON.stringify({
        jsonrpc: "2.0",
        id: 1,
        result: { content: [{ type: "text", text: longMemoryLines }] },
      }),
      { status: 200, headers: { "content-type": "application/json" } },
    );
  });

  try {
    // Turn 1: 1 smash_recall call with { workspace, all_workspaces: false, compact: true, limit: 5 }
    const turn1Body = {
      model: "claude-sonnet",
      messages: [{ role: "user", content: "Inspect transaction logic" }],
    };
    const turn1Res = await onRequest(turn1Body, {
      origin: "magpie-key",
      protocol: "anthropic",
      caller: { agent: "claude" },
      session: "sess-brief-1",
      cwd: "/Users/dev/repo",
      query: "Inspect transaction logic",
      options: { serverUrl: "http://127.0.0.1:14343" },
    });

    assert.equal(calls.length, 1);
    assert.equal(calls[0].url, "http://127.0.0.1:14343/mcp");
    assert.equal(calls[0].headers["x-smashmem-agent"], "claude");
    assert.equal(calls[0].headers["x-smashmem-transport"], "gateway");
    assert.equal(calls[0].headers["x-smashmem-session"], "sess-brief-1");
    assert.equal(calls[0].body.params.name, "smash_recall");
    assert.deepEqual(calls[0].body.params.arguments, {
      workspace: "/Users/dev/repo",
      all_workspaces: false,
      compact: true,
      limit: 5,
    });

    assert.ok(turn1Res);
    assert.equal(turn1Body.messages[0].content, "Inspect transaction logic", "must not mutate caller input object");
    const enrichedFirstTurn = turn1Res.messages[0].content;
    assert.match(enrichedFirstTurn, /<smashmem-workspace-brief>[\s\S]*<\/smashmem-workspace-brief>$/);
    assert.match(enrichedFirstTurn, /Repeatable Read Closure/);
    const injectedSuffix = enrichedFirstTurn.slice("Inspect transaction logic".length);
    assert.ok(
      Buffer.byteLength(injectedSuffix, "utf8") <= 600,
      `expected injected brief <= 600 UTF-8 bytes, got ${Buffer.byteLength(injectedSuffix, "utf8")}`,
    );

    // Turn 2 & Turn 3 in same session: ZERO network requests, exact byte-identical replay onto allTurns[0]!
    const turn2Res = await onRequest(
      {
        model: "claude-sonnet",
        messages: [
          { role: "user", content: "Inspect transaction logic" },
          { role: "assistant", content: "Checked snapshot isolation." },
          { role: "user", content: "Now write a regression test" },
        ],
      },
      {
        origin: "magpie-key",
        protocol: "anthropic",
        caller: { agent: "claude" },
        session: "sess-brief-1",
        cwd: "/Users/dev/repo",
        query: "Now write a regression test",
        options: { serverUrl: "http://127.0.0.1:14343" },
      },
    );
    assert.equal(calls.length, 1, "Turn 2 must make ZERO network requests");
    assert.ok(turn2Res);
    assert.equal(turn2Res.messages[0].content, enrichedFirstTurn, "Turn 1 prefix must remain 100% byte-identical");
    assert.equal(turn2Res.messages[2].content, "Now write a regression test", "Turn 2 user message must stay untouched");

    const turn3Res = await onRequest(
      {
        model: "claude-sonnet",
        messages: [
          { role: "user", content: "Inspect transaction logic" },
          { role: "assistant", content: "Checked snapshot isolation." },
          { role: "user", content: "Now write a regression test" },
          { role: "assistant", content: "Added test." },
          { role: "user", content: "Run suite" },
        ],
      },
      {
        origin: "magpie-key",
        protocol: "anthropic",
        caller: { agent: "claude" },
        session: "sess-brief-1",
        cwd: "/Users/dev/repo",
        query: "Run suite",
        options: { serverUrl: "http://127.0.0.1:14343" },
      },
    );
    assert.equal(calls.length, 1, "Turn 3 must make ZERO network requests");
    assert.equal(turn3Res.messages[0].content, enrichedFirstTurn);
    assert.equal(turn3Res.messages[4].content, "Run suite");
  } finally {
    restore();
  }
});

test("sessionBrief caches 0-memory workspace per session (0 bytes on Turn 1 and 0 network calls on Turn 2..N), deduplicates Pi/existing tags, and yields to recall=true", async () => {
  reset();
  let recallCalls = 0;
  let lastArgs = null;
  const restore = mockFetch(async (_url, init) => {
    recallCalls++;
    const rpc = JSON.parse(init.body);
    lastArgs = rpc.params.arguments;
    if (lastArgs.workspace === "/Users/dev/empty-repo") {
      return new Response(
        JSON.stringify({
          jsonrpc: "2.0",
          id: 1,
          result: { content: [{ type: "text", text: "[smash_recall] 0 memories (workspace=/Users/dev/empty-repo)" }] },
        }),
        { status: 200 },
      );
    }
    return new Response(
      JSON.stringify({
        jsonrpc: "2.0",
        id: 1,
        result: {
          content: [
            {
              type: "text",
              text: "[smash_recall] 1 memories (workspace=/Users/dev/repo)\n1. mem-1 [decision] Keep prefix stable (closure:ok)",
            },
          ],
        },
      }),
      { status: 200 },
    );
  });

  try {
    // 1. 0-memory workspace: Turn 1 injects 0 bytes, Turn 2 makes 0 network requests!
    const emptyTurn1 = await onRequest(
      { model: "gpt-5", messages: [{ role: "user", content: "Bootstrap repo" }] },
      {
        origin: "local",
        protocol: "chat",
        agent: "agy",
        session: "sess-empty",
        cwd: "/Users/dev/empty-repo",
        query: "Bootstrap repo",
      },
    );
    assert.equal(emptyTurn1, undefined);
    assert.equal(recallCalls, 1);

    const emptyTurn2 = await onRequest(
      {
        model: "gpt-5",
        messages: [
          { role: "user", content: "Bootstrap repo" },
          { role: "assistant", content: "Ready." },
          { role: "user", content: "Add README" },
        ],
      },
      {
        origin: "local",
        protocol: "chat",
        agent: "agy",
        session: "sess-empty",
        cwd: "/Users/dev/empty-repo",
        query: "Add README",
      },
    );
    assert.equal(emptyTurn2, undefined);
    assert.equal(recallCalls, 1, "0-memory session must not re-fetch on Turn 2");

    // 2. Pi deduplication: caller.agent === "pi" skips gateway sessionBrief completely (0 network calls)
    const piRes = await onRequest(
      { model: "claude-sonnet", messages: [{ role: "user", content: "Edit file" }] },
      {
        origin: "magpie-key",
        protocol: "anthropic",
        caller: { agent: "pi" },
        session: "sess-pi",
        cwd: "/Users/dev/repo",
        query: "Edit file",
      },
    );
    assert.equal(piRes, undefined);
    assert.equal(recallCalls, 1, "Pi agent must make 0 gateway sessionBrief calls");

    // 3. Body already containing <smashmem-workspace-brief> (user or system) -> 0 network calls, 0 duplicate blocks
    const preBriefedUser = await onRequest(
      {
        model: "claude-sonnet",
        messages: [{ role: "user", content: "Hello\n\n<smashmem-workspace-brief>\n1. mem-x\n</smashmem-workspace-brief>" }],
      },
      {
        origin: "magpie-key",
        protocol: "anthropic",
        caller: { agent: "codex" },
        session: "sess-pre-user",
        cwd: "/Users/dev/repo",
        query: "Hello",
      },
    );
    assert.equal(preBriefedUser, undefined);
    assert.equal(recallCalls, 1);

    const preBriefedSystem = await onRequest(
      {
        model: "claude-sonnet",
        system: "Instructions\n<smashmem-workspace-brief>\n1. mem-x\n</smashmem-workspace-brief>",
        messages: [{ role: "user", content: "Hello" }],
      },
      {
        origin: "magpie-key",
        protocol: "anthropic",
        caller: { agent: "opencode" },
        session: "sess-pre-sys",
        cwd: "/Users/dev/repo",
        query: "Hello",
      },
    );
    assert.equal(preBriefedSystem, undefined);
    assert.equal(recallCalls, 1);

    // 4. Interaction with recall=true: recall=true takes precedence without duplicating <smashmem-workspace-brief>
    const dynamicRecallRes = await onRequest(
      { model: "claude-sonnet", messages: [{ role: "user", content: "Check prefix rule" }] },
      {
        origin: "magpie-key",
        protocol: "anthropic",
        caller: { agent: "opencode" },
        session: "sess-dyn-recall",
        cwd: "/Users/dev/repo",
        query: "Check prefix rule",
        options: { recall: true },
      },
    );
    assert.ok(dynamicRecallRes);
    assert.equal(recallCalls, 2);
    assert.equal(lastArgs.query, "Check prefix rule");
    assert.equal(lastArgs.compact, undefined);
    assert.match(dynamicRecallRes.messages[0].content, /<smashmem-reference>/);
    assert.doesNotMatch(dynamicRecallRes.messages[0].content, /<smashmem-workspace-brief>/);

    // 5. OpenAI responses protocol (codex): Turn 1 injects onto first user item, Turn 2 replays with 0 network calls, developer-role brief deduplicates
    const codexTurn1 = await onRequest(
      {
        model: "gpt-5-codex",
        input: [
          { role: "developer", content: "Follow repo rules." },
          { role: "user", content: [{ type: "input_text", text: "Fix build" }] },
        ],
      },
      {
        origin: "magpie-key",
        protocol: "responses",
        caller: { agent: "codex" },
        session: "sess-codex-resp",
        cwd: "/Users/dev/repo",
      },
    );
    assert.ok(codexTurn1);
    assert.equal(recallCalls, 3);
    assert.match(codexTurn1.input[1].content[0].text, /<smashmem-workspace-brief>/);

    const codexTurn2 = await onRequest(
      {
        model: "gpt-5-codex",
        input: [
          { role: "developer", content: "Follow repo rules." },
          { role: "user", content: [{ type: "input_text", text: "Fix build" }] },
          { role: "assistant", content: [{ type: "output_text", text: "Fixed." }] },
          { role: "user", content: [{ type: "input_text", text: "Run tests" }] },
        ],
      },
      {
        origin: "magpie-key",
        protocol: "responses",
        caller: { agent: "codex" },
        session: "sess-codex-resp",
        cwd: "/Users/dev/repo",
      },
    );
    assert.equal(recallCalls, 3, "codex Turn 2 must make 0 network calls");
    assert.equal(codexTurn2.input[1].content[0].text, codexTurn1.input[1].content[0].text);
    assert.equal(codexTurn2.input[3].content[0].text, "Run tests");

    const codexDevPreBriefed = await onRequest(
      {
        model: "gpt-5-codex",
        input: [
          { role: "developer", content: "Rules\n<smashmem-workspace-brief>\n1. mem-x\n</smashmem-workspace-brief>" },
          { role: "user", content: [{ type: "input_text", text: "Hello" }] },
        ],
      },
      {
        origin: "magpie-key",
        protocol: "responses",
        caller: { agent: "codex" },
        session: "sess-codex-pre",
        cwd: "/Users/dev/repo",
      },
    );
    assert.equal(codexDevPreBriefed, undefined);
    assert.equal(recallCalls, 3);
  } finally {
    restore();
  }
});

test("sessionBrief enforces briefTimeoutMs without blocking or mutating prompt on slow server", async () => {
  reset();
  const restore = mockFetch(
    (_url, init) =>
      new Promise((_resolve, reject) => {
        init.signal?.addEventListener("abort", () => reject(init.signal.reason ?? new Error("aborted")), { once: true });
      }),
  );
  try {
    const reports = [];
    const started = Date.now();
    const res = await onRequest(
      { model: "gpt-5", messages: [{ role: "user", content: "Quick check" }] },
      {
        origin: "local",
        protocol: "chat",
        agent: "codex",
        session: "sess-slow",
        cwd: "/Users/dev/repo",
        options: { briefTimeoutMs: 60 },
        report: (code) => reports.push(code),
      },
    );
    const elapsed = Date.now() - started;
    assert.equal(res, undefined);
    assert.ok(elapsed < 1000, `expected abort near 60ms, took ${elapsed}ms`);
    assert.deepEqual(reports, ["unavailable"]);
  } finally {
    restore();
  }
});

test("opt-in recall=true injects workspace-gated closure memories with sticky Prompt Cache stability and skips 0-hit queries", async () => {
  reset();
  let recallCalls = 0;
  const restore = mockFetch(async (_url, init) => {
    recallCalls++;
    const rpc = JSON.parse(init.body);
    const q = rpc.params.arguments.query;
    if (q.includes("unrelated")) {
      return new Response(
        JSON.stringify({
          jsonrpc: "2.0",
          id: 1,
          result: { content: [{ type: "text", text: "[smash_recall] 0 memories (workspace=~/Developer/SmashMem)" }] },
        }),
        { status: 200 },
      );
    }
    return new Response(
      JSON.stringify({
        jsonrpc: "2.0",
        id: 1,
        result: {
          content: [
            {
              type: "text",
              text: "[smash_recall] 1 memories (workspace=~/Developer/SmashMem)\n1. mem-pg [decision] PG16 Closure (closure:ok)\n   Use REPEATABLE READ snapshot.",
            },
          ],
        },
      }),
      { status: 200 },
    );
  });

  try {
    // 1. Unscoped request (no cwd) is skipped — never dumps global Working Memory!
    const unscoped = await onRequest(
      { model: "gpt-5", messages: [{ role: "user", content: "closure rule?" }] },
      {
        origin: "local",
        protocol: "chat",
        agent: "opencode",
        cwd: "",
        query: "closure rule?",
        options: { recall: true },
      },
    );
    assert.equal(unscoped, undefined);
    assert.equal(recallCalls, 0);

    // 2. Zero-hit workspace query leaves request completely untouched (0 bytes injected).
    const zeroHit = await onRequest(
      { model: "gpt-5", messages: [{ role: "user", content: "unrelated CSS tweak" }] },
      {
        origin: "magpie-key",
        protocol: "chat",
        agent: "opencode",
        session: "sess-1",
        cwd: "/Users/dev/SmashMem",
        query: "unrelated CSS tweak",
        options: { recall: true },
      },
    );
    assert.equal(zeroHit, undefined);
    assert.equal(recallCalls, 1);

    // 3. Matching workspace query appends <smashmem-reference> and caches sticky turn block across tool loops!
    const turn1Body = {
      model: "claude-sonnet",
      messages: [{ role: "user", content: "Check PG16 closure isolation" }],
    };
    const enriched1 = await onRequest(turn1Body, {
      origin: "magpie-key",
      protocol: "anthropic",
      agent: "opencode",
      session: "sess-2",
      cwd: "/Users/dev/SmashMem",
      query: "Check PG16 closure isolation",
      options: { recall: true, maxBytes: 1200 },
    });
    assert.ok(enriched1);
    assert.match(enriched1.messages[0].content, /<smashmem-reference>/);
    assert.match(enriched1.messages[0].content, /REPEATABLE READ/);
    assert.equal(recallCalls, 2);

    // Tool-loop continuation of the SAME turn: must replay sticky reference WITHOUT another SmashMem HTTP call!
    const toolLoopBody = {
      model: "claude-sonnet",
      messages: [
        { role: "user", content: "Check PG16 closure isolation" },
        { role: "assistant", content: [{ type: "tool_use", id: "t1", name: "read", input: {} }] },
        { role: "user", content: [{ type: "tool_result", tool_use_id: "t1", content: "ok" }] },
      ],
    };
    const enrichedLoop = await onRequest(toolLoopBody, {
      origin: "magpie-key",
      protocol: "anthropic",
      agent: "opencode",
      session: "sess-2",
      cwd: "/Users/dev/SmashMem",
      query: "Check PG16 closure isolation",
      options: { recall: true, maxBytes: 1200 },
    });
    assert.ok(enrichedLoop);
    assert.equal(enrichedLoop.messages[0].content, enriched1.messages[0].content);
    assert.equal(recallCalls, 2);

    // 4. Secret-bearing prompt skips gateway smash_recall so credentials are never sent or logged in telemetry!
    const secretRecall = await onRequest(
      { model: "claude-sonnet", messages: [{ role: "user", content: "Use OPENAI_API_KEY=sk-1234567890abcdef1234" }] },
      {
        origin: "magpie-key",
        protocol: "anthropic",
        agent: "opencode",
        session: "sess-sec-recall",
        cwd: "/Users/dev/SmashMem",
        query: "Use OPENAI_API_KEY=sk-1234567890abcdef1234",
        options: { recall: true },
      },
    );
    assert.equal(secretRecall, undefined);
    assert.equal(recallCalls, 2);
  } finally {
    restore();
  }
});

test("opt-in capture=true skips watched native agents, drops secret-bearing turns, and strips <smashmem-reference> before posting", async () => {
  reset();
  const captures = [];
  const restore = mockFetch(async (url, init) => {
    const u = String(url);
    if (u.endsWith("/api/v1/threads/capture")) {
      captures.push(JSON.parse(init.body));
      return new Response(JSON.stringify({ imported: true, turns: 2 }), { status: 200 });
    }
    return new Response(
      JSON.stringify({
        jsonrpc: "2.0",
        id: 1,
        result: { content: [{ type: "text", text: "[smash_recall] 1 memories\n1. mem-1 [fact] Note (closure:ok)\n   Fact body" }] },
      }),
      { status: 200 },
    );
  });

  try {
    // 1. Native watched agent (claude-code) is skipped for capture to prevent duplicate M0 ingestion!
    const claudeCtx = {
      origin: "magpie-key",
      protocol: "chat",
      agent: "claude-code",
      session: "s-claude",
      cwd: "/Users/dev/SmashMem",
      query: "Hello",
      options: { capture: true, recall: false },
      state: {},
    };
    await onRequest({ model: "m", messages: [{ role: "user", content: "Hello" }] }, claudeCtx);
    await onResponse({ choices: [{ finish_reason: "stop", message: { role: "assistant", content: "Hi" } }] }, claudeCtx);
    assert.equal(captures.length, 0);

    // 2. Non-watched agent (opencode) with a secret key is skipped safely!
    const secretCtx = {
      origin: "local",
      protocol: "chat",
      agent: "opencode",
      session: "s-sec",
      cwd: "/Users/dev/SmashMem",
      query: "Use OPENAI_API_KEY=sk-1234567890abcdef",
      options: { capture: true, recall: false },
      state: {},
    };
    await onRequest({ model: "m", messages: [{ role: "user", content: "Use OPENAI_API_KEY=sk-1234567890abcdef" }] }, secretCtx);
    await onResponse({ choices: [{ finish_reason: "stop", message: { role: "assistant", content: "Done" } }] }, secretCtx);
    assert.equal(captures.length, 0);

    // 3. Non-watched agent (opencode) normal turn captures cleanly with <smashmem-reference> stripped!
    const okCtx = {
      origin: "magpie-key",
      protocol: "chat",
      agent: "opencode",
      session: "s-open",
      cwd: "/Users/dev/SmashMem",
      query: "Explain Layer E hyperedges",
      options: { capture: true, recall: true },
      state: {},
    };
    const reqBody = { model: "m", messages: [{ role: "user", content: "Explain Layer E hyperedges" }] };
    const modified = await onRequest(reqBody, okCtx);
    assert.match(modified.messages[0].content, /<smashmem-reference>/);

    await onResponse(
      { choices: [{ finish_reason: "stop", message: { role: "assistant", content: "Layer E pairs tool_call and tool_return." } }] },
      okCtx,
    );
    assert.equal(captures.length, 1);
    assert.equal(captures[0].workspace, "/Users/dev/SmashMem");
    assert.equal(captures[0].messages.length, 2);
    assert.doesNotMatch(captures[0].messages[0].content, /<smashmem-reference>/);
    assert.equal(captures[0].messages[0].content, "Explain Layer E hyperedges");
  } finally {
    restore();
  }
});

test("service.mjs serves token-guarded live Kanban UI and proxies SmashMem activity hits", async () => {
  stopService();
  const realFetch = globalThis.fetch;
  const restore = mockFetch(async (url, init) => {
    const u = String(url);
    if (u.startsWith("http://127.0.0.1:14343/health")) {
      return new Response(
        JSON.stringify({ status: "ok", service: "smashmemd", version: "0.1.14" }),
        { status: 200, headers: { "content-type": "application/json" } },
      );
    }
    if (u.startsWith("http://127.0.0.1:14343/status")) {
      // Simulate large production DB where full /status closure scan times out under heavy background load
      throw new Error("timeout");
    }
    if (u.startsWith("http://127.0.0.1:14343/api/v1/activity/hits")) {
      return new Response(
        JSON.stringify({
          summary: {
            total: 3,
            verified_hits: 1,
            trace_hits: 1,
            passthroughs: 1,
            withheld: 0,
            writes: 0,
            total_bytes: 520,
            days: [{ day: "2026-12-30", calls: 3, hits: 2 }],
            agents: [{ agent: "claude", calls: 2, hits: 2, withheld: 0, empty: 0, writes: 0 }],
          },
          hits: [
            {
              id: 7,
              agent: "claude",
              transport: "mcp",
              action: "smash_recall",
              lane: "verified",
              outcome: "hit",
              workspace: "/Users/dev/SmashMem",
              thread_id: "claude-1",
              query: "closure isolation",
              matched_docs: ["mem-pg16"],
              payload_bytes: 520,
              duration_ms: 3.4,
              created_at: "2026-12-30T12:00:00Z",
            },
          ],
        }),
        { status: 200, headers: { "content-type": "application/json" } },
      );
    }
    return realFetch(url, init);
  });

  try {
    const svc = startService({ serverUrl: "http://127.0.0.1:14343", pagePort: 0 });
    const port = await svc.ready;
    assert.ok(port > 0);

    // 1. HTML injects random smashmem-token meta tag
    const htmlRes = await realFetch(`http://127.0.0.1:${port}/`);
    assert.equal(htmlRes.status, 200);
    const html = await htmlRes.text();
    const m = html.match(/<meta name="smashmem-token" content="([a-f0-9]{64})">/);
    assert.ok(m, "expected 64-hex smashmem-token meta tag");
    const token = m[1];

    // 2. Unauthenticated API call is rejected with 401
    const unauth = await realFetch(`http://127.0.0.1:${port}/api/activity`);
    assert.equal(unauth.status, 401);

    // 3. Token-authenticated API call returns live Kanban summary + hits (including via magpie web loopback proxy Origin)
    const actRes = await realFetch(`http://127.0.0.1:${port}/api/activity?days=7`, {
      headers: { "x-smashmem-token": token, origin: "http://127.0.0.1:3496" },
    });
    assert.equal(actRes.status, 200);
    const data = await actRes.json();
    assert.equal(data.ok, true);
    assert.equal(data.online, true);
    assert.equal(data.summary.verified_hits, 1);
    assert.equal(data.hits.length, 1);
    assert.equal(data.hits[0].matched_docs[0], "mem-pg16");

    // 4. Invalid POST /api/options is rejected (400) WITHOUT poisoning active runtimeOptions!
    const badOptRes = await realFetch(`http://127.0.0.1:${port}/api/options`, {
      method: "POST",
      headers: { "x-smashmem-token": token, "content-type": "application/json" },
      body: JSON.stringify({ serverUrl: "http://evil.example.com:8080" }),
    });
    assert.equal(badOptRes.status, 400);
    const stillOnlineRes = await realFetch(`http://127.0.0.1:${port}/api/activity?days=7`, {
      headers: { "x-smashmem-token": token },
    });
    const stillOnline = await stillOnlineRes.json();
    assert.equal(stillOnline.online, true);
    assert.equal(stillOnline.serverUrl, "http://127.0.0.1:14343");

    // 5. ui/app.js uses relative "api/..." URLs so Magpie Web's /_magpie/plugin-service/<id>/ proxy resolves cleanly
    const uiAppJs = readFileSync(join(__dirname, "ui", "app.js"), "utf8");
    assert.doesNotMatch(uiAppJs, /serviceApi\(["'`]\/api\//);
  } finally {
    stopService();
    restore();
  }
});

test("status summary renders LLM usage and budget paused state in Magpie plugin UI", async () => {
  const vm = await import("node:vm");
  const uiAppJs = readFileSync(join(__dirname, "ui", "app.js"), "utf8");
  const sandbox = {
    window: { addEventListener() {}, parent: { postMessage() {} }, matchMedia: () => ({ matches: false }) },
    document: {
      documentElement: { lang: "en", dataset: {}, style: { setProperty() {} } },
      querySelector: () => ({ getAttribute: () => "tok" }),
      getElementById: () => null,
      addEventListener() {},
    },
    navigator: { language: "en-US" },
    URLSearchParams,
    fetch: async () => ({ ok: true, json: async () => ({}) }),
    setTimeout: () => 0,
    clearTimeout() {},
    setInterval: () => 0,
    clearInterval() {},
    requestAnimationFrame: () => 0,
    performance: { now: () => 0 },
  };
  vm.runInNewContext(uiAppJs, sandbox);
  assert.equal(typeof sandbox.formatDaemonLLMSummary, "function", "expected formatDaemonLLMSummary helper in ui/app.js");
  assert.equal(
    sandbox.formatDaemonLLMSummary({ enabled: true, configured: true, today_tokens: 15400, today_cost_usd: 0.34, budget_tripped: false }, "en"),
    "LLM 15.4k tok · $0.34",
  );
  assert.equal(
    sandbox.formatDaemonLLMSummary({ enabled: true, configured: true, today_tokens: 15400, today_cache_hit_pct: 42.3, today_cost_usd: 0.34, budget_tripped: false }, "en"),
    "LLM 15.4k tok · 42% KV · $0.34",
  );
  assert.equal(
    sandbox.formatDaemonLLMSummary({ enabled: true, configured: true, today_tokens: 500000, today_cost_usd: 1.2, budget_tripped: true }, "en"),
    "LLM 500.0k tok · Budget paused",
  );
});

test("service UI delivers Masking-style Bézier streamline river (.mo-flow), facet pills (.msk-facets), day-grouped flowing call rows, and 5-step connected pipeline", async () => {
  stopService();
  try {
    const svc = startService({ serverUrl: "http://127.0.0.1:14343", pagePort: 0 });
    const port = await svc.ready;

    const [htmlRes, cssRes, jsRes] = await Promise.all([
      fetch(`http://127.0.0.1:${port}/`),
      fetch(`http://127.0.0.1:${port}/style.css`),
      fetch(`http://127.0.0.1:${port}/app.js`),
    ]);
    assert.equal(htmlRes.status, 200);
    assert.equal(cssRes.status, 200);
    assert.equal(jsRes.status, 200);

    const [html, css, js] = await Promise.all([htmlRes.text(), cssRes.text(), jsRes.text()]);

    // 1. Masking .msk-card + .msk-band + 3-column .mo-flow stage (Agents -> SmashMem Hub -> Memory Stages)
    assert.match(html, /class="[^"]*\bmsk-card\b/);
    assert.match(html, /class="[^"]*\bmsk-band\b/);
    assert.match(html, /id="flow-stage"[^>]*class="[^"]*\bmo-flow\b/);
    assert.match(html, /id="flow-mid"[^>]*class="[^"]*\bmo-mid\b/);
    assert.match(html, /class="[^"]*\bmsk-hub\b/);
    assert.match(html, /id="facets-bar"[^>]*class="[^"]*\bmsk-facets\b/);
    assert.match(html, /id="call-groups"/);

    // 2. Stylesheet implements Masking 52px metric, .mo-flow 3-column grid, .mo-th hairline strands, and connected .msk-steps hairlines
    assert.match(css, /\.msk-num\s*\{[^}]*font-size:\s*52px/);
    assert.match(css, /\.mo-flow\s*\{[^}]*grid-template-columns:/);
    assert.match(css, /\.mo-th\.out\b/);
    assert.match(css, /\.msk-steps\s+li\s*\+\s*li::before/);

    // 3. App script drives cubic Bézier bundles, SVG <animateMotion> particles, exponential countUp, and bidirectional facet filtering
    assert.match(js, /animateMotion/);
    assert.match(js, /countUp\(/);
    assert.match(js, /drawFlowStage\(/);
  } finally {
    stopService();
  }
});
