package main

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"sync/atomic"

	"github.com/hekmon/httplog/v3"
)

// requireVirtualModel returns the virtual model the request names. It answers the client
// with HTTP 400 and reports false when the model member is missing, is not a JSON string,
// or is not a virtual model: a request the client sent wrong, which the proxy refuses, is logged
// as a warning rather than as an error of its own.
func requireVirtualModel(w http.ResponseWriter, r *http.Request, data map[string]any,
	profiles map[string]ModelProfile, logger *slog.Logger) (ModelProfile, bool) {
	ctx := r.Context()
	modelName, isString := data["model"].(string)
	if !isString {
		logger.Warn("missing or invalid model in request body")
		httpError(ctx, w, http.StatusBadRequest, logger)
		return ModelProfile{}, false
	}
	profile, valid := profiles[modelName]
	if !valid {
		logger.Warn("unsupported model", slog.String("model", modelName))
		httpError(ctx, w, http.StatusBadRequest, logger)
		return ModelProfile{}, false
	}
	return profile, true
}

// readVirtualModelRequest reads the JSON object body of a completion request and resolves
// the virtual model it names, answering the client itself and reporting false when either
// step refuses the request.
func readVirtualModelRequest(w http.ResponseWriter, r *http.Request, profiles map[string]ModelProfile,
	logger *slog.Logger, bodyLimit int64) (map[string]any, ModelProfile, bool) {
	data, statusCode := readJSONObject(w, r, logger, bodyLimit)
	if statusCode != 0 {
		httpError(r.Context(), w, statusCode, logger)
		return nil, ModelProfile{}, false
	}
	profile, ok := requireVirtualModel(w, r, data, profiles, logger)
	if !ok {
		return nil, ModelProfile{}, false
	}
	return data, profile, true
}

// applyEffortOrAnswer validates the chat_template_kwargs member and applies the effort
// transform applyEffort, answering the client with HTTP 400 and reporting false when either
// step refuses the request: a member the client sent wrong, logged as a warning.
func applyEffortOrAnswer(w http.ResponseWriter, r *http.Request, data map[string]any,
	profile ModelProfile, offWireValue string, logger *slog.Logger,
	applyEffort func(map[string]any, ModelProfile, string) error) bool {
	if err := validateChatTemplateKwargs(data); err != nil {
		logger.Warn("invalid chat_template_kwargs", slog.String("error", err.Error()))
		httpError(r.Context(), w, http.StatusBadRequest, logger)
		return false
	}
	if err := applyEffort(data, profile, offWireValue); err != nil {
		logger.Warn("invalid reasoning effort", slog.String("error", err.Error()))
		httpError(r.Context(), w, http.StatusBadRequest, logger)
		return false
	}
	return true
}

// applyChatEffortOrAnswer applies the chat effort transform to the request body, refusing
// what applyEffortOrAnswer refuses.
func applyChatEffortOrAnswer(w http.ResponseWriter, r *http.Request, data map[string]any,
	profile ModelProfile, offWireValue string, logger *slog.Logger) bool {
	return applyEffortOrAnswer(w, r, data, profile, offWireValue, logger, applyChatEffort)
}

// applyResponsesEffortOrAnswer applies the responses effort transform to the request body,
// refusing what applyEffortOrAnswer refuses.
func applyResponsesEffortOrAnswer(w http.ResponseWriter, r *http.Request, data map[string]any,
	profile ModelProfile, offWireValue string, logger *slog.Logger) bool {
	return applyEffortOrAnswer(w, r, data, profile, offWireValue, logger, applyResponsesEffort)
}

// chatCompletionsHandler handles POST /v1/chat/completions: it swaps the virtual model
// name for the served one and writes the effort, sampling and reasoning members the
// virtual model calls for.
func chatCompletionsHandler(httpCli *http.Client, target *url.URL, cfg Config, profiles map[string]ModelProfile,
	logger *slog.Logger, modifiedRequests *atomic.Int64, limits bodyLimits) http.HandlerFunc {
	offWireValue := cfg.offWireValue()
	return func(w http.ResponseWriter, r *http.Request) {
		logger := logger.With(httplog.GetReqIDSLogAttr(r.Context()))
		ctx := r.Context()
		data, profile, ok := readVirtualModelRequest(w, r, profiles, logger, limits.request)
		if !ok {
			return
		}
		if !applyChatEffortOrAnswer(w, r, data, profile, offWireValue, logger) {
			return
		}
		applySamplingDefaults(data, cfg.EnforceSamplingParams, logger)
		mirrorRequestReasoning(data["messages"])
		stream := isStreaming(data)
		logger.Info("model matched",
			slog.String("virtual_model", profile.Name),
			slog.String("served_model", cfg.ServedModelName),
			slog.Bool("stream", stream),
		)
		// Override the model name for the backend, keeping the virtual one for the response
		data["model"] = cfg.ServedModelName
		requestBody, err := json.Marshal(data)
		if err != nil {
			logger.Error("failed to marshal request body", slog.Any("error", err))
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
		relayJSONResponse(ctx, w, outResp, stream,
			func(body []byte) []byte { return rewriteChatResponse(body, profile.Name, logger) },
			func(event []byte) []byte { return fixChatSSEEvent(event, profile.Name, logger) },
			limits.response,
			logger,
		)
	}
}

// responsesHandler handles POST /v1/responses: it swaps the virtual model name for the
// served one and writes the effort and sampling members the virtual model calls for.
// Responses carry their reasoning effort in the reasoning object, which is the only effort
// member the backend of this endpoint honours.
func responsesHandler(httpCli *http.Client, target *url.URL, cfg Config, profiles map[string]ModelProfile,
	logger *slog.Logger, modifiedRequests *atomic.Int64, limits bodyLimits) http.HandlerFunc {
	offWireValue := cfg.offWireValue()
	return func(w http.ResponseWriter, r *http.Request) {
		logger := logger.With(httplog.GetReqIDSLogAttr(r.Context()))
		ctx := r.Context()
		data, profile, ok := readVirtualModelRequest(w, r, profiles, logger, limits.request)
		if !ok {
			return
		}
		if !applyResponsesEffortOrAnswer(w, r, data, profile, offWireValue, logger) {
			return
		}
		applySamplingDefaults(data, cfg.EnforceSamplingParams, logger)
		stream := isStreaming(data)
		logger.Info("model matched",
			slog.String("virtual_model", profile.Name),
			slog.String("served_model", cfg.ServedModelName),
			slog.Bool("stream", stream),
		)
		data["model"] = cfg.ServedModelName
		requestBody, err := json.Marshal(data)
		if err != nil {
			logger.Error("failed to marshal request body", slog.Any("error", err))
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
		relayJSONResponse(ctx, w, outResp, stream,
			func(body []byte) []byte { return fixModelNameInResponse(body, profile.Name, logger) },
			func(event []byte) []byte { return fixResponsesSSEEvent(event, profile.Name, logger) },
			limits.response,
			logger,
		)
	}
}

// legacyCompletionsHandler handles POST /v1/completions. Raw prompt completions apply no
// chat template and have no reasoning channel, so the proxy only validates the virtual model
// name, swaps it for the served one, and fixes the model name in the response.
func legacyCompletionsHandler(httpCli *http.Client, target *url.URL, cfg Config, profiles map[string]ModelProfile,
	logger *slog.Logger, modifiedRequests *atomic.Int64, limits bodyLimits) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		logger := logger.With(httplog.GetReqIDSLogAttr(r.Context()))
		ctx := r.Context()
		data, profile, ok := readVirtualModelRequest(w, r, profiles, logger, limits.request)
		if !ok {
			return
		}
		stream := isStreaming(data)
		logger.Info("legacy completions model matched",
			slog.String("virtual_model", profile.Name),
			slog.String("served_model", cfg.ServedModelName),
		)
		// Swap the model name, keep everything else
		data["model"] = cfg.ServedModelName
		requestBody, err := json.Marshal(data)
		if err != nil {
			logger.Error("failed to marshal request body", slog.Any("error", err))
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
		relayJSONResponse(ctx, w, outResp, stream,
			func(body []byte) []byte { return fixModelNameInResponse(body, profile.Name, logger) },
			func(event []byte) []byte { return fixModelNameInSSE(event, profile.Name, logger) },
			limits.response,
			logger,
		)
	}
}

// setModelMember sets a parsed JSON object's string model member to the virtual model
// name, logging the replacement under the given debug event. It reports whether the object
// carried a string model member: a missing or non-string one leaves the object untouched.
func setModelMember(data map[string]any, virtualModel string, logger *slog.Logger, event string) bool {
	modelName, isString := data["model"].(string)
	if !isString {
		return false
	}
	logger.Debug(event,
		slog.String("original", modelName),
		slog.String("replacement", virtualModel),
	)
	data["model"] = virtualModel
	return true
}

// fixModelNameInResponse sets a JSON object response's string model member to the virtual
// model name. Every other member is left as it is, and a body that is not a JSON object
// (or has no string model member) is returned unchanged.
func fixModelNameInResponse(responseBody []byte, virtualModel string, logger *slog.Logger) []byte {
	data, err := parseJSONObject(responseBody)
	if err != nil {
		return responseBody
	}
	if !setModelMember(data, virtualModel, logger, "fixing model name in response") {
		return responseBody
	}
	fixedBody, err := json.Marshal(data)
	if err != nil {
		logger.Error("failed to marshal fixed response body", slog.Any("error", err))
		return responseBody
	}
	return fixedBody
}

// rewriteChatResponse rewrites a non-streaming /v1/chat/completions response body: the
// string model member becomes the virtual model name, and every choice message carries
// the reasoning mirror. A body that is not a JSON object is returned unchanged.
func rewriteChatResponse(responseBody []byte, virtualModel string, logger *slog.Logger) []byte {
	data, err := parseJSONObject(responseBody)
	if err != nil {
		return responseBody
	}
	modified := setModelMember(data, virtualModel, logger, "fixing model name in response")
	if choices, isArray := data["choices"].([]any); isArray {
		for _, rawChoice := range choices {
			choice, isObject := rawChoice.(map[string]any)
			if !isObject {
				continue
			}
			message, isObject := choice["message"].(map[string]any)
			if !isObject {
				continue
			}
			if mirrorResponseReasoning(message) {
				modified = true
			}
		}
	}
	if !modified {
		return responseBody
	}
	fixedBody, err := json.Marshal(data)
	if err != nil {
		logger.Error("failed to marshal fixed response body", slog.Any("error", err))
		return responseBody
	}
	return fixedBody
}

// rewriteModelPayload sets a Chat Completions stream chunk's model member to the virtual
// model name. It accepts only a JSON object payload carrying a string model member.
func rewriteModelPayload(payload []byte, virtualModel string, logger *slog.Logger) ([]byte, bool) {
	data, err := parseJSONObject(payload)
	if err != nil {
		return nil, false
	}
	if !setModelMember(data, virtualModel, logger, "fixing model name in streaming event") {
		return nil, false
	}
	rewritten, err := json.Marshal(data)
	if err != nil {
		logger.Error("failed to marshal streaming event", slog.Any("error", err))
		return nil, false
	}
	return rewritten, true
}

// rewriteChatPayload rewrites a Chat Completions stream chunk: the model member becomes
// the virtual model name and every choice delta carries the reasoning mirror.
func rewriteChatPayload(payload []byte, virtualModel string, logger *slog.Logger) ([]byte, bool) {
	data, err := parseJSONObject(payload)
	if err != nil {
		return nil, false
	}
	if !setModelMember(data, virtualModel, logger, "fixing model name in streaming event") {
		return nil, false
	}
	if choices, isArray := data["choices"].([]any); isArray {
		for _, rawChoice := range choices {
			choice, isObject := rawChoice.(map[string]any)
			if !isObject {
				continue
			}
			delta, isObject := choice["delta"].(map[string]any)
			if !isObject {
				continue
			}
			mirrorResponseReasoning(delta)
		}
	}
	rewritten, err := json.Marshal(data)
	if err != nil {
		logger.Error("failed to marshal streaming event", slog.Any("error", err))
		return nil, false
	}
	return rewritten, true
}

// rewriteResponsesPayload sets the model member of a /v1/responses stream event's
// response object to the virtual model name. It accepts only a JSON object payload whose
// response member is an object carrying a string model member.
func rewriteResponsesPayload(payload []byte, virtualModel string, logger *slog.Logger) ([]byte, bool) {
	data, err := parseJSONObject(payload)
	if err != nil {
		return nil, false
	}
	response, isObject := data["response"].(map[string]any)
	if !isObject {
		return nil, false
	}
	if !setModelMember(response, virtualModel, logger, "fixing model name in streaming event") {
		return nil, false
	}
	rewritten, err := json.Marshal(data)
	if err != nil {
		logger.Error("failed to marshal streaming event", slog.Any("error", err))
		return nil, false
	}
	return rewritten, true
}

// fixModelNameInSSE fixes the model member in an SSE event of a /v1/completions stream
// while preserving all SSE fields (id:, event:, retry:, etc.). Only data lines whose
// payload is a JSON object with a string model member are modified.
func fixModelNameInSSE(event []byte, virtualModel string, logger *slog.Logger) []byte {
	return rewriteSSEEvent(event, func(payload []byte) ([]byte, bool) {
		return rewriteModelPayload(payload, virtualModel, logger)
	})
}

// fixChatSSEEvent rewrites a /v1/chat/completions SSE event: the model member becomes the
// virtual model name and every choice delta carries the reasoning mirror.
func fixChatSSEEvent(event []byte, virtualModel string, logger *slog.Logger) []byte {
	return rewriteSSEEvent(event, func(payload []byte) ([]byte, bool) {
		return rewriteChatPayload(payload, virtualModel, logger)
	})
}

// fixResponsesSSEEvent rewrites a /v1/responses SSE event: the response object's model
// member becomes the virtual model name.
func fixResponsesSSEEvent(event []byte, virtualModel string, logger *slog.Logger) []byte {
	return rewriteSSEEvent(event, func(payload []byte) ([]byte, bool) {
		return rewriteResponsesPayload(payload, virtualModel, logger)
	})
}
