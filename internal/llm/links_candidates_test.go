package llm_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/llm"
	"github.com/pi-dal/smashmem/internal/store"
)

func TestSuggestLinksFindsHistoricalCandidatesBeyondTop60(t *testing.T) {
	ctx := context.Background()
	s := openLLMTestStore(t, "links-historical")

	// 1. Seed an old prerequisite memory (will be buried behind 75 newer distractors).
	oldMem, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:      "mem-old-wal-prereq",
		Title:    "WAL archiving active invariant on inventory-db",
		Body:     "inventory-db requires wal_archiving=active before running snapshot restore operations.",
		UnitType: "decision",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 2. Bury oldMem behind 75 newer unrelated memories so a naive ListMemories(..., 60) misses it completely.
	for i := 0; i < 75; i++ {
		if _, err := s.AddMemory(ctx, store.AddMemoryInput{
			Doc:      fmt.Sprintf("mem-distractor-%03d", i),
			Title:    fmt.Sprintf("Unrelated frontend note %03d", i),
			Body:     fmt.Sprintf("Adjust padding and typography token spacing_%03d in marketing site.", i),
			UnitType: "fact",
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 3. Seed a new memory referencing the old prerequisite.
	newMem, err := s.AddMemory(ctx, store.AddMemoryInput{
		Doc:      "mem-new-restore-policy",
		Title:    "Restore snapshot timeout policy on inventory-db",
		Body:     "Set restore_snapshot timeout=120s on inventory-db; requires wal_archiving=active prerequisite before snapshot restore.",
		UnitType: "procedure",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 4. Verify offline deterministic link suggestion finds oldMem despite >60 newer distractors.
	offlineSvc := llm.New(s, config.LLMConfig{Enabled: false})
	props, err := offlineSvc.SuggestLinks(ctx, newMem.Doc)
	if err != nil {
		t.Fatalf("offline SuggestLinks: %v", err)
	}
	foundOffline := false
	for _, p := range props {
		if p.LinkDst == oldMem.Doc && p.LinkKind == pgstore.Requires {
			foundOffline = true
		}
	}
	if !foundOffline {
		t.Fatalf("expected offline SuggestLinks to find historical %s beyond top-60 window, got %+v", oldMem.Doc, props)
	}

	// Reject the pending proposal so the LLM path can also propose cleanly.
	for _, p := range props {
		if _, _, err := s.ResolveProposal(ctx, p.ProposalID, false); err != nil {
			t.Fatal(err)
		}
	}

	// 5. Verify LLM candidate prompt receives oldMem (even though >60 newer distractors exist).
	var seenPrompt string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		for _, m := range req.Messages {
			if m.Role == "user" {
				seenPrompt = m.Content
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"[{\"dst_doc\":\"mem-old-wal-prereq\",\"kind\":\"requires\",\"reason\":\"inventory-db snapshot restore requires wal_archiving=active prerequisite\"}]"}}]}`))
	}))
	defer srv.Close()

	llmSvc := llm.New(s, config.LLMConfig{
		Enabled: true,
		BaseURL: srv.URL,
		APIKey:  "test",
		Model:   "catsco/deepseek-flash",
	})
	llmProps, err := llmSvc.SuggestLinks(ctx, newMem.Doc)
	if err != nil {
		t.Fatalf("llm SuggestLinks: %v", err)
	}
	if !strings.Contains(seenPrompt, oldMem.Doc) {
		t.Fatalf("expected LLM candidate prompt to include historical %s beyond top-60 window", oldMem.Doc)
	}
	if len(llmProps) != 1 || llmProps[0].LinkDst != oldMem.Doc || llmProps[0].LinkKind != pgstore.Requires {
		t.Fatalf("expected 1 LLM requires proposal to %s, got %+v", oldMem.Doc, llmProps)
	}
}
