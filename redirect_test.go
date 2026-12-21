package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// TestBackendRedirectRelayed covers a backend answering with a redirect: the client gets the
// redirect itself, and the proxy sends nothing to the address it names, the headers of the client
// above all.
func TestBackendRedirectRelayed(t *testing.T) {
	var followed atomic.Int64
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		followed.Add(1)
	}))
	defer elsewhere.Close()

	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
		for _, tt := range []struct {
			name   string
			method string
			path   string
			body   string
		}{
			{name: "virtual model", method: http.MethodPost, path: "/v1/chat/completions", body: `{"model":"` + testPrefix + `","messages":[]}`},
			{name: "other backend model", method: http.MethodPost, path: "/v1/chat/completions", body: `{"model":"Qwen/Qwen3-8B","messages":[]}`},
			{name: "tokenize", method: http.MethodPost, path: "/tokenize", body: `{"prompt":"hi"}`},
			{name: "models", method: http.MethodGet, path: "/v1/models"},
			{name: "catch-all path", method: http.MethodGet, path: "/docs"},
		} {
			t.Run(http.StatusText(status)+"/"+tt.name, func(t *testing.T) {
				followed.Store(0)
				backend := newTestBackend(t, func(w http.ResponseWriter) {
					w.Header().Set("Location", elsewhere.URL+"/moved")
					w.WriteHeader(status)
				})
				client, err := newHTTPClient()
				if err != nil {
					t.Fatal(err)
				}
				defer client.CloseIdleConnections()
				proxy := newClientProxy(t, testConfig(), client, backend.server.URL)
				rec := proxy.send(t, proxy.mux(), tt.method, tt.path, strings.NewReader(tt.body),
					http.Header{"X-Api-Key": []string{"secret"}})
				if rec.Code != status {
					t.Errorf("status: want the backend's %d, got %d", status, rec.Code)
				}
				if got, want := rec.Header().Get("Location"), elsewhere.URL+"/moved"; got != want {
					t.Errorf("Location: want %q, got %q", want, got)
				}
				if got := followed.Load(); got != 0 {
					t.Errorf("want the redirect left to the client, the proxy followed it %d times", got)
				}
			})
		}
	}
}
