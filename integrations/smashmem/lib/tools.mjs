import { callMCPTool, resolveOptions } from "./client.mjs";

const str = (description) => ({ type: "string", description });
const num = (description) => ({ type: "integer", description });
const bool = (description) => ({ type: "boolean", description });
const arr = (description) => ({ type: "array", items: { type: "string" }, description });

function cleanArgs(args) {
  return args && typeof args === "object" && !Array.isArray(args) ? { ...args } : {};
}

function forward(mcpToolName, rawOptions) {
  return async (args, ctx) => {
    const opts = resolveOptions(rawOptions);
    const payload = cleanArgs(args);
    if (!payload.workspace && typeof ctx?.directory === "string" && ctx.directory.trim() && !payload.all_workspaces) {
      payload.workspace = ctx.directory.trim();
    }
    const callerAgent = typeof ctx?.agent === "string" ? ctx.agent.trim() : typeof ctx?.caller?.agent === "string" ? ctx.caller.agent.trim() : "";
    const callerSession =
      typeof ctx?.sessionID === "string"
        ? ctx.sessionID.trim()
        : typeof ctx?.session === "string"
          ? ctx.session.trim()
          : "";
    try {
      return await callMCPTool(opts, mcpToolName, payload, {
        signal: ctx?.abort,
        timeoutMs: 25000,
        agent: callerAgent,
        transport: "mcp",
        session: callerSession,
      });
    } catch (err) {
      throw new Error(`SmashMem (${opts.serverUrl}): ${err?.message ?? String(err)}`);
    }
  };
}

export function buildTools(options = {}) {
  return {
    recall: {
      description:
        "Recall closure-verified Layer-D project memories (decisions, facts, procedures) from SmashMem. Pass workspace (project root) to isolate recall.",
      args: {
        type: "object",
        properties: {
          query: str("Optional FTS query; omit to list top active project memories"),
          workspace: str("Project workspace path (pass current repository root)"),
          all_workspaces: bool("Search across all workspaces instead of isolating to workspace"),
          unit_type: str("Optional filter: decision|fact|preference|procedure|insight|plan"),
          limit: num("Max memories (default 8, max 30)"),
        },
      },
      execute: forward("smash_recall", options),
    },
    raw: {
      description:
        "Search raw Layer-M0 agent session transcripts in SmashMem, returning compact 320-byte excerpts (or full text with verbatim=true).",
      args: {
        type: "object",
        properties: {
          query: str("Optional FTS query; omit for recent timeline"),
          workspace: str("Project workspace path to filter sessions"),
          all_workspaces: bool("Search across all workspaces"),
          verbatim: bool("Return full projection text instead of 320B excerpt"),
          exclude_source_id: str("Optional live self-session source ID to exclude"),
          cursor: str("Pagination cursor from previous call"),
          limit: num("Max hits (default 8, max 30)"),
        },
      },
      execute: forward("smash_raw", options),
    },
    trace: {
      description:
        "Trace SMASH dependency closure, revision history, Layer-E execution backtrace, blast radius, or rewound contrasts for a memory or session.",
      args: {
        type: "object",
        properties: {
          target: str("Memory doc ID (mem-...), graph node (D:..., M0:...), or thread/session ID"),
          mode: str("closure (default) | history | backtrace | blast_radius | contrasts"),
          artifact_id: str("Optional Layer-E output artifact ID for hierarchical backtrace"),
        },
        required: ["target"],
      },
      execute: forward("smash_trace", options),
    },
    remember: {
      description:
        "Save, link, or withdraw a durable Layer-D memory in SmashMem ONLY when explicitly requested by the user.",
      args: {
        type: "object",
        properties: {
          action: str("add (default) | link | withdraw"),
          body: str("Memory content (required for add)"),
          title: str("Short title (for add)"),
          unit_type: str("decision|fact|preference|procedure|insight|plan"),
          labels: arr("Optional tags"),
          workspace: str("Project workspace path to scope this memory"),
          doc: str("Target memory doc ID (for withdraw, link source, or explicit ID on add)"),
          link_kind: str("requires|corrects|supplements|supersedes|related"),
          dst_doc: str("Target memory doc ID when creating a typed link"),
        },
      },
      execute: forward("smash_remember", options),
    },
  };
}
