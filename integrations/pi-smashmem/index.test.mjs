import assert from "node:assert/strict";
import http from "node:http";
import test from "node:test";
import {
  createSmashMemHandlers,
  formatPostCompactBlock,
  isGuardedWriteCall,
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

test("routine turns and read-only bash calls incur zero HTTP calls", async () => {
  const srv = await startMockServer(() => ({ body: {} }));
  try {
    const h = createSmashMemHandlers({ apiUrl: srv.url });
    const before = await h.onBeforeAgentStart(
      { messageType: "user", prompt: "explain architecture" },
      { cwd: "/tmp/proj" },
    );
    assert.equal(before, undefined);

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

    // Subsequent routine turn must NOT inject again (one-shot per compaction).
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

test("formatPostCompactBlock drops zero-memory responses and caps UTF-8 byte length", () => {
  assert.equal(formatPostCompactBlock("[smash_recall] 0 memories (workspace=~/Proj)"), "");
  const long = "中文约束".repeat(400);
  const block = formatPostCompactBlock(long, 512);
  assert.ok(Buffer.byteLength(block, "utf8") <= 512);
  assert.equal(truncateUtf8("abc", 10), "abc");
});
