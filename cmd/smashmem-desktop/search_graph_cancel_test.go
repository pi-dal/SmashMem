package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pi-dal/smashmem/internal/store"
)

func TestDesktopSearchRequestsCancelStaleInFlightCalls(t *testing.T) {
	var globalCanceled atomic.Int32
	var memCanceled atomic.Int32
	var colCanceled atomic.Int32

	globalStarted := make(chan struct{}, 2)
	memStarted := make(chan struct{}, 2)
	colStarted := make(chan struct{}, 2)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		switch r.URL.Path {
		case "/api/v1/memories":
			if q == "slow-global" {
				globalStarted <- struct{}{}
				<-r.Context().Done()
				globalCanceled.Add(1)
				return
			}
			if q == "slow-mem" {
				memStarted <- struct{}{}
				<-r.Context().Done()
				memCanceled.Add(1)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"memories": []store.Memory{{
					ID: "doc-" + q + "@1#e1", Doc: "doc-" + q, Revision: 1, EID: "e1",
					Title: "Match " + q, Body: "body " + q, Visible: true,
				}},
			})
		case "/api/v1/graph/layers":
			if q == "slow-col" {
				colStarted <- struct{}{}
				<-r.Context().Done()
				colCanceled.Add(1)
				return
			}
			_ = json.NewEncoder(w).Encode(store.ThreeLayerGraph{
				Nodes: []store.GraphNode{{ID: "M0:src-" + q, RawID: "src-" + q, Layer: "M0", Label: "Match " + q}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)

	a := newApplication(ts.URL)
	a.online = true

	drain := func() {
		for {
			select {
			case fn := <-a.events:
				fn()
			default:
				return
			}
		}
	}
	waitCond := func(label string, fn func() bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			drain()
			if fn() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", label)
	}

	// 1. Global Search rapid typing cancels previous in-flight HTTP query and clears stale results cleanly.
	a.searchOpen = true
	a.searchTab = pageMemories
	a.searchQuery = "slow-global"
	a.runGlobalSearch()
	select {
	case <-globalStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("slow-global request did not start")
	}
	a.searchQuery = "fast-global"
	a.runGlobalSearch()
	waitCond("global search fast result + slow cancel", func() bool {
		return globalCanceled.Load() >= 1 && !a.searchLoading && len(a.searchResults) == 1 && a.searchResults[0].Doc == "doc-fast-global"
	})
	if a.searchError != "" {
		t.Fatalf("canceled stale global search leaked error: %q", a.searchError)
	}

	// 2. Memories search rapid typing cancels prior in-flight HTTP query.
	a.page = pageMemories
	a.memSearch = "slow-mem"
	a.refreshMemories()
	select {
	case <-memStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("slow-mem request did not start")
	}
	a.memSearch = "fast-mem"
	a.refreshMemories()
	waitCond("memories search fast result + slow cancel", func() bool {
		return memCanceled.Load() >= 1 && !a.memoryLoading && len(a.memories) == 1 && a.memories[0].Doc == "doc-fast-mem"
	})
	if a.errMsg != "" {
		t.Fatalf("canceled stale memories search leaked error: %q", a.errMsg)
	}

	// 3. Library / Artifacts collection search rapid typing cancels prior in-flight HTTP query.
	a.page = pageLibrary
	a.collectionQuery = "slow-col"
	a.refreshCollection()
	select {
	case <-colStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("slow-col request did not start")
	}
	a.collectionQuery = "fast-col"
	a.refreshCollection()
	waitCond("collection search fast result + slow cancel", func() bool {
		return colCanceled.Load() >= 1 && len(a.collection) == 1 && a.collection[0].RawID == "src-fast-col"
	})
	if a.errMsg != "" {
		t.Fatalf("canceled stale collection search leaked error: %q", a.errMsg)
	}
}
