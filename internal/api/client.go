package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/pi-dal/smashmem/internal/store"
)

// APIError captures non-2xx HTTP responses returned by SmashMem's REST API.
type APIError struct {
	StatusCode int
	Message    string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.StatusCode, e.Message)
}

// Client calls SmashMem's local REST API.
type Client struct {
	baseURL string
	http    *http.Client
}

// NewClient constructs a SmashMem API client targeting baseURL.
func NewClient(baseURL string, hc *http.Client) *Client {
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		http:    hc,
	}
}

func (c *Client) doJSON(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := ClientForJob(c.http, path).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var errBody struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &errBody) == nil && errBody.Error != "" {
			return &APIError{StatusCode: resp.StatusCode, Message: errBody.Error}
		}
		return &APIError{StatusCode: resp.StatusCode, Message: strings.TrimSpace(string(raw))}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// SearchM0Paged calls POST /api/v1/m0/search.
func (c *Client) SearchM0Paged(ctx context.Context, req store.M0SearchRequest) (store.M0SearchResult, error) {
	var res store.M0SearchResult
	err := c.doJSON(ctx, http.MethodPost, "/api/v1/m0/search", req, &res)
	return res, err
}

// QueryClosureSQL calls POST /api/v1/graph/closure-sql.
func (c *Client) QueryClosureSQL(ctx context.Context, sqlQuery string) (store.ClosureSQLResult, error) {
	var res store.ClosureSQLResult
	err := c.doJSON(ctx, http.MethodPost, "/api/v1/graph/closure-sql", store.ClosureSQLRequest{SQL: sqlQuery}, &res)
	return res, err
}

// BacktraceSession calls POST /api/v1/graph/backtrace.
func (c *Client) BacktraceSession(ctx context.Context, req store.BacktraceRequest) (store.BacktraceResult, error) {
	var res store.BacktraceResult
	err := c.doJSON(ctx, http.MethodPost, "/api/v1/graph/backtrace", req, &res)
	return res, err
}

// ThreadRewoundContrasts calls GET /api/v1/threads/{id}/contrasts.
func (c *Client) ThreadRewoundContrasts(ctx context.Context, threadID string) ([]store.RewoundContrastItem, error) {
	var res struct {
		ThreadID  string                      `json:"thread_id"`
		Contrasts []store.RewoundContrastItem `json:"contrasts"`
	}
	err := c.doJSON(ctx, http.MethodGet, "/api/v1/threads/"+url.PathEscape(threadID)+"/contrasts", nil, &res)
	return res.Contrasts, err
}

// ClientForJob keeps long-running sessions from consuming the ordinary UI
// timeout. Copy the client so concurrent reads retain their own deadlines.
func ClientForJob(client *http.Client, path string) *http.Client {
	var timeout time.Duration
	switch {
	case strings.HasSuffix(path, "/api/v1/import"):
		timeout = 10 * time.Minute
	case strings.Contains(path, "/api/v1/llm/distill/"),
		strings.HasSuffix(path, "/api/v1/graph/analyzers/backtrace/run"),
		strings.HasSuffix(path, "/api/v1/graph/backtrace"):
		timeout = 3 * time.Minute
	default:
		return client
	}
	if client.Timeout == 0 || client.Timeout >= timeout {
		return client
	}
	c := *client
	c.Timeout = timeout
	return &c
}
