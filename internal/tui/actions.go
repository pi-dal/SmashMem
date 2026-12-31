package tui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/pi-dal/smashmem/internal/api"
	"github.com/pi-dal/smashmem/internal/importers"
	"github.com/pi-dal/smashmem/internal/store"
)

type statusData struct {
	Status          string      `json:"status"`
	PostgresVersion string      `json:"postgres_version"`
	Stats           store.Stats `json:"stats"`
}

// Messages
type (
	msgLoaded struct {
		status    statusData
		wm        store.WorkingMemory
		proposals []store.Proposal
		graph     store.ThreeLayerGraph
		memories  []store.Memory
		threads   []store.Thread
		endpoints []api.EndpointDoc
		audits    []store.APIAuditEntry
		err       error
	}
	msgThreadArts struct {
		threadID string
		arts     []pgstore.HGArtifact
		steps    []store.ThreadStep
	}
	msgAnalysis struct {
		res store.AnalysisResult
		err error
	}
	msgClosure struct {
		del pgstore.Delivery
		err error
	}
	msgGuard struct {
		res store.GuardCheckResponse
		err error
	}
	msgAction struct {
		notice string
		err    error
		reload bool
	}
)

func (m Model) cmdReload() tea.Cmd {
	apiURL := m.apiURL
	client := m.client
	memQ := m.memQuery
	srcFilter := m.srcFilter
	return func() tea.Msg {
		var out msgLoaded
		if err := getJSON(client, apiURL+"/status", &out.status); err != nil {
			out.err = err
			return out
		}
		_ = getJSON(client, apiURL+"/api/v1/working-memory", &out.wm)
		var pr struct {
			Proposals []store.Proposal `json:"proposals"`
		}
		_ = getJSON(client, apiURL+"/api/v1/proposals?status=pending", &pr)
		out.proposals = pr.Proposals

		_ = getJSON(client, apiURL+"/api/v1/graph/layers?limit=60", &out.graph)

		mq := "/api/v1/memories?limit=80"
		if strings.TrimSpace(memQ) != "" {
			mq += "&q=" + url.QueryEscape(memQ)
		}
		var mems struct {
			Memories []store.Memory `json:"memories"`
		}
		_ = getJSON(client, apiURL+mq, &mems)
		out.memories = mems.Memories

		tq := "/api/v1/threads?summary=1&limit=80"
		if srcFilter != "" {
			tq += "&source=" + url.QueryEscape(srcFilter)
		}
		var ths struct {
			Threads []store.Thread `json:"threads"`
		}
		_ = getJSON(client, apiURL+tq, &ths)
		out.threads = ths.Threads

		var eps struct {
			Endpoints []api.EndpointDoc `json:"endpoints"`
		}
		_ = getJSON(client, apiURL+"/api/v1/endpoints", &eps)
		out.endpoints = eps.Endpoints

		var aud struct {
			Requests []store.APIAuditEntry `json:"requests"`
		}
		_ = getJSON(client, apiURL+"/api/v1/audit/requests?limit=40", &aud)
		out.audits = aud.Requests
		return out
	}
}

func (m Model) cmdLoadThreadArts(threadID string) tea.Cmd {
	apiURL, client := m.apiURL, m.client
	return func() tea.Msg {
		var out struct {
			Artifacts []pgstore.HGArtifact `json:"artifacts"`
			Steps     []store.ThreadStep   `json:"steps"`
		}
		_ = getJSON(client, apiURL+"/api/v1/threads/"+url.PathEscape(threadID), &out)
		return msgThreadArts{threadID: threadID, arts: out.Artifacts, steps: out.Steps}
	}
}

func (m Model) cmdAnalyze(name, nodeID string) tea.Cmd {
	apiURL, client := m.apiURL, m.client
	return func() tea.Msg {
		var res store.AnalysisResult
		err := postJSON(client, apiURL+"/api/v1/graph/analyzers/"+url.PathEscape(name)+"/run", store.AnalysisRequest{NodeID: nodeID}, &res)
		return msgAnalysis{res: res, err: err}
	}
}

func (m Model) cmdClosure(doc string) tea.Cmd {
	apiURL, client := m.apiURL, m.client
	return func() tea.Msg {
		var del pgstore.Delivery
		err := postJSON(client, apiURL+"/api/v1/graph/closure", map[string]any{"docs": []string{doc}}, &del)
		return msgClosure{del: del, err: err}
	}
}

func (m Model) cmdSync() tea.Cmd {
	apiURL, client := m.apiURL, m.client
	return func() tea.Msg {
		var rep importers.ImportReport
		err := postJSON(client, apiURL+"/api/v1/import", map[string]any{"source": "all", "limit": 25}, &rep)
		if err != nil {
			return msgAction{err: err}
		}
		return msgAction{
			notice: fmt.Sprintf("Synced %d sessions (%d skipped, %d errors)", rep.Imported, rep.Skipped, rep.Errors),
			reload: true,
		}
	}
}

func (m Model) cmdGuardCheck() tea.Cmd {
	apiURL, client := m.apiURL, m.client
	tool := strings.TrimSpace(m.guardTool)
	if tool == "" {
		tool = "restore_snapshot"
	}
	argStr := m.guardArg
	return func() tea.Msg {
		callArgs := map[string]any{}
		var idents []string
		for _, pair := range strings.Split(argStr, ",") {
			if k, v, ok := strings.Cut(pair, "="); ok {
				k = strings.TrimSpace(k)
				if k != "" {
					callArgs[k] = strings.TrimSpace(v)
					idents = append(idents, k)
				}
			}
		}
		var res store.GuardCheckResponse
		err := postJSON(client, apiURL+"/api/v1/guard/check", map[string]any{
			"tools":      map[string]string{tool: "write"},
			"ident_args": idents,
			"calls":      []map[string]any{{"tool": tool, "args": callArgs}},
		}, &res)
		return msgGuard{res: res, err: err}
	}
}

func (m Model) cmdResolveProposal(proposalID string, approve bool) tea.Cmd {
	apiURL, client := m.apiURL, m.client
	return func() tea.Msg {
		err := postJSON(client, apiURL+"/api/v1/proposals/"+url.PathEscape(proposalID)+"/resolve", map[string]any{
			"approve": approve,
		}, nil)
		verb := "Rejected"
		if approve {
			verb = "Approved"
		}
		return msgAction{notice: verb + " proposal " + proposalID, err: err, reload: true}
	}
}

func (m Model) cmdAddMemory(in store.AddMemoryInput) tea.Cmd {
	apiURL, client := m.apiURL, m.client
	return func() tea.Msg {
		err := postJSON(client, apiURL+"/api/v1/memories", in, nil)
		return msgAction{notice: "Saved Layer-D memory", err: err, reload: true}
	}
}

func (m Model) cmdWithdrawMemory(doc string) tea.Cmd {
	apiURL, client := m.apiURL, m.client
	return func() tea.Msg {
		err := deleteJSON(client, apiURL+"/api/v1/memories/"+url.PathEscape(doc))
		return msgAction{notice: "Withdrew memory " + doc, err: err, reload: true}
	}
}

func (m Model) cmdDistillThread(threadID string) tea.Cmd {
	apiURL, client := m.apiURL, m.client
	return func() tea.Msg {
		var out struct {
			Proposals []store.Proposal `json:"proposals"`
		}
		err := postJSON(client, apiURL+"/api/v1/llm/distill/"+url.PathEscape(threadID), map[string]any{}, &out)
		return msgAction{
			notice: fmt.Sprintf("Distilled %s -> %d proposal(s)", threadID, len(out.Proposals)),
			err:    err,
			reload: true,
		}
	}
}

func (m Model) cmdCrossSync() tea.Cmd {
	apiURL, client := m.apiURL, m.client
	return func() tea.Msg {
		err := postJSON(client, apiURL+"/api/v1/sync/now", map[string]any{}, nil)
		return msgAction{notice: "Cross-device memory sync completed", err: err, reload: true}
	}
}

func (m Model) cmdConnectMagpie() tea.Cmd {
	apiURL, client := m.apiURL, m.client
	return func() tea.Msg {
		err := postJSON(client, apiURL+"/api/v1/llm/magpie/connect", map[string]any{}, nil)
		return msgAction{notice: "Connected Hybrid LLM to local Magpie gateway", err: err, reload: true}
	}
}

func (m Model) cmdRefreshWM() tea.Cmd {
	apiURL, client := m.apiURL, m.client
	return func() tea.Msg {
		err := postJSON(client, apiURL+"/api/v1/working-memory/refresh", map[string]any{}, nil)
		return msgAction{notice: "Refreshed Working Memory", err: err, reload: true}
	}
}

func getJSON(client *http.Client, u string, dst any) error {
	resp, err := client.Get(u)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return json.NewDecoder(resp.Body).Decode(dst)
}

func postJSON(client *http.Client, u string, body any, dst any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	resp, err := api.ClientForJob(client, u).Post(u, "application/json", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if dst == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(dst)
}

func deleteJSON(client *http.Client, u string) error {
	req, err := http.NewRequest(http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}
