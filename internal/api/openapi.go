package api

// EndpointDoc describes one SmashMem REST API endpoint for OpenAPI 3.1 and the Desktop API Inspector.
type EndpointDoc struct {
	Method  string `json:"method"`
	Path    string `json:"path"`
	Tag     string `json:"tag"`
	Summary string `json:"summary"`
}

func RegisteredEndpoints() []EndpointDoc {
	return []EndpointDoc{
		{"GET", "/health", "system", "Liveness probe"},
		{"GET", "/status", "system", "Daemon health, PostgreSQL version, watcher, LLM, and three-layer counts"},
		{"GET", "/openapi.json", "system", "OpenAPI 3.1.0 machine-readable API schema"},
		{"GET", "/docs", "system", "Interactive local API Explorer (zero CDN)"},
		{"GET", "/api/v1/stats", "system", "Detailed counts across M0, E, D, overlays, threads, and proposals"},
		{"GET", "/api/v1/audit/requests", "system", "Recent HTTP and MCP request log ring"},
		{"GET", "/api/v1/activity/hits", "system", "Live Agent Hit Kanban feed and 7/30-day summary across Cl_T hits, M0/E traces, passthroughs, and writes"},
		{"POST", "/api/v1/activity/hits", "system", "Record a gateway or external agent memory hit/passthrough telemetry event"},
		{"GET", "/api/v1/config", "system", "View sanitized SmashMem runtime configuration"},
		{"PUT", "/api/v1/config", "system", "Save full SmashMem configuration to ~/.smashmem/config.json"},
		{"PUT", "/api/v1/config/llm", "system", "Update Hybrid LLM OpenAI-compatible provider settings"},
		{"PUT", "/api/v1/config/llm/limits", "system", "Update Hybrid LLM periodic Token/USD budget ceilings and Magpie subscription-window stop-loss threshold"},
		{"PUT", "/api/v1/config/sync", "sync", "Update cross-device Sync settings and persist to ~/.smashmem/config.json"},
		{"GET", "/api/v1/sync/status", "sync", "Get cross-device sync status, Device ID, peer files, and last report"},
		{"POST", "/api/v1/sync/now", "sync", "Run bidirectional cross-device sync (iCloud/Folder and/or Remote Peer)"},
		{"GET", "/api/v1/sync/bundle", "sync", "Export portable three-layer SMASH SyncBundle for peer pull"},
		{"POST", "/api/v1/sync/bundle", "sync", "Idempotently merge a peer SyncBundle into local PostgreSQL"},

		{"GET", "/api/v1/memories", "memories", "List or SearchFTS Layer-D memories with pre-LIMIT Visible_T filtering"},
		{"POST", "/api/v1/memories", "memories", "Add an M0-anchored Layer-D memory"},
		{"POST", "/api/v1/memories/inline-context", "memories", "Pack Step-0 inline memories atomically with SelectInlineEntries, optional delta_spine (<= 3.2 KiB compact frontier), changepoint re-verification, and conjunctive coverage receipts"},
		{"POST", "/api/v1/feedback", "memories", "Record validated recall FeedbackEvent outcomes for low-yield draft demotion"},
		{"GET", "/api/v1/memories/{doc}", "memories", "Get full Layer-D memory detail and projections"},
		{"GET", "/api/v1/memories/{doc}/history", "memories", "Get immutable EVOLVES revision chain"},
		{"POST", "/api/v1/memories/{doc}/links", "memories", "Append a typed SMASH link (requires/corrects/supplements/supersedes/related)"},
		{"POST", "/api/v1/memories/{doc}/compact-supplements", "memories", "Compact an oversized active supplements chain into an O(1) frontier entry preserving union M0 provenance"},
		{"DELETE", "/api/v1/memories/{doc}", "memories", "Withdraw a Layer-D memory (append-only)"},

		{"GET", "/api/v1/threads", "threads", "List agent sessions by source (pi, codex, claude, agy, atif, magpie) and q with limit, offset and filtered total"},
		{"POST", "/api/v1/threads/capture", "threads", "Idempotently ingest a completed gateway conversation into M0 projections and Layer-E hypergraph"},
		{"GET", "/api/v1/threads/{id}", "threads", "Inspect thread metadata and ordered Layer-E execution hypergraph artifacts"},
		{"GET", "/api/v1/threads/{id}/activity", "threads", "Lightweight visibility-verified thread activity and revision_token polling without reloading full transcript bodies"},
		{"GET", "/api/v1/threads/{id}/steps", "threads", "Paginated visibility-verified thread steps with backend search and preview truncation for long tool outputs"},
		{"GET", "/api/v1/threads/{id}/steps/{step_id}", "threads", "On-demand full untruncated body and M0 anchor for one verified thread step"},
		{"GET", "/api/v1/threads/{id}/contrasts", "threads", "Extract $0 deterministic Vis(m) contrasts from rewound/inactive session branches"},
		{"POST", "/api/v1/m0/search", "threads", "Pre-LIMIT gated cursor-paged M0 FTS or timeline scan with excerpt vs verbatim disclosure receipt"},
		{"POST", "/api/v1/import", "threads", "Trigger incremental import for pi, codex, claude, agy, atif, or all"},
		{"GET", "/api/v1/adapters", "threads", "List registered extensible SessionAdapters"},

		{"GET", "/api/v1/graph/layers", "three-layer-graph", "Query M0 / E / D + overlays. visible_d=1 filters Diary before limiting. Optional focus prioritizes a node ID, including E:<session>/<artifact>"},
		{"GET", "/api/v1/graph/sessions", "three-layer-graph", "Query SMASH $0 deterministic cross-session directory graph (D_det) grouped by workspace clusters and gated by M0 visibility"},
		{"GET", "/api/v1/graph/react", "three-layer-graph", "Query SMASH Layer-E ReAct execution hypergraph (Query, LLM hyperedge h_m, parallel Tool Calls, Function edges, Turn Results, and Checkpoints)"},
		{"POST", "/api/v1/graph/closure", "three-layer-graph", "Compute SMASH all-or-nothing closure Cl_T(S) and fail-closed withheld reasons"},
		{"POST", "/api/v1/graph/closure-sql", "three-layer-graph", "Execute read-only least-privilege SQL over v_active_d and v_visible_m0 (REPEATABLE READ READ ONLY)"},
		{"POST", "/api/v1/graph/backtrace", "three-layer-graph", "Hierarchical cross-compaction and cross-subagent fail-closed E-layer backtrace (returns 409 on withheld evidence)"},
		{"GET", "/api/v1/graph/overlays", "three-layer-graph", "List extensible Graph Overlays"},
		{"POST", "/api/v1/graph/overlays", "three-layer-graph", "Create or toggle a Graph Overlay"},
		{"POST", "/api/v1/graph/overlays/{overlay_id}/nodes", "three-layer-graph", "Upsert an anchored Overlay node"},
		{"GET", "/api/v1/graph/edge-types", "three-layer-graph", "List core and custom Edge Vocabulary types"},
		{"POST", "/api/v1/graph/edge-types", "three-layer-graph", "Register a custom Edge Type with closure propagation toggle"},
		{"POST", "/api/v1/graph/ext-links", "three-layer-graph", "Create a cross-layer or custom extension link"},
		{"GET", "/api/v1/graph/analyzers", "three-layer-graph", "List registered Graph Analyzers"},
		{"POST", "/api/v1/graph/analyzers/{name}/run", "three-layer-graph", "Execute a Graph Analyzer (backtrace, blast_radius, drift_audit, rewound_contrasts)"},

		{"POST", "/api/v1/guard/check", "guard", "Run SMASH deterministic tool-boundary write guard (pledge-guard)"},

		{"GET", "/api/v1/working-memory", "working-memory", "Read daily Working Memory briefing"},
		{"PUT", "/api/v1/working-memory", "working-memory", "Save Working Memory briefing"},
		{"POST", "/api/v1/working-memory/refresh", "working-memory", "Synthesize Working Memory via Hybrid LLM or deterministic fallback"},

		{"GET", "/api/v1/jobs", "llm", "List recent import and LLM background jobs"},
		{"GET", "/api/v1/proposals", "llm", "List pending LLM distilled memories and link proposals"},
		{"POST", "/api/v1/proposals/{id}/resolve", "llm", "Approve (admit to Layer D) or reject a proposal"},
		{"POST", "/api/v1/llm/ask", "llm", "Ask with a pinned anchor and include_dependencies=true (verified closure, max 32 KiB). Legacy include_recent=true admits only independent memories"},
		{"POST", "/api/v1/llm/distill/{thread_id}", "llm", "Distill and directly commit M0/E-anchored Layer-D memories from a thread"},
		{"POST", "/api/v1/llm/suggest-links/{doc}", "llm", "Infer and directly commit closure-safe related associations for a Layer-D memory"},
		{"GET", "/api/v1/llm/magpie", "llm", "Auto-detect local Magpie gateway (~/.config/magpie/gateway.json) and list models"},
		{"POST", "/api/v1/llm/magpie/connect", "llm", "One-click connect Hybrid LLM to local Magpie gateway and save ~/.smashmem/config.json"},
		{"GET", "/api/v1/llm/usage", "llm", "Query merged Magpie + local per-task (distill/links/brief/ask) LLM usage, active subscription windows, and live budget guardrail status"},
		{"POST", "/api/v1/llm/test", "llm", "Verify live connectivity and latency to the configured LLM endpoint"},

		{"POST", "/mcp", "mcp", "Streamable HTTP MCP JSON-RPC 2.0 endpoint (4-tool Lite agent profile)"},
		{"POST", "/mcp/full", "mcp", "Streamable HTTP MCP JSON-RPC 2.0 endpoint (Full debug catalog)"},
	}
}

func OpenAPISpec(baseURL string) map[string]any {
	paths := map[string]map[string]any{}
	for _, ep := range RegisteredEndpoints() {
		if paths[ep.Path] == nil {
			paths[ep.Path] = map[string]any{}
		}
		m := lowerMethod(ep.Method)
		op := map[string]any{
			"tags":    []string{ep.Tag},
			"summary": ep.Summary,
			"responses": map[string]any{
				"200": map[string]any{"description": "OK"},
			},
		}
		enrichOpenAPIOperation(ep.Method, ep.Path, op)
		paths[ep.Path][m] = op
	}
	return map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{
			"title":       "SmashMem Local API",
			"version":     "0.1.32",
			"description": "Local REST & MCP API for SmashMem — Extensible Three-Layer Graph (M0 / E / D) built on SMASH.",
		},
		"servers": []map[string]any{{"url": baseURL}},
		"paths":   paths,
	}
}

func enrichOpenAPIOperation(method, path string, op map[string]any) {
	sourceEnum := []string{"pi", "codex", "claude", "agy", "atif", "magpie"}
	importSourceEnum := []string{"all", "pi", "codex", "claude", "agy", "atif"}
	jsonBody := func(props map[string]any, req ...string) map[string]any {
		schema := map[string]any{"type": "object", "properties": props}
		if len(req) > 0 {
			schema["required"] = req
		}
		return map[string]any{
			"content": map[string]any{
				"application/json": map[string]any{"schema": schema},
			},
		}
	}
	responses := op["responses"].(map[string]any)
	switch method + " " + path {
	case "POST /api/v1/memories/inline-context":
		op["requestBody"] = jsonBody(map[string]any{
			"query":                       map[string]any{"type": "string"},
			"byte_budget":                 map[string]any{"type": "integer"},
			"independent_only":            map[string]any{"type": "boolean"},
			"delta_spine":                 map[string]any{"type": "boolean", "description": "Use <= 3.2 KiB Delta-Spine compact Step-0 frontier"},
			"min_deliveries_for_demotion": map[string]any{"type": "integer"},
		})
	case "POST /api/v1/import":
		op["requestBody"] = jsonBody(map[string]any{
			"source": map[string]any{"type": "string", "enum": importSourceEnum},
			"limit":  map[string]any{"type": "integer"},
		})
	case "GET /api/v1/threads":
		op["parameters"] = []map[string]any{
			{"name": "source", "in": "query", "schema": map[string]any{"type": "string", "enum": sourceEnum}},
			{"name": "q", "in": "query", "schema": map[string]any{"type": "string"}},
			{"name": "limit", "in": "query", "schema": map[string]any{"type": "integer"}},
			{"name": "offset", "in": "query", "schema": map[string]any{"type": "integer"}},
			{"name": "summary", "in": "query", "description": "Set to 1/true to return lightweight summaries without reading large metadata JSONB blobs", "schema": map[string]any{"type": "boolean"}},
			{"name": "view", "in": "query", "description": "Optional view mode ('summary' omits large metadata)", "schema": map[string]any{"type": "string", "enum": []string{"full", "summary"}}},
			{"name": "favorite", "in": "query", "description": "Set to 1/true to filter favorite threads only", "schema": map[string]any{"type": "boolean"}},
		}
	case "GET /api/v1/threads/{id}/contrasts":
		op["parameters"] = []map[string]any{
			{"name": "id", "in": "path", "required": true, "schema": map[string]any{"type": "string"}},
		}
		responses["404"] = map[string]any{"description": "Thread not found"}
	case "POST /api/v1/m0/search":
		op["requestBody"] = jsonBody(map[string]any{
			"query":             map[string]any{"type": "string"},
			"workspace":         map[string]any{"type": "string"},
			"all_workspaces":    map[string]any{"type": "boolean"},
			"from_seq":          map[string]any{"type": "integer"},
			"to_seq":            map[string]any{"type": "integer"},
			"limit":             map[string]any{"type": "integer"},
			"cursor":            map[string]any{"type": "string"},
			"include_meta":      map[string]any{"type": "boolean"},
			"include_inactive":  map[string]any{"type": "boolean"},
			"exclude_source_id": map[string]any{"type": "string"},
			"disclosure_mode":   map[string]any{"type": "string", "enum": []string{"excerpt", "verbatim"}},
			"excerpt_bytes":     map[string]any{"type": "integer"},
		})
		responses["400"] = map[string]any{"description": "Invalid cursor or search parameters"}
	case "POST /api/v1/threads/capture":
		op["requestBody"] = jsonBody(map[string]any{
			"thread_id":   map[string]any{"type": "string"},
			"source_kind": map[string]any{"type": "string"},
			"title":       map[string]any{"type": "string"},
			"workspace":   map[string]any{"type": "string"},
			"messages":    map[string]any{"type": "array"},
		}, "thread_id", "messages")
	case "GET /api/v1/activity/hits":
		op["parameters"] = []map[string]any{
			{"name": "days", "in": "query", "schema": map[string]any{"type": "integer"}},
			{"name": "limit", "in": "query", "schema": map[string]any{"type": "integer"}},
			{"name": "agent", "in": "query", "schema": map[string]any{"type": "string"}},
			{"name": "workspace", "in": "query", "schema": map[string]any{"type": "string"}},
			{"name": "lane", "in": "query", "schema": map[string]any{"type": "string"}},
			{"name": "thread_id", "in": "query", "schema": map[string]any{"type": "string"}},
			{"name": "q", "in": "query", "schema": map[string]any{"type": "string"}},
		}
	case "POST /api/v1/activity/hits":
		op["requestBody"] = jsonBody(map[string]any{
			"agent":         map[string]any{"type": "string"},
			"transport":     map[string]any{"type": "string"},
			"action":        map[string]any{"type": "string"},
			"outcome":       map[string]any{"type": "string"},
			"workspace":     map[string]any{"type": "string"},
			"query":         map[string]any{"type": "string"},
			"matched_docs":  map[string]any{"type": "array"},
			"withheld_docs": map[string]any{"type": "array"},
			"payload_bytes": map[string]any{"type": "integer"},
			"duration_ms":   map[string]any{"type": "number"},
		})
	case "POST /api/v1/graph/closure-sql":
		op["requestBody"] = jsonBody(map[string]any{
			"sql": map[string]any{"type": "string", "description": "Read-only SELECT query over v_active_d and v_visible_m0"},
		}, "sql")
		responses["400"] = map[string]any{"description": "Unsafe, disallowed, or empty closure SQL"}
	case "POST /api/v1/graph/backtrace":
		op["requestBody"] = jsonBody(map[string]any{
			"session_id":           map[string]any{"type": "string"},
			"output_artifact_id":   map[string]any{"type": "string"},
			"query_entities":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"byte_budget":          map[string]any{"type": "integer", "default": 24576},
			"max_delegation_depth": map[string]any{"type": "integer", "default": 4},
		}, "session_id", "output_artifact_id")
		responses["400"] = map[string]any{"description": "Missing session_id or output_artifact_id"}
		responses["409"] = map[string]any{"description": "Fail-closed: evidence withheld, delegation cycle, or checkpoint integrity mismatch (zero leaked bytes)"}
	case "GET /api/v1/llm/usage":
		op["parameters"] = []map[string]any{
			{"name": "period", "in": "query", "schema": map[string]any{"type": "string", "enum": []string{"5h", "today", "7d", "30d"}}},
			{"name": "refresh", "in": "query", "schema": map[string]any{"type": "boolean"}},
		}
	case "PUT /api/v1/config/llm/limits":
		op["requestBody"] = jsonBody(map[string]any{
			"enabled":            map[string]any{"type": "boolean"},
			"window":             map[string]any{"type": "string", "enum": []string{"off", "5h", "day", "week", "month"}},
			"max_tokens":         map[string]any{"type": "integer"},
			"max_cost_usd":       map[string]any{"type": "number"},
			"stop_at_window_pct": map[string]any{"type": "integer"},
			"quota_provider":     map[string]any{"type": "string"},
		})
		responses["400"] = map[string]any{"description": "Invalid limit settings (for example MaxCostUSD > 0 on an unpriced OpenAI-compatible endpoint)"}
	case "POST /api/v1/llm/ask":
		responses["429"] = map[string]any{"description": "LLM budget ceiling or upstream gateway quota limit reached"}
	case "POST /api/v1/working-memory/refresh":
		responses["429"] = map[string]any{"description": "LLM budget ceiling or upstream gateway quota limit reached"}
	}
}

func lowerMethod(m string) string {
	switch m {
	case "GET":
		return "get"
	case "POST":
		return "post"
	case "PUT":
		return "put"
	case "DELETE":
		return "delete"
	default:
		return "get"
	}
}

const docsHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8"/>
<title>SmashMem API Explorer</title>
<style>
  :root { --bg:#fcfcfd; --surf:#ffffff; --side:#f4f5f7; --sep:#d9d9e0; --ink:#1c2024; --muted:#5a5e66; --acc:#3e63dd; --ok:#1d764e; }
  * { box-sizing:border-box; }
  body { margin:0; font-family:-apple-system,BlinkMacSystemFont,"SF Pro Text",sans-serif; background:var(--bg); color:var(--ink); display:grid; grid-template-columns:360px 1fr; height:100vh; }
  aside { background:var(--side); border-right:1px solid var(--sep); overflow:auto; padding:16px; }
  main { padding:20px 24px; overflow:auto; display:flex; flex-direction:column; gap:14px; }
  h1 { margin:0 0 4px; font-size:16px; }
  .sub { font-size:12px; color:var(--muted); margin-bottom:14px; }
  .ep { padding:8px 10px; border-radius:6px; border:1px solid var(--sep); background:var(--surf); margin-bottom:6px; cursor:pointer; }
  .ep:hover, .ep.active { border-color:var(--acc); background:#edf2fe; }
  .ep-top { display:flex; gap:8px; align-items:center; font-family:ui-monospace,monospace; font-size:12px; }
  .m { font-weight:700; padding:1px 6px; border-radius:4px; font-size:11px; }
  .m.GET { background:#e6f6ed; color:var(--ok); }
  .m.POST { background:#edf2fe; color:var(--acc); }
  .m.PUT { background:#fff4d6; color:#945700; }
  .m.DELETE { background:#ffecec; color:#c6282e; }
  .sum { font-size:12px; color:var(--muted); margin-top:4px; }
  .row { display:flex; gap:8px; align-items:center; }
  input, textarea { width:100%; font-family:ui-monospace,monospace; font-size:12px; padding:8px 10px; border:1px solid var(--sep); border-radius:6px; }
  button { background:var(--acc); color:#fff; border:none; border-radius:6px; padding:8px 14px; font-weight:600; font-size:13px; cursor:pointer; }
  pre { background:var(--surf); border:1px solid var(--sep); border-radius:8px; padding:14px; overflow:auto; font-size:12px; font-family:ui-monospace,monospace; flex:1; }
</style>
</head>
<body>
<aside>
  <h1>SmashMem API Explorer</h1>
  <div class="sub">OpenAPI 3.1 (<a href="/openapi.json" target="_blank">/openapi.json</a>)</div>
  <div id="list"></div>
</aside>
<main>
  <div class="row">
    <strong id="cur-method">GET</strong>
    <input id="cur-path" value="/status"/>
    <button onclick="sendReq()">Send</button>
  </div>
  <textarea id="cur-body" rows="5" placeholder='Optional JSON body for POST/PUT (e.g. {"docs":["mem-1"]})'></textarea>
  <pre id="out">Select an endpoint on the left and click Send.</pre>
</main>
<script>
let endpoints = [];
async function load() {
  const res = await fetch('/openapi.json');
  const spec = await res.json();
  const list = document.getElementById('list');
  for (const [path, methods] of Object.entries(spec.paths)) {
    for (const [m, info] of Object.entries(methods)) {
      const M = m.toUpperCase();
      const el = document.createElement('div');
      el.className = 'ep';
      el.innerHTML = '<div class="ep-top"><span class="m '+M+'">'+M+'</span><span>'+path+'</span></div><div class="sum">'+(info.summary||'')+'</div>';
      el.onclick = () => {
        document.querySelectorAll('.ep').forEach(x=>x.classList.remove('active'));
        el.classList.add('active');
        document.getElementById('cur-method').textContent = M;
        document.getElementById('cur-path').value = path;
      };
      list.appendChild(el);
    }
  }
}
async function sendReq() {
  const method = document.getElementById('cur-method').textContent;
  const path = document.getElementById('cur-path').value;
  const body = document.getElementById('cur-body').value.trim();
  const opts = { method, headers: {} };
  if (body && method !== 'GET' && method !== 'DELETE') {
    opts.headers['Content-Type'] = 'application/json';
    opts.body = body;
  }
  const t0 = performance.now();
  const r = await fetch(path, opts);
  const dt = (performance.now() - t0).toFixed(1);
  const txt = await r.text();
  try {
    document.getElementById('out').textContent = '// HTTP ' + r.status + ' (' + dt + ' ms)\n' + JSON.stringify(JSON.parse(txt), null, 2);
  } catch {
    document.getElementById('out').textContent = '// HTTP ' + r.status + ' (' + dt + ' ms)\n' + txt;
  }
}
load();
</script>
</body>
</html>`
