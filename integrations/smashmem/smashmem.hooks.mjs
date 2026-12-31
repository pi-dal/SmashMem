import { homedir } from "node:os";
import { resolve } from "node:path";
import {
  SmashFailure,
  agentKey,
  callMCPTool,
  isNativeBriefAgent,
  isWatchedNativeAgent,
  keyName,
  postCapture,
  resolveOptions,
  serviceKey,
  sha256,
} from "./lib/client.mjs";
import {
  OPEN_TAG,
  SECRET_RE,
  extractConversation,
  formatReferenceBlock,
  formatWorkspaceBriefBlock,
  hasExistingSmashContext,
  inspectUserTurns,
  selectTargetTurn,
  systemTextOf,
} from "./lib/conversation.mjs";

const MAX_SESSIONS = 256;
const MAX_TURNS = 128;
const MAX_QUERY_CHARS = 2000;

const sticky = new Map();
const sessionBriefs = new Map();
const unavailable = new Map();
const capturedHashes = new Map();

export function reset() {
  sticky.clear();
  sessionBriefs.clear();
  unavailable.clear();
  capturedHashes.clear();
}

function lruGetOrCreate(map, key, create, maxEntries) {
  if (map.has(key)) {
    const v = map.get(key);
    map.delete(key);
    map.set(key, v);
    return v;
  }
  const v = create();
  map.set(key, v);
  while (map.size > maxEntries) {
    const oldest = map.keys().next().value;
    map.delete(oldest);
  }
  return v;
}

function matchesSkipPhrase(body, protocol, userTurns, phrases) {
  if (!phrases.length) return false;
  const sys = systemTextOf(body, protocol).toLowerCase();
  const lastUser = (userTurns.at(-1)?.text ?? "").toLowerCase();
  return phrases.some((p) => {
    const needle = p.toLowerCase();
    return needle && (sys.includes(needle) || lastUser.includes(needle));
  });
}

export async function onRequest(body, ctx = {}) {
  ctx.state ??= {};
  try {
    return await handleRequest(body, ctx);
  } catch (err) {
    ctx.report?.(err instanceof SmashFailure ? err.code : "invalid");
    return undefined;
  }
}

async function handleRequest(body, ctx) {
  const o = resolveOptions(ctx.options);
  const agent = agentKey(ctx.caller?.agent || ctx.agent);
  const isSkippedAgent = agent === "smashmem" || o.skipAgents.has(agent);
  const isSkippedKey =
    ctx.key != null && (o.skipKeys.has(keyName(ctx.key.id)) || o.skipKeys.has(keyName(ctx.key.name)));

  const isOwn = ctx.origin === "local" || ctx.origin === "magpie-key";
  const isOther = ctx.origin === "remote" || ctx.origin === "gateway-key";

  const allowRecall = o.recall && !isSkippedAgent && !isSkippedKey && (isOwn || (isOther && o.recallRemote));
  const allowBrief =
    !allowRecall &&
    o.sessionBrief &&
    !isSkippedAgent &&
    !isSkippedKey &&
    !(o.skipWatchedAgents && isNativeBriefAgent(agent)) &&
    (isOwn || (isOther && o.recallRemote));
  const allowCapture =
    o.capture &&
    !isSkippedAgent &&
    !isSkippedKey &&
    !(o.skipWatchedAgents && isWatchedNativeAgent(agent)) &&
    (isOwn || (isOther && o.captureRemote));

  if (!allowRecall && !allowBrief && !allowCapture) {
    ctx.report?.("skipped");
    return undefined;
  }

  const probeTurns = inspectUserTurns(body, ctx.protocol);
  if (matchesSkipPhrase(body, ctx.protocol, probeTurns, o.skipPhrases)) {
    ctx.report?.("skipped");
    return undefined;
  }

  const workspace = typeof ctx.cwd === "string" && ctx.cwd.trim() ? resolve(ctx.cwd.trim()) : "";

  // Snapshot pre-recall client request for onResponse capture so injected blocks never pollute saved M0 transcripts.
  if (allowCapture) {
    ctx.state.smashmemCapture = {
      options: o,
      body: structuredClone(body),
      protocol: ctx.protocol,
      agent: agent || "magpie",
      session: typeof ctx.session === "string" ? ctx.session : "",
      workspace,
      firstQuery: typeof ctx.query === "string" ? ctx.query.trim() : "",
    };
  }

  if (allowBrief) {
    const rawHome = homedir();
    const homeDir = rawHome ? resolve(rawHome) : "";
    if (!workspace || (homeDir && workspace === homeDir)) {
      ctx.report?.("unbound");
      return undefined;
    }
    if (!probeTurns.length || hasExistingSmashContext(body, ctx.protocol, probeTurns)) {
      ctx.report?.("skipped");
      return undefined;
    }

    const svcKey = serviceKey(o);
    const briefSessionSeed = (typeof ctx.session === "string" && ctx.session.trim()) || sha256(probeTurns[0].text);
    const convKey = sha256(svcKey, agent, ctx.origin ?? "", ctx.protocol ?? "", briefSessionSeed, workspace);

    if (sessionBriefs.has(convKey)) {
      const cached = lruGetOrCreate(sessionBriefs, convKey, () => ({ block: "" }), MAX_SESSIONS);
      if (!cached.block) {
        ctx.report?.("empty", 0);
        return undefined;
      }
      const cloned = structuredClone(body);
      const allTurns = inspectUserTurns(cloned, ctx.protocol);
      if (!allTurns.length) {
        ctx.report?.("skipped");
        return undefined;
      }
      allTurns[0].append(cached.block);
      ctx.report?.("ready", Buffer.byteLength(cached.block, "utf8"));
      return cloned;
    }

    if ((unavailable.get(svcKey) ?? 0) > Date.now()) {
      ctx.report?.("unavailable");
      return undefined;
    }

    let recallText = "";
    try {
      recallText = await callMCPTool(
        o,
        "smash_recall",
        {
          workspace,
          all_workspaces: false,
          compact: true,
          limit: 5,
        },
        {
          signal: ctx.signal,
          timeoutMs: o.briefTimeoutMs,
          agent: agent || "magpie",
          transport: "gateway",
          session: typeof ctx.session === "string" ? ctx.session : "",
        },
      );
    } catch (err) {
      if (!ctx.signal?.aborted && err instanceof SmashFailure && err.code === "unavailable") {
        unavailable.set(svcKey, Date.now() + o.recallBackoffMs);
      }
      ctx.report?.(err instanceof SmashFailure ? err.code : "unavailable");
      return undefined;
    }

    const block = formatWorkspaceBriefBlock(recallText, o.briefMaxBytes);
    lruGetOrCreate(sessionBriefs, convKey, () => ({ block }), MAX_SESSIONS);
    if (!block) {
      ctx.report?.("empty", 0);
      return undefined;
    }

    const cloned = structuredClone(body);
    const allTurns = inspectUserTurns(cloned, ctx.protocol);
    if (!allTurns.length) {
      ctx.report?.("skipped");
      return undefined;
    }
    allTurns[0].append(block);
    ctx.report?.("ready", Buffer.byteLength(block, "utf8"));
    return cloned;
  }

  if (!allowRecall) {
    ctx.report?.("skipped");
    return undefined;
  }

  // Never dump unscoped global Working Memory when workspace is unknown (unless recallUnscoped=true).
  if (!workspace && !o.recallUnscoped) {
    ctx.report?.("unbound");
    return undefined;
  }

  const svcKey = serviceKey(o);
  if ((unavailable.get(svcKey) ?? 0) > Date.now()) {
    ctx.report?.("unavailable");
    return undefined;
  }

  const cloned = structuredClone(body);
  const allTurns = inspectUserTurns(cloned, ctx.protocol);
  const target = selectTargetTurn(allTurns, ctx.query ?? "");
  if (!target || target.text.includes(OPEN_TAG)) {
    ctx.report?.("skipped");
    return undefined;
  }

  const convKey = sha256(svcKey, agent, ctx.origin ?? "", ctx.protocol ?? "", ctx.session ?? "", workspace);
  const convMap = lruGetOrCreate(sticky, convKey, () => new Map(), MAX_SESSIONS);
  const turnKeyOf = (t) => sha256(String(t.index), t.text);

  // Replay sticky blocks on earlier user turns to keep Prompt Cache prefix byte-identical.
  let changed = false;
  for (const t of allTurns) {
    if (t !== target && !t.text.includes(OPEN_TAG)) {
      const prev = convMap.get(turnKeyOf(t));
      if (prev?.block) {
        t.append(prev.block);
        changed = true;
      }
    }
  }

  const targetKey = turnKeyOf(target);
  if (convMap.has(targetKey)) {
    const cached = convMap.get(targetKey);
    if (cached.block) {
      target.append(cached.block);
      changed = true;
      ctx.report?.("ready", Buffer.byteLength(cached.block, "utf8"));
    } else {
      ctx.report?.("empty", 0);
    }
    return changed ? cloned : undefined;
  }

  const rawQuery = (typeof ctx.query === "string" && ctx.query.trim() ? ctx.query.trim() : target.text.trim()).slice(
    0,
    MAX_QUERY_CHARS,
  );
  if (!rawQuery || SECRET_RE.test(rawQuery)) {
    ctx.report?.("skipped");
    return changed ? cloned : undefined;
  }

  let recallText = "";
  try {
    recallText = await callMCPTool(
      o,
      "smash_recall",
      {
        query: rawQuery,
        workspace,
        all_workspaces: !workspace && o.recallUnscoped,
        limit: o.maxMemories,
      },
      {
        signal: ctx.signal,
        timeoutMs: o.requestTimeoutMs,
        agent: agent || "magpie",
        transport: "gateway",
        session: typeof ctx.session === "string" ? ctx.session : "",
      },
    );
  } catch (err) {
    if (!ctx.signal?.aborted && err instanceof SmashFailure && err.code === "unavailable") {
      unavailable.set(svcKey, Date.now() + o.recallBackoffMs);
    }
    ctx.report?.(err instanceof SmashFailure ? err.code : "unavailable");
    return changed ? cloned : undefined;
  }

  const block = formatReferenceBlock(recallText, o.maxBytes);
  lruGetOrCreate(convMap, targetKey, () => ({ block }), MAX_TURNS);

  if (!block) {
    ctx.report?.("empty", 0);
    return changed ? cloned : undefined;
  }
  target.append(block);
  ctx.report?.("ready", Buffer.byteLength(block, "utf8"));
  return cloned;
}

export async function onResponse(reply, ctx = {}) {
  const cap = ctx.state?.smashmemCapture;
  if (!cap) return;

  const messages = extractConversation(cap.body, reply, cap.protocol, {
    captureTools: cap.options.captureTools,
  });
  if (!messages || messages.length === 0) return;

  const firstUser = messages.find((m) => m.role === "user")?.content ?? "";
  const sessionSeed = cap.session || sha256(cap.workspace, firstUser).slice(0, 16);
  const threadId = `magpie-${cap.agent}-${sha256(cap.agent, cap.workspace, sessionSeed).slice(0, 20)}`;
  const digest = sha256(threadId, JSON.stringify(messages));
  if (capturedHashes.get(threadId) === digest) return;

  const titleSource = cap.firstQuery || firstUser;
  const title = titleSource.split("\n")[0].trim().slice(0, 72) || threadId;

  try {
    await postCapture(
      cap.options,
      {
        thread_id: threadId,
        source_kind: "magpie",
        title,
        workspace: cap.workspace,
        messages,
        metadata: {
          origin: "magpie",
          agent: cap.agent,
          protocol: cap.protocol ?? "",
          session_digest: cap.session ? sha256(cap.session) : "",
        },
      },
      { signal: ctx.signal, timeoutMs: 10000 },
    );
    lruGetOrCreate(capturedHashes, threadId, () => digest, MAX_SESSIONS);
    capturedHashes.set(threadId, digest);
  } catch {
    // Best-effort completion observer: never throw into gateway stream teardown.
  }
}
