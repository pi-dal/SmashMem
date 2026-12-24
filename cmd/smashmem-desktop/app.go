package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components/graph"
	"github.com/pi-dal/smashmem/internal/api"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/daemon"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
	"github.com/pi-dal/smashmem/internal/syncer"
)

const (
	pageHome     = "Home"
	pageMemories = "Memories"
	pageThreads  = "Threads"
	pageGraph    = "Graph"
	pageGuard    = "Write Guard"
	pageAPI      = "API & MCP"
	pageSettings = "Settings"
)

const (
	settingsGeneral    = "General"
	settingsConnectors = "Connectors"
	settingsAIModels   = "AI Models"
	settingsExtensions = "Graph Extensions"
	settingsSync       = "Sync"
	settingsData       = "Data"
	settingsAPIDocs    = "API & Docs"
)

type statusPayload struct {
	Status          string               `json:"status"`
	Version         string               `json:"version"`
	APIURL          string               `json:"api_url"`
	DocsURL         string               `json:"docs_url"`
	OpenAPIURL      string               `json:"openapi_url"`
	MCPHTTPURL      string               `json:"mcp_http_url"`
	PostgresVersion string               `json:"postgres_version"`
	Watching        bool                 `json:"watching"`
	LLM             map[string]any       `json:"llm"`
	Adapters        []store.AdapterInfo  `json:"adapters"`
	Analyzers       []store.AnalyzerInfo `json:"analyzers"`
	Stats           store.Stats          `json:"stats"`
}

type canvasHitBox struct {
	id   string
	rect ui.Rect
}

type application struct {
	cfg    config.Config
	apiURL string
	client *http.Client
	events chan func()
	notify func()

	daemonMu     sync.Mutex
	embedded     *daemon.Instance
	embeddedMode bool
	shuttingDown bool

	// Navigation & history (< > arrows in sidebar, matching Nowledge Mem)
	page         string
	history      []string
	historyIndex int
	settingsTab  string
	connectorTab string // "AI Tools" | "MCP" | "API Explorer"
	inShell      bool   // true when hosted in sidebar.NewShell (LeftHeader owns < >)

	// Floating overlays (Search ⌘K modal + Bottom Jobs status popover)
	searchOpen    bool
	searchQuery   string
	searchResults []store.Memory
	jobsOpen      bool
	jobs          []store.Job

	busy      bool
	errMsg    string
	noticeMsg string
	online    bool
	status    statusPayload

	// Home (Working Memory + Proposals)
	wm        store.WorkingMemory
	wmEditor  string
	wmEditing bool
	proposals []store.Proposal

	// Three-Layer Graph Workbench
	graphData      store.ThreeLayerGraph
	graphMode      string // "layered" | "force"
	forceState     graph.State
	showD          bool
	showE          bool
	showM0         bool
	showOverlays   bool
	graphSearch    string
	selectedNodeID string
	hoveredNodeID  string
	hitBoxes       []canvasHitBox
	highlightNodes map[string]bool
	analysisResult *store.AnalysisResult
	closureResult  *pgstore.Delivery
	newEdgeName    string
	newOverlayName string

	// Memories (Layer D)
	memories       []store.Memory
	selectedMemory *store.Memory
	memHistory     []store.Memory
	memSearch      string
	memTypeFilter  string
	memComposer    bool
	memLinkOpen    bool
	memTitleInput  string
	memBodyInput   string
	memLabelsInput string
	memLinkDst     string

	// Threads (M0 + E)
	threads          []store.Thread
	threadFilter     string
	threadListSearch string
	threadMsgSearch  string
	threadShowTools  bool
	threadShowProv   bool
	expandedTools    map[string]bool
	selectedThread   *store.Thread
	threadArtifacts  []pgstore.HGArtifact
	threadSteps      []store.ThreadStep
	lastImportReport *importers.ImportReport

	// Write Guard
	guardToolInput  string
	guardArgInput   string
	guardIdentInput string
	guardResult     *store.GuardCheckResponse

	// API Inspector
	endpoints    []api.EndpointDoc
	auditLogs    []store.APIAuditEntry
	apiSearch    string
	apiTagFilter string
	apiPathInput string
	apiBodyInput string
	apiMethod    string
	apiResponse  string

	// Settings & Connectors & Cross-Device Sync
	cfgView        config.Config
	magpieStatus   llm.MagpieStatus
	syncStatus     syncer.Status
	syncEnabled    bool
	syncMode       string // folder | remote | both
	syncFolderIn   string
	syncRemoteIn   string
	syncTokenIn    string
	syncReportMsg  string
	connectorQuery string
	aiModelTab     string // "Magpie" | "OpenAI-Compatible" | "Offline"
	modelSearch    string
	modelGroup     string // "Recommended" | "Auto" | "Claude" | "GPT" | "Gemini" | "Kimi" | "All"
	llmTestMsg     string
	llmProvider    string
	llmBaseInput   string
	llmModelInput  string
	llmKeyInput    string
	llmEnabled     bool
}

func newApplication(apiURL string) *application {
	cfg, _ := config.Load()
	return &application{
		cfg:             cfg,
		apiURL:          strings.TrimRight(apiURL, "/"),
		client:          &http.Client{Timeout: 30 * time.Second},
		events:          make(chan func(), 128),
		notify:          func() {},
		page:            pageGraph,
		history:         []string{pageGraph},
		historyIndex:    0,
		settingsTab:     settingsConnectors,
		connectorTab:    "AI Tools",
		aiModelTab:      "Magpie",
		modelGroup:      "Recommended",
		graphMode:       "layered",
		showD:           true,
		showE:           true,
		showM0:          true,
		showOverlays:    true,
		highlightNodes:  map[string]bool{},
		threadShowTools: true,
		expandedTools:   map[string]bool{},
		apiMethod:       "GET",
		guardToolInput:  "restore_snapshot",
		guardArgInput:   "cluster=db1",
		guardIdentInput: "cluster",
		apiPathInput:    "/status",
	}
}

func (a *application) post(fn func()) {
	select {
	case a.events <- fn:
		if a.notify != nil {
			a.notify()
		}
	default:
	}
}

func (a *application) frame(c *ui.Context) *ui.Theme {
	for {
		select {
		case fn := <-a.events:
			fn()
		default:
			return smashTheme(c)
		}
	}
}

func (a *application) shutdown() {
	a.daemonMu.Lock()
	if a.shuttingDown {
		a.daemonMu.Unlock()
		return
	}
	a.shuttingDown = true
	inst := a.embedded
	a.embedded = nil
	a.daemonMu.Unlock()
	if inst != nil {
		inst.Close()
	}
}

// bootOrAttach attaches to an already-running smashmemd if present; otherwise it boots the entire
// SmashMem engine (managed PG16 + SMASH store + importers + HTTP/MCP API) IN-PROCESS so launching
// SmashMem Desktop works standalone with zero separate daemon command.
func (a *application) bootOrAttach(cfg config.Config) {
	a.cfg = cfg
	a.busy = true
	a.noticeMsg = "Starting local SmashMem engine..."
	go func() {
		probe := &http.Client{Timeout: 400 * time.Millisecond}
		if resp, err := probe.Get(a.apiURL + "/health"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				a.post(func() { a.embeddedMode = false; a.noticeMsg = ""; a.refreshAll() })
				return
			}
		}

		inst, err := daemon.Start(context.Background(), cfg, cfg.Sources.WatchEnabled)
		if err != nil {
			a.post(func() {
				a.busy = false
				a.online = false
				a.errMsg = "Embedded engine failed to start: " + err.Error()
			})
			return
		}
		a.daemonMu.Lock()
		if a.shuttingDown {
			a.daemonMu.Unlock()
			inst.Close()
			return
		}
		a.embedded = inst
		a.daemonMu.Unlock()

		a.post(func() {
			a.embeddedMode = true
			a.apiURL = "http://" + inst.Addr
			a.noticeMsg = ""
			a.refreshAll()
		})
	}()
}

func (a *application) selectPage(p string) {
	if p == a.page {
		a.refreshCurrentPage()
		return
	}
	a.page = p
	a.errMsg = ""
	a.jobsOpen = false
	if a.historyIndex < len(a.history)-1 {
		a.history = a.history[:a.historyIndex+1]
	}
	a.history = append(a.history, p)
	a.historyIndex = len(a.history) - 1
	a.refreshCurrentPage()
}

func (a *application) goBack() {
	if a.historyIndex > 0 {
		a.historyIndex--
		a.page = a.history[a.historyIndex]
		a.refreshCurrentPage()
	}
}

func (a *application) goForward() {
	if a.historyIndex < len(a.history)-1 {
		a.historyIndex++
		a.page = a.history[a.historyIndex]
		a.refreshCurrentPage()
	}
}

func (a *application) refreshAll() {
	a.busy = true
	a.errMsg = ""
	go func() {
		var st statusPayload
		if err := a.getJSON("/status", &st); err != nil {
			a.post(func() {
				a.busy = false
				a.online = false
				a.errMsg = "smashmemd offline at " + a.apiURL
			})
			return
		}
		var jb struct {
			Jobs []store.Job `json:"jobs"`
		}
		_ = a.getJSON("/api/v1/jobs?limit=8", &jb)
		a.post(func() {
			a.online = true
			a.status = st
			a.jobs = jb.Jobs
			a.busy = false
		})
		a.loadPageData(a.page)
	}()
}

func (a *application) refreshCurrentPage() {
	go a.loadPageData(a.page)
}

func (a *application) loadPageData(p string) {
	switch p {
	case pageHome:
		var wm store.WorkingMemory
		_ = a.getJSON("/api/v1/working-memory", &wm)
		var pr struct {
			Proposals []store.Proposal `json:"proposals"`
		}
		_ = a.getJSON("/api/v1/proposals?status=pending", &pr)
		a.post(func() {
			a.wm = wm
			a.wmEditor = wm.Content
			a.proposals = pr.Proposals
		})
	case pageGraph:
		q := fmt.Sprintf("/api/v1/graph/layers?d=%s&e=%s&m0=%s&q=%s",
			bool01(a.showD), bool01(a.showE), bool01(a.showM0), url.QueryEscape(a.graphSearch))
		if !a.showOverlays {
			q += "&overlays=none"
		}
		var g store.ThreeLayerGraph
		if err := a.getJSON(q, &g); err != nil {
			a.post(func() { a.errMsg = err.Error() })
			return
		}
		a.post(func() {
			a.graphData = g
			if a.selectedNodeID == "" && len(g.Nodes) > 0 {
				a.selectedNodeID = g.Nodes[0].ID
			}
		})
	case pageMemories:
		q := "/api/v1/memories?limit=60"
		if s := strings.TrimSpace(a.memSearch); s != "" {
			q += "&q=" + url.QueryEscape(s)
		}
		if a.memTypeFilter != "" {
			q += "&unit_type=" + url.QueryEscape(a.memTypeFilter)
		}
		var out struct {
			Memories []store.Memory `json:"memories"`
		}
		if err := a.getJSON(q, &out); err != nil {
			a.post(func() { a.errMsg = err.Error() })
			return
		}
		a.post(func() {
			a.memories = out.Memories
			if a.selectedMemory == nil && len(out.Memories) > 0 {
				m := out.Memories[0]
				a.selectedMemory = &m
			}
		})
	case pageThreads:
		q := "/api/v1/threads?limit=60"
		if a.threadFilter != "" {
			q += "&source=" + url.QueryEscape(a.threadFilter)
		}
		if s := strings.TrimSpace(a.threadListSearch); s != "" {
			q += "&q=" + url.QueryEscape(s)
		}
		var out struct {
			Threads []store.Thread `json:"threads"`
		}
		if err := a.getJSON(q, &out); err != nil {
			a.post(func() { a.errMsg = err.Error() })
			return
		}
		a.post(func() {
			a.threads = out.Threads
			if a.selectedThread == nil && len(out.Threads) > 0 {
				t := out.Threads[0]
				a.selectThread(t)
			}
		})
	case pageAPI:
		var eps struct {
			Endpoints []api.EndpointDoc `json:"endpoints"`
		}
		_ = a.getJSON("/api/v1/endpoints", &eps)
		var aud struct {
			Requests []store.APIAuditEntry `json:"requests"`
		}
		_ = a.getJSON("/api/v1/audit/requests?limit=40", &aud)
		a.post(func() {
			a.endpoints = eps.Endpoints
			a.auditLogs = aud.Requests
		})
	case pageSettings:
		var cfg config.Config
		if err := a.getJSON("/api/v1/config", &cfg); err == nil {
			a.post(func() {
				a.cfgView = cfg
				a.llmEnabled = cfg.LLM.Enabled
				a.llmProvider = cfg.LLM.Provider
				a.llmBaseInput = cfg.LLM.BaseURL
				a.llmModelInput = cfg.LLM.Model
				a.llmKeyInput = cfg.LLM.APIKey
			})
		}
		var mp llm.MagpieStatus
		if err := a.getJSON("/api/v1/llm/magpie", &mp); err == nil {
			a.post(func() { a.magpieStatus = mp })
		}
		var sy syncer.Status
		if err := a.getJSON("/api/v1/sync/status", &sy); err == nil {
			a.post(func() {
				a.syncStatus = sy
				a.syncEnabled = sy.Enabled
				a.syncMode = sy.Mode
				if a.syncMode == "" {
					a.syncMode = "folder"
				}
				a.syncFolderIn = sy.FolderPath
				a.syncRemoteIn = sy.RemoteURL
			})
		}
		var g store.ThreeLayerGraph
		if err := a.getJSON("/api/v1/graph/layers?limit=5", &g); err == nil {
			a.post(func() {
				a.graphData.EdgeTypes = g.EdgeTypes
				a.graphData.Overlays = g.Overlays
			})
		}
	}
}

func (a *application) runGlobalSearch() {
	q := strings.TrimSpace(a.searchQuery)
	go func() {
		var out struct {
			Memories []store.Memory `json:"memories"`
		}
		path := "/api/v1/memories?limit=12"
		if q != "" {
			path += "&q=" + url.QueryEscape(q)
		}
		if a.getJSON(path, &out) == nil {
			a.post(func() { a.searchResults = out.Memories })
		}
	}()
}

func (a *application) startLocalDaemon() {
	a.bootOrAttach(a.cfg)
}

func (a *application) runImport(source string) {
	a.busy = true
	a.noticeMsg = "Syncing " + source + " sessions..."
	go func() {
		var rep importers.ImportReport
		err := a.postJSON("/api/v1/import", map[string]any{"source": source, "limit": 25}, &rep)
		a.post(func() {
			a.busy = false
			if err != nil {
				a.errMsg = err.Error()
				return
			}
			a.lastImportReport = &rep
			a.noticeMsg = fmt.Sprintf("Synced %d sessions (%d skipped)", rep.Imported, rep.Skipped)
		})
		a.refreshAll()
	}()
}

func (a *application) runAnalyzer(name, nodeID string) {
	go func() {
		var res store.AnalysisResult
		err := a.postJSON("/api/v1/graph/analyzers/"+url.PathEscape(name)+"/run", store.AnalysisRequest{NodeID: nodeID}, &res)
		a.post(func() {
			if err != nil {
				a.errMsg = err.Error()
				return
			}
			a.analysisResult = &res
			hl := map[string]bool{}
			for _, id := range res.HighlightNodes {
				hl[id] = true
			}
			a.highlightNodes = hl
			a.noticeMsg = res.Summary
		})
	}()
}

func (a *application) runClosureCheck(doc string) {
	go func() {
		var del pgstore.Delivery
		err := a.postJSON("/api/v1/graph/closure", map[string]any{"docs": []string{doc}}, &del)
		a.post(func() {
			if err != nil {
				a.errMsg = err.Error()
				return
			}
			a.closureResult = &del
			a.noticeMsg = fmt.Sprintf("Cl_T(%s): %d admitted, %d withheld", doc, len(del.Closure.Nodes), len(del.Withheld))
		})
	}()
}

func (a *application) addMemoryAction() {
	body := strings.TrimSpace(a.memBodyInput)
	if body == "" {
		a.errMsg = "Memory body cannot be empty"
		return
	}
	title := strings.TrimSpace(a.memTitleInput)
	var labels []string
	for _, l := range strings.Split(a.memLabelsInput, ",") {
		if l = strings.TrimSpace(l); l != "" {
			labels = append(labels, l)
		}
	}
	go func() {
		var m store.Memory
		err := a.postJSON("/api/v1/memories", store.AddMemoryInput{
			Title: title, Body: body, UnitType: "decision", Labels: labels, Origin: "desktop",
		}, &m)
		a.post(func() {
			if err != nil {
				a.errMsg = err.Error()
				return
			}
			a.memTitleInput = ""
			a.memBodyInput = ""
			a.memLabelsInput = ""
			a.memComposer = false
			a.selectedMemory = &m
			a.noticeMsg = "Saved memory " + m.Doc
		})
		a.refreshAll()
	}()
}

func (a *application) selectThread(t store.Thread) {
	a.selectedThread = &t
	go func() {
		var out struct {
			Thread    store.Thread         `json:"thread"`
			Artifacts []pgstore.HGArtifact `json:"artifacts"`
			Steps     []store.ThreadStep   `json:"steps"`
		}
		if err := a.getJSON("/api/v1/threads/"+url.PathEscape(t.ThreadID), &out); err == nil {
			a.post(func() {
				a.selectedThread = &out.Thread
				a.threadArtifacts = out.Artifacts
				a.threadSteps = out.Steps
			})
		}
	}()
}

func (a *application) runGuardCheckAction() {
	tool := strings.TrimSpace(a.guardToolInput)
	if tool == "" {
		return
	}
	callArgs := map[string]any{}
	for _, pair := range strings.Split(a.guardArgInput, ",") {
		if k, v, ok := strings.Cut(pair, "="); ok {
			callArgs[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	var idents []string
	for _, k := range strings.Split(a.guardIdentInput, ",") {
		if k = strings.TrimSpace(k); k != "" {
			idents = append(idents, k)
		}
	}
	go func() {
		var res store.GuardCheckResponse
		err := a.postJSON("/api/v1/guard/check", map[string]any{
			"tools":      map[string]string{tool: "write"},
			"ident_args": idents,
			"calls":      []map[string]any{{"tool": tool, "args": callArgs}},
		}, &res)
		a.post(func() {
			if err != nil {
				a.errMsg = err.Error()
				return
			}
			a.guardResult = &res
		})
	}()
}

func (a *application) sendAPIInspectorRequest() {
	method := a.apiMethod
	path := strings.TrimSpace(a.apiPathInput)
	if path == "" {
		path = "/status"
	}
	body := strings.TrimSpace(a.apiBodyInput)
	go func() {
		var rdr io.Reader
		if body != "" && method != "GET" && method != "DELETE" {
			rdr = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, a.apiURL+path, rdr)
		if err != nil {
			a.post(func() { a.apiResponse = "Error: " + err.Error() })
			return
		}
		if rdr != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		start := time.Now()
		resp, err := a.client.Do(req)
		if err != nil {
			a.post(func() { a.apiResponse = "Error: " + err.Error() })
			return
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
		var pretty bytes.Buffer
		if json.Indent(&pretty, raw, "", "  ") != nil {
			pretty.Write(raw)
		}
		out := fmt.Sprintf("HTTP %d (%d ms)\n%s", resp.StatusCode, time.Since(start).Milliseconds(), pretty.String())
		a.post(func() { a.apiResponse = out })
		a.loadPageData(pageAPI)
	}()
}

func (a *application) getJSON(path string, dst any) error {
	resp, err := a.client.Get(a.apiURL + path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return json.NewDecoder(resp.Body).Decode(dst)
}

func (a *application) postJSON(path string, body any, dst any) error {
	return a.sendJSON(http.MethodPost, path, body, dst)
}

func (a *application) putJSON(path string, body any, dst any) error {
	return a.sendJSON(http.MethodPut, path, body, dst)
}

func (a *application) sendJSON(method, path string, body any, dst any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(method, a.apiURL+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if dst == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(dst)
}

func bool01(b bool) string {
	if b {
		return "1"
	}
	return "0"
}
