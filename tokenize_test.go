package main

import (
	"net/http"
	"reflect"
	"testing"
)

// TestTokenizeMessagesForm covers a /tokenize request that names a virtual model and
// carries a messages array: it receives the model swap, the effort and reasoning transforms
// of a chat request, and the backend response is relayed with its status, body and headers.
func TestTokenizeMessagesForm(t *testing.T) {
	t.Run("request transforms", func(t *testing.T) {
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"count":7,"tokens":[1,2,3,4,5,6,7]}`)
		request := map[string]any{
			"model":            testPrefix,
			"reasoning_effort": "low",
			"enable_thinking":  true,
			"thinking":         true,
			"temperature":      0.3,
			"max_tokens":       float64(32),
			"messages": []any{
				map[string]any{"role": "user", "content": "hello"},
				map[string]any{"role": "assistant", "content": "hi", "reasoning_content": "because"},
			},
			"chat_template_kwargs": map[string]any{
				"reasoning_effort": "max",
				"enable_thinking":  false,
				"thinking":         true,
				"custom":           "kept",
			},
		}
		rec := proxy.post(t, proxy.tokenize(), "/tokenize", request)
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		want := map[string]any{
			"model":       testServedModel,
			"temperature": 0.3,
			"max_tokens":  float64(32),
			"messages": []any{
				map[string]any{"role": "user", "content": "hello"},
				map[string]any{"role": "assistant", "content": "hi", "reasoning_content": "because", "reasoning": "because"},
			},
			"chat_template_kwargs": map[string]any{"reasoning_effort": float64(27), "custom": "kept"},
		}
		if got := proxy.sentBody(t); !reflect.DeepEqual(got, want) {
			t.Errorf("backend request: want %v, got %v", want, got)
		}
	})

	t.Run("fixed model effort", func(t *testing.T) {
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"count":7}`)
		rec := proxy.post(t, proxy.tokenize(), "/tokenize", map[string]any{
			"model":            testPrefix + "-thinking-xhigh",
			"reasoning_effort": "bogus",
			"messages":         []any{},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		want := map[string]any{
			"model":                testServedModel,
			"messages":             []any{},
			"chat_template_kwargs": map[string]any{"reasoning_effort": float64(84)},
		}
		if got := proxy.sentBody(t); !reflect.DeepEqual(got, want) {
			t.Errorf("backend request: want %v, got %v", want, got)
		}
	})

	t.Run("response is relayed", func(t *testing.T) {
		backendResponse := `{"count":7,"max_model_len":163840,"tokens":[1,2,3,4,5,6,7]}`
		backend := newTestBackend(t, jsonResponder(http.StatusOK, backendResponse,
			map[string]string{"X-Test": "kept", "Proxy-Authenticate": "Basic"}))
		proxy := newTestProxy(t, testConfig(), backend)
		rec := proxy.post(t, proxy.tokenize(), "/tokenize", map[string]any{
			"model":    testPrefix,
			"messages": []any{},
		})
		if rec.Code != http.StatusOK {
			t.Errorf("status: want 200, got %d", rec.Code)
		}
		if got := rec.Body.String(); got != backendResponse {
			t.Errorf("body: want the backend body %s, got %s", backendResponse, got)
		}
		if got := rec.Header().Get("X-Test"); got != "kept" {
			t.Errorf("X-Test: want kept, got %q", got)
		}
		if got := rec.Header().Get("Proxy-Authenticate"); got != "" {
			t.Errorf("Proxy-Authenticate: want it removed, got %q", got)
		}
	})

	t.Run("a message with reasoning is mirrored both ways", func(t *testing.T) {
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"count":1}`)
		rec := proxy.post(t, proxy.tokenize(), "/tokenize", map[string]any{
			"model":    testPrefix + "-instruct",
			"messages": []any{map[string]any{"role": "assistant", "reasoning": "because"}},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		want := []any{map[string]any{"role": "assistant", "reasoning": "because", "reasoning_content": "because"}}
		if got := proxy.sentBody(t)["messages"]; !reflect.DeepEqual(got, want) {
			t.Errorf("messages: want %v, got %v", want, got)
		}
	})
}

// TestTokenizeRawForms covers the /tokenize requests that are not a messages form, and the
// ones without a model name: only the model swap is applied, and the backend response is
// relayed with its status, body and headers.
func TestTokenizeRawForms(t *testing.T) {
	unchanged := []struct {
		name    string
		request map[string]any
		want    map[string]any
	}{
		{
			name: "raw prompt with a virtual model",
			request: map[string]any{
				"model":              testPrefix + "-thinking-low",
				"prompt":             "raw prompt tokenization applies no chat template",
				"add_special_tokens": false,
				// A raw request carries no messages array, so neither the effort rules nor
				// the chat_template_kwargs check apply to it.
				"reasoning_effort":     "bogus",
				"chat_template_kwargs": "not-a-map",
				"temperature":          0.3,
			},
			want: map[string]any{
				"model":                testServedModel,
				"prompt":               "raw prompt tokenization applies no chat template",
				"add_special_tokens":   false,
				"reasoning_effort":     "bogus",
				"chat_template_kwargs": "not-a-map",
				"temperature":          0.3,
			},
		},
		{
			name: "messages that are not an array",
			request: map[string]any{
				"model":    testPrefix,
				"messages": "hello",
				"prompt":   "hi",
			},
			want: map[string]any{
				"model":    testServedModel,
				"messages": "hello",
				"prompt":   "hi",
			},
		},
		{
			name: "no model member",
			request: map[string]any{
				"prompt":           "hello",
				"reasoning_effort": "bogus",
			},
			want: map[string]any{
				"model":            testServedModel,
				"prompt":           "hello",
				"reasoning_effort": "bogus",
			},
		},
		{
			name: "empty model member",
			request: map[string]any{
				"model":                "",
				"messages":             []any{map[string]any{"role": "user", "content": "hello"}},
				"reasoning_effort":     "bogus",
				"chat_template_kwargs": map[string]any{"reasoning_effort": "max", "custom": "kept"},
			},
			want: map[string]any{
				"model":                testServedModel,
				"messages":             []any{map[string]any{"role": "user", "content": "hello"}},
				"reasoning_effort":     "bogus",
				"chat_template_kwargs": map[string]any{"reasoning_effort": "max", "custom": "kept"},
			},
		},
	}

	for _, tt := range unchanged {
		t.Run(tt.name, func(t *testing.T) {
			proxy := newJSONProxy(t, testConfig(), http.StatusOK, `{"count":3}`)
			rec := proxy.post(t, proxy.tokenize(), "/tokenize", tt.request)
			if rec.Code != http.StatusOK {
				t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
			}
			if got := proxy.sentBody(t); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("backend request: want %v, got %v", tt.want, got)
			}
		})
	}

	t.Run("response is relayed with its status", func(t *testing.T) {
		backendResponse := `{"error":"raw string tokenizer only"}`
		backend := newTestBackend(t, jsonResponder(http.StatusBadRequest, backendResponse,
			map[string]string{"X-Test": "kept", "Proxy-Authenticate": "Basic"}))
		proxy := newTestProxy(t, testConfig(), backend)
		rec := proxy.post(t, proxy.tokenize(), "/tokenize", map[string]any{
			"model":    testPrefix,
			"messages": []any{},
		})
		if rec.Code != http.StatusBadRequest {
			t.Errorf("status: want 400, got %d", rec.Code)
		}
		if got := rec.Body.String(); got != backendResponse {
			t.Errorf("body: want the backend body %s, got %s", backendResponse, got)
		}
		if got := rec.Header().Get("X-Test"); got != "kept" {
			t.Errorf("X-Test: want kept, got %q", got)
		}
		if got := rec.Header().Get("Proxy-Authenticate"); got != "" {
			t.Errorf("Proxy-Authenticate: want it removed, got %q", got)
		}
	})
}
