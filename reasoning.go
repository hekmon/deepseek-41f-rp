package main

// mirrorRequestReasoning copies a non-empty reasoning_content into reasoning, and a
// non-empty reasoning into reasoning_content, for every message that carries exactly one
// of the two members. A message that carries both, carries neither, or carries an empty or
// non-string value is left untouched, as is a message that is not an object.
func mirrorRequestReasoning(rawMessages any) {
	messages, ok := rawMessages.([]any)
	if !ok {
		return
	}
	for _, rawMessage := range messages {
		message, ok := rawMessage.(map[string]any)
		if !ok {
			continue
		}
		reasoningContent, hasReasoningContent := message["reasoning_content"]
		reasoning, hasReasoning := message["reasoning"]
		switch {
		case hasReasoningContent && !hasReasoning:
			if value, ok := reasoningContent.(string); ok && value != "" {
				message["reasoning"] = value
			}
		case hasReasoning && !hasReasoningContent:
			if value, ok := reasoning.(string); ok && value != "" {
				message["reasoning_content"] = value
			}
		}
	}
}

// mirrorResponseReasoning normalises the reasoning members of a response message or of a
// stream delta: when either member holds a non-empty string, both members carry that
// string (reasoning_content wins when both do), otherwise neither member is present. It
// reports whether the object changed.
func mirrorResponseReasoning(message map[string]any) bool {
	reasoningContent, _ := message["reasoning_content"].(string)
	reasoning, _ := message["reasoning"].(string)
	value := reasoningContent
	if value == "" {
		value = reasoning
	}
	_, hasReasoningContent := message["reasoning_content"]
	_, hasReasoning := message["reasoning"]
	if value == "" {
		if !hasReasoningContent && !hasReasoning {
			return false
		}
		delete(message, "reasoning_content")
		delete(message, "reasoning")
		return true
	}
	currentContent, contentIsString := message["reasoning_content"].(string)
	currentReasoning, reasoningIsString := message["reasoning"].(string)
	if contentIsString && reasoningIsString && currentContent == value && currentReasoning == value {
		return false
	}
	message["reasoning_content"] = value
	message["reasoning"] = value
	return true
}
