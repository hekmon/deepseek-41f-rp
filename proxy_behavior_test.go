package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/hekmon/httplog/v3"
)

// failingTransport fails every request with a fixed error.
type failingTransport struct {
	err error
}

func (t failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, t.err
}

// readErrorTransport answers every request with a 200 whose body cannot be read.
type readErrorTransport struct{}

func (readErrorTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       readErrorBody{},
		Request:    req,
	}, nil
}

// readErrorBody fails on its first read.
type readErrorBody struct{}

func (readErrorBody) Read([]byte) (int, error) { return 0, errors.New("body read failed") }
func (readErrorBody) Close() error             { return nil }

// midStreamErrorTransport answers every request with a 200 event stream whose body yields
// one chunk and then fails, as a backend that breaks in the middle of a stream does.
type midStreamErrorTransport struct {
	chunk string
}

func (t midStreamErrorTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       &midStreamErrorBody{remaining: []byte(t.chunk)},
		Request:    req,
	}, nil
}

// midStreamErrorBody yields its chunk on the first read and fails on the next one.
type midStreamErrorBody struct {
	remaining []byte
}

func (b *midStreamErrorBody) Read(p []byte) (int, error) {
	if len(b.remaining) == 0 {
		return 0, errors.New("stream read failed")
	}
	n := copy(p, b.remaining)
	b.remaining = b.remaining[n:]
	return n, nil
}

func (b *midStreamErrorBody) Close() error { return nil }

// statusRecorder records every status a handler writes, so a test can tell a late second
// WriteHeader from the status the response started with.
type statusRecorder struct {
	*httptest.ResponseRecorder
	statuses []int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.statuses = append(r.statuses, code)
	r.ResponseRecorder.WriteHeader(code)
}

// newClientProxy builds a proxy over a chosen backend client and target, so a test can
// make the backend unreachable or unreadable without a server.
func newClientProxy(t *testing.T, cfg Config, client *http.Client, rawTarget string) *testProxy {
	t.Helper()
	target, err := url.Parse(rawTarget)
	if err != nil {
		t.Fatalf("parse the fake backend URL: %v", err)
	}
	return &testProxy{
		cfg:      cfg,
		profiles: buildModelProfiles(cfg.VirtualModelPrefix, cfg.EnableExtendedModels),
		httpCli:  client,
		target:   target,
	}
}

// jsonRoute is one of the four JSON POST routes.
type jsonRoute struct {
	name    string
	path    string
	handler func(*testProxy) http.Handler
	body    string
}

func jsonRoutes() []jsonRoute {
	return []jsonRoute{
		{
			name:    "chat completions",
			path:    "/v1/chat/completions",
			handler: func(p *testProxy) http.Handler { return p.chat() },
			body:    `{"model":"` + testPrefix + `","messages":[]}`,
		},
		{
			name:    "responses",
			path:    "/v1/responses",
			handler: func(p *testProxy) http.Handler { return p.responses() },
			body:    `{"model":"` + testPrefix + `","input":"hello"}`,
		},
		{
			name:    "completions",
			path:    "/v1/completions",
			handler: func(p *testProxy) http.Handler { return p.completions() },
			body:    `{"model":"` + testPrefix + `","prompt":"hello"}`,
		},
		{
			name:    "tokenize",
			path:    "/tokenize",
			handler: func(p *testProxy) http.Handler { return p.tokenize() },
			body:    `{"model":"` + testPrefix + `","messages":[]}`,
		},
	}
}

// TestBackendErrorPassthrough covers the relay of backend errors on all five routes: the
// same status, the same headers with hop-by-hop headers removed, and the same body bytes.
func TestBackendErrorPassthrough(t *testing.T) {
	const errorBody = `{"error":{"message":"backend says no","type":"invalid_request_error","code":null}}`
	headers := map[string]string{"X-Test": "kept", "Proxy-Authenticate": "Basic"}

	routes := []struct {
		name    string
		method  string
		path    string
		handler func(*testProxy) http.Handler
		body    string
		status  int
	}{
		{name: "chat completions", method: http.MethodPost, path: "/v1/chat/completions",
			handler: func(p *testProxy) http.Handler { return p.chat() },
			body:    `{"model":"` + testPrefix + `","messages":[]}`, status: http.StatusBadRequest},
		{name: "responses", method: http.MethodPost, path: "/v1/responses",
			handler: func(p *testProxy) http.Handler { return p.responses() },
			body:    `{"model":"` + testPrefix + `","input":"hello"}`, status: http.StatusUnprocessableEntity},
		{name: "completions", method: http.MethodPost, path: "/v1/completions",
			handler: func(p *testProxy) http.Handler { return p.completions() },
			body:    `{"model":"` + testPrefix + `","prompt":"hello"}`, status: http.StatusTooManyRequests},
		{name: "tokenize", method: http.MethodPost, path: "/tokenize",
			handler: func(p *testProxy) http.Handler { return p.tokenize() },
			body:    `{"model":"` + testPrefix + `","messages":[]}`, status: http.StatusInternalServerError},
		{name: "models", method: http.MethodGet, path: "/v1/models",
			handler: func(p *testProxy) http.Handler { return p.models() },
			body:    "", status: http.StatusServiceUnavailable},
	}

	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			backend := newTestBackend(t, jsonResponder(route.status, errorBody, headers))
			proxy := newTestProxy(t, testConfig(), backend)
			var requestBody io.Reader
			if route.body != "" {
				requestBody = strings.NewReader(route.body)
			}
			rec := proxy.send(t, route.handler(proxy), route.method, route.path, requestBody, nil)
			if rec.Code != route.status {
				t.Errorf("status: want %d, got %d (body %s)", route.status, rec.Code, rec.Body.String())
			}
			if got := rec.Body.String(); got != errorBody {
				t.Errorf("body: want the backend body unchanged %q, got %q", errorBody, got)
			}
			if got := rec.Header().Get("X-Test"); got != "kept" {
				t.Errorf("X-Test: want kept, got %q", got)
			}
			if got := rec.Header().Get("Proxy-Authenticate"); got != "" {
				t.Errorf("Proxy-Authenticate: want the hop-by-hop header removed, got %q", got)
			}
			if got := rec.Header().Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type: want the backend value, got %q", got)
			}
			// A streaming error response is relayed as it is too.
			proxy.assertBackendRequestCount(t, 1)
		})
	}

	t.Run("streaming request", func(t *testing.T) {
		for _, route := range jsonRoutes() {
			t.Run(route.name, func(t *testing.T) {
				backend := newTestBackend(t, jsonResponder(http.StatusBadRequest, errorBody, headers))
				proxy := newTestProxy(t, testConfig(), backend)
				request := strings.Replace(route.body, `"model":"`+testPrefix+`"`,
					`"model":"`+testPrefix+`","stream":true`, 1)
				rec := proxy.postRaw(t, route.handler(proxy), route.path, request)
				if rec.Code != http.StatusBadRequest {
					t.Errorf("status: want 400, got %d (body %s)", rec.Code, rec.Body.String())
				}
				if got := rec.Body.String(); got != errorBody {
					t.Errorf("body: want the backend body unchanged %q, got %q", errorBody, got)
				}
				if got := rec.Header().Get("Proxy-Authenticate"); got != "" {
					t.Errorf("Proxy-Authenticate: want the hop-by-hop header removed, got %q", got)
				}
			})
		}
	})
}

// targetBasePathsNeedingCleaning are `-target` base paths whose join with a forwarded path
// has cleaning to do: an unescaped `.` or `..` segment or a repeated slash is cleaned away,
// a trailing slash is dropped, and the join uses a single slash. The target path reaches the
// backend in its escaped form, so an escaped dot segment is neither decoded nor cleaned.
// cleaned is the target path as it reaches the backend, without the forwarded path.
func targetBasePathsNeedingCleaning() []struct {
	raw     string
	cleaned string
} {
	return []struct {
		raw     string
		cleaned string
	}{
		{raw: "/a/../b", cleaned: "/b"},
		{raw: "/a/./b", cleaned: "/a/b"},
		{raw: "/a//b", cleaned: "/a/b"},
		{raw: "/a/./b/", cleaned: "/a/b"},
		{raw: "/a/%2E%2E/b", cleaned: "/a/%2E%2E/b"},
	}
}

// TestHealthAndPassthrough covers the health endpoint and the catch-all handler: a request
// the router does not match reaches the backend unchanged, and its response comes back
// unchanged.
func TestHealthAndPassthrough(t *testing.T) {
	t.Run("health", func(t *testing.T) {
		proxy := newTestProxy(t, testConfig(), newTestBackend(t, jsonResponder(http.StatusOK, `{}`, nil)))
		rec := proxy.send(t, proxy.mux(), http.MethodGet, "/health", nil, nil)
		if rec.Code != http.StatusOK {
			t.Errorf("status: want 200, got %d", rec.Code)
		}
		if got := rec.Body.String(); got != `{"status":"healthy"}` {
			t.Errorf("body: want %q, got %q", `{"status":"healthy"}`, got)
		}
	})

	t.Run("catch-all request", func(t *testing.T) {
		const responseBody = "created by the backend"
		backend := newTestBackend(t, func(w http.ResponseWriter) {
			w.Header().Set("X-Resp", "yes")
			w.Header().Set("Proxy-Authenticate", "Basic")
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, responseBody)
		})
		proxy := newTestProxy(t, testConfig(), backend)
		headers := http.Header{
			"X-Test":              []string{"v"},
			"Authorization":       []string{"Bearer secret"},
			"Proxy-Authorization": []string{"Basic secret"},
		}
		rec := proxy.send(t, proxy.mux(), http.MethodPut, "/custom/path?x=1&y=two",
			strings.NewReader("raw payload"), headers)
		if rec.Code != http.StatusCreated {
			t.Errorf("status: want 201, got %d (body %s)", rec.Code, rec.Body.String())
		}
		if got := rec.Body.String(); got != responseBody {
			t.Errorf("body: want %q, got %q", responseBody, got)
		}
		if got := rec.Header().Get("X-Resp"); got != "yes" {
			t.Errorf("X-Resp: want yes, got %q", got)
		}
		if got := rec.Header().Get("Proxy-Authenticate"); got != "" {
			t.Errorf("Proxy-Authenticate: want the hop-by-hop header removed, got %q", got)
		}

		received := backend.last(t)
		if received.Method != http.MethodPut {
			t.Errorf("method: want PUT, got %s", received.Method)
		}
		if received.Path != "/custom/path" {
			t.Errorf("path: want /custom/path, got %s", received.Path)
		}
		if received.Query != "x=1&y=two" {
			t.Errorf("query: want x=1&y=two, got %s", received.Query)
		}
		if got := string(received.Body); got != "raw payload" {
			t.Errorf("body: want raw payload, got %q", got)
		}
		if got := received.Header.Get("X-Test"); got != "v" {
			t.Errorf("X-Test: want v, got %q", got)
		}
		if got := received.Header.Get("Authorization"); got != "Bearer secret" {
			t.Errorf("Authorization: want the client header, got %q", got)
		}
		if got := received.Header.Get("Proxy-Authorization"); got != "" {
			t.Errorf("Proxy-Authorization: want the hop-by-hop header removed, got %q", got)
		}
	})

	t.Run("unmatched API path", func(t *testing.T) {
		backend := newTestBackend(t, jsonResponder(http.StatusOK, `{"data":[]}`, nil))
		proxy := newTestProxy(t, testConfig(), backend)
		rec := proxy.send(t, proxy.mux(), http.MethodPost, "/v1/embeddings?beta=true",
			strings.NewReader(`{"model":"`+testServedModel+`","input":"hello"}`), nil)
		if rec.Code != http.StatusOK {
			t.Errorf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		received := backend.last(t)
		if received.Method != http.MethodPost || received.Path != "/v1/embeddings" || received.Query != "beta=true" {
			t.Errorf("request: want POST /v1/embeddings?beta=true, got %s %s?%s",
				received.Method, received.Path, received.Query)
		}
		if got := string(received.Body); got != `{"model":"`+testServedModel+`","input":"hello"}` {
			t.Errorf("body: want it unchanged, got %q", got)
		}
	})

	t.Run("catch-all request with a trailing slash", func(t *testing.T) {
		for _, sent := range []string{"/custom/path/?x=1", "/v1/embeddings/", "/v1/models/"} {
			t.Run(sent, func(t *testing.T) {
				backend := newTestBackend(t, jsonResponder(http.StatusOK, `{"data":[]}`, nil))
				proxy := newTestProxy(t, testConfig(), backend)
				proxy.send(t, proxy.mux(), http.MethodGet, sent, nil, nil)
				received := backend.last(t)
				wantPath, wantQuery, _ := strings.Cut(sent, "?")
				if received.Path != wantPath {
					t.Errorf("path: want %q, got %q", wantPath, received.Path)
				}
				if received.Query != wantQuery {
					t.Errorf("query: want %q, got %q", wantQuery, received.Query)
				}
			})
		}
	})

	// The backend receives the escaped path the client sent, byte for byte, whether or not
	// the request carries a trailing slash or a query.
	t.Run("catch-all request with an escaped path", func(t *testing.T) {
		for _, sent := range []string{
			"/custom/a%2Fb",
			"/custom/a%2Fb/",
			"/custom/a%2Fb?x=1&y=two",
			"/custom/a%2Fb/?x=1",
			"/custom/a%23b/",
			"/custom/sp%20ace/",
			"/custom/%2E%2E/x",
			"/v1/models%2F",
		} {
			t.Run(sent, func(t *testing.T) {
				backend := newTestBackend(t, jsonResponder(http.StatusOK, `{"data":[]}`, nil))
				proxy := newTestProxy(t, testConfig(), backend)
				rec := proxy.send(t, proxy.mux(), http.MethodGet, sent, nil, nil)
				if rec.Code != http.StatusOK {
					t.Errorf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				received := backend.last(t)
				wantPath, wantQuery, _ := strings.Cut(sent, "?")
				if received.EscapedPath != wantPath {
					t.Errorf("path: want %q, got %q", wantPath, received.EscapedPath)
				}
				if received.Query != wantQuery {
					t.Errorf("query: want %q, got %q", wantQuery, received.Query)
				}
			})
		}
	})

	t.Run("catch-all request with an escaped path under a target base path", func(t *testing.T) {
		// The base path of the target reaches the backend in its escaped form, in front of
		// the path the client spelled, escaped spelling included.
		for _, basePath := range []string{"/base", "/my%2Fbase", "/%2E%2E/base"} {
			for _, sent := range []string{"/custom/a%2Fb", "/custom/a%2Fb/?x=1", "/custom/path/"} {
				t.Run(basePath+"/"+sent, func(t *testing.T) {
					backend := newTestBackend(t, jsonResponder(http.StatusOK, `{"data":[]}`, nil))
					proxy := newTestProxy(t, testConfig(), backend)
					target, err := url.Parse(backend.server.URL + basePath)
					if err != nil {
						t.Fatalf("parse the fake backend URL: %v", err)
					}
					proxy.target = target
					rec := proxy.send(t, proxy.mux(), http.MethodGet, sent, nil, nil)
					if rec.Code != http.StatusOK {
						t.Errorf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
					}
					received := backend.last(t)
					wantPath, wantQuery, _ := strings.Cut(sent, "?")
					want := basePath + wantPath
					if received.EscapedPath != want {
						t.Errorf("path: want %q, got %q", want, received.EscapedPath)
					}
					if wantDecoded, err := url.PathUnescape(want); err != nil {
						t.Fatalf("unescape the expected path: %v", err)
					} else if received.Path != wantDecoded {
						t.Errorf("decoded path: want %q, got %q", wantDecoded, received.Path)
					}
					if received.Query != wantQuery {
						t.Errorf("query: want %q, got %q", wantQuery, received.Query)
					}
				})
			}
		}
	})

	// A target base path that ends in a slash is joined to the catch-all path with a
	// single slash: the target's own trailing slash is dropped, and the trailing slash of
	// a client path that has one survives the join.
	t.Run("catch-all request under a target base path with a trailing slash", func(t *testing.T) {
		for _, basePath := range []string{"/", "/base/", "/my%2Fbase/", "/%2E%2E/base/"} {
			for _, sent := range []string{"/custom/a%2Fb", "/custom/a%2Fb/?x=1", "/custom/path/"} {
				t.Run(basePath+"/"+sent, func(t *testing.T) {
					backend := newTestBackend(t, jsonResponder(http.StatusOK, `{"data":[]}`, nil))
					proxy := newTestProxy(t, testConfig(), backend)
					target, err := url.Parse(backend.server.URL + basePath)
					if err != nil {
						t.Fatalf("parse the fake backend URL: %v", err)
					}
					proxy.target = target
					rec := proxy.send(t, proxy.mux(), http.MethodGet, sent, nil, nil)
					if rec.Code != http.StatusOK {
						t.Errorf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
					}
					received := backend.last(t)
					clientPath, wantQuery, _ := strings.Cut(sent, "?")
					want := strings.TrimSuffix(basePath, "/") + clientPath
					if received.EscapedPath != want {
						t.Errorf("path: want %q, got %q", want, received.EscapedPath)
					}
					if strings.Contains(received.EscapedPath, "//") {
						t.Errorf("path: want a single slash where the target path joins the client path, got %q",
							received.EscapedPath)
					}
					if wantDecoded, err := url.PathUnescape(want); err != nil {
						t.Fatalf("unescape the expected path: %v", err)
					} else if received.Path != wantDecoded {
						t.Errorf("decoded path: want %q, got %q", wantDecoded, received.Path)
					}
					if received.Query != wantQuery {
						t.Errorf("query: want %q, got %q", wantQuery, received.Query)
					}
				})
			}
		}
	})

	// The join cleans the target base path: an unescaped `.` or `..` segment or a repeated
	// slash in it is cleaned away and its trailing slash dropped, while its escaped form is
	// kept, so an escaped dot segment reaches the backend as written and is not decoded.
	t.Run("catch-all request under a target base path that needs cleaning", func(t *testing.T) {
		for _, base := range targetBasePathsNeedingCleaning() {
			for _, sent := range []string{"/custom/a%2Fb", "/custom/a%2Fb/?x=1", "/custom/path/"} {
				t.Run(base.raw+"/"+sent, func(t *testing.T) {
					backend := newTestBackend(t, jsonResponder(http.StatusOK, `{"data":[]}`, nil))
					proxy := newTestProxy(t, testConfig(), backend)
					target, err := url.Parse(backend.server.URL + base.raw)
					if err != nil {
						t.Fatalf("parse the fake backend URL: %v", err)
					}
					proxy.target = target
					rec := proxy.send(t, proxy.mux(), http.MethodGet, sent, nil, nil)
					if rec.Code != http.StatusOK {
						t.Errorf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
					}
					received := backend.last(t)
					clientPath, wantQuery, _ := strings.Cut(sent, "?")
					want := base.cleaned + clientPath
					if received.EscapedPath != want {
						t.Errorf("path: want %q, got %q", want, received.EscapedPath)
					}
					if strings.Contains(received.EscapedPath, "//") {
						t.Errorf("path: want a single slash where the target path joins the client path, got %q",
							received.EscapedPath)
					}
					if strings.Contains(base.raw, "%2E") && !strings.Contains(received.EscapedPath, "%2E%2E") {
						t.Errorf("path: want the escaped dot segment of the target path kept as written, got %q",
							received.EscapedPath)
					}
					if wantDecoded, err := url.PathUnescape(want); err != nil {
						t.Fatalf("unescape the expected path: %v", err)
					} else if received.Path != wantDecoded {
						t.Errorf("decoded path: want %q, got %q", wantDecoded, received.Path)
					}
					if received.Query != wantQuery {
						t.Errorf("query: want %q, got %q", wantQuery, received.Query)
					}
				})
			}
		}
	})
}

// TestFixedRoutePaths covers the backend path of the five fixed routes: whatever
// percent-encoding the client used to spell the request path, the router serves it with the
// route's own handler and the backend is asked for the route's literal path. The catch-all,
// which forwards a path as the client spelled it, is covered by TestHealthAndPassthrough.
func TestFixedRoutePaths(t *testing.T) {
	// swappedModel checks the completion handlers served the request: they replace the
	// virtual model with the served one, which the catch-all would forward unchanged.
	swappedModel := func(t *testing.T, proxy *testProxy, _ *httptest.ResponseRecorder) {
		t.Helper()
		if got := proxy.sentBody(t)["model"]; got != testServedModel {
			t.Errorf("model: want the served model %q from the route handler, got %v", testServedModel, got)
		}
	}
	// listedModels checks the /v1/models handler served the request: it answers with the
	// virtual models, which the catch-all would relay as they came.
	listedModels := func(t *testing.T, _ *testProxy, rec *httptest.ResponseRecorder) {
		t.Helper()
		if _, present := modelsByID(t, rec.Body.String())[testPrefix]; !present {
			t.Errorf("data: want the virtual model %q from the /v1/models handler, got %s",
				testPrefix, rec.Body.String())
		}
	}

	routes := []struct {
		name      string
		method    string
		path      string
		body      string
		respond   func(http.ResponseWriter)
		spellings []string
		handled   func(t *testing.T, proxy *testProxy, rec *httptest.ResponseRecorder)
	}{
		{
			name:      "chat completions",
			method:    http.MethodPost,
			path:      "/v1/chat/completions",
			body:      `{"model":"` + testPrefix + `","messages":[]}`,
			respond:   jsonResponder(http.StatusOK, `{"id":"1"}`, nil),
			spellings: []string{"/v1/chat/completions", "/v1/chat/%63ompletions", "/v1/%63hat/completions"},
			handled:   swappedModel,
		},
		{
			name:      "responses",
			method:    http.MethodPost,
			path:      "/v1/responses",
			body:      `{"model":"` + testPrefix + `","input":"hello"}`,
			respond:   jsonResponder(http.StatusOK, `{"id":"1"}`, nil),
			spellings: []string{"/v1/responses", "/v1/%72esponses", "/v1/respons%65s"},
			handled:   swappedModel,
		},
		{
			name:      "completions",
			method:    http.MethodPost,
			path:      "/v1/completions",
			body:      `{"model":"` + testPrefix + `","prompt":"hello"}`,
			respond:   jsonResponder(http.StatusOK, `{"id":"1"}`, nil),
			spellings: []string{"/v1/completions", "/v1/%63ompletions", "/v1/completion%73"},
			handled:   swappedModel,
		},
		{
			name:      "tokenize",
			method:    http.MethodPost,
			path:      "/tokenize",
			body:      `{"model":"` + testPrefix + `","messages":[]}`,
			respond:   jsonResponder(http.StatusOK, `{"count":1}`, nil),
			spellings: []string{"/tokenize", "/%74okenize", "/tokeniz%65"},
			handled:   swappedModel,
		},
		{
			name:      "models",
			method:    http.MethodGet,
			path:      "/v1/models",
			respond:   jsonResponder(http.StatusOK, modelsBody(servedModelEntry()), nil),
			spellings: []string{"/v1/models", "/v1/%6Dodels", "/v1/mode%6Cs"},
			handled:   listedModels,
		},
	}

	for _, route := range routes {
		for _, spelling := range route.spellings {
			t.Run(route.name+"/"+spelling, func(t *testing.T) {
				backend := newTestBackend(t, route.respond)
				proxy := newTestProxy(t, testConfig(), backend)
				var requestBody io.Reader
				if route.body != "" {
					requestBody = strings.NewReader(route.body)
				}
				rec := proxy.send(t, proxy.mux(), route.method, spelling, requestBody, nil)
				if rec.Code != http.StatusOK {
					t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				received := backend.last(t)
				if received.EscapedPath != route.path {
					t.Errorf("backend path: want %q, got %q", route.path, received.EscapedPath)
				}
				if received.Path != route.path {
					t.Errorf("backend decoded path: want %q, got %q", route.path, received.Path)
				}
				route.handled(t, proxy, rec)
			})
		}
	}

	// A target base path reaches the backend in front of the route's literal path, and it
	// keeps its own spelling: an escaped separator or an escaped dot segment in the base
	// path is not decoded on its way to the backend.
	t.Run("under a target base path", func(t *testing.T) {
		for _, basePath := range []string{"/base", "/my%2Fbase", "/%2E%2E/base"} {
			for _, route := range routes {
				spelling := route.spellings[len(route.spellings)-1]
				t.Run(basePath+"/"+route.name+"/"+spelling, func(t *testing.T) {
					backend := newTestBackend(t, route.respond)
					proxy := newTestProxy(t, testConfig(), backend)
					target, err := url.Parse(backend.server.URL + basePath)
					if err != nil {
						t.Fatalf("parse the fake backend URL: %v", err)
					}
					proxy.target = target
					var requestBody io.Reader
					if route.body != "" {
						requestBody = strings.NewReader(route.body)
					}
					rec := proxy.send(t, proxy.mux(), route.method, spelling, requestBody, nil)
					if rec.Code != http.StatusOK {
						t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
					}
					received := backend.last(t)
					want := basePath + route.path
					if received.EscapedPath != want {
						t.Errorf("backend path: want %q, got %q", want, received.EscapedPath)
					}
					if wantDecoded, err := url.PathUnescape(want); err != nil {
						t.Fatalf("unescape the expected backend path: %v", err)
					} else if received.Path != wantDecoded {
						t.Errorf("backend decoded path: want %q, got %q", wantDecoded, received.Path)
					}
					route.handled(t, proxy, rec)
				})
			}
		}
	})

	// A target base path that ends in a slash is joined to the route's literal path with a
	// single slash: the target's own trailing slash is dropped and no doubled slash
	// reaches the backend.
	t.Run("under a target base path with a trailing slash", func(t *testing.T) {
		for _, basePath := range []string{"/", "/base/", "/my%2Fbase/", "/%2E%2E/base/"} {
			for _, route := range routes {
				spelling := route.spellings[len(route.spellings)-1]
				t.Run(basePath+"/"+route.name+"/"+spelling, func(t *testing.T) {
					backend := newTestBackend(t, route.respond)
					proxy := newTestProxy(t, testConfig(), backend)
					target, err := url.Parse(backend.server.URL + basePath)
					if err != nil {
						t.Fatalf("parse the fake backend URL: %v", err)
					}
					proxy.target = target
					var requestBody io.Reader
					if route.body != "" {
						requestBody = strings.NewReader(route.body)
					}
					rec := proxy.send(t, proxy.mux(), route.method, spelling, requestBody, nil)
					if rec.Code != http.StatusOK {
						t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
					}
					received := backend.last(t)
					want := strings.TrimSuffix(basePath, "/") + route.path
					if received.EscapedPath != want {
						t.Errorf("backend path: want %q, got %q", want, received.EscapedPath)
					}
					if strings.Contains(received.EscapedPath, "//") {
						t.Errorf("backend path: want a single slash where the target path joins the route, got %q",
							received.EscapedPath)
					}
					if wantDecoded, err := url.PathUnescape(want); err != nil {
						t.Fatalf("unescape the expected backend path: %v", err)
					} else if received.Path != wantDecoded {
						t.Errorf("backend decoded path: want %q, got %q", wantDecoded, received.Path)
					}
					route.handled(t, proxy, rec)
				})
			}
		}
	})

	// The trailing slash of the route path as the client spelled it survives the join with
	// a target base path that ends in a slash: the target's trailing slash is dropped, the
	// client's is kept. The router hands such a request to the catch-all handler, which
	// forwards the path the client spelled, so only the path is checked here.
	t.Run("under a target base path with a trailing slash, a client trailing slash survives", func(t *testing.T) {
		for _, basePath := range []string{"/", "/base/", "/my%2Fbase/"} {
			for _, route := range routes {
				sent := route.path + "/"
				t.Run(basePath+"/"+route.name+"/"+sent, func(t *testing.T) {
					backend := newTestBackend(t, route.respond)
					proxy := newTestProxy(t, testConfig(), backend)
					target, err := url.Parse(backend.server.URL + basePath)
					if err != nil {
						t.Fatalf("parse the fake backend URL: %v", err)
					}
					proxy.target = target
					var requestBody io.Reader
					if route.body != "" {
						requestBody = strings.NewReader(route.body)
					}
					rec := proxy.send(t, proxy.mux(), route.method, sent, requestBody, nil)
					if rec.Code != http.StatusOK {
						t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
					}
					received := backend.last(t)
					want := strings.TrimSuffix(basePath, "/") + sent
					if received.EscapedPath != want {
						t.Errorf("backend path: want %q, got %q", want, received.EscapedPath)
					}
					if strings.Contains(received.EscapedPath, "//") {
						t.Errorf("backend path: want a single slash where the target path joins the route, got %q",
							received.EscapedPath)
					}
					if wantDecoded, err := url.PathUnescape(want); err != nil {
						t.Fatalf("unescape the expected backend path: %v", err)
					} else if received.Path != wantDecoded {
						t.Errorf("backend decoded path: want %q, got %q", wantDecoded, received.Path)
					}
				})
			}
		}
	})

	// The join cleans the target base path: an unescaped `.` or `..` segment or a repeated
	// slash in it is cleaned away and its trailing slash dropped, while its escaped form is
	// kept, so an escaped dot segment reaches the backend as written and is not decoded.
	t.Run("under a target base path that needs cleaning", func(t *testing.T) {
		for _, base := range targetBasePathsNeedingCleaning() {
			for _, route := range routes {
				spelling := route.spellings[len(route.spellings)-1]
				t.Run(base.raw+"/"+route.name+"/"+spelling, func(t *testing.T) {
					backend := newTestBackend(t, route.respond)
					proxy := newTestProxy(t, testConfig(), backend)
					target, err := url.Parse(backend.server.URL + base.raw)
					if err != nil {
						t.Fatalf("parse the fake backend URL: %v", err)
					}
					proxy.target = target
					var requestBody io.Reader
					if route.body != "" {
						requestBody = strings.NewReader(route.body)
					}
					rec := proxy.send(t, proxy.mux(), route.method, spelling, requestBody, nil)
					if rec.Code != http.StatusOK {
						t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
					}
					received := backend.last(t)
					want := base.cleaned + route.path
					if received.EscapedPath != want {
						t.Errorf("backend path: want %q, got %q", want, received.EscapedPath)
					}
					if strings.Contains(received.EscapedPath, "//") {
						t.Errorf("backend path: want a single slash where the target path joins the route, got %q",
							received.EscapedPath)
					}
					if strings.Contains(base.raw, "%2E") && !strings.Contains(received.EscapedPath, "%2E%2E") {
						t.Errorf("backend path: want the escaped dot segment of the target path kept as written, got %q",
							received.EscapedPath)
					}
					if wantDecoded, err := url.PathUnescape(want); err != nil {
						t.Fatalf("unescape the expected backend path: %v", err)
					} else if received.Path != wantDecoded {
						t.Errorf("backend decoded path: want %q, got %q", wantDecoded, received.Path)
					}
					route.handled(t, proxy, rec)
				})
			}
		}
	})
}

// repeatingReader yields size bytes of a filler byte without holding them in memory.
type repeatingReader struct {
	remaining int64
	fill      byte
}

func (r *repeatingReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := int64(len(p))
	if n > r.remaining {
		n = r.remaining
	}
	for i := range p[:n] {
		p[i] = r.fill
	}
	r.remaining -= n
	return int(n), nil
}

// oversizedReader yields more than the maximum request body size.
func oversizedReader() io.Reader {
	return &repeatingReader{remaining: maxRequestBodySize + 1, fill: 'a'}
}

// TestRequestBodyLimit covers the request body limit: a body larger than 100 MiB is
// refused on the four JSON POST routes and forwarded on /v1/models and the catch-all.
func TestRequestBodyLimit(t *testing.T) {
	for _, route := range jsonRoutes() {
		t.Run(route.name, func(t *testing.T) {
			proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
			rec := proxy.send(t, route.handler(proxy), http.MethodPost, route.path, oversizedReader(), nil)
			if rec.Code != http.StatusRequestEntityTooLarge {
				t.Errorf("status: want 413, got %d (body %s)", rec.Code, rec.Body.String())
			}
			proxy.assertNoBackendRequest(t)
		})
	}

	t.Run("models", func(t *testing.T) {
		backend := newDiscardBackend(t)
		proxy := newTestProxy(t, testConfig(), backend)
		rec := proxy.send(t, proxy.models(), http.MethodGet, "/v1/models", oversizedReader(), nil)
		if rec.Code != http.StatusOK {
			t.Errorf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		if got := backend.last(t).BodyLength; int64(got) != maxRequestBodySize+1 {
			t.Errorf("backend received %d body bytes, want %d", got, maxRequestBodySize+1)
		}
	})

	t.Run("catch-all", func(t *testing.T) {
		backend := newDiscardBackend(t)
		proxy := newTestProxy(t, testConfig(), backend)
		rec := proxy.send(t, proxy.mux(), http.MethodPost, "/upload", oversizedReader(), nil)
		if rec.Code != http.StatusOK {
			t.Errorf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		if got := backend.last(t).BodyLength; int64(got) != maxRequestBodySize+1 {
			t.Errorf("backend received %d body bytes, want %d", got, maxRequestBodySize+1)
		}
	})
}

// refusedTarget returns a URL on which no server listens, so any connection attempt is
// refused.
func refusedTarget(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen on a loopback port: %v", err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatalf("close the listener: %v", err)
	}
	return "http://" + address
}

// TestBackendTransportFailure covers the proxy's own answers when the backend cannot be
// reached or its response cannot be read.
func TestBackendTransportFailure(t *testing.T) {
	t.Run("connection refused answers 502", func(t *testing.T) {
		target := refusedTarget(t)
		for _, route := range jsonRoutes() {
			t.Run(route.name, func(t *testing.T) {
				proxy := newClientProxy(t, testConfig(), &http.Client{}, target)
				rec := proxy.postRaw(t, route.handler(proxy), route.path, route.body)
				if rec.Code != http.StatusBadGateway {
					t.Errorf("status: want 502, got %d (body %s)", rec.Code, rec.Body.String())
				}
			})
		}
	})

	t.Run("other transport error answers 500", func(t *testing.T) {
		client := &http.Client{Transport: failingTransport{err: errors.New("transport broke")}}
		for _, route := range jsonRoutes() {
			t.Run(route.name, func(t *testing.T) {
				proxy := newClientProxy(t, testConfig(), client, "http://backend.test")
				rec := proxy.postRaw(t, route.handler(proxy), route.path, route.body)
				if rec.Code != http.StatusInternalServerError {
					t.Errorf("status: want 500, got %d (body %s)", rec.Code, rec.Body.String())
				}
			})
		}
	})

	t.Run("models fetch error answers 502", func(t *testing.T) {
		cases := []struct {
			name   string
			client *http.Client
		}{
			{name: "transport error", client: &http.Client{Transport: failingTransport{err: errors.New("transport broke")}}},
			{name: "response read error", client: &http.Client{Transport: readErrorTransport{}}},
		}
		for _, tt := range cases {
			t.Run(tt.name, func(t *testing.T) {
				proxy := newClientProxy(t, testConfig(), tt.client, "http://backend.test")
				rec := proxy.send(t, proxy.models(), http.MethodGet, "/v1/models", nil, nil)
				if rec.Code != http.StatusBadGateway {
					t.Errorf("status: want 502, got %d (body %s)", rec.Code, rec.Body.String())
				}
			})
		}
	})

	t.Run("unreadable success body answers 500", func(t *testing.T) {
		client := &http.Client{Transport: readErrorTransport{}}
		for _, route := range jsonRoutes() {
			t.Run(route.name, func(t *testing.T) {
				proxy := newClientProxy(t, testConfig(), client, "http://backend.test")
				rec := proxy.postRaw(t, route.handler(proxy), route.path, route.body)
				if rec.Code != http.StatusInternalServerError {
					t.Errorf("status: want 500, got %d (body %s)", rec.Code, rec.Body.String())
				}
			})
		}
	})
}

// TestStreamingBodyReadFailure covers a streaming 2xx backend response that fails after the
// response status has been sent: the client keeps the 2xx it was given and the events
// relayed up to the failure, with no second status and no error body added.
func TestStreamingBodyReadFailure(t *testing.T) {
	// One chunk carries both the members the three routes rewrite: the top-level model of a
	// chat or completions chunk and the response model of a responses event. Each route
	// rewrites its own member only.
	chunk := func(model, responseModel string) string {
		return "data: " + marshalJSONNoTest(map[string]any{
			"id":       "chunk-1",
			"model":    model,
			"response": map[string]any{"id": "resp-1", "model": responseModel},
		}) + "\n\n"
	}
	backendChunk := chunk(testServedModel, testServedModel)

	for _, route := range jsonRoutes() {
		if route.name == "tokenize" {
			continue // /tokenize reads its response in one piece, it does not stream
		}
		relayedChunk := chunk(testPrefix, testServedModel)
		if route.name == "responses" {
			relayedChunk = chunk(testServedModel, testPrefix)
		}
		t.Run(route.name, func(t *testing.T) {
			client := &http.Client{Transport: midStreamErrorTransport{chunk: backendChunk}}
			proxy := newClientProxy(t, testConfig(), client, "http://backend.test")
			request := strings.Replace(route.body, `"model":"`+testPrefix+`"`,
				`"model":"`+testPrefix+`","stream":true`, 1)
			req := httptest.NewRequest(http.MethodPost, route.path, strings.NewReader(request))
			// The handlers expect the request ID the httplog middleware sets.
			req = req.WithContext(context.WithValue(req.Context(), httplog.ReqIDKey, uint64(1)))
			rec := &statusRecorder{ResponseRecorder: httptest.NewRecorder()}
			route.handler(proxy).ServeHTTP(rec, req)
			if len(rec.statuses) != 1 || rec.statuses[0] != http.StatusOK {
				t.Errorf("statuses written: want only the 200 the stream started with, got %v", rec.statuses)
			}
			if rec.Code != http.StatusOK {
				t.Errorf("status: want 200, got %d", rec.Code)
			}
			if got := rec.Body.String(); got != relayedChunk {
				t.Errorf("body: want the events relayed up to the failure %q, got %q", relayedChunk, got)
			}
		})
	}
}

// TestNonObjectSuccessBody covers the relay of a non-streaming success response that is not
// a JSON object: the status, the headers with hop-by-hop headers removed, and the body
// bytes come back unchanged on the three completion routes.
func TestNonObjectSuccessBody(t *testing.T) {
	bodies := []struct {
		name string
		body string
	}{
		{name: "JSON array", body: `[{"id":"a"}]`},
		{name: "JSON string", body: `"just a string"`},
		{name: "JSON null", body: `null`},
		{name: "JSON number", body: `42`},
		{name: "not JSON", body: `not json at all`},
		{name: "empty body", body: ``},
	}

	for _, route := range jsonRoutes() {
		if route.name == "tokenize" {
			continue
		}
		for _, tt := range bodies {
			t.Run(route.name+"/"+tt.name, func(t *testing.T) {
				backend := newTestBackend(t, jsonResponder(http.StatusOK, tt.body,
					map[string]string{"X-Test": "kept", "Proxy-Authenticate": "Basic"}))
				proxy := newTestProxy(t, testConfig(), backend)
				rec := proxy.postRaw(t, route.handler(proxy), route.path, route.body)
				if rec.Code != http.StatusOK {
					t.Errorf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				if got := rec.Body.String(); got != tt.body {
					t.Errorf("body: want the backend body unchanged %q, got %q", tt.body, got)
				}
				if got := rec.Header().Get("X-Test"); got != "kept" {
					t.Errorf("X-Test: want kept, got %q", got)
				}
				if got := rec.Header().Get("Proxy-Authenticate"); got != "" {
					t.Errorf("Proxy-Authenticate: want the hop-by-hop header removed, got %q", got)
				}
			})
		}
	}
}
