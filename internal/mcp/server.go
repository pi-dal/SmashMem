package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/buildsense-ai/pledge-mem/core/guard"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
)

const ProtocolVersion = "2024-11-05"

// Profile controls which MCP tool surface tools/list advertises to agents.
type Profile string

const (
	// ProfileLite (default) advertises only 4 orthogonal, compact tools (~400 tokens)
	// with zero hooks and zero startup context injection.
	ProfileLite Profile = "lite"
	// ProfileFull advertises all debug, admin, overlay, and low-level SMASH tools.
	ProfileFull Profile = "full"
)

func normalizeProfile(p Profile) Profile {
	if strings.EqualFold(strings.TrimSpace(string(p)), string(ProfileFull)) {
		return ProfileFull
	}
	return ProfileLite
}

// Server exposes SmashMem over MCP JSON-RPC 2.0 (both stdio and Streamable HTTP).
type Server struct {
	store      *store.Store
	importers  *importers.Manager
	llm        *llm.Service
	profile    Profile
	agentMu    sync.RWMutex
	stdioAgent string
}

func (s *Server) setDefaultAgent(name string) {
	s.agentMu.Lock()
	s.stdioAgent = name
	s.agentMu.Unlock()
}

func (s *Server) defaultAgent() string {
	s.agentMu.RLock()
	defer s.agentMu.RUnlock()
	return s.stdioAgent
}

type callerContextKey struct{}

type callerMeta struct {
	Agent     string
	Transport string
	SessionID string
	ThreadID  string
}

func withCallerMeta(ctx context.Context, m callerMeta) context.Context {
	return context.WithValue(ctx, callerContextKey{}, m)
}

func callerFromContext(ctx context.Context, fallbackAgent string) callerMeta {
	if m, ok := ctx.Value(callerContextKey{}).(callerMeta); ok {
		if m.Agent == "" {
			m.Agent = fallbackAgent
		}
		if m.Transport == "" {
			m.Transport = "mcp"
		}
		return m
	}
	return callerMeta{Agent: fallbackAgent, Transport: "mcp"}
}

// New returns an MCP Server defaulting to ProfileLite (4 compact agent tools).
func New(s *store.Store, imp *importers.Manager, l *llm.Service) *Server {
	return NewWithProfile(s, imp, l, ProfileLite)
}

// NewWithProfile returns an MCP Server configured for ProfileLite or ProfileFull.
func NewWithProfile(s *store.Store, imp *importers.Manager, l *llm.Service, profile Profile) *Server {
	return &Server{store: s, importers: imp, llm: l, profile: normalizeProfile(profile)}
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string    `json:"jsonrpc"`
	ID      any       `json:"id,omitempty"`
	Result  any       `json:"result,omitempty"`
	Error   *rpcError `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// ServeStdio reads newline-delimited JSON-RPC requests from r and writes responses to w.
func (s *Server) ServeStdio(ctx context.Context, r io.Reader, w io.Writer) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
	enc := json.NewEncoder(w)
	for sc.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			_ = enc.Encode(rpcResponse{JSONRPC: "2.0", Error: &rpcError{Code: -32700, Message: "parse error"}})
			continue
		}
		resp, send := s.dispatch(ctx, req, s.profile)
		if send {
			if err := enc.Encode(resp); err != nil {
				return err
			}
		}
	}
	return sc.Err()
}

// HandleHTTP serves Streamable HTTP MCP JSON-RPC requests at POST /mcp (lite default)
// and POST /mcp/full or POST /mcp?profile=full (full debug catalog).
func (s *Server) HandleHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required for MCP JSON-RPC", http.StatusMethodNotAllowed)
		return
	}
	var req rpcRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4*1024*1024)).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(rpcResponse{JSONRPC: "2.0", Error: &rpcError{Code: -32700, Message: err.Error()}})
		return
	}
	prof := s.requestProfile(r)
	agent := strings.TrimSpace(r.Header.Get("X-SmashMem-Agent"))
	if agent == "" {
		agent = strings.TrimSpace(r.Header.Get("User-Agent"))
	}
	transport := strings.TrimSpace(r.Header.Get("X-SmashMem-Transport"))
	if transport == "" {
		transport = "mcp"
	}
	ctx := withCallerMeta(r.Context(), callerMeta{
		Agent:     agent,
		Transport: transport,
		SessionID: strings.TrimSpace(r.Header.Get("X-SmashMem-Session")),
		ThreadID:  strings.TrimSpace(r.Header.Get("X-SmashMem-Thread")),
	})
	resp, send := s.dispatch(ctx, req, prof)
	if !send {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) requestProfile(r *http.Request) Profile {
	if strings.HasSuffix(strings.TrimRight(r.URL.Path, "/"), "/full") {
		return ProfileFull
	}
	if q := strings.TrimSpace(r.URL.Query().Get("profile")); q != "" {
		return normalizeProfile(Profile(q))
	}
	if h := strings.TrimSpace(r.Header.Get("X-SmashMem-Profile")); h != "" {
		return normalizeProfile(Profile(h))
	}
	return s.profile
}

func (s *Server) dispatch(ctx context.Context, req rpcRequest, prof Profile) (rpcResponse, bool) {
	start := time.Now()
	switch req.Method {
	case "initialize":
		var initParams struct {
			ClientInfo struct {
				Name string `json:"name"`
			} `json:"clientInfo"`
		}
		if len(req.Params) > 0 && json.Unmarshal(req.Params, &initParams) == nil && strings.TrimSpace(initParams.ClientInfo.Name) != "" {
			s.setDefaultAgent(store.NormalizeAgentID(initParams.ClientInfo.Name))
		}
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": ProtocolVersion,
				"capabilities": map[string]any{
					"tools": map[string]any{"listChanged": false},
				},
				"serverInfo": map[string]any{
					"name":    "smashmem",
					"version": "0.1.24",
				},
			},
		}, true
	case "notifications/initialized":
		return rpcResponse{}, false
	case "ping":
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}, true
	case "tools/list":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": s.toolSchemasFor(prof)},
		}, true
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32602, Message: err.Error()}}, true
		}
		out, err := s.callTool(ctx, params.Name, params.Arguments)
		status := 200
		if err != nil {
			status = 500
		}
		durMs := float64(time.Since(start).Microseconds()) / 1000.0
		s.store.RecordAudit(ctx, store.APIAuditEntry{
			Transport:  "mcp",
			Method:     "CALL",
			Path:       "mcp://" + params.Name,
			StatusCode: status,
			DurationMs: durMs,
		})
		if err != nil {
			s.recordToolHit(ctx, params.Name, params.Arguments, "", durMs, err)
			return rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result: map[string]any{
					"isError": true,
					"content": []map[string]any{{"type": "text", "text": err.Error()}},
				},
			}, true
		}
		textOut, isPlain := out.(string)
		if !isPlain {
			raw, _ := json.MarshalIndent(out, "", "  ")
			textOut = string(raw)
		}
		s.recordToolHit(ctx, params.Name, params.Arguments, textOut, durMs, nil)
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"content": []map[string]any{{"type": "text", "text": textOut}},
			},
		}, true
	default:
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: "method not found: " + req.Method},
		}, true
	}
}

func (s *Server) toolSchemasFor(prof Profile) []map[string]any {
	if normalizeProfile(prof) == ProfileFull {
		return append(s.liteToolSchemas(), s.fullToolSchemas()...)
	}
	return s.liteToolSchemas()
}

func (s *Server) fullToolSchemas() []map[string]any {
	t := func(name, desc string, props map[string]any, req ...string) map[string]any {
		schema := map[string]any{"type": "object", "properties": props}
		if len(req) > 0 {
			schema["required"] = req
		}
		return map[string]any{"name": name, "description": desc, "inputSchema": schema}
	}
	str := func(d string) map[string]any { return map[string]any{"type": "string", "description": d} }
	num := func(d string) map[string]any { return map[string]any{"type": "integer", "description": d} }
	arr := func(d string) map[string]any {
		return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": d}
	}
	bl := func(d string) map[string]any { return map[string]any{"type": "boolean", "description": d} }

	return []map[string]any{
		t("memory_search", "Search SMASH Layer-D memories using zero-embedding GIN FTS with pre-LIMIT Visible_T filtering, or list recent memories.", map[string]any{
			"query": str("Optional FTS query"), "unit_type": str("Filter unit_type"), "label": str("Filter label"), "workspace": str("Optional workspace path filter"), "all_workspaces": bl("Search across all workspaces"), "limit": num("Max results"),
		}),
		t("memory_add", "Save a Layer-D memory anchored to an immutable M0 projection.", map[string]any{
			"title": str("Short title"), "body": str("Memory content"), "unit_type": str("decision|fact|preference|procedure|insight|event|plan|context"),
			"labels": arr("Tags"), "projection_id": str("Optional existing M0 projection ID"), "thread_id": str("Optional thread ID"),
		}, "body"),
		t("memory_get", "Fetch full Layer-D memory details including M0 projections and SMASH links.", map[string]any{"doc": str("Memory doc ID")}, "doc"),
		t("memory_history", "Return full immutable EVOLVES revision chain for a memory document.", map[string]any{"doc": str("Memory doc ID")}, "doc"),
		t("memory_link", "Create a typed SMASH edge (requires/corrects/supplements/supersedes/related) between two Layer-D memories.", map[string]any{
			"src_doc": str("Source memory doc ID"), "kind": str("requires|corrects|supplements|supersedes|related"), "dst_doc": str("Target memory doc ID"),
		}, "src_doc", "kind", "dst_doc"),
		t("memory_compact_supplements", "Compact an oversized active supplements tree into an O(1) frontier entry preserving union M0 provenance.", map[string]any{
			"target_doc": str("Root memory doc ID"), "compacted_doc": str("Optional target compacted doc ID"), "max_supplements": num("Threshold above which compaction triggers"), "max_total_bytes": num("Optional byte threshold"),
		}, "target_doc"),
		t("memory_inline_context", "Select Step-0 inline memories atomically with SelectInlineEntries, optional Delta-Spine compact frontier (<= 3.2 KiB), changepoint re-verification, and conjunctive coverage receipts.", map[string]any{
			"query": str("Optional task/question query"), "byte_budget": num("Inline byte budget (default 16384; 3200 when delta_spine=true)"), "independent_only": bl("Restrict to single-node independent closures"), "delta_spine": bl("Use <= 3.2 KiB Delta-Spine compact Step-0 frontier"),
		}),
		t("memory_feedback", "Record validated recall FeedbackEvent delivery/citation/retention outcomes.", map[string]any{
			"outcome": str("completed|failed|cancelled"), "delivered_docs": arr("Delivered memory doc IDs"), "cited_docs": arr("Cited memory doc IDs"), "retained_docs": arr("Retained memory doc IDs"), "trace_id": str("Optional recall-* trace ID"),
		}, "outcome", "delivered_docs"),
		t("memory_withdraw", "Withdraw a Layer-D memory append-only (preserving full audit history).", map[string]any{"doc": str("Memory doc ID")}, "doc"),
		t("thread_list", "List imported agent sessions (pi, codex, claude, agy, atif) stored in M0 + E.", map[string]any{
			"source_kind": str("pi|codex|claude|agy|atif"), "query": str("Keyword filter"), "limit": num("Max threads"),
		}),
		t("thread_show", "Fetch thread metadata and ordered Layer-E execution hypergraph artifacts.", map[string]any{"thread_id": str("Thread ID")}, "thread_id"),
		t("thread_rewound_contrasts", "Extract $0 deterministic Vis(m) contrasts from rewound/abandoned session branches.", map[string]any{
			"thread_id": str("Thread ID or session ID"),
		}, "thread_id"),
		t("m0_search_paged", "Pre-LIMIT gated cursor-paged M0 FTS or timeline scan with excerpt vs verbatim disclosure receipt.", map[string]any{
			"query": str("Optional FTS query; omit for timeline scan"), "from_seq": num("Minimum M0 sequence number"), "to_seq": num("Maximum M0 sequence number"),
			"limit": num("Page size limit"), "cursor": str("Opaque HMAC page cursor from previous receipt"),
			"include_meta": bl("Include control-plane is_meta projections"), "include_inactive": bl("Include inactive rewound-branch projections"),
			"exclude_source_id": str("Exclude a live self-session source ID"), "disclosure_mode": str("excerpt|verbatim"), "excerpt_bytes": num("Excerpt byte cap (default 320)"),
		}),
		t("import_sessions", "Run incremental session import across pi, codex, claude, agy, atif.", map[string]any{
			"source": str("all|pi|codex|claude|agy|atif"), "limit": num("Max sessions per source"),
		}),
		t("read_working_memory", "Read today's (or specified day's) Working Memory briefing.", map[string]any{"day_key": str("YYYY-MM-DD")}),
		t("update_working_memory", "Write or refresh Working Memory briefing.", map[string]any{"day_key": str("YYYY-MM-DD"), "content": str("Markdown content; omit with refresh=true to synthesize"), "refresh": bl("Synthesize via Hybrid LLM / deterministic brief")}),
		t("graph_three_layer", "Query SmashMem's unified Three-Layer Extensible Graph (M0 / E / D + active Overlays).", map[string]any{
			"focus": str("Prioritize a node ID, e.g. D:mem-1"), "query": str("Optional filter"), "include_d": bl("Include Layer D"), "include_e": bl("Include Layer E"), "include_m0": bl("Include Layer M0"), "limit_per_layer": num("Node cap per layer"),
		}),
		t("graph_closure", "Compute SMASH all-or-nothing dependency closure Cl_T(S) and fail-closed withheld reasons.", map[string]any{
			"docs": arr("Seed memory doc IDs or anchors"),
		}, "docs"),
		t("query_closure_sql", "Run read-only least-privilege SQL over v_active_d and v_visible_m0 (REPEATABLE READ READ ONLY).", map[string]any{
			"sql": str("Single read-only SELECT query over v_active_d and v_visible_m0"),
		}, "sql"),
		t("backtrace_hierarchical", "Cross-compaction and cross-subagent fail-closed E-layer backtrace.", map[string]any{
			"session_id": str("Root session ID"), "output_artifact_id": str("Target output artifact ID"),
			"query_entities": arr("Optional entity filter"), "byte_budget": num("Byte budget (default 24576)"), "max_delegation_depth": num("Maximum subagent delegation depth (default 4)"),
		}, "session_id", "output_artifact_id"),
		t("graph_analyze", "Run a registered Three-Layer Graph analyzer (backtrace, blast_radius, drift_audit, rewound_contrasts).", map[string]any{
			"analyzer": str("backtrace|blast_radius|drift_audit|rewound_contrasts"), "node_id": str("Prefixed node ID e.g. D:mem-1 or M0:src-1"),
		}, "analyzer"),
		t("graph_overlay_upsert", "Register or add a node to an extensible Graph Overlay without mutating immutable M0/E/D tables.", map[string]any{
			"overlay_id": str("Overlay namespace"), "node_id": str("Node ID"), "label": str("Display label"), "anchor_layer": str("D|E|M0"), "anchor_id": str("Anchored core ID"),
		}, "overlay_id"),
		t("graph_edge_type_register", "Register a custom edge type in SmashMem's extensible edge vocabulary.", map[string]any{
			"name": str("Edge type name"), "description": str("Description"), "color": str("Hex color"), "propagates_closure": bl("Whether closure follows this edge"),
		}, "name"),
		t("guard_check", "Run SMASH deterministic tool-boundary write guard (pledge-guard) against live Layer-D memory state.", map[string]any{
			"tool": str("Write tool name"), "args": map[string]any{"type": "object", "description": "Tool arguments"}, "ident_args": arr("Identifier argument keys"),
		}, "tool"),
		t("stats", "Return SmashMem counts across M0, E, D, overlays, threads, and pending proposals.", map[string]any{}),
	}
}

func (s *Server) callTool(ctx context.Context, name string, raw json.RawMessage) (any, error) {
	switch name {
	case "smash_recall":
		return s.callSmashRecall(ctx, raw)
	case "smash_raw":
		return s.callSmashRaw(ctx, raw)
	case "smash_trace":
		return s.callSmashTrace(ctx, raw)
	case "smash_remember":
		return s.callSmashRemember(ctx, raw)
	case "stats":
		return s.store.Stats(ctx)
	case "memory_search":
		var a struct {
			Query         string `json:"query"`
			UnitType      string `json:"unit_type"`
			Label         string `json:"label"`
			Workspace     string `json:"workspace"`
			AllWorkspaces bool   `json:"all_workspaces"`
			Limit         int    `json:"limit"`
		}
		_ = json.Unmarshal(raw, &a)
		return s.store.ListMemoriesWithOpts(ctx, store.ListMemoriesOptions{
			Query:         a.Query,
			UnitType:      a.UnitType,
			Label:         a.Label,
			Workspace:     a.Workspace,
			AllWorkspaces: a.AllWorkspaces,
			Limit:         a.Limit,
		})
	case "memory_add":
		var in store.AddMemoryInput
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		if in.Origin == "" {
			in.Origin = "mcp"
		}
		return s.store.AddMemory(ctx, in)
	case "memory_get":
		var a struct {
			Doc string `json:"doc"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		return s.store.GetMemory(ctx, a.Doc, 0, "e1")
	case "memory_history":
		var a struct {
			Doc string `json:"doc"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		return s.store.MemoryHistory(ctx, a.Doc)
	case "memory_link":
		var a struct {
			SrcDoc string `json:"src_doc"`
			Kind   string `json:"kind"`
			DstDoc string `json:"dst_doc"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		return s.store.LinkMemories(ctx, a.SrcDoc, a.Kind, a.DstDoc)
	case "memory_compact_supplements":
		var in store.CompactSupplementsInput
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		return s.store.CompactSupplements(ctx, in)
	case "memory_inline_context":
		var in store.InlineContextRequest
		_ = json.Unmarshal(raw, &in)
		return s.store.SelectInlineContext(ctx, in)
	case "memory_feedback":
		var in store.MemoryFeedbackInput
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		return s.store.RecordMemoryFeedback(ctx, in)
	case "memory_withdraw":
		var a struct {
			Doc string `json:"doc"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		rev, err := s.store.WithdrawMemory(ctx, a.Doc)
		return map[string]any{"doc": a.Doc, "withdrawn_revision": rev}, err
	case "thread_list":
		var a struct {
			SourceKind string `json:"source_kind"`
			Query      string `json:"query"`
			Limit      int    `json:"limit"`
		}
		_ = json.Unmarshal(raw, &a)
		return s.store.ListThreads(ctx, a.SourceKind, a.Query, a.Limit)
	case "thread_show":
		var a struct {
			ThreadID string `json:"thread_id"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		t, arts, err := s.store.GetThread(ctx, a.ThreadID)
		return map[string]any{"thread": t, "artifacts": arts}, err
	case "thread_rewound_contrasts":
		var a struct {
			ThreadID string `json:"thread_id"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		items, err := s.store.ThreadRewoundContrasts(ctx, a.ThreadID)
		if err != nil {
			return nil, err
		}
		if items == nil {
			items = []store.RewoundContrastItem{}
		}
		return map[string]any{"thread_id": a.ThreadID, "contrasts": items}, nil
	case "m0_search_paged":
		var req store.M0SearchRequest
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &req); err != nil {
				return nil, err
			}
		}
		return s.store.SearchM0Paged(ctx, req)
	case "import_sessions":
		var a struct {
			Source string `json:"source"`
			Limit  int    `json:"limit"`
		}
		_ = json.Unmarshal(raw, &a)
		if a.Source == "" {
			a.Source = "all"
		}
		if a.Limit <= 0 {
			a.Limit = 25
		}
		return s.importers.Import(ctx, a.Source, a.Limit)
	case "read_working_memory":
		var a struct {
			DayKey string `json:"day_key"`
		}
		_ = json.Unmarshal(raw, &a)
		return s.store.GetWorkingMemory(ctx, a.DayKey)
	case "update_working_memory":
		var a struct {
			DayKey  string `json:"day_key"`
			Content string `json:"content"`
			Refresh bool   `json:"refresh"`
		}
		_ = json.Unmarshal(raw, &a)
		if a.Refresh || a.Content == "" {
			return s.llm.RefreshWorkingMemory(ctx, a.DayKey)
		}
		return s.store.PutWorkingMemory(ctx, a.DayKey, a.Content, "mcp")
	case "graph_three_layer":
		opt := store.DefaultGraphOptions()
		var a struct {
			Query         string `json:"query"`
			Focus         string `json:"focus"`
			IncludeD      *bool  `json:"include_d"`
			IncludeE      *bool  `json:"include_e"`
			IncludeM0     *bool  `json:"include_m0"`
			LimitPerLayer int    `json:"limit_per_layer"`
		}
		_ = json.Unmarshal(raw, &a)
		opt.Query = a.Query
		opt.Focus = a.Focus
		if a.IncludeD != nil {
			opt.IncludeD = *a.IncludeD
		}
		if a.IncludeE != nil {
			opt.IncludeE = *a.IncludeE
		}
		if a.IncludeM0 != nil {
			opt.IncludeM0 = *a.IncludeM0
		}
		if a.LimitPerLayer > 0 {
			opt.LimitPerLayer = a.LimitPerLayer
		}
		return s.store.BuildThreeLayerGraph(ctx, opt)
	case "graph_closure":
		var a struct {
			Docs []string `json:"docs"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		return s.store.ReadDelivery(ctx, a.Docs)
	case "query_closure_sql":
		var req store.ClosureSQLRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		return s.store.QueryClosureSQL(ctx, req.SQL)
	case "backtrace_hierarchical":
		var req store.BacktraceRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		return s.store.BacktraceSession(ctx, req)
	case "graph_analyze":
		var a struct {
			Analyzer string `json:"analyzer"`
			NodeID   string `json:"node_id"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		return s.store.RunAnalyzer(ctx, a.Analyzer, store.AnalysisRequest{NodeID: a.NodeID})
	case "graph_overlay_upsert":
		var a struct {
			OverlayID   string `json:"overlay_id"`
			Name        string `json:"name"`
			NodeID      string `json:"node_id"`
			Label       string `json:"label"`
			AnchorLayer string `json:"anchor_layer"`
			AnchorID    string `json:"anchor_id"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		ov, err := s.store.UpsertOverlay(ctx, store.OverlayDef{OverlayID: a.OverlayID, Name: a.Name, Enabled: true})
		if err != nil {
			return nil, err
		}
		if a.NodeID != "" {
			if err := s.store.UpsertOverlayNode(ctx, store.OverlayNode{
				OverlayID: a.OverlayID, NodeID: a.NodeID, Label: a.Label, AnchorLayer: a.AnchorLayer, AnchorID: a.AnchorID,
			}); err != nil {
				return nil, err
			}
		}
		return ov, nil
	case "graph_edge_type_register":
		var e store.EdgeTypeDef
		if err := json.Unmarshal(raw, &e); err != nil {
			return nil, err
		}
		return s.store.UpsertEdgeType(ctx, e)
	case "guard_check":
		var a struct {
			Tool      string         `json:"tool"`
			Args      map[string]any `json:"args"`
			IdentArgs []string       `json:"ident_args"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		return s.store.EvaluateWriteGuard(ctx, store.GuardCheckRequest{
			Tools:     map[string]guard.Mode{a.Tool: guard.Write},
			IdentArgs: a.IdentArgs,
			Calls:     []guard.Call{{Tool: a.Tool, Args: a.Args}},
		})
	default:
		return nil, fmt.Errorf("unknown tool %q", name)
	}
}
