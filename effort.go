package main

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
)

// reasoningEffortMembers are the request members that carry a reasoning effort or a
// thinking switch. The proxy owns them: it removes every client spelling and writes the
// single value the request's virtual model calls for.
var reasoningEffortMembers = []string{"reasoning_effort", "enable_thinking", "thinking"}

const (
	// offAliasNone and offAliasChat are the two spellings a client may use to ask for no
	// reasoning at all.
	offAliasNone = "none"
	offAliasChat = "chat"
)

// integerEffortPattern matches a canonical decimal integer between 1 and 100.
var integerEffortPattern = regexp.MustCompile(`^([1-9][0-9]?|100)$`)

// resolvedEffort is the reasoning effort the proxy sends to the backend: either off, or a
// numeric ladder value.
type resolvedEffort struct {
	off    bool
	number int
}

// chatValue returns the value written to chat_template_kwargs.reasoning_effort: a JSON
// number for a ladder value, the off wire value as a JSON string for off.
func (r resolvedEffort) chatValue(offWireValue string) any {
	if r.off {
		return offWireValue
	}
	return r.number
}

// responsesValue returns the value written to reasoning.effort on /v1/responses: a JSON
// string in every case, the off wire value for off and the decimal number otherwise.
func (r resolvedEffort) responsesValue(offWireValue string) string {
	if r.off {
		return offWireValue
	}
	return strconv.Itoa(r.number)
}

// parseEffortInput validates a client-supplied effort string: a ladder label, an off
// alias, or a canonical decimal integer between 1 and 100.
func parseEffortInput(raw string) (resolvedEffort, bool) {
	switch raw {
	case offAliasNone, offAliasChat:
		return resolvedEffort{off: true}, true
	}
	if value, ok := ladderValue(raw); ok {
		return resolvedEffort{number: value}, true
	}
	if integerEffortPattern.MatchString(raw) {
		if value, err := strconv.Atoi(raw); err == nil {
			return resolvedEffort{number: value}, true
		}
	}
	return resolvedEffort{}, false
}

// resolveEffort returns the effort the proxy sends for a virtual model. A fixed model
// forces its own value whatever the client asked for; the base model takes the client's
// value, defaulting to the ladder midpoint when the client sent none.
func resolveEffort(profile ModelProfile, clientEffort any, clientEffortPresent bool) (resolvedEffort, error) {
	if profile.Off {
		return resolvedEffort{off: true}, nil
	}
	if value, forced := profile.forcedEffortValue(); forced {
		return resolvedEffort{number: value}, nil
	}
	if !clientEffortPresent {
		return resolvedEffort{number: defaultEffortValue()}, nil
	}
	raw, isString := clientEffort.(string)
	if !isString {
		return resolvedEffort{}, errors.New("reasoning effort must be a JSON string")
	}
	effort, valid := parseEffortInput(raw)
	if !valid {
		return resolvedEffort{}, fmt.Errorf("invalid reasoning effort %q", raw)
	}
	return effort, nil
}

// stripEffortMembers removes every client effort and thinking member, at the top level
// and inside chat_template_kwargs. Every other chat_template_kwargs member is kept.
func stripEffortMembers(data map[string]any) {
	for _, member := range reasoningEffortMembers {
		delete(data, member)
	}
	kwargs, isObject := data["chat_template_kwargs"].(map[string]any)
	if !isObject {
		return
	}
	for _, member := range reasoningEffortMembers {
		delete(kwargs, member)
	}
}

// validateChatTemplateKwargs rejects a chat_template_kwargs member that is neither a JSON
// object nor JSON null.
func validateChatTemplateKwargs(data map[string]any) error {
	raw, present := data["chat_template_kwargs"]
	if !present || raw == nil {
		return nil
	}
	if _, isObject := raw.(map[string]any); !isObject {
		return errors.New("chat_template_kwargs is not a JSON object")
	}
	return nil
}

// chatTemplateKwargs returns the request's chat_template_kwargs object, creating it when
// it is absent or null.
func chatTemplateKwargs(data map[string]any) map[string]any {
	if kwargs, isObject := data["chat_template_kwargs"].(map[string]any); isObject {
		return kwargs
	}
	kwargs := map[string]any{}
	data["chat_template_kwargs"] = kwargs
	return kwargs
}

// applyChatEffort strips every client effort member and writes the single
// chat_template_kwargs.reasoning_effort value the request's virtual model calls for.
func applyChatEffort(data map[string]any, profile ModelProfile, offWireValue string) error {
	clientEffort, present := data["reasoning_effort"]
	effort, err := resolveEffort(profile, clientEffort, present)
	if err != nil {
		return err
	}
	stripEffortMembers(data)
	kwargs := chatTemplateKwargs(data)
	kwargs["reasoning_effort"] = effort.chatValue(offWireValue)
	return nil
}

// applyResponsesEffort strips every client effort member and writes the single
// reasoning.effort value the request's virtual model calls for. The reasoning object is
// created when it is absent or null; a reasoning member that is not an object is an error.
func applyResponsesEffort(data map[string]any, profile ModelProfile, offWireValue string) error {
	reasoning := map[string]any{}
	if rawReasoning, present := data["reasoning"]; present && rawReasoning != nil {
		var isObject bool
		if reasoning, isObject = rawReasoning.(map[string]any); !isObject {
			return errors.New("reasoning is not a JSON object")
		}
	}
	clientEffort, present := reasoning["effort"]
	effort, err := resolveEffort(profile, clientEffort, present)
	if err != nil {
		return err
	}
	stripEffortMembers(data)
	reasoning["effort"] = effort.responsesValue(offWireValue)
	data["reasoning"] = reasoning
	return nil
}
