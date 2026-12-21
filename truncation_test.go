package main

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

// serveAborted runs a request through a handler that must abort its response, as net/http is told
// to with http.ErrAbortHandler: a handler that returns ends the response as a complete one.
func serveAborted(t *testing.T, handler http.Handler, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	defer func() {
		t.Helper()
		if got := recover(); got != http.ErrAbortHandler {
			t.Errorf("handler: want the response aborted with http.ErrAbortHandler, got %v", got)
		}
	}()
	handler.ServeHTTP(w, r)
}

// TestBackendFailureTruncatesResponse covers, over a real connection, a backend cutting its answer
// short once the proxy started relaying it: the client gets the status and the bytes relayed up to
// the failure, then a read error, never the clean end of a complete response.
func TestBackendFailureTruncatesResponse(t *testing.T) {
	event := streamChunk("Qwen/Qwen3-8B", "Qwen/Qwen3-8B")
	for _, tt := range []struct {
		name   string
		method string
		path   string
		body   string
		sent   string
	}{
		{name: "virtual model stream", method: http.MethodPost, path: "/v1/chat/completions",
			body: `{"model":"` + testPrefix + `","messages":[],"stream":true}`, sent: event},
		{name: "virtual model stream failing before its first event", method: http.MethodPost, path: "/v1/chat/completions",
			body: `{"model":"` + testPrefix + `","messages":[],"stream":true}`},
		{name: "other backend model", method: http.MethodPost, path: "/v1/chat/completions",
			body: `{"model":"Qwen/Qwen3-8B","messages":[],"stream":true}`, sent: event},
		{name: "other backend model failing before its first byte", method: http.MethodPost, path: "/v1/chat/completions",
			body: `{"model":"Qwen/Qwen3-8B","messages":[],"stream":true}`},
		{name: "catch-all path", method: http.MethodGet, path: "/v1/other", sent: event},
	} {
		t.Run(tt.name, func(t *testing.T) {
			backend := newTestBackend(t, func(w http.ResponseWriter) {
				// a type the request logger does not flush on its own: the proxy must
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tt.sent)
				w.(http.Flusher).Flush()
				panic(http.ErrAbortHandler) // cuts the connection in the middle of the answer
			})
			var logs bytes.Buffer
			proxy := newTestProxy(t, testConfig(), backend).logsTo(&logs, slog.LevelInfo)
			server := newProxyServer(t, proxy)
			req, err := http.NewRequest(tt.method, server.URL+tt.path, strings.NewReader(tt.body))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := server.Client().Do(req)
			if err != nil {
				t.Fatalf("want the status the answer started with, got %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("status: want 200, got %d", resp.StatusCode)
			}
			body, err := io.ReadAll(resp.Body)
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Errorf("read: want the client told the answer was cut short, got error %v", err)
			}
			if (len(body) > 0) != (tt.sent != "") {
				t.Errorf("body: want what the backend sent before the failure relayed, got %q", body)
			}
			// the request is logged as handled all the same: Close waits for the handler to end
			server.Close()
			if !strings.Contains(logs.String(), "HTTP request handled") {
				t.Errorf("logs: want the request logged as handled, got:\n%s", logs.String())
			}
		})
	}
}
