package main

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/hekmon/httplog/v3"
)

// Virtual model suffixes.
const (
	instructSuffix = "instruct"
	thinkingSuffix = "thinking"
)

// effortLevel couples a named reasoning effort with the numeric value the backend
// receives for it.
type effortLevel struct {
	Label string
	Value int
}

// effortLadder lists the reasoning effort levels in ascending order. The proxy sends the
// numeric value rather than the label: both supported backends accept these numbers,
// while each of them resolves the labels differently on its own.
var effortLadder = []effortLevel{
	{Label: "minimal", Value: 18},
	{Label: "low", Value: 27},
	{Label: "medium", Value: 50},
	{Label: "high", Value: 61},
	{Label: "xhigh", Value: 84},
	{Label: "max", Value: 100},
}

// defaultEffortLabel is the level applied when a client names the base model and sends no
// reasoning effort: the midpoint of the ladder.
const defaultEffortLabel = "medium"

// ladderValue returns the numeric value of a ladder label.
func ladderValue(label string) (int, bool) {
	for _, level := range effortLadder {
		if level.Label == label {
			return level.Value, true
		}
	}
	return 0, false
}

// defaultEffortValue returns the numeric effort applied when the client sends none.
func defaultEffortValue() int {
	value, _ := ladderValue(defaultEffortLabel)
	return value
}

// ModelProfile describes one virtual model.
type ModelProfile struct {
	Name string
	// Off marks a model that never reasons: the proxy sends the off wire value and
	// overrides whatever effort the client asked for.
	Off bool
	// EffortLevel, when non-empty, is the ladder level the model forces on every request.
	EffortLevel string
}

// forcedEffortValue returns the numeric effort a fixed thinking model forces.
func (p ModelProfile) forcedEffortValue() (int, bool) {
	if p.EffortLevel == "" {
		return 0, false
	}
	return ladderValue(p.EffortLevel)
}

// virtualModelNames returns the virtual model names in a stable order: the base model
// always, and with the extended gate the instruct model plus one model per effort level.
func virtualModelNames(prefix string, gate bool) []string {
	names := []string{prefix}
	if !gate {
		return names
	}
	names = append(names, prefix+"-"+instructSuffix)
	for _, level := range effortLadder {
		names = append(names, prefix+"-"+thinkingSuffix+"-"+level.Label)
	}
	return names
}

// buildModelProfiles builds the virtual model registry of the given virtual model names,
// the ordered slice virtualModelNames returns.
func buildModelProfiles(prefix string, names []string) map[string]ModelProfile {
	profiles := make(map[string]ModelProfile, len(names))
	for _, name := range names {
		profiles[name] = buildModelProfile(prefix, name)
	}
	return profiles
}

// buildModelProfile classifies one virtual model name.
func buildModelProfile(prefix, name string) ModelProfile {
	profile := ModelProfile{Name: name}
	switch {
	case name == prefix+"-"+instructSuffix:
		profile.Off = true
	case strings.HasPrefix(name, prefix+"-"+thinkingSuffix+"-"):
		profile.EffortLevel = strings.TrimPrefix(name, prefix+"-"+thinkingSuffix+"-")
	}
	return profile
}

// requireVirtualModel returns the virtual model the request names. It answers the client
// with HTTP 400 and reports false when the model member is missing, is not a JSON string,
// or is not a virtual model.
func requireVirtualModel(w http.ResponseWriter, r *http.Request, data map[string]any,
	profiles map[string]ModelProfile, logger *slog.Logger) (ModelProfile, bool) {
	ctx := r.Context()
	modelName, isString := data["model"].(string)
	if !isString {
		logger.Error("missing or invalid model in request body")
		httpError(ctx, w, http.StatusBadRequest)
		return ModelProfile{}, false
	}
	profile, valid := profiles[modelName]
	if !valid {
		logger.Error("unsupported model", slog.String("model", modelName))
		httpError(ctx, w, http.StatusBadRequest)
		return ModelProfile{}, false
	}
	return profile, true
}

// transform handles POST /v1/chat/completions: it swaps the virtual model name for the
// served one and writes the effort, sampling and reasoning members the virtual model
// calls for.
func transform(httpCli *http.Client, target *url.URL, cfg Config, profiles map[string]ModelProfile) http.HandlerFunc {
	offWireValue := cfg.offWireValue()
	return func(w http.ResponseWriter, r *http.Request) {
		logger := logger.With(httplog.GetReqIDSLogAttr(r.Context()))
		ctx := r.Context()
		data, statusCode := readJSONObject(w, r, logger)
		if statusCode != 0 {
			httpError(ctx, w, statusCode)
			return
		}
		profile, ok := requireVirtualModel(w, r, data, profiles, logger)
		if !ok {
			return
		}
		if err := validateChatTemplateKwargs(data); err != nil {
			logger.Error("invalid chat_template_kwargs", slog.String("error", err.Error()))
			httpError(ctx, w, http.StatusBadRequest)
			return
		}
		if err := applyChatEffort(data, profile, offWireValue); err != nil {
			logger.Error("invalid reasoning effort", slog.String("error", err.Error()))
			httpError(ctx, w, http.StatusBadRequest)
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
			httpError(ctx, w, http.StatusInternalServerError)
			return
		}
		logger.Debug("rewritten request body", slog.String("body", string(requestBody)))
		modifiedRequests.Add(1)
		outResp := sendUpstream(w, r, httpCli, target, requestBody, logger)
		if outResp == nil {
			return
		}
		defer func() { _ = outResp.Body.Close() }()
		relayJSONResponse(ctx, w, outResp, stream,
			func(body []byte) []byte { return rewriteChatResponse(body, profile.Name, logger) },
			func(event []byte) []byte { return fixChatSSEEvent(event, profile.Name, logger) },
			logger,
		)
	}
}

// responses handles POST /v1/responses: it swaps the virtual model name for the served
// one and writes the effort and sampling members the virtual model calls for. Responses
// carry their reasoning effort in the reasoning object, which is the only effort member
// the backend of this endpoint honours.
func responses(httpCli *http.Client, target *url.URL, cfg Config, profiles map[string]ModelProfile) http.HandlerFunc {
	offWireValue := cfg.offWireValue()
	return func(w http.ResponseWriter, r *http.Request) {
		logger := logger.With(httplog.GetReqIDSLogAttr(r.Context()))
		ctx := r.Context()
		data, statusCode := readJSONObject(w, r, logger)
		if statusCode != 0 {
			httpError(ctx, w, statusCode)
			return
		}
		profile, ok := requireVirtualModel(w, r, data, profiles, logger)
		if !ok {
			return
		}
		if err := validateChatTemplateKwargs(data); err != nil {
			logger.Error("invalid chat_template_kwargs", slog.String("error", err.Error()))
			httpError(ctx, w, http.StatusBadRequest)
			return
		}
		if err := applyResponsesEffort(data, profile, offWireValue); err != nil {
			logger.Error("invalid reasoning effort", slog.String("error", err.Error()))
			httpError(ctx, w, http.StatusBadRequest)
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
			httpError(ctx, w, http.StatusInternalServerError)
			return
		}
		logger.Debug("rewritten request body", slog.String("body", string(requestBody)))
		modifiedRequests.Add(1)
		outResp := sendUpstream(w, r, httpCli, target, requestBody, logger)
		if outResp == nil {
			return
		}
		defer func() { _ = outResp.Body.Close() }()
		relayJSONResponse(ctx, w, outResp, stream,
			func(body []byte) []byte { return fixModelNameInResponse(body, profile.Name, logger) },
			func(event []byte) []byte { return fixResponsesSSEEvent(event, profile.Name, logger) },
			logger,
		)
	}
}

// legacyCompletions handles POST /v1/completions. Raw prompt completions apply no chat
// template and have no reasoning channel, so the proxy only validates the virtual model
// name, swaps it for the served one, and fixes the model name in the response.
func legacyCompletions(httpCli *http.Client, target *url.URL, cfg Config, profiles map[string]ModelProfile) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		logger := logger.With(httplog.GetReqIDSLogAttr(r.Context()))
		ctx := r.Context()
		data, statusCode := readJSONObject(w, r, logger)
		if statusCode != 0 {
			httpError(ctx, w, statusCode)
			return
		}
		profile, ok := requireVirtualModel(w, r, data, profiles, logger)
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
			httpError(ctx, w, http.StatusInternalServerError)
			return
		}
		logger.Debug("rewritten request body", slog.String("body", string(requestBody)))
		modifiedRequests.Add(1)
		outResp := sendUpstream(w, r, httpCli, target, requestBody, logger)
		if outResp == nil {
			return
		}
		defer func() { _ = outResp.Body.Close() }()
		relayJSONResponse(ctx, w, outResp, stream,
			func(body []byte) []byte { return fixModelNameInResponse(body, profile.Name, logger) },
			func(event []byte) []byte { return fixModelNameInSSE(event, profile.Name, logger) },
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
	modelName, isString := response["model"].(string)
	if !isString {
		return nil, false
	}
	logger.Debug("fixing model name in streaming event",
		slog.String("original", modelName),
		slog.String("replacement", virtualModel),
	)
	response["model"] = virtualModel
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
