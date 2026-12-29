package llm_test

import (
	"context"
	"encoding/json"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/llm"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReplayLimitsMultilingualPromptAndKeepsFinalEvidence(t *testing.T) {
	ctx := context.Background()
	s := openLLMTestStore(t, "small-window")
	dir := t.TempDir()
	trace := `{"type":"session","version":3,"id":"small","cwd":"/repo"}
{"type":"message","id":"a","parentId":null,"message":{"role":"user","content":"Review session ingestion."}}
{"type":"message","id":"b","parentId":"a","message":{"role":"assistant","content":"` + strings.Repeat("中文验收记录。", 2500) + ` Final verdict: all 926 tool pairs verified. [proof](http://127.0.0.1:27319/verify/private?key=private-test-token) [shared](https://reports.example.org/verify/secret?key=private-test-token)"}}
`
	if err := os.WriteFile(filepath.Join(dir, "small.jsonl"), []byte(trace), 0600); err != nil {
		t.Fatal(err)
	}
	mgr := importers.NewManager(s, config.SourcesConfig{PiDir: dir})
	if rep, err := mgr.Import(ctx, "pi", 1); err != nil || rep.Imported != 1 {
		t.Fatalf("import %v %v", rep, err)
	}
	prompts := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var v struct{ Messages []struct{ Content string } }
		if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
			t.Error(err)
			return
		}
		prompts <- v.Messages[0].Content + v.Messages[1].Content
		http.Error(w, "unavailable", 502)
	}))
	defer srv.Close()
	svc := llm.New(s, config.LLMConfig{Enabled: true, Provider: "openai", BaseURL: srv.URL, Model: "apple-on-device"})
	ps, err := svc.DistillThread(ctx, "pi:small")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case prompt := <-prompts:
		if strings.Contains(prompt, "private-test-token") || strings.Contains(prompt, "127.0.0.1:27319") {
			t.Error("local share URL reached the model")
		}
		if len(prompt) > 4096-768 || !strings.Contains(prompt, "926 tool pairs verified") || strings.ContainsRune(prompt, '�') {
			t.Errorf("request bytes=%d, final verdict present=%v, need UTF-8 evidence with room for output", len(prompt), strings.Contains(prompt, "926 tool pairs verified"))
		}
	default:
		t.Fatal("no request")
	}
	if len(ps) != 1 || !strings.Contains(ps[0].Body, "926 tool pairs verified") {
		t.Fatalf("lost offline conclusion (%d proposals)", len(ps))
	}
	if strings.Contains(ps[0].Body, "private-test-token") {
		t.Error("share token reached the proposal")
	}
}

func TestReplayDifferentTargetsAreNotRetries(t *testing.T) {
	ctx := context.Background()
	s := openLLMTestStore(t, "different-targets")
	dir := t.TempDir()
	trace := `{"type":"session","version":3,"id":"targets","cwd":"/repo"}
{"type":"message","id":"a","parentId":null,"message":{"role":"user","content":"Check two unrelated services"}}
{"type":"message","id":"b","parentId":"a","message":{"role":"user","content":"Inspect the billing database now."}}
{"type":"message","id":"c","parentId":"b","message":{"role":"assistant","content":[{"type":"toolCall","name":"inspect","id":"1","arguments":{"db":"billing","region":"us-west"}}]}}
{"type":"message","id":"d","parentId":"c","message":{"role":"toolResult","toolName":"inspect","toolCallId":"1","isError":true,"content":"Failed to reach billing."}}
{"type":"message","id":"e","parentId":"a","message":{"role":"user","content":"Inspect the reporting database instead."}}
{"type":"message","id":"f","parentId":"e","message":{"role":"assistant","content":[{"type":"toolCall","name":"inspect","id":"2","arguments":{"db":"reporting","region":"us-west"}}]}}
{"type":"message","id":"g","parentId":"f","message":{"role":"toolResult","toolName":"inspect","toolCallId":"2","isError":false,"content":"Reporting database is healthy."}}
`
	if err := os.WriteFile(filepath.Join(dir, "targets.jsonl"), []byte(trace), 0600); err != nil {
		t.Fatal(err)
	}
	mgr := importers.NewManager(s, config.SourcesConfig{PiDir: dir})
	if rep, err := mgr.Import(ctx, "pi", 1); err != nil || rep.Imported != 1 {
		t.Fatalf("import %v %v", rep, err)
	}
	ps, err := llm.New(s, config.LLMConfig{}).DistillThread(ctx, "pi:targets")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		if strings.Contains(p.Body, "Omissions:") {
			t.Errorf("fabricated retry from two targets: %s", p.Title)
		}
	}
}
