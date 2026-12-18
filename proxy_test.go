package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/hekmon/httplog/v3"
)

// The served model the tests configure, and its default virtual model prefix.
const (
	testServedModel = "deepseek-ai/DeepSeek-V4.1-Flash"
	testPrefix      = "deepseek41f"
)

// testLogger is a logger no test reads the output of.
func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// testLadder mirrors the numbered reasoning effort ladder.
var testLadder = []struct {
	Label string
	Value float64
}{
	{Label: "minimal", Value: 18},
	{Label: "low", Value: 27},
	{Label: "medium", Value: 50},
	{Label: "high", Value: 61},
	{Label: "xhigh", Value: 84},
	{Label: "max", Value: 100},
}

// envLookup returns a lookup function over a fixed environment, so a config test never
// reads the process environment.
func envLookup(env map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		value, exists := env[name]
		return value, exists
	}
}

// noEnv is an environment in which no variable is set.
var noEnv = envLookup(nil)

// modelsBody builds the backend model list body a /v1/models answer carries, from its entries.
func modelsBody(data ...any) string {
	entries := make([]any, 0, len(data))
	entries = append(entries, data...)
	return marshalJSONNoTest(map[string]any{
		"object": "list",
		"data":   entries,
	})
}

// servedModelEntry returns a backend model entry for the served model.
func servedModelEntry() map[string]any {
	return map[string]any{
		"id":            testServedModel,
		"object":        "model",
		"created":       float64(1700000000),
		"max_model_len": float64(163840),
		"owned_by":      "vllm",
		"root":          "/models/served",
		"parent":        nil,
		"permission": []any{
			map[string]any{"id": "modelperm-1", "allow_create_engine": false, "is_scaling": false},
		},
	}
}

// recordedRequest is one request a fake backend received.
type recordedRequest struct {
	Method string
	Path   string
	// EscapedPath is the request path as the backend received it, percent-encoding
	// included, which is what the client sent.
	EscapedPath string
	Query       string
	// Host is the Host header of the request as the backend received it.
	Host   string
	Header http.Header
	Body   []byte
	// BodyLength is how many bytes the backend read from the request body. A backend built
	// by newDiscardBackend keeps no body bytes, only this length.
	BodyLength int
}

// testBackend is a hermetic stand-in for a backend: it records every request it receives
// and answers with the response the test configured.
type testBackend struct {
	mu       sync.Mutex
	received []recordedRequest
	respond  func(w http.ResponseWriter)
	server   *httptest.Server
	keepBody bool
}

func newTestBackend(t *testing.T, respond func(w http.ResponseWriter)) *testBackend {
	t.Helper()
	return newRecordingBackend(t, respond, true)
}

// newDiscardBackend answers every request with HTTP 200 and records only the length of
// the body it received, so a test can send a body too large to keep in memory.
func newDiscardBackend(t *testing.T) *testBackend {
	t.Helper()
	return newRecordingBackend(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"object":"list"}`)
	}, false)
}

func newRecordingBackend(t *testing.T, respond func(w http.ResponseWriter), keepBody bool) *testBackend {
	t.Helper()
	backend := &testBackend{respond: respond, keepBody: keepBody}
	backend.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record := recordedRequest{
			Method:      r.Method,
			Path:        r.URL.Path,
			EscapedPath: r.URL.EscapedPath(),
			Query:       r.URL.RawQuery,
			Host:        r.Host,
			Header:      r.Header.Clone(),
		}
		if keepBody {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			record.Body = body
			record.BodyLength = len(body)
		} else {
			length, err := io.Copy(io.Discard, r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			record.BodyLength = int(length)
		}
		backend.record(record)
		backend.respond(w)
	}))
	t.Cleanup(backend.server.Close)
	return backend
}

func (b *testBackend) record(record recordedRequest) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.received = append(b.received, record)
}

// requests returns every request the backend received, in order. A proxy built over a
// chosen backend client has no backend server, so it reports no requests.
func (b *testBackend) requests() []recordedRequest {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]recordedRequest(nil), b.received...)
}

// last returns the last request the backend received.
func (b *testBackend) last(t *testing.T) recordedRequest {
	t.Helper()
	requests := b.requests()
	if len(requests) == 0 {
		t.Fatal("the backend received no request")
	}
	return requests[len(requests)-1]
}

// jsonResponder answers with a JSON body, its status code and optional extra headers.
func jsonResponder(status int, body string, headers map[string]string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		for name, value := range headers {
			w.Header().Set(name, value)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// sseResponder answers with an event stream, event by event.
func sseResponder(events ...string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		for _, event := range events {
			_, _ = io.WriteString(w, event)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
		}
	}
}

// testConfig is a valid configuration for the fake backend: the default prefix with the
// extended model gate on.
func testConfig() Config {
	return Config{
		ServedModelName:      testServedModel,
		VirtualModelPrefix:   testPrefix,
		EnableExtendedModels: true,
	}
}

// testProxy wires the proxy handlers to a fake backend, with the logger, the request logger,
// the modified-request counter and the body limit the server hands them.
type testProxy struct {
	cfg      Config
	profiles map[string]ModelProfile
	// virtualModels is the ordered virtual model list the proxy derives once at startup.
	virtualModels []string
	// modifiedRequests counts the requests this proxy rewrote, as the counter of the
	// serving proxy does.
	modifiedRequests *atomic.Int64
	httpCli          *http.Client
	target           *url.URL
	backend          *testBackend
	// logger is the logger of the handlers, and httplogger the request logger of the
	// routing table, built from it as the server builds it.
	logger     *slog.Logger
	httplogger *httplog.Logger
	// bodyLimit is the largest request body the JSON POST routes read.
	bodyLimit int64
}

func newTestProxy(t *testing.T, cfg Config, backend *testBackend) *testProxy {
	t.Helper()
	target, err := url.Parse(backend.server.URL)
	if err != nil {
		t.Fatalf("parse the fake backend URL: %v", err)
	}
	return newProxyFor(t, cfg, backend.server.Client(), target, backend)
}

// newJSONProxy is a testProxy whose backend answers every request with that JSON body.
func newJSONProxy(t *testing.T, cfg Config, status int, body string) *testProxy {
	t.Helper()
	return newTestProxy(t, cfg, newTestBackend(t, jsonResponder(status, body, nil)))
}

// newClientProxy builds a proxy over a chosen backend client and target, so a test can make
// the backend unreachable or unreadable without a server. Such a proxy has no backend server
// and records no request.
func newClientProxy(t *testing.T, cfg Config, client *http.Client, rawTarget string) *testProxy {
	t.Helper()
	target, err := url.Parse(rawTarget)
	if err != nil {
		t.Fatalf("parse the fake backend URL: %v", err)
	}
	return newProxyFor(t, cfg, client, target, nil)
}

// newProxyFor builds a proxy over a backend client and target, deriving the ordered virtual
// models once as the server does.
func newProxyFor(t *testing.T, cfg Config, client *http.Client, target *url.URL, backend *testBackend) *testProxy {
	t.Helper()
	virtualModels := virtualModelNames(cfg.VirtualModelPrefix, cfg.EnableExtendedModels)
	proxy := &testProxy{
		cfg:              cfg,
		profiles:         buildModelProfiles(cfg.VirtualModelPrefix, virtualModels),
		virtualModels:    virtualModels,
		modifiedRequests: new(atomic.Int64),
		httpCli:          client,
		target:           target,
		backend:          backend,
		logger:           testLogger(),
		bodyLimit:        maxRequestBodySize,
	}
	proxy.httplogger = newHTTPLogger(proxy.logger)
	return proxy
}

// logsTo points the handlers and the routing table of the proxy at logs, from level on, and
// returns the proxy.
func (p *testProxy) logsTo(logs io.Writer, level slog.Level) *testProxy {
	p.logger = slog.New(newLogHandler(logs, level))
	p.httplogger = newHTTPLogger(p.logger)
	return p
}

func (p *testProxy) chat() http.HandlerFunc {
	return chatCompletionsHandler(p.httpCli, p.target, p.cfg, p.profiles, p.logger, p.modifiedRequests, p.bodyLimit)
}

func (p *testProxy) responses() http.HandlerFunc {
	return responsesHandler(p.httpCli, p.target, p.cfg, p.profiles, p.logger, p.modifiedRequests, p.bodyLimit)
}

func (p *testProxy) completions() http.HandlerFunc {
	return legacyCompletionsHandler(p.httpCli, p.target, p.cfg, p.profiles, p.logger, p.modifiedRequests, p.bodyLimit)
}

func (p *testProxy) tokenize() http.HandlerFunc {
	return tokenizeHandler(p.httpCli, p.target, p.cfg, p.profiles, p.logger, p.modifiedRequests, p.bodyLimit)
}

func (p *testProxy) models() http.HandlerFunc {
	return modelsHandler(p.httpCli, p.target, p.cfg, p.profiles, p.virtualModels, p.logger)
}

// mux returns the proxy routing table exactly as the server installs it, behind the request
// logger the server installs.
func (p *testProxy) mux() *http.ServeMux {
	return newServeMux(p.httpCli, p.target, p.cfg, p.profiles, p.virtualModels, p.httplogger,
		p.logger, p.modifiedRequests)
}

// send runs one request through a handler and returns the recorder.
func (p *testProxy) send(t *testing.T, handler http.Handler, method, path string, body io.Reader,
	headers http.Header) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, body)
	for name, values := range headers {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	// The handlers expect the request ID the httplog middleware sets.
	req = req.WithContext(context.WithValue(req.Context(), httplog.ReqIDKey, uint64(1)))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// post sends a JSON request body to a handler.
func (p *testProxy) post(t *testing.T, handler http.Handler, path string, request map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	return p.postRaw(t, handler, path, marshalJSON(t, request))
}

// postRaw sends a raw request body to a handler.
func (p *testProxy) postRaw(t *testing.T, handler http.Handler, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return p.send(t, handler, http.MethodPost, path, strings.NewReader(body), nil)
}

func marshalJSON(t *testing.T, value any) string {
	t.Helper()
	payload, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal %v: %v", value, err)
	}
	return string(payload)
}

// marshalJSONNoTest marshals a value to JSON and panics on an unmarshalable value.
func marshalJSONNoTest(value any) string {
	payload, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(payload)
}

// sentBody returns the JSON object body of the last request the backend received.
func (p *testProxy) sentBody(t *testing.T) map[string]any {
	t.Helper()
	last := p.backend.last(t)
	var body map[string]any
	if err := json.Unmarshal(last.Body, &body); err != nil {
		t.Fatalf("the backend received a non-JSON body %q: %v", string(last.Body), err)
	}
	return body
}

// assertNoBackendRequest fails when the proxy forwarded anything to the backend.
func (p *testProxy) assertNoBackendRequest(t *testing.T) {
	t.Helper()
	if requests := p.backend.requests(); len(requests) != 0 {
		t.Fatalf("the proxy forwarded %d request(s), first body %q",
			len(requests), string(requests[0].Body))
	}
}

// assertBackendRequestCount fails when the backend did not receive exactly want requests.
func (p *testProxy) assertBackendRequestCount(t *testing.T, want int) {
	t.Helper()
	if got := len(p.backend.requests()); got != want {
		t.Fatalf("the backend received %d request(s), want %d", got, want)
	}
}

// chatTemplateKwargsOf returns the chat_template_kwargs object of a backend request body.
func chatTemplateKwargsOf(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	kwargs, isObject := body["chat_template_kwargs"].(map[string]any)
	if !isObject {
		t.Fatalf("chat_template_kwargs: want a JSON object, got %v", body["chat_template_kwargs"])
	}
	return kwargs
}

// decodeObject parses a JSON object body.
func decodeObject(t *testing.T, body string) map[string]any {
	t.Helper()
	var data map[string]any
	if err := json.Unmarshal([]byte(body), &data); err != nil {
		t.Fatalf("parse JSON object %q: %v", body, err)
	}
	return data
}

// assertNumber fails unless value is the JSON number want.
func assertNumber(t *testing.T, name string, value any, want float64) {
	t.Helper()
	number, isNumber := value.(float64)
	if !isNumber {
		t.Errorf("%s: want the JSON number %v, got %T %v", name, want, value, value)
		return
	}
	if number != want {
		t.Errorf("%s: want the JSON number %v, got %v", name, want, number)
	}
}

// assertAbsent fails when any of the members is present in the object.
func assertAbsent(t *testing.T, where string, object map[string]any, members ...string) {
	t.Helper()
	for _, member := range members {
		if value, present := object[member]; present {
			t.Errorf("%s: %s must be absent, got %v", where, member, value)
		}
	}
}

// sseEvents splits a relayed event stream into its events, each without its terminator.
func sseEvents(body string) []string {
	if body == "" {
		return nil
	}
	trimmed := strings.TrimSuffix(body, "\n\n")
	return strings.Split(trimmed, "\n\n")
}
