package tui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pi-dal/smashmem/internal/store"
)

func TestTUIReloadUsesLightweightThreadSummaryAndFullDetail(t *testing.T) {
	var sawSummary atomic.Bool
	var sawDetail atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			_ = json.NewEncoder(w).Encode(statusData{Status: "ok"})
		case "/api/v1/working-memory":
			_ = json.NewEncoder(w).Encode(store.WorkingMemory{})
		case "/api/v1/proposals":
			_, _ = w.Write([]byte(`{"proposals":[]}`))
		case "/api/v1/graph/layers":
			_ = json.NewEncoder(w).Encode(store.ThreeLayerGraph{})
		case "/api/v1/memories":
			_, _ = w.Write([]byte(`{"memories":[]}`))
		case "/api/v1/threads":
			if r.URL.Query().Get("summary") == "1" {
				sawSummary.Store(true)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"threads": []store.Thread{{
					ThreadID:   "pi:tui-sum-1",
					SourceKind: "pi",
					Title:      "TUI Lightweight Thread",
					Summary:    "TUI concise summary",
					UpdatedAt:  time.Now(),
				}},
			})
		case "/api/v1/threads/pi:tui-sum-1":
			sawDetail.Store(true)
			_, _ = w.Write([]byte(`{"artifacts":[{"id":"a1","kind":"message","step":1,"body":"full detail"}],"steps":[]}`))
		case "/api/v1/endpoints":
			_, _ = w.Write([]byte(`{"endpoints":[]}`))
		case "/api/v1/audit/requests":
			_, _ = w.Write([]byte(`{"requests":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)

	m := Model{
		apiURL: ts.URL,
		client: ts.Client(),
	}
	msg := m.cmdReload()()
	loaded, ok := msg.(msgLoaded)
	if !ok || loaded.err != nil {
		t.Fatalf("cmdReload failed: %#v", msg)
	}
	if !sawSummary.Load() {
		t.Fatalf("TUI cmdReload did not request /api/v1/threads?summary=1")
	}
	if len(loaded.threads) != 1 || loaded.threads[0].Summary != "TUI concise summary" {
		t.Fatalf("unexpected TUI loaded threads: %+v", loaded.threads)
	}

	detMsg := m.cmdLoadThreadArts("pi:tui-sum-1")()
	arts, ok := detMsg.(msgThreadArts)
	if !ok || !sawDetail.Load() || len(arts.arts) != 1 {
		t.Fatalf("TUI cmdLoadThreadArts failed: sawDetail=%v msg=%#v", sawDetail.Load(), detMsg)
	}
}
