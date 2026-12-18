package main

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// effortRoute is one of the two routes that resolve a reasoning effort: a chat completion
// or a tokenize request carrying a messages array.
type effortRoute struct {
	name    string
	path    string
	handler func(*testProxy) http.Handler
}

var effortRoutes = []effortRoute{
	{
		name:    "chat completions",
		path:    "/v1/chat/completions",
		handler: func(p *testProxy) http.Handler { return p.chat() },
	},
	{
		name:    "tokenize messages form",
		path:    "/tokenize",
		handler: func(p *testProxy) http.Handler { return p.tokenize() },
	},
}

// TestModelProfiles covers the virtual model registry: the base model always, and with the
// extended gate the instruct model plus one model per effort level.
func TestModelProfiles(t *testing.T) {
	assertModelSet := func(t *testing.T, name string, profiles map[string]ModelProfile, want []string) {
		t.Helper()
		if len(profiles) != len(want) {
			t.Errorf("%s: got %d models (%v), want %d (%v)", name, len(profiles), profiles, len(want), want)
		}
		wanted := make(map[string]bool, len(want))
		for _, model := range want {
			wanted[model] = true
			if _, present := profiles[model]; !present {
				t.Errorf("%s: missing model %q", name, model)
			}
		}
		for model := range profiles {
			if !wanted[model] {
				t.Errorf("%s: unexpected model %q", name, model)
			}
		}
	}

	for _, prefix := range []string{"deepseek41f", "another-prefix"} {
		t.Run(prefix+"/gate off", func(t *testing.T) {
			assertModelSet(t, "gate off",
				buildModelProfiles(prefix, virtualModelNames(prefix, false)), []string{prefix})
			assertModelOrder(t, virtualModelNames(prefix, false), []string{prefix})
		})
		t.Run(prefix+"/gate on", func(t *testing.T) {
			want := []string{
				prefix,
				prefix + "-instruct",
				prefix + "-thinking-minimal",
				prefix + "-thinking-low",
				prefix + "-thinking-medium",
				prefix + "-thinking-high",
				prefix + "-thinking-xhigh",
				prefix + "-thinking-max",
			}
			assertModelSet(t, "gate on", buildModelProfiles(prefix, virtualModelNames(prefix, true)), want)
			assertModelOrder(t, virtualModelNames(prefix, true), want)
		})
	}
}

// assertModelOrder fails unless the virtual model names are exactly want, in that order: the
// order the extended gate lists them in, and the order /v1/models answers them in.
func assertModelOrder(t *testing.T, got, want []string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("virtual model order:\nwant %v\ngot  %v", want, got)
	}
}

// TestBaseModelEffortMapping covers the effort the base model sends: the ladder numbers
// for the labels, the integer itself for an integer effort, and the midpoint when the
// client sends none. No top-level effort or thinking member may survive.
func TestBaseModelEffortMapping(t *testing.T) {
	cases := []struct {
		name    string
		effort  any
		present bool
		want    float64
	}{
		{name: "no effort", want: 50},
		{name: "minimal", effort: "minimal", present: true, want: 18},
		{name: "low", effort: "low", present: true, want: 27},
		{name: "medium", effort: "medium", present: true, want: 50},
		{name: "high", effort: "high", present: true, want: 61},
		{name: "xhigh", effort: "xhigh", present: true, want: 84},
		{name: "max", effort: "max", present: true, want: 100},
		{name: "integer 1", effort: "1", present: true, want: 1},
		{name: "integer 7", effort: "7", present: true, want: 7},
		{name: "integer 26", effort: "26", present: true, want: 26},
		{name: "integer 99", effort: "99", present: true, want: 99},
		{name: "integer 100", effort: "100", present: true, want: 100},
	}

	for _, route := range effortRoutes {
		for _, tt := range cases {
			t.Run(route.name+"/"+tt.name, func(t *testing.T) {
				proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
				request := map[string]any{"model": testPrefix, "messages": []any{}}
				if tt.present {
					request["reasoning_effort"] = tt.effort
				}
				rec := proxy.post(t, route.handler(proxy), route.path, request)
				if rec.Code != http.StatusOK {
					t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				body := proxy.sentBody(t)
				assertNumber(t, "chat_template_kwargs.reasoning_effort",
					chatTemplateKwargsOf(t, body)["reasoning_effort"], tt.want)
				assertAbsent(t, "backend request", body, "reasoning_effort", "enable_thinking", "thinking")
			})
		}
	}
}

// TestOffEffortValue covers the two off aliases and the off wire value: the value is
// "none" by default and "chat" when the template's own value is requested, and the
// instruct model sends it whatever the client asked for.
func TestOffEffortValue(t *testing.T) {
	cases := []struct {
		name      string
		chatWire  bool
		model     string
		effort    any
		present   bool
		wantValue string
	}{
		{name: "base model none", model: testPrefix, effort: "none", present: true, wantValue: "none"},
		{name: "base model chat", model: testPrefix, effort: "chat", present: true, wantValue: "none"},
		{name: "base model none, chat wire", chatWire: true, model: testPrefix, effort: "none", present: true, wantValue: "chat"},
		{name: "base model chat, chat wire", chatWire: true, model: testPrefix, effort: "chat", present: true, wantValue: "chat"},
		{name: "instruct without effort", model: testPrefix + "-instruct", wantValue: "none"},
		{name: "instruct with effort", model: testPrefix + "-instruct", effort: "max", present: true, wantValue: "none"},
		{name: "instruct with off effort", model: testPrefix + "-instruct", effort: "none", present: true, wantValue: "none"},
		{name: "instruct, chat wire", chatWire: true, model: testPrefix + "-instruct", effort: "low", present: true, wantValue: "chat"},
	}

	for _, route := range effortRoutes {
		for _, tt := range cases {
			t.Run(route.name+"/"+tt.name, func(t *testing.T) {
				cfg := testConfig()
				cfg.ChatReasoningEffort = tt.chatWire
				proxy := newJSONProxy(t, cfg, http.StatusOK, `{"id":"1"}`)
				request := map[string]any{"model": tt.model, "messages": []any{}}
				if tt.present {
					request["reasoning_effort"] = tt.effort
				}
				rec := proxy.post(t, route.handler(proxy), route.path, request)
				if rec.Code != http.StatusOK {
					t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				got := chatTemplateKwargsOf(t, proxy.sentBody(t))["reasoning_effort"]
				if got != tt.wantValue {
					t.Errorf("chat_template_kwargs.reasoning_effort: want the JSON string %q, got %T %v",
						tt.wantValue, got, got)
				}
			})
		}
	}
}

// TestInvalidEffortRejected covers the rejected effort inputs of the base model: anything
// that is not a ladder label, an off alias or a canonical integer between 1 and 100.
func TestInvalidEffortRejected(t *testing.T) {
	invalid := []struct {
		name  string
		value any
	}{
		{name: "unknown string", value: "bogus"},
		{name: "empty string", value: ""},
		{name: "zero", value: "0"},
		{name: "above 100", value: "101"},
		{name: "non canonical integer", value: "018"},
		{name: "negative", value: "-1"},
		{name: "not an integer", value: "1.5"},
		{name: "JSON number", value: 50},
		{name: "JSON boolean", value: true},
		{name: "JSON null", value: nil},
		{name: "JSON array", value: []any{50}},
		{name: "JSON object", value: map[string]any{"effort": "low"}},
	}

	for _, route := range effortRoutes {
		for _, tt := range invalid {
			t.Run(route.name+"/"+tt.name, func(t *testing.T) {
				proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
				rec := proxy.post(t, route.handler(proxy), route.path, map[string]any{
					"model":            testPrefix,
					"messages":         []any{},
					"reasoning_effort": tt.value,
				})
				if rec.Code != http.StatusBadRequest {
					t.Errorf("status: want 400, got %d (body %s)", rec.Code, rec.Body.String())
				}
				proxy.assertNoBackendRequest(t)
			})
		}
	}
}

// TestFixedModelForcesEffort covers the fixed models: a thinking model forces its level's
// number and the instruct model forces the off wire value, whatever the client sent.
func TestFixedModelForcesEffort(t *testing.T) {
	clientEfforts := []struct {
		name    string
		effort  any
		present bool
	}{
		{name: "absent"},
		{name: "valid label", effort: "low", present: true},
		{name: "invalid label", effort: "bogus", present: true},
		{name: "invalid number", effort: 50, present: true},
		{name: "off alias", effort: "chat", present: true},
	}

	for _, route := range effortRoutes {
		for _, level := range testLadder {
			for _, client := range clientEfforts {
				t.Run(route.name+"/"+level.Label+"/"+client.name, func(t *testing.T) {
					proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
					request := map[string]any{
						"model":    testPrefix + "-thinking-" + level.Label,
						"messages": []any{},
					}
					if client.present {
						request["reasoning_effort"] = client.effort
					}
					rec := proxy.post(t, route.handler(proxy), route.path, request)
					if rec.Code != http.StatusOK {
						t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
					}
					assertNumber(t, "chat_template_kwargs.reasoning_effort",
						chatTemplateKwargsOf(t, proxy.sentBody(t))["reasoning_effort"], level.Value)
				})
			}
		}
		for _, client := range clientEfforts {
			t.Run(route.name+"/instruct/"+client.name, func(t *testing.T) {
				proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
				request := map[string]any{"model": testPrefix + "-instruct", "messages": []any{}}
				if client.present {
					request["reasoning_effort"] = client.effort
				}
				rec := proxy.post(t, route.handler(proxy), route.path, request)
				if rec.Code != http.StatusOK {
					t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				got := chatTemplateKwargsOf(t, proxy.sentBody(t))["reasoning_effort"]
				if got != "none" {
					t.Errorf("chat_template_kwargs.reasoning_effort: want the JSON string \"none\", got %T %v", got, got)
				}
			})
		}
	}
}

// TestEffortFieldsStripped covers the removal of every client effort and thinking member:
// the top-level spellings, the chat_template_kwargs spellings, while other
// chat_template_kwargs members survive.
func TestEffortFieldsStripped(t *testing.T) {
	clientEffortMembers := func() map[string]any {
		return map[string]any{
			"reasoning_effort": "max",
			"enable_thinking":  true,
			"thinking":         map[string]any{"type": "enabled"},
		}
	}
	clientRequest := func() map[string]any {
		request := map[string]any{"messages": []any{}}
		for name, value := range clientEffortMembers() {
			request[name] = value
		}
		kwargs := map[string]any{"add_generation_prompt": false, "custom": "kept"}
		for name, value := range clientEffortMembers() {
			kwargs[name] = value
		}
		request["chat_template_kwargs"] = kwargs
		return request
	}

	// assertStripped checks the removal of every client effort member. On the chat and
	// tokenize paths the proxy writes its own chat_template_kwargs.reasoning_effort, so
	// only the other two members must be gone there; on /v1/responses the effort lives in
	// the reasoning object and the kwargs member is gone as well.
	assertStripped := func(t *testing.T, body map[string]any, kwargs map[string]any, effortSetByProxy bool) {
		t.Helper()
		assertAbsent(t, "backend request", body, "reasoning_effort", "enable_thinking", "thinking")
		assertAbsent(t, "backend chat_template_kwargs", kwargs, "enable_thinking", "thinking")
		if !effortSetByProxy {
			assertAbsent(t, "backend chat_template_kwargs", kwargs, "reasoning_effort")
		}
	}

	t.Run("chat completions", func(t *testing.T) {
		for _, model := range []string{testPrefix, testPrefix + "-instruct", testPrefix + "-thinking-high"} {
			t.Run(model, func(t *testing.T) {
				proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
				request := clientRequest()
				request["model"] = model
				rec := proxy.post(t, proxy.chat(), "/v1/chat/completions", request)
				if rec.Code != http.StatusOK {
					t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				body := proxy.sentBody(t)
				kwargs := chatTemplateKwargsOf(t, body)
				assertStripped(t, body, kwargs, true)
				if kwargs["add_generation_prompt"] != false {
					t.Errorf("chat_template_kwargs.add_generation_prompt: want false, got %v", kwargs["add_generation_prompt"])
				}
				if kwargs["custom"] != "kept" {
					t.Errorf("chat_template_kwargs.custom: want kept, got %v", kwargs["custom"])
				}
				// The value the proxy sets is the one in the outgoing request.
				switch model {
				case testPrefix:
					assertNumber(t, "chat_template_kwargs.reasoning_effort", kwargs["reasoning_effort"], 100)
				case testPrefix + "-instruct":
					if kwargs["reasoning_effort"] != "none" {
						t.Errorf("chat_template_kwargs.reasoning_effort: want none, got %v", kwargs["reasoning_effort"])
					}
				case testPrefix + "-thinking-high":
					assertNumber(t, "chat_template_kwargs.reasoning_effort", kwargs["reasoning_effort"], 61)
				}
			})
		}
	})

	t.Run("tokenize messages form", func(t *testing.T) {
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"count":1}`)
		request := clientRequest()
		request["model"] = testPrefix
		rec := proxy.post(t, proxy.tokenize(), "/tokenize", request)
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		body := proxy.sentBody(t)
		kwargs := chatTemplateKwargsOf(t, body)
		assertStripped(t, body, kwargs, true)
		if kwargs["custom"] != "kept" {
			t.Errorf("chat_template_kwargs.custom: want kept, got %v", kwargs["custom"])
		}
		assertNumber(t, "chat_template_kwargs.reasoning_effort", kwargs["reasoning_effort"], 100)
	})

	t.Run("responses", func(t *testing.T) {
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
		request := clientRequest()
		request["model"] = testPrefix
		rec := proxy.post(t, proxy.responses(), "/v1/responses", request)
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		body := proxy.sentBody(t)
		kwargs := chatTemplateKwargsOf(t, body)
		assertStripped(t, body, kwargs, false)
		if kwargs["add_generation_prompt"] != false || kwargs["custom"] != "kept" {
			t.Errorf("other chat_template_kwargs must be preserved, got %v", kwargs)
		}
		reasoning, isObject := body["reasoning"].(map[string]any)
		if !isObject {
			t.Fatalf("reasoning: want a JSON object, got %v", body["reasoning"])
		}
		// The client sent no reasoning object, so the effort is the base model's default.
		if reasoning["effort"] != "50" {
			t.Errorf("reasoning.effort: want \"50\", got %T %v", reasoning["effort"], reasoning["effort"])
		}
	})
}

// TestRequestReasoningMirror covers the request reasoning mirror: a message carrying one of
// reasoning_content and reasoning gets the other, and nothing else is touched.
func TestRequestReasoningMirror(t *testing.T) {
	cases := []struct {
		name    string
		message any
		want    any
	}{
		{
			name:    "reasoning_content is mirrored into reasoning",
			message: map[string]any{"role": "assistant", "content": "a", "reasoning_content": "because"},
			want:    map[string]any{"role": "assistant", "content": "a", "reasoning_content": "because", "reasoning": "because"},
		},
		{
			name:    "reasoning is mirrored into reasoning_content",
			message: map[string]any{"role": "assistant", "content": "a", "reasoning": "because"},
			want:    map[string]any{"role": "assistant", "content": "a", "reasoning": "because", "reasoning_content": "because"},
		},
		{
			name:    "both members are left alone",
			message: map[string]any{"role": "assistant", "reasoning_content": "a", "reasoning": "b"},
			want:    map[string]any{"role": "assistant", "reasoning_content": "a", "reasoning": "b"},
		},
		{
			name:    "empty reasoning_content is not mirrored",
			message: map[string]any{"role": "assistant", "reasoning_content": ""},
			want:    map[string]any{"role": "assistant", "reasoning_content": ""},
		},
		{
			name:    "empty reasoning is not mirrored",
			message: map[string]any{"role": "assistant", "reasoning": ""},
			want:    map[string]any{"role": "assistant", "reasoning": ""},
		},
		{
			name:    "non string reasoning_content is not mirrored",
			message: map[string]any{"role": "assistant", "reasoning_content": float64(42)},
			want:    map[string]any{"role": "assistant", "reasoning_content": float64(42)},
		},
		{
			name:    "non string reasoning is not mirrored",
			message: map[string]any{"role": "assistant", "reasoning": []any{"because"}},
			want:    map[string]any{"role": "assistant", "reasoning": []any{"because"}},
		},
		{
			name:    "neither member is left alone",
			message: map[string]any{"role": "user", "content": "hello"},
			want:    map[string]any{"role": "user", "content": "hello"},
		},
		{
			name:    "a message that is not an object is left alone",
			message: "plain text message",
			want:    "plain text message",
		},
	}

	for _, route := range effortRoutes {
		for _, tt := range cases {
			t.Run(route.name+"/"+tt.name, func(t *testing.T) {
				proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"1"}`)
				rec := proxy.post(t, route.handler(proxy), route.path, map[string]any{
					"model":    testPrefix,
					"messages": []any{tt.message},
				})
				if rec.Code != http.StatusOK {
					t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				messages, isArray := proxy.sentBody(t)["messages"].([]any)
				if !isArray || len(messages) != 1 {
					t.Fatalf("messages: want a one element array, got %v", proxy.sentBody(t)["messages"])
				}
				if !reflect.DeepEqual(messages[0], tt.want) {
					t.Errorf("message: want %v, got %v", tt.want, messages[0])
				}
			})
		}
	}
}

// chatResponse builds a non-streaming Chat Completions response body carrying one choice
// with the given message.
func chatResponse(t *testing.T, message any) string {
	t.Helper()
	return marshalJSON(t, map[string]any{
		"id":      "chatcmpl-1",
		"object":  "chat.completion",
		"model":   testServedModel,
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": "stop"}},
	})
}

// TestResponseReasoningMirror covers the non-streaming response reasoning mirror: both
// members carry the same non-empty string, or neither member is present.
func TestResponseReasoningMirror(t *testing.T) {
	cases := []struct {
		name    string
		message any
		want    any
	}{
		{
			name:    "reasoning_content is mirrored into reasoning",
			message: map[string]any{"role": "assistant", "content": "answer", "reasoning_content": "because"},
			want:    map[string]any{"role": "assistant", "content": "answer", "reasoning_content": "because", "reasoning": "because"},
		},
		{
			name:    "reasoning is mirrored into reasoning_content",
			message: map[string]any{"role": "assistant", "content": "answer", "reasoning": "because"},
			want:    map[string]any{"role": "assistant", "content": "answer", "reasoning_content": "because", "reasoning": "because"},
		},
		{
			name:    "reasoning_content wins when both are non empty",
			message: map[string]any{"reasoning_content": "kept", "reasoning": "replaced"},
			want:    map[string]any{"reasoning_content": "kept", "reasoning": "kept"},
		},
		{
			name:    "empty reasoning_content falls back to reasoning",
			message: map[string]any{"reasoning_content": "", "reasoning": "because"},
			want:    map[string]any{"reasoning_content": "because", "reasoning": "because"},
		},
		{
			name:    "empty members are removed",
			message: map[string]any{"content": "answer", "reasoning_content": "", "reasoning": ""},
			want:    map[string]any{"content": "answer"},
		},
		{
			name:    "non string members are removed",
			message: map[string]any{"content": "answer", "reasoning_content": false, "reasoning": float64(1)},
			want:    map[string]any{"content": "answer"},
		},
		{
			name:    "a message without reasoning members is left alone",
			message: map[string]any{"role": "assistant", "content": "answer"},
			want:    map[string]any{"role": "assistant", "content": "answer"},
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			proxy := newJSONProxy(t, testConfig(), http.StatusOK, chatResponse(t, tt.message))
			rec := proxy.post(t, proxy.chat(), "/v1/chat/completions",
				map[string]any{"model": testPrefix, "messages": []any{}})
			if rec.Code != http.StatusOK {
				t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
			}
			choices, isArray := decodeObject(t, rec.Body.String())["choices"].([]any)
			if !isArray || len(choices) != 1 {
				t.Fatalf("choices: want a one element array, got %s", rec.Body.String())
			}
			choice, isObject := choices[0].(map[string]any)
			if !isObject {
				t.Fatalf("choice: want an object, got %v", choices[0])
			}
			if !reflect.DeepEqual(choice["message"], tt.want) {
				t.Errorf("message: want %v, got %v", tt.want, choice["message"])
			}
		})
	}
}

// TestResponseModelName covers the non-streaming model name: a string model member becomes
// the virtual model name and every other member is unchanged.
func TestResponseModelName(t *testing.T) {
	t.Run("string model member", func(t *testing.T) {
		backendResponse := `{"id":"chatcmpl-1","object":"chat.completion","model":"` + testServedModel + `",` +
			`"created":1700000000,"choices":[{"index":0,"message":{"role":"assistant","content":"answer"},"finish_reason":"stop"}],` +
			`"usage":{"prompt_tokens":11,"completion_tokens":3,"total_tokens":14}}`
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, backendResponse)
		rec := proxy.post(t, proxy.chat(), "/v1/chat/completions",
			map[string]any{"model": testPrefix + "-thinking-low", "messages": []any{}})
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		got := decodeObject(t, rec.Body.String())
		want := decodeObject(t, backendResponse)
		want["model"] = testPrefix + "-thinking-low"
		if !reflect.DeepEqual(got, want) {
			t.Errorf("response: want %v, got %v", want, got)
		}
	})

	t.Run("no model member", func(t *testing.T) {
		backendResponse := `{"id":"chatcmpl-1","choices":[{"index":0,"message":{"role":"assistant","content":"answer"}}]}`
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, backendResponse)
		rec := proxy.post(t, proxy.chat(), "/v1/chat/completions",
			map[string]any{"model": testPrefix, "messages": []any{}})
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		if got, want := rec.Body.String(), backendResponse; got != want {
			t.Errorf("response: want the body unchanged %s, got %s", want, got)
		}
	})

	t.Run("non string model member", func(t *testing.T) {
		backendResponse := `{"id":"chatcmpl-1","model":{"name":"odd"},"choices":[]}`
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, backendResponse)
		rec := proxy.post(t, proxy.chat(), "/v1/chat/completions",
			map[string]any{"model": testPrefix, "messages": []any{}})
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		if got, want := rec.Body.String(), backendResponse; got != want {
			t.Errorf("response: want the body unchanged %s, got %s", want, got)
		}
	})
}

// TestStreamingChatRewrite covers the streaming rewrite of Chat Completions: the data lines
// carrying a string model are rewritten with the virtual model name and the delta
// reasoning mirror, and every other line is relayed unchanged and in order.
func TestStreamingChatRewrite(t *testing.T) {
	virtualModel := testPrefix + "-thinking-high"
	events := []string{
		": keep-alive\n\n",
		"event: message\nid: 7\ndata: {\"model\":\"" + testServedModel + "\",\"id\":\"chunk-1\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"because\"}}]}\n\n",
		"data: {\"id\":\"chunk-2\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"answer\"}}]}\n\n",
		"data: not json\n\n",
		"data: [DONE]\n\n",
	}
	backend := newTestBackend(t, sseResponder(events...))
	proxy := newTestProxy(t, testConfig(), backend)
	rec := proxy.post(t, proxy.chat(), "/v1/chat/completions",
		map[string]any{"model": virtualModel, "messages": []any{}, "stream": true})
	if rec.Code != http.StatusOK {
		t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
	}

	relayed := sseEvents(rec.Body.String())
	if len(relayed) != len(events) {
		t.Fatalf("relayed %d events, want %d: %q", len(relayed), len(events), rec.Body.String())
	}
	// Comments, blank separators and payloads without a string model are relayed as they came.
	if relayed[0] != ": keep-alive" {
		t.Errorf("comment: want %q, got %q", ": keep-alive", relayed[0])
	}
	if relayed[2] != strings.TrimSuffix(events[2], "\n\n") {
		t.Errorf("model-less data line: want %q, got %q", strings.TrimSuffix(events[2], "\n\n"), relayed[2])
	}
	if relayed[3] != "data: not json" {
		t.Errorf("non JSON data line: want %q, got %q", "data: not json", relayed[3])
	}
	if relayed[4] != "data: [DONE]" {
		t.Errorf("[DONE]: want %q, got %q", "data: [DONE]", relayed[4])
	}

	// The rewritten event keeps its other lines and re-serialises its data line.
	const prefix = "event: message\nid: 7\ndata: "
	if !strings.HasPrefix(relayed[1], prefix) {
		t.Fatalf("rewritten event: want it to start with %q, got %q", prefix, relayed[1])
	}
	chunk := decodeObject(t, strings.TrimPrefix(relayed[1], prefix))
	if chunk["model"] != virtualModel {
		t.Errorf("model: want %q, got %v", virtualModel, chunk["model"])
	}
	if chunk["id"] != "chunk-1" {
		t.Errorf("id: want chunk-1, got %v", chunk["id"])
	}
	if len(chunk) != 3 {
		t.Errorf("chunk members: want only model, id and choices, got %v", chunk)
	}
	choices, isArray := chunk["choices"].([]any)
	if !isArray || len(choices) != 1 {
		t.Fatalf("choices: want a one element array, got %v", chunk["choices"])
	}
	delta, isObject := choices[0].(map[string]any)["delta"].(map[string]any)
	if !isObject {
		t.Fatalf("delta: want an object, got %v", choices[0])
	}
	wantDelta := map[string]any{"reasoning_content": "because", "reasoning": "because"}
	if !reflect.DeepEqual(delta, wantDelta) {
		t.Errorf("delta: want %v, got %v", wantDelta, delta)
	}

	// A rewritten data line keeps the line terminator bytes the backend sent: the trailing
	// fragment of a stream that the backend left unterminated stays unterminated, and no
	// line feed is added or dropped.
	t.Run("a trailing data line keeps the terminator the backend sent", func(t *testing.T) {
		for _, terminator := range lineTerminators("line feed", "\n") {
			t.Run(terminator.name, func(t *testing.T) {
				first := "data: " + marshalJSONNoTest(map[string]any{"model": testServedModel, "id": "chunk-1"}) + "\n\n"
				tail := "data: " + marshalJSONNoTest(map[string]any{"model": testServedModel, "id": "chunk-2"}) + terminator.raw
				backend := newTestBackend(t, sseResponder(first, tail))
				proxy := newTestProxy(t, testConfig(), backend)
				rec := proxy.post(t, proxy.chat(), "/v1/chat/completions",
					map[string]any{"model": virtualModel, "messages": []any{}, "stream": true})
				if rec.Code != http.StatusOK {
					t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				want := "data: " + marshalJSONNoTest(map[string]any{"model": virtualModel, "id": "chunk-1"}) + "\n\n" +
					"data: " + marshalJSONNoTest(map[string]any{"model": virtualModel, "id": "chunk-2"}) + terminator.raw
				if got := rec.Body.String(); got != want {
					t.Errorf("stream: want %q, got %q", want, got)
				}
			})
		}
	})

	// Every choice delta of a rewritten chunk obeys the response reasoning mirror: both members
	// carry the same non-empty string, or neither member is present.
	t.Run("the delta mirror", func(t *testing.T) {
		for _, tt := range []struct {
			name  string
			delta map[string]any
			want  map[string]any
		}{
			{
				name:  "reasoning_content is mirrored into reasoning",
				delta: map[string]any{"content": "answer", "reasoning_content": "because"},
				want:  map[string]any{"content": "answer", "reasoning_content": "because", "reasoning": "because"},
			},
			{
				name:  "reasoning is mirrored into reasoning_content",
				delta: map[string]any{"content": "answer", "reasoning": "because"},
				want:  map[string]any{"content": "answer", "reasoning_content": "because", "reasoning": "because"},
			},
			{
				name:  "reasoning_content wins when both are non empty",
				delta: map[string]any{"reasoning_content": "kept", "reasoning": "replaced"},
				want:  map[string]any{"reasoning_content": "kept", "reasoning": "kept"},
			},
			{
				name:  "empty reasoning_content falls back to reasoning",
				delta: map[string]any{"reasoning_content": "", "reasoning": "because"},
				want:  map[string]any{"reasoning_content": "because", "reasoning": "because"},
			},
			{
				name:  "empty members are removed",
				delta: map[string]any{"content": "answer", "reasoning_content": "", "reasoning": ""},
				want:  map[string]any{"content": "answer"},
			},
			{
				name:  "non string members are removed",
				delta: map[string]any{"content": "answer", "reasoning_content": false, "reasoning": float64(1)},
				want:  map[string]any{"content": "answer"},
			},
			{
				name:  "a delta without reasoning members is left alone",
				delta: map[string]any{"content": "answer"},
				want:  map[string]any{"content": "answer"},
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				chunk := marshalJSONNoTest(map[string]any{
					"id":      "chunk-1",
					"model":   testServedModel,
					"choices": []any{map[string]any{"index": 0, "delta": tt.delta}},
				})
				backend := newTestBackend(t, sseResponder("data: "+chunk+"\n\n"))
				proxy := newTestProxy(t, testConfig(), backend)
				rec := proxy.post(t, proxy.chat(), "/v1/chat/completions",
					map[string]any{"model": virtualModel, "messages": []any{}, "stream": true})
				if rec.Code != http.StatusOK {
					t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				relayed := sseEvents(rec.Body.String())
				if len(relayed) != 1 {
					t.Fatalf("relayed %d events, want 1: %q", len(relayed), rec.Body.String())
				}
				payload := decodeObject(t, strings.TrimPrefix(relayed[0], "data: "))
				if payload["model"] != virtualModel {
					t.Errorf("model: want %q, got %v", virtualModel, payload["model"])
				}
				choices, isArray := payload["choices"].([]any)
				if !isArray || len(choices) != 1 {
					t.Fatalf("choices: want a one element array, got %v", payload["choices"])
				}
				choice, isObject := choices[0].(map[string]any)
				if !isObject {
					t.Fatalf("choice: want an object, got %v", choices[0])
				}
				if !reflect.DeepEqual(choice["delta"], tt.want) {
					t.Errorf("delta: want %v, got %v", tt.want, choice["delta"])
				}
			})
		}
	})
}

// TestLegacyCompletions covers /v1/completions: only the model swap is applied to the
// request, and the model name is fixed in the response.
func TestLegacyCompletions(t *testing.T) {
	t.Run("request only swaps the model", func(t *testing.T) {
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"cmpl-1","model":"`+testServedModel+`"}`)
		request := map[string]any{
			"model":                testPrefix + "-thinking-max",
			"prompt":               "once upon a time",
			"max_tokens":           16,
			"temperature":          0.3,
			"top_p":                0.5,
			"reasoning_effort":     "bogus",
			"enable_thinking":      true,
			"thinking":             true,
			"chat_template_kwargs": "not-a-map",
		}
		rec := proxy.post(t, proxy.completions(), "/v1/completions", request)
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		want := decodeObject(t, marshalJSON(t, request))
		want["model"] = testServedModel
		if got := proxy.sentBody(t); !reflect.DeepEqual(got, want) {
			t.Errorf("backend request: want %v, got %v", want, got)
		}
	})

	t.Run("non-success response is relayed", func(t *testing.T) {
		backend := newTestBackend(t, jsonResponder(http.StatusTooManyRequests, `{"error":"slow down"}`,
			map[string]string{"X-Test": "kept", "Proxy-Authenticate": "Basic"}))
		proxy := newTestProxy(t, testConfig(), backend)
		rec := proxy.post(t, proxy.completions(), "/v1/completions",
			map[string]any{"model": testPrefix, "prompt": "hi"})
		if rec.Code != http.StatusTooManyRequests {
			t.Errorf("status: want 429, got %d", rec.Code)
		}
		if got := rec.Body.String(); got != `{"error":"slow down"}` {
			t.Errorf("body: want the backend body, got %q", got)
		}
		if got := rec.Header().Get("X-Test"); got != "kept" {
			t.Errorf("X-Test: want kept, got %q", got)
		}
		if got := rec.Header().Get("Proxy-Authenticate"); got != "" {
			t.Errorf("Proxy-Authenticate: want it removed, got %q", got)
		}
	})

	t.Run("non-streaming response model is fixed", func(t *testing.T) {
		backendResponse := `{"id":"cmpl-1","object":"text_completion","created":1700000000,"model":"` + testServedModel + `",` +
			`"choices":[{"text":"once upon a time","index":0,"finish_reason":"stop"}],` +
			`"usage":{"prompt_tokens":4,"completion_tokens":5,"total_tokens":9}}`
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, backendResponse)
		rec := proxy.post(t, proxy.completions(), "/v1/completions",
			map[string]any{"model": testPrefix + "-instruct", "prompt": "once upon a time"})
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		got := decodeObject(t, rec.Body.String())
		want := decodeObject(t, backendResponse)
		want["model"] = testPrefix + "-instruct"
		if !reflect.DeepEqual(got, want) {
			t.Errorf("response: want %v, got %v", want, got)
		}
	})

	t.Run("streaming response model is fixed", func(t *testing.T) {
		events := []string{
			"data: {\"id\":\"cmpl-1\",\"model\":\"" + testServedModel + "\",\"choices\":[{\"text\":\"once\"}]}\n\n",
			"data: {\"id\":\"cmpl-2\",\"choices\":[{\"text\":\" upon\"}]}\n\n",
			"data: [DONE]\n\n",
		}
		backend := newTestBackend(t, sseResponder(events...))
		proxy := newTestProxy(t, testConfig(), backend)
		rec := proxy.post(t, proxy.completions(), "/v1/completions",
			map[string]any{"model": testPrefix, "prompt": "hi", "stream": true})
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		relayed := sseEvents(rec.Body.String())
		if len(relayed) != len(events) {
			t.Fatalf("relayed %d events, want %d: %q", len(relayed), len(events), rec.Body.String())
		}
		chunk := decodeObject(t, strings.TrimPrefix(relayed[0], "data: "))
		if chunk["model"] != testPrefix {
			t.Errorf("model: want %q, got %v", testPrefix, chunk["model"])
		}
		if got, want := relayed[1], strings.TrimSuffix(events[1], "\n\n"); got != want {
			t.Errorf("model-less data line: want %q, got %q", want, got)
		}
		if relayed[2] != "data: [DONE]" {
			t.Errorf("[DONE]: want %q, got %q", "data: [DONE]", relayed[2])
		}
	})

	// A rewritten data line keeps the line terminator bytes the backend sent: the trailing
	// fragment of a stream that the backend left unterminated stays unterminated, and no
	// line feed is added or dropped.
	t.Run("a trailing data line keeps the terminator the backend sent", func(t *testing.T) {
		for _, terminator := range lineTerminators("line feed", "\n") {
			t.Run(terminator.name, func(t *testing.T) {
				first := "data: " + marshalJSONNoTest(map[string]any{
					"id": "cmpl-1", "model": testServedModel, "text": "once",
				}) + "\n\n"
				tail := "data: " + marshalJSONNoTest(map[string]any{
					"id": "cmpl-2", "model": testServedModel, "text": " upon",
				}) + terminator.raw
				backend := newTestBackend(t, sseResponder(first, tail))
				proxy := newTestProxy(t, testConfig(), backend)
				rec := proxy.post(t, proxy.completions(), "/v1/completions",
					map[string]any{"model": testPrefix, "prompt": "hi", "stream": true})
				if rec.Code != http.StatusOK {
					t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				want := "data: " + marshalJSONNoTest(map[string]any{
					"id": "cmpl-1", "model": testPrefix, "text": "once",
				}) + "\n\n" + "data: " + marshalJSONNoTest(map[string]any{
					"id": "cmpl-2", "model": testPrefix, "text": " upon",
				}) + terminator.raw
				if got := rec.Body.String(); got != want {
					t.Errorf("stream: want %q, got %q", want, got)
				}
			})
		}
	})
}

func TestFixModelNameInResponse(t *testing.T) {
	logger := testLogger()

	tests := []struct {
		name         string
		input        string
		virtualModel string
		wantSame     bool
		// want is the model member the rewritten body must carry, parsed back out of it.
		wantModel string
	}{
		{
			name:         "replaces model name",
			input:        `{"model":"DeepSeek/DeepSeek-V4.1-Flash","choices":[]}`,
			virtualModel: "deepseek41f-thinking-low",
			wantModel:    "deepseek41f-thinking-low",
		},
		{
			name:         "no model field",
			input:        `{"choices":[]}`,
			virtualModel: "deepseek41f-thinking-low",
			wantSame:     true,
		},
		{
			name:         "invalid json",
			input:        `{not json`,
			virtualModel: "deepseek41f-thinking-low",
			wantSame:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := fixModelNameInResponse([]byte(tt.input), tt.virtualModel, logger)
			if tt.wantSame {
				if string(got) != tt.input {
					t.Errorf("expected original input, got %s", string(got))
				}
				return
			}
			body := decodeObject(t, string(got))
			if model := body["model"]; model != tt.wantModel {
				t.Errorf("model: want %q, got %v in %s", tt.wantModel, model, string(got))
			}
			if len(body) != 2 {
				t.Errorf("body: want only the model and choices members, got %s", string(got))
			}
		})
	}
}

func TestFixModelNameInSSE(t *testing.T) {
	logger := testLogger()

	tests := []struct {
		name         string
		event        string
		virtualModel string
		wantSame     bool
		// wantLine is the line of the event the rewrite keeps, when the whole event is not compared.
		wantLine string
		// wantModel is the model member the data line's payload must carry once rewritten.
		wantModel string
	}{
		{
			name:         "replaces model in data line",
			event:        "data: {\"model\":\"backend-model\",\"choices\":[]}\n\n",
			virtualModel: "deepseek41f-thinking-low",
			wantModel:    "deepseek41f-thinking-low",
		},
		{
			name:         "ignores DONE",
			event:        "data: [DONE]\n\n",
			virtualModel: "deepseek41f-thinking-low",
			wantSame:     true,
		},
		{
			name:         "ignores empty data",
			event:        "data: \n\n",
			virtualModel: "deepseek41f-thinking-low",
			wantSame:     true,
		},
		{
			name:         "preserves non-data lines",
			event:        "id: 123\ndata: {\"model\":\"backend\"}\n\n",
			virtualModel: "deepseek41f-virt",
			wantLine:     "id: 123",
			wantModel:    "deepseek41f-virt",
		},
		{
			name:         "invalid json in data line",
			event:        "data: {not json}\n\n",
			virtualModel: "deepseek41f-thinking-low",
			wantSame:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := fixModelNameInSSE([]byte(tt.event), tt.virtualModel, logger)
			if tt.wantSame {
				if string(got) != tt.event {
					t.Errorf("expected unchanged event, got %q", string(got))
				}
				return
			}
			// The rewritten event is an event of one data line carrying the virtual model, and the
			// other lines of the event it was given, its terminator included.
			events := sseEvents(string(got))
			if len(events) != 1 {
				t.Fatalf("event: want one event, got %q", string(got))
			}
			lines := strings.Split(events[0], "\n")
			var payload string
			for _, line := range lines {
				if tt.wantLine != "" && line == tt.wantLine {
					tt.wantLine = ""
				}
				if after, isData := strings.CutPrefix(line, "data: "); isData {
					payload = after
				}
			}
			if tt.wantLine != "" {
				t.Errorf("event: want the line %q kept, got %q", tt.wantLine, string(got))
			}
			if payload == "" {
				t.Fatalf("event: want a data line, got %q", string(got))
			}
			rewritten := decodeObject(t, payload)
			if model := rewritten["model"]; model != tt.wantModel {
				t.Errorf("model: want %q, got %v in %q", tt.wantModel, model, string(got))
			}
		})
	}
}
