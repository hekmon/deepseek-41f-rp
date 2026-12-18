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

// stripHopByHopHeaders removes the hop-by-hop headers from the request before proxying
func stripHopByHopHeaders(req *http.Request) {
	stripHopByHop(req.Header)
}

// stripHopByHop removes the hop-by-hop headers from headers: every header the Connection
// headers of the message nominate, which RFC 7230 §6.1 makes hop-by-hop for that message
// only, then the fixed list above.
func stripHopByHop(headers http.Header) {
	for _, connection := range headers.Values("Connection") {
		for token := range strings.SplitSeq(connection, ",") {
			if name := strings.TrimSpace(token); name != "" {
				headers.Del(name)
			}
		}
	}
	for _, h := range hopByHopHeaders {
		headers.Del(h)
	}
}

// copyHeaders copies response headers from backend response to the client ResponseWriter,
// stripping hop-by-hop headers that must not be forwarded by proxies.
func copyHeaders(w http.ResponseWriter, resp *http.Response) {
	stripHopByHop(resp.Header)
	for header, values := range resp.Header {
		for _, value := range values {
			w.Header().Add(header, value)
		}
	}
}

// httpError writes an OpenAI-compatible JSON error response
func httpError(ctx context.Context, w http.ResponseWriter, statusCode int, logger *slog.Logger) {
	reqID := ctx.Value(httplog.ReqIDKey)
	message := fmt.Sprintf("%s - check deepseek-41f-rp logs for more details (request id #%v)",
		http.StatusText(statusCode),
		reqID,
	)
	writeErrorResponse(w, statusCode, message, logger)
}

func writeErrorResponse(w http.ResponseWriter, statusCode int, message string, logger *slog.Logger) {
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

// readJSONObject reads the request body within limit bytes and parses it as a JSON object.
// The second return value is the status code to answer with, 0 on success.
func readJSONObject(w http.ResponseWriter, r *http.Request, logger *slog.Logger, limit int64) (map[string]any, int) {
	// Full body materialization is required to rewrite JSON fields in-place.
	r.Body = http.MaxBytesReader(w, r.Body, limit)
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
// routes, each of which the router matched against its one literal pattern. A streaming
// request drops the client's Accept-Encoding header instead of forwarding it: the proxy
// rewrites the events of the stream as they pass, so the compression must be one the
// transport negotiates itself and undoes on the way back, which gzip is. On a transport
// error it answers the client itself and returns nil: 502 when the connection was refused,
// 500 for any other transport error.
func sendUpstream(w http.ResponseWriter, r *http.Request, httpCli *http.Client, target *url.URL,
	requestBody []byte, stream bool, logger *slog.Logger) *http.Response {
	ctx := r.Context()
	outreq := r.Clone(ctx)
	// The router matched the fixed pattern against the decoded path, so the decoded path is
	// the route's own literal path whatever spelling the client sent: dropping the escaped
	// spelling of it asks the backend for that literal path and nothing else.
	outreq.URL.RawPath = ""
	rewriteRequestURL(outreq, target)
	stripHopByHopHeaders(outreq)
	if stream {
		outreq.Header.Del("Accept-Encoding")
	}
	outreq.Body = io.NopCloser(bytes.NewReader(requestBody))
	outreq.ContentLength = int64(len(requestBody))
	outreq.RequestURI = ""
	outResp, err := httpCli.Do(outreq)
	if err != nil {
		logger.Error("failed to send upstream request", slog.Any("error", err))
		httpError(ctx, w, transportErrorStatus(err), logger)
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
			httpError(ctx, w, http.StatusInternalServerError, logger)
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
		httpError(ctx, w, http.StatusInternalServerError, logger)
		return
	}
	relayBody(w, outResp, rewriteBody(responseBody), logger)
}
