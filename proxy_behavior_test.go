package main

import (
	"compress/gzip"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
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

// fixedRoute is one of the five routes the proxy serves itself: its name, the method and
// path the router matches, the handler a test proxy builds for it, the request body it takes
// (none for /v1/models), what a fake backend answers, the spellings of its path a test
// drives, and the check that the route's own handler served the request rather than the
// catch-all.
type fixedRoute struct {
	name      string
	method    string
	path      string
	handler   func(*testProxy) http.Handler
	body      string
	respond   func(http.ResponseWriter)
	spellings []string
	handled   func(t *testing.T, proxy *testProxy, rec *httptest.ResponseRecorder)
}

// swappedModel checks the completion handlers served the request: they replace the virtual
// model with the served one, which the catch-all would forward unchanged.
func swappedModel(t *testing.T, proxy *testProxy, _ *httptest.ResponseRecorder) {
	t.Helper()
	if got := proxy.sentBody(t)["model"]; got != testServedModel {
		t.Errorf("model: want the served model %q from the route handler, got %v", testServedModel, got)
	}
}

// listedModels checks the /v1/models handler served the request: it answers with the virtual
// models, which the catch-all would relay as they came.
func listedModels(t *testing.T, _ *testProxy, rec *httptest.ResponseRecorder) {
	t.Helper()
	if _, present := modelsByID(t, rec.Body.String())[testPrefix]; !present {
		t.Errorf("data: want the virtual model %q from the /v1/models handler, got %s",
			testPrefix, rec.Body.String())
	}
}

// fixedRoutes returns the five routes the proxy serves itself.
func fixedRoutes() []fixedRoute {
	ok := func(body string) func(http.ResponseWriter) {
		return jsonResponder(http.StatusOK, body, nil)
	}
	return []fixedRoute{
		{
			name:      "chat completions",
			method:    http.MethodPost,
			path:      "/v1/chat/completions",
			handler:   func(p *testProxy) http.Handler { return p.chat() },
			body:      `{"model":"` + testPrefix + `","messages":[]}`,
			respond:   ok(`{"id":"1"}`),
			spellings: []string{"/v1/chat/completions", "/v1/chat/%63ompletions", "/v1/%63hat/completions"},
			handled:   swappedModel,
		},
		{
			name:      "responses",
			method:    http.MethodPost,
			path:      "/v1/responses",
			handler:   func(p *testProxy) http.Handler { return p.responses() },
			body:      `{"model":"` + testPrefix + `","input":"hello"}`,
			respond:   ok(`{"id":"1"}`),
			spellings: []string{"/v1/responses", "/v1/%72esponses", "/v1/respons%65s"},
			handled:   swappedModel,
		},
		{
			name:      "completions",
			method:    http.MethodPost,
			path:      "/v1/completions",
			handler:   func(p *testProxy) http.Handler { return p.completions() },
			body:      `{"model":"` + testPrefix + `","prompt":"hello"}`,
			respond:   ok(`{"id":"1"}`),
			spellings: []string{"/v1/completions", "/v1/%63ompletions", "/v1/completion%73"},
			handled:   swappedModel,
		},
		{
			name:      "tokenize",
			method:    http.MethodPost,
			path:      "/tokenize",
			handler:   func(p *testProxy) http.Handler { return p.tokenize() },
			body:      `{"model":"` + testPrefix + `","messages":[]}`,
			respond:   ok(`{"count":1}`),
			spellings: []string{"/tokenize", "/%74okenize", "/tokeniz%65"},
			handled:   swappedModel,
		},
		{
			name:      "models",
			method:    http.MethodGet,
			path:      "/v1/models",
			handler:   func(p *testProxy) http.Handler { return p.models() },
			respond:   ok(modelsBody(servedModelEntry())),
			spellings: []string{"/v1/models", "/v1/%6Dodels", "/v1/mode%6Cs"},
			handled:   listedModels,
		},
	}
}

// jsonRoutes returns the four JSON POST routes of the fixed routes: the ones that read a
// JSON object body, answer with JSON and are therefore the ones the body, effort and
// transport tests drive.
func jsonRoutes() []fixedRoute {
	routes := fixedRoutes()
	jsonRoutes := make([]fixedRoute, 0, len(routes))
	for _, route := range routes {
		if route.method == http.MethodPost {
			jsonRoutes = append(jsonRoutes, route)
		}
	}
	return jsonRoutes
}

// TestBackendErrorPassthrough covers the relay of backend errors on all five routes: the
// same status, the same headers with hop-by-hop headers removed, and the same body bytes.
func TestBackendErrorPassthrough(t *testing.T) {
	const errorBody = `{"error":{"message":"backend says no","type":"invalid_request_error","code":null}}`
	headers := map[string]string{"X-Test": "kept", "Proxy-Authenticate": "Basic"}

	// The four JSON POST routes come from the shared table with the status each of them
	// answers here; /v1/models, which that table does not cover, is the fifth case.
	type routeCase struct {
		name    string
		method  string
		path    string
		handler func(*testProxy) http.Handler
		body    string
		status  int
	}
	statuses := map[string]int{
		"chat completions": http.StatusBadRequest,
		"responses":        http.StatusUnprocessableEntity,
		"completions":      http.StatusTooManyRequests,
		"tokenize":         http.StatusInternalServerError,
	}
	routes := make([]routeCase, 0, len(statuses)+1)
	for _, route := range jsonRoutes() {
		routes = append(routes, routeCase{
			name:    route.name,
			method:  http.MethodPost,
			path:    route.path,
			handler: route.handler,
			body:    route.body,
			status:  statuses[route.name],
		})
	}
	routes = append(routes, routeCase{
		name:    "models",
		method:  http.MethodGet,
		path:    "/v1/models",
		handler: func(p *testProxy) http.Handler { return p.models() },
		status:  http.StatusServiceUnavailable,
	})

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

// targetBasePath is a `-target` base path a test appends to the backend URL, and how it
// reaches the backend in front of a forwarded path.
type targetBasePath struct {
	// raw is the base path as the target URL carries it.
	raw string
	// cleaned is the base path as it reaches the backend: it keeps its own escaped
	// spelling, so an escaped dot segment is neither decoded nor cleaned, while its
	// trailing slash is dropped and an unescaped `.` or `..` segment or a repeated slash
	// is cleaned away. An empty cleaned contributes nothing.
	cleaned string
}

// targetBasePaths returns the `-target` base paths the join tests drive.
func targetBasePaths() []targetBasePath {
	return []targetBasePath{
		{raw: "/base", cleaned: "/base"},
		{raw: "/my%2Fbase", cleaned: "/my%2Fbase"},
		{raw: "/%2E%2E/base", cleaned: "/%2E%2E/base"},
		{raw: "/", cleaned: ""},
		{raw: "/base/", cleaned: "/base"},
		{raw: "/my%2Fbase/", cleaned: "/my%2Fbase"},
		{raw: "/%2E%2E/base/", cleaned: "/%2E%2E/base"},
		{raw: "/a/../b", cleaned: "/b"},
		{raw: "/a/./b", cleaned: "/a/b"},
		{raw: "/a//b", cleaned: "/a/b"},
		{raw: "/a/./b/", cleaned: "/a/b"},
		{raw: "/a/%2E%2E/b", cleaned: "/a/%2E%2E/b"},
	}
}

// assertBackendPath fails unless the backend received the escaped path want, decoded to the
// path it escapes to, with a single slash where the target path joins it. An escaped dot
// segment of the target path is kept as it was written, which want says.
func assertBackendPath(t *testing.T, received recordedRequest, want string) {
	t.Helper()
	if received.EscapedPath != want {
		t.Errorf("backend path: want %q, got %q", want, received.EscapedPath)
	}
	if strings.Contains(received.EscapedPath, "//") {
		t.Errorf("backend path: want a single slash where the target path joins the route, got %q",
			received.EscapedPath)
	}
	wantDecoded, err := url.PathUnescape(want)
	if err != nil {
		t.Fatalf("unescape the expected backend path: %v", err)
	}
	if received.Path != wantDecoded {
		t.Errorf("backend decoded path: want %q, got %q", wantDecoded, received.Path)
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
		// The backend is named by the target, whatever host the client asked for.
		if want := proxy.target.Host; received.Host != want {
			t.Errorf("Host: want the target host %q, got %q", want, received.Host)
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

	// A target base path reaches the backend in front of the path the client spelled,
	// escaped spelling included: it keeps its own escaped form, joins with a single slash,
	// and its trailing slash and unescaped dot segments or repeated slashes are cleaned away,
	// while an escaped dot segment reaches the backend as written and is not decoded.
	t.Run("catch-all request under a target base path", func(t *testing.T) {
		for _, base := range targetBasePaths() {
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
					assertBackendPath(t, received, want)
					if strings.Contains(base.raw, "%2E") && !strings.Contains(received.EscapedPath, "%2E%2E") {
						t.Errorf("path: want the escaped dot segment of the target path kept as written, got %q",
							received.EscapedPath)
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
	// serveRoute sends one request of route to the routing table of a proxy whose target
	// carries base, and returns the proxy, the request the backend received and the answer
	// the client got.
	serveRoute := func(t *testing.T, route fixedRoute, base targetBasePath, sent string) (*testProxy, recordedRequest, *httptest.ResponseRecorder) {
		t.Helper()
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
		rec := proxy.send(t, proxy.mux(), route.method, sent, requestBody, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		return proxy, backend.last(t), rec
	}

	for _, route := range fixedRoutes() {
		for _, spelling := range route.spellings {
			t.Run(route.name+"/"+spelling, func(t *testing.T) {
				proxy, received, rec := serveRoute(t, route, targetBasePath{}, spelling)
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

	// A target base path reaches the backend in front of the route's literal path: it keeps
	// its own spelling, an escaped separator or an escaped dot segment included, joins with
	// a single slash, and its trailing slash and unescaped dot segments or repeated slashes
	// are cleaned away.
	t.Run("under a target base path", func(t *testing.T) {
		for _, base := range targetBasePaths() {
			for _, route := range fixedRoutes() {
				spelling := route.spellings[len(route.spellings)-1]
				t.Run(base.raw+"/"+route.name+"/"+spelling, func(t *testing.T) {
					proxy, received, rec := serveRoute(t, route, base, spelling)
					assertBackendPath(t, received, base.cleaned+route.path)
					if strings.Contains(base.raw, "%2E") && !strings.Contains(received.EscapedPath, "%2E%2E") {
						t.Errorf("backend path: want the escaped dot segment of the target path kept as written, got %q",
							received.EscapedPath)
					}
					route.handled(t, proxy, rec)
				})
			}
		}
	})

	// The trailing slash of the route path as the client spelled it survives the join with a
	// target base path, which drops its own trailing slash and joins with a single slash. The
	// router hands such a request to the catch-all handler, which forwards the path the
	// client spelled, so only the path is checked here.
	t.Run("a client trailing slash survives the join", func(t *testing.T) {
		for _, base := range targetBasePaths() {
			for _, route := range fixedRoutes() {
				sent := route.path + "/"
				t.Run(base.raw+"/"+route.name+"/"+sent, func(t *testing.T) {
					_, received, _ := serveRoute(t, route, base, sent)
					assertBackendPath(t, received, base.cleaned+sent)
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

// oversizedReader yields more than size bytes without holding them in memory.
func oversizedReader(size int64) io.Reader {
	return &repeatingReader{remaining: size + 1, fill: 'a'}
}

// TestRequestBodyLimit covers the request body limit: a body larger than the limit is
// refused on the four JSON POST routes and forwarded on /v1/models and the catch-all. The
// limit the proxy is configured with is pinned here to the 100 MiB it is, and the four routes
// are driven with a smaller one of their own, so that the test need not read 400 MB of
// refused bodies to see them refused.
func TestRequestBodyLimit(t *testing.T) {
	const limit = 1 << 20
	if maxRequestBodySize != 100<<20 {
		t.Errorf("the request body limit: want 100 MiB (%d bytes), got %d bytes", 100<<20, maxRequestBodySize)
	}

	for _, route := range jsonRoutes() {
		t.Run(route.name, func(t *testing.T) {
			proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
			proxy.bodyLimit = limit
			rec := proxy.send(t, route.handler(proxy), http.MethodPost, route.path, oversizedReader(limit), nil)
			if rec.Code != http.StatusRequestEntityTooLarge {
				t.Errorf("status: want 413, got %d (body %s)", rec.Code, rec.Body.String())
			}
			proxy.assertNoBackendRequest(t)
		})
	}

	// Only the four JSON routes read the body: /v1/models and the catch-all forward one over
	// the limit of the proxy, whole, whatever its size.
	t.Run("models", func(t *testing.T) {
		backend := newDiscardBackend(t)
		proxy := newTestProxy(t, testConfig(), backend)
		rec := proxy.send(t, proxy.models(), http.MethodGet, "/v1/models", oversizedReader(maxRequestBodySize), nil)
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
		rec := proxy.send(t, proxy.mux(), http.MethodPost, "/upload", oversizedReader(maxRequestBodySize), nil)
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

// TestModifiedRequestCounter covers the count of the requests the proxy rewrote: an accepted
// request of each of the four mutating routes counts once, a rejected one counts nothing, and
// a request whose backend cannot be reached counts, the proxy having rewritten it before
// sending it.
func TestModifiedRequestCounter(t *testing.T) {
	for _, route := range jsonRoutes() {
		t.Run(route.name+"/accepted", func(t *testing.T) {
			proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
			rec := proxy.postRaw(t, route.handler(proxy), route.path, route.body)
			if rec.Code != http.StatusOK {
				t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
			}
			if got := proxy.modifiedRequests.Load(); got != 1 {
				t.Errorf("modified requests: want 1, got %d", got)
			}
		})

		t.Run(route.name+"/rejected", func(t *testing.T) {
			proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
			rec := proxy.postRaw(t, route.handler(proxy), route.path, `{"model":"some-other-model"}`)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status: want 400, got %d (body %s)", rec.Code, rec.Body.String())
			}
			if got := proxy.modifiedRequests.Load(); got != 0 {
				t.Errorf("modified requests: want none counted for a rejected request, got %d", got)
			}
			proxy.assertNoBackendRequest(t)
		})

		t.Run(route.name+"/transport failure", func(t *testing.T) {
			proxy := newClientProxy(t, testConfig(), &http.Client{}, refusedTarget(t))
			rec := proxy.postRaw(t, route.handler(proxy), route.path, route.body)
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("status: want 502, got %d (body %s)", rec.Code, rec.Body.String())
			}
			if got := proxy.modifiedRequests.Load(); got != 1 {
				t.Errorf("modified requests: want the rewritten request counted, got %d", got)
			}
		})
	}
}

// TestPassthroughUpstreamFailure covers the catch-all handler when the backend cannot be
// reached, or its answer cannot be read to its end.
func TestPassthroughUpstreamFailure(t *testing.T) {
	t.Run("connection refused answers 502", func(t *testing.T) {
		proxy := newClientProxy(t, testConfig(), &http.Client{}, refusedTarget(t))
		rec := proxy.send(t, proxy.mux(), http.MethodGet, "/custom/path", nil, nil)
		if rec.Code != http.StatusBadGateway {
			t.Errorf("status: want 502, got %d (body %s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("other transport error answers 500", func(t *testing.T) {
		client := &http.Client{Transport: failingTransport{err: errors.New("transport broke")}}
		proxy := newClientProxy(t, testConfig(), client, "http://backend.test")
		rec := proxy.send(t, proxy.mux(), http.MethodGet, "/custom/path", nil, nil)
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("status: want 500, got %d (body %s)", rec.Code, rec.Body.String())
		}
	})

	// A backend answer whose body cannot be read to its end is cut where the read failed,
	// with the status already sent and the failure logged.
	t.Run("a response body that fails mid-copy", func(t *testing.T) {
		client := &http.Client{Transport: readErrorTransport{}}
		proxy := newClientProxy(t, testConfig(), client, "http://backend.test")
		logs := &syncBuffer{}
		proxy.logsTo(logs, slog.LevelError)
		rec := proxy.send(t, proxy.mux(), http.MethodGet, "/custom/path", nil, nil)
		if rec.Code != http.StatusOK {
			t.Errorf("status: want the backend status 200, got %d", rec.Code)
		}
		if got := rec.Body.String(); got != "" {
			t.Errorf("body: want nothing relayed, got %q", got)
		}
		if !strings.Contains(logs.String(), "failed to stream back response") {
			t.Errorf("logs: want the failed relay logged, got:\n%s", logs)
		}
	})
}

// TestRequestLoggerTotalRequests covers the count of the requests that went through the
// request logger of the routing table: the one a health check never reaches, as the router
// serves it without the middleware.
func TestRequestLoggerTotalRequests(t *testing.T) {
	backend := newTestBackend(t, jsonResponder(http.StatusOK, `{"id":"1"}`, nil))
	proxy := newTestProxy(t, testConfig(), backend)
	mux := proxy.mux()
	if got := proxy.httplogger.TotalRequests(); got != 0 {
		t.Fatalf("requests logged before any: want 0, got %d", got)
	}
	proxy.send(t, mux, http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"`+testPrefix+`","messages":[]}`), nil)
	if got := proxy.httplogger.TotalRequests(); got != 1 {
		t.Errorf("requests logged after one: want 1, got %d", got)
	}
	proxy.send(t, mux, http.MethodGet, "/health", nil, nil)
	if got := proxy.httplogger.TotalRequests(); got != 1 {
		t.Errorf("requests logged after the health check: want it uncounted, got %d", got)
	}
	proxy.send(t, mux, http.MethodPost, "/v1/completions",
		strings.NewReader(`{"model":"`+testPrefix+`","prompt":"hello"}`), nil)
	if got := proxy.httplogger.TotalRequests(); got != 2 {
		t.Errorf("requests logged after two: want 2, got %d", got)
	}
}

// TestRequestIDFromHTTPLogger covers the request ID the handlers log with and name in the
// errors they answer with: it is the one the request logger of the routing table assigns, so
// each request of a routing table carries the next number.
func TestRequestIDFromHTTPLogger(t *testing.T) {
	backend := newTestBackend(t, jsonResponder(http.StatusOK, `{"id":"1"}`, nil))
	proxy := newTestProxy(t, testConfig(), backend)
	mux := proxy.mux()
	// A request the test injects nothing into: the middleware names it.
	send := func(path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
		return rec
	}
	if rec := send("/v1/chat/completions", `{"model":"`+testPrefix+`","messages":[]}`); rec.Code != http.StatusOK {
		t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
	}
	rec := send("/v1/chat/completions", `{"model":"some-other-model","messages":[]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status: want 400, got %d (body %s)", rec.Code, rec.Body.String())
	}
	const wantID = "(request id #2)"
	if got := rec.Body.String(); !strings.Contains(got, wantID) {
		t.Errorf("error body: want the ID the request logger assigned %q, got %q", wantID, got)
	}
}

// TestErrorBodyShape covers the JSON error the proxy answers a refused request with: an
// error object holding the message, the type and the code of the status.
func TestErrorBodyShape(t *testing.T) {
	proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
	rec := proxy.postRaw(t, proxy.chat(), "/v1/chat/completions", `{"model":"some-other-model"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status: want 400, got %d (body %s)", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type: want application/json, got %q", got)
	}
	body := decodeObject(t, rec.Body.String())
	if len(body) != 1 {
		t.Errorf("body: want only an error member, got %v", body)
	}
	errorObject, isObject := body["error"].(map[string]any)
	if !isObject {
		t.Fatalf("error: want an object, got %v", body["error"])
	}
	wantMessage := "Bad Request - check deepseek-41f-rp logs for more details (request id #1)"
	if got := errorObject["message"]; got != wantMessage {
		t.Errorf("error.message: want %q, got %v", wantMessage, got)
	}
	if got := errorObject["type"]; got != "Bad Request" {
		t.Errorf("error.type: want %q, got %v", "Bad Request", got)
	}
	assertNumber(t, "error.code", errorObject["code"], http.StatusBadRequest)
}

// TestExactNumberRoundTrip covers the numbers of a body the proxy rewrites: the members it
// does not transform come back with the JSON text they came with, so a number a float64
// cannot hold and a number spelled with a trailing zero are kept exactly.
func TestExactNumberRoundTrip(t *testing.T) {
	const bigNumber = "12345678901234567890"

	proxy := newJSONProxy(t, testConfig(), http.StatusOK,
		`{"id":"1","model":"`+testServedModel+`","big":`+bigNumber+`,"ratio":1.50}`)
	rec := proxy.postRaw(t, proxy.chat(), "/v1/chat/completions",
		`{"model":"`+testPrefix+`","messages":[],"max_tokens":16.0,"seed":`+bigNumber+`}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
	}
	wantRequest := `{"chat_template_kwargs":{"reasoning_effort":50},"max_tokens":16.0,"messages":[],` +
		`"model":"` + testServedModel + `","seed":` + bigNumber + `,"temperature":1,"top_p":1}`
	if got := string(proxy.backend.last(t).Body); got != wantRequest {
		t.Errorf("backend request:\nwant %s\ngot  %s", wantRequest, got)
	}
	wantResponse := `{"big":` + bigNumber + `,"id":"1","model":"` + testPrefix + `","ratio":1.50}`
	if got := rec.Body.String(); got != wantResponse {
		t.Errorf("response:\nwant %s\ngot  %s", wantResponse, got)
	}
}

// TestConnectionNominatedHeaders covers the headers a Connection header nominates as
// hop-by-hop: they are dropped on the way to the backend and on the way back to the client,
// as the headers of the fixed list are.
func TestConnectionNominatedHeaders(t *testing.T) {
	nominating := http.Header{
		"Connection":  []string{"X-Nominated, close"},
		"X-Nominated": []string{"dropped"},
		"X-Kept":      []string{"kept"},
		"X-Test":      []string{"kept"},
	}
	// A second Connection line nominates another header.
	nominating.Add("Connection", "X-Second-Nominated")
	nominating.Set("X-Second-Nominated", "dropped")

	t.Run("request side", func(t *testing.T) {
		requests := []struct {
			name   string
			method string
			path   string
			body   string
			models bool
		}{
			{name: "chat completions", method: http.MethodPost, path: "/v1/chat/completions",
				body: `{"model":"` + testPrefix + `","messages":[]}`},
			{name: "models", method: http.MethodGet, path: "/v1/models", models: true},
			{name: "catch-all", method: http.MethodPost, path: "/custom/path", body: "raw payload"},
		}
		for _, tt := range requests {
			t.Run(tt.name, func(t *testing.T) {
				respond := jsonResponder(http.StatusOK, `{"id":"1"}`, nil)
				if tt.models {
					respond = jsonResponder(http.StatusOK, modelsBody(servedModelEntry()), nil)
				}
				backend := newTestBackend(t, respond)
				proxy := newTestProxy(t, testConfig(), backend)
				var requestBody io.Reader
				if tt.body != "" {
					requestBody = strings.NewReader(tt.body)
				}
				rec := proxy.send(t, proxy.mux(), tt.method, tt.path, requestBody, nominating)
				if rec.Code != http.StatusOK {
					t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				received := backend.last(t)
				for _, name := range []string{"X-Nominated", "X-Second-Nominated", "Connection"} {
					if got := received.Header.Get(name); got != "" {
						t.Errorf("%s: want the nominated hop-by-hop header dropped, got %q", name, got)
					}
				}
				if got := received.Header.Get("X-Kept"); got != "kept" {
					t.Errorf("X-Kept: want kept, got %q", got)
				}
				if got := received.Header.Get("X-Test"); got != "kept" {
					t.Errorf("X-Test: want kept, got %q", got)
				}
			})
		}
	})

	t.Run("response side", func(t *testing.T) {
		respond := func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Add("Connection", "X-Nominated")
			w.Header().Add("Connection", "X-Second-Nominated")
			w.Header().Set("X-Nominated", "dropped")
			w.Header().Set("X-Second-Nominated", "dropped")
			w.Header().Set("X-Kept", "kept")
			w.Header().Set("Proxy-Authenticate", "Basic")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"id":"1"}`)
		}
		for _, path := range []string{"/v1/chat/completions", "/custom/path"} {
			t.Run(path, func(t *testing.T) {
				backend := newTestBackend(t, respond)
				proxy := newTestProxy(t, testConfig(), backend)
				body := `{"model":"` + testPrefix + `","messages":[]}`
				if path == "/custom/path" {
					body = "raw payload"
				}
				rec := proxy.send(t, proxy.mux(), http.MethodPost, path, strings.NewReader(body), nil)
				if rec.Code != http.StatusOK {
					t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				for _, name := range []string{"X-Nominated", "X-Second-Nominated", "Proxy-Authenticate"} {
					if got := rec.Header().Get(name); got != "" {
						t.Errorf("%s: want the hop-by-hop header dropped, got %q", name, got)
					}
				}
				if got := rec.Header().Get("X-Kept"); got != "kept" {
					t.Errorf("X-Kept: want kept, got %q", got)
				}
			})
		}
	})
}

// countingRecorder records how many times a handler wrote to the response, so that a test can
// tell a stream relayed event by event from a buffer relayed in one piece at its end.
type countingRecorder struct {
	*httptest.ResponseRecorder
	writes int
}

func (r *countingRecorder) Write(p []byte) (int, error) {
	r.writes++
	return r.ResponseRecorder.Write(p)
}

// TestStreamingCRLFEvents covers a backend that delimits the lines of its stream with CRLF:
// its events are relayed one by one, rewritten as they arrive, and keep the CRLF bytes they
// came with, as the events of an LF stream keep theirs.
func TestStreamingCRLFEvents(t *testing.T) {
	// A chunk carrying the top-level model member the chat and completions routes rewrite.
	chunk := func(model string) string {
		return marshalJSONNoTest(map[string]any{"model": model, "id": "chunk-1"})
	}
	// One event carries its data line before another line, so that the terminator of a
	// rewritten line inside an event is checked as well as the one ending the event.
	events := []string{
		": keep-alive\r\n\r\n",
		"event: message\r\ndata: " + chunk(testServedModel) + "\r\nid: 7\r\n\r\n",
		"data: [DONE]\r\n\r\n",
	}
	relayed := ": keep-alive\r\n\r\n" +
		"event: message\r\ndata: " + chunk(testPrefix) + "\r\nid: 7\r\n\r\n" +
		"data: [DONE]\r\n\r\n"

	// stream sends the request of route to its handler behind a recorder that counts the
	// writes, and returns the answer.
	stream := func(t *testing.T, route fixedRoute, body string) *countingRecorder {
		t.Helper()
		backend := newTestBackend(t, sseResponder(events...))
		proxy := newTestProxy(t, testConfig(), backend)
		req := httptest.NewRequest(route.method, route.path, strings.NewReader(body))
		// The handlers expect the request ID the httplog middleware sets.
		req = req.WithContext(context.WithValue(req.Context(), httplog.ReqIDKey, uint64(1)))
		rec := &countingRecorder{ResponseRecorder: httptest.NewRecorder()}
		route.handler(proxy).ServeHTTP(rec, req)
		return rec
	}

	for _, route := range jsonRoutes() {
		if route.name != "chat completions" && route.name != "completions" {
			continue // the two routes that rewrite a top-level model member of a chunk
		}
		t.Run(route.name, func(t *testing.T) {
			request := strings.Replace(route.body, `"model":"`+testPrefix+`"`,
				`"model":"`+testPrefix+`","stream":true`, 1)
			rec := stream(t, route, request)
			if rec.Code != http.StatusOK {
				t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
			}
			if got := rec.Body.String(); got != relayed {
				t.Errorf("stream:\nwant %q\ngot  %q", relayed, got)
			}
			if got := rec.writes; got != len(events) {
				t.Errorf("writes: want the %d events relayed one by one, got %d", len(events), got)
			}
		})
	}

	// A fragment the backend left unterminated stays unterminated, and one it ended with the
	// CRLF of its lines keeps that CRLF.
	t.Run("a trailing data line keeps the terminator the backend sent", func(t *testing.T) {
		for _, terminator := range []struct {
			name string
			raw  string
		}{
			{name: "no terminator", raw: ""},
			{name: "one CRLF", raw: "\r\n"},
		} {
			t.Run(terminator.name, func(t *testing.T) {
				first := "data: " + chunk(testServedModel) + "\r\n\r\n"
				tail := "data: " + chunk(testServedModel) + terminator.raw
				backend := newTestBackend(t, sseResponder(first, tail))
				proxy := newTestProxy(t, testConfig(), backend)
				rec := proxy.postRaw(t, proxy.chat(), "/v1/chat/completions",
					`{"model":"`+testPrefix+`","messages":[],"stream":true}`)
				if rec.Code != http.StatusOK {
					t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				wantStream := "data: " + chunk(testPrefix) + "\r\n\r\n" +
					"data: " + chunk(testPrefix) + terminator.raw
				if got := rec.Body.String(); got != wantStream {
					t.Errorf("stream:\nwant %q\ngot  %q", wantStream, got)
				}
			})
		}
	})
}

// recordingBackend is a backend that records the Accept-Encoding of every request it receives,
// and answers a gzip-compressed event stream to a client that asked for gzip and plain JSON
// otherwise.
type recordingBackend struct {
	mu       sync.Mutex
	accepted []string
	stream   string
}

func (b *recordingBackend) lastAcceptEncoding() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.accepted) == 0 {
		return ""
	}
	return b.accepted[len(b.accepted)-1]
}

// TestStreamingAcceptEncoding covers the compression of a streaming completion: the client's
// Accept-Encoding header is dropped from the outbound request, so the transport itself
// negotiates gzip and hands the proxy the decompressed events it rewrites. A non-streaming
// completion, /tokenize, /v1/models and the catch-all forward the client's header unchanged.
func TestStreamingAcceptEncoding(t *testing.T) {
	// One chunk carrying the members the three completion routes rewrite.
	chunk := func(model, responseModel string) string {
		return "data: " + marshalJSONNoTest(map[string]any{
			"id":       "chunk-1",
			"model":    model,
			"response": map[string]any{"id": "resp-1", "model": responseModel},
		}) + "\n\n"
	}
	stream := chunk(testServedModel, testServedModel)
	backend := &recordingBackend{stream: stream}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backend.mu.Lock()
		backend.accepted = append(backend.accepted, r.Header.Get("Accept-Encoding"))
		backend.mu.Unlock()
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
			compressed := gzip.NewWriter(w)
			_, _ = compressed.Write([]byte(stream))
			_ = compressed.Close()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"1"}`)
	}))
	t.Cleanup(server.Close)

	// send runs one request carrying the client's own Accept-Encoding through the routing
	// table, and returns the answer and the header the backend received.
	send := func(t *testing.T, method, path, body string) (*httptest.ResponseRecorder, string) {
		t.Helper()
		proxy := newClientProxy(t, testConfig(), server.Client(), server.URL)
		var requestBody io.Reader
		if body != "" {
			requestBody = strings.NewReader(body)
		}
		rec := proxy.send(t, proxy.mux(), method, path, requestBody,
			http.Header{"Accept-Encoding": []string{"br"}})
		return rec, backend.lastAcceptEncoding()
	}

	t.Run("a streaming completion is decompressed by the transport", func(t *testing.T) {
		for _, route := range jsonRoutes() {
			if route.name == "tokenize" {
				continue // a tokenize answer is read in one piece, it does not stream
			}
			t.Run(route.name, func(t *testing.T) {
				request := strings.Replace(route.body, `"model":"`+testPrefix+`"`,
					`"model":"`+testPrefix+`","stream":true`, 1)
				rec, acceptEncoding := send(t, route.method, route.path, request)
				if acceptEncoding != "gzip" {
					t.Errorf("Accept-Encoding of the outbound request: want the gzip the transport negotiated, got %q",
						acceptEncoding)
				}
				if rec.Code != http.StatusOK {
					t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				relayed := chunk(testPrefix, testServedModel)
				if route.name == "responses" {
					relayed = chunk(testServedModel, testPrefix)
				}
				if got := rec.Body.String(); got != relayed {
					t.Errorf("stream:\nwant %q\ngot  %q", relayed, got)
				}
			})
		}
	})

	// Every other request forwards the client's Accept-Encoding, as it forwards every other
	// end-to-end header.
	for _, tt := range []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{name: "a non-streaming chat completion", method: http.MethodPost, path: "/v1/chat/completions",
			body: `{"model":"` + testPrefix + `","messages":[]}`},
		{name: "a non-streaming responses request", method: http.MethodPost, path: "/v1/responses",
			body: `{"model":"` + testPrefix + `","input":"hello"}`},
		{name: "a non-streaming completion", method: http.MethodPost, path: "/v1/completions",
			body: `{"model":"` + testPrefix + `","prompt":"hello","stream":false}`},
		{name: "tokenize", method: http.MethodPost, path: "/tokenize",
			body: `{"model":"` + testPrefix + `","prompt":"hello","stream":true}`},
		{name: "models", method: http.MethodGet, path: "/v1/models"},
		{name: "catch-all", method: http.MethodPost, path: "/custom/path", body: "raw payload"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, acceptEncoding := send(t, tt.method, tt.path, tt.body)
			if acceptEncoding != "br" {
				t.Errorf("Accept-Encoding of the outbound request: want the client's %q, got %q", "br", acceptEncoding)
			}
		})
	}
}
