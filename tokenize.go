package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sync/atomic"

	"github.com/hekmon/httplog/v3"
)

// tokenize handles POST /tokenize. A request that names a virtual model and carries a
// messages array receives the same transforms as a chat request — model swap, effort
// fields and reasoning mirror — so its count matches the chat prompt. Every other shape
// only receives the served model name.
func tokenize(httpCli *http.Client, target *url.URL, cfg Config, profiles map[string]ModelProfile,
	logger *slog.Logger, modifiedRequests *atomic.Int64) http.HandlerFunc {
	offWireValue := cfg.offWireValue()
	return func(w http.ResponseWriter, r *http.Request) {
		logger := logger.With(httplog.GetReqIDSLogAttr(r.Context()))
		ctx := r.Context()
		data, statusCode := readJSONObject(w, r, logger)
		if statusCode != 0 {
			httpError(ctx, w, statusCode, logger)
			return
		}

		// A model member that is present must be a JSON string; the empty string and an
		// absent member both mean "the served model".
		modelName := ""
		if rawModel, present := data["model"]; present {
			var isString bool
			if modelName, isString = rawModel.(string); !isString {
				logger.Error("tokenize request received with a non-string model name")
				httpError(ctx, w, http.StatusBadRequest, logger)
				return
			}
		}
		if modelName == "" {
			// by default the backend accepts an empty model name as it serves only one
			// model, so the proxy only names it
			logger.Debug("tokenize request received without a model name, naming the served model",
				slog.String("served_model", cfg.ServedModelName),
			)
		} else {
			profile, valid := profiles[modelName]
			if !valid {
				logger.Error("tokenize request received with an invalid model name",
					slog.String("requested_model", modelName),
					slog.String("served_model", cfg.ServedModelName),
				)
				httpError(ctx, w, http.StatusBadRequest, logger)
				return
			}
			if isMessagesForm(data) {
				if err := validateChatTemplateKwargs(data); err != nil {
					logger.Error("invalid chat_template_kwargs", slog.String("error", err.Error()))
					httpError(ctx, w, http.StatusBadRequest, logger)
					return
				}
				if err := applyChatEffort(data, profile, offWireValue); err != nil {
					logger.Error("invalid reasoning effort", slog.String("error", err.Error()))
					httpError(ctx, w, http.StatusBadRequest, logger)
					return
				}
				mirrorRequestReasoning(data["messages"])
			}
			logger.Debug("tokenize request received with a valid virtual model name",
				slog.String("virtual_model", modelName),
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
		logger.Debug("rewritten request body", slog.String("body", string(requestBody)))
		modifiedRequests.Add(1)
		outResp := sendUpstream(w, r, httpCli, target, requestBody, logger)
		if outResp == nil {
			return
		}
		defer func() { _ = outResp.Body.Close() }()
		// The backend response is relayed with its status and its body bytes, headers
		// included but hop-by-hop headers removed.
		responseBody, err := io.ReadAll(outResp.Body)
		if err != nil {
			logger.Error("failed to read response body", slog.String("error", err.Error()))
			httpError(ctx, w, http.StatusInternalServerError, logger)
			return
		}
		relayBody(w, outResp, responseBody, logger)
	}
}
