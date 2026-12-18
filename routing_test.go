package main

import (
	"net/http"
	"reflect"
	"strconv"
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

// TestUnknownModelRejected covers the rejected model names: the three completion routes
// accept only a virtual model, and /tokenize also rejects a non-string model while it
// accepts a missing or empty one.
func TestUnknownModelRejected(t *testing.T) {
	rejected := []struct {
		name  string
		model any
	}{
		{name: "JSON number", model: 41},
		{name: "JSON null", model: nil},
		{name: "JSON boolean", model: true},
		{name: "JSON array", model: []any{testPrefix}},
		{name: "JSON object", model: map[string]any{"id": testPrefix}},
		{name: "unknown string", model: "some-other-model"},
		{name: "empty string", model: ""},
		{name: "removed auto model", model: testPrefix + "-auto"},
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
	for _, tt := range []struct {
		name string
		body map[string]any
	}{
		{name: "JSON number", body: map[string]any{"model": 41, "messages": []any{}}},
		{name: "JSON null", body: map[string]any{"model": nil, "messages": []any{}}},
		{name: "JSON boolean", body: map[string]any{"model": false, "messages": []any{}}},
		{name: "JSON array", body: map[string]any{"model": []any{testPrefix}, "messages": []any{}}},
		{name: "unknown string", body: map[string]any{"model": "some-other-model", "messages": []any{}}},
		{name: "removed auto model", body: map[string]any{"model": testPrefix + "-auto", "messages": []any{}}},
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

	routes := []struct {
		name    string
		path    string
		handler func(*testProxy) http.Handler
	}{
		{name: "chat completions", path: "/v1/chat/completions", handler: func(p *testProxy) http.Handler { return p.chat() }},
		{name: "responses", path: "/v1/responses", handler: func(p *testProxy) http.Handler { return p.responses() }},
		{name: "completions", path: "/v1/completions", handler: func(p *testProxy) http.Handler { return p.completions() }},
		{name: "tokenize", path: "/tokenize", handler: func(p *testProxy) http.Handler { return p.tokenize() }},
	}

	for _, route := range routes {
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
	routes := []struct {
		name    string
		path    string
		handler func(*testProxy) http.Handler
		body    func(model string) map[string]any
	}{
		{
			name:    "chat completions",
			path:    "/v1/chat/completions",
			handler: func(p *testProxy) http.Handler { return p.chat() },
			body:    func(model string) map[string]any { return map[string]any{"model": model, "messages": []any{}} },
		},
		{
			name:    "responses",
			path:    "/v1/responses",
			handler: func(p *testProxy) http.Handler { return p.responses() },
			body:    func(model string) map[string]any { return map[string]any{"model": model, "input": "hello"} },
		},
		{
			name:    "tokenize messages form",
			path:    "/tokenize",
			handler: func(p *testProxy) http.Handler { return p.tokenize() },
			body:    func(model string) map[string]any { return map[string]any{"model": model, "messages": []any{}} },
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

	for _, route := range routes {
		for _, model := range virtualModelNames(testPrefix, true) {
			for _, tt := range notObjects {
				t.Run(route.name+"/"+model+"/"+tt.name, func(t *testing.T) {
					proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
					request := route.body(model)
					request["chat_template_kwargs"] = tt.value
					rec := proxy.post(t, route.handler(proxy), route.path, request)
					if rec.Code != http.StatusBadRequest {
						t.Errorf("status: want 400, got %d (body %s)", rec.Code, rec.Body.String())
					}
					proxy.assertNoBackendRequest(t)
				})
			}
			t.Run(route.name+"/"+model+"/JSON null is accepted", func(t *testing.T) {
				proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
				request := route.body(model)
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
			for _, route := range []struct {
				name    string
				path    string
				handler func(*testProxy) http.Handler
				body    func(model string) map[string]any
			}{
				{
					name:    "chat completions",
					path:    "/v1/chat/completions",
					handler: func(p *testProxy) http.Handler { return p.chat() },
					body: func(model string) map[string]any {
						return map[string]any{"model": model, "messages": []any{}}
					},
				},
				{
					name:    "responses",
					path:    "/v1/responses",
					handler: func(p *testProxy) http.Handler { return p.responses() },
					body: func(model string) map[string]any {
						return map[string]any{"model": model, "input": "hello"}
					},
				},
			} {
				t.Run(route.name+"/"+model+"/client values/enforce="+strconv.FormatBool(enforce), func(t *testing.T) {
					cfg := testConfig()
					cfg.EnforceSamplingParams = enforce
					proxy := newJSONProxy(t, cfg, http.StatusOK, `{"id":"1"}`)
					request := route.body(model)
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
					for _, member := range []string{"top_k", "min_p", "presence_penalty", "repetition_penalty", "frequency_penalty"} {
						if value, present := body[member]; present {
							t.Errorf("%s: no other sampling member may be added, got %v", member, value)
						}
					}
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
