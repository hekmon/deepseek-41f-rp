package main

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"sync/atomic"

	"github.com/hekmon/httplog/v3"
)

// readTokenizeRequest reads the JSON object body of a /tokenize request and classifies the
// model it names, answering the client with HTTP 400 and reporting false when the proxy refuses
// it. The empty string and an absent member both mean "the served model", which /tokenize fills
// in; a model member that is present must be a JSON string.
func readTokenizeRequest(w http.ResponseWriter, r *http.Request, cfg Config, profiles map[string]ModelProfile,
	logger *slog.Logger, bodyLimit int64) (modelRequest, bool) {
	ctx := r.Context()
	rawBody, data, statusCode := readJSONObject(w, r, logger, bodyLimit)
	if statusCode != 0 {
		httpError(ctx, w, statusCode, logger)
		return modelRequest{}, false
	}
	scope, profile := classifyModel(data, cfg.ServedModelName, profiles, true)
	switch scope {
	case scopeInvalidModel:
		logger.Warn("tokenize request received with a non-string model name")
		httpError(ctx, w, http.StatusBadRequest, logger)
		return modelRequest{}, false
	case scopeServedModelName:
		// The client named the served model itself: the warning names the model the body
		// carries and the served model it was refused against, worded as the three completion
		// routes word their own refusal.
		requestedModel, _ := data["model"].(string)
		logger.Warn("unsupported model",
			slog.String("requested_model", requestedModel),
			slog.String("served_model", cfg.ServedModelName),
		)
		httpError(ctx, w, http.StatusBadRequest, logger)
		return modelRequest{}, false
	}
	return modelRequest{rawBody: rawBody, data: data, scope: scope, profile: profile}, true
}

// tokenizeHandler handles POST /tokenize. A request that names a virtual model and carries
// a messages array receives the same transforms as a chat request — model swap, effort
// fields and reasoning mirror — so its count matches the chat prompt. A request that names
// no model of its own only receives the served model name, and a request that names another
// backend model is forwarded unchanged.
func tokenizeHandler(httpCli *http.Client, target *url.URL, cfg Config, profiles map[string]ModelProfile,
	logger *slog.Logger, modifiedRequests *atomic.Int64, limits bodyLimits) http.HandlerFunc {
	offWireValue := cfg.offWireValue()
	return func(w http.ResponseWriter, r *http.Request) {
		logger := logger.With(httplog.GetReqIDSLogAttr(r.Context()))
		ctx := r.Context()
		request, ok := readTokenizeRequest(w, r, cfg, profiles, logger, limits.request)
		if !ok {
			return
		}
		if request.isPassthrough() {
			forwardModelPassthrough(w, r, httpCli, target, request.modelName(), request.rawBody, logger)
			return
		}
		data := request.data
		switch request.scope {
		case scopeServedFill:
			// by default the backend accepts an empty model name as it serves only one
			// model, so the proxy only names it
			logger.Debug("tokenize request received without a model name, naming the served model",
				slog.String("served_model", cfg.ServedModelName),
			)
		case scopeVirtual:
			if isMessagesForm(data) {
				if !applyChatEffortOrAnswer(w, r, data, request.profile, offWireValue, logger) {
					return
				}
				mirrorRequestReasoning(data["messages"])
			}
			logger.Debug("tokenize request received with a valid virtual model name",
				slog.String("virtual_model", request.profile.Name),
				slog.String("served_model", cfg.ServedModelName),
			)
		}

		data["model"] = cfg.ServedModelName
		requestBody, err := json.Marshal(data)
		if err != nil {
			logger.Error("failed to marshal modified request body", slog.String("error", err.Error()))
			httpError(ctx, w, http.StatusInternalServerError, logger)
			return
		}
		logRewrittenRequestBody(ctx, logger, requestBody)
		modifiedRequests.Add(1)
		outResp := sendUpstream(w, r, httpCli, target, requestBody, logger)
		if outResp == nil {
			return
		}
		defer func() { _ = outResp.Body.Close() }()
		// The backend response is relayed with its status and its body bytes, headers
		// included but hop-by-hop headers removed.
		responseBody, ok := readRelayedBody(ctx, w, outResp.Body, limits.response, logger)
		if !ok {
			return
		}
		relayBody(w, outResp, responseBody, logger)
	}
}
