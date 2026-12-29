package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type deadlineProbe func(*http.Request) (*http.Response, error)

func (f deadlineProbe) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestLongImportUsesSeparateDeadline(t *testing.T) {
	client := &http.Client{Timeout: 30 * time.Second, Transport: deadlineProbe(func(r *http.Request) (*http.Response, error) {
		deadline, ok := r.Context().Deadline()
		if !ok || time.Until(deadline) < time.Minute {
			t.Errorf("%s got less than one minute to process a long session", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}
	a := &application{apiURL: "http://localhost", client: client}
	for _, path := range []string{"/api/v1/import", "/api/v1/llm/distill/pi:long", "/api/v1/graph/analyzers/backtrace/run"} {
		if err := a.postJSON(path, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if client.Timeout != 30*time.Second {
		t.Fatal("changed ordinary request timeout")
	}
}
