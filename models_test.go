package main

import (
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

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
// from the served model's entry, the other models the backend lists kept as they came, and
// every other top-level member left as it was.
func TestModelsVirtualList(t *testing.T) {
	servedEntry := servedModelEntry()
	otherEntry := map[string]any{"id": "another-served-model", "object": "model"}
	backendBody := marshalJSONNoTest(map[string]any{
		"object": "list",
		"data": []any{
			servedEntry,
			otherEntry,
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
	if len(entries) != len(virtualModels)+1 {
		t.Errorf("data: got %d entries, want the %d virtual models and the other backend model (%v)",
			len(entries), len(virtualModels), virtualModels)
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
	if got := entries["another-served-model"]; !reflect.DeepEqual(got, otherEntry) {
		t.Errorf("entry %q: want the backend entry unchanged %v, got %v",
			"another-served-model", otherEntry, got)
	}

	// The served entry is read from the backend models array when the backend sends one,
	// and from its data array otherwise.
	t.Run("the models array is the reference list", func(t *testing.T) {
		servedEntry := servedModelEntry()
		servedEntry["max_model_len"] = float64(4096)
		otherEntry := map[string]any{"id": "another-served-model", "max_model_len": float64(2)}
		backendBody := marshalJSONNoTest(map[string]any{
			"object": "list",
			"models": []any{
				servedEntry,
				otherEntry,
			},
			"data": []any{
				map[string]any{"id": "not-the-served-model", "object": "model", "max_model_len": float64(1)},
			},
		})
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, backendBody)
		status, body, _ := fetchModels(t, proxy)
		if status != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", status, body)
		}

		entries := modelsByID(t, body)
		virtualModels := virtualModelNames(testPrefix, true)
		if len(entries) != len(virtualModels)+1 {
			t.Errorf("data: got %d entries, want the %d virtual models and the other backend model (%v)",
				len(entries), len(virtualModels), virtualModels)
		}
		for _, virtualModel := range virtualModels {
			entry, present := entries[virtualModel]
			if !present {
				t.Errorf("data: missing entry %q", virtualModel)
				continue
			}
			// The entry is cloned from the models reference list, not from data.
			if got := entry["max_model_len"]; got != float64(4096) {
				t.Errorf("entry %q: max_model_len: want 4096 from the models reference, got %v", virtualModel, got)
			}
		}
		// The other entry of the reference list is kept; an entry only the data array lists
		// is not part of the list the proxy answers with.
		if got := entries["another-served-model"]; !reflect.DeepEqual(got, otherEntry) {
			t.Errorf("entry %q: want the backend entry unchanged %v, got %v",
				"another-served-model", otherEntry, got)
		}
		if _, present := entries["not-the-served-model"]; present {
			t.Error("data: an entry the reference list does not hold may not be listed")
		}
		response := decodeObject(t, body)
		if !reflect.DeepEqual(response["models"], response["data"]) {
			t.Errorf("models: want a copy of data, got %v versus %v", response["models"], response["data"])
		}
	})

	t.Run("a models member that is not an array falls back to data", func(t *testing.T) {
		servedEntry := servedModelEntry()
		servedEntry["max_model_len"] = float64(8192)
		backendBody := marshalJSONNoTest(map[string]any{
			"object": "list",
			"data":   []any{servedEntry},
			"models": "not an array",
		})
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, backendBody)
		status, body, _ := fetchModels(t, proxy)
		if status != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", status, body)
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
			if got := entry["max_model_len"]; got != float64(8192) {
				t.Errorf("entry %q: max_model_len: want 8192 from the data reference, got %v", virtualModel, got)
			}
		}
		// The backend sent a models member, so the proxy response carries one too.
		response := decodeObject(t, body)
		if !reflect.DeepEqual(response["models"], response["data"]) {
			t.Errorf("models: want a copy of data, got %v versus %v", response["models"], response["data"])
		}
	})

	// The model list is always fetched from the backend's own /v1/models, whatever
	// spelling of the path the client used to reach the handler.
	t.Run("the backend is asked for its own /v1/models", func(t *testing.T) {
		for _, sent := range []string{"/v1/models", "/v1/%6Dodels", "/v1/mode%6Cs"} {
			t.Run(sent, func(t *testing.T) {
				proxy := newJSONProxy(t, testConfig(), http.StatusOK, modelsBody(servedModelEntry()))
				rec := proxy.send(t, proxy.models(), http.MethodGet, sent, nil, nil)
				if rec.Code != http.StatusOK {
					t.Fatalf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
				}
				if got := proxy.backend.last(t).EscapedPath; got != "/v1/models" {
					t.Errorf("backend path: want %q, got %q", "/v1/models", got)
				}
			})
		}
	})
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

	t.Run("the served entry is read from a models-only body", func(t *testing.T) {
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, marshalJSONNoTest(map[string]any{
			"object": "list",
			"models": []any{reasoningEntry(servedReasoning)},
		}))
		status, body, _ := fetchModels(t, proxy)
		if status != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", status, body)
		}
		entries := modelsByID(t, body)
		want := map[string]any{
			"supported_efforts": []any{"none", "minimal", "low", "medium", "high", "xhigh", "max"},
			"default_effort":    "medium",
			"summary":           "auto",
			"budget":            float64(2048),
		}
		if got := entries[testPrefix]["reasoning"]; !reflect.DeepEqual(got, want) {
			t.Errorf("base model reasoning: want %v, got %v", want, got)
		}
		if got, present := entries[testPrefix+"-instruct"]["reasoning"]; present {
			t.Errorf("instruct model reasoning: want it absent, got %v", got)
		}
		level := testLadder[0]
		wantThinking := map[string]any{
			"supported_efforts": []any{level.Label},
			"default_effort":    level.Label,
			"summary":           "auto",
			"budget":            float64(2048),
		}
		thinking := entries[testPrefix+"-thinking-"+level.Label]
		if got := thinking["reasoning"]; !reflect.DeepEqual(got, wantThinking) {
			t.Errorf("thinking-%s reasoning: want %v, got %v", level.Label, wantThinking, got)
		}
		if thinking["max_model_len"] != float64(163840) {
			t.Errorf("max_model_len: want the served model value, got %v", thinking["max_model_len"])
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

	// The models member is rewritten to the virtual entries whatever the backend listed in
	// it: a models-only body and a models array alongside an empty data array are both
	// enriched from the models array.
	t.Run("backend has a models member and no data member", func(t *testing.T) {
		body := marshalJSONNoTest(map[string]any{
			"object": "list",
			"models": []any{servedModelEntry()},
		})
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, body)
		status, responseBody, _ := fetchModels(t, proxy)
		if status != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", status, responseBody)
		}
		response := decodeObject(t, responseBody)
		entries := modelsByID(t, responseBody)
		for _, virtualModel := range virtualModelNames(testPrefix, true) {
			if _, present := entries[virtualModel]; !present {
				t.Errorf("data: missing virtual entry %q", virtualModel)
			}
		}
		if !reflect.DeepEqual(response["models"], response["data"]) {
			t.Errorf("models: want a copy of data, got %v versus %v", response["models"], response["data"])
		}
	})

	t.Run("backend has a models array and an empty data array", func(t *testing.T) {
		body := marshalJSONNoTest(map[string]any{
			"object": "list",
			"data":   []any{},
			"models": []any{servedModelEntry()},
		})
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, body)
		status, responseBody, _ := fetchModels(t, proxy)
		if status != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", status, responseBody)
		}
		response := decodeObject(t, responseBody)
		entries := modelsByID(t, responseBody)
		virtualModels := virtualModelNames(testPrefix, true)
		if len(entries) != len(virtualModels) {
			t.Errorf("data: got %d entries, want %d (%v)", len(entries), len(virtualModels), virtualModels)
		}
		for _, virtualModel := range virtualModels {
			if _, present := entries[virtualModel]; !present {
				t.Errorf("data: missing virtual entry %q", virtualModel)
			}
		}
		if !reflect.DeepEqual(response["models"], response["data"]) {
			t.Errorf("models: want a copy of data, got %v versus %v", response["models"], response["data"])
		}
	})

	t.Run("backend has a non-array models member and an array data member", func(t *testing.T) {
		body := marshalJSONNoTest(map[string]any{
			"object": "list",
			"data":   []any{servedModelEntry()},
			"models": map[string]any{"id": "not-an-array"},
		})
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, body)
		status, responseBody, _ := fetchModels(t, proxy)
		if status != http.StatusOK {
			t.Fatalf("status: want 200, got %d (body %s)", status, responseBody)
		}
		response := decodeObject(t, responseBody)
		entries := modelsByID(t, responseBody)
		for _, virtualModel := range virtualModelNames(testPrefix, true) {
			if _, present := entries[virtualModel]; !present {
				t.Errorf("data: missing virtual entry %q", virtualModel)
			}
		}
		if !reflect.DeepEqual(response["models"], response["data"]) {
			t.Errorf("models: want a copy of data, got %v versus %v", response["models"], response["data"])
		}
	})
}

// TestModelsEdgeCases covers the degenerate backend model lists: an empty or missing
// reference list relayed as it is, a body that is not a JSON object answered with HTTP 500,
// and a list without the served model relayed as it is rather than answered with an error.
func TestModelsEdgeCases(t *testing.T) {
	t.Run("relayed unchanged", func(t *testing.T) {
		bodies := []struct {
			name string
			body string
		}{
			{name: "no data member", body: `{"object":"list"}`},
			{name: "empty data array", body: `{"object":"list","data":[]}`},
			{name: "data that is not an array", body: `{"object":"list","data":{"id":"odd"}}`},
			{name: "no data member and a models member that is not an array", body: `{"object":"list","models":"odd"}`},
			{name: "empty models array and no data member", body: `{"object":"list","models":[]}`},
			{
				name: "empty models array with a populated data array",
				body: `{"object":"list","data":[{"id":"` + testServedModel + `","object":"model"}],"models":[]}`,
			},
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

	// A list without the served model has no entry to clone the virtual models from: the
	// backend's own answer is relayed as it came, with no virtual entry added to it.
	t.Run("served model missing from the backend list is relayed unchanged", func(t *testing.T) {
		backendBody := modelsBody(map[string]any{"id": "another-model", "object": "model"})
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, backendBody)
		status, body, _ := fetchModels(t, proxy)
		if status != http.StatusOK {
			t.Errorf("status: want the backend status 200, got %d (body %s)", status, body)
		}
		if body != backendBody {
			t.Errorf("body: want the backend body unchanged %s, got %s", backendBody, body)
		}
	})

	// The served entry is looked up in the models reference list when the backend sends
	// one, so a data array that has it does not save a missing models entry: the list the
	// proxy would answer with is the reference list, and it holds no entry to clone.
	t.Run("served model missing from the models reference list is relayed unchanged", func(t *testing.T) {
		backendBody := marshalJSONNoTest(map[string]any{
			"object": "list",
			"data":   []any{servedModelEntry()},
			"models": []any{map[string]any{"id": "another-model", "object": "model"}},
		})
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, backendBody)
		status, responseBody, _ := fetchModels(t, proxy)
		if status != http.StatusOK {
			t.Errorf("status: want the backend status 200, got %d (body %s)", status, responseBody)
		}
		if responseBody != backendBody {
			t.Errorf("body: want the backend body unchanged %s, got %s", backendBody, responseBody)
		}
	})

	t.Run("served model missing from a models-only body is relayed unchanged", func(t *testing.T) {
		backendBody := marshalJSONNoTest(map[string]any{
			"object": "list",
			"models": []any{map[string]any{"id": "another-model", "object": "model"}},
		})
		proxy := newJSONProxy(t, testConfig(), http.StatusOK, backendBody)
		status, responseBody, _ := fetchModels(t, proxy)
		if status != http.StatusOK {
			t.Errorf("status: want the backend status 200, got %d (body %s)", status, responseBody)
		}
		if responseBody != backendBody {
			t.Errorf("body: want the backend body unchanged %s, got %s", backendBody, responseBody)
		}
	})
}

// TestModelsKeepsOtherModels covers the other models a backend lists beside the served one:
// each served-model entry is replaced in place by the virtual models, cloned from it, and
// every other entry is kept unchanged in the same relative order — before, between and after
// the served entries. The models member mirrors data when the backend sent one, and the other
// top-level members are left as they were.
func TestModelsKeepsOtherModels(t *testing.T) {
	before := map[string]any{"id": "Qwen/Qwen3-8B", "object": "model", "max_model_len": float64(32768)}
	between := map[string]any{"id": "meta-llama/Llama-3-8B", "object": "model", "owned_by": "vllm"}
	after := map[string]any{"id": "text-embedding-model", "object": "model", "created": float64(1700000001)}
	servedEntry := servedModelEntry()
	virtualModels := virtualModelNames(testPrefix, true)

	// wantOrder is the order the proxy answers with: every other entry stays where the
	// backend put it, and the served entry becomes the virtual models in the registry order.
	wantOrder := func(otherEntries []map[string]any, servedPositions map[int]bool) []string {
		order := make([]string, 0, len(otherEntries)+len(virtualModels))
		next := 0
		for position := 0; position < len(otherEntries)+len(servedPositions); position++ {
			if servedPositions[position] {
				order = append(order, virtualModels...)
				continue
			}
			order = append(order, otherEntries[next]["id"].(string))
			next++
		}
		return order
	}

	for _, tt := range []struct {
		name string
		// backendList is the reference list as the backend sends it.
		backendList []any
		// others are the entries of the reference list that are not the served model, in
		// the order they appear in it.
		others []map[string]any
		// servedAt says which positions of the reference list hold the served model.
		servedAt map[int]bool
		// mirror says whether the backend also lists its models under a models member.
		mirror bool
	}{
		{
			name:        "other models before, between and after the served entries",
			backendList: []any{before, servedEntry, between, servedModelEntry(), after},
			others:      []map[string]any{before, between, after},
			servedAt:    map[int]bool{1: true, 3: true},
			mirror:      true,
		},
		{
			name:        "a data-only body",
			backendList: []any{before, servedEntry, after},
			others:      []map[string]any{before, after},
			servedAt:    map[int]bool{1: true},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := map[string]any{"object": "list", "data": tt.backendList, "extra": map[string]any{"keep": true}}
			if tt.mirror {
				body["models"] = tt.backendList
			}
			proxy := newJSONProxy(t, testConfig(), http.StatusOK, marshalJSONNoTest(body))
			status, responseBody, _ := fetchModels(t, proxy)
			if status != http.StatusOK {
				t.Fatalf("status: want 200, got %d (body %s)", status, responseBody)
			}

			// The order is that of the reference list, the virtual models taking the place
			// of each served entry: an entry the backend lists twice gives every virtual
			// model twice, which the order tells.
			wantIDs := wantOrder(tt.others, tt.servedAt)
			if got := modelIDsInOrder(t, responseBody); !reflect.DeepEqual(got, wantIDs) {
				t.Errorf("data order:\nwant %v\ngot  %v", wantIDs, got)
			}
			// entriesByID indexes the data entries by id, keeping the first of a repeated
			// one: a list of the served entry twice carries every virtual model twice.
			data, isArray := decodeObject(t, responseBody)["data"].([]any)
			if !isArray {
				t.Fatalf("data: want an array, got %s", responseBody)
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
				if _, seen := entries[id]; !seen {
					entries[id] = entry
				}
			}
			// Every other entry is copied unchanged.
			for _, other := range tt.others {
				id := other["id"].(string)
				if got := entries[id]; !reflect.DeepEqual(got, other) {
					t.Errorf("entry %q: want the backend entry unchanged %v, got %v", id, other, got)
				}
			}
			// Each served entry became one entry per virtual model, cloned from it.
			for _, virtualModel := range virtualModels {
				entry, present := entries[virtualModel]
				if !present {
					t.Errorf("data: missing entry %q", virtualModel)
					continue
				}
				if got := entry["max_model_len"]; got != servedEntry["max_model_len"] {
					t.Errorf("entry %q: max_model_len: want the served model value %v, got %v",
						virtualModel, servedEntry["max_model_len"], got)
				}
			}

			response := decodeObject(t, responseBody)
			if !reflect.DeepEqual(response["extra"], map[string]any{"keep": true}) {
				t.Errorf("extra: want the backend member unchanged, got %v", response["extra"])
			}
			models, hasModels := response["models"]
			if tt.mirror {
				if !hasModels {
					t.Errorf("models: want the copy of data the backend mirrors, got none")
				} else if !reflect.DeepEqual(models, response["data"]) {
					t.Errorf("models: want a copy of data, got %v versus %v", models, response["data"])
				}
			} else if hasModels {
				t.Errorf("models: want it absent, the backend sent none, got %v", models)
			}
		})
	}
}

// TestModelsMissingServedModel covers a backend /v1/models answer whose reference list holds
// no entry of the served model: the proxy relays it as it came — status, headers with the
// hop-by-hop ones removed and body bytes — with no virtual entry and no error of its own. A
// body over the cap of the bodies the proxy reads into memory is answered with HTTP 502
// before that relay, the cap outranking it.
func TestModelsMissingServedModel(t *testing.T) {
	backendBody := marshalJSONNoTest(map[string]any{
		"object": "list",
		"data": []any{
			map[string]any{"id": "Qwen/Qwen3-8B", "object": "model", "max_model_len": float64(32768)},
			map[string]any{"id": "meta-llama/Llama-3-8B", "object": "model"},
		},
		"extra": map[string]any{"keep": true},
	})

	backend := newTestBackend(t, jsonResponder(http.StatusOK, backendBody,
		map[string]string{"X-Test": "kept", "Proxy-Authenticate": "Basic"}))
	proxy := newTestProxy(t, testConfig(), backend)
	rec := proxy.send(t, proxy.models(), http.MethodGet, "/v1/models", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status: want the backend status 200, got %d (body %s)", rec.Code, rec.Body.String())
	}
	if got := rec.Body.String(); got != backendBody {
		t.Errorf("body: want the backend body unchanged %s, got %s", backendBody, got)
	}
	if got := rec.Header().Get("X-Test"); got != "kept" {
		t.Errorf("X-Test: want kept, got %q", got)
	}
	if got := rec.Header().Get("Proxy-Authenticate"); got != "" {
		t.Errorf("Proxy-Authenticate: want the hop-by-hop header removed, got %q", got)
	}
	// No virtual entry is added to a list that has no served entry to clone one from.
	if entries := modelsByID(t, rec.Body.String()); len(entries) != 2 {
		t.Errorf("data: want only the 2 backend models, got %v", entries)
	}

	// The cap of the bodies the proxy reads into memory is applied before the relay: a list
	// without the served model that is over it is answered 502, with no part of it forwarded.
	t.Run("a list without the served model over the cap answers 502", func(t *testing.T) {
		const limit = 64
		overCapBody := `{"data":[{"id":"another-model","pad":"` + strings.Repeat("x", limit) + `"}]}`
		client := &http.Client{Transport: responseTransport{
			status: http.StatusOK,
			header: http.Header{"Content-Type": []string{"application/json"}},
			body:   func() io.ReadCloser { return io.NopCloser(strings.NewReader(overCapBody)) },
		}}
		proxy := newClientProxy(t, testConfig(), client, "http://backend.test")
		proxy.limits.response = limit
		rec := proxy.send(t, proxy.models(), http.MethodGet, "/v1/models", nil, nil)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status: want 502, got %d (body %s)", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "another-model") {
			t.Errorf("body: want no part of the backend body, got %s", rec.Body.String())
		}
	})
}

// modelIDsInOrder returns the ids of the data entries of a /v1/models response, in the order
// the response lists them.
func modelIDsInOrder(t *testing.T, body string) []string {
	t.Helper()
	data, isArray := decodeObject(t, body)["data"].([]any)
	if !isArray {
		t.Fatalf("data: want an array, got %s", body)
	}
	ids := make([]string, 0, len(data))
	for _, rawEntry := range data {
		entry, isObject := rawEntry.(map[string]any)
		if !isObject {
			t.Fatalf("data entry: want an object, got %v", rawEntry)
		}
		id, isString := entry["id"].(string)
		if !isString {
			t.Fatalf("data entry: want a string id, got %v", entry)
		}
		ids = append(ids, id)
	}
	return ids
}

// TestModelsOrder covers the order of the data entries of /v1/models: the virtual models as
// the registry lists them, the base model first, then the instruct model, then one thinking
// model per effort level in ascending order.
func TestModelsOrder(t *testing.T) {
	proxy := newJSONProxy(t, testConfig(), http.StatusOK, modelsBody(servedModelEntry()))
	status, body, _ := fetchModels(t, proxy)
	if status != http.StatusOK {
		t.Fatalf("status: want 200, got %d (body %s)", status, body)
	}
	want := []string{
		testPrefix,
		testPrefix + "-instruct",
		testPrefix + "-thinking-minimal",
		testPrefix + "-thinking-low",
		testPrefix + "-thinking-medium",
		testPrefix + "-thinking-high",
		testPrefix + "-thinking-xhigh",
		testPrefix + "-thinking-max",
	}
	if got := modelIDsInOrder(t, body); !reflect.DeepEqual(got, want) {
		t.Errorf("data order:\nwant %v\ngot  %v", want, got)
	}
}

// TestModelsHead covers a HEAD request on /v1/models: the router hands it to the handler as
// it hands it a GET, the request is forwarded with its method, and the backend's answer is
// relayed with its status and its headers, hop-by-hop headers removed, and no body of the
// proxy's own.
func TestModelsHead(t *testing.T) {
	t.Run("a bodiless 200 is relayed", func(t *testing.T) {
		backend := newTestBackend(t, func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "1234")
			w.Header().Set("X-Test", "kept")
			w.Header().Set("Proxy-Authenticate", "Basic")
			w.WriteHeader(http.StatusOK)
		})
		proxy := newTestProxy(t, testConfig(), backend)
		rec := proxy.send(t, proxy.mux(), http.MethodHead, "/v1/models", nil, nil)
		if rec.Code != http.StatusOK {
			t.Errorf("status: want 200, got %d (body %s)", rec.Code, rec.Body.String())
		}
		if got := rec.Body.String(); got != "" {
			t.Errorf("body: want none, got %q", got)
		}
		if got := rec.Header().Get("X-Test"); got != "kept" {
			t.Errorf("X-Test: want kept, got %q", got)
		}
		if got := rec.Header().Get("Content-Length"); got != "1234" {
			t.Errorf("Content-Length: want the backend value kept, got %q", got)
		}
		if got := rec.Header().Get("Proxy-Authenticate"); got != "" {
			t.Errorf("Proxy-Authenticate: want the hop-by-hop header removed, got %q", got)
		}
		received := backend.last(t)
		if received.Method != http.MethodHead {
			t.Errorf("method: want HEAD forwarded, got %s", received.Method)
		}
		if received.Path != "/v1/models" {
			t.Errorf("path: want /v1/models, got %s", received.Path)
		}
	})

	t.Run("a backend error status is relayed", func(t *testing.T) {
		backend := newTestBackend(t, func(w http.ResponseWriter) {
			w.Header().Set("X-Test", "kept")
			w.Header().Set("Proxy-Authenticate", "Basic")
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		proxy := newTestProxy(t, testConfig(), backend)
		rec := proxy.send(t, proxy.mux(), http.MethodHead, "/v1/models", nil, nil)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("status: want the backend status 503, got %d", rec.Code)
		}
		if got := rec.Body.String(); got != "" {
			t.Errorf("body: want none, got %q", got)
		}
		if got := rec.Header().Get("X-Test"); got != "kept" {
			t.Errorf("X-Test: want kept, got %q", got)
		}
		if got := rec.Header().Get("Proxy-Authenticate"); got != "" {
			t.Errorf("Proxy-Authenticate: want the hop-by-hop header removed, got %q", got)
		}
	})

	t.Run("an upstream failure answers 502", func(t *testing.T) {
		client := &http.Client{Transport: failingTransport{err: errors.New("transport broke")}}
		proxy := newClientProxy(t, testConfig(), client, "http://backend.test")
		rec := proxy.send(t, proxy.mux(), http.MethodHead, "/v1/models", nil, nil)
		if rec.Code != http.StatusBadGateway {
			t.Errorf("status: want 502, got %d", rec.Code)
		}
	})
}
