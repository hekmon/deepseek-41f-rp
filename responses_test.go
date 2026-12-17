package main

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// responsesBody is a minimal /v1/responses request body.
func responsesBody(model string) map[string]any {
	return map[string]any{"model": model, "input": "hello"}
}

// TestResponsesEffortMapping covers the reasoning.effort value /v1/responses sends on the
// base model, the preservation of the other members of the client's reasoning object, and
// the rejected reasoning values.
func TestResponsesEffortMapping(t *testing.T) {
	accepted := []struct {
		name      string
		reasoning any
		present   bool
		chatWire  bool
		want      map[string]any
	}{
		{name: "no reasoning member", want: map[string]any{"effort": "50"}},
		{name: "reasoning null", reasoning: nil, present: true, want: map[string]any{"effort": "50"}},
		{name: "reasoning without effort", reasoning: map[string]any{"summary": "auto"}, present: true,
			want: map[string]any{"effort": "50", "summary": "auto"}},
		{name: "minimal", reasoning: map[string]any{"effort": "minimal"}, present: true, want: map[string]any{"effort": "18"}},
		{name: "low", reasoning: map[string]any{"effort": "low"}, present: true, want: map[string]any{"effort": "27"}},
		{name: "medium", reasoning: map[string]any{"effort": "medium"}, present: true, want: map[string]any{"effort": "50"}},
		{name: "high", reasoning: map[string]any{"effort": "high"}, present: true, want: map[string]any{"effort": "61"}},
		{name: "xhigh", reasoning: map[string]any{"effort": "xhigh"}, present: true, want: map[string]any{"effort": "84"}},
		{name: "max", reasoning: map[string]any{"effort": "max"}, present: true, want: map[string]any{"effort": "100"}},
		{name: "integer 1", reasoning: map[string]any{"effort": "1"}, present: true, want: map[string]any{"effort": "1"}},
		{name: "integer 7", reasoning: map[string]any{"effort": "7"}, present: true, want: map[string]any{"effort": "7"}},
		{name: "integer 100", reasoning: map[string]any{"effort": "100"}, present: true, want: map[string]any{"effort": "100"}},
		{name: "none", reasoning: map[string]any{"effort": "none"}, present: true, want: map[string]any{"effort": "none"}},
		{name: "chat", reasoning: map[string]any{"effort": "chat"}, present: true, want: map[string]any{"effort": "none"}},
		{name: "none with chat wire", reasoning: map[string]any{"effort": "none"}, present: true, chatWire: true,
			want: map[string]any{"effort": "chat"}},
		{name: "chat with chat wire", reasoning: map[string]any{"effort": "chat"}, present: true, chatWire: true,
			want: map[string]any{"effort": "chat"}},
		{name: "other members preserved", reasoning: map[string]any{"effort": "low", "summary": "auto", "budget": float64(1024)},
			present: true,
			want:    map[string]any{"effort": "27", "summary": "auto", "budget": float64(1024)}},
	}

	for _, tt := range accepted {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.ChatReasoningEffort = tt.chatWire
			proxy := newJSONProxy(t, cfg, http.StatusOK, `{"id":"resp-1"}`)
			request := responsesBody(testPrefix)
			if tt.present {
				request["reasoning"] = tt.reasoning
			}
			rec := proxy.post(t, proxy.responses(), "/v1/responses", request)
			if rec.Code != http.StatusOK {
				t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
			}
			got, present := proxy.sentBody(t)["reasoning"]
			if !present {
				t.Fatal("reasoning: want the member to be set, got absent")
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("reasoning: want %v, got %v", tt.want, got)
			}
		})
	}

	rejectedReasoning := []struct {
		name  string
		value any
	}{
		{name: "JSON string", value: "auto"},
		{name: "JSON number", value: 50},
		{name: "JSON array", value: []any{"low"}},
		{name: "JSON boolean", value: true},
	}
	for _, tt := range rejectedReasoning {
		t.Run("reasoning is not an object/"+tt.name, func(t *testing.T) {
			proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"resp-1"}`)
			request := responsesBody(testPrefix)
			request["reasoning"] = tt.value
			rec := proxy.post(t, proxy.responses(), "/v1/responses", request)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status: want 400, got %d (body %s)", rec.Code, rec.Body.String())
			}
			proxy.assertNoBackendRequest(t)
		})
	}

	rejectedEfforts := []struct {
		name  string
		value any
	}{
		{name: "unknown string", value: "bogus"},
		{name: "empty string", value: ""},
		{name: "zero", value: "0"},
		{name: "above 100", value: "101"},
		{name: "non canonical integer", value: "018"},
		{name: "JSON number", value: 50},
		{name: "JSON boolean", value: true},
		{name: "JSON null", value: nil},
		{name: "JSON array", value: []any{"low"}},
		{name: "JSON object", value: map[string]any{"value": "low"}},
	}
	for _, tt := range rejectedEfforts {
		t.Run("invalid effort/"+tt.name, func(t *testing.T) {
			proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"resp-1"}`)
			request := responsesBody(testPrefix)
			request["reasoning"] = map[string]any{"effort": tt.value}
			rec := proxy.post(t, proxy.responses(), "/v1/responses", request)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status: want 400, got %d (body %s)", rec.Code, rec.Body.String())
			}
			proxy.assertNoBackendRequest(t)
		})
	}
}

// TestResponsesFixedEffort covers the fixed virtual models on /v1/responses: the instruct
// model sends the off wire value and a thinking model sends its level's number, whatever
// the client asked for, and a reasoning member that is not an object is refused on every
// request.
func TestResponsesFixedEffort(t *testing.T) {
	clientEfforts := []struct {
		name    string
		effort  any
		present bool
	}{
		{name: "absent"},
		{name: "low", effort: "low", present: true},
		{name: "off alias", effort: "chat", present: true},
		{name: "invalid string", effort: "bogus", present: true},
		{name: "invalid number", effort: 50, present: true},
	}

	for _, client := range clientEfforts {
		t.Run("instruct/"+client.name, func(t *testing.T) {
			proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"resp-1"}`)
			request := responsesBody(testPrefix + "-instruct")
			if client.present {
				request["reasoning"] = map[string]any{"effort": client.effort, "summary": "auto"}
			}
			rec := proxy.post(t, proxy.responses(), "/v1/responses", request)
			if rec.Code != http.StatusOK {
				t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
			}
			want := map[string]any{"effort": "none"}
			if client.present {
				want["summary"] = "auto"
			}
			if got := proxy.sentBody(t)["reasoning"]; !reflect.DeepEqual(got, want) {
				t.Errorf("reasoning: want %v, got %v", want, got)
			}
		})
		t.Run("instruct with the chat wire value/"+client.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.ChatReasoningEffort = true
			proxy := newJSONProxy(t, cfg, http.StatusOK, `{"id":"resp-1"}`)
			request := responsesBody(testPrefix + "-instruct")
			if client.present {
				request["reasoning"] = map[string]any{"effort": client.effort}
			}
			rec := proxy.post(t, proxy.responses(), "/v1/responses", request)
			if rec.Code != http.StatusOK {
				t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
			}
			want := map[string]any{"effort": "chat"}
			if got := proxy.sentBody(t)["reasoning"]; !reflect.DeepEqual(got, want) {
				t.Errorf("reasoning: want %v, got %v", want, got)
			}
		})
		for _, level := range testLadder {
			t.Run("thinking-"+level.Label+"/"+client.name, func(t *testing.T) {
				proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"resp-1"}`)
				request := responsesBody(testPrefix + "-thinking-" + level.Label)
				if client.present {
					request["reasoning"] = map[string]any{"effort": client.effort, "summary": "auto"}
				}
				rec := proxy.post(t, proxy.responses(), "/v1/responses", request)
				if rec.Code != http.StatusOK {
					t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				want := map[string]any{"effort": responsesEffort(t, testPrefix+"-thinking-"+level.Label)}
				if client.present {
					want["summary"] = "auto"
				}
				if got := proxy.sentBody(t)["reasoning"]; !reflect.DeepEqual(got, want) {
					t.Errorf("reasoning: want %v, got %v", want, got)
				}
			})
		}
	}

	// A reasoning member that is not an object is refused on every request, whatever the
	// virtual model.
	for _, model := range virtualModelNames(testPrefix, true) {
		for _, tt := range []struct {
			name  string
			value any
		}{
			{name: "JSON string", value: "auto"},
			{name: "JSON number", value: 50},
			{name: "JSON array", value: []any{"low"}},
			{name: "JSON boolean", value: true},
		} {
			t.Run("not an object/"+model+"/"+tt.name, func(t *testing.T) {
				proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"resp-1"}`)
				request := responsesBody(model)
				request["reasoning"] = tt.value
				rec := proxy.post(t, proxy.responses(), "/v1/responses", request)
				if rec.Code != http.StatusBadRequest {
					t.Errorf("status: want 400, got %d (body %s)", rec.Code, rec.Body.String())
				}
				proxy.assertNoBackendRequest(t)
			})
		}
	}
}

// TestResponsesForwardAndModelRewrite covers the forwarding of /v1/responses: the model
// swap, the effort and sampling members, the relay of backend errors, and the model name
// rewrite of a non-streaming success response.
func TestResponsesForwardAndModelRewrite(t *testing.T) {
	t.Run("request is forwarded with effort and sampling", func(t *testing.T) {
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"id":"resp-1","model":"`+testServedModel+`"}`)
		rec := proxy.post(t, proxy.responses(), "/v1/responses",
			map[string]any{"model": testPrefix + "-thinking-high", "input": "hello"})
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		want := map[string]any{
			"model":       testServedModel,
			"input":       "hello",
			"reasoning":   map[string]any{"effort": "61"},
			"temperature": 1.0,
			"top_p":       1.0,
		}
		if got := proxy.sentBody(t); !reflect.DeepEqual(got, want) {
			t.Errorf("backend request: want %v, got %v", want, got)
		}
	})

	t.Run("backend error is relayed", func(t *testing.T) {
		backend := newTestBackend(t, jsonResponder(http.StatusUnprocessableEntity, `{"error":"nope"}`,
			map[string]string{"X-Test": "kept", "Proxy-Authenticate": "Basic"}))
		proxy := newTestProxy(t, testConfig(), backend)
		rec := proxy.post(t, proxy.responses(), "/v1/responses", responsesBody(testPrefix))
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("status: want 422, got %d", rec.Code)
		}
		if got := rec.Body.String(); got != `{"error":"nope"}` {
			t.Errorf("body: want the backend body, got %q", got)
		}
		if got := rec.Header().Get("X-Test"); got != "kept" {
			t.Errorf("X-Test: want kept, got %q", got)
		}
		if got := rec.Header().Get("Proxy-Authenticate"); got != "" {
			t.Errorf("Proxy-Authenticate: want it removed, got %q", got)
		}
	})

	t.Run("non-streaming model is rewritten", func(t *testing.T) {
		backendResponse := `{"id":"resp-1","object":"response","created_at":1700000000,"status":"completed",` +
			`"model":"` + testServedModel + `","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}],` +
			`"usage":{"input_tokens":9,"output_tokens":2,"total_tokens":11}}`
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, backendResponse)
		rec := proxy.post(t, proxy.responses(), "/v1/responses", responsesBody(testPrefix+"-thinking-low"))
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

	t.Run("non-streaming response without a string model", func(t *testing.T) {
		backendResponse := `{"id":"resp-1","model":{"name":"odd"},"status":"completed"}`
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, backendResponse)
		rec := proxy.post(t, proxy.responses(), "/v1/responses", responsesBody(testPrefix))
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		if got := rec.Body.String(); got != backendResponse {
			t.Errorf("response: want the body unchanged %s, got %s", backendResponse, got)
		}
	})
}

// TestResponsesStreamRewrite covers the /v1/responses stream rewrite: a data line whose
// response object carries a string model is rewritten, and every other line is relayed
// unchanged and in order.
func TestResponsesStreamRewrite(t *testing.T) {
	virtualModel := testPrefix + "-thinking-minimal"
	events := []string{
		": keep-alive\n\n",
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"response\":{\"id\":\"resp-1\",\"model\":\"" + testServedModel + "\",\"status\":\"in_progress\"},\"delta\":\"hel\"}\n\n",
		"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-2\"}}\n\n",
		"data: {\"type\":\"response.completed\",\"value\":42}\n\n",
		"data: not json\n\n",
		"data: [DONE]\n\n",
	}
	backend := newTestBackend(t, sseResponder(events...))
	proxy := newTestProxy(t, testConfig(), backend)
	rec := proxy.post(t, proxy.responses(), "/v1/responses",
		map[string]any{"model": virtualModel, "input": "hello", "stream": true})
	if rec.Code != http.StatusOK {
		t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
	}

	relayed := sseEvents(rec.Body.String())
	if len(relayed) != len(events) {
		t.Fatalf("relayed %d events, want %d: %q", len(relayed), len(events), rec.Body.String())
	}
	if relayed[0] != ": keep-alive" {
		t.Errorf("comment: want %q, got %q", ": keep-alive", relayed[0])
	}
	for _, i := range []int{2, 3, 4, 5} {
		want := strings.TrimSuffix(events[i], "\n\n")
		if relayed[i] != want {
			t.Errorf("event %d: want %q, got %q", i, want, relayed[i])
		}
	}

	const prefix = "event: response.output_text.delta\ndata: "
	if !strings.HasPrefix(relayed[1], prefix) {
		t.Fatalf("rewritten event: want it to start with %q, got %q", prefix, relayed[1])
	}
	payload := decodeObject(t, strings.TrimPrefix(relayed[1], prefix))
	if payload["type"] != "response.output_text.delta" {
		t.Errorf("type: want response.output_text.delta, got %v", payload["type"])
	}
	if payload["delta"] != "hel" {
		t.Errorf("delta: want hel, got %v", payload["delta"])
	}
	if len(payload) != 3 {
		t.Errorf("payload members: want only type, response and delta, got %v", payload)
	}
	wantResponse := map[string]any{"id": "resp-1", "model": virtualModel, "status": "in_progress"}
	if !reflect.DeepEqual(payload["response"], wantResponse) {
		t.Errorf("response: want %v, got %v", wantResponse, payload["response"])
	}

	// A rewritten data line keeps the line terminator bytes the backend sent: the trailing
	// fragment of a stream that the backend left unterminated stays unterminated, and no
	// line feed is added or dropped.
	t.Run("a trailing data line keeps the terminator the backend sent", func(t *testing.T) {
		for _, terminator := range []struct {
			name string
			raw  string
		}{
			{name: "no terminator", raw: ""},
			{name: "one line feed", raw: "\n"},
		} {
			t.Run(terminator.name, func(t *testing.T) {
				first := "data: " + marshalJSONNoTest(map[string]any{
					"type":     "response.output_text.delta",
					"response": map[string]any{"id": "resp-1", "model": testServedModel},
				}) + "\n\n"
				tail := "data: " + marshalJSONNoTest(map[string]any{
					"type":     "response.output_text.delta",
					"response": map[string]any{"id": "resp-2", "model": testServedModel},
				}) + terminator.raw
				backend := newTestBackend(t, sseResponder(first, tail))
				proxy := newTestProxy(t, testConfig(), backend)
				rec := proxy.post(t, proxy.responses(), "/v1/responses",
					map[string]any{"model": virtualModel, "input": "hello", "stream": true})
				if rec.Code != http.StatusOK {
					t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				want := "data: " + marshalJSONNoTest(map[string]any{
					"type":     "response.output_text.delta",
					"response": map[string]any{"id": "resp-1", "model": virtualModel},
				}) + "\n\n" + "data: " + marshalJSONNoTest(map[string]any{
					"type":     "response.output_text.delta",
					"response": map[string]any{"id": "resp-2", "model": virtualModel},
				}) + terminator.raw
				if got := rec.Body.String(); got != want {
					t.Errorf("stream: want %q, got %q", want, got)
				}
			})
		}
	})
}
