package main

import (
	"net/http"
	"reflect"
	"testing"
)

// modelsEntry is the served model entry of a backend model list.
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

// fetchModels runs GET /v1/models against the proxy.
func fetchModels(t *testing.T, proxy *testProxy) (int, string, http.Header) {
	t.Helper()
	rec := proxy.send(t, proxy.models(), http.MethodGet, "/v1/models", nil, nil)
	return rec.Code, rec.Body.String(), rec.Header()
}

// modelsByID indexes the data entries of a /v1/models response by their id.
func modelsByID(t *testing.T, body string) map[string]map[string]any {
	t.Helper()
	data, isArray := decodeObject(t, body)["data"].([]any)
	if !isArray {
		t.Fatalf("data: want an array, got %s", body)
	}
	entries := make(map[string]map[string]any, len(data))
	for _, rawEntry := range data {
		entry, isObject := rawEntry.(map[string]any)
		if !isObject {
			t.Fatalf("data entry: want an object, got %v", rawEntry)
		}
		id, isString := entry["id"].(string)
		if !isString {
			t.Fatalf("data entry: want a string id, got %v", entry)
		}
		if _, duplicate := entries[id]; duplicate {
			t.Errorf("data entry %q appears twice", id)
		}
		entries[id] = entry
	}
	return entries
}

// TestModelsVirtualList covers the virtual model list: one entry per virtual model, cloned
// from the served model's entry, with every other top-level member left as it was.
func TestModelsVirtualList(t *testing.T) {
	servedEntry := servedModelEntry()
	backendBody := marshalJSONNoTest(map[string]any{
		"object": "list",
		"data": []any{
			servedEntry,
			map[string]any{"id": "another-served-model", "object": "model"},
		},
		"extra": map[string]any{"keep": true},
	})
	proxy := newJSONProxy(t, testConfig(), http.StatusOK, backendBody)
	status, body, headers := fetchModels(t, proxy)
	if status != http.StatusOK {
		t.Fatalf("status: want 200, got %d (body %s)", status, body)
	}
	if got := headers.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type: want application/json, got %q", got)
	}

	response := decodeObject(t, body)
	if got := response["object"]; got != "list" {
		t.Errorf("object: want list, got %v", got)
	}
	if !reflect.DeepEqual(response["extra"], map[string]any{"keep": true}) {
		t.Errorf("extra: want the backend member, got %v", response["extra"])
	}
	entries := modelsByID(t, body)
	virtualModels := virtualModelNames(testPrefix, true)
	if len(entries) != len(virtualModels) {
		t.Errorf("data: got %d entries, want %d (%v)", len(entries), len(virtualModels), virtualModels)
	}
	for _, virtualModel := range virtualModels {
		entry, present := entries[virtualModel]
		if !present {
			t.Errorf("data: missing entry %q", virtualModel)
			continue
		}
		want := make(map[string]any, len(servedEntry))
		for name, value := range servedEntry {
			want[name] = value
		}
		want["id"] = virtualModel
		if !reflect.DeepEqual(entry, want) {
			t.Errorf("entry %q: want %v, got %v", virtualModel, want, entry)
		}
	}
	if _, present := entries["another-served-model"]; present {
		t.Error("data: only the virtual models may be listed")
	}
}

// TestModelsReasoningAdaptation covers the reasoning object of the virtual model entries:
// the base model advertises the whole ladder and the midpoint, the instruct model
// advertises none, a thinking model advertises its own level, and the other members of the
// reasoning object are preserved.
func TestModelsReasoningAdaptation(t *testing.T) {
	servedReasoning := map[string]any{
		"supported_efforts": []any{"low", "high"},
		"default_effort":    "high",
		"summary":           "auto",
		"budget":            float64(2048),
	}
	reasoningEntry := func(reasoning any) map[string]any {
		entry := servedModelEntry()
		entry["reasoning"] = reasoning
		return entry
	}

	t.Run("object reasoning is adapted per model", func(t *testing.T) {
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, modelsBody(reasoningEntry(servedReasoning)))
		status, body, _ := fetchModels(t, proxy)
		if status != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", status, body)
		}
		entries := modelsByID(t, body)

		t.Run("base model", func(t *testing.T) {
			want := map[string]any{
				"supported_efforts": []any{"none", "minimal", "low", "medium", "high", "xhigh", "max"},
				"default_effort":    "medium",
				"summary":           "auto",
				"budget":            float64(2048),
			}
			if got := entries[testPrefix]["reasoning"]; !reflect.DeepEqual(got, want) {
				t.Errorf("reasoning: want %v, got %v", want, got)
			}
		})
		t.Run("instruct model has none", func(t *testing.T) {
			if got, present := entries[testPrefix+"-instruct"]["reasoning"]; present {
				t.Errorf("reasoning: want it absent, got %v", got)
			}
		})
		for _, level := range testLadder {
			t.Run("thinking-"+level.Label, func(t *testing.T) {
				want := map[string]any{
					"supported_efforts": []any{level.Label},
					"default_effort":    level.Label,
					"summary":           "auto",
					"budget":            float64(2048),
				}
				entry := entries[testPrefix+"-thinking-"+level.Label]
				if got := entry["reasoning"]; !reflect.DeepEqual(got, want) {
					t.Errorf("reasoning: want %v, got %v", want, got)
				}
				// The other members of the entry stay cloned from the served model.
				if entry["max_model_len"] != float64(163840) {
					t.Errorf("max_model_len: want the served model value, got %v", entry["max_model_len"])
				}
			})
		}
	})

	t.Run("no reasoning member is added when the backend has none", func(t *testing.T) {
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, modelsBody(servedModelEntry()))
		status, body, _ := fetchModels(t, proxy)
		if status != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", status, body)
		}
		for model, entry := range modelsByID(t, body) {
			if got, present := entry["reasoning"]; present {
				t.Errorf("entry %q: reasoning must stay absent, got %v", model, got)
			}
		}
	})

	t.Run("a reasoning member that is not an object is copied unchanged", func(t *testing.T) {
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, modelsBody(reasoningEntry("no-reasoning-object")))
		status, body, _ := fetchModels(t, proxy)
		if status != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", status, body)
		}
		for model, entry := range modelsByID(t, body) {
			if got := entry["reasoning"]; got != "no-reasoning-object" {
				t.Errorf("entry %q: reasoning: want it copied unchanged, got %v", model, got)
			}
		}
	})
}

// TestModelsMirrorDuplicate covers the duplicated models member: a backend that lists its
// models under models as well keeps a copy of the adapted list, and a backend without it
// gets none.
func TestModelsMirrorDuplicate(t *testing.T) {
	t.Run("backend has a models member", func(t *testing.T) {
		body := marshalJSONNoTest(map[string]any{
			"object": "list",
			"data":   []any{servedModelEntry()},
			"models": []any{servedModelEntry()},
		})
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, body)
		status, responseBody, _ := fetchModels(t, proxy)
		if status != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", status, responseBody)
		}
		response := decodeObject(t, responseBody)
		if !reflect.DeepEqual(response["models"], response["data"]) {
			t.Errorf("models: want a copy of data, got %v versus %v", response["models"], response["data"])
		}
	})

	t.Run("backend has no models member", func(t *testing.T) {
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, modelsBody(servedModelEntry()))
		status, responseBody, _ := fetchModels(t, proxy)
		if status != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", status, responseBody)
		}
		if got, present := decodeObject(t, responseBody)["models"]; present {
			t.Errorf("models: want it absent, got %v", got)
		}
	})
}

// TestModelsEdgeCases covers the degenerate backend model lists: an empty or missing data
// member relayed as it is, a body that is not a JSON object answered with HTTP 500, and a
// served model the backend does not list answered with HTTP 502.
func TestModelsEdgeCases(t *testing.T) {
	t.Run("relayed unchanged", func(t *testing.T) {
		bodies := []struct {
			name string
			body string
		}{
			{name: "no data member", body: `{"object":"list"}`},
			{name: "empty data array", body: `{"object":"list","data":[]}`},
			{name: "data that is not an array", body: `{"object":"list","data":{"id":"odd"}}`},
		}
		for _, tt := range bodies {
			t.Run(tt.name, func(t *testing.T) {
				proxy := newJSONProxy(t, testConfig(), http.StatusOK, tt.body)
				status, body, _ := fetchModels(t, proxy)
				if status != http.StatusOK {
					t.Errorf("status: want the backend status 200, got %d", status)
				}
				if body != tt.body {
					t.Errorf("body: want the backend body unchanged %s, got %s", tt.body, body)
				}
			})
		}
	})

	t.Run("body that is not a JSON object answers 500", func(t *testing.T) {
		bodies := []struct {
			name string
			body string
		}{
			{name: "not JSON", body: `not json`},
			{name: "JSON array", body: `[{"id":"a"}]`},
			{name: "JSON null", body: `null`},
			{name: "JSON string", body: `"a string"`},
		}
		for _, tt := range bodies {
			t.Run(tt.name, func(t *testing.T) {
				proxy := newJSONProxy(t, testConfig(), http.StatusOK, tt.body)
				status, body, _ := fetchModels(t, proxy)
				if status != http.StatusInternalServerError {
					t.Errorf("status: want 500, got %d (body %s)", status, body)
				}
			})
		}
	})

	t.Run("served model missing from the backend list answers 502", func(t *testing.T) {
		proxy := newJSONProxy(t, testConfig(), http.StatusOK,
			modelsBody(map[string]any{"id": "another-model", "object": "model"}))
		status, body, _ := fetchModels(t, proxy)
		if status != http.StatusBadGateway {
			t.Errorf("status: want 502, got %d (body %s)", status, body)
		}
	})
}
