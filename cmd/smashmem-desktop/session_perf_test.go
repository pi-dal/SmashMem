package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/pi-dal/smashmem/internal/store"
)

func syntheticLongSteps(sessionID string, count int) []store.ThreadStep {
	longBody := fmt.Sprintf("FULL_TOOL_OUTPUT_HEADER\n%sFULL_TOOL_OUTPUT_FOOTER",
		strings.Repeat("tool trace output line with verification payload\n", 140))
	steps := make([]store.ThreadStep, 0, count)
	for i := 1; i <= count; i++ {
		st := store.ThreadStep{
			ID:           fmt.Sprintf("%s-step-%04d", sessionID, i),
			Index:        i - 1,
			Step:         i,
			ProjectionID: fmt.Sprintf("proj-%s-%04d", sessionID, i),
			ByteStart:    (i - 1) * 128,
			ByteEnd:      i * 128,
			Digest:       "deadbeef",
		}
		switch i % 4 {
		case 1:
			st.Role = "user"
			st.Kind = "message"
			st.Body = fmt.Sprintf("User message %04d discussing anchor-%04d", i, i)
		case 2:
			st.Role = "tool_call"
			st.Kind = "tool_call"
			st.ToolName = "bash"
			st.Body = fmt.Sprintf(`bash {"command":"echo step-%04d"}`, i)
		case 3:
			st.Role = "tool_return"
			st.Kind = "tool_return"
			if i == 3 {
				st.Body = longBody
				st.BodyBytes = len(longBody)
				st.BodyLines = strings.Count(longBody, "\n") + 1
			} else {
				st.Body = fmt.Sprintf("tool output %04d ok", i)
			}
		default:
			st.Role = "assistant"
			st.Kind = "message"
			st.Body = fmt.Sprintf("Assistant response %04d for needle-%04d", i, i)
		}
		steps = append(steps, st)
	}
	return steps
}

func TestLongSessionVirtualizedPagingOnDemandToolAndActivityRevocation(t *testing.T) {
	var mu sync.Mutex
	curVersion := "sess-v1"
	withdrawn := false
	stepsByVer := map[string][]store.ThreadStep{
		"sess-v1": syntheticLongSteps("sess-v1", 300),
		"sess-v2": syntheticLongSteps("sess-v2", 18),
	}
	hits := []store.AgentHit{{
		ID: 1, Agent: "pi", Transport: "mcp", Action: "smash_recall", Outcome: "hit",
		Workspace: "/tmp/ws-ui", ThreadID: "pi:long-ui", Query: "initial recall",
		MatchedDocs: []string{"mem-1"}, PayloadBytes: 240, DurationMs: 1.9, CreatedAt: time.Now().UTC(),
	}}
	revToken := "tok-v1-1"

	var fullDetailCalls atomic.Int32
	var activityCalls atomic.Int32
	var stepBodyCalls atomic.Int32
	var slowSearchBlock chan struct{}
	var slowSearchCanceled atomic.Int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/status":
			_ = json.NewEncoder(w).Encode(statusPayload{Status: "ok"})
		case r.URL.Path == "/api/v1/jobs":
			_, _ = w.Write([]byte(`{"jobs":[]}`))
		case r.URL.Path == "/api/v1/threads":
			_ = json.NewEncoder(w).Encode(map[string]any{"threads": []store.Thread{}, "total": 0, "offset": 0})
		case r.URL.Path == "/api/v1/threads/pi:long-ui":
			fullDetailCalls.Add(1)
			http.Error(w, `{"error":"legacy full detail should not be polled"}`, http.StatusInternalServerError)
		case r.URL.Path == "/api/v1/threads/pi:long-ui/activity":
			activityCalls.Add(1)
			mu.Lock()
			wd := withdrawn
			ver := curVersion
			tok := revToken
			curHits := append([]store.AgentHit(nil), hits...)
			nSteps := len(stepsByVer[ver])
			mu.Unlock()
			if wd {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"conversation withheld because execution evidence could not be verified"}`))
				return
			}
			since := r.URL.Query().Get("since_token")
			unchanged := since != "" && since == tok
			resp := map[string]any{
				"thread_id":          "pi:long-ui",
				"source_id":          "src-" + ver,
				"session_id":         ver,
				"artifact_count":     nSteps,
				"turn_count":         nSteps / 2,
				"revision_token":     tok,
				"unchanged":          unchanged,
				"smash_call_count":   len(curHits),
				"last_smash_outcome": "hit",
			}
			if !unchanged {
				resp["smash_hits"] = curHits
			}
			_ = json.NewEncoder(w).Encode(resp)
		case r.URL.Path == "/api/v1/threads/pi:long-ui/steps":
			q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
			if q == "slow-stale" {
				mu.Lock()
				ch := slowSearchBlock
				mu.Unlock()
				if ch != nil {
					select {
					case <-ch:
					case <-r.Context().Done():
						slowSearchCanceled.Add(1)
						return
					}
				}
			}
			mu.Lock()
			wd := withdrawn
			ver := curVersion
			tok := revToken
			curHits := append([]store.AgentHit(nil), hits...)
			allSteps := stepsByVer[ver]
			mu.Unlock()
			if wd {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"conversation withheld"}`))
				return
			}
			offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
			limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			if limit <= 0 {
				limit = 60
			}
			includeTools := r.URL.Query().Get("include_tools") != "0"
			previewBytes, _ := strconv.Atoi(r.URL.Query().Get("preview_bytes"))
			reqSess := r.URL.Query().Get("session_id")

			filtered := make([]store.ThreadStep, 0, len(allSteps))
			msgCount, toolCount := 0, 0
			for _, st := range allSteps {
				isTool := st.Role == "tool_call" || st.Role == "tool_return"
				if isTool {
					toolCount++
				} else {
					msgCount++
				}
				if isTool && !includeTools {
					continue
				}
				if q != "" && !strings.Contains(strings.ToLower(st.Body+" "+st.ToolName+" "+st.Role), q) {
					continue
				}
				if previewBytes > 0 && isTool && len(st.Body) > previewBytes {
					st.BodyBytes = len(st.Body)
					st.BodyLines = strings.Count(st.Body, "\n") + 1
					st.Body = st.Body[:previewBytes]
					st.BodyTruncated = true
				}
				filtered = append(filtered, st)
			}
			end := min(offset+limit, len(filtered))
			start := min(offset, len(filtered))
			page := filtered[start:end]
			out := map[string]any{
				"thread_id":       "pi:long-ui",
				"source_id":       "src-" + ver,
				"session_id":      ver,
				"revision_token":  tok,
				"version_changed": reqSess != "" && reqSess != ver,
				"steps":           page,
				"total_steps":     len(allSteps),
				"filtered_steps":  len(filtered),
				"offset":          offset,
				"limit":           limit,
				"has_more":        end < len(filtered),
				"msg_count":       msgCount,
				"tool_count":      toolCount,
				"m0_anchored":     true,
			}
			if r.URL.Query().Get("include_thread") == "1" {
				out["thread"] = store.Thread{
					ThreadID: "pi:long-ui", SourceKind: "pi", SourceID: "src-" + ver, SessionID: ver,
					Title: "Long Virtualized Conversation", Workspace: "/tmp/ws-ui",
					TurnCount: len(allSteps) / 2, ArtifactCount: len(allSteps),
					SmashCallCount: len(curHits), LastSmashOutcome: "hit",
				}
				out["smash_hits"] = curHits
			}
			_ = json.NewEncoder(w).Encode(out)
		case strings.HasPrefix(r.URL.Path, "/api/v1/threads/pi:long-ui/steps/"):
			stepBodyCalls.Add(1)
			stepID := strings.TrimPrefix(r.URL.Path, "/api/v1/threads/pi:long-ui/steps/")
			mu.Lock()
			wd := withdrawn
			ver := curVersion
			allSteps := stepsByVer[ver]
			mu.Unlock()
			if wd {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"conversation withheld"}`))
				return
			}
			for _, st := range allSteps {
				if st.ID == stepID {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"thread_id":  "pi:long-ui",
						"session_id": ver,
						"source_id":  "src-" + ver,
						"step":       st,
					})
					return
				}
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)

	a := newApplication(ts.URL)
	a.online = true
	tt := ui.NewTester(a.view, 1280, 780)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	tt.SetDark(false)

	// 1. Open long thread -> first page (60 steps) loads via /steps, ZERO legacy full-detail calls!
	a.navigate(location{page: pageThreads, thread: &store.Thread{ThreadID: "pi:long-ui", Title: "Long Virtualized Conversation"}})
	waitCondition(t, tt, func() bool { return a.threadVerified && len(a.threadSteps) == 60 && a.threadHasMore })
	if fullDetailCalls.Load() != 0 {
		t.Fatalf("expected 0 legacy full detail calls, got %d", fullDetailCalls.Load())
	}
	tt.Frame()

	// Verify virtualized ui.List renders a bounded visible window (NOT all 60 rows!).
	firstVis, lastVis := a.threadListState.Visible()
	if lastVis-firstVis >= 50 {
		t.Fatalf("expected virtualized bounded window (<50 rows), got visible=[%d,%d)", firstVis, lastVis)
	}

	// Capture Light & Dark + 1040x680 synthetic screenshots if requested.
	if dir := os.Getenv("SMASHMEM_CAPTURE_DIR"); dir != "" {
		checkSurface(t, tt, "long-session-1280-light", false)
		savePNG(t, dir, "desktop-long-session-1280-light.png", tt)
		tt.SetDark(true)
		tt.Frame()
		checkSurface(t, tt, "long-session-1280-dark", true)
		savePNG(t, dir, "desktop-long-session-1280-dark.png", tt)
		ttMin := ui.NewTester(a.view, 1040, 680)
		ttMin.SetPreferences(ui.Preferences{ReduceMotion: true})
		ttMin.SetDark(false)
		ttMin.Frame()
		checkSurface(t, ttMin, "long-session-1040-light", false)
		savePNG(t, dir, "desktop-long-session-1040-light.png", ttMin)
		ttMin.SetDark(true)
		ttMin.Frame()
		checkSurface(t, ttMin, "long-session-1040-dark", true)
		savePNG(t, dir, "desktop-long-session-1040-dark.png", ttMin)
		tt.SetDark(false)
		tt.Frame()
	}

	// 2. Expanding truncated long tool step #3 fetches full output on demand!
	step3 := a.threadSteps[2]
	if !step3.BodyTruncated {
		t.Fatalf("expected step 3 to start preview-truncated")
	}
	a.toggleThreadToolStep(step3)
	waitCondition(t, tt, func() bool {
		return stepBodyCalls.Load() >= 1 && strings.Contains(a.threadStepBodies[step3.ID], "FULL_TOOL_OUTPUT_FOOTER")
	})
	tt.Frame()
	if !tt.HasText("FULL_TOOL_OUTPUT_HEADER") {
		t.Fatalf("expanded long tool output did not render fetched body")
	}

	// 3. Load next page appends steps cleanly while preserving selection & anchors toggle.
	a.threadShowProv = true
	a.threadSelectedRow = 1
	a.loadMoreThreadSteps()
	waitCondition(t, tt, func() bool { return len(a.threadSteps) == 120 && !a.threadLoadingMore })
	tt.Frame()
	if a.threadSelectedRow != 1 {
		t.Fatalf("loading page 2 lost selected row: got %d want 1", a.threadSelectedRow)
	}
	if !tt.HasText("Trace step") {
		t.Fatalf("expected provenance anchors visible when threadShowProv=true")
	}

	// 4. Stale search cancellation: start slow search, supersede with fast search for step #280 (beyond page 2!).
	mu.Lock()
	slowSearchBlock = make(chan struct{})
	mu.Unlock()
	a.setThreadMsgSearch("slow-stale")
	time.Sleep(25 * time.Millisecond)
	a.setThreadMsgSearch("needle-0280")
	waitCondition(t, tt, func() bool {
		return !a.threadLoading && len(a.threadSteps) == 1 && a.threadSteps[0].Step == 280
	})
	if slowSearchCanceled.Load() == 0 {
		t.Fatalf("expected superseded search request to be canceled")
	}
	// Clear search -> returns to first page.
	a.setThreadMsgSearch("")
	waitCondition(t, tt, func() bool { return !a.threadLoading && len(a.threadSteps) == 60 })

	// 5. Lightweight activity poll: unchanged poll -> no reload; new hit -> updates hits; version switch -> reloads v2!
	if err := a.pollThreadActivityOnce(context.Background(), "pi:long-ui", a.threadRequest); err != nil {
		t.Fatalf("unchanged poll: %v", err)
	}
	tt.Frame()

	mu.Lock()
	hits = append([]store.AgentHit{{
		ID: 2, Agent: "pi", Transport: "pi-ext", Action: "guard_check", Outcome: "allowed",
		Workspace: "/tmp/ws-ui", ThreadID: "pi:long-ui", Query: "guard write", CreatedAt: time.Now().UTC(),
	}}, hits...)
	revToken = "tok-v1-2"
	mu.Unlock()
	if err := a.pollThreadActivityOnce(context.Background(), "pi:long-ui", a.threadRequest); err != nil {
		t.Fatalf("changed hit poll: %v", err)
	}
	waitCondition(t, tt, func() bool { return len(a.threadSmashHits) == 2 })

	// Version switch detected by activity poll -> cleanly reloads v2 (18 steps) without mixing v1 steps!
	mu.Lock()
	curVersion = "sess-v2"
	revToken = "tok-v2-1"
	mu.Unlock()
	if err := a.pollThreadActivityOnce(context.Background(), "pi:long-ui", a.threadRequest); err != nil {
		t.Fatalf("version switch poll: %v", err)
	}
	waitCondition(t, tt, func() bool {
		return a.threadVerified && a.selectedThread != nil && a.selectedThread.SessionID == "sess-v2" && len(a.threadSteps) == 18
	})

	// 6. Instant revocation during active view: withdraw source -> poll MUST clear stale steps/hits immediately!
	mu.Lock()
	withdrawn = true
	mu.Unlock()
	_ = a.pollThreadActivityOnce(context.Background(), "pi:long-ui", a.threadRequest)
	waitCondition(t, tt, func() bool {
		return !a.threadVerified && len(a.threadSteps) == 0 && len(a.threadSmashHits) == 0 && len(a.threadStepBodies) == 0
	})
	tt.Frame()
	if !tt.HasText("Conversation unavailable") {
		t.Fatalf("expected 'Conversation unavailable' after withdrawal, texts=%v", tt.Texts())
	}
	if tt.HasText("User message 0001") || tt.HasText("FULL_TOOL_OUTPUT_HEADER") {
		t.Fatalf("stale withdrawn transcript leaked in UI after revocation")
	}
	if fullDetailCalls.Load() != 0 || activityCalls.Load() < 4 {
		t.Fatalf("unexpected call counts: fullDetail=%d activity=%d", fullDetailCalls.Load(), activityCalls.Load())
	}
}
