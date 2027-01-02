package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components/flow"
	"github.com/pi-dal/smashmem/internal/api"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/daemon"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
	"github.com/pi-dal/smashmem/internal/syncer"
)

const (
	pageHome      = "Home"
	pageAI        = "AI Now"
	pageSkills    = "Skills"
	pageAgents    = "Agents"
	pageContext   = "Context"
	pageArtifacts = "Artifacts"
	pageLibrary   = "Library"
	pageMemories  = "Memories"
	pageThreads   = "Threads"
	pageGraph     = "Graph"
	pageGuard     = "Write Guard"
	pageAPI       = "API & MCP"
	pageSettings  = "Settings"
)

const (
	settingsGeneral    = "General"
	settingsConnectors = "Connectors"
	settingsAIModels   = "AI Models"
	settingsUsage      = "Usage & Limits"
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

type location struct {
	graph           graphLocation
	collectionQuery string
	page            string
	thread          *store.Thread
	memory          *store.Memory
}

type stoppableEngine interface {
	CloseWithProgress(onStage func(step int, stage string))
}

type application struct {
	cfg       config.Config
	skillRoot string
	apiURL    string
	client    *http.Client
	events    chan func()
	notify    func()

	daemonMu        sync.Mutex
	livePollOnce    sync.Once
	stopOnce        sync.Once
	teardownOnce    sync.Once
	shutdownUIOnce  sync.Once
	stopCh          chan struct{}
	shutdownDone    chan struct{}
	bootInFlight    chan struct{}
	embedded        stoppableEngine
	embeddedMode    bool
	shuttingDown    bool
	shutdownClaimed bool

	// Navigation and reader history.
	page         string
	history      []location
	historyIndex int
	settingsTab  string
	connectorTab string // "AI Tools" | "MCP" | "API Explorer"
	inShell      bool   // true when hosted in sidebar.NewShell (LeftHeader owns < >)

	// Floating overlays (Search ⌘K modal + Bottom Jobs status popover)
	searchOpen                                                    bool
	searchQuery                                                   string
	searchResults                                                 []store.Memory
	searchNodes                                                   []store.GraphNode
	searchThreads                                                 []store.Thread
	searchTab, searchError                                        string
	searchLoading, memoryLoading                                  bool
	searchRequest, memoryRequest, graphRequest, collectionRequest uint64
	aiRequest                                                     uint64
	timelineFilter, timelineQuery, expandedJob                    string
	homeMemories                                                  []store.Memory
	homeThreads                                                   []store.Thread
	collection                                                    []store.GraphNode
	libraryByAgent                                                bool
	collectionQuery, memoryType                                   string
	ai                                                            assistantState
	skillNames                                                    []string
	skillQuery, skillError                                        string
	skillsLoaded                                                  bool
	jobsOpen                                                      bool
	jobs                                                          []store.Job

	busy      bool
	errMsg    string
	noticeMsg string
	online    bool
	status    statusPayload

	// Startup & shutdown loading stages (shown during kernel boot and graceful engine teardown)
	booting           bool
	bootStep          int
	bootStage         string
	bootError         string
	closing           bool
	closingStep       int
	closingStage      string
	closingSlow       bool
	slowShutdownAfter time.Duration
	forceExitFn       func()
	onBootChange      func(bool)

	// Home (Working Memory)
	wm        store.WorkingMemory
	wmEditor  string
	wmEditing bool

	// Diary and focused evidence
	graphData                              store.ThreeLayerGraph
	diaryState, evidenceState, sourceState diaryCamera
	graph3D                                bool
	graphLoading                           bool
	graphExpanding                         bool
	graphExpandErr                         string
	graphPreserveViewport                  bool
	graphCancel                            context.CancelFunc
	searchCancel                           context.CancelFunc
	memoryCancel                           context.CancelFunc
	collectionCancel                       context.CancelFunc
	pressedGraphNode                       string
	graphFailed                            bool
	graphSearch                            string
	selectedNodeID                         string
	reactGraph                             store.ReActGraph
	reactState                             reactCanvasState
	detailFlow                             flow.State
	detailCameraKey                        string
	graphDetailed                          bool
	reactSelectedID                        string
	reactFocusedThread                     string
	reactInspectorTab                      string
	reactShowPruned                        bool
	reactFailed                            bool
	registry                               store.ThreeLayerGraph
	analysisResult                         *store.AnalysisResult
	closureResult                          *pgstore.Delivery
	closureRequest, analyzerRequest        uint64
	closureChecking                        bool
	newEdgeName                            string
	newOverlayName                         string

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
	threads              []store.Thread
	threadFilter         string
	threadListSearch     string
	threadPage           int // zero-based
	threadTotal          int
	threadCapped         bool
	threadLoading        bool
	threadLoadingMore    bool
	threadVerified       bool
	threadRequest        uint64
	threadCancel         context.CancelFunc
	threadActivityToken  string
	threadTotalSteps     int
	threadFilteredSteps  int
	threadMsgCount       int
	threadToolCount      int
	threadSmashStepCount int
	threadM0Anchored     bool
	threadHasMore        bool
	threadSelectedRow    int
	threadListState      ui.ListState
	threadMsgSearch      string
	threadShowTools      bool
	threadShowProv       bool
	expandedTools        map[string]bool
	threadStepBodies     map[string]string
	threadStepLoading    map[string]bool
	threadStepErr        map[string]string
	threadBodyCancels    map[string]context.CancelFunc
	selectedThread       *store.Thread
	threadArtifacts      []pgstore.HGArtifact
	threadSteps          []store.ThreadStep
	threadSmashHits      []store.AgentHit
	lastImportReport     *importers.ImportReport

	// Live Agent Hit Flow (Agents page & active trace correlation)
	agentHitFeed         store.AgentHitFeed
	agentHitAllAgents    []store.AgentHitActor
	agentHitAgent        string
	agentHitFacet        string
	agentHitQuery        string
	agentHitDays         int
	agentHitSelected     int64
	agentHitAutoExpanded bool
	livePollActive       atomic.Bool

	// Write Guard
	guardToolInput            string
	guardArgInput             string
	guardIdentInput           string
	guardResult               *store.GuardCheckResponse
	guardRequest, pageRequest uint64
	guardChecking             bool

	// API Inspector
	endpoints         []api.EndpointDoc
	auditLogs         []store.APIAuditEntry
	apiSearch         string
	apiTagFilter      string
	apiPathInput      string
	apiBodyInput      string
	apiMethod         string
	apiResponse       string
	apiRequest        uint64
	closureSQLInput   string
	closureSQLOutput  string
	closureSQLError   string
	closureSQLRunning bool
	closureSQLRequest uint64

	// Settings & Connectors & Cross-Device Sync
	cfgView           config.Config
	magpieStatus      llm.MagpieStatus
	syncStatus        syncer.Status
	syncEnabled       bool
	syncMode          string // folder | remote | both
	syncFolderIn      string
	syncRemoteIn      string
	syncTokenIn       string
	syncReportMsg     string
	connectorQuery    string
	aiModelTab        string // "Magpie" | "OpenAI-Compatible" | "Offline"
	modelSearch       string
	modelGroup        string // "Recommended" | "Auto" | "Claude" | "GPT" | "Gemini" | "Kimi" | "All"
	llmTestMsg        string
	llmProvider       string
	llmBaseInput      string
	llmModelInput     string
	llmKeyInput       string
	llmEnabled        bool
	llmUsage          llm.UsageSnapshot
	llmUsagePeriod    string // "5h" | "today" | "7d" | "30d"
	llmLimitEditOpen  bool
	llmLimitWindow    string // "off" | "5h" | "day" | "week" | "month"
	llmLimitTokensIn  string
	llmLimitCostIn    string
	llmLimitStopPctIn string
	llmLimitErr       string
}

func newApplication(apiURL string) *application {
	cfg, _ := config.Load()
	return &application{
		cfg:               cfg,
		skillRoot:         defaultSkillRoot(),
		apiURL:            strings.TrimRight(apiURL, "/"),
		client:            &http.Client{Timeout: 30 * time.Second},
		events:            make(chan func(), 128),
		stopCh:            make(chan struct{}),
		shutdownDone:      make(chan struct{}),
		notify:            func() {},
		page:              pageHome,
		history:           []location{{page: pageHome}},
		memoryType:        "decision",
		searchTab:         "Memories",
		historyIndex:      0,
		settingsTab:       settingsConnectors,
		connectorTab:      "AI Tools",
		aiModelTab:        "Magpie",
		modelGroup:        "Recommended",
		llmUsagePeriod:    "today",
		llmLimitWindow:    "off",
		threadShowTools:   true,
		threadSelectedRow: -1,
		agentHitDays:      7,
		expandedTools:     map[string]bool{},
		threadStepBodies:  map[string]string{},
		threadStepLoading: map[string]bool{},
		threadStepErr:     map[string]string{},
		threadBodyCancels: map[string]context.CancelFunc{},
		apiMethod:         "GET",
		guardToolInput:    "restore_snapshot",
		guardArgInput:     "cluster=db1",
		guardIdentInput:   "cluster",
		apiPathInput:      "/status",
		closureSQLInput:   "SELECT doc_id, revision, eid, left(body, 120) AS preview FROM v_active_d LIMIT 10",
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
			a.livePollActive.Store(a.online && !a.booting && (a.page == pageAgents || (a.page == pageThreads && a.selectedThread != nil && a.threadVerified)))
			return smashTheme(c)
		}
	}
}

func (a *application) isShutdownDone() bool {
	if a.shutdownDone == nil {
		return false
	}
	select {
	case <-a.shutdownDone:
		return true
	default:
		return false
	}
}

func (a *application) claimEmbeddedForShutdown(onStage func(int, string)) stoppableEngine {
	a.daemonMu.Lock()
	a.shuttingDown = true
	bootDone := a.bootInFlight
	a.daemonMu.Unlock()

	if bootDone != nil {
		select {
		case <-bootDone:
		default:
			if onStage != nil {
				onStage(0, "Waiting for engine startup to settle…")
			}
			select {
			case <-bootDone:
			case <-time.After(6 * time.Second):
			}
		}
	}

	a.daemonMu.Lock()
	a.shutdownClaimed = true
	inst := a.embedded
	a.embedded = nil
	a.daemonMu.Unlock()
	return inst
}

func (a *application) runTeardown(onStage func(int, string)) {
	a.teardownOnce.Do(func() {
		if a.shutdownDone != nil {
			defer close(a.shutdownDone)
		}
		a.stopOnce.Do(func() {
			if a.stopCh != nil {
				close(a.stopCh)
			}
		})
		inst := a.claimEmbeddedForShutdown(onStage)
		if inst != nil {
			inst.CloseWithProgress(onStage)
		}
	})
	if a.shutdownDone != nil {
		<-a.shutdownDone
	}
}

func (a *application) shutdown() {
	a.runTeardown(nil)
}

func (a *application) forceQuit() {
	if a.forceExitFn != nil {
		a.forceExitFn()
	}
}

func (a *application) beginShutdown(onComplete, onForceExit func()) {
	if a.isShutdownDone() {
		if onComplete != nil {
			onComplete()
		}
		return
	}
	a.shutdownUIOnce.Do(func() {
		a.closing = true
		a.closingStep = 0
		a.closingStage = "Stopping HTTP/MCP & sync workers…"
		a.closingSlow = false
		a.forceExitFn = onForceExit
		a.jobsOpen = false
		a.searchOpen = false
		a.syncBootPage()
		if a.notify != nil {
			a.notify()
		}

		slowDelay := a.slowShutdownAfter
		if slowDelay <= 0 {
			slowDelay = 2500 * time.Millisecond
		}
		go func() {
			timer := time.NewTimer(slowDelay)
			defer timer.Stop()
			select {
			case <-a.shutdownDone:
			case <-timer.C:
				a.post(func() {
					if a.closing {
						a.closingSlow = true
					}
				})
			}
		}()

		go func() {
			a.runTeardown(func(step int, stage string) {
				a.post(func() {
					a.closingStep = step
					a.closingStage = stage
				})
			})
			if onComplete != nil {
				onComplete()
			}
		}()
	})
}

// bootOrAttach attaches to an already-running smashmemd if present; otherwise it boots the entire
// SmashMem engine (managed PG16 + SMASH store + importers + HTTP/MCP API) IN-PROCESS so launching
// SmashMem Desktop works standalone with zero separate daemon command.
func (a *application) bootOrAttach(cfg config.Config) {
	a.startLiveActivityPoller()
	a.cfg = cfg
	a.busy = true
	a.errMsg = ""
	a.noticeMsg = ""
	a.booting = true
	a.bootError = ""
	a.bootStep = 0
	a.bootStage = "Checking local engine…"
	a.syncBootPage()

	bootDone := make(chan struct{})
	a.daemonMu.Lock()
	a.bootInFlight = bootDone
	a.daemonMu.Unlock()

	go func() {
		defer close(bootDone)
		probe := &http.Client{Timeout: 400 * time.Millisecond}
		if resp, err := probe.Get(a.apiURL + "/health"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				a.post(func() {
					if a.closing {
						return
					}
					a.embeddedMode = false
					a.bootStep = 2
					a.bootStage = "Verifying provenance store…"
					a.refreshAll()
				})
				return
			}
		}

		a.post(func() {
			if a.booting && !a.closing {
				a.bootStep = 1
				a.bootStage = "Starting PostgreSQL 16 & SMASH kernel…"
			}
		})

		inst, err := daemon.Start(context.Background(), cfg, cfg.Sources.WatchEnabled)
		if err != nil {
			a.post(func() {
				if a.closing {
					return
				}
				a.busy = false
				a.online = false
				a.booting = false
				a.bootError = err.Error()
				a.errMsg = "Embedded engine failed to start: " + err.Error()
				a.syncBootPage()
			})
			return
		}
		a.daemonMu.Lock()
		if a.shutdownClaimed {
			a.daemonMu.Unlock()
			inst.Close()
			return
		}
		a.embedded = inst
		shuttingDown := a.shuttingDown
		a.daemonMu.Unlock()
		if shuttingDown {
			return
		}

		a.post(func() {
			if a.closing {
				return
			}
			a.embeddedMode = true
			a.apiURL = "http://" + inst.Addr
			a.bootStep = 2
			a.bootStage = "Verifying provenance store…"
			a.refreshAll()
		})
	}()
}

func (a *application) selectPage(p string) {
	a.navigate(location{page: p})
}

func (a *application) navigate(dest location) {
	if dest.page == a.page && dest.page != pageGraph && dest.thread == nil && a.selectedThread == nil && dest.memory == nil && a.selectedMemory == nil {
		a.refreshCurrentPage()
		return
	}
	a.history = append(a.history[:a.historyIndex+1], dest)
	a.moveTo(a.historyIndex + 1)
}

func (a *application) moveTo(index int) {
	if index < 0 || index >= len(a.history) {
		return
	}
	// Never revive cached evidence or late model responses through history.
	if a.page == pageAI {
		a.aiRequest++
		a.ai = assistantState{query: a.ai.query, seed: a.ai.seed}
	}
	if a.page == pageGraph {
		h := &a.history[a.historyIndex].graph
		h.selected, h.query = a.selectedNodeID, a.graphSearch
	}
	a.history[a.historyIndex].collectionQuery = a.collectionQuery
	a.historyIndex = index
	dest := a.history[index]
	if dest.page == pageGraph {
		a.selectedNodeID, a.graphSearch = dest.graph.selected, dest.graph.query
		a.pressedGraphNode = ""
	}
	a.page, a.selectedThread, a.selectedMemory = dest.page, dest.thread, dest.memory
	a.memHistory = nil
	if a.page != pageGuard {
		a.resetGuard()
	}
	a.memLinkOpen, a.memComposer = false, false
	a.memLinkDst = ""
	a.cancelMemoryRequest()
	a.memoryRequest++
	a.cancelCollectionRequest()
	a.collectionRequest++
	a.cancelGraphRequest()
	a.graphRequest++
	a.graphExpanding = false
	a.graphExpandErr = ""
	a.graphPreserveViewport = false
	a.clearAnalysis()
	a.collectionQuery = dest.collectionQuery
	a.closeGlobalSearch()
	a.cancelThreadRequests()
	a.threadRequest++
	a.threadSteps, a.threadArtifacts, a.threadSmashHits = nil, nil, nil
	a.threadStepBodies = map[string]string{}
	a.threadStepLoading = map[string]bool{}
	a.threadStepErr = map[string]string{}
	a.threadActivityToken = ""
	a.threadTotalSteps, a.threadFilteredSteps = 0, 0
	a.threadMsgCount, a.threadToolCount, a.threadSmashStepCount = 0, 0, 0
	a.threadM0Anchored, a.threadHasMore, a.threadLoadingMore = false, false, false
	a.threadSelectedRow = -1
	a.threadListState = ui.ListState{}
	a.threadMsgSearch = ""
	a.errMsg = ""
	a.jobsOpen = false
	a.expandedJob = ""
	a.resetAPIResponse()
	a.resetClosureSQL()
	a.noticeMsg = ""
	a.refreshCurrentPage()
}

func (a *application) goBack()    { a.moveTo(a.historyIndex - 1) }
func (a *application) goForward() { a.moveTo(a.historyIndex + 1) }

// A directory link always returns to the directory, even when a search or
// timeline opened the reader. History arrows still follow the actual route.
func (a *application) showDirectory(page string) {
	if a.historyIndex > 0 {
		prev := a.history[a.historyIndex-1]
		if prev.page == page && prev.memory == nil && prev.thread == nil {
			a.goBack()
			return
		}
	}
	a.selectPage(page)
}

func (a *application) openMemoryByDoc(doc string) {
	doc = strings.TrimSpace(doc)
	if doc == "" {
		return
	}
	a.pageRequest++
	req := a.pageRequest
	go func() {
		var m store.Memory
		err := a.getJSON("/api/v1/memories/"+url.PathEscape(doc), &m)
		a.post(func() {
			if req != a.pageRequest {
				return
			}
			if err != nil {
				a.errMsg = err.Error()
				return
			}
			if m.Doc != "" {
				a.navigate(location{page: pageMemories, memory: &m})
			}
		})
	}()
}

func (a *application) openThreadByID(threadID string) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	a.navigate(location{page: pageThreads, thread: &store.Thread{ThreadID: threadID, Title: threadID}})
}

func (a *application) startLiveActivityPoller() {
	a.livePollOnce.Do(func() {
		stopCh := a.stopCh
		go func() {
			tk := time.NewTicker(3500 * time.Millisecond)
			defer tk.Stop()
			for {
				select {
				case <-stopCh:
					return
				case <-tk.C:
				}
				// Zero wakeups / repaints when idle on Diary Graph, Home, Memories, or Settings
				// so macOS App Nap & GPU idle sleep engage cleanly.
				if !a.livePollActive.Load() {
					continue
				}
				var curPage, agFilter, agQuery, tid, sinceTok, curSessID, curSourceID string
				var agDays int
				var online, thVerified bool
				var pageReq, threadReq uint64
				doneSnap := make(chan struct{})
				snapFn := func() {
					online = a.online && !a.booting
					curPage = a.page
					pageReq = a.pageRequest
					threadReq = a.threadRequest
					thVerified = a.threadVerified
					agFilter = a.agentHitAgent
					agQuery = a.agentHitQuery
					agDays = a.agentHitDays
					sinceTok = a.threadActivityToken
					if a.selectedThread != nil {
						tid = a.selectedThread.ThreadID
						curSessID = a.selectedThread.SessionID
						curSourceID = a.selectedThread.SourceID
					}
					close(doneSnap)
				}
				select {
				case <-stopCh:
					return
				case a.events <- snapFn:
					if a.notify != nil {
						a.notify()
					}
				default:
					continue
				}
				select {
				case <-stopCh:
					return
				case <-doneSnap:
				case <-time.After(time.Second):
					continue
				}
				if !online {
					continue
				}
				if curPage == pageAgents {
					if agDays <= 0 {
						agDays = 7
					}
					path := fmt.Sprintf("/api/v1/activity/hits?limit=60&days=%d&agent=%s&q=%s",
						agDays, url.QueryEscape(agFilter), url.QueryEscape(strings.TrimSpace(agQuery)))
					var feed store.AgentHitFeed
					if err := a.getJSON(path, &feed); err == nil {
						a.post(func() {
							if a.page == pageAgents && a.pageRequest == pageReq {
								a.agentHitFeed = feed
								if agFilter == "" && len(feed.Summary.Agents) > 0 {
									a.agentHitAllAgents = feed.Summary.Agents
								}
								a.ensureDefaultHitExpanded()
							}
						})
					}
				} else if curPage == pageThreads && tid != "" && thVerified {
					pollCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					_ = a.pollThreadActivityWithToken(pollCtx, tid, threadReq, sinceTok, curSessID, curSourceID)
					cancel()
				}
			}
		}()
	})
}

func (a *application) refreshAll() {
	a.busy = true
	a.errMsg = ""
	go func() {
		var (
			wg    sync.WaitGroup
			st    statusPayload
			stErr error
			jb    struct {
				Jobs []store.Job `json:"jobs"`
			}
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			stErr = a.getJSON("/status", &st)
		}()
		go func() {
			defer wg.Done()
			_ = a.getJSON("/api/v1/jobs?limit=8", &jb)
		}()
		wg.Wait()
		if stErr != nil {
			a.post(func() {
				a.busy = false
				a.online = false
				a.errMsg = "smashmemd offline at " + a.apiURL
				if a.booting {
					a.booting = false
					a.bootError = stErr.Error()
					a.syncBootPage()
				}
			})
			return
		}
		a.post(func() {
			a.online = true
			a.status = st
			a.jobs = jb.Jobs
			a.busy = false
			if a.booting {
				a.bootStep = 3
				a.bootStage = "Loading workspace…"
			}
			a.refreshCurrentPage()
			if a.booting && a.page != pageHome && a.page != pageGraph {
				a.finishBoot()
			}
		})
	}()
}

func (a *application) refreshCurrentPage() {
	a.pageRequest++
	switch a.page {
	case pageAI:
		if a.ai.seed != "" && !a.ai.pending {
			a.ai = assistantState{query: a.ai.query, seed: a.ai.seed}
			a.runClosureCheck(a.ai.seed)
		}
	case pageGuard:
		a.resetGuard()
	case pageHome, pageContext:
		a.homeMemories, a.homeThreads = nil, nil
		if !a.wmEditing {
			a.wm = store.WorkingMemory{}
			a.wmEditor = ""
		}
		go a.loadPageData(a.page, a.pageRequest, a.llmUsagePeriod)
	case pageThreads:
		a.refreshThreads()
	case pageMemories:
		a.refreshMemories()
	case pageArtifacts, pageLibrary:
		a.refreshCollection()
	case pageGraph:
		a.refreshGraph()
	case pageAgents:
		a.refreshAgents()
	default:
		go a.loadPageData(a.page, a.pageRequest, a.llmUsagePeriod)
	}
}

func (a *application) refreshAgents() {
	request := a.pageRequest
	days := a.agentHitDays
	if days <= 0 {
		days = 7
	}
	agFilter := a.agentHitAgent
	agQuery := strings.TrimSpace(a.agentHitQuery)
	go func() {
		path := fmt.Sprintf("/api/v1/activity/hits?limit=60&days=%d&agent=%s&q=%s",
			days, url.QueryEscape(agFilter), url.QueryEscape(agQuery))
		var feed store.AgentHitFeed
		err := a.getJSON(path, &feed)
		a.post(func() {
			if request != a.pageRequest {
				return
			}
			if err != nil {
				a.errMsg = err.Error()
				return
			}
			a.agentHitFeed = feed
			if agFilter == "" && len(feed.Summary.Agents) > 0 {
				a.agentHitAllAgents = feed.Summary.Agents
			}
			a.ensureDefaultHitExpanded()
		})
	}()
}

func (a *application) loadPageData(p string, request uint64, usagePeriod string) {
	post := func(update func()) {
		a.post(func() {
			if request == a.pageRequest {
				update()
			}
		})
	}
	switch p {
	case pageSkills:
		names, err := installedSkills(a.skillRoot)
		post(func() {
			a.skillNames = names
			a.skillsLoaded = true
			a.skillError = ""
			if err != nil {
				a.skillError = err.Error()
			}
		})
	case pageHome, pageContext:
		var (
			wg       sync.WaitGroup
			mu       sync.Mutex
			firstErr error
			wm       store.WorkingMemory
			memories struct{ Memories []store.Memory }
			threads  struct{ Threads []store.Thread }
		)
		recordErr := func(err error) {
			if err == nil {
				return
			}
			mu.Lock()
			if firstErr == nil {
				firstErr = err
			}
			mu.Unlock()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			recordErr(a.getJSON("/api/v1/working-memory", &wm))
		}()
		if p == pageHome {
			wg.Add(2)
			go func() {
				defer wg.Done()
				recordErr(a.getJSON("/api/v1/memories?limit=16", &memories))
			}()
			go func() {
				defer wg.Done()
				recordErr(a.getJSON("/api/v1/threads?summary=1&limit=16", &threads))
			}()
		}
		wg.Wait()
		post(func() {
			if firstErr != nil {
				a.errMsg = firstErr.Error()
				if p == pageHome && a.booting {
					a.finishBoot()
				}
				return
			}
			if !a.wmEditing {
				a.wm = wm
				a.wmEditor = wm.Content
			}
			if p == pageHome {
				a.homeMemories = memories.Memories
				a.homeThreads = threads.Threads
				if a.booting {
					a.finishBoot()
				}
			}
		})
	case pageAPI:
		var (
			wg  sync.WaitGroup
			eps struct {
				Endpoints []api.EndpointDoc `json:"endpoints"`
			}
			aud struct {
				Requests []store.APIAuditEntry `json:"requests"`
			}
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = a.getJSON("/api/v1/endpoints", &eps)
		}()
		go func() {
			defer wg.Done()
			_ = a.getJSON("/api/v1/audit/requests?limit=40", &aud)
		}()
		wg.Wait()
		post(func() {
			a.endpoints = eps.Endpoints
			a.auditLogs = aud.Requests
		})
	case pageSettings:
		var wg sync.WaitGroup
		wg.Add(5)
		go func() {
			defer wg.Done()
			var cfg config.Config
			if err := a.getJSON("/api/v1/config", &cfg); err == nil {
				post(func() {
					firstLoad := a.cfgView.HomeDir == ""
					a.cfgView = cfg
					a.llmEnabled = cfg.LLM.Enabled
					a.llmProvider = cfg.LLM.Provider
					a.llmBaseInput = cfg.LLM.BaseURL
					a.llmModelInput = cfg.LLM.Model
					a.llmKeyInput = cfg.LLM.APIKey
					a.syncTokenIn = cfg.Sync.RemoteToken
					a.syncLLMLimitInputs(cfg.LLM.Limits)
					if firstLoad && cfg.LLM.Enabled && !strings.EqualFold(cfg.LLM.Provider, "magpie") && !strings.Contains(cfg.LLM.BaseURL, ":3425") {
						a.aiModelTab = "OpenAI-Compatible"
					}
				})
			}
		}()
		go func() {
			defer wg.Done()
			period := usagePeriod
			if period == "" {
				period = "today"
			}
			var snap llm.UsageSnapshot
			if err := a.getJSON("/api/v1/llm/usage?period="+url.QueryEscape(period), &snap); err == nil {
				post(func() { a.llmUsage = snap })
			}
		}()
		go func() {
			defer wg.Done()
			var mp llm.MagpieStatus
			if err := a.getJSON("/api/v1/llm/magpie", &mp); err == nil {
				post(func() { a.magpieStatus = mp })
			}
		}()
		go func() {
			defer wg.Done()
			var sy syncer.Status
			if err := a.getJSON("/api/v1/sync/status", &sy); err == nil {
				post(func() {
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
		}()
		go func() {
			defer wg.Done()
			var ov, et store.ThreeLayerGraph
			var wg2 sync.WaitGroup
			var ovErr, etErr error
			wg2.Add(2)
			go func() {
				defer wg2.Done()
				ovErr = a.getJSON("/api/v1/graph/overlays", &ov)
			}()
			go func() {
				defer wg2.Done()
				etErr = a.getJSON("/api/v1/graph/edge-types", &et)
			}()
			wg2.Wait()
			post(func() {
				if ovErr != nil {
					a.errMsg = ovErr.Error()
					return
				}
				if etErr != nil {
					a.errMsg = etErr.Error()
					return
				}
				g := ov
				g.EdgeTypes = et.EdgeTypes
				a.registry = g
			})
		}()
		wg.Wait()
	}
}

func (a *application) cancelSearchRequest() {
	if a.searchCancel != nil {
		a.searchCancel()
		a.searchCancel = nil
	}
}

func (a *application) closeGlobalSearch() {
	a.cancelSearchRequest()
	a.searchRequest++
	a.searchLoading = false
	a.searchOpen = false
}

func (a *application) cancelMemoryRequest() {
	if a.memoryCancel != nil {
		a.memoryCancel()
		a.memoryCancel = nil
	}
}

func (a *application) cancelCollectionRequest() {
	if a.collectionCancel != nil {
		a.collectionCancel()
		a.collectionCancel = nil
	}
}

func (a *application) runGlobalSearch() {
	a.cancelSearchRequest()
	a.searchRequest++
	req := a.searchRequest
	q := url.QueryEscape(strings.TrimSpace(a.searchQuery))
	a.searchLoading = true
	a.searchResults, a.searchThreads, a.searchNodes = nil, nil, nil
	a.searchError = ""
	tab := a.searchTab
	reqCtx, cancel := context.WithCancel(context.Background())
	a.searchCancel = cancel
	go func() {
		var out struct {
			Memories []store.Memory
			Threads  []store.Thread
			Nodes    []store.GraphNode
		}
		path := "/api/v1/memories?limit=16&q=" + q
		switch tab {
		case pageThreads:
			path = "/api/v1/threads?summary=1&limit=16&q=" + q
		case pageLibrary, pageArtifacts:
			path = collectionPath(tab, q)
		}
		err := a.getJSONCtx(reqCtx, path, &out)
		a.post(func() {
			if req != a.searchRequest {
				return
			}
			a.searchLoading = false
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				a.searchError = err.Error()
			}
			a.searchResults = out.Memories
			a.searchThreads = out.Threads
			a.searchNodes = out.Nodes
		})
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
				a.noticeMsg = ""
				a.errMsg = err.Error()
				return
			}
			a.lastImportReport = &rep
			a.noticeMsg = fmt.Sprintf("Synced %d sessions (%d skipped)", rep.Imported, rep.Skipped)
			a.refreshAll()
		})
	}()
}

// Only change UI state on the event loop and only confirm successful writes.
func (a *application) submitAction(method, path string, in, out any, success func()) {
	a.errMsg, a.noticeMsg = "", ""
	go func() {
		err := a.sendJSON(method, path, in, out)
		a.post(func() {
			if err != nil {
				a.errMsg = err.Error()
				return
			}
			success()
		})
	}()
}

func (a *application) distillThread(threadID string) {
	var out struct {
		Committed int              `json:"committed"`
		Proposals []store.Proposal `json:"proposals"`
	}
	a.submitAction("POST", "/api/v1/llm/distill/"+url.PathEscape(threadID), struct{}{}, &out, func() {
		n := max(out.Committed, len(out.Proposals))
		switch n {
		case 0:
			a.noticeMsg = "No new memories to distill"
		case 1:
			a.noticeMsg = "Distilled 1 memory into Layer D"
		default:
			a.noticeMsg = fmt.Sprintf("Distilled %d memories into Layer D", n)
		}
		a.refreshAll()
	})
}

func (a *application) suggestMemoryLinks(doc string) {
	var out struct {
		LinksAdded int              `json:"links_added"`
		HeadID     string           `json:"head_id"`
		Proposals  []store.Proposal `json:"proposals"`
	}
	a.submitAction("POST", "/api/v1/llm/suggest-links/"+url.PathEscape(doc), struct{}{}, &out, func() {
		if out.HeadID != "" && a.selectedMemory != nil && a.selectedMemory.Doc == doc {
			next := *a.selectedMemory
			next.ID = out.HeadID
			a.selectedMemory = &next
			a.history[a.historyIndex].memory = &next
		}
		n := max(out.LinksAdded, len(out.Proposals))
		switch n {
		case 0:
			a.noticeMsg = "No new related memories found"
		case 1:
			a.noticeMsg = "Linked 1 related memory"
		default:
			a.noticeMsg = fmt.Sprintf("Linked %d related memories", n)
		}
		a.refreshAll()
	})
}

func (a *application) clearAnalysis() {
	a.analyzerRequest++
	a.closureRequest++
	a.closureChecking = false
	a.analysisResult = nil
	a.closureResult = nil
}

func (a *application) inspectNode(id string) {
	if a.selectedNodeID != id {
		a.clearAnalysis()
		a.noticeMsg = ""
	}
	a.selectedNodeID = id
	if a.page == pageGraph && a.graphLocation().root() {
		h := &a.history[a.historyIndex].graph
		h.anchor = ""
		for _, n := range a.graphData.Nodes {
			if n.ID == id {
				h.anchor, _ = n.Properties["anchor"].(string)
				break
			}
		}
	}
}

func (a *application) runAnalyzer(name, nodeID string) {
	a.analyzerRequest++
	a.analysisResult = nil
	req := a.analyzerRequest
	go func() {
		var res store.AnalysisResult
		err := a.postJSON("/api/v1/graph/analyzers/"+url.PathEscape(name)+"/run", store.AnalysisRequest{NodeID: nodeID}, &res)
		a.post(func() {
			if req != a.analyzerRequest {
				return
			}
			if err != nil {
				a.errMsg = err.Error()
				return
			}
			a.analysisResult = &res
		})
	}()
}

func (a *application) runClosureCheck(doc string) {
	a.closureRequest++
	request := a.closureRequest
	a.closureChecking = true
	a.closureResult = nil
	a.errMsg = ""
	go func() {
		var del pgstore.Delivery
		err := a.postJSON("/api/v1/graph/closure", map[string]any{"docs": []string{doc}}, &del)
		a.post(func() {
			if request != a.closureRequest {
				return
			}
			a.closureChecking = false
			if err != nil {
				a.errMsg = err.Error()
				return
			}
			a.closureResult = &del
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
	unitType := a.memoryType
	var labels []string
	for _, l := range strings.Split(a.memLabelsInput, ",") {
		if l = strings.TrimSpace(l); l != "" {
			labels = append(labels, l)
		}
	}
	go func() {
		var m store.Memory
		err := a.postJSON("/api/v1/memories", store.AddMemoryInput{
			Title: title, Body: body, UnitType: unitType, Labels: labels, Origin: "desktop",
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
			a.navigate(location{page: pageMemories, memory: &m})
			a.noticeMsg = "Memory saved"
			a.refreshAll()
		})
	}()
}

const (
	threadPageSize     = 20
	threadStepPageSize = 60
	threadToolPreviewB = 4096
)

func (a *application) showThreadPage(page int) {
	a.threadPage = page
	a.refreshThreads()
}

func (a *application) cancelThreadRequests() {
	if a.threadCancel != nil {
		a.threadCancel()
		a.threadCancel = nil
	}
	for id, cancel := range a.threadBodyCancels {
		if cancel != nil {
			cancel()
		}
		delete(a.threadBodyCancels, id)
	}
}

func (a *application) clearWithheldThread(msg string) {
	a.cancelThreadRequests()
	a.threadRequest++
	a.threadLoading = false
	a.threadLoadingMore = false
	a.threadVerified = false
	a.threadSteps, a.threadArtifacts, a.threadSmashHits = nil, nil, nil
	a.threadStepBodies = map[string]string{}
	a.threadStepLoading = map[string]bool{}
	a.threadStepErr = map[string]string{}
	a.expandedTools = map[string]bool{}
	a.threadActivityToken = ""
	a.threadTotalSteps, a.threadFilteredSteps = 0, 0
	a.threadMsgCount, a.threadToolCount, a.threadSmashStepCount = 0, 0, 0
	a.threadM0Anchored, a.threadHasMore = false, false
	a.threadSelectedRow = -1
	a.threadListState = ui.ListState{}
	a.errMsg = msg
}

func isRouteNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.HasPrefix(msg, "HTTP 404:") && strings.Contains(msg, "404 page not found")
}

func isWithheldOrMissingErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.HasPrefix(err.Error(), "HTTP 404:") && !isRouteNotFoundErr(err)
}

func (a *application) pollThreadActivityOnce(ctx context.Context, tid string, threadReq uint64) error {
	sinceTok := a.threadActivityToken
	curSessID := ""
	curSourceID := ""
	if a.selectedThread != nil {
		curSessID = a.selectedThread.SessionID
		curSourceID = a.selectedThread.SourceID
	}
	return a.pollThreadActivityWithToken(ctx, tid, threadReq, sinceTok, curSessID, curSourceID)
}

func (a *application) pollThreadActivityWithToken(ctx context.Context, tid string, threadReq uint64, sinceTok, curSessID, curSourceID string) error {
	path := fmt.Sprintf("/api/v1/threads/%s/activity?limit=40&since_token=%s",
		url.PathEscape(tid), url.QueryEscape(sinceTok))
	var act store.ThreadActivityResult
	err := a.getJSONCtx(ctx, path, &act)
	if err != nil {
		if isWithheldOrMissingErr(err) {
			a.post(func() {
				if a.page == pageThreads && a.threadRequest == threadReq &&
					a.selectedThread != nil && a.selectedThread.ThreadID == tid {
					a.clearWithheldThread("Conversation unavailable. The source may have been withdrawn.")
				}
			})
		}
		return err
	}
	a.post(func() {
		if a.page != pageThreads || !a.threadVerified || a.threadRequest != threadReq ||
			a.selectedThread == nil || a.selectedThread.ThreadID != tid {
			return
		}
		a.threadActivityToken = act.RevisionToken
		a.selectedThread.SmashCallCount = act.SmashCallCount
		a.selectedThread.LastSmashOutcome = act.LastSmashOutcome
		a.selectedThread.TurnCount = act.TurnCount
		a.selectedThread.ArtifactCount = act.ArtifactCount
		if !act.Unchanged {
			a.threadSmashHits = act.SmashHits
		}
		sessionChanged := act.SessionID != "" && curSessID != "" && act.SessionID != curSessID
		sourceChanged := act.SourceID != "" && curSourceID != "" && act.SourceID != curSourceID
		if sessionChanged || sourceChanged {
			a.refreshThreads()
		}
	})
	return nil
}

func (a *application) setThreadMsgSearch(q string) {
	a.threadMsgSearch = q
	if a.selectedThread == nil || !a.threadVerified {
		return
	}
	a.reloadThreadStepsWindow()
}

func (a *application) toggleThreadTools() {
	a.threadShowTools = !a.threadShowTools
	if a.selectedThread == nil || !a.threadVerified {
		return
	}
	a.reloadThreadStepsWindow()
}

func (a *application) jumpThreadSearchMatch(delta int) {
	if len(a.threadSteps) == 0 {
		return
	}
	next := a.threadSelectedRow + delta
	if a.threadSelectedRow < 0 {
		if delta >= 0 {
			next = 0
		} else {
			next = len(a.threadSteps) - 1
		}
	} else {
		next = (next%len(a.threadSteps) + len(a.threadSteps)) % len(a.threadSteps)
	}
	a.threadSelectedRow = next
	a.threadListState.ScrollTo(next, ui.Center)
}

func (a *application) reloadThreadStepsWindow() {
	if a.selectedThread == nil {
		return
	}
	a.cancelThreadRequests()
	a.threadRequest++
	request := a.threadRequest
	a.threadLoading = true
	a.threadLoadingMore = false
	a.threadSelectedRow = -1
	a.threadListState = ui.ListState{}
	reqCtx, cancel := context.WithCancel(context.Background())
	a.threadCancel = cancel

	tid := a.selectedThread.ThreadID
	sid := a.selectedThread.SessionID
	q := strings.TrimSpace(a.threadMsgSearch)
	includeTools := a.threadShowTools
	path := fmt.Sprintf("/api/v1/threads/%s/steps?offset=0&limit=%d&include_tools=%s&preview_bytes=%d&include_thread=0&session_id=%s&q=%s",
		url.PathEscape(tid), threadStepPageSize, bool01(includeTools), threadToolPreviewB, url.QueryEscape(sid), url.QueryEscape(q))

	go func() {
		var page store.ThreadStepsPageResult
		err := a.getJSONCtx(reqCtx, path, &page)
		a.post(func() {
			if request != a.threadRequest {
				return
			}
			a.threadLoading = false
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				if isWithheldOrMissingErr(err) {
					a.clearWithheldThread("Conversation unavailable. The source may have been withdrawn.")
					return
				}
				if !isRouteNotFoundErr(err) {
					a.errMsg = err.Error()
				}
				return
			}
			if page.VersionChanged {
				a.refreshThreads()
				return
			}
			a.threadSteps = page.Steps
			a.threadTotalSteps = page.TotalSteps
			a.threadFilteredSteps = page.FilteredSteps
			a.threadMsgCount = page.MsgCount
			a.threadToolCount = page.ToolCount
			a.threadSmashStepCount = page.SmashStepCount
			a.threadM0Anchored = page.M0Anchored
			a.threadHasMore = page.HasMore
			if page.RevisionToken != "" {
				a.threadActivityToken = page.RevisionToken
			}
			if q != "" && len(a.threadSteps) > 0 {
				a.threadSelectedRow = 0
			}
		})
	}()
}

func (a *application) loadMoreThreadSteps() {
	if a.selectedThread == nil || !a.threadVerified || !a.threadHasMore || a.threadLoading || a.threadLoadingMore {
		return
	}
	a.threadLoadingMore = true
	request := a.threadRequest
	reqCtx, cancel := context.WithCancel(context.Background())
	prevCancel := a.threadCancel
	a.threadCancel = func() {
		cancel()
		if prevCancel != nil {
			prevCancel()
		}
	}

	tid := a.selectedThread.ThreadID
	sid := a.selectedThread.SessionID
	offset := len(a.threadSteps)
	q := strings.TrimSpace(a.threadMsgSearch)
	includeTools := a.threadShowTools
	path := fmt.Sprintf("/api/v1/threads/%s/steps?offset=%d&limit=%d&include_tools=%s&preview_bytes=%d&include_thread=0&session_id=%s&q=%s",
		url.PathEscape(tid), offset, threadStepPageSize, bool01(includeTools), threadToolPreviewB, url.QueryEscape(sid), url.QueryEscape(q))

	go func() {
		var page store.ThreadStepsPageResult
		err := a.getJSONCtx(reqCtx, path, &page)
		a.post(func() {
			if request != a.threadRequest {
				return
			}
			a.threadLoadingMore = false
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				if isWithheldOrMissingErr(err) {
					a.clearWithheldThread("Conversation unavailable. The source may have been withdrawn.")
					return
				}
				return
			}
			if page.VersionChanged {
				a.refreshThreads()
				return
			}
			seen := make(map[string]struct{}, len(a.threadSteps))
			for _, st := range a.threadSteps {
				seen[st.ID] = struct{}{}
			}
			for _, st := range page.Steps {
				if _, dup := seen[st.ID]; !dup {
					a.threadSteps = append(a.threadSteps, st)
				}
			}
			a.threadTotalSteps = page.TotalSteps
			a.threadFilteredSteps = page.FilteredSteps
			a.threadHasMore = page.HasMore
			if page.RevisionToken != "" {
				a.threadActivityToken = page.RevisionToken
			}
		})
	}()
}

func (a *application) toggleThreadToolStep(st store.ThreadStep) {
	next := !a.expandedTools[st.ID]
	a.expandedTools[st.ID] = next
	if !next || !st.BodyTruncated || a.selectedThread == nil || !a.threadVerified {
		return
	}
	if _, loaded := a.threadStepBodies[st.ID]; loaded || a.threadStepLoading[st.ID] {
		return
	}
	a.threadStepLoading[st.ID] = true
	delete(a.threadStepErr, st.ID)
	if prev, ok := a.threadBodyCancels[st.ID]; ok && prev != nil {
		prev()
	}
	reqCtx, cancel := context.WithCancel(context.Background())
	a.threadBodyCancels[st.ID] = cancel

	request := a.threadRequest
	tid := a.selectedThread.ThreadID
	sid := a.selectedThread.SessionID
	stepID := st.ID
	path := fmt.Sprintf("/api/v1/threads/%s/steps/%s?session_id=%s",
		url.PathEscape(tid), url.PathEscape(stepID), url.QueryEscape(sid))

	go func() {
		var out store.ThreadStepDetailResult
		err := a.getJSONCtx(reqCtx, path, &out)
		a.post(func() {
			if request != a.threadRequest {
				return
			}
			delete(a.threadStepLoading, stepID)
			delete(a.threadBodyCancels, stepID)
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				if isWithheldOrMissingErr(err) {
					a.clearWithheldThread("Conversation unavailable. The source may have been withdrawn.")
					return
				}
				a.threadStepErr[stepID] = err.Error()
				return
			}
			if out.VersionChanged {
				a.refreshThreads()
				return
			}
			a.threadStepBodies[stepID] = out.Step.Body
		})
	}()
}

// Snapshot the UI state before starting I/O. A newer search or navigation
// invalidates both successes and errors from older requests.
func (a *application) refreshThreads() {
	a.cancelThreadRequests()
	a.threadRequest++
	request := a.threadRequest
	a.threadLoading = true
	a.threadLoadingMore = false
	a.threadVerified = false
	a.threadSteps, a.threadArtifacts, a.threadSmashHits = nil, nil, nil
	a.threadStepBodies = map[string]string{}
	a.threadStepLoading = map[string]bool{}
	a.threadStepErr = map[string]string{}
	a.threadActivityToken = ""
	a.threadTotalSteps, a.threadFilteredSteps = 0, 0
	a.threadMsgCount, a.threadToolCount, a.threadSmashStepCount = 0, 0, 0
	a.threadM0Anchored, a.threadHasMore = false, false
	a.threadSelectedRow = -1
	a.threadListState = ui.ListState{}
	a.errMsg = ""
	detail := a.selectedThread
	reqCtx, cancel := context.WithCancel(context.Background())
	a.threadCancel = cancel

	if detail != nil {
		tid := detail.ThreadID
		q := strings.TrimSpace(a.threadMsgSearch)
		includeTools := a.threadShowTools
		stepsPath := fmt.Sprintf("/api/v1/threads/%s/steps?offset=0&limit=%d&include_tools=%s&preview_bytes=%d&include_thread=1&q=%s",
			url.PathEscape(tid), threadStepPageSize, bool01(includeTools), threadToolPreviewB, url.QueryEscape(q))
		go func() {
			var page store.ThreadStepsPageResult
			err := a.getJSONCtx(reqCtx, stepsPath, &page)
			if err != nil && isRouteNotFoundErr(err) {
				// Backward compatibility with older smashmemd lacking /steps pagination.
				var legacy struct {
					Thread    store.Thread         `json:"thread"`
					Artifacts []pgstore.HGArtifact `json:"artifacts"`
					Steps     []store.ThreadStep   `json:"steps"`
					SmashHits []store.AgentHit     `json:"smash_hits"`
				}
				legacyErr := a.getJSONCtx(reqCtx, "/api/v1/threads/"+url.PathEscape(tid), &legacy)
				a.post(func() {
					if request != a.threadRequest {
						return
					}
					a.threadLoading = false
					if legacyErr != nil {
						if errors.Is(legacyErr, context.Canceled) {
							return
						}
						if strings.HasPrefix(legacyErr.Error(), "HTTP 404:") {
							a.errMsg = "Conversation unavailable. The source may have been withdrawn."
							return
						}
						a.errMsg = legacyErr.Error()
						return
					}
					a.threadVerified = true
					a.selectedThread = &legacy.Thread
					a.threadArtifacts, a.threadSteps, a.threadSmashHits = legacy.Artifacts, legacy.Steps, legacy.SmashHits
					a.threadTotalSteps = len(legacy.Steps)
					a.threadFilteredSteps = len(legacy.Steps)
					a.threadM0Anchored = len(legacy.Steps) > 0 && legacy.Steps[0].Digest != ""
				})
				return
			}
			a.post(func() {
				if request != a.threadRequest {
					return
				}
				a.threadLoading = false
				if err != nil {
					if errors.Is(err, context.Canceled) {
						return
					}
					if strings.HasPrefix(err.Error(), "HTTP 404:") {
						a.errMsg = "Conversation unavailable. The source may have been withdrawn."
						return
					}
					a.errMsg = err.Error()
					return
				}
				a.threadVerified = true
				if page.Thread != nil {
					a.selectedThread = page.Thread
				}
				a.threadSteps = page.Steps
				a.threadSmashHits = page.SmashHits
				a.threadActivityToken = page.RevisionToken
				a.threadTotalSteps = page.TotalSteps
				a.threadFilteredSteps = page.FilteredSteps
				a.threadMsgCount = page.MsgCount
				a.threadToolCount = page.ToolCount
				a.threadSmashStepCount = page.SmashStepCount
				a.threadM0Anchored = page.M0Anchored
				a.threadHasMore = page.HasMore
				if q != "" && len(a.threadSteps) > 0 {
					a.threadSelectedRow = 0
				}
			})
		}()
		return
	}

	offset := a.threadPage * threadPageSize
	filters := "&source=" + url.QueryEscape(a.threadFilter) + "&q=" + url.QueryEscape(strings.TrimSpace(a.threadListSearch))
	path := fmt.Sprintf("/api/v1/threads?summary=1&limit=%d&offset=%d", threadPageSize, offset) + filters
	go func() {
		var out struct {
			Threads []store.Thread `json:"threads"`
			Offset  *int           `json:"offset"`
			Total   int            `json:"total"`
		}
		err := a.getJSONCtx(reqCtx, path, &out)
		// Older running engines ignore offset and report only the number
		// returned. Read their bounded result and paginate it locally.
		capped := false
		if err == nil && out.Offset == nil && len(out.Threads) == threadPageSize {
			err = a.getJSONCtx(reqCtx, "/api/v1/threads?summary=1&limit=200"+filters, &out)
			out.Total = len(out.Threads)
			capped = out.Total == 200
			out.Threads = out.Threads[min(offset, out.Total):min(offset+threadPageSize, out.Total)]
		}
		a.post(func() {
			if request != a.threadRequest {
				return
			}
			a.threadLoading = false
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				a.errMsg = err.Error()
				return
			}
			if last := max(0, out.Total-1) / threadPageSize; a.threadPage > last {
				a.showThreadPage(last)
				return
			}
			a.threads, a.threadTotal, a.threadCapped = out.Threads, out.Total, capped
		})
	}()
}

func (a *application) resetGuard() {
	a.guardRequest++
	a.guardChecking = false
	a.guardResult = nil
}

func (a *application) runGuardCheckAction() {
	a.resetGuard()
	a.errMsg = ""
	tool := strings.TrimSpace(a.guardToolInput)
	if tool == "" {
		a.errMsg = "Enter a tool name."
		return
	}
	callArgs := map[string]any{}
	if strings.TrimSpace(a.guardArgInput) != "" {
		for _, pair := range strings.Split(a.guardArgInput, ",") {
			k, v, ok := strings.Cut(pair, "=")
			k, v = strings.TrimSpace(k), strings.TrimSpace(v)
			if !ok || k == "" || v == "" || callArgs[k] != nil {
				a.errMsg = "Use comma-separated key=value pairs with unique names."
				return
			}
			callArgs[k] = v
		}
	}
	var idents []string
	for _, k := range strings.Split(a.guardIdentInput, ",") {
		if k = strings.TrimSpace(k); k != "" {
			if callArgs[k] == nil {
				a.errMsg = "Missing argument for identity key “" + k + "”."
				return
			}
			idents = append(idents, k)
		}
	}
	a.guardChecking = true
	request := a.guardRequest
	go func() {
		var res store.GuardCheckResponse
		err := a.postJSON("/api/v1/guard/check", map[string]any{
			"tools":      map[string]string{tool: "write"},
			"ident_args": idents,
			"calls":      []map[string]any{{"tool": tool, "args": callArgs}},
		}, &res)
		a.post(func() {
			if request != a.guardRequest {
				return
			}
			a.guardChecking = false
			if err != nil {
				a.errMsg = err.Error()
				return
			}
			a.guardResult = &res
		})
	}()
}

func (a *application) resetAPIResponse() {
	a.apiRequest++
	a.apiResponse = ""
}

func (a *application) resetClosureSQL() {
	a.closureSQLRequest++
	a.closureSQLOutput = ""
	a.closureSQLError = ""
	a.closureSQLRunning = false
}

func (a *application) runClosureSQL() {
	a.closureSQLRequest++
	reqID := a.closureSQLRequest
	q := strings.TrimSpace(a.closureSQLInput)
	a.closureSQLOutput = ""
	a.closureSQLError = ""
	if q == "" {
		a.closureSQLRunning = false
		a.closureSQLError = "Enter a read-only SELECT query over v_active_d or v_visible_m0."
		return
	}
	a.closureSQLRunning = true
	go func() {
		rawReq, err := json.Marshal(map[string]any{"sql": q})
		if err != nil {
			a.post(func() {
				if reqID != a.closureSQLRequest {
					return
				}
				a.closureSQLRunning = false
				a.closureSQLError = err.Error()
			})
			return
		}
		req, err := http.NewRequest(http.MethodPost, a.apiURL+"/api/v1/graph/closure-sql", bytes.NewReader(rawReq))
		if err != nil {
			a.post(func() {
				if reqID != a.closureSQLRequest {
					return
				}
				a.closureSQLRunning = false
				a.closureSQLError = err.Error()
			})
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := a.client.Do(req)
		if err != nil {
			a.post(func() {
				if reqID != a.closureSQLRequest {
					return
				}
				a.closureSQLRunning = false
				a.closureSQLError = err.Error()
			})
			return
		}
		defer resp.Body.Close()
		rawResp, _ := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
		a.post(func() {
			if reqID != a.closureSQLRequest {
				return
			}
			a.closureSQLRunning = false
			if resp.StatusCode >= 300 {
				msg := strings.TrimSpace(string(rawResp))
				if msg == "" {
					msg = http.StatusText(resp.StatusCode)
				}
				a.closureSQLError = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, msg)
				return
			}
			var res struct {
				Rows     []map[string]any `json:"rows"`
				RowCount int              `json:"row_count"`
			}
			if err := json.Unmarshal(rawResp, &res); err != nil {
				a.closureSQLOutput = string(rawResp)
				return
			}
			if len(res.Rows) == 0 {
				a.closureSQLOutput = fmt.Sprintf("0 rows returned\n[]")
				return
			}
			pretty, err := json.MarshalIndent(res.Rows, "", "  ")
			if err != nil {
				a.closureSQLOutput = string(rawResp)
				return
			}
			rowWord := "rows"
			if res.RowCount == 1 {
				rowWord = "row"
			}
			a.closureSQLOutput = fmt.Sprintf("%d %s returned\n%s", res.RowCount, rowWord, string(pretty))
		})
	}()
}

func (a *application) sendAPIInspectorRequest() {
	a.resetAPIResponse()
	reqID := a.apiRequest
	publish := func(out string) {
		a.post(func() {
			if reqID == a.apiRequest {
				a.apiResponse = out
			}
		})
	}
	method := a.apiMethod
	path := strings.TrimSpace(a.apiPathInput)
	if path == "" {
		path = "/status"
	}
	body := strings.TrimSpace(a.apiBodyInput)
	request := a.pageRequest
	go func() {
		var rdr io.Reader
		if body != "" && method != "GET" && method != "DELETE" {
			rdr = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, a.apiURL+path, rdr)
		if err != nil {
			publish("Error: " + err.Error())
			return
		}
		if rdr != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		start := time.Now()
		resp, err := a.client.Do(req)
		if err != nil {
			publish("Error: " + err.Error())
			return
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
		var pretty bytes.Buffer
		if json.Indent(&pretty, raw, "", "  ") != nil {
			pretty.Write(raw)
		}
		out := fmt.Sprintf("HTTP %d (%d ms)\n%s", resp.StatusCode, time.Since(start).Milliseconds(), pretty.String())
		publish(out)
		a.loadPageData(pageAPI, request, "")
	}()
}

func (a *application) cancelGraphRequest() {
	if a.graphCancel != nil {
		a.graphCancel()
		a.graphCancel = nil
	}
}

func (a *application) getJSON(path string, dst any) error {
	return a.getJSONCtx(context.Background(), path, dst)
}

func (a *application) getJSONCtx(ctx context.Context, path string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.apiURL+path, nil)
	if err != nil {
		return err
	}
	resp, err := a.client.Do(req)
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
	resp, err := api.ClientForJob(a.client, path).Do(req)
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
