package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/pi-dal/smashmem/internal/config"
	"github.com/pi-dal/smashmem/internal/store"
)

// Service executes optional Hybrid LLM jobs (session distillation, Working Memory briefing,
// and typed link proposals) while gracefully falling back to deterministic output when unconfigured.
type Service struct {
	store  *store.Store
	cfg    config.LLMConfig
	client *http.Client
}

func New(s *store.Store, cfg config.LLMConfig) *Service {
	return &Service{
		store:  s,
		cfg:    cfg,
		client: &http.Client{Timeout: 60 * time.Second},
	}
}

func (svc *Service) UpdateConfig(cfg config.LLMConfig) {
	svc.cfg = cfg
}

func (svc *Service) Status() map[string]any {
	configured := svc.isConfigured()
	provider := svc.cfg.Provider
	if provider == "" {
		if strings.Contains(svc.cfg.BaseURL, ":3425") {
			provider = "magpie"
		} else {
			provider = "openai"
		}
	}
	return map[string]any{
		"enabled":    svc.cfg.Enabled,
		"configured": configured,
		"provider":   provider,
		"base_url":   svc.cfg.BaseURL,
		"model":      svc.cfg.Model,
		"mode":       modeLabel(configured),
	}
}

func modeLabel(configured bool) string {
	if configured {
		return "hybrid-llm"
	}
	return "deterministic-fallback"
}

func (svc *Service) isConfigured() bool {
	if !svc.cfg.Enabled || strings.TrimSpace(svc.cfg.BaseURL) == "" {
		return false
	}
	// Local Ollama / LM Studio may not require an API key.
	low := strings.ToLower(svc.cfg.BaseURL)
	if strings.Contains(low, "127.0.0.1") || strings.Contains(low, "localhost") {
		return true
	}
	return strings.TrimSpace(svc.cfg.APIKey) != ""
}

// RefreshWorkingMemory synthesizes today's Working Memory briefing.
// Uses OpenAI-compatible LLM when configured; otherwise builds a deterministic summary from live D + M0/E state.
func (svc *Service) RefreshWorkingMemory(ctx context.Context, dayKey string) (store.WorkingMemory, error) {
	if dayKey == "" {
		dayKey = time.Now().Format("2006-01-02")
	}
	mems, _ := svc.store.ListMemories(ctx, "", "", "", 15)
	threads, _ := svc.store.ListThreads(ctx, "", "", 10)
	st, _ := svc.store.Stats(ctx)

	var md strings.Builder
	fmt.Fprintf(&md, "# Working Memory — %s\n\n", dayKey)
	fmt.Fprintf(&md, "## Three-Layer Snapshot\n")
	fmt.Fprintf(&md, "- **Layer D (Memories)**: %d active (%d closure-visible), %d typed links\n", st.MemoriesD, st.ClosureVisibleD, st.LinksD)
	fmt.Fprintf(&md, "- **Layer E (Execution Hypergraph)**: %d artifacts, %d hyperedges\n", st.HGArtifactsE, st.HGHyperedgesE)
	fmt.Fprintf(&md, "- **Layer M0 (Raw Sources)**: %d sources, %d projections across %d threads\n\n", st.SourcesM0, st.ProjectionsM0, st.Threads)

	if len(mems) > 0 {
		md.WriteString("## Active Decisions & Memories\n")
		for _, m := range mems {
			vis := "visible"
			if !m.Visible {
				vis = "withheld:" + m.WithheldWhy
			}
			fmt.Fprintf(&md, "- **[%s]** %s (`%s`, %s)\n", m.UnitType, m.Title, m.Doc, vis)
		}
		md.WriteString("\n")
	}
	if len(threads) > 0 {
		md.WriteString("## Recent Agent Sessions\n")
		for _, t := range threads {
			fmt.Fprintf(&md, "- **[%s]** %s (%d turns, `%s`)\n", t.SourceKind, t.Title, t.TurnCount, t.Workspace)
		}
	}

	content := md.String()
	source := "deterministic_brief"

	if svc.isConfigured() {
		prompt := "Synthesize a concise, actionable daily Working Memory briefing in Markdown (Focus Areas, Key Decisions, Open Risks) from this SMASH 3-layer snapshot. Cite memory doc IDs verbatim and never invent facts:\n\n" + content
		if resp, err := svc.chat(ctx, "You are SmashMem's grounded Working Memory synthesizer.", prompt); err == nil && strings.TrimSpace(resp) != "" {
			content = strings.TrimSpace(resp)
			source = "llm_brief"
		}
	}

	wm, err := svc.store.PutWorkingMemory(ctx, dayKey, content, source)
	_ = svc.store.RecordJob(ctx, store.Job{
		Kind:    "llm_brief",
		Status:  "done",
		Target:  dayKey,
		Summary: "source=" + source,
	})
	return wm, err
}

// DistillThread extracts M0/E-anchored memory proposals from a thread into sm_proposals.
func (svc *Service) DistillThread(ctx context.Context, threadID string) ([]store.Proposal, error) {
	t, arts, err := svc.store.GetThread(ctx, threadID)
	if err != nil {
		return nil, err
	}
	anchorProj := ""
	var excerpt strings.Builder
	for i, a := range arts {
		if anchorProj == "" && a.ProjectionID != "" {
			anchorProj = a.ProjectionID
		}
		if i < 20 {
			fmt.Fprintf(&excerpt, "[step %d %s] %s\n", a.Step, a.Kind, a.Body)
		}
	}

	type rawProposal struct {
		Title    string   `json:"title"`
		Body     string   `json:"body"`
		UnitType string   `json:"unit_type"`
		Labels   []string `json:"labels"`
	}

	var parsed []rawProposal
	if svc.isConfigured() {
		sys := `Extract up to 3 durable, concrete developer memories (decisions, learnings, procedures, or facts) from this coding session. Return ONLY a JSON array of objects: [{"title":"...","body":"...","unit_type":"decision|learning|procedure|fact","labels":["..."]}].`
		out, err := svc.chat(ctx, sys, excerpt.String())
		if err == nil {
			out = extractJSONBlock(out)
			_ = json.Unmarshal([]byte(out), &parsed)
		}
	}
	if len(parsed) == 0 {
		// Deterministic fallback proposal anchored directly to the thread's M0 projection.
		body := fmt.Sprintf("Session [%s] %s (%d turns) in workspace %s.", t.SourceKind, t.Title, t.TurnCount, t.Workspace)
		if len(arts) > 0 {
			body += " First step: " + arts[0].Body
		}
		parsed = []rawProposal{{
			Title:    t.Title,
			Body:     body,
			UnitType: "context",
			Labels:   []string{t.SourceKind, "session-distill"},
		}}
	}

	var created []store.Proposal
	for _, rp := range parsed {
		if strings.TrimSpace(rp.Body) == "" {
			continue
		}
		p, err := svc.store.AddProposal(ctx, store.Proposal{
			Kind:         "memory",
			Title:        rp.Title,
			Body:         rp.Body,
			UnitType:     rp.UnitType,
			Labels:       rp.Labels,
			ProjectionID: anchorProj,
			ThreadID:     t.ThreadID,
		})
		if err == nil {
			created = append(created, p)
		}
	}
	_ = svc.store.RecordJob(ctx, store.Job{
		Kind:    "llm_distill",
		Status:  "done",
		Target:  threadID,
		Summary: fmt.Sprintf("proposals=%d mode=%s", len(created), modeLabel(svc.isConfigured())),
	})
	return created, nil
}

// SuggestLinks proposes typed SMASH edges (requires/corrects/supplements/related) for a memory doc.
func (svc *Service) SuggestLinks(ctx context.Context, doc string) ([]store.Proposal, error) {
	src, err := svc.store.GetMemory(ctx, doc, 0, "e1")
	if err != nil {
		return nil, err
	}
	candidates, err := svc.store.ListMemories(ctx, "", "", "", 20)
	if err != nil {
		return nil, err
	}
	var others []store.Memory
	for _, c := range candidates {
		if c.Doc != src.Doc {
			others = append(others, c)
		}
	}
	if len(others) == 0 {
		return nil, nil
	}

	type linkDraft struct {
		DstDoc string `json:"dst_doc"`
		Kind   string `json:"kind"`
		Reason string `json:"reason"`
	}
	var drafts []linkDraft
	if svc.isConfigured() {
		var sb strings.Builder
		fmt.Fprintf(&sb, "Source memory %s (%s): %s\n\nCandidate target memories:\n", src.Doc, src.Title, src.Body)
		for _, o := range others {
			fmt.Fprintf(&sb, "- %s (%s): %s\n", o.Doc, o.Title, o.Body)
		}
		sys := `Identify up to 2 valid SMASH typed links from the source memory to candidate memories. Allowed kinds: requires, corrects, supplements, related. Return ONLY JSON array: [{"dst_doc":"...","kind":"...","reason":"..."}].`
		if out, err := svc.chat(ctx, sys, sb.String()); err == nil {
			_ = json.Unmarshal([]byte(extractJSONBlock(out)), &drafts)
		}
	} else {
		// Deterministic label overlap suggestion when offline.
		srcLabels := map[string]bool{}
		for _, l := range src.Labels {
			srcLabels[l] = true
		}
		for _, o := range others {
			for _, l := range o.Labels {
				if srcLabels[l] {
					drafts = append(drafts, linkDraft{
						DstDoc: o.Doc,
						Kind:   "related",
						Reason: "shared label: " + l,
					})
					break
				}
			}
			if len(drafts) >= 2 {
				break
			}
		}
	}

	var out []store.Proposal
	for _, d := range drafts {
		if d.DstDoc == "" || d.Kind == "" {
			continue
		}
		p, err := svc.store.AddProposal(ctx, store.Proposal{
			Kind:     "link",
			Title:    fmt.Sprintf("%s --%s--> %s", src.Doc, d.Kind, d.DstDoc),
			Body:     d.Reason,
			LinkSrc:  src.Doc,
			LinkKind: d.Kind,
			LinkDst:  d.DstDoc,
		})
		if err == nil {
			out = append(out, p)
		}
	}
	_ = svc.store.RecordJob(ctx, store.Job{
		Kind:    "llm_links",
		Status:  "done",
		Target:  doc,
		Summary: fmt.Sprintf("proposals=%d", len(out)),
	})
	return out, nil
}

func (svc *Service) chat(ctx context.Context, systemPrompt, userPrompt string) (string, error) {
	endpoint := strings.TrimRight(svc.cfg.BaseURL, "/") + "/chat/completions"
	model := svc.cfg.Model
	if model == "" {
		model = "openai/gpt-4o-mini"
	}
	payload := map[string]any{
		"model": model,
		"messages": []map[string]string{
			{"role": "system", "content": systemPrompt},
			{"role": "user", "content": userPrompt},
		},
		"temperature": 0.2,
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "SmashMem/0.1")
	apiKey := strings.TrimSpace(svc.cfg.APIKey)
	if apiKey == "" && (svc.cfg.Provider == "magpie" || strings.Contains(svc.cfg.BaseURL, ":3425")) {
		apiKey = "magpie"
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := svc.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("llm http %d: %s", resp.StatusCode, string(raw))
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", err
	}
	if len(parsed.Choices) == 0 {
		return "", nil
	}
	return parsed.Choices[0].Message.Content, nil
}

func extractJSONBlock(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.Index(s, "```"); idx >= 0 {
		rest := s[idx+3:]
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			rest = rest[nl+1:]
		}
		if end := strings.Index(rest, "```"); end >= 0 {
			return strings.TrimSpace(rest[:end])
		}
	}
	return s
}
