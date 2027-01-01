import assert from "node:assert/strict";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import {
  buildPiToolSpecs,
  createSmashMemHandlers,
  formatPostCompactBlock,
  formatWorkspaceBriefBlock,
  isGuardedWriteCall,
  resolveConfig,
  truncateUtf8,
} from "./core.mjs";

function startMockServer(handler) {
  const requests = [];
  const server = http.createServer(async (req, res) => {
    let raw = "";
    for await (const chunk of req) raw += chunk;
    const body = raw ? JSON.parse(raw) : null;
    requests.push({ method: req.method, url: req.url, headers: req.headers, body });
    const out = await handler(req.url, body, req.headers);
    res.statusCode = out.status ?? 200;
    res.setHeader("Content-Type", "application/json");
    res.end(JSON.stringify(out.body ?? {}));
  });
  return new Promise((resolve) => {
    server.listen(0, "127.0.0.1", () => {
      const addr = server.address();
      resolve({
        url: `http://127.0.0.1:${addr.port}`,
        requests,
        close: () => new Promise((r) => server.close(r)),
      });
    });
  });
}

test("$HOME, root, empty cwd, and read-only bash calls incur zero HTTP calls", async () => {
  const srv = await startMockServer(() => ({ body: {} }));
  try {
    const h = createSmashMemHandlers({ apiUrl: srv.url });
    const home = os.homedir();

    for (const skipCwd of ["", undefined, "/", home, `${home}/`]) {
      const before = await h.onBeforeAgentStart(
        { messageType: "user", prompt: "quick scratch question" },
        skipCwd === undefined ? {} : { cwd: skipCwd },
      );
      assert.equal(before, undefined);
    }

    const hBriefOff = createSmashMemHandlers({ apiUrl: srv.url, briefEnabled: false });
    const disabledBefore = await hBriefOff.onBeforeAgentStart(
      { messageType: "user", prompt: "explain architecture" },
      { cwd: "/Users/dev/Proj" },
    );
    assert.equal(disabledBefore, undefined);

    assert.equal(isGuardedWriteCall("read", { path: "README.md" }), false);
    assert.equal(isGuardedWriteCall("bash", { command: "git status && rg foo" }), false);
    assert.equal(isGuardedWriteCall("bash", { command: "rm -rf build/" }), true);
    assert.equal(isGuardedWriteCall("edit", { path: "a.go" }), true);

    const readTool = await h.onToolCall({ toolName: "bash", input: { command: "ls -la" } });
    assert.equal(readTool, undefined);
    assert.equal(srv.requests.length, 0);
  } finally {
    await srv.close();
  }
});

test("session-start workspace micro-briefing injects <=600B once per workspace and skips 0-memory workspaces", async () => {
  const verboseRecall = [
    "[smash_recall] 5 memories (workspace=/Users/dev/Proj)",
    "1. mem-101 [decision] PG16 REPEATABLE READ closure proof (" + "约束详情".repeat(60) + ")",
    "2. mem-102 [preference] Use pnpm and rg across workspaces (" + "配置说明".repeat(60) + ")",
  ].join("\n");

  const srv = await startMockServer((url, body) => {
    if (url === "/mcp") {
      const ws = body?.params?.arguments?.workspace;
      if (ws === path.resolve("/Users/dev/EmptyProj")) {
        return {
          body: {
            jsonrpc: "2.0",
            id: 1,
            result: {
              content: [{ text: "[smash_recall] 0 memories (workspace=/Users/dev/EmptyProj)" }],
            },
          },
        };
      }
      return {
        body: {
          jsonrpc: "2.0",
          id: 1,
          result: {
            content: [{ text: verboseRecall }],
          },
        },
      };
    }
    return { status: 404, body: {} };
  });

  try {
    const h = createSmashMemHandlers({ apiUrl: srv.url });

    // Turn 1 in real project injects <= 600B workspace brief once.
    const turn1 = await h.onBeforeAgentStart(
      { messageType: "user", prompt: "fix closure bug" },
      { cwd: "/Users/dev/Proj" },
    );
    assert.ok(turn1?.message);
    assert.equal(turn1.message.customType, "smashmem-workspace-brief");
    assert.equal(turn1.message.display, false);
    assert.match(
      turn1.message.content,
      /^<smashmem-workspace-brief>\nActive workspace memory index \(verified Cl_T; call smash_recall \/ smash_raw for full details\):\n[\s\S]+\n<\/smashmem-workspace-brief>$/,
    );
    assert.ok(
      Buffer.byteLength(turn1.message.content, "utf8") <= 600,
      `expected <= 600 bytes, got ${Buffer.byteLength(turn1.message.content, "utf8")}`,
    );
    assert.equal(srv.requests.length, 1);
    assert.equal(srv.requests[0].headers["x-smashmem-agent"], "pi");
    assert.equal(srv.requests[0].headers["x-smashmem-transport"], "pi-ext");
    assert.equal(srv.requests[0].headers["x-smashmem-workspace"], path.resolve("/Users/dev/Proj"));
    assert.deepEqual(srv.requests[0].body.params, {
      name: "smash_recall",
      arguments: {
        workspace: path.resolve("/Users/dev/Proj"),
        all_workspaces: false,
        compact: true,
        limit: 5,
      },
    });

    // Turn 2 in same project makes ZERO HTTP calls and injects ZERO bytes.
    const turn2 = await h.onBeforeAgentStart(
      { messageType: "user", prompt: "follow-up question" },
      { cwd: "/Users/dev/Proj" },
    );
    assert.equal(turn2, undefined);
    assert.equal(srv.requests.length, 1);

    // 0-memory workspace returns undefined (0 bytes) and does not re-query on turn 2.
    const emptyTurn1 = await h.onBeforeAgentStart(
      { messageType: "user", prompt: "hello new repo" },
      { cwd: "/Users/dev/EmptyProj" },
    );
    assert.equal(emptyTurn1, undefined);
    assert.equal(srv.requests.length, 2);

    const emptyTurn2 = await h.onBeforeAgentStart(
      { messageType: "user", prompt: "second turn in empty repo" },
      { cwd: "/Users/dev/EmptyProj" },
    );
    assert.equal(emptyTurn2, undefined);
    assert.equal(srv.requests.length, 2);

    // onSessionStart clears briefedWorkspaces for a fresh session.
    h.onSessionStart();
    const freshSessionTurn = await h.onBeforeAgentStart(
      { messageType: "user", prompt: "new session" },
      { cwd: "/Users/dev/Proj" },
    );
    assert.ok(freshSessionTurn?.message);
    assert.equal(srv.requests.length, 3);
  } finally {
    await srv.close();
  }
});

test("buildPiToolSpecs exposes 4 native tools, auto-fills workspace, and forwards MCP headers", async () => {
  const srv = await startMockServer((url, body) => {
    if (url === "/mcp") {
      return {
        body: {
          jsonrpc: "2.0",
          id: 1,
          result: {
            content: [{ type: "text", text: `ok:${body?.params?.name}` }],
          },
        },
      };
    }
    return { status: 404, body: {} };
  });

  const prevSid = process.env.PI_SESSION_ID;
  process.env.PI_SESSION_ID = "pi-sess-42";
  try {
    const h = createSmashMemHandlers({ apiUrl: srv.url });
    const specs = buildPiToolSpecs(h);
    assert.deepEqual(
      specs.map((s) => s.name),
      ["smash_recall", "smash_raw", "smash_trace", "smash_remember"],
    );

    const byName = Object.fromEntries(specs.map((s) => [s.name, s]));
    assert.deepEqual(Object.keys(byName.smash_recall.parameters.properties), [
      "query",
      "workspace",
      "all_workspaces",
      "unit_type",
      "limit",
    ]);
    assert.deepEqual(Object.keys(byName.smash_raw.parameters.properties), [
      "query",
      "workspace",
      "all_workspaces",
      "verbatim",
      "cursor",
      "limit",
    ]);
    assert.deepEqual(Object.keys(byName.smash_trace.parameters.properties), [
      "target",
      "mode",
      "artifact_id",
    ]);
    assert.deepEqual(byName.smash_trace.parameters.required, ["target"]);
    assert.deepEqual(Object.keys(byName.smash_remember.parameters.properties), [
      "action",
      "body",
      "title",
      "unit_type",
      "labels",
      "workspace",
      "doc",
      "link_kind",
      "dst_doc",
    ]);

    // 1. Auto-populates workspace from ctx.cwd when omitted and not $HOME.
    const recallRes = await byName.smash_recall.execute(
      "tc-1",
      { query: "repeatable read", limit: 3 },
      undefined,
      undefined,
      { cwd: "/Users/dev/Proj" },
    );
    assert.deepEqual(recallRes, {
      content: [{ type: "text", text: "ok:smash_recall" }],
      details: {},
    });
    assert.equal(srv.requests.length, 1);
    assert.equal(srv.requests[0].headers["x-smashmem-agent"], "pi");
    assert.equal(srv.requests[0].headers["x-smashmem-transport"], "mcp");
    assert.equal(srv.requests[0].headers["x-smashmem-workspace"], "/Users/dev/Proj");
    assert.equal(srv.requests[0].headers["x-smashmem-session"], "pi-sess-42");
    assert.deepEqual(srv.requests[0].body.params, {
      name: "smash_recall",
      arguments: {
        query: "repeatable read",
        limit: 3,
        workspace: "/Users/dev/Proj",
      },
    });

    // 2. Does NOT overwrite workspace when all_workspaces: true or when cwd is $HOME.
    await byName.smash_raw.execute(
      "tc-2",
      { query: "incident", all_workspaces: true },
      undefined,
      undefined,
      { cwd: "/Users/dev/Proj" },
    );
    assert.equal(srv.requests[1].body.params.arguments.workspace, undefined);
    assert.equal(srv.requests[1].body.params.arguments.all_workspaces, true);

    await byName.smash_recall.execute(
      "tc-3",
      { query: "scratch" },
      undefined,
      undefined,
      { cwd: os.homedir() },
    );
    assert.equal(srv.requests[2].body.params.arguments.workspace, undefined);

    // 3. smash_trace forwards arguments cleanly without injecting unsupported workspace key.
    const traceRes = await byName.smash_trace.execute(
      "tc-4",
      { target: "mem-101", mode: "closure" },
      undefined,
      undefined,
      { cwd: "/Users/dev/Proj" },
    );
    assert.deepEqual(traceRes, {
      content: [{ type: "text", text: "ok:smash_trace" }],
      details: {},
    });
    assert.deepEqual(srv.requests[3].body.params, {
      name: "smash_trace",
      arguments: { target: "mem-101", mode: "closure" },
    });

    // 4. smash_remember auto-populates workspace and respects explicit AbortSignal cancellation.
    const remRes = await byName.smash_remember.execute(
      "tc-5",
      { body: "Always use pnpm", unit_type: "preference" },
      undefined,
      undefined,
      { cwd: "/Users/dev/Proj" },
    );
    assert.deepEqual(remRes, {
      content: [{ type: "text", text: "ok:smash_remember" }],
      details: {},
    });
    assert.equal(srv.requests[4].body.params.arguments.workspace, "/Users/dev/Proj");

    const abortedAc = new AbortController();
    abortedAc.abort(new Error("user cancelled"));
    const abortedRes = await byName.smash_recall.execute(
      "tc-6",
      { query: "cancelled" },
      abortedAc.signal,
      undefined,
      { cwd: "/Users/dev/Proj" },
    );
    assert.equal(abortedRes.content[0].type, "text");
    assert.match(abortedRes.content[0].text, /aborted/i);
  } finally {
    if (prevSid === undefined) delete process.env.PI_SESSION_ID;
    else process.env.PI_SESSION_ID = prevSid;
    await srv.close();
  }
});

test("workspace micro-briefing fails open on timeout and reset() clears session state", async () => {
  const srv = await startMockServer(async (url) => {
    if (url === "/mcp") {
      await new Promise((r) => setTimeout(r, 120));
      return {
        body: {
          jsonrpc: "2.0",
          id: 1,
          result: { content: [{ text: "[smash_recall] 1 memories\n1. mem-slow" }] },
        },
      };
    }
    return { status: 404, body: {} };
  });

  try {
    const h = createSmashMemHandlers({
      apiUrl: srv.url,
      briefTimeoutMs: 30,
      backoffMs: 30000,
    });
    const res = await h.onBeforeAgentStart(
      { messageType: "user", prompt: "hello" },
      { cwd: "/Users/dev/SlowProj" },
    );
    assert.equal(res, undefined);

    // reset() clears backoff and briefedWorkspaces.
    h.reset();
    const fastSrv = await startMockServer(() => ({
      body: {
        jsonrpc: "2.0",
        id: 1,
        result: { content: [{ text: "[smash_recall] 1 memories\n1. mem-fast" }] },
      },
    }));
    try {
      const h2 = createSmashMemHandlers({ apiUrl: fastSrv.url });
      const first = await h2.onBeforeAgentStart(
        { messageType: "user", prompt: "hello" },
        { cwd: "/Users/dev/FastProj" },
      );
      assert.ok(first?.message);
      h2.reset();
      const afterReset = await h2.onBeforeAgentStart(
        { messageType: "user", prompt: "hello again" },
        { cwd: "/Users/dev/FastProj" },
      );
      assert.ok(afterReset?.message);
      assert.equal(fastSrv.requests.length, 2);
    } finally {
      await fastSrv.close();
    }
  } finally {
    await srv.close();
  }
});

test("post-compaction pins verified Layer-D constraints once and syncs pi import", async () => {
  const srv = await startMockServer((url) => {
    if (url === "/api/v1/import") return { body: { imported: 1 } };
    if (url === "/mcp") {
      return {
        body: {
          jsonrpc: "2.0",
          id: 1,
          result: {
            content: [
              {
                text: "[smash_recall] 1 memories (workspace=~/Proj)\n1. mem-abc [decision] Use PG16 REPEATABLE READ (closure:ok)\n   Always run closure reproof under REPEATABLE READ.",
              },
            ],
          },
        },
      };
    }
    return { status: 404, body: {} };
  });

  try {
    const h = createSmashMemHandlers({ apiUrl: srv.url, syncDebounceMs: 10000 });
    h.onSessionCompact({ compactionEntry: { summary: "compacted pgstore work" } });

    const first = await h.onBeforeAgentStart(
      { messageType: "user", prompt: "continue pgstore fix" },
      { cwd: "/Users/dev/Proj" },
    );
    assert.ok(first?.message);
    assert.equal(first.message.customType, "smashmem-post-compact");
    assert.equal(first.message.display, false);
    assert.match(first.message.content, /<smashmem-post-compact>/);
    assert.match(first.message.content, /mem-abc/);

    // Subsequent routine turn must NOT inject again (neither post-compact nor workspace-brief).
    const second = await h.onBeforeAgentStart(
      { messageType: "user", prompt: "next question" },
      { cwd: "/Users/dev/Proj" },
    );
    assert.equal(second, undefined);

    // Wait briefly for fire-and-forget import to complete.
    await new Promise((r) => setTimeout(r, 30));
    assert.ok(srv.requests.some((r) => r.url === "/api/v1/import" && r.body?.source === "pi"));
    const mcpReqs = srv.requests.filter((r) => r.url === "/mcp");
    assert.equal(mcpReqs.length, 1);
    assert.equal(mcpReqs[0].headers["x-smashmem-agent"], "pi");
    assert.equal(mcpReqs[0].headers["x-smashmem-transport"], "pi-ext");
  } finally {
    await srv.close();
  }
});

test("WriteGuard blocks only when allowed===false and passes when allowed===true", async () => {
  const srv = await startMockServer((url, body) => {
    if (url === "/api/v1/guard/check") {
      const cmd = body?.calls?.[0]?.args?.command ?? "";
      if (cmd.includes("prod-db")) {
        return {
          body: {
            allowed: false,
            blocks: [{ reason: "prod-db policy withdrawn" }],
            withheld_records: ["mem-prod-1"],
          },
        };
      }
      return { body: { allowed: true, blocks: [], withheld_records: [] } };
    }
    return { status: 404, body: {} };
  });

  try {
    const h = createSmashMemHandlers({ apiUrl: srv.url });
    const ok = await h.onToolCall({
      toolName: "bash",
      input: { command: "rm -f tmp/cache.json" },
    });
    assert.equal(ok, undefined);

    const blocked = await h.onToolCall({
      toolName: "bash",
      input: { command: "psql prod-db -c 'DROP TABLE foo'" },
    });
    assert.equal(blocked?.block, true);
    assert.match(blocked?.reason ?? "", /SmashMem WriteGuard blocked bash/);
    assert.match(blocked?.reason ?? "", /prod-db policy withdrawn/);
  } finally {
    await srv.close();
  }
});

test("WriteGuard surfaces real Go GuardCheckResponse blocks[].triggers and preserves 1200ms default timeout", async () => {
  const defaults = resolveConfig({});
  assert.equal(defaults.guardTimeoutMs, 1200);

  const srv = await startMockServer((url, body) => {
    if (url === "/api/v1/guard/check") {
      assert.deepEqual(body, {
        tools: { write: "write" },
        ident_args: ["path"],
        calls: [{ tool: "write", args: { path: "config/prod.yaml" } }],
      });
      return {
        body: {
          allowed: false,
          blocks: [{ call: 0, triggers: ["mem-prod-policy"] }],
          notices: [],
          withheld_records: [],
          records_checked: 8523,
        },
      };
    }
    return { status: 404, body: {} };
  });

  try {
    const h = createSmashMemHandlers({ apiUrl: srv.url });
    const blocked = await h.onToolCall({
      toolName: "write",
      input: { path: "config/prod.yaml" },
    });
    assert.equal(blocked?.block, true);
    assert.match(blocked?.reason ?? "", /mem-prod-policy/);
  } finally {
    await srv.close();
  }
});

test("fail-open and circuit-breaker backoff when smashmemd is unreachable", async () => {
  let calls = 0;
  let fakeNow = 1000;
  const h = createSmashMemHandlers(
    { apiUrl: "http://127.0.0.1:1", backoffMs: 30000 },
    {
      now: () => fakeNow,
      fetch: async () => {
        calls++;
        throw new Error("ECONNREFUSED");
      },
    },
  );

  // First guarded call fails open and trips backoff.
  const r1 = await h.onToolCall({ toolName: "write", input: { path: "x.txt" } });
  assert.equal(r1, undefined);
  assert.equal(calls, 1);

  // Second call within backoff window makes zero network attempts.
  fakeNow += 5000;
  const r2 = await h.onToolCall({ toolName: "write", input: { path: "y.txt" } });
  assert.equal(r2, undefined);
  assert.equal(calls, 1);
});

test("formatPostCompactBlock, formatWorkspaceBriefBlock, and resolveConfig defaults", () => {
  assert.equal(formatPostCompactBlock("[smash_recall] 0 memories (workspace=~/Proj)"), "");
  const long = "中文约束".repeat(400);
  const block = formatPostCompactBlock(long, 512);
  assert.ok(Buffer.byteLength(block, "utf8") <= 512);
  assert.equal(truncateUtf8("abc", 10), "abc");

  assert.equal(formatWorkspaceBriefBlock(""), "");
  assert.equal(formatWorkspaceBriefBlock("[smash_recall] 0 memories (workspace=~/Proj)"), "");
  assert.equal(formatWorkspaceBriefBlock("0 memories"), "");
  const brief = formatWorkspaceBriefBlock(long, 600);
  assert.ok(Buffer.byteLength(brief, "utf8") <= 600);
  assert.match(brief, /^<smashmem-workspace-brief>\n/);
  assert.match(brief, /\n<\/smashmem-workspace-brief>$/);

  const defaults = resolveConfig({});
  assert.equal(defaults.briefEnabled, true);
  assert.equal(defaults.briefMaxBytes, 600);
  assert.equal(defaults.briefTimeoutMs, 800);
  assert.equal(resolveConfig({ SMASHMEM_PI_BRIEF: "0" }).briefEnabled, false);
});
