package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"github.com/hekmon/httplog/v3"
)

// rewriteRequestURL rewrites request URL and Host header for proxying to backend
func rewriteRequestURL(req *http.Request, target *url.URL) {
	req.URL.Scheme = target.Scheme
	req.URL.Host = target.Host
	req.Host = target.Host
	// Join the escaped paths rather than the decoded ones: the percent-encoding the client
	// sent must reach the backend as it was sent, an escaped / above all, which decoding
	// first would turn into a plain path separator.
	clientPath := req.URL.EscapedPath()
	joined := path.Join(target.EscapedPath(), clientPath)
	// path.Join cleans the path it returns, which also drops a trailing slash: put it
	// back so the backend receives the path the client asked for.
	if strings.HasSuffix(clientPath, "/") && !strings.HasSuffix(joined, "/") {
		joined += "/"
	}
	// The transport writes the escaped path, so the URL carries the joined spelling as
	// its raw path and, for the code that reads the decoded one, the path it escapes to.
	// Both halves of the join were percent-escaped by Go's own escaping and path.Join
	// cannot split a %XX sequence, so the join is a well-formed escaped path: the decoded
	// path is always the one the join describes, never the client's own path left behind.
	req.URL.RawPath = joined
	req.URL.Path, _ = url.PathUnescape(joined)
	targetQuery := target.RawQuery
	if targetQuery == "" || req.URL.RawQuery == "" {
		req.URL.RawQuery = targetQuery + req.URL.RawQuery
	} else {
		req.URL.RawQuery = targetQuery + "&" + req.URL.RawQuery
	}
}

// maxRequestBodySize is the maximum allowed request body size (100 MB).
// This is a DoS safeguard, not a functional limit — conversation histories
// with base64-encoded images can legitimately be very large.
const maxRequestBodySize = 100 << 20 // 100 MB

// maxSSEEventSize is the maximum allowed size for a single buffered SSE event (10 MB).
// This prevents unbounded memory growth if the backend sends a malformed stream
// without proper event delimiters.
const maxSSEEventSize = 10 << 20 // 10 MB

// hopByHopHeaders lists headers that must not be forwarded by proxies (RFC 7230 §6.1)
var hopByHopHeaders = []string{
	"Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

// stripHopByHopHeaders removes hop-by-hop headers from the request before proxying
func stripHopByHopHeaders(req *http.Request) {
	for _, h := range hopByHopHeaders {
		req.Header.Del(h)
	}
}

// copyHeaders copies response headers from backend response to the client ResponseWriter,
// stripping hop-by-hop headers that must not be forwarded by proxies.
func copyHeaders(w http.ResponseWriter, resp *http.Response) {
	for _, h := range hopByHopHeaders {
		resp.Header.Del(h)
	}
	for header, values := range resp.Header {
		for _, value := range values {
			w.Header().Add(header, value)
		}
	}
}

// httpError writes an OpenAI-compatible JSON error response
func httpError(ctx context.Context, w http.ResponseWriter, statusCode int) {
	reqID := ctx.Value(httplog.ReqIDKey)
	message := fmt.Sprintf("%s - check deepseek-41f-rp logs for more details (request id #%v)",
		http.StatusText(statusCode),
		reqID,
	)
	writeErrorResponse(w, statusCode, message)
}

func writeErrorResponse(w http.ResponseWriter, statusCode int, message string) {
	errResp := map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    http.StatusText(statusCode),
			"code":    statusCode,
		},
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	if err := json.NewEncoder(w).Encode(errResp); err != nil {
		logger.Error("failed to write error response", slog.Any("error", err))
	}
}

// readBodyStatusCode returns the appropriate HTTP status code for a body read error.
// Returns 413 for MaxBytesError, 500 for everything else.
func readBodyStatusCode(err error) int {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		return http.StatusRequestEntityTooLarge
	}
	return http.StatusInternalServerError
}

// parseJSONObject parses a body that must be a single JSON object. Numbers stay
// json.Number so that the members the proxy does not transform round-trip exactly; any
// other JSON value, including null, is an error.
func parseJSONObject(body []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var data map[string]any
	if err := decoder.Decode(&data); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("body is not a single JSON object")
	}
	if data == nil {
		return nil, errors.New("body is the JSON value null, not an object")
	}
	return data, nil
}

// readJSONObject reads the request body within the body size limit and parses it as a
// JSON object. The second return value is the status code to answer with, 0 on success.
func readJSONObject(w http.ResponseWriter, r *http.Request, logger *slog.Logger) (map[string]any, int) {
	// Full body materialization is required to rewrite JSON fields in-place.
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodySize)
	requestBody, err := io.ReadAll(r.Body)
	if err != nil {
		logger.Error("failed to read body", slog.String("error", err.Error()))
		return nil, readBodyStatusCode(err)
	}
	data, err := parseJSONObject(requestBody)
	if err != nil {
		logger.Error("failed to parse body as a JSON object", slog.String("error", err.Error()))
		return nil, http.StatusBadRequest
	}
	return data, 0
}

// transportErrorStatus returns the status the proxy answers a client with when a request
// could not be sent upstream: 502 when the connection was refused, 500 for any other
// transport error.
func transportErrorStatus(err error) int {
	if errors.Is(err, syscall.ECONNREFUSED) {
		return http.StatusBadGateway
	}
	return http.StatusInternalServerError
}

// sendUpstream sends the materialised request body to the backend for the four fixed POST
// routes, each of which the router matched against its one literal pattern. On a transport
// error it answers the client itself and returns nil: 502 when the connection was refused,
// 500 for any other transport error.
func sendUpstream(w http.ResponseWriter, r *http.Request, httpCli *http.Client, target *url.URL,
	requestBody []byte, logger *slog.Logger) *http.Response {
	ctx := r.Context()
	outreq := r.Clone(ctx)
	// The router matched the fixed pattern against the decoded path, so the decoded path is
	// the route's own literal path whatever spelling the client sent: dropping the escaped
	// spelling of it asks the backend for that literal path and nothing else.
	outreq.URL.RawPath = ""
	rewriteRequestURL(outreq, target)
	stripHopByHopHeaders(outreq)
	outreq.Body = io.NopCloser(bytes.NewReader(requestBody))
	outreq.ContentLength = int64(len(requestBody))
	outreq.RequestURI = ""
	outResp, err := httpCli.Do(outreq)
	if err != nil {
		logger.Error("failed to send upstream request", slog.Any("error", err))
		httpError(ctx, w, transportErrorStatus(err))
		return nil
	}
	return outResp
}

// isSuccess reports whether a backend status code is a success code.
func isSuccess(statusCode int) bool {
	return statusCode >= 200 && statusCode < 300
}

// isStreaming reports whether the request asks for a streamed response.
func isStreaming(data map[string]any) bool {
	stream, _ := data["stream"].(bool)
	return stream
}

// isMessagesForm reports whether the request body carries a messages array.
func isMessagesForm(data map[string]any) bool {
	_, ok := data["messages"].([]any)
	return ok
}

// relayBody writes a materialised backend response to the client: its status, its headers
// with hop-by-hop headers removed, and its body bytes.
func relayBody(w http.ResponseWriter, resp *http.Response, body []byte, logger *slog.Logger) {
	copyHeaders(w, resp)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(resp.StatusCode)
	if _, err := w.Write(body); err != nil {
		logger.Error("failed to write response", slog.String("error", err.Error()))
	}
}

// relayStream writes a backend response to the client as it arrives, with its status and
// its headers with hop-by-hop headers removed.
func relayStream(w http.ResponseWriter, resp *http.Response, logger *slog.Logger) {
	copyHeaders(w, resp)
	w.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(w, resp.Body); err != nil {
		logger.Error("failed to write response", slog.String("error", err.Error()))
	}
}

// relayJSONResponse writes a backend response of the completion routes to the client.
// Errors are relayed with their status, headers and body. A streaming success response is
// rewritten event by event; any other success response body is rewritten as a whole.
func relayJSONResponse(ctx context.Context, w http.ResponseWriter, outResp *http.Response, stream bool,
	rewriteBody func([]byte) []byte, rewriteEvent func([]byte) []byte, logger *slog.Logger) {
	if !isSuccess(outResp.StatusCode) {
		if stream {
			logger.Warn("backend returned an error for a streaming request, relaying it as it is",
				slog.Int("status", outResp.StatusCode))
			relayStream(w, outResp, logger)
			return
		}
		logger.Warn("backend returned an error, relaying it as it is",
			slog.Int("status", outResp.StatusCode))
		responseBody, err := io.ReadAll(outResp.Body)
		if err != nil {
			logger.Error("failed to read response body", slog.String("error", err.Error()))
			httpError(ctx, w, http.StatusInternalServerError)
			return
		}
		relayBody(w, outResp, responseBody, logger)
		return
	}
	if stream {
		copyHeaders(w, outResp)
		w.WriteHeader(outResp.StatusCode)
		if err := streamResponse(w, outResp.Body, rewriteEvent); err != nil {
			logger.Error("failed to stream response", slog.String("error", err.Error()))
		}
		return
	}
	responseBody, err := io.ReadAll(outResp.Body)
	if err != nil {
		logger.Error("failed to read response body", slog.String("error", err.Error()))
		httpError(ctx, w, http.StatusInternalServerError)
		return
	}
	relayBody(w, outResp, rewriteBody(responseBody), logger)
}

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

// samplingDefaults are the only sampling members the proxy sets, on every chat and
// responses request: the values every DeepSeek reasoning mode is served with.
var samplingDefaults = []struct {
	Member string
	Value  float64
}{
	{Member: "temperature", Value: 1.0},
	{Member: "top_p", Value: 1.0},
}

// applySamplingDefaults sets temperature and top_p to 1.0. With enforce false only the
// members the client omitted are set; with enforce true both are always set. No other
// sampling member is added or touched.
func applySamplingDefaults(data map[string]any, enforce bool, logger *slog.Logger) {
	for _, sampling := range samplingDefaults {
		previous, present := data[sampling.Member]
		if present && !enforce {
			continue
		}
		data[sampling.Member] = sampling.Value
		logger.Debug("applied sampling default",
			slog.String("member", sampling.Member),
			slog.Any("old_value", previous),
			slog.Any("new_value", sampling.Value),
		)
	}
}

// streamResponse relays a streaming backend response event by event, passing every event
// through rewrite. Note: no explicit Flush() call is needed here — the httplog middleware
// wraps the ResponseWriter and auto-flushes on every Write() when Content-Type is a
// streamable type (e.g. text/event-stream).
func streamResponse(w http.ResponseWriter, backendBody io.ReadCloser, rewrite func([]byte) []byte) error {
	buf := make([]byte, 0, 4096)
	temp := make([]byte, 4096)

	for {
		n, err := backendBody.Read(temp)
		if n > 0 {
			buf = append(buf, temp[:n]...)
		}
		if err != nil && err != io.EOF {
			return err
		}

		// Guard against unbounded buffer growth from malformed streams
		if len(buf) > maxSSEEventSize {
			return fmt.Errorf("SSE buffer exceeded maximum size (%d bytes)", maxSSEEventSize)
		}

		// Process complete SSE events (separated by double newline)
		for {
			idx := bytes.Index(buf, []byte("\n\n"))
			if idx == -1 {
				break // Need more data
			}

			event := buf[:idx+2] // Include the \n\n
			buf = buf[idx+2:]

			if _, werr := w.Write(rewrite(event)); werr != nil {
				return werr
			}
		}

		// Compact buffer to release consumed prefix memory
		if cap(buf) > 4096 && len(buf) < cap(buf)/2 {
			buf = append(make([]byte, 0, len(buf)), buf...)
		}

		if err == io.EOF {
			// Relay any trailing fragment the backend did not terminate
			if len(buf) > 0 {
				if _, werr := w.Write(rewrite(buf)); werr != nil {
					return werr
				}
			}
			return nil
		}
	}
}

// rewriteSSEEvent rewrites the payload of every SSE data line of an event that rewrite
// accepts. All other lines — event names, comments, blank separators, [DONE] and payloads
// rewrite declines — are relayed byte for byte, the line terminators included, and an
// event without a rewritten line is returned unchanged. A rewritten line is re-serialised
// as "data: " followed by the JSON text rewrite returned.
func rewriteSSEEvent(event []byte, rewrite func(payload []byte) ([]byte, bool)) []byte {
	// Trim the line terminators for processing and put the very same bytes back at the
	// end: an event the backend terminated with a blank line keeps its LF bytes, and a
	// trailing fragment the backend left unterminated stays unterminated.
	trimmed := bytes.TrimRight(event, "\n")
	terminator := event[len(trimmed):]
	var lines [][]byte
	for line := range bytes.SplitSeq(trimmed, []byte("\n")) {
		lines = append(lines, line)
	}

	modified := false
	for i, line := range lines {
		if !bytes.HasPrefix(line, []byte("data: ")) {
			continue
		}
		payload := bytes.TrimSpace(line[6:])
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
			continue
		}
		rewritten, accepted := rewrite(payload)
		if !accepted {
			continue
		}
		lines[i] = append([]byte("data: "), rewritten...)
		modified = true
	}

	if !modified {
		return event
	}

	// Reassemble the event with the terminator the backend sent
	result := bytes.Join(lines, []byte("\n"))
	result = append(result, terminator...)
	return result
}
