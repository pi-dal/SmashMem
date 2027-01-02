package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/jackc/pgx/v5"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/mcp"
	"github.com/pi-dal/smashmem/internal/store"
	"github.com/pi-dal/smashmem/internal/syncer"
)

// Server serves SmashMem's REST API, OpenAPI 3.1 spec, /docs Explorer, and Streamable HTTP MCP.
type Server struct {
	cfgMu     sync.RWMutex
	cfg       config.Config
	store     *store.Store
	importers *importers.Manager
	llm       *llm.Service
	syncer    *syncer.Service
	mcp       *mcp.Server
	pgVersion string
	mux       *http.ServeMux
}

func (s *Server) getCfg() config.Config {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.cfg
}

func sanitizeConfigForClient(cfg config.Config) config.Config {
	safe := cfg
	if safe.LLM.APIKey != "" || safe.LLM.MagpieAPIKey != "" {
		safe.LLM.APIKey = "********"
	}
	safe.LLM.MagpieAPIKey = ""
	if safe.Sync.RemoteToken != "" {
		safe.Sync.RemoteToken = "********"
	}
	return safe
}

func New(cfg config.Config, s *store.Store, imp *importers.Manager, l *llm.Service, pgVersion string) *Server {
	srv := &Server{
		cfg:       cfg,
		store:     s,
		importers: imp,
		llm:       l,
		syncer:    syncer.New(s, cfg.Sync),
		mcp:       mcp.New(s, imp, l),
		pgVersion: pgVersion,
		mux:       http.NewServeMux(),
	}
	srv.routes()
	return srv
}

// SetSyncer attaches a shared background syncer.Service managed by daemon.Instance.
func (s *Server) SetSyncer(svc *syncer.Service) {
	if svc != nil {
		s.syncer = svc
	}
}

func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-SmashMem-Agent, X-SmashMem-Transport, X-SmashMem-Session, X-SmashMem-Thread, X-SmashMem-Workspace, X-SmashMem-Profile")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: 200}
		s.mux.ServeHTTP(rec, r)
		// Avoid self-auditing the audit/activity polling endpoints themselves.
		if r.URL.Path != "/api/v1/audit/requests" && r.URL.Path != "/api/v1/activity/hits" && r.URL.Path != "/health" {
			s.store.RecordAudit(context.Background(), store.APIAuditEntry{
				Transport:  "http",
				Method:     r.Method,
				Path:       r.URL.Path,
				StatusCode: rec.status,
				DurationMs: float64(time.Since(start).Microseconds()) / 1000.0,
			})
		}
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// maybeRecordRESTHit records an AgentHit for CLI, extension (e.g. pi-smashmem), or
// external HTTP callers that attach X-SmashMem-Transport or X-SmashMem-Agent.
// Unattributed SmashMem Desktop UI and Magpie status polling requests are ignored.
func (s *Server) maybeRecordRESTHit(r *http.Request, start time.Time, in store.AgentHitInput) {
	tr := strings.TrimSpace(r.Header.Get("X-SmashMem-Transport"))
	ag := strings.TrimSpace(r.Header.Get("X-SmashMem-Agent"))
	if tr == "" && ag == "" {
		return
	}
	if in.Agent == "" {
		if ag != "" {
			in.Agent = ag
		} else {
			in.Agent = tr
		}
	}
	if in.Transport == "" {
		if tr != "" {
			in.Transport = tr
		} else {
			in.Transport = "http"
		}
	}
	if in.Workspace == "" {
		in.Workspace = strings.TrimSpace(r.Header.Get("X-SmashMem-Workspace"))
	}
	if in.SessionID == "" {
		in.SessionID = strings.TrimSpace(r.Header.Get("X-SmashMem-Session"))
	}
	if in.ThreadID == "" {
		in.ThreadID = strings.TrimSpace(r.Header.Get("X-SmashMem-Thread"))
	}
	in.DurationMs = float64(time.Since(start).Microseconds()) / 1000.0
	_, _ = s.store.RecordAgentHit(r.Context(), in)
}

func (s *Server) routes() {
	// System & Inspectable API
	s.mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		pingCtx, cancel := context.WithTimeout(r.Context(), 1500*time.Millisecond)
		defer cancel()
		if s.store != nil {
			if err := s.store.Ping(pingCtx); err != nil {
				writeJSON(w, 503, map[string]any{
					"status":  "degraded",
					"service": "smashmemd",
					"version": "0.1.32",
					"scope":   s.store.Scope(),
					"db_ok":   false,
					"error":   err.Error(),
				})
				return
			}
		}
		scope := s.getCfg().Scope
		if s.store != nil {
			scope = s.store.Scope()
		}
		watching := false
		if s.importers != nil {
			watching = s.importers.IsWatching()
		}
		writeJSON(w, 200, map[string]any{
			"status":           "ok",
			"service":          "smashmemd",
			"version":          "0.1.32",
			"scope":            scope,
			"postgres_version": s.pgVersion,
			"watching":         watching,
			"db_ok":            true,
		})
	})
	s.mux.HandleFunc("GET /status", s.handleStatus)
	s.mux.HandleFunc("GET /openapi.json", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, OpenAPISpec(s.getCfg().APIBaseURL()))
	})
	s.mux.HandleFunc("GET /docs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, docsHTML)
	})
	s.mux.HandleFunc("GET /api/v1/endpoints", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"endpoints": RegisteredEndpoints()})
	})
	s.mux.HandleFunc("GET /api/v1/stats", func(w http.ResponseWriter, r *http.Request) {
		var (
			st  store.Stats
			err error
		)
		if r.URL.Query().Get("refresh") == "1" {
			st, err = s.store.StatsFresh(r.Context())
		} else {
			st, err = s.store.Stats(r.Context())
		}
		if err != nil {
			writeErr(w, 500, err)
			return
		}
		writeJSON(w, 200, st)
	})
	s.mux.HandleFunc("GET /api/v1/audit/requests", func(w http.ResponseWriter, r *http.Request) {
		lim := queryInt(r, "limit", 60)
		items, err := s.store.ListAudit(r.Context(), lim)
		if err != nil {
			writeErr(w, 500, err)
			return
		}
		writeJSON(w, 200, map[string]any{"requests": items})
	})
	s.mux.HandleFunc("GET /api/v1/activity/hits", s.handleListAgentHits)
	s.mux.HandleFunc("POST /api/v1/activity/hits", s.handleRecordAgentHit)
	s.mux.HandleFunc("GET /api/v1/config", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, sanitizeConfigForClient(s.getCfg()))
	})
	s.mux.HandleFunc("PUT /api/v1/config", s.handleUpdateConfig)
	s.mux.HandleFunc("PUT /api/v1/config/llm", s.handleUpdateLLMConfig)
	s.mux.HandleFunc("PUT /api/v1/config/llm/limits", s.handleUpdateLLMLimits)
	s.mux.HandleFunc("PUT /api/v1/config/sync", s.handleUpdateSyncConfig)

	// Cross-Device Memory Sync (Folder/iCloud + Remote Peer HTTP)
	s.mux.HandleFunc("GET /api/v1/sync/status", s.handleSyncStatus)
	s.mux.HandleFunc("POST /api/v1/sync/now", s.handleSyncNow)
	s.mux.HandleFunc("GET /api/v1/sync/bundle", s.handleSyncExportBundle)
	s.mux.HandleFunc("POST /api/v1/sync/bundle", s.handleSyncImportBundle)

	// Memories (Layer D)
	s.mux.HandleFunc("GET /api/v1/memories", s.handleListMemories)
	s.mux.HandleFunc("POST /api/v1/memories", s.handleAddMemory)
	s.mux.HandleFunc("POST /api/v1/memories/inline-context", s.handleSelectInlineContext)
	s.mux.HandleFunc("POST /api/v1/feedback", s.handleRecordFeedback)
	s.mux.HandleFunc("GET /api/v1/memories/{doc}", s.handleGetMemory)
	s.mux.HandleFunc("GET /api/v1/memories/{doc}/history", s.handleMemoryHistory)
	s.mux.HandleFunc("POST /api/v1/memories/{doc}/links", s.handleLinkMemory)
	s.mux.HandleFunc("POST /api/v1/memories/{doc}/compact-supplements", s.handleCompactSupplements)
	s.mux.HandleFunc("DELETE /api/v1/memories/{doc}", s.handleWithdrawMemory)

	// Threads & Session Importers (M0 + E)
	s.mux.HandleFunc("GET /api/v1/threads", s.handleListThreads)
	s.mux.HandleFunc("POST /api/v1/threads/capture", s.handleCaptureThread)
	s.mux.HandleFunc("GET /api/v1/threads/{id}", s.handleGetThread)
	s.mux.HandleFunc("GET /api/v1/threads/{id}/activity", s.handleGetThreadActivity)
	s.mux.HandleFunc("GET /api/v1/threads/{id}/steps", s.handleGetThreadSteps)
	s.mux.HandleFunc("GET /api/v1/threads/{id}/steps/{step_id}", s.handleGetThreadStepDetail)
	s.mux.HandleFunc("GET /api/v1/threads/{id}/contrasts", s.handleThreadContrasts)
	s.mux.HandleFunc("POST /api/v1/m0/search", s.handleSearchM0Paged)
	s.mux.HandleFunc("POST /api/v1/import", s.handleImport)
	s.mux.HandleFunc("GET /api/v1/adapters", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"adapters": s.store.ListAdapterInfo(), "watching": s.importers.IsWatching()})
	})

	// Three-Layer Extensible Graph
	s.mux.HandleFunc("GET /api/v1/graph/layers", s.handleThreeLayerGraph)
	s.mux.HandleFunc("GET /api/v1/graph/sessions", s.handleSessionDirectoryGraph)
	s.mux.HandleFunc("GET /api/v1/graph/react", s.handleReActGraph)
	s.mux.HandleFunc("POST /api/v1/graph/closure", s.handleClosure)
	s.mux.HandleFunc("POST /api/v1/graph/closure-sql", s.handleClosureSQL)
	s.mux.HandleFunc("POST /api/v1/graph/backtrace", s.handleBacktraceSession)
	s.mux.HandleFunc("GET /api/v1/graph/overlays", func(w http.ResponseWriter, r *http.Request) {
		ovs, err := s.store.ListOverlays(r.Context())
		if err != nil {
			writeErr(w, 500, err)
			return
		}
		writeJSON(w, 200, map[string]any{"overlays": ovs})
	})
	s.mux.HandleFunc("POST /api/v1/graph/overlays", s.handleUpsertOverlay)
	s.mux.HandleFunc("POST /api/v1/graph/overlays/{overlay_id}/nodes", s.handleUpsertOverlayNode)
	s.mux.HandleFunc("GET /api/v1/graph/edge-types", func(w http.ResponseWriter, r *http.Request) {
		ets, err := s.store.ListEdgeTypes(r.Context())
		if err != nil {
			writeErr(w, 500, err)
			return
		}
		writeJSON(w, 200, map[string]any{"edge_types": ets})
	})
	s.mux.HandleFunc("POST /api/v1/graph/edge-types", s.handleUpsertEdgeType)
	s.mux.HandleFunc("POST /api/v1/graph/ext-links", s.handleAddExtLink)
	s.mux.HandleFunc("GET /api/v1/graph/analyzers", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"analyzers": s.store.ListAnalyzers()})
	})
	s.mux.HandleFunc("POST /api/v1/graph/analyzers/{name}/run", s.handleRunAnalyzer)

	// Write Guard (pledge-guard)
	s.mux.HandleFunc("POST /api/v1/guard/check", s.handleGuardCheck)

	// Working Memory
	s.mux.HandleFunc("GET /api/v1/working-memory", s.handleGetWM)
	s.mux.HandleFunc("PUT /api/v1/working-memory", s.handlePutWM)
	s.mux.HandleFunc("POST /api/v1/working-memory/refresh", s.handleRefreshWM)

	// Hybrid LLM Jobs & Proposals
	s.mux.HandleFunc("GET /api/v1/jobs", func(w http.ResponseWriter, r *http.Request) {
		jobs, err := s.store.ListJobs(r.Context(), queryInt(r, "limit", 30))
		if err != nil {
			writeErr(w, 500, err)
			return
		}
		writeJSON(w, 200, map[string]any{"jobs": jobs})
	})
	s.mux.HandleFunc("GET /api/v1/proposals", func(w http.ResponseWriter, r *http.Request) {
		props, err := s.store.ListProposals(r.Context(), r.URL.Query().Get("status"), queryInt(r, "limit", 50))
		if err != nil {
			writeErr(w, 500, err)
			return
		}
		writeJSON(w, 200, map[string]any{"proposals": props})
	})
	s.mux.HandleFunc("POST /api/v1/proposals/{id}/resolve", s.handleResolveProposal)
	s.mux.HandleFunc("POST /api/v1/llm/ask", s.handleAsk)
	s.mux.HandleFunc("POST /api/v1/llm/distill/{thread_id}", s.handleDistillThread)
	s.mux.HandleFunc("POST /api/v1/llm/suggest-links/{doc}", s.handleSuggestLinks)
	s.mux.HandleFunc("GET /api/v1/llm/magpie", s.handleMagpieStatus)
	s.mux.HandleFunc("POST /api/v1/llm/magpie/connect", s.handleMagpieConnect)
	s.mux.HandleFunc("GET /api/v1/llm/usage", s.handleLLMUsage)
	s.mux.HandleFunc("POST /api/v1/llm/test", s.handleLLMTest)

	// Streamable HTTP MCP (Lite 4-tool default at /mcp; Full debug catalog at /mcp/full)
	s.mux.HandleFunc("POST /mcp", s.mcp.HandleHTTP)
	s.mux.HandleFunc("POST /mcp/full", s.mcp.HandleHTTP)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	var (
		st  store.Stats
		err error
	)
	if r.URL.Query().Get("refresh") == "1" {
		st, err = s.store.StatsFresh(r.Context())
	} else {
		st, err = s.store.Stats(r.Context())
	}
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	curCfg := s.getCfg()
	baseURL := curCfg.APIBaseURL()
	writeJSON(w, 200, map[string]any{
		"status":            "ok",
		"service":           "smashmemd",
		"version":           "0.1.32",
		"api_url":           baseURL,
		"docs_url":          baseURL + "/docs",
		"openapi_url":       baseURL + "/openapi.json",
		"mcp_http_url":      baseURL + "/mcp",
		"mcp_full_http_url": baseURL + "/mcp/full",
		"postgres_version":  s.pgVersion,
		"watching":          s.importers.IsWatching(),
		"llm":               s.llm.Status(),
		"sync":              s.syncer.Status(),
		"adapters":          s.store.ListAdapterInfo(),
		"analyzers":         s.store.ListAnalyzers(),
		"stats":             st,
	})
}

func resolveUpdatedAPIKey(inKey string, targetIsMagpie bool, prev config.LLMConfig) string {
	if inKey != "********" {
		return inKey
	}
	prevKey := strings.TrimSpace(prev.APIKey)
	if targetIsMagpie {
		return prevKey
	}
	if prevKey == "magpie" || strings.HasPrefix(prevKey, "sk-magpie-key-") {
		return ""
	}
	return prevKey
}

func (s *Server) handleUpdateConfig(w http.ResponseWriter, r *http.Request) {
	var in config.Config
	if err := decodeJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()

	if in.HomeDir == "" {
		in.HomeDir = s.cfg.HomeDir
	}
	if in.APIAddr == "" {
		in.APIAddr = s.cfg.APIAddr
	}
	if in.PGPort <= 0 {
		in.PGPort = s.cfg.PGPort
	}
	if in.Scope == "" {
		in.Scope = s.cfg.Scope
	}
	targetIsMP := strings.EqualFold(in.LLM.Provider, "magpie") || strings.Contains(in.LLM.BaseURL, ":3425")
	in.LLM.APIKey = resolveUpdatedAPIKey(in.LLM.APIKey, targetIsMP, s.cfg.LLM)
	if in.LLM.MagpieKeyID == "" {
		in.LLM.MagpieKeyID = s.cfg.LLM.MagpieKeyID
	}
	if in.LLM.MagpieAPIKey == "" {
		in.LLM.MagpieAPIKey = s.cfg.LLM.MagpieAPIKey
	}
	if in.Sync.RemoteToken == "********" {
		in.Sync.RemoteToken = s.cfg.Sync.RemoteToken
	}
	appliedLLM, _, err := s.llm.ApplyConfigWithLimits(r.Context(), in.LLM)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	in.LLM = appliedLLM
	if err := config.Save(in); err != nil {
		writeErr(w, 500, err)
		return
	}
	s.cfg = in
	writeJSON(w, 200, sanitizeConfigForClient(s.cfg))
}

func (s *Server) handleUpdateLLMConfig(w http.ResponseWriter, r *http.Request) {
	var raw map[string]json.RawMessage
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	var in config.LLMConfig
	if err := json.Unmarshal(bodyBytes, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	_ = json.Unmarshal(bodyBytes, &raw)

	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()

	targetIsMP := strings.EqualFold(in.Provider, "magpie") || strings.Contains(in.BaseURL, ":3425")
	in.APIKey = resolveUpdatedAPIKey(in.APIKey, targetIsMP, s.cfg.LLM)
	if _, hasKeyID := raw["magpie_key_id"]; !hasKeyID || in.MagpieKeyID == "" {
		in.MagpieKeyID = s.cfg.LLM.MagpieKeyID
	}
	if _, hasMPKey := raw["magpie_api_key"]; !hasMPKey || in.MagpieAPIKey == "" {
		in.MagpieAPIKey = s.cfg.LLM.MagpieAPIKey
	}
	if _, hasAuto := raw["auto_memory"]; !hasAuto && in.AutoMemory == nil {
		in.AutoMemory = s.cfg.LLM.AutoMemory
	}
	if _, hasCtx := raw["context_window_tokens"]; !hasCtx && in.ContextWindowTokens == 0 {
		in.ContextWindowTokens = s.cfg.LLM.ContextWindowTokens
	}
	// Go encoding/json serializes zero-value LLMLimitsConfig structs even with omitempty;
	// preserve active limits when PUT /api/v1/config/llm is called for provider/offline switching.
	if _, hasLim := raw["limits"]; !hasLim || (in.Limits == (config.LLMLimitsConfig{}) && s.cfg.LLM.Limits.Active()) {
		in.Limits = s.cfg.LLM.Limits
	}

	applied, _, err := s.llm.ApplyConfigWithLimits(r.Context(), in)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	next := s.cfg
	next.LLM = applied
	if err := config.Save(next); err != nil {
		writeErr(w, 500, err)
		return
	}
	s.cfg.LLM = applied
	writeJSON(w, 200, s.llm.Status())
}

func (s *Server) handleUpdateLLMLimits(w http.ResponseWriter, r *http.Request) {
	var in config.LLMLimitsConfig
	if err := decodeJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	s.cfgMu.Lock()
	nextLLM := s.cfg.LLM
	nextLLM.Limits = in.Normalize()
	applied, _, err := s.llm.ApplyConfigWithLimits(r.Context(), nextLLM)
	if err != nil {
		s.cfgMu.Unlock()
		writeErr(w, 400, err)
		return
	}
	next := s.cfg
	next.LLM = applied
	if err := config.Save(next); err != nil {
		s.cfgMu.Unlock()
		writeErr(w, 500, err)
		return
	}
	s.cfg.LLM = applied
	s.cfgMu.Unlock()

	snap, err := s.llm.Usage(r.Context(), "today", true)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, snap)
}

func (s *Server) handleUpdateSyncConfig(w http.ResponseWriter, r *http.Request) {
	var in config.SyncConfig
	if err := decodeJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()

	if in.DeviceID == "" {
		in.DeviceID = s.cfg.Sync.DeviceID
	}
	if in.Mode == "" {
		in.Mode = "folder"
	}
	if in.FolderPath == "" {
		in.FolderPath = config.DefaultICloudSyncDir()
	}
	if in.AutoIntervalSec <= 0 {
		in.AutoIntervalSec = 300
	}
	if in.RemoteToken == "********" {
		in.RemoteToken = s.cfg.Sync.RemoteToken
	}
	s.cfg.Sync = in
	s.syncer.UpdateConfig(in)
	if err := config.Save(s.cfg); err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, s.syncer.Status())
}

func (s *Server) checkSyncAuth(r *http.Request) bool {
	tok := strings.TrimSpace(s.syncer.Config().RemoteToken)
	if tok == "" {
		return true
	}
	return r.Header.Get("Authorization") == "Bearer "+tok
}

func (s *Server) handleSyncStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, s.syncer.Status())
}

func (s *Server) handleSyncNow(w http.ResponseWriter, r *http.Request) {
	rep, err := s.syncer.SyncNow(r.Context())
	if err != nil {
		writeJSON(w, 500, rep)
		return
	}
	writeJSON(w, 200, rep)
}

func (s *Server) handleSyncExportBundle(w http.ResponseWriter, r *http.Request) {
	if !s.checkSyncAuth(r) {
		writeErr(w, 401, http.ErrNoCookie)
		return
	}
	b, err := s.syncer.ExportBundle(r.Context())
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, b)
}

func (s *Server) handleSyncImportBundle(w http.ResponseWriter, r *http.Request) {
	if !s.checkSyncAuth(r) {
		writeErr(w, 401, http.ErrNoCookie)
		return
	}
	defer r.Body.Close()
	b, err := syncer.DecodeBundleReader(io.LimitReader(r.Body, 64*1024*1024), r.Header.Get("Content-Encoding") == "gzip")
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	ms, err := s.syncer.ApplyBundle(r.Context(), b)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, ms)
}

func (s *Server) handleListMemories(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	q := r.URL.Query()
	allWS := strings.EqualFold(q.Get("all_workspaces"), "true") || q.Get("all_workspaces") == "1"
	mems, err := s.store.ListMemoriesWithOpts(r.Context(), store.ListMemoriesOptions{
		Query:         q.Get("q"),
		UnitType:      q.Get("unit_type"),
		Label:         q.Get("label"),
		Workspace:     q.Get("workspace"),
		AllWorkspaces: allWS,
		Limit:         queryInt(r, "limit", 50),
	})
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	outcome := "empty"
	docs := make([]string, 0, min(len(mems), 16))
	payloadBytes := 0
	if len(mems) > 0 {
		outcome = "hit"
		for _, m := range mems {
			payloadBytes += len(m.Title) + len(m.Body) + 32
			if len(docs) < 16 {
				docs = append(docs, m.Doc)
			}
		}
	}
	qSummary := strings.TrimSpace(q.Get("q"))
	if qSummary == "" {
		qSummary = "memories list"
	}
	s.maybeRecordRESTHit(r, start, store.AgentHitInput{
		Action:       "smash_recall",
		Outcome:      outcome,
		Workspace:    q.Get("workspace"),
		Query:        qSummary,
		MatchedDocs:  docs,
		PayloadBytes: payloadBytes,
	})
	writeJSON(w, 200, map[string]any{"memories": mems, "total": len(mems)})
}

func (s *Server) handleAddMemory(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	var in store.AddMemoryInput
	if err := decodeJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	m, err := s.store.AddMemory(r.Context(), in)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	qSummary := strings.TrimSpace(m.Title)
	if qSummary == "" {
		qSummary = m.Body
	}
	s.maybeRecordRESTHit(r, start, store.AgentHitInput{
		Action:       "smash_remember",
		Outcome:      "saved",
		Workspace:    m.Workspace,
		Query:        qSummary,
		MatchedDocs:  []string{m.Doc},
		PayloadBytes: len(m.Title) + len(m.Body),
	})
	writeJSON(w, 201, m)
}

func (s *Server) handleGetMemory(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	doc := r.PathValue("doc")
	m, err := s.store.GetMemory(r.Context(), doc, 0, "e1")
	if err != nil {
		s.maybeRecordRESTHit(r, start, store.AgentHitInput{
			Action:  "smash_recall",
			Outcome: "empty",
			Query:   doc,
		})
		writeErr(w, 404, err)
		return
	}
	s.maybeRecordRESTHit(r, start, store.AgentHitInput{
		Action:       "smash_recall",
		Outcome:      "hit",
		Workspace:    m.Workspace,
		Query:        doc,
		MatchedDocs:  []string{m.Doc},
		PayloadBytes: len(m.Title) + len(m.Body),
	})
	writeJSON(w, 200, m)
}

func (s *Server) handleMemoryHistory(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	doc := r.PathValue("doc")
	hist, err := s.store.MemoryHistory(r.Context(), doc)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	outcome := "empty"
	if len(hist) > 0 {
		outcome = "hit"
	}
	s.maybeRecordRESTHit(r, start, store.AgentHitInput{
		Action:       "smash_trace",
		Outcome:      outcome,
		Query:        "history " + doc,
		MatchedDocs:  []string{doc},
		PayloadBytes: len(hist) * 96,
	})
	writeJSON(w, 200, map[string]any{"doc": doc, "revisions": hist})
}

func (s *Server) handleLinkMemory(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	doc := r.PathValue("doc")
	var in struct {
		Kind   string `json:"kind"`
		DstDoc string `json:"dst_doc"`
	}
	if err := decodeJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	m, err := s.store.LinkMemories(r.Context(), doc, in.Kind, in.DstDoc)
	if err != nil {
		if errors.Is(err, store.ErrMemoryWithdrawn) {
			writeErr(w, 409, err)
			return
		}
		writeErr(w, 400, err)
		return
	}
	s.maybeRecordRESTHit(r, start, store.AgentHitInput{
		Action:       "memory_link",
		Outcome:      "linked",
		Workspace:    m.Workspace,
		Query:        doc + " " + in.Kind + " " + in.DstDoc,
		MatchedDocs:  []string{doc, in.DstDoc},
		PayloadBytes: len(m.Body),
	})
	writeJSON(w, 200, m)
}

func (s *Server) handleWithdrawMemory(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	doc := r.PathValue("doc")
	rev, err := s.store.WithdrawMemory(r.Context(), doc)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	s.maybeRecordRESTHit(r, start, store.AgentHitInput{
		Action:      "memory_withdraw",
		Outcome:     "withdrawn",
		Query:       "withdraw " + doc,
		MatchedDocs: []string{doc},
	})
	writeJSON(w, 200, map[string]any{"doc": doc, "withdrawn_revision": rev})
}

func (s *Server) handleSelectInlineContext(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	var in store.InlineContextRequest
	_ = decodeJSON(r, &in)
	res, err := s.store.SelectInlineContext(r.Context(), in)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	outcome := "empty"
	docs := make([]string, 0, len(res.AdmittedMemories))
	if len(res.AdmittedMemories) > 0 {
		outcome = "hit"
		for _, m := range res.AdmittedMemories {
			docs = append(docs, m.Doc)
		}
	}
	s.maybeRecordRESTHit(r, start, store.AgentHitInput{
		Action:       "smash_recall",
		Outcome:      outcome,
		Query:        in.Query,
		MatchedDocs:  docs,
		PayloadBytes: res.UsedBytes,
	})
	writeJSON(w, 200, res)
}

func (s *Server) handleRecordFeedback(w http.ResponseWriter, r *http.Request) {
	var in store.MemoryFeedbackInput
	if err := decodeJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	res, err := s.store.RecordMemoryFeedback(r.Context(), in)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, res)
}

func (s *Server) handleCompactSupplements(w http.ResponseWriter, r *http.Request) {
	var in store.CompactSupplementsInput
	_ = decodeJSON(r, &in)
	in.TargetDoc = r.PathValue("doc")
	res, err := s.store.CompactSupplements(r.Context(), in)
	if err != nil {
		if errors.Is(err, store.ErrMemoryWithdrawn) {
			writeErr(w, 409, err)
			return
		}
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, res)
}

func (s *Server) handleListThreads(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	q := r.URL.Query()
	offset := queryInt(r, "offset", 0)
	summaryOnly := q.Get("summary") == "1" || strings.EqualFold(q.Get("summary"), "true") || strings.EqualFold(q.Get("view"), "summary")
	favOnly := q.Get("favorite") == "1" || strings.EqualFold(q.Get("favorite"), "true")
	items, total, err := s.store.ThreadPageWithOpts(r.Context(), store.ThreadPageOptions{
		SourceKind:   q.Get("source"),
		Query:        q.Get("q"),
		Limit:        queryInt(r, "limit", 50),
		Offset:       offset,
		SummaryOnly:  summaryOnly,
		FavoriteOnly: favOnly,
	})
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	outcome := "empty"
	docs := make([]string, 0, min(len(items), 16))
	if len(items) > 0 {
		outcome = "hit"
		for _, it := range items {
			if len(docs) < 16 {
				docs = append(docs, it.ThreadID)
			}
		}
	}
	qSummary := strings.TrimSpace(q.Get("q"))
	if qSummary == "" {
		if src := strings.TrimSpace(q.Get("source")); src != "" {
			qSummary = "threads list (" + src + ")"
		} else {
			qSummary = "threads list"
		}
	}
	s.maybeRecordRESTHit(r, start, store.AgentHitInput{
		Action:       "smash_raw",
		Outcome:      outcome,
		Query:        qSummary,
		MatchedDocs:  docs,
		PayloadBytes: len(items) * 128,
	})
	writeJSON(w, 200, map[string]any{"threads": items, "total": total, "offset": offset})
}

func (s *Server) handleCaptureThread(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	var req importers.CaptureRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, 400, err)
		return
	}
	res, err := s.importers.CaptureConversation(r.Context(), req)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	if res.Imported && !res.Skipped {
		agent := strings.TrimSpace(r.Header.Get("X-SmashMem-Agent"))
		if agent == "" {
			if a, ok := req.Metadata["agent"].(string); ok && a != "" {
				agent = a
			} else {
				agent = req.SourceKind
			}
		}
		payloadBytes := res.ByteSize
		if payloadBytes <= 0 {
			payloadBytes = res.Turns * 160
		}
		_, _ = s.store.RecordAgentHit(r.Context(), store.AgentHitInput{
			Agent:        agent,
			Transport:    "gateway",
			Action:       "capture",
			Outcome:      "captured",
			Workspace:    req.Workspace,
			ThreadID:     res.ThreadID,
			Query:        req.Title,
			MatchedDocs:  []string{res.ThreadID},
			PayloadBytes: payloadBytes,
			DurationMs:   float64(time.Since(start).Microseconds()) / 1000.0,
		})
	}
	writeJSON(w, 200, res)
}

func (s *Server) handleGetThread(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	id := r.PathValue("id")
	t, arts, steps, err := s.store.ThreadDetail(r.Context(), id)
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	hits, _ := s.store.ListThreadAgentHits(r.Context(), t, 40)
	if len(hits) > t.SmashCallCount {
		t.SmashCallCount = len(hits)
		if t.LastSmashOutcome == "" {
			t.LastSmashOutcome = hits[0].Outcome
		}
	}
	s.maybeRecordRESTHit(r, start, store.AgentHitInput{
		Action:       "smash_raw",
		Outcome:      "hit",
		Workspace:    t.Workspace,
		Query:        "threads show " + id,
		MatchedDocs:  []string{t.ThreadID},
		PayloadBytes: len(arts) * 120,
	})
	writeJSON(w, 200, map[string]any{"thread": t, "artifacts": arts, "steps": steps, "smash_hits": hits})
}

func (s *Server) handleGetThreadActivity(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sinceToken := strings.TrimSpace(r.URL.Query().Get("since_token"))
	if sinceToken == "" {
		sinceToken = strings.Trim(strings.TrimSpace(r.Header.Get("If-None-Match")), `"`)
	}
	limit := queryInt(r, "limit", 40)
	res, err := s.store.ThreadActivity(r.Context(), id, sinceToken, limit)
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	if res.RevisionToken != "" {
		w.Header().Set("ETag", `"`+res.RevisionToken+`"`)
	}
	writeJSON(w, 200, res)
}

func (s *Server) handleGetThreadSteps(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	id := r.PathValue("id")
	q := r.URL.Query()
	includeTools := true
	if raw := strings.TrimSpace(q.Get("include_tools")); raw != "" {
		includeTools = raw != "0" && strings.ToLower(raw) != "false"
	}
	includeThread := q.Get("include_thread") == "1" || strings.EqualFold(q.Get("include_thread"), "true")
	previewBytes := queryInt(r, "preview_bytes", 4096)
	if raw := strings.TrimSpace(q.Get("preview_bytes")); raw == "0" {
		previewBytes = 0
	}
	res, err := s.store.ThreadStepsPage(r.Context(), id, store.ThreadStepsPageOptions{
		Offset:            queryInt(r, "offset", 0),
		Limit:             queryInt(r, "limit", 60),
		Query:             q.Get("q"),
		IncludeTools:      includeTools,
		PreviewBytes:      previewBytes,
		ExpectedSessionID: strings.TrimSpace(q.Get("session_id")),
		IncludeThread:     includeThread,
		HitLimit:          queryInt(r, "hit_limit", 40),
	})
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	if res.RevisionToken != "" {
		w.Header().Set("ETag", `"`+res.RevisionToken+`"`)
	}
	ws := ""
	if res.Thread != nil {
		ws = res.Thread.Workspace
	}
	s.maybeRecordRESTHit(r, start, store.AgentHitInput{
		Action:       "smash_raw",
		Outcome:      "hit",
		Workspace:    ws,
		Query:        "threads steps " + id,
		MatchedDocs:  []string{res.ThreadID},
		PayloadBytes: len(res.Steps) * 120,
	})
	writeJSON(w, 200, res)
}

func (s *Server) handleGetThreadStepDetail(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	stepID := r.PathValue("step_id")
	expectedSession := strings.TrimSpace(r.URL.Query().Get("session_id"))
	res, err := s.store.ThreadStepDetail(r.Context(), id, stepID, expectedSession)
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	writeJSON(w, 200, res)
}

func (s *Server) handleListAgentHits(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	feed, err := s.store.ListAgentHits(r.Context(), store.AgentHitQuery{
		Days:      queryInt(r, "days", 7),
		Limit:     queryInt(r, "limit", 60),
		Agent:     q.Get("agent"),
		Workspace: q.Get("workspace"),
		Lane:      q.Get("lane"),
		ThreadID:  q.Get("thread_id"),
		Query:     q.Get("q"),
	})
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, feed)
}

func (s *Server) handleRecordAgentHit(w http.ResponseWriter, r *http.Request) {
	var in store.AgentHitInput
	if err := decodeJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	if in.Agent == "" {
		in.Agent = r.Header.Get("X-SmashMem-Agent")
	}
	hit, err := s.store.RecordAgentHit(r.Context(), in)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, hit)
}

func (s *Server) handleThreadContrasts(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	id := r.PathValue("id")
	items, err := s.store.ThreadRewoundContrasts(r.Context(), id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, store.ErrSessionUnavailable) {
			writeErr(w, 404, err)
			return
		}
		writeErr(w, 500, err)
		return
	}
	if items == nil {
		items = []store.RewoundContrastItem{}
	}
	outcome := "empty"
	if len(items) > 0 {
		outcome = "hit"
	}
	s.maybeRecordRESTHit(r, start, store.AgentHitInput{
		Action:       "smash_trace",
		Outcome:      outcome,
		Query:        "contrasts " + id,
		MatchedDocs:  []string{id},
		PayloadBytes: len(items) * 160,
	})
	writeJSON(w, 200, map[string]any{"thread_id": id, "contrasts": items})
}

func (s *Server) handleSearchM0Paged(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	var req store.M0SearchRequest
	if err := decodeJSON(r, &req); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, 400, err)
		return
	}
	res, err := s.store.SearchM0Paged(r.Context(), req)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	outcome := "empty"
	docs := make([]string, 0, min(len(res.Hits), 16))
	payloadBytes := 0
	if len(res.Hits) > 0 {
		outcome = "hit"
		for _, h := range res.Hits {
			payloadBytes += len(h.Body)
			if len(docs) < 16 {
				docs = append(docs, h.ProjectionID)
			}
		}
	}
	qSummary := strings.TrimSpace(req.Query)
	if qSummary == "" {
		qSummary = "m0-search"
	}
	s.maybeRecordRESTHit(r, start, store.AgentHitInput{
		Action:       "smash_raw",
		Outcome:      outcome,
		Workspace:    req.Workspace,
		Query:        qSummary,
		MatchedDocs:  docs,
		PayloadBytes: payloadBytes,
	})
	writeJSON(w, 200, res)
}

func (s *Server) handleImport(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Source string `json:"source"`
		Limit  int    `json:"limit"`
	}
	_ = decodeJSON(r, &in)
	if in.Source == "" {
		in.Source = "all"
	}
	if in.Limit <= 0 {
		in.Limit = 25
	}
	rep, err := s.importers.Import(r.Context(), in.Source, in.Limit)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, rep)
}

func (s *Server) handleThreeLayerGraph(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	opt := store.DefaultGraphOptions()
	opt.Query = q.Get("q")
	opt.Focus = q.Get("focus")
	opt.VisibleDiaryOnly = q.Get("visible_d") == "1"
	opt.LimitPerLayer = queryInt(r, "limit", 40)
	if v := q.Get("d"); v != "" {
		opt.IncludeD = v != "0" && v != "false"
	}
	if v := q.Get("e"); v != "" {
		opt.IncludeE = v != "0" && v != "false"
	}
	if v := q.Get("m0"); v != "" {
		opt.IncludeM0 = v != "0" && v != "false"
	}
	if ovs := q.Get("overlays"); ovs != "" {
		if ovs == "none" {
			opt.IncludeOverlays = []string{"__none__"}
		} else {
			opt.IncludeOverlays = strings.Split(ovs, ",")
		}
	}
	g, err := s.store.BuildThreeLayerGraph(r.Context(), opt)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, g)
}

func (s *Server) handleSessionDirectoryGraph(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := queryInt(r, "limit", 64)
	g, err := s.store.SessionDirectoryGraph(r.Context(), q.Get("q"), limit)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, g)
}

func (s *Server) handleReActGraph(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	threadID := strings.TrimSpace(q.Get("thread_id"))
	mode := q.Get("mode")
	if threadID == "" && q.Get("merged") != "0" {
		sessions := queryInt(r, "sessions", 10000)
		perSession := queryInt(r, "per_session", 12)
		g, err := s.store.BuildMergedReActGraph(r.Context(), mode, sessions, perSession)
		if err != nil {
			writeErr(w, 500, err)
			return
		}
		writeJSON(w, 200, g)
		return
	}
	offset := 0
	if rawOff := strings.TrimSpace(q.Get("offset")); rawOff != "" {
		if n, err := strconv.Atoi(rawOff); err == nil {
			offset = n
		}
	}
	limit := queryInt(r, "limit", 500)
	g, err := s.store.BuildReActGraphFocused(r.Context(), threadID, q.Get("projection_id"), mode, offset, limit)
	if err != nil {
		if errors.Is(err, store.ErrSessionUnavailable) {
			writeErr(w, 404, err)
			return
		}
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, g)
}

func (s *Server) handleClosure(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	var in struct {
		Docs []string `json:"docs"`
	}
	if err := decodeJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	del, err := s.store.ReadDelivery(r.Context(), in.Docs)
	if err != nil {
		s.maybeRecordRESTHit(r, start, store.AgentHitInput{
			Action:  "smash_trace",
			Outcome: "error",
			Query:   "closure " + strings.Join(in.Docs, ","),
		})
		writeErr(w, 400, err)
		return
	}
	outcome := "hit"
	var withheld []string
	if len(del.Withheld) > 0 {
		outcome = "withheld"
		for _, seed := range del.Withheld {
			for _, wh := range seed.Withheld {
				withheld = append(withheld, wh.Doc)
			}
		}
	} else if len(del.Closure.Nodes) == 0 {
		outcome = "empty"
	}
	var matched []string
	payloadBytes := 0
	for _, n := range del.Closure.Nodes {
		matched = append(matched, n.Anchor.Doc)
		payloadBytes += len(n.Body)
	}
	s.maybeRecordRESTHit(r, start, store.AgentHitInput{
		Action:       "smash_trace",
		Outcome:      outcome,
		Query:        "closure " + strings.Join(in.Docs, ","),
		MatchedDocs:  matched,
		WithheldDocs: withheld,
		PayloadBytes: payloadBytes,
	})
	writeJSON(w, 200, del)
}

func (s *Server) handleClosureSQL(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	var req store.ClosureSQLRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, 400, err)
		return
	}
	if strings.TrimSpace(req.SQL) == "" {
		writeErr(w, 400, errors.New("sql is required"))
		return
	}
	res, err := s.store.QueryClosureSQL(r.Context(), req.SQL)
	if err != nil {
		s.maybeRecordRESTHit(r, start, store.AgentHitInput{
			Action:  "smash_trace",
			Outcome: "error",
			Query:   "sql " + req.SQL,
		})
		if errors.Is(err, pgstore.ErrUnsafeClosureSQL) {
			writeErr(w, 400, err)
			return
		}
		writeErr(w, 500, err)
		return
	}
	outcome := "empty"
	if res.RowCount > 0 {
		outcome = "hit"
	}
	s.maybeRecordRESTHit(r, start, store.AgentHitInput{
		Action:       "smash_trace",
		Outcome:      outcome,
		Query:        "sql " + req.SQL,
		PayloadBytes: res.RowCount * 64,
	})
	writeJSON(w, 200, res)
}

func (s *Server) handleBacktraceSession(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	var req store.BacktraceRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, 400, err)
		return
	}
	req.SessionID = strings.TrimSpace(req.SessionID)
	req.OutputArtifactID = strings.TrimSpace(req.OutputArtifactID)
	if req.SessionID == "" || req.OutputArtifactID == "" {
		writeErr(w, 400, errors.New("session_id and output_artifact_id are required"))
		return
	}
	res, err := s.store.BacktraceSession(r.Context(), req)
	if err != nil {
		var we *pgstore.WithheldError
		if errors.As(err, &we) {
			s.maybeRecordRESTHit(r, start, store.AgentHitInput{
				Action:  "smash_trace",
				Outcome: "withheld",
				Query:   "backtrace " + req.SessionID,
			})
			writeErr(w, 409, we)
			return
		}
		s.maybeRecordRESTHit(r, start, store.AgentHitInput{
			Action:  "smash_trace",
			Outcome: "error",
			Query:   "backtrace " + req.SessionID,
		})
		if errors.Is(err, pgstore.ErrDelegationCycle) || errors.Is(err, pgstore.ErrCheckpointIntegrity) {
			writeErr(w, 409, err)
			return
		}
		if errors.Is(err, pgx.ErrNoRows) {
			writeErr(w, 404, err)
			return
		}
		writeErr(w, 400, err)
		return
	}
	s.maybeRecordRESTHit(r, start, store.AgentHitInput{
		Action:       "smash_trace",
		Outcome:      "hit",
		Query:        "backtrace " + req.SessionID + " " + req.OutputArtifactID,
		MatchedDocs:  []string{req.SessionID},
		PayloadBytes: res.UsedBytes,
	})
	writeJSON(w, 200, res)
}

func (s *Server) handleUpsertOverlay(w http.ResponseWriter, r *http.Request) {
	var in store.OverlayDef
	if err := decodeJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	ov, err := s.store.UpsertOverlay(r.Context(), in)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, ov)
}

func (s *Server) handleUpsertOverlayNode(w http.ResponseWriter, r *http.Request) {
	var in store.OverlayNode
	if err := decodeJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	in.OverlayID = r.PathValue("overlay_id")
	if err := s.store.UpsertOverlayNode(r.Context(), in); err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, in)
}

func (s *Server) handleUpsertEdgeType(w http.ResponseWriter, r *http.Request) {
	var in store.EdgeTypeDef
	if err := decodeJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	et, err := s.store.UpsertEdgeType(r.Context(), in)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, et)
}

func (s *Server) handleAddExtLink(w http.ResponseWriter, r *http.Request) {
	var in store.ExtLink
	if err := decodeJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	l, err := s.store.AddExtLink(r.Context(), in)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 201, l)
}

func (s *Server) handleRunAnalyzer(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	name := r.PathValue("name")
	var req store.AnalysisRequest
	_ = decodeJSON(r, &req)
	res, err := s.store.RunAnalyzer(r.Context(), name, req)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	s.maybeRecordRESTHit(r, start, store.AgentHitInput{
		Action:      "smash_trace",
		Outcome:     "hit",
		Query:       strings.TrimSpace("analyzer " + name + " " + req.NodeID),
		MatchedDocs: []string{req.NodeID},
	})
	writeJSON(w, 200, res)
}

func (s *Server) handleGuardCheck(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	var req store.GuardCheckRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, 400, err)
		return
	}
	res, err := s.store.EvaluateWriteGuard(r.Context(), req)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	outcome := "allowed"
	if !res.Allowed {
		outcome = "blocked"
	}
	qSummary := "guard check"
	if len(req.Calls) > 0 && req.Calls[0].Tool != "" {
		qSummary = "guard check " + req.Calls[0].Tool
	}
	s.maybeRecordRESTHit(r, start, store.AgentHitInput{
		Action:       "guard_check",
		Outcome:      outcome,
		Query:        qSummary,
		WithheldDocs: res.Withheld,
		PayloadBytes: res.Checked * 24,
	})
	writeJSON(w, 200, res)
}

func (s *Server) handleGetWM(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	wm, err := s.store.GetWorkingMemory(r.Context(), r.URL.Query().Get("day"))
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	outcome := "empty"
	if strings.TrimSpace(wm.Content) != "" {
		outcome = "hit"
	}
	s.maybeRecordRESTHit(r, start, store.AgentHitInput{
		Action:       "smash_recall",
		Outcome:      outcome,
		Query:        "working-memory show",
		PayloadBytes: len(wm.Content),
	})
	writeJSON(w, 200, wm)
}

func (s *Server) handlePutWM(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	var in struct {
		DayKey  string `json:"day_key"`
		Content string `json:"content"`
	}
	if err := decodeJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	wm, err := s.store.PutWorkingMemory(r.Context(), in.DayKey, in.Content, "manual")
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	s.maybeRecordRESTHit(r, start, store.AgentHitInput{
		Action:       "smash_remember",
		Outcome:      "saved",
		Query:        "working-memory set",
		PayloadBytes: len(wm.Content),
	})
	writeJSON(w, 200, wm)
}

func (s *Server) handleRefreshWM(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	var in struct {
		DayKey string `json:"day_key"`
	}
	_ = decodeJSON(r, &in)
	wm, err := s.llm.RefreshWorkingMemory(r.Context(), in.DayKey)
	if err != nil {
		if errors.Is(err, llm.ErrLLMBudgetExceeded) {
			writeErr(w, http.StatusTooManyRequests, err)
			return
		}
		writeErr(w, 500, err)
		return
	}
	s.maybeRecordRESTHit(r, start, store.AgentHitInput{
		Action:       "smash_remember",
		Outcome:      "saved",
		Query:        "working-memory refresh",
		PayloadBytes: len(wm.Content),
	})
	writeJSON(w, 200, wm)
}

func (s *Server) handleResolveProposal(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in struct {
		Approve bool `json:"approve"`
	}
	if err := decodeJSON(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	p, mem, err := s.store.ResolveProposal(r.Context(), id, in.Approve)
	if err != nil {
		if errors.Is(err, store.ErrProposalAlreadyResolved) {
			writeErr(w, 409, err)
			return
		}
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]any{"proposal": p, "memory": mem})
}

func (s *Server) handleAsk(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Question            string `json:"question"`
		IncludeRecent       bool   `json:"include_recent"`
		Anchor              string `json:"anchor"`
		IncludeDependencies bool   `json:"include_dependencies"`
	}
	if decodeJSON(r, &in) != nil || in.IncludeRecent == in.IncludeDependencies || in.IncludeDependencies != (in.Anchor != "") {
		writeErr(w, 400, errors.New("provide anchor and include_dependencies=true or explicitly opt into include_recent"))
		return
	}
	var seeds []string
	if in.IncludeDependencies {
		seeds = []string{in.Anchor}
	}
	answer, err := s.llm.Ask(r.Context(), in.Question, seeds...)
	if err != nil {
		if errors.Is(err, llm.ErrLLMBudgetExceeded) {
			writeErr(w, http.StatusTooManyRequests, err)
			return
		}
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]string{"answer": answer})
}

func (s *Server) handleDistillThread(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("thread_id")
	props, mems, err := s.llm.DistillAndCommit(r.Context(), tid)
	if err != nil {
		if errors.Is(err, llm.ErrLLMBudgetExceeded) {
			writeErr(w, http.StatusTooManyRequests, err)
			return
		}
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]any{
		"proposals": props,
		"committed": len(mems),
	})
}

func (s *Server) handleSuggestLinks(w http.ResponseWriter, r *http.Request) {
	doc := r.PathValue("doc")
	props, mem, err := s.llm.SuggestAndCommitLinks(r.Context(), doc)
	if err != nil {
		if errors.Is(err, llm.ErrLLMBudgetExceeded) {
			writeErr(w, http.StatusTooManyRequests, err)
			return
		}
		writeErr(w, 400, err)
		return
	}
	headID := ""
	if mem != nil {
		headID = mem.ID
	}
	writeJSON(w, 200, map[string]any{
		"proposals":   props,
		"links_added": len(props),
		"head_id":     headID,
	})
}

func (s *Server) handleMagpieStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, llm.DiscoverMagpie(r.Context()))
}

func (s *Server) handleMagpieConnect(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Model string `json:"model"`
	}
	_ = decodeJSON(r, &in)
	st := llm.DiscoverMagpie(r.Context())
	model := strings.TrimSpace(in.Model)
	if model == "" {
		model = st.DefaultModel
	}
	if model == "" {
		model = "auto/gpt-5.4-mini"
	}

	s.cfgMu.Lock()
	nextLLM := s.cfg.LLM
	nextLLM.Enabled = true
	nextLLM.Provider = "magpie"
	nextLLM.BaseURL = st.BaseURL
	if strings.TrimSpace(nextLLM.APIKey) == "" || !strings.EqualFold(s.cfg.LLM.Provider, "magpie") {
		nextLLM.APIKey = "magpie"
	}
	nextLLM.Model = model

	applied, _, err := s.llm.ApplyConfigWithLimits(r.Context(), nextLLM)
	if err != nil {
		s.llm.UpdateConfig(nextLLM)
		applied = nextLLM
	}
	s.cfg.LLM = applied
	savedPath := s.cfg.ConfigPath()
	saveErr := config.Save(s.cfg)
	s.cfgMu.Unlock()

	if saveErr != nil {
		writeErr(w, 500, saveErr)
		return
	}
	writeJSON(w, 200, map[string]any{
		"llm":    s.llm.Status(),
		"magpie": st,
		"saved":  savedPath,
	})
}

func (s *Server) handleLLMUsage(w http.ResponseWriter, r *http.Request) {
	period := r.URL.Query().Get("period")
	refresh := r.URL.Query().Get("refresh") == "1" || strings.EqualFold(r.URL.Query().Get("refresh"), "true")
	snap, err := s.llm.Usage(r.Context(), period, refresh)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, snap)
}

func (s *Server) handleLLMTest(w http.ResponseWriter, r *http.Request) {
	curLLM := s.getCfg().LLM
	base := strings.TrimRight(curLLM.BaseURL, "/")
	if base == "" {
		writeJSON(w, 200, map[string]any{"ok": false, "error": "base_url is empty"})
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, base+"/models", nil)
	if err != nil {
		writeJSON(w, 200, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	isMP := strings.EqualFold(curLLM.Provider, "magpie") || strings.Contains(base, ":3425")
	key := strings.TrimSpace(curLLM.APIKey)
	if isMP {
		if mk := strings.TrimSpace(curLLM.MagpieAPIKey); mk != "" {
			key = mk
		} else if key == "" {
			key = "magpie"
		}
	} else if strings.HasPrefix(key, "sk-magpie-key-") {
		key = ""
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	start := time.Now()
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	dt := float64(time.Since(start).Microseconds()) / 1000.0
	if err != nil {
		writeJSON(w, 200, map[string]any{"ok": false, "latency_ms": dt, "error": err.Error()})
		return
	}
	resp.Body.Close()
	writeJSON(w, 200, map[string]any{"ok": resp.StatusCode < 300, "status": resp.StatusCode, "latency_ms": dt})
}

func decodeJSON(r *http.Request, dst any) error {
	defer r.Body.Close()
	return json.NewDecoder(io.LimitReader(r.Body, 4*1024*1024)).Decode(dst)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]any{"error": err.Error()})
}

func queryInt(r *http.Request, key string, def int) int {
	raw := r.URL.Query().Get(key)
	if raw == "" {
		return def
	}
	if n, err := strconv.Atoi(raw); err == nil && n > 0 {
		return n
	}
	return def
}
