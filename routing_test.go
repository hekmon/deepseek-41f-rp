package main

import (
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// modelRoute is one of the three completion routes, in the shape the model swap tests need:
// its name, the path it is served at, the handler a test proxy builds for it and the request
// body carrying a given model.
type modelRoute struct {
	name    string
	path    string
	handler func(*testProxy) http.Handler
	body    func(model any) map[string]any
}

var modelRoutes = []modelRoute{
	{
		name:    "chat completions",
		path:    "/v1/chat/completions",
		handler: func(p *testProxy) http.Handler { return p.chat() },
		body: func(model any) map[string]any {
			return map[string]any{"model": model, "messages": []any{}}
		},
	},
	{
		name:    "responses",
		path:    "/v1/responses",
		handler: func(p *testProxy) http.Handler { return p.responses() },
		body: func(model any) map[string]any {
			return map[string]any{"model": model, "input": "hello"}
		},
	},
	{
		name:    "completions",
		path:    "/v1/completions",
		handler: func(p *testProxy) http.Handler { return p.completions() },
		body: func(model any) map[string]any {
			return map[string]any{"model": model, "prompt": "hello"}
		},
	},
}

// chatEffort returns the chat_template_kwargs.reasoning_effort the proxy writes for a
// virtual model.
func chatEffort(t *testing.T, model string) any {
	t.Helper()
	switch model {
	case testPrefix:
		return float64(50)
	case testPrefix + "-instruct":
		return "none"
	}
	for _, level := range testLadder {
		if model == testPrefix+"-thinking-"+level.Label {
			return level.Value
		}
	}
	t.Fatalf("no effort known for model %q", model)
	return nil
}

// responsesEffort returns the reasoning.effort the proxy writes for a virtual model.
func responsesEffort(t *testing.T, model string) string {
	t.Helper()
	value := chatEffort(t, model)
	if number, isNumber := value.(float64); isNumber {
		return strconv.FormatFloat(number, 'f', -1, 64)
	}
	return value.(string)
}

// TestUnknownModelRejected covers the model members the proxy refuses with HTTP 400 and no
// backend request: a model that is missing, empty or not a JSON string, and the served model
// name itself, which the proxy will not serve under a name it cannot tell from a backend
// model. Another backend model name is not one of them: it is forwarded unchanged, and
// TestModelRoutingClassification covers that.
func TestUnknownModelRejected(t *testing.T) {
	// The model members the three completion routes refuse: every one of them, on every route.
	rejected := []struct {
		name  string
		model any
	}{
		{name: "JSON number", model: 41},
		{name: "JSON null", model: nil},
		{name: "JSON boolean", model: true},
		{name: "JSON array", model: []any{testPrefix}},
		{name: "JSON object", model: map[string]any{"id": testPrefix}},
		{name: "empty string", model: ""},
		{name: "the served model name", model: testServedModel},
	}

	for _, route := range modelRoutes {
		t.Run(route.name+"/model absent", func(t *testing.T) {
			proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
			request := route.body("placeholder")
			delete(request, "model")
			rec := proxy.post(t, route.handler(proxy), route.path, request)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status: want 400, got %d (body %s)", rec.Code, rec.Body.String())
			}
			proxy.assertNoBackendRequest(t)
		})
		for _, tt := range rejected {
			t.Run(route.name+"/"+tt.name, func(t *testing.T) {
				proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
				rec := proxy.post(t, route.handler(proxy), route.path, route.body(tt.model))
				if rec.Code != http.StatusBadRequest {
					t.Errorf("status: want 400, got %d (body %s)", rec.Code, rec.Body.String())
				}
				proxy.assertNoBackendRequest(t)
			})
		}
	}

	t.Run("tokenize/model absent is accepted", func(t *testing.T) {
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"count":1}`)
		rec := proxy.post(t, proxy.tokenize(), "/tokenize", map[string]any{"prompt": "hello"})
		if rec.Code != http.StatusOK {
			t.Errorf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		if got := proxy.sentBody(t)["model"]; got != testServedModel {
			t.Errorf("model: want %q, got %v", testServedModel, got)
		}
	})
	t.Run("tokenize/empty model string is accepted", func(t *testing.T) {
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"count":1}`)
		rec := proxy.post(t, proxy.tokenize(), "/tokenize", map[string]any{"model": "", "prompt": "hello"})
		if rec.Code != http.StatusOK {
			t.Errorf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		if got := proxy.sentBody(t)["model"]; got != testServedModel {
			t.Errorf("model: want %q, got %v", testServedModel, got)
		}
	})
	// The model members /tokenize refuses: it fills the served model in for an absent or
	// empty one, so what it refuses is a member that is present and is not a usable model
	// name.
	for _, tt := range []struct {
		name string
		body map[string]any
	}{
		{name: "JSON number", body: map[string]any{"model": 41, "messages": []any{}}},
		{name: "JSON null", body: map[string]any{"model": nil, "messages": []any{}}},
		{name: "JSON boolean", body: map[string]any{"model": false, "messages": []any{}}},
		{name: "JSON array", body: map[string]any{"model": []any{testPrefix}, "messages": []any{}}},
		{name: "JSON object", body: map[string]any{"model": map[string]any{"id": testPrefix}, "messages": []any{}}},
		{name: "the served model name", body: map[string]any{"model": testServedModel, "messages": []any{}}},
	} {
		t.Run("tokenize/"+tt.name, func(t *testing.T) {
			proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"count":1}`)
			rec := proxy.post(t, proxy.tokenize(), "/tokenize", tt.body)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status: want 400, got %d (body %s)", rec.Code, rec.Body.String())
			}
			proxy.assertNoBackendRequest(t)
		})
	}
}

// routeRequestBodies returns, for each of the four JSON POST routes, the body it carries a
// model member in. A route the table leaves out fails the test that asks for it, so that a
// renamed or new route cannot drop out of a test unnoticed.
func routeRequestBody(t *testing.T, routeName string) map[string]any {
	t.Helper()
	bodies := map[string]func() map[string]any{
		"chat completions": func() map[string]any { return map[string]any{"messages": []any{}} },
		"responses":        func() map[string]any { return map[string]any{"input": "hello"} },
		"completions":      func() map[string]any { return map[string]any{"prompt": "hello"} },
		"tokenize":         func() map[string]any { return map[string]any{"prompt": "hello"} },
	}
	body, covered := bodies[routeName]
	if !covered {
		t.Fatalf("the route %q has no request body of its own here", routeName)
	}
	return body()
}

// TestModelRoutingClassification covers how the proxy classifies the model of a request on the
// four fixed JSON POST routes. A defined virtual model name is the proxy's own, and it serves
// it itself even when the same string is also the served model name; the served model name
// itself is refused, so that the DeepSeek handling is reached through a name the proxy
// recognizes and not through the backend's own; any other non-empty name is forwarded to the
// backend unchanged, which decides what it is; and a model member that is missing, empty or not
// a JSON string is refused, except on /tokenize, where an absent or empty one names the served
// model.
func TestModelRoutingClassification(t *testing.T) {
	// What the proxy does with a request, and what the test checks of it.
	const (
		// served: the proxy serves the request itself, and the backend receives the served
		// model name.
		served = "served"
		// refused: the proxy answers HTTP 400 and sends nothing.
		refused = "refused"
		// forwarded: the backend receives the body bytes the client sent.
		forwarded = "forwarded"
	)
	cases := []struct {
		name string
		// model is the model member the body carries, and present is false for the case
		// whose body carries none.
		model   any
		present bool
		// completion is what the three completion routes do with this model member, and
		// tokenize what /tokenize does with it.
		completion string
		tokenize   string
	}{
		{name: "a virtual model name", model: testPrefix, present: true,
			completion: served, tokenize: served},
		{name: "another model name", model: "Qwen/Qwen3-8B", present: true,
			completion: forwarded, tokenize: forwarded},
		{name: "the served model name", model: testServedModel, present: true,
			completion: refused, tokenize: refused},
		{name: "no model member", completion: refused, tokenize: served},
		{name: "an empty model string", model: "", present: true,
			completion: refused, tokenize: served},
		{name: "a JSON number", model: 41, present: true, completion: refused, tokenize: refused},
		{name: "a JSON null", model: nil, present: true, completion: refused, tokenize: refused},
		{name: "a JSON boolean", model: true, present: true, completion: refused, tokenize: refused},
		{name: "a JSON array", model: []any{testPrefix}, present: true,
			completion: refused, tokenize: refused},
		{name: "a JSON object", model: map[string]any{"id": testPrefix}, present: true,
			completion: refused, tokenize: refused},
	}
	for _, route := range jsonRoutes() {
		for _, tt := range cases {
			want := tt.completion
			if route.name == "tokenize" {
				want = tt.tokenize
			}
			t.Run(route.name+"/"+tt.name, func(t *testing.T) {
				proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
				body := routeRequestBody(t, route.name)
				if tt.present {
					body["model"] = tt.model
				}
				sent := marshalJSON(t, body)
				rec := proxy.postRaw(t, route.handler(proxy), route.path, sent)
				switch want {
				case served:
					if rec.Code != http.StatusOK {
						t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
					}
					proxy.assertBackendRequestCount(t, 1)
					if got := proxy.sentBody(t)["model"]; got != testServedModel {
						t.Errorf("model: want the served model %q the proxy forwards as, got %v",
							testServedModel, got)
					}
				case refused:
					if rec.Code != http.StatusBadRequest {
						t.Errorf("status: want 400, got %d (body %s)", rec.Code, rec.Body.String())
					}
					proxy.assertNoBackendRequest(t)
				case forwarded:
					if rec.Code != http.StatusOK {
						t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
					}
					proxy.assertBackendRequestCount(t, 1)
					if got := string(proxy.backend.last(t).Body); got != sent {
						t.Errorf("backend body: want the request unchanged %q, got %q", sent, got)
					}
				}
			})
		}
	}

	// A deployment whose virtual model prefix is the served model name itself names one
	// string both ways: the virtual model wins, and the proxy serves the request itself
	// instead of refusing the name it finds in its own registry.
	t.Run("a virtual model name equal to the served model name", func(t *testing.T) {
		cfg := testConfig()
		cfg.VirtualModelPrefix = testServedModel
		for _, route := range jsonRoutes() {
			t.Run(route.name, func(t *testing.T) {
				proxy := newJSONProxy(t, cfg, http.StatusOK, `{"id":"1"}`)
				body := routeRequestBody(t, route.name)
				body["model"] = testServedModel
				rec := proxy.postRaw(t, route.handler(proxy), route.path, marshalJSON(t, body))
				if rec.Code != http.StatusOK {
					t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				// A request the proxy served itself is one it rewrote, which it counts; a
				// request forwarded unchanged is counted nowhere.
				if got := proxy.modifiedRequests.Load(); got != 1 {
					t.Errorf("modified requests: want the request served and counted, got %d", got)
				}
				proxy.assertBackendRequestCount(t, 1)
			})
		}

		// The base model's transforms show the request was served by the proxy: the effort
		// member and the sampling defaults are written, where a forwarded request would have
		// carried its own members as they came.
		t.Run("the base model transforms are applied", func(t *testing.T) {
			proxy := newJSONProxy(t, cfg, http.StatusOK, `{"id":"1"}`)
			rec := proxy.post(t, proxy.chat(), "/v1/chat/completions", map[string]any{
				"model":    testServedModel,
				"messages": []any{},
			})
			if rec.Code != http.StatusOK {
				t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
			}
			body := proxy.sentBody(t)
			assertNumber(t, "chat_template_kwargs.reasoning_effort",
				chatTemplateKwargsOf(t, body)["reasoning_effort"], float64(50))
			assertNumber(t, "temperature", body["temperature"], 1.0)
		})
	})

	// A body carrying the model member twice is read last-wins, as any JSON decoder reads a
	// duplicated member: the last one is the model the proxy classifies.
	t.Run("a duplicated model member is read last-wins", func(t *testing.T) {
		for _, route := range jsonRoutes() {
			t.Run(route.name, func(t *testing.T) {
				// The route's own members, without a model of their own.
				members := marshalJSON(t, routeRequestBody(t, route.name))
				members = strings.TrimSuffix(strings.TrimPrefix(members, "{"), "}")
				t.Run("virtual model last", func(t *testing.T) {
					proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
					sent := `{"model":"Qwen/Qwen3-8B",` + members + `,"model":"` + testPrefix + `"}`
					rec := proxy.postRaw(t, route.handler(proxy), route.path, sent)
					if rec.Code != http.StatusOK {
						t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
					}
					if got := proxy.sentBody(t)["model"]; got != testServedModel {
						t.Errorf("model: want the served model %q, got %v", testServedModel, got)
					}
				})
				t.Run("another model last", func(t *testing.T) {
					proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
					sent := `{"model":"` + testPrefix + `",` + members + `,"model":"Qwen/Qwen3-8B"}`
					rec := proxy.postRaw(t, route.handler(proxy), route.path, sent)
					if rec.Code != http.StatusOK {
						t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
					}
					if got := string(proxy.backend.last(t).Body); got != sent {
						t.Errorf("backend body: want the request unchanged %q, got %q", sent, got)
					}
				})
			})
		}
	})

	// Without the extended gate a preset name is not a virtual model name: the backend
	// decides what that string is.
	t.Run("a preset name without the extended gate is another model name", func(t *testing.T) {
		cfg := testConfig()
		cfg.EnableExtendedModels = false
		for _, route := range jsonRoutes() {
			t.Run(route.name, func(t *testing.T) {
				proxy := newJSONProxy(t, cfg, http.StatusOK, `{"id":"1"}`)
				body := routeRequestBody(t, route.name)
				body["model"] = testPrefix + "-thinking-low"
				sent := marshalJSON(t, body)
				rec := proxy.postRaw(t, route.handler(proxy), route.path, sent)
				if rec.Code != http.StatusOK {
					t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				if got := string(proxy.backend.last(t).Body); got != sent {
					t.Errorf("backend body: want the request unchanged %q, got %q", sent, got)
				}
			})
		}
	})
}

// TestUnclassifiedRequestIsNotVirtual covers the zero value of the scope the proxy reads from a
// request body and the zero value of a request carrying it: the virtual-model scope, the one the
// proxy serves itself out of its own registry, is not either of them, so a request the proxy has
// not classified cannot reach the virtual path.
func TestUnclassifiedRequestIsNotVirtual(t *testing.T) {
	if scope := modelScope(0); scope == scopeVirtual {
		t.Errorf("the zero modelScope: want anything but the virtual-model scope, got %v", scope)
	}
	var request modelRequest
	if request.scope == scopeVirtual {
		t.Errorf("the scope of a zero modelRequest: want anything but the virtual-model scope, got %v",
			request.scope)
	}
}

// anotherModelPayload returns the raw request body of the route named route, naming a model the
// proxy does not serve. It carries the members the proxy would reject, rewrite or strip on a
// virtual model — a reasoning effort and two thinking switches it would remove, a
// chat_template_kwargs and a reasoning it would refuse, sampling values it would override, a
// conversation whose reasoning it would mirror and a max_tokens it would keep — in a spelling of
// the JSON the proxy's own marshal of the parsed request would not reproduce byte for byte.
func anotherModelPayload(t *testing.T, routeName string) string {
	t.Helper()
	members := map[string]string{
		"chat completions": `"messages":[{"role":"user","content":"hello"},` +
			`{"role":"assistant","content":"hi","reasoning_content":"because"}]`,
		"responses":   `"input":"hello"`,
		"completions": `"prompt":"hello"`,
		"tokenize": `"messages":[{"role":"user","content":"hello"},` +
			`{"role":"assistant","content":"hi","reasoning_content":"because"}]`,
	}
	routeMember, covered := members[routeName]
	if !covered {
		t.Fatalf("the route %q has no request body of its own here", routeName)
	}
	return `{"model": "Qwen/Qwen3-8B", "reasoning_effort":"bogus", "enable_thinking":true,` +
		` "thinking":true, "chat_template_kwargs":"not-an-object", "reasoning":"not-an-object",` +
		` "temperature":0.3, "top_p":0.1, "max_tokens": 16, "stream":false, "user":"u-1",` +
		` "metadata":{"tags":["a",2,true]}, ` + routeMember + `}`
}

// TestNonVirtualModelPassthrough covers the request of a model the proxy does not serve, on all
// four fixed JSON POST routes: the backend receives the very bytes the client sent, with the
// envelope of the route — the target's Host, the hop-by-hop headers removed and an identity
// encoding asked for — and nothing is swapped, written, mirrored or refused.
func TestNonVirtualModelPassthrough(t *testing.T) {
	for _, route := range jsonRoutes() {
		t.Run(route.name, func(t *testing.T) {
			proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
			payload := anotherModelPayload(t, route.name)
			headers := http.Header{
				"Accept-Encoding": []string{"gzip"},
				"Connection":      []string{"X-Hop"},
				"X-Hop":           []string{"dropped"},
				"X-Keep":          []string{"kept"},
			}
			rec := proxy.send(t, route.handler(proxy), http.MethodPost, route.path,
				strings.NewReader(payload), headers)
			if rec.Code != http.StatusOK {
				t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
			}
			proxy.assertBackendRequestCount(t, 1)
			received := proxy.backend.last(t)
			if got := string(received.Body); got != payload {
				t.Errorf("backend body:\nwant %q\ngot  %q", payload, got)
			}
			if want := proxy.target.Host; received.Host != want {
				t.Errorf("Host: want the target host %q, got %q", want, received.Host)
			}
			if got := received.Header.Get("Accept-Encoding"); got != "identity" {
				t.Errorf("Accept-Encoding: want identity, got %q", got)
			}
			if got := received.Header.Get("X-Hop"); got != "" {
				t.Errorf("X-Hop: want the Connection-nominated header removed, got %q", got)
			}
			if got := received.Header.Get("X-Keep"); got != "kept" {
				t.Errorf("X-Keep: want the client header kept, got %q", got)
			}
		})
	}

	// A forwarded request is asked of the backend at the route's own literal path, joined to
	// the target base path the proxy serves with, as any other request of the route is: what
	// the model it names costs the path nothing.
	t.Run("the backend path of a forwarded request", func(t *testing.T) {
		for _, base := range targetBasePaths() {
			for _, route := range jsonRoutes() {
				t.Run(base.raw+"/"+route.name, func(t *testing.T) {
					backend := newTestBackend(t, jsonResponder(http.StatusOK, `{"id":"1"}`, nil))
					proxy := newTestProxy(t, testConfig(), backend)
					target, err := url.Parse(backend.server.URL + base.raw)
					if err != nil {
						t.Fatalf("parse the fake backend URL: %v", err)
					}
					proxy.target = target
					rec := proxy.send(t, route.handler(proxy), http.MethodPost, route.path,
						strings.NewReader(anotherModelPayload(t, route.name)), nil)
					if rec.Code != http.StatusOK {
						t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
					}
					assertBackendPath(t, backend.last(t), base.cleaned+route.path)
				})
			}
		}
	})

	// The request limit of the proxy is the size of the body it reads, whatever model the
	// body names: a forwarded request whose body is over the 100 MiB cap is refused with 413
	// and reaches no backend. The body is the route's own, padded to over the cap so that the
	// size alone decides, and the transport counts the bytes it is handed rather than a test
	// moving 100 MiB over a loopback socket.
	t.Run("a forwarded request over the request limit", func(t *testing.T) {
		if limit := defaultBodyLimits().request; limit != maxRequestBodySize {
			t.Fatalf("the request limit: want %d bytes, got %d bytes", maxRequestBodySize, limit)
		}
		for _, route := range jsonRoutes() {
			t.Run(route.name, func(t *testing.T) {
				transport := &countingTransport{}
				proxy := newClientProxy(t, testConfig(), &http.Client{Transport: transport}, "http://backend.test")
				body := io.MultiReader(
					strings.NewReader(anotherModelPayload(t, route.name)),
					&repeatingReader{remaining: maxRequestBodySize, fill: ' '},
				)
				rec := proxy.send(t, route.handler(proxy), http.MethodPost, route.path, body, nil)
				if rec.Code != http.StatusRequestEntityTooLarge {
					t.Errorf("status: want 413, got %d (body %s)", rec.Code, rec.Body.String())
				}
				if got := transport.counted(); got != 0 {
					t.Errorf("the backend would receive %d body bytes, want none", got)
				}
			})
		}
	})

	// The transport failure statuses of the route are those of any other request it forwards.
	t.Run("a refused connection answers 502", func(t *testing.T) {
		for _, route := range jsonRoutes() {
			t.Run(route.name, func(t *testing.T) {
				proxy := newClientProxy(t, testConfig(), &http.Client{}, refusedTarget(t))
				rec := proxy.postRaw(t, route.handler(proxy), route.path,
					anotherModelPayload(t, route.name))
				if rec.Code != http.StatusBadGateway {
					t.Errorf("status: want 502, got %d (body %s)", rec.Code, rec.Body.String())
				}
			})
		}
	})
}

// TestMalformedBodyRejected covers the rejected request bodies: anything that is not a
// single JSON object, on all four JSON POST routes, including the JSON value null.
func TestMalformedBodyRejected(t *testing.T) {
	bodies := []struct {
		name string
		body string
	}{
		{name: "JSON null", body: "null"},
		{name: "JSON array", body: "[1,2,3]"},
		{name: "JSON string", body: `"a string"`},
		{name: "JSON number", body: "42"},
		{name: "JSON boolean", body: "true"},
		{name: "empty body", body: ""},
		{name: "not JSON", body: "not json"},
		{name: "truncated object", body: `{"model":"deepseek41f"`},
		{name: "trailing data", body: `{"model":"deepseek41f"} trailing`},
	}

	for _, route := range jsonRoutes() {
		for _, tt := range bodies {
			t.Run(route.name+"/"+tt.name, func(t *testing.T) {
				proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
				rec := proxy.postRaw(t, route.handler(proxy), route.path, tt.body)
				if rec.Code != http.StatusBadRequest {
					t.Errorf("status: want 400, got %d (body %s)", rec.Code, rec.Body.String())
				}
				proxy.assertNoBackendRequest(t)
			})
		}
	}
}

// TestModelSwapToServed covers the model swap: every accepted request reaches the backend
// with the served model name, and no other member changes.
func TestModelSwapToServed(t *testing.T) {
	withModel := func(request map[string]any, model any) map[string]any {
		want := make(map[string]any, len(request)+1)
		for name, value := range request {
			want[name] = value
		}
		want["model"] = model
		return want
	}
	chatBody := func() map[string]any {
		return map[string]any{
			"model":                testPrefix,
			"messages":             []any{map[string]any{"role": "user", "content": "hello"}},
			"max_tokens":           float64(16),
			"temperature":          1.0,
			"top_p":                1.0,
			"chat_template_kwargs": map[string]any{"reasoning_effort": float64(50)},
			"user":                 "u-1",
			"metadata":             map[string]any{"tags": []any{"a", float64(2), map[string]any{"b": true}}},
		}
	}

	t.Run("chat completions", func(t *testing.T) {
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
		request := chatBody()
		rec := proxy.post(t, proxy.chat(), "/v1/chat/completions", request)
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		if got, want := proxy.sentBody(t), withModel(request, testServedModel); !reflect.DeepEqual(got, want) {
			t.Errorf("backend request: want %v, got %v", want, got)
		}
	})
	t.Run("chat completions, every virtual model", func(t *testing.T) {
		for _, model := range virtualModelNames(testPrefix, true) {
			t.Run(model, func(t *testing.T) {
				proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
				request := map[string]any{
					"model":                model,
					"messages":             []any{map[string]any{"role": "user", "content": "hello"}},
					"temperature":          1.0,
					"top_p":                1.0,
					"chat_template_kwargs": map[string]any{"reasoning_effort": chatEffort(t, model)},
				}
				rec := proxy.post(t, proxy.chat(), "/v1/chat/completions", request)
				if rec.Code != http.StatusOK {
					t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				if got, want := proxy.sentBody(t), withModel(request, testServedModel); !reflect.DeepEqual(got, want) {
					t.Errorf("backend request: want %v, got %v", want, got)
				}
			})
		}
	})
	t.Run("tokenize messages form", func(t *testing.T) {
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"count":1}`)
		request := chatBody()
		rec := proxy.post(t, proxy.tokenize(), "/tokenize", request)
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		if got, want := proxy.sentBody(t), withModel(request, testServedModel); !reflect.DeepEqual(got, want) {
			t.Errorf("backend request: want %v, got %v", want, got)
		}
	})
	t.Run("tokenize without a model", func(t *testing.T) {
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"count":1}`)
		request := map[string]any{"prompt": "hello", "add_special_tokens": false}
		rec := proxy.post(t, proxy.tokenize(), "/tokenize", request)
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		if got, want := proxy.sentBody(t), withModel(request, testServedModel); !reflect.DeepEqual(got, want) {
			t.Errorf("backend request: want %v, got %v", want, got)
		}
	})
	t.Run("tokenize with an empty model", func(t *testing.T) {
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"count":1}`)
		request := map[string]any{"model": "", "prompt": "hello"}
		rec := proxy.post(t, proxy.tokenize(), "/tokenize", request)
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		if got, want := proxy.sentBody(t), withModel(request, testServedModel); !reflect.DeepEqual(got, want) {
			t.Errorf("backend request: want %v, got %v", want, got)
		}
	})
	t.Run("responses", func(t *testing.T) {
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
		request := map[string]any{
			"model":             testPrefix,
			"input":             "hello",
			"max_output_tokens": float64(16),
			"temperature":       1.0,
			"top_p":             1.0,
			"reasoning":         map[string]any{"effort": "50", "summary": "auto"},
			"user":              "u-1",
			"metadata":          map[string]any{"tags": []any{"a", float64(2)}},
		}
		rec := proxy.post(t, proxy.responses(), "/v1/responses", request)
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		if got, want := proxy.sentBody(t), withModel(request, testServedModel); !reflect.DeepEqual(got, want) {
			t.Errorf("backend request: want %v, got %v", want, got)
		}
	})
	t.Run("completions", func(t *testing.T) {
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
		request := map[string]any{
			"model":       testPrefix + "-thinking-xhigh",
			"prompt":      "once upon a time",
			"max_tokens":  float64(16),
			"temperature": 0.3,
			"stream":      false,
			"user":        "u-1",
		}
		rec := proxy.post(t, proxy.completions(), "/v1/completions", request)
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		if got, want := proxy.sentBody(t), withModel(request, testServedModel); !reflect.DeepEqual(got, want) {
			t.Errorf("backend request: want %v, got %v", want, got)
		}
	})
}

// TestChatTemplateKwargsNotObject covers the rejected chat_template_kwargs: anything that
// is neither a JSON object nor JSON null is refused, and null is accepted.
func TestChatTemplateKwargsNotObject(t *testing.T) {
	// The request body this test sends each covered route of the fixed routes, and the
	// subtest name it reports it under: the tokenize route runs on its messages form. A
	// route left out of the table below must say so, so that a renamed or new route cannot
	// drop out of the test unnoticed.
	notCovered := map[string]string{"completions": "carries no chat template"}
	covered := map[string]struct {
		name string
		body func(model string) map[string]any
	}{
		"chat completions": {
			name: "chat completions",
			body: func(model string) map[string]any { return map[string]any{"model": model, "messages": []any{}} },
		},
		"responses": {
			name: "responses",
			body: func(model string) map[string]any { return map[string]any{"model": model, "input": "hello"} },
		},
		"tokenize": {
			name: "tokenize messages form",
			body: func(model string) map[string]any { return map[string]any{"model": model, "messages": []any{}} },
		},
	}
	notObjects := []struct {
		name  string
		value any
	}{
		{name: "JSON string", value: "not-a-map"},
		{name: "JSON number", value: 5},
		{name: "JSON array", value: []any{"enable_thinking"}},
		{name: "JSON boolean", value: true},
	}

	for _, route := range jsonRoutes() {
		routeCase, isCovered := covered[route.name]
		if !isCovered {
			if _, known := notCovered[route.name]; known {
				continue
			}
			t.Fatalf("route %q of the fixed routes is neither covered nor listed as not covered", route.name)
		}
		for _, model := range virtualModelNames(testPrefix, true) {
			for _, tt := range notObjects {
				t.Run(routeCase.name+"/"+model+"/"+tt.name, func(t *testing.T) {
					proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
					request := routeCase.body(model)
					request["chat_template_kwargs"] = tt.value
					rec := proxy.post(t, route.handler(proxy), route.path, request)
					if rec.Code != http.StatusBadRequest {
						t.Errorf("status: want 400, got %d (body %s)", rec.Code, rec.Body.String())
					}
					proxy.assertNoBackendRequest(t)
				})
			}
			t.Run(routeCase.name+"/"+model+"/JSON null is accepted", func(t *testing.T) {
				proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
				request := routeCase.body(model)
				request["chat_template_kwargs"] = nil
				rec := proxy.post(t, route.handler(proxy), route.path, request)
				if rec.Code != http.StatusOK {
					t.Errorf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
			})
		}
	}
}

// TestSamplingPolicy covers the sampling defaults: temperature and top_p are filled when
// the client omitted them and always set when the enforcement is on, and no other sampling
// member is added.
func TestSamplingPolicy(t *testing.T) {
	// The request body this test sends each covered route of the fixed routes, carrying the
	// client's own temperature and top_p. A route left out of the table below must say so, so
	// that a renamed or new route cannot drop out of the test unnoticed.
	notCovered := map[string]string{
		"completions": "takes no sampling default",
		"tokenize":    "fills no sampling default",
	}
	clientBodies := map[string]func(model string) map[string]any{
		"chat completions": func(model string) map[string]any {
			return map[string]any{"model": model, "messages": []any{}}
		},
		"responses": func(model string) map[string]any {
			return map[string]any{"model": model, "input": "hello"}
		},
	}

	for _, enforce := range []bool{false, true} {
		for _, model := range virtualModelNames(testPrefix, true) {
			t.Run("chat completions/"+model+"/enforce="+strconv.FormatBool(enforce), func(t *testing.T) {
				cfg := testConfig()
				cfg.EnforceSamplingParams = enforce
				proxy := newJSONProxy(t, cfg, http.StatusOK, `{"id":"1"}`)
				request := map[string]any{"model": model, "messages": []any{}}
				want := map[string]any{
					"model":                testServedModel,
					"messages":             []any{},
					"temperature":          1.0,
					"top_p":                1.0,
					"chat_template_kwargs": map[string]any{"reasoning_effort": chatEffort(t, model)},
				}
				rec := proxy.post(t, proxy.chat(), "/v1/chat/completions", request)
				if rec.Code != http.StatusOK {
					t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				if got := proxy.sentBody(t); !reflect.DeepEqual(got, want) {
					t.Errorf("backend request: want %v, got %v", want, got)
				}
			})
			t.Run("responses/"+model+"/enforce="+strconv.FormatBool(enforce), func(t *testing.T) {
				cfg := testConfig()
				cfg.EnforceSamplingParams = enforce
				proxy := newJSONProxy(t, cfg, http.StatusOK, `{"id":"1"}`)
				request := map[string]any{"model": model, "input": "hello"}
				want := map[string]any{
					"model":       testServedModel,
					"input":       "hello",
					"temperature": 1.0,
					"top_p":       1.0,
					"reasoning":   map[string]any{"effort": responsesEffort(t, model)},
				}
				rec := proxy.post(t, proxy.responses(), "/v1/responses", request)
				if rec.Code != http.StatusOK {
					t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				if got := proxy.sentBody(t); !reflect.DeepEqual(got, want) {
					t.Errorf("backend request: want %v, got %v", want, got)
				}
			})
			for _, route := range jsonRoutes() {
				routeBody, isCovered := clientBodies[route.name]
				if !isCovered {
					if _, known := notCovered[route.name]; known {
						continue
					}
					t.Fatalf("route %q of the fixed routes is neither covered nor listed as not covered", route.name)
				}
				t.Run(route.name+"/"+model+"/client values/enforce="+strconv.FormatBool(enforce), func(t *testing.T) {
					cfg := testConfig()
					cfg.EnforceSamplingParams = enforce
					proxy := newJSONProxy(t, cfg, http.StatusOK, `{"id":"1"}`)
					request := routeBody(model)
					request["temperature"] = 0.3
					request["top_p"] = 0.1
					wantTemperature := 0.3
					wantTopP := 0.1
					if enforce {
						wantTemperature = 1.0
						wantTopP = 1.0
					}
					rec := proxy.post(t, route.handler(proxy), route.path, request)
					if rec.Code != http.StatusOK {
						t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
					}
					body := proxy.sentBody(t)
					assertNumber(t, "temperature", body["temperature"], wantTemperature)
					assertNumber(t, "top_p", body["top_p"], wantTopP)
					assertAbsent(t, "backend request", body,
						"top_k", "min_p", "presence_penalty", "repetition_penalty", "frequency_penalty")
				})
			}
		}
	}

	t.Run("other sampling members are left alone", func(t *testing.T) {
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
		rec := proxy.post(t, proxy.chat(), "/v1/chat/completions", map[string]any{
			"model":      testPrefix,
			"messages":   []any{},
			"top_k":      float64(20),
			"min_p":      0.05,
			"max_tokens": float64(8),
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		body := proxy.sentBody(t)
		assertNumber(t, "top_k", body["top_k"], 20)
		assertNumber(t, "min_p", body["min_p"], 0.05)
		assertNumber(t, "max_tokens", body["max_tokens"], 8)
		assertNumber(t, "temperature", body["temperature"], 1.0)
		assertNumber(t, "top_p", body["top_p"], 1.0)
	})
}
