package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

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

// eventWithErrorTransport answers every request with a 200 event stream whose body delivers its
// bytes and a read failure together, as a backend connection that breaks while sending its last
// bytes does.
type eventWithErrorTransport struct {
	payload string
}

func (t eventWithErrorTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       &eventWithErrorBody{remaining: []byte(t.payload)},
		Request:    req,
	}, nil
}

// eventWithErrorBody returns its bytes with a read failure in the same read.
type eventWithErrorBody struct {
	remaining []byte
}

func (b *eventWithErrorBody) Read(p []byte) (int, error) {
	if len(b.remaining) == 0 {
		return 0, io.EOF
	}
	n := copy(p, b.remaining)
	b.remaining = b.remaining[n:]
	return n, errors.New("stream read failed")
}

func (b *eventWithErrorBody) Close() error { return nil }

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

// fixedRouteNamed returns the fixed route named name, failing the test when the table has none: a
// test that drives a route of its own names it here rather than spelling its method and path again.
func fixedRouteNamed(t *testing.T, name string) fixedRoute {
	t.Helper()
	for _, route := range fixedRoutes() {
		if route.name == name {
			return route
		}
	}
	t.Fatalf("the fixed route table has no %q route", name)
	return fixedRoute{}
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

	// Every fixed route comes from the shared table, with the status it answers here: the four
	// JSON POST routes and /v1/models alike.
	statuses := map[string]int{
		"chat completions": http.StatusBadRequest,
		"responses":        http.StatusUnprocessableEntity,
		"completions":      http.StatusTooManyRequests,
		"tokenize":         http.StatusInternalServerError,
		"models":           http.StatusServiceUnavailable,
	}
	for _, route := range fixedRoutes() {
		status, covered := statuses[route.name]
		if !covered {
			t.Fatalf("the route %q has no status of its own here", route.name)
		}
		t.Run(route.name, func(t *testing.T) {
			backend := newTestBackend(t, jsonResponder(status, errorBody, headers))
			proxy := newTestProxy(t, testConfig(), backend)
			var requestBody io.Reader
			if route.body != "" {
				requestBody = strings.NewReader(route.body)
			}
			rec := proxy.send(t, route.handler(proxy), route.method, route.path, requestBody, nil)
			if rec.Code != status {
				t.Errorf("status: want %d, got %d (body %s)", status, rec.Code, rec.Body.String())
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
			proxy.limits.request = limit
			rec := proxy.send(t, route.handler(proxy), http.MethodPost, route.path, oversizedReader(limit), nil)
			if rec.Code != http.StatusRequestEntityTooLarge {
				t.Errorf("status: want 413, got %d (body %s)", rec.Code, rec.Body.String())
			}
			proxy.assertNoBackendRequest(t)
		})
	}

	// Only the four JSON routes read the body: /v1/models and the catch-all forward one over
	// the limit of the proxy, whole, whatever its size. The transport they are sent through counts
	// the bytes it is handed, so that the test moves no 100 MiB over a loopback socket.
	for _, tt := range []struct {
		name   string
		method string
		path   string
	}{
		{name: "models", method: http.MethodGet, path: "/v1/models"},
		{name: "catch-all", method: http.MethodPost, path: "/upload"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			transport := &countingTransport{}
			proxy := newClientProxy(t, testConfig(), &http.Client{Transport: transport}, "http://backend.test")
			rec := proxy.send(t, proxy.mux(), tt.method, tt.path, oversizedReader(maxRequestBodySize), nil)
			if rec.Code != http.StatusOK {
				t.Errorf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
			}
			if got := transport.counted(); got != maxRequestBodySize+1 {
				t.Errorf("the backend would receive %d body bytes, want %d", got, maxRequestBodySize+1)
			}
		})
	}
}

// countingTransport answers every request without a backend, counting the bytes of the request
// body the proxy hands it.
type countingTransport struct {
	mu         sync.Mutex
	bodyLength int64
}

func (t *countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	length, err := io.Copy(io.Discard, req.Body)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	t.bodyLength += length
	t.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"object":"list"}`)),
		Request:    req,
	}, nil
}

// counted returns the number of body bytes the proxy handed the transport.
func (t *countingTransport) counted() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.bodyLength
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
	backendChunk := streamChunk(testServedModel, testServedModel)

	for _, route := range jsonRoutes() {
		if route.name == "tokenize" {
			continue // /tokenize reads its response in one piece, it does not stream
		}
		relayedChunk := streamChunk(testPrefix, testServedModel)
		if route.name == "responses" {
			relayedChunk = streamChunk(testServedModel, testPrefix)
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
			serveAborted(t, route.handler(proxy), rec, req)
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

// TestStreamingEventInFailedRead covers a read that delivers a complete SSE event and a failure
// together: the events those bytes complete reach the client, rewritten as they are on any other
// read, and the fragment the failing read left unterminated is dropped with the stream.
func TestStreamingEventInFailedRead(t *testing.T) {
	backendEvent := streamChunk(testServedModel, testServedModel)
	// A second event the failing read left unterminated: it is no complete event, so it goes
	// nowhere, as the trailing fragment of any stream that ends on a read failure does.
	const unterminated = `data: {"id":"chunk-2","model":"` + testServedModel + `"}`
	client := &http.Client{Transport: eventWithErrorTransport{payload: backendEvent + unterminated}}
	proxy := newClientProxy(t, testConfig(), client, "http://backend.test")

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"`+testPrefix+`","messages":[],"stream":true}`))
	// The handlers expect the request ID the httplog middleware sets.
	req = req.WithContext(context.WithValue(req.Context(), httplog.ReqIDKey, uint64(1)))
	rec := &statusRecorder{ResponseRecorder: httptest.NewRecorder()}
	serveAborted(t, proxy.chat(), rec, req)

	if len(rec.statuses) != 1 || rec.statuses[0] != http.StatusOK {
		t.Errorf("statuses written: want only the 200 the stream started with, got %v", rec.statuses)
	}
	if want := streamChunk(testPrefix, testServedModel); rec.Body.String() != want {
		t.Errorf("body: want the complete event the read delivered %q, got %q", want, rec.Body.String())
	}
}

// flushGatedBody yields its first chunk, waits for the proxy to have flushed what it wrote to the
// client, and only then yields the chunk after it: a relay that reads the whole answer into
// memory before writing it never gets the second chunk, and the read fails rather than hangs.
type flushGatedBody struct {
	chunks []string
	// release is closed once the proxy flushed the first chunk to the client.
	release <-chan struct{}
	// waitTimeout is how long the body waits for that flush before failing the read.
	waitTimeout time.Duration
	read        int
}

func (b *flushGatedBody) Read(p []byte) (int, error) {
	switch b.read {
	case 0:
		b.read++
		return copy(p, b.chunks[0]), nil
	case 1:
		timer := time.NewTimer(b.waitTimeout)
		defer timer.Stop()
		select {
		case <-b.release:
		case <-timer.C:
			return 0, errors.New("the first chunk was not flushed to the client")
		}
		b.read++
		return copy(p, b.chunks[1]), nil
	}
	return 0, io.EOF
}

func (b *flushGatedBody) Close() error { return nil }

// flushReleasingRecorder is a ResponseRecorder that releases the backend body it is handed the
// first time the handler flushes what it wrote to the client.
type flushReleasingRecorder struct {
	*httptest.ResponseRecorder
	release chan struct{}
	once    sync.Once
}

func (r *flushReleasingRecorder) Flush() {
	r.ResponseRecorder.Flush()
	r.once.Do(func() { close(r.release) })
}

// TestNonVirtualModelResponsePassthrough covers the answer to a request naming a model the proxy
// does not serve, on all four fixed JSON POST routes: the backend's status, its headers with the
// hop-by-hop ones removed and its body bytes come back as they are, streamed as they arrive, with
// no model name rewritten, no reasoning mirrored, no size cap applied and no error of the proxy
// added where the answer already started.
func TestNonVirtualModelResponsePassthrough(t *testing.T) {
	// The answer names the backend's own model and carries reasoning in one field only: a relay
	// that rewrote the model name or mirrored the reasoning would not give these bytes back.
	const answer = `{"id":"1","object":"chat.completion","model":"Qwen/Qwen3-8B",` +
		`"choices":[{"message":{"role":"assistant","content":"hi","reasoning_content":"because"}}]}`

	t.Run("a non-streaming answer", func(t *testing.T) {
		for _, route := range jsonRoutes() {
			t.Run(route.name, func(t *testing.T) {
				backend := newTestBackend(t, jsonResponder(http.StatusOK, answer,
					map[string]string{"X-Test": "kept", "Proxy-Authenticate": "Basic"}))
				proxy := newTestProxy(t, testConfig(), backend)
				rec := proxy.postRaw(t, route.handler(proxy), route.path,
					anotherModelPayload(t, route.name))
				if rec.Code != http.StatusOK {
					t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				if got := rec.Body.String(); got != answer {
					t.Errorf("body: want the backend body unchanged %q, got %q", answer, got)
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
				// The length the backend declared is relayed as it is, the proxy writing the
				// very bytes it describes.
				if got, want := rec.Header().Get("Content-Length"), strconv.Itoa(len(answer)); got != want {
					t.Errorf("Content-Length: want the backend's %q relayed, got %q", want, got)
				}
			})
		}
	})

	// A chunked answer reaches the client as the backend writes it: its first chunk is flushed
	// before the proxy reads on, and the length the proxy invented would be a length the
	// backend never declared.
	t.Run("a chunked answer is relayed as it arrives", func(t *testing.T) {
		chunks := []string{`{"id":"1","model":"Qwen/Qwen3-8B",`, `"choices":[]}`}
		for _, route := range jsonRoutes() {
			t.Run(route.name, func(t *testing.T) {
				release := make(chan struct{})
				client := &http.Client{Transport: responseTransport{
					status: http.StatusOK,
					header: http.Header{"Content-Type": []string{"application/json"}},
					body: func() io.ReadCloser {
						return &flushGatedBody{
							chunks:      chunks,
							release:     release,
							waitTimeout: 2 * time.Second,
						}
					},
				}}
				proxy := newClientProxy(t, testConfig(), client, "http://backend.test")
				req := httptest.NewRequest(http.MethodPost, route.path,
					strings.NewReader(anotherModelPayload(t, route.name)))
				// The handlers expect the request ID the httplog middleware sets.
				req = req.WithContext(context.WithValue(req.Context(), httplog.ReqIDKey, uint64(1)))
				rec := &flushReleasingRecorder{
					ResponseRecorder: httptest.NewRecorder(),
					release:          release,
				}
				route.handler(proxy).ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				if got, want := rec.Body.String(), strings.Join(chunks, ""); got != want {
					t.Errorf("body:\nwant %q\ngot  %q", want, got)
				}
				if !rec.Flushed {
					t.Error("flush: want the relayed chunk flushed to the client")
				}
			})
		}
	})

	// An event stream is relayed byte for byte, events naming the backend's own model included:
	// nothing parses or rewrites it.
	t.Run("an event stream", func(t *testing.T) {
		events := streamChunk("Qwen/Qwen3-8B", "Qwen/Qwen3-8B") + "data: [DONE]\n\n"
		for _, route := range jsonRoutes() {
			t.Run(route.name, func(t *testing.T) {
				backend := newTestBackend(t, sseResponder(events))
				proxy := newTestProxy(t, testConfig(), backend)
				rec := proxy.postRaw(t, route.handler(proxy), route.path,
					anotherModelPayload(t, route.name))
				if rec.Code != http.StatusOK {
					t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				if got := rec.Body.String(); got != events {
					t.Errorf("stream: want the backend events unchanged %q, got %q", events, got)
				}
			})
		}
	})

	// A backend error keeps its own status, its headers and its body, as on any other route.
	t.Run("a backend error status", func(t *testing.T) {
		const errorBody = `{"error":{"message":"no such model","type":"invalid_request_error"}}`
		for _, route := range jsonRoutes() {
			t.Run(route.name, func(t *testing.T) {
				backend := newTestBackend(t, jsonResponder(http.StatusNotFound, errorBody,
					map[string]string{"X-Test": "kept", "Proxy-Authenticate": "Basic"}))
				proxy := newTestProxy(t, testConfig(), backend)
				rec := proxy.postRaw(t, route.handler(proxy), route.path,
					anotherModelPayload(t, route.name))
				if rec.Code != http.StatusNotFound {
					t.Errorf("status: want 404, got %d (body %s)", rec.Code, rec.Body.String())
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
			})
		}
	})

	// The answer is relayed as it arrives, not read into memory: the cap of the bodies the proxy
	// reads into memory does not bound it, whatever the backend sends.
	t.Run("a body over the response limit", func(t *testing.T) {
		const limit = 64
		overCapBody := `{"id":"1","model":"Qwen/Qwen3-8B","pad":"` + strings.Repeat("x", limit) + `"}`
		for _, route := range jsonRoutes() {
			t.Run(route.name, func(t *testing.T) {
				client := &http.Client{Transport: responseTransport{
					status: http.StatusOK,
					body:   func() io.ReadCloser { return io.NopCloser(strings.NewReader(overCapBody)) },
				}}
				proxy := newClientProxy(t, testConfig(), client, "http://backend.test")
				proxy.limits.response = limit
				rec := proxy.postRaw(t, route.handler(proxy), route.path,
					anotherModelPayload(t, route.name))
				if rec.Code != http.StatusOK {
					t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				if got := rec.Body.String(); got != overCapBody {
					t.Errorf("body: want the backend body whole %q, got %q", overCapBody, got)
				}
			})
		}
	})

	// A backend whose answer fails on its first read leaves the client the status and the
	// headers the proxy already relayed, with no error of the proxy's own added to them.
	t.Run("a backend failing its first read", func(t *testing.T) {
		for _, route := range jsonRoutes() {
			t.Run(route.name, func(t *testing.T) {
				client := &http.Client{Transport: readErrorTransport{}}
				proxy := newClientProxy(t, testConfig(), client, "http://backend.test")
				req := httptest.NewRequest(http.MethodPost, route.path,
					strings.NewReader(anotherModelPayload(t, route.name)))
				// The handlers expect the request ID the httplog middleware sets.
				req = req.WithContext(context.WithValue(req.Context(), httplog.ReqIDKey, uint64(1)))
				rec := &statusRecorder{ResponseRecorder: httptest.NewRecorder()}
				serveAborted(t, route.handler(proxy), rec, req)
				if len(rec.statuses) != 1 || rec.statuses[0] != http.StatusOK {
					t.Errorf("statuses written: want only the 200 the answer started with, got %v", rec.statuses)
				}
				if rec.Code != http.StatusOK {
					t.Errorf("status: want the backend status 200, got %d", rec.Code)
				}
				if got := rec.Body.String(); got != "" {
					t.Errorf("body: want nothing relayed, got %q", got)
				}
			})
		}
	})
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

// TestModifiedRequestCounter covers the count of the requests the proxy modified: a request it
// serves itself — a virtual-model request of each of the four routes, and the served-model fill
// of a /tokenize request without a model name of its own — counts once, including when its
// backend cannot be reached, the proxy having modified it before sending it. A request it
// forwards unchanged, and one it answers before modifying it — refused with HTTP 400, or over
// the request body cap — count nothing.
func TestModifiedRequestCounter(t *testing.T) {
	for _, route := range jsonRoutes() {
		t.Run(route.name+"/a virtual model", func(t *testing.T) {
			proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
			rec := proxy.postRaw(t, route.handler(proxy), route.path, route.body)
			if rec.Code != http.StatusOK {
				t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
			}
			if got := proxy.modifiedRequests.Load(); got != 1 {
				t.Errorf("modified requests: want 1, got %d", got)
			}
		})

		t.Run(route.name+"/another model", func(t *testing.T) {
			proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
			rec := proxy.postRaw(t, route.handler(proxy), route.path,
				anotherModelPayload(t, route.name))
			if rec.Code != http.StatusOK {
				t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
			}
			if got := proxy.modifiedRequests.Load(); got != 0 {
				t.Errorf("modified requests: want none counted for a request forwarded unchanged, got %d", got)
			}
		})

		t.Run(route.name+"/refused", func(t *testing.T) {
			proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
			rec := proxy.postRaw(t, route.handler(proxy), route.path,
				`{"model":"`+testServedModel+`"}`)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status: want 400, got %d (body %s)", rec.Code, rec.Body.String())
			}
			if got := proxy.modifiedRequests.Load(); got != 0 {
				t.Errorf("modified requests: want none counted for a refused request, got %d", got)
			}
			proxy.assertNoBackendRequest(t)
		})

		t.Run(route.name+"/a body over the cap", func(t *testing.T) {
			proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
			proxy.limits.request = 8
			rec := proxy.postRaw(t, route.handler(proxy), route.path, route.body)
			if rec.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("status: want 413, got %d (body %s)", rec.Code, rec.Body.String())
			}
			if got := proxy.modifiedRequests.Load(); got != 0 {
				t.Errorf("modified requests: want none counted for a body refused whole, got %d", got)
			}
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

	// A /tokenize request without a model name of its own is served the served model, which
	// the proxy writes: a modification, counted once.
	for _, tt := range []struct {
		name string
		body string
	}{
		{name: "model absent", body: `{"prompt":"hello"}`},
		{name: "model empty", body: `{"model":"","prompt":"hello"}`},
	} {
		t.Run("tokenize/"+tt.name, func(t *testing.T) {
			proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"count":1}`)
			rec := proxy.postRaw(t, proxy.tokenize(), "/tokenize", tt.body)
			if rec.Code != http.StatusOK {
				t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
			}
			if got := proxy.modifiedRequests.Load(); got != 1 {
				t.Errorf("modified requests: want the filled served model counted once, got %d", got)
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
		rec := httptest.NewRecorder()
		serveAborted(t, proxy.mux(), rec, httptest.NewRequest(http.MethodGet, "/custom/path", nil))
		if rec.Code != http.StatusOK {
			t.Errorf("status: want the backend status 200, got %d", rec.Code)
		}
		if got := rec.Body.String(); got != "" {
			t.Errorf("body: want nothing relayed, got %q", got)
		}
		if !strings.Contains(logs.String(), `level=ERROR msg="failed to write response"`) {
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
	rec := send("/v1/chat/completions", `{"model":"`+testServedModel+`","messages":[]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status: want 400, got %d (body %s)", rec.Code, rec.Body.String())
	}
	wantMessage := "Bad Request - check deepseek-41f-rp logs for more details (request id #2)"
	errorObject, isObject := decodeObject(t, rec.Body.String())["error"].(map[string]any)
	if !isObject {
		t.Fatalf("error: want an object, got %s", rec.Body.String())
	}
	if got := errorObject["message"]; got != wantMessage {
		t.Errorf("error.message: want the ID the request logger assigned, %q, got %v", wantMessage, got)
	}
	assertNumber(t, "error.code", errorObject["code"], http.StatusBadRequest)
}

// TestErrorBodyShape covers the JSON error the proxy answers a refused request with: an
// error object holding the message, the type and the code of the status.
func TestErrorBodyShape(t *testing.T) {
	proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
	rec := proxy.postRaw(t, proxy.chat(), "/v1/chat/completions", `{"model":"`+testServedModel+`"}`)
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
		// The requests this covers: a JSON completion route and /v1/models, whose method, path,
		// body and answer come from the fixed route table, and a path the catch-all forwards.
		chat := fixedRouteNamed(t, "chat completions")
		models := fixedRouteNamed(t, "models")
		requests := []struct {
			name    string
			method  string
			path    string
			body    string
			respond func(http.ResponseWriter)
		}{
			{name: chat.name, method: chat.method, path: chat.path, body: chat.body, respond: chat.respond},
			{name: models.name, method: models.method, path: models.path, respond: models.respond},
			{name: "catch-all", method: http.MethodPost, path: "/custom/path", body: "raw payload",
				respond: jsonResponder(http.StatusOK, `{"id":"1"}`, nil)},
		}
		for _, tt := range requests {
			t.Run(tt.name, func(t *testing.T) {
				backend := newTestBackend(t, tt.respond)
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
		for _, terminator := range lineTerminators("CRLF", "\r\n") {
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

// TestOutboundAcceptEncodingIdentity covers the encoding the proxy asks the backend for: every
// request it makes to the backend — the four fixed POST routes, the two methods of /v1/models and
// the catch-all passthrough — carries Accept-Encoding: identity, replacing the gzip the client
// sent. The proxy compresses nothing itself, so a client asking for gzip receives the identity
// answer the backend gave, whole.
func TestOutboundAcceptEncodingIdentity(t *testing.T) {
	// The answer the backend gives when asked for identity, and the answer the client receives:
	// a completion route rewrites the model member it names.
	backendCompletion := `{"id":"1","model":"` + testServedModel + `"}`
	clientCompletion := `{"id":"1","model":"` + testPrefix + `"}`
	// One chunk carrying the members the three completion routes rewrite.
	streamed := streamChunk(testServedModel, testServedModel)
	relayedStream := streamChunk(testPrefix, testServedModel)

	// exact checks that the client received the body want.
	exact := func(want string) func(*testing.T, *httptest.ResponseRecorder) {
		return func(t *testing.T, rec *httptest.ResponseRecorder) {
			t.Helper()
			if got := rec.Body.String(); got != want {
				t.Errorf("body: want %q, got %q", want, got)
			}
		}
	}

	// Every route family the proxy forwards, with the request the client sends, the identity
	// answer the backend gives, and the check of the answer the client must receive.
	cases := []struct {
		name    string
		method  string
		path    string
		body    string
		respond func(http.ResponseWriter)
		check   func(*testing.T, *httptest.ResponseRecorder)
	}{
		{
			name:    "chat completions",
			method:  http.MethodPost,
			path:    "/v1/chat/completions",
			body:    `{"model":"` + testPrefix + `","messages":[]}`,
			respond: jsonResponder(http.StatusOK, backendCompletion, nil),
			check:   exact(clientCompletion),
		},
		{
			name:    "responses",
			method:  http.MethodPost,
			path:    "/v1/responses",
			body:    `{"model":"` + testPrefix + `","input":"hello"}`,
			respond: jsonResponder(http.StatusOK, backendCompletion, nil),
			check:   exact(clientCompletion),
		},
		{
			name:    "completions",
			method:  http.MethodPost,
			path:    "/v1/completions",
			body:    `{"model":"` + testPrefix + `","prompt":"hello"}`,
			respond: jsonResponder(http.StatusOK, backendCompletion, nil),
			check:   exact(clientCompletion),
		},
		{
			name:    "a streaming chat completion",
			method:  http.MethodPost,
			path:    "/v1/chat/completions",
			body:    `{"model":"` + testPrefix + `","messages":[],"stream":true}`,
			respond: sseResponder(streamed),
			check:   exact(relayedStream),
		},
		{
			name:    "tokenize",
			method:  http.MethodPost,
			path:    "/tokenize",
			body:    `{"model":"` + testPrefix + `","prompt":"hello"}`,
			respond: jsonResponder(http.StatusOK, `{"count":1}`, nil),
			check:   exact(`{"count":1}`),
		},
		{
			name:    "GET /v1/models",
			method:  http.MethodGet,
			path:    "/v1/models",
			respond: jsonResponder(http.StatusOK, modelsBody(servedModelEntry()), nil),
			check: func(t *testing.T, rec *httptest.ResponseRecorder) {
				t.Helper()
				if _, present := modelsByID(t, rec.Body.String())[testPrefix]; !present {
					t.Errorf("data: want the virtual model %q, got %s", testPrefix, rec.Body.String())
				}
			},
		},
		{
			name:    "HEAD /v1/models",
			method:  http.MethodHead,
			path:    "/v1/models",
			respond: jsonResponder(http.StatusOK, modelsBody(servedModelEntry()), nil),
			check:   exact(""),
		},
		{
			name:    "catch-all passthrough",
			method:  http.MethodPost,
			path:    "/custom/path",
			body:    "raw payload",
			respond: jsonResponder(http.StatusOK, backendCompletion, nil),
			check:   exact(backendCompletion),
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			// The backend records the Accept-Encoding of the request it receives, and answers it
			// uncompressed.
			var mu sync.Mutex
			var accepted []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				accepted = append(accepted, r.Header.Get("Accept-Encoding"))
				mu.Unlock()
				tt.respond(w)
			}))
			t.Cleanup(server.Close)

			proxy := newClientProxy(t, testConfig(), server.Client(), server.URL)
			var requestBody io.Reader
			if tt.body != "" {
				requestBody = strings.NewReader(tt.body)
			}
			rec := proxy.send(t, proxy.mux(), tt.method, tt.path, requestBody,
				http.Header{"Accept-Encoding": []string{"gzip"}})
			mu.Lock()
			got, count := accepted, len(accepted)
			mu.Unlock()
			if count != 1 {
				t.Fatalf("the backend received %d request(s), want 1", count)
			}
			if got[0] != "identity" {
				t.Errorf("Accept-Encoding of the backend request: want identity, got %q", got[0])
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
			}
			// The proxy compresses nothing: what the client receives is the identity answer, with
			// no encoding of its own.
			if got := rec.Header().Get("Content-Encoding"); got != "" {
				t.Errorf("Content-Encoding of the client answer: want none, got %q", got)
			}
			tt.check(t, rec)
		})
	}

	// The health check answers on its own: no request, and so no header, reaches the backend.
	t.Run("/health asks the backend nothing", func(t *testing.T) {
		backend := newTestBackend(t, jsonResponder(http.StatusOK, `{}`, nil))
		proxy := newTestProxy(t, testConfig(), backend)
		rec := proxy.send(t, proxy.mux(), http.MethodGet, "/health", nil,
			http.Header{"Accept-Encoding": []string{"gzip"}})
		if rec.Code != http.StatusOK {
			t.Errorf("status: want 200, got %d", rec.Code)
		}
		if got := rec.Header().Get("Content-Encoding"); got != "" {
			t.Errorf("Content-Encoding of the health answer: want none, got %q", got)
		}
		proxy.assertNoBackendRequest(t)
	})
}

// unknownLengthReader hides the length of the bytes it reads, so that the HTTP client of a test
// sends them with the chunked framing a client uses when it knows no length in advance.
type unknownLengthReader struct {
	io.Reader
}

// TestChunkedRequestBodyNormalized covers the framing of the request the proxy sends the backend: a
// fixed JSON route materialises the body it forwards, so the chunked framing the client sent its own
// body with is gone and the backend is asked for that body at its length.
func TestChunkedRequestBodyNormalized(t *testing.T) {
	// postChunked sends body to url with an unknown length, which the client of the test sends
	// chunked, and returns the answer.
	postChunked := func(t *testing.T, url, body string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, url, unknownLengthReader{Reader: strings.NewReader(body)})
		if err != nil {
			t.Fatalf("build the request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
		if err != nil {
			t.Fatalf("post to %s: %v", url, err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}

	for _, route := range jsonRoutes() {
		t.Run(route.name, func(t *testing.T) {
			backend := newTestBackend(t, jsonResponder(http.StatusOK, `{"id":"1"}`, nil))
			proxy := newTestProxy(t, testConfig(), backend)
			server := newProxyServer(t, proxy)

			resp := postChunked(t, server.URL+route.path, route.body)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status: want 200, got %d", resp.StatusCode)
			}
			received := backend.last(t)
			if got := received.TransferEncoding; len(got) != 0 {
				t.Errorf("Transfer-Encoding of the backend request: want none, got %v", got)
			}
			if got := received.Header.Get("Transfer-Encoding"); got != "" {
				t.Errorf("Transfer-Encoding header of the backend request: want none, got %q", got)
			}
			if want := int64(len(received.Body)); received.ContentLength != want {
				t.Errorf("Content-Length of the backend request: want the length of the body %d, got %d",
					want, received.ContentLength)
			}
			if want := strconv.Itoa(len(received.Body)); received.Header.Get("Content-Length") != want {
				t.Errorf("Content-Length header of the backend request: want %s, got %q",
					want, received.Header.Get("Content-Length"))
			}
			if got := proxy.sentBody(t)["model"]; got != testServedModel {
				t.Errorf("model: want the served model %q, got %v", testServedModel, got)
			}
		})
	}

	// The catch-all forwards the body as it came, framing included: the chunked request above is
	// the one a client sends, and the fixed routes are the ones that normalize it.
	t.Run("the catch-all keeps the client's framing", func(t *testing.T) {
		backend := newTestBackend(t, jsonResponder(http.StatusOK, `{"id":"1"}`, nil))
		proxy := newTestProxy(t, testConfig(), backend)
		server := newProxyServer(t, proxy)

		if resp := postChunked(t, server.URL+"/upload", "raw payload"); resp.StatusCode != http.StatusOK {
			t.Fatalf("status: want 200, got %d", resp.StatusCode)
		}
		received := backend.last(t)
		if got := received.TransferEncoding; len(got) != 1 || got[0] != "chunked" {
			t.Errorf("Transfer-Encoding of the backend request: want the client's chunked framing, got %v", got)
		}
		if got := string(received.Body); got != "raw payload" {
			t.Errorf("body: want %q, got %q", "raw payload", got)
		}
	})
}

// TestStreamingDropsContentLength covers a backend stream that declares its own Content-Length: the
// events are rewritten as they pass, so the length the backend declared says nothing about the one
// the client receives, and the stale header is dropped rather than cutting the relayed stream short.
// The client gets every event the backend sent, its last [DONE] included.
func TestStreamingDropsContentLength(t *testing.T) {
	// A virtual model name longer than the served one, so that the rewritten stream is longer than
	// the stream the backend declared the length of: a rewrite can lengthen a stream as it can
	// shorten it, and neither length is the backend's.
	cfg := testConfig()
	cfg.VirtualModelPrefix = strings.Repeat("p", 40)
	virtualModel := cfg.VirtualModelPrefix

	stream := streamChunk(testServedModel, testServedModel) + "data: [DONE]\n\n"
	relayed := streamChunk(virtualModel, testServedModel) + "data: [DONE]\n\n"

	backend := newTestBackend(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(stream)))
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, stream)
	})
	proxy := newTestProxy(t, cfg, backend)
	// A server of the proxy's own: net/http enforces the Content-Length a handler declares, so a
	// stale one cuts the answer the client reads.
	server := newProxyServer(t, proxy)

	resp, err := (&http.Client{Transport: &http.Transport{}}).Post(server.URL+"/v1/chat/completions",
		"application/json",
		strings.NewReader(`{"model":"`+virtualModel+`","messages":[],"stream":true}`))
	if err != nil {
		t.Fatalf("post to the proxy: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: want 200, got %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Length"); got != "" {
		t.Errorf("Content-Length of the client answer: want none, got %q", got)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read the stream the client got: %v", err)
	}
	if got := string(body); got != relayed {
		t.Errorf("stream:\nwant %q\ngot  %q", relayed, got)
	}
}

// truncatedBody yields the bytes it was given and then fails as a body cut short does.
type truncatedBody struct {
	remaining []byte
	err       error
}

func (b *truncatedBody) Read(p []byte) (int, error) {
	if len(b.remaining) == 0 {
		return 0, b.err
	}
	n := copy(p, b.remaining)
	b.remaining = b.remaining[n:]
	return n, nil
}

func (b *truncatedBody) Close() error { return nil }

// TestTruncatedRequestBodyReturnsBadRequest covers a client request body that ends before the length
// it declared: the fixed JSON POST routes answer 400 and ask the backend nothing. A body over the
// limit stays the 413 of TestRequestBodyLimit, and a backend answer the proxy cannot read stays the
// 500 of TestBackendTransportFailure.
func TestTruncatedRequestBodyReturnsBadRequest(t *testing.T) {
	for _, route := range jsonRoutes() {
		t.Run(route.name, func(t *testing.T) {
			proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
			body := &truncatedBody{remaining: []byte(route.body[:len(route.body)/2]), err: io.ErrUnexpectedEOF}
			rec := proxy.send(t, route.handler(proxy), route.method, route.path, body, nil)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status: want 400, got %d (body %s)", rec.Code, rec.Body.String())
			}
			proxy.assertNoBackendRequest(t)
		})
	}

	// The same failure over a connection: a client declares a Content-Length, sends less than it
	// declared, and ends its side of the connection.
	t.Run("a body cut off on the wire", func(t *testing.T) {
		backend := newTestBackend(t, jsonResponder(http.StatusOK, `{"id":"1"}`, nil))
		proxy := newTestProxy(t, testConfig(), backend)
		server := newProxyServer(t, proxy)
		conn, err := net.Dial("tcp", server.Listener.Addr().String())
		if err != nil {
			t.Fatalf("dial the proxy: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		body := `{"model":"` + testPrefix + `","messages":[]}`
		_, err = io.WriteString(conn, "POST /v1/chat/completions HTTP/1.1\r\n"+
			"Host: backend.test\r\nContent-Type: application/json\r\n"+
			"Content-Length: "+strconv.Itoa(len(body)+10)+"\r\n\r\n"+body)
		if err != nil {
			t.Fatalf("write the truncated request: %v", err)
		}
		if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
			t.Fatalf("end the client side of the connection: %v", err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("read the answer of the proxy: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("status: want 400, got %d", resp.StatusCode)
		}
		proxy.assertNoBackendRequest(t)
	})
}

// measuredBody yields the bytes it holds and counts the times it is closed, so that a test can tell
// the upstream body of a response the proxy refused from one it merely stopped reading.
type measuredBody struct {
	reader io.Reader
	mu     sync.Mutex
	closes int
}

func (b *measuredBody) Read(p []byte) (int, error) { return b.reader.Read(p) }

func (b *measuredBody) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closes++
	return nil
}

// closeCount returns how many times the body was closed.
func (b *measuredBody) closeCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closes
}

// responseTransport answers every request with a status and a body of its own, without a backend.
type responseTransport struct {
	status int
	body   func() io.ReadCloser
	// header is the header of the answer when the test gives one, a JSON content type otherwise.
	header http.Header
}

func (t responseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	header := t.header
	if header == nil {
		header = http.Header{"Content-Type": []string{"application/json"}}
	}
	return &http.Response{
		StatusCode: t.status,
		Header:     header,
		Body:       t.body(),
		Request:    req,
	}, nil
}

// TestRelayBodyContentLength covers the framing of a body the proxy relays: the Content-Length the
// backend declared is replaced by the length of the bytes the proxy writes, which the backend
// could not know of a body it rewrote, and a backend that declared none gets none added, its
// answer being framed as it came.
func TestRelayBodyContentLength(t *testing.T) {
	const answer = `{"count":1}`
	for _, tt := range []struct {
		name     string
		declared string
		want     string
	}{
		{name: "a backend that declared no length", declared: "", want: ""},
		{name: "a backend that declared a length", declared: "2", want: strconv.Itoa(len(answer))},
	} {
		t.Run(tt.name, func(t *testing.T) {
			header := http.Header{"Content-Type": []string{"application/json"}}
			if tt.declared != "" {
				header.Set("Content-Length", tt.declared)
			}
			client := &http.Client{Transport: responseTransport{
				status: http.StatusOK,
				header: header,
				body:   func() io.ReadCloser { return &measuredBody{reader: strings.NewReader(answer)} },
			}}
			proxy := newClientProxy(t, testConfig(), client, "http://backend.test")
			rec := proxy.postRaw(t, proxy.tokenize(), "/tokenize",
				`{"model":"`+testPrefix+`","prompt":"hello"}`)
			if rec.Code != http.StatusOK {
				t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
			}
			if got := rec.Body.String(); got != answer {
				t.Errorf("body: want %q, got %q", answer, got)
			}
			if got := rec.Header().Get("Content-Length"); got != tt.want {
				t.Errorf("Content-Length of the client answer: want %q, got %q", tt.want, got)
			}
		})
	}

	// A body the proxy rewrote is longer than the one the backend declared the length of: the
	// client is told the length of the bytes it receives, and reads every one of them.
	t.Run("a rewritten body is told its own length", func(t *testing.T) {
		cfg := testConfig()
		cfg.VirtualModelPrefix = strings.Repeat("p", 30)
		backendBody := `{"id":"1","model":"` + testServedModel + `"}`
		rewritten := `{"id":"1","model":"` + cfg.VirtualModelPrefix + `"}`
		client := &http.Client{Transport: responseTransport{
			status: http.StatusOK,
			header: http.Header{
				"Content-Type":   []string{"application/json"},
				"Content-Length": []string{strconv.Itoa(len(backendBody))},
			},
			body: func() io.ReadCloser { return io.NopCloser(strings.NewReader(backendBody)) },
		}}
		proxy := newClientProxy(t, cfg, client, "http://backend.test")
		rec := proxy.postRaw(t, proxy.chat(), "/v1/chat/completions",
			`{"model":"`+cfg.VirtualModelPrefix+`","messages":[]}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		if got := rec.Body.String(); got != rewritten {
			t.Errorf("body: want %q, got %q", rewritten, got)
		}
		if want := strconv.Itoa(len(rewritten)); rec.Header().Get("Content-Length") != want {
			t.Errorf("Content-Length of the client answer: want %q, got %q", want,
				rec.Header().Get("Content-Length"))
		}
	})
}

// TestResponseBodyLimitConstant pins the cap of the backend response bodies the proxy reads into
// memory: the 100 MiB the request bodies are capped at.
func TestResponseBodyLimitConstant(t *testing.T) {
	if maxResponseBodySize != 100<<20 {
		t.Errorf("the response body limit: want 100 MiB (%d bytes), got %d bytes", 100<<20, maxResponseBodySize)
	}
}

// TestResponseBodyLimit covers the cap of the backend response bodies the proxy reads into memory: a
// body over it is closed at the upstream and the client answered 502 with the proxy's JSON error,
// never a partial upstream body. A body within the cap is relayed as it is, and a stream, which the
// proxy relays as it arrives, is not bounded by the cap at all.
func TestResponseBodyLimit(t *testing.T) {
	// The cap of a test, small enough that a body over it is a few dozen bytes long, and the
	// marker at the head of those bodies, so that a partial relay would be visible.
	const (
		limit  = 64
		marker = "upstream-body-must-not-be-forwarded"
	)
	// overCapBody returns a body longer than the limit, the marker first.
	overCapBody := `{"pad":"` + marker + `"` + strings.Repeat("x", limit) + `"}`

	// refuse drives one over-cap answer through handler, and checks the client was answered 502
	// with the proxy's own error and none of the upstream body, and that the upstream body was
	// closed.
	refuse := func(t *testing.T, status int, send func(*testProxy) *httptest.ResponseRecorder) {
		t.Helper()
		body := &measuredBody{reader: strings.NewReader(overCapBody)}
		client := &http.Client{Transport: responseTransport{status: status, body: func() io.ReadCloser { return body }}}
		proxy := newClientProxy(t, testConfig(), client, "http://backend.test")
		proxy.limits.response = limit
		rec := send(proxy)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status: want 502, got %d (body %s)", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), marker) {
			t.Errorf("body: want no part of the upstream body, got %s", rec.Body.String())
		}
		errorBody := decodeObject(t, rec.Body.String())
		errorObject, isObject := errorBody["error"].(map[string]any)
		if !isObject {
			t.Fatalf("error: want an object, got %v", errorBody["error"])
		}
		if got := errorObject["type"]; got != http.StatusText(http.StatusBadGateway) {
			t.Errorf("error.type: want %q, got %v", http.StatusText(http.StatusBadGateway), got)
		}
		assertNumber(t, "error.code", errorObject["code"], http.StatusBadGateway)
		if got := body.closeCount(); got == 0 {
			t.Error("the upstream body: want it closed, it was not")
		}
	}

	for _, route := range jsonRoutes() {
		t.Run(route.name+"/a success body over the cap", func(t *testing.T) {
			refuse(t, http.StatusOK, func(proxy *testProxy) *httptest.ResponseRecorder {
				return proxy.postRaw(t, route.handler(proxy), route.path, route.body)
			})
		})
		t.Run(route.name+"/an error body over the cap", func(t *testing.T) {
			refuse(t, http.StatusBadRequest, func(proxy *testProxy) *httptest.ResponseRecorder {
				return proxy.postRaw(t, route.handler(proxy), route.path, route.body)
			})
		})
	}

	t.Run("a models answer over the cap", func(t *testing.T) {
		refuse(t, http.StatusOK, func(proxy *testProxy) *httptest.ResponseRecorder {
			return proxy.send(t, proxy.models(), http.MethodGet, "/v1/models", nil, nil)
		})
	})

	// A body of exactly the limit is within it: the cap refuses what is over it, not what reaches it.
	t.Run("a body within the cap is relayed", func(t *testing.T) {
		answer := `{"count":1}` + strings.Repeat(" ", limit-len(`{"count":1}`))
		body := &measuredBody{reader: strings.NewReader(answer)}
		client := &http.Client{Transport: responseTransport{status: http.StatusOK, body: func() io.ReadCloser { return body }}}
		proxy := newClientProxy(t, testConfig(), client, "http://backend.test")
		proxy.limits.response = limit
		rec := proxy.postRaw(t, proxy.tokenize(), "/tokenize",
			`{"model":"`+testPrefix+`","prompt":"hello"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		if got := rec.Body.String(); got != answer {
			t.Errorf("body: want %q, got %q", answer, got)
		}
	})

	// A stream is relayed as it arrives, not read into memory: the cap does not bound it.
	t.Run("a stream is not bounded by the cap", func(t *testing.T) {
		events := streamChunk(testServedModel, testServedModel)
		backend := newTestBackend(t, sseResponder(events))
		proxy := newTestProxy(t, testConfig(), backend)
		proxy.limits.response = limit
		rec := proxy.postRaw(t, proxy.chat(), "/v1/chat/completions",
			`{"model":"`+testPrefix+`","messages":[],"stream":true}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		if got, want := rec.Body.String(), streamChunk(testPrefix, testServedModel); got != want {
			t.Errorf("stream:\nwant %q\ngot  %q", want, got)
		}
	})
}

// TestStreamingFlushWithoutEventStreamContentType covers a stream the proxy relays as it arrives: the
// request logger only flushes the content types it knows to be streams on its own, so the proxy
// flushes every event and every relayed chunk itself, whatever Content-Type the backend named. The
// backend writes its second chunk only once the client received the first, so a response held back
// in a buffer fails here rather than being caught by a timeout alone.
func TestStreamingFlushWithoutEventStreamContentType(t *testing.T) {
	// gatedStream returns a backend that writes its first chunk, waits for the client to have
	// received it, then writes its second, and the function that lets it write the second. A test
	// that ends before releasing it does not hold the backend open: the context of the test ends
	// before its cleanups close the proxy that waits for the request in flight.
	gatedStream := func(t *testing.T, contentType, first, second string) (*testBackend, func()) {
		t.Helper()
		release := make(chan struct{})
		var once sync.Once
		letGo := func() { once.Do(func() { close(release) }) }
		backend := newTestBackend(t, func(w http.ResponseWriter) {
			if contentType != "" {
				w.Header().Set("Content-Type", contentType)
			}
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, first)
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-release:
			case <-t.Context().Done():
				return
			}
			_, _ = io.WriteString(w, second)
			if flusher != nil {
				flusher.Flush()
			}
		})
		t.Cleanup(letGo)
		return backend, letGo
	}

	// post sends a request to the routing table of proxy, behind the production request logger, and
	// returns the answer and a reader over its body. It waits for the answer for a time: a stream
	// the proxy holds back reaches the client with no header at all.
	post := func(t *testing.T, proxy *testProxy, path, body string) (*http.Response, *bufio.Reader) {
		t.Helper()
		server := newProxyServer(t, proxy)
		answered := make(chan struct {
			resp *http.Response
			err  error
		}, 1)
		go func() {
			resp, err := (&http.Client{Transport: &http.Transport{}}).Post(server.URL+path,
				"application/json", strings.NewReader(body))
			answered <- struct {
				resp *http.Response
				err  error
			}{resp, err}
		}()
		select {
		case got := <-answered:
			if got.err != nil {
				t.Fatalf("post to the proxy: %v", got.err)
			}
			t.Cleanup(func() { _ = got.resp.Body.Close() })
			return got.resp, bufio.NewReader(got.resp.Body)
		case <-time.After(5 * time.Second):
			t.Fatal("the proxy answered nothing within 5s: its response is held back")
			return nil, nil
		}
	}

	// readFirst reads what the client receives until it carries marker, failing when the stream
	// ends before it does or when it does not come at all: a response held back in a buffer never
	// reaches the client, whichever side of the gate the test is on.
	readFirst := func(t *testing.T, reader *bufio.Reader, marker string) string {
		t.Helper()
		read := make(chan string, 1)
		go func() {
			var seen strings.Builder
			for {
				line, err := reader.ReadString('\n')
				seen.WriteString(line)
				if err != nil || strings.Contains(seen.String(), marker) {
					read <- seen.String()
					return
				}
			}
		}()
		select {
		case got := <-read:
			if !strings.Contains(got, marker) {
				t.Fatalf("the client received no %q before its stream ended: %q", marker, got)
			}
			return got
		case <-time.After(5 * time.Second):
			t.Fatalf("the client received no %q within 5s: the stream is held back", marker)
			return ""
		}
	}

	// contentTypes are the Content-Types a backend may name for a stream, the ones the request
	// logger flushes on its own left out: the proxy flushes what it relays whatever the backend
	// calls it.
	contentTypes := []struct {
		name        string
		contentType string
	}{
		{name: "no Content-Type", contentType: ""},
		{name: "text/plain", contentType: "text/plain"},
	}

	for _, tt := range contentTypes {
		t.Run("a rewritten stream with "+tt.name, func(t *testing.T) {
			first := streamChunk(testServedModel, testServedModel)
			second := "data: [DONE]\n\n"
			backend, release := gatedStream(t, tt.contentType, first, second)
			proxy := newTestProxy(t, testConfig(), backend)
			resp, reader := post(t, proxy, "/v1/chat/completions",
				`{"model":"`+testPrefix+`","messages":[],"stream":true}`)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status: want 200, got %d", resp.StatusCode)
			}
			// the first event reached the client while the backend still held the second
			got := readFirst(t, reader, `"model":"`+testPrefix+`"`)
			release()
			rest, err := io.ReadAll(reader)
			if err != nil {
				t.Fatalf("read the rest of the stream: %v", err)
			}
			want := streamChunk(testPrefix, testServedModel) + second
			if stream := got + string(rest); stream != want {
				t.Errorf("stream:\nwant %q\ngot  %q", want, stream)
			}
		})

		t.Run("a relayed stream with "+tt.name, func(t *testing.T) {
			first, second := "data: 1\n\n", "data: 2\n\n"
			backend, release := gatedStream(t, tt.contentType, first, second)
			proxy := newTestProxy(t, testConfig(), backend)
			resp, reader := post(t, proxy, "/custom/path", "raw payload")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status: want 200, got %d", resp.StatusCode)
			}
			// the first chunk reached the client while the backend still held the second
			got := readFirst(t, reader, "data: 1")
			release()
			rest, err := io.ReadAll(reader)
			if err != nil {
				t.Fatalf("read the rest of the stream: %v", err)
			}
			if stream := got + string(rest); stream != first+second {
				t.Errorf("stream:\nwant %q\ngot  %q", first+second, stream)
			}
		})
	}
}
