package main

import (
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/url"

	"github.com/hekmon/httplog/v3"
)

// modelsHandler handles GET /v1/models: it fetches the backend model list and exposes one
// entry per virtual model, each cloned from the served model's entry. A HEAD request, which
// the router hands here as it does a GET, asks for the same list without its body: it is
// forwarded as it came and the backend's answer is relayed as it came, with no entry to
// adapt.
func modelsHandler(httpCli *http.Client, target *url.URL, cfg Config, profiles map[string]ModelProfile,
	virtualModels []string, limits bodyLimits, logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		logger := logger.With(httplog.GetReqIDSLogAttr(ctx))
		logger.Debug("handling /v1/models request")

		// Create request to backend (clone to copy all headers from incoming request)
		req := r.Clone(ctx)
		// The model list is always fetched from the backend's own /v1/models, whatever
		// spelling of it the client used: the path replaces the forwarded one, escaped
		// spelling included. Replacing it before the URL rewrite lets that rewrite join the
		// target base path the same escaped way it does for every other route.
		req.URL.Path = "/v1/models"
		req.URL.RawPath = ""
		rewriteRequestURL(req, target)
		stripHopByHopHeaders(req)
		requestIdentityEncoding(req)
		req.RequestURI = "" // Clear RequestURI for client request

		// Send request to backend. Every upstream failure on this endpoint is answered with
		// the same flat 502, whatever the transport error, and this is deliberate: a client
		// asking for the model list has nothing to do with a partial answer, and the four
		// completion routes are the ones that tell a refused connection from another
		// transport failure.
		resp, err := httpCli.Do(req)
		if err != nil {
			logger.Error("failed to fetch models from backend", slog.Any("error", err))
			httpError(ctx, w, http.StatusBadGateway, logger)
			return
		}
		defer func() { _ = resp.Body.Close() }()

		// A HEAD request asks for the list without its body: there is no body to read and no
		// entry to adapt, so the backend's status and headers are relayed as they came.
		if r.Method == http.MethodHead {
			copyHeaders(w, resp)
			w.WriteHeader(resp.StatusCode)
			return
		}

		// Read backend response
		// Full body materialization is required to rewrite JSON fields in-place, within the cap
		// of the response bodies the proxy reads into memory.
		body, err := readBackendBody(resp.Body, limits.response)
		if err != nil {
			if errors.Is(err, errResponseBodyTooLarge) {
				logger.Error("backend models response is over the size limit",
					slog.Int64("limit", limits.response))
			} else {
				logger.Error("failed to read models response", slog.Any("error", err))
			}
			// The same flat 502 as above: the backend's list could not be read, or is too large
			// for the proxy to read at all.
			httpError(ctx, w, http.StatusBadGateway, logger)
			return
		}

		// Backend errors are relayed as they are
		if !isSuccess(resp.StatusCode) {
			relayBody(w, resp, body, logger)
			return
		}

		// Parse JSON response
		modelsResp, err := parseJSONObject(body)
		if err != nil {
			logger.Error("backend models response is not a JSON object", slog.Any("error", err))
			httpError(ctx, w, http.StatusInternalServerError, logger)
			return
		}

		// Pick the reference list: the backend models array when it has one, otherwise its
		// data array. Without a reference list there is no served entry to clone.
		referenceList := referenceListOf(modelsResp)
		if len(referenceList) == 0 {
			logger.Warn("no reference list in backend response, relaying it as it is")
			relayBody(w, resp, body, logger)
			return
		}

		// Find the served model in the reference list (the backend can serve several)
		servedModel, found := findServedModel(referenceList, cfg.ServedModelName)
		if !found {
			logger.Error("backend is not serving expected model",
				slog.String("expected", cfg.ServedModelName),
			)
			httpError(ctx, w, http.StatusBadGateway, logger)
			return
		}
		logger.Debug("backend model found and validated", slog.String("model", cfg.ServedModelName))

		// Create one entry per virtual model, cloned from the served model's entry
		enrichedData := make([]any, 0, len(virtualModels))
		for _, virtualModel := range virtualModels {
			entry := maps.Clone(servedModel)
			entry["id"] = virtualModel
			adaptModelReasoning(entry, profiles[virtualModel])
			enrichedData = append(enrichedData, entry)
		}
		modelsResp["data"] = enrichedData
		// A backend that also lists its models under "models" keeps a copy of the
		// adapted list
		if _, hasModels := modelsResp["models"]; hasModels {
			modelsResp["models"] = enrichedData
		}

		// Marshal enriched response
		enrichedBody, err := json.Marshal(modelsResp)
		if err != nil {
			logger.Error("failed to marshal enriched models response", slog.Any("error", err))
			httpError(ctx, w, http.StatusInternalServerError, logger)
			return
		}

		// Write response
		relayBody(w, resp, enrichedBody, logger)
		logger.Info("enriched /v1/models response with virtual models", slog.Int("count", len(virtualModels)))
	}
}

// referenceListOf returns the backend model list the served model's entry is read from:
// the models member when it is a JSON array, otherwise the data member when it is a JSON
// array. A body with neither has no reference list, and a body whose first array member is
// empty has an empty one.
func referenceListOf(modelsResp map[string]any) []any {
	for _, member := range []string{"models", "data"} {
		if entries, isArray := modelsResp[member].([]any); isArray {
			return entries
		}
	}
	return nil
}

// findServedModel returns the backend entry whose id is the served model name.
func findServedModel(entries []any, servedModel string) (map[string]any, bool) {
	for _, rawEntry := range entries {
		entry, isObject := rawEntry.(map[string]any)
		if !isObject {
			continue
		}
		id, isString := entry["id"].(string)
		if !isString {
			continue
		}
		if id == servedModel {
			return entry, true
		}
	}
	return nil, false
}

// adaptModelReasoning rewrites the reasoning object of a virtual model entry:
//   - the base model advertises the whole ladder and defaults to the midpoint;
//   - the instruct model advertises no reasoning at all;
//   - a fixed thinking model advertises its own level only.
//
// The backend entry decides what exists: without a reasoning object no entry gains one,
// and a reasoning member that is not an object is copied unchanged.
func adaptModelReasoning(entry map[string]any, profile ModelProfile) {
	rawReasoning, present := entry["reasoning"]
	if !present {
		return
	}
	reasoning, isObject := rawReasoning.(map[string]any)
	if !isObject {
		return
	}
	if profile.Off {
		delete(entry, "reasoning")
		return
	}
	adapted := maps.Clone(reasoning)
	if profile.EffortLevel != "" {
		adapted["supported_efforts"] = []any{profile.EffortLevel}
		adapted["default_effort"] = profile.EffortLevel
	} else {
		adapted["supported_efforts"] = baseSupportedEfforts()
		adapted["default_effort"] = defaultEffortLabel
	}
	entry["reasoning"] = adapted
}

// baseSupportedEfforts lists the efforts the base virtual model accepts: reasoning off,
// then every ladder level.
func baseSupportedEfforts() []any {
	efforts := make([]any, 0, len(effortLadder)+1)
	efforts = append(efforts, offAliasNone)
	for _, level := range effortLadder {
		efforts = append(efforts, level.Label)
	}
	return efforts
}
