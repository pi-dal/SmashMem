package api

import (
	"net/http"
	"strings"
	"time"
)

// ClientForJob keeps long-running sessions from consuming the ordinary UI
// timeout. Copy the client so concurrent reads retain their own deadlines.
func ClientForJob(client *http.Client, path string) *http.Client {
	var timeout time.Duration
	switch {
	case strings.HasSuffix(path, "/api/v1/import"):
		timeout = 10 * time.Minute
	case strings.Contains(path, "/api/v1/llm/distill/"), strings.HasSuffix(path, "/api/v1/graph/analyzers/backtrace/run"):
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
