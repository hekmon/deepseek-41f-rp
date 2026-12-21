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

// maxResponseBodySize is the maximum allowed size of a backend response body the proxy reads
// into memory (100 MB). A streaming or passthrough answer is not read into memory and is not
// bounded by it.
const maxResponseBodySize = 100 << 20 // 100 MB

// bodyLimits are the caps of the JSON bodies the proxy handles: the request bodies of the four
// JSON POST routes, and the backend response bodies read into memory.
type bodyLimits struct {
	request  int64
	response int64
}

// defaultBodyLimits returns the caps the proxy serves with.
func defaultBodyLimits() bodyLimits {
	return bodyLimits{request: maxRequestBodySize, response: maxResponseBodySize}
}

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

// readBodyStatusCode returns the HTTP status code the proxy answers a client request body it
// could not read with. A body over the limit is 413, as it is on any server; a body that could
// not be read at all — one cutting short before the length it declared, or a connection dropped
// mid-body — is the client's own failure, and 400. A failure to read the backend's answer is a
// different matter, and the code that reads it answers its own way.
func readBodyStatusCode(err error) int {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		return http.StatusRequestEntityTooLarge
	}
	return http.StatusBadRequest
}

// errResponseBodyTooLarge reports a backend response body over the cap the proxy reads into
// memory.
var errResponseBodyTooLarge = errors.New("backend response body is over the size limit")

// readBackendBody reads a backend response body into memory, up to limit bytes. It reads at most
// limit+1 bytes, so a body within the limit comes back whole and one over it is detected without
// buffering the rest of it: such a body is closed here, and reported as errResponseBodyTooLarge.
// Any other read error is returned as it is, the body staying the caller's to close.
func readBackendBody(body io.ReadCloser, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		_ = body.Close()
		return nil, errResponseBodyTooLarge
	}
	return data, nil
}

// readRelayedBody reads a backend response body the proxy relays or rewrites, within limit bytes,
// answering the client itself and reporting false when the body cannot be relayed: a body over
// the limit is a 502, and a read failure the 500 of a backend answer the proxy could not use.
func readRelayedBody(ctx context.Context, w http.ResponseWriter, body io.ReadCloser, limit int64,
	logger *slog.Logger) ([]byte, bool) {
	responseBody, err := readBackendBody(body, limit)
	if err == nil {
		return responseBody, true
	}
	if errors.Is(err, errResponseBodyTooLarge) {
		logger.Error("backend response body is over the size limit", slog.Int64("limit", limit))
		httpError(ctx, w, http.StatusBadGateway, logger)
		return nil, false
	}
	logger.Error("failed to read response body", slog.String("error", err.Error()))
	httpError(ctx, w, http.StatusInternalServerError, logger)
	return nil, false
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

// readJSONObject reads the request body within limit bytes and parses it as a JSON object. The
// raw body comes back as it was read, for the requests the proxy forwards unchanged. The third
// return value is the status code to answer with, 0 on success. A body the client sent wrong —
// over the limit, cut short, or not a JSON object — is the client's own failure, and is logged as
// a warning: the errors the proxy logs as an error are its own.
func readJSONObject(w http.ResponseWriter, r *http.Request, logger *slog.Logger, limit int64) ([]byte, map[string]any, int) {
	// Full body materialization is required to rewrite JSON fields in-place.
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	requestBody, err := io.ReadAll(r.Body)
	if err != nil {
		logger.Warn("failed to read body", slog.String("error", err.Error()))
		return nil, nil, readBodyStatusCode(err)
	}
	data, err := parseJSONObject(requestBody)
	if err != nil {
		logger.Warn("failed to parse body as a JSON object", slog.String("error", err.Error()))
		return nil, nil, http.StatusBadRequest
	}
	return requestBody, data, 0
}

// forwardModelPassthrough sends a request naming a model the proxy does not serve to the backend
// with the body bytes the client sent, and relays the backend's answer to the client as it
// arrives, with its status and its headers. What that model is, and what the answer means, is the
// backend's business: neither the body nor the answer is parsed, rewritten, or bounded by the cap
// of the bodies the proxy reads into memory.
func forwardModelPassthrough(w http.ResponseWriter, r *http.Request, httpCli *http.Client, target *url.URL,
	modelName string, requestBody []byte, logger *slog.Logger) {
	logger.Info("forwarding another backend model unchanged", slog.String("model", modelName))
	outResp := sendUpstream(w, r, httpCli, target, requestBody, logger)
	if outResp == nil {
		return
	}
	defer func() { _ = outResp.Body.Close() }()
	relayStream(w, outResp, logger)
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

// requestIdentityEncoding makes an outbound request ask the backend for its answer as it is.
// The proxy rewrites the JSON members of what it relays and compresses nothing itself, so a
// compressed answer would be one it cannot read: whatever encoding the client asked for is
// replaced rather than forwarded.
func requestIdentityEncoding(req *http.Request) {
	req.Header.Set("Accept-Encoding", "identity")
}

// sendUpstream sends the materialised request body to the backend for the four fixed POST
// routes, each of which the router matched against its one literal pattern. The body the client
// sent is replaced by the rewritten one, of a length the proxy knows itself, so the framing the
// client used for its own body no longer describes what is sent. On a transport error it answers
// the client itself and returns nil: 502 when the connection was refused, 500 for any other
// transport error.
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
	requestIdentityEncoding(outreq)
	outreq.Body = io.NopCloser(bytes.NewReader(requestBody))
	outreq.ContentLength = int64(len(requestBody))
	// A chunked client request carried its framing in TransferEncoding, which the rewritten body
	// no longer has: the length above is what the backend is told.
	outreq.TransferEncoding = nil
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
// with hop-by-hop headers removed, and its body bytes. A body the proxy rewrote has a length of
// its own, so the Content-Length the backend declared, when it declared one, is replaced by the
// length of the bytes written; when the backend declared none the proxy adds no Content-Length,
// and the HTTP server frames the response.
func relayBody(w http.ResponseWriter, resp *http.Response, body []byte, logger *slog.Logger) {
	copyHeaders(w, resp)
	if resp.Header.Get("Content-Length") != "" {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	}
	w.WriteHeader(resp.StatusCode)
	if _, err := w.Write(body); err != nil {
		logger.Error("failed to write response", slog.String("error", err.Error()))
	}
}

// relayStream writes a backend response to the client as it arrives, with its status and
// its headers with hop-by-hop headers removed, flushing what it wrote after every read: the
// response reaches the client as the backend sends it, whatever its Content-Type. A response the
// backend cuts short is aborted (see abortResponse).
func relayStream(w http.ResponseWriter, resp *http.Response, logger *slog.Logger) {
	copyHeaders(w, resp)
	w.WriteHeader(resp.StatusCode)
	buf := make([]byte, 4096)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, err := w.Write(buf[:n]); err != nil {
				logger.Error("failed to write response", slog.String("error", err.Error()))
				return
			}
			flushResponse(w)
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				logger.Error("failed to write response", slog.String("error", readErr.Error()))
				abortResponse(w)
			}
			return
		}
	}
}

// flushResponse sends what was written to w to the client, when w can flush. A response the proxy
// relays as it arrives is flushed here rather than by the request logger, which only flushes the
// Content-Types it knows to be streams on its own.
func flushResponse(w http.ResponseWriter) {
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

// abortResponse ends a response the proxy started and cannot complete, by cutting the connection of
// the client (or resetting its HTTP/2 stream): a handler that returns ends its response as a
// complete one, and the client could not tell the answer was cut short. What was written is flushed
// first, the status and the headers included when nothing followed them. It does not return: the
// panic is the one net/http recovers without logging it, once the deferred calls ran.
func abortResponse(w http.ResponseWriter) {
	flushResponse(w)
	panic(http.ErrAbortHandler)
}

// relayJSONResponse writes a backend response of the completion routes to the client. Errors
// are relayed with their status, headers and body. A streaming success response is rewritten
// event by event; any other response body is read into memory, within limit bytes, and a
// success one is rewritten as a whole.
func relayJSONResponse(ctx context.Context, w http.ResponseWriter, outResp *http.Response, stream bool,
	rewriteBody func([]byte) []byte, rewriteEvent func([]byte) []byte, limit int64,
	logger *slog.Logger) {
	if !isSuccess(outResp.StatusCode) {
		if stream {
			logger.Warn("backend returned an error for a streaming request, relaying it as it is",
				slog.Int("status", outResp.StatusCode))
			relayStream(w, outResp, logger)
			return
		}
		logger.Warn("backend returned an error, relaying it as it is",
			slog.Int("status", outResp.StatusCode))
		responseBody, ok := readRelayedBody(ctx, w, outResp.Body, limit, logger)
		if !ok {
			return
		}
		relayBody(w, outResp, responseBody, logger)
		return
	}
	if stream {
		copyHeaders(w, outResp)
		// The events are rewritten as they pass, so the length the backend declared for its own
		// stream describes neither the bytes the client receives nor their number: kept, a stale
		// Content-Length would cut the relayed stream short.
		w.Header().Del("Content-Length")
		w.WriteHeader(outResp.StatusCode)
		if err := streamResponse(w, outResp.Body, rewriteEvent); err != nil {
			logger.Error("failed to stream response", slog.String("error", err.Error()))
			abortResponse(w)
		}
		return
	}
	responseBody, ok := readRelayedBody(ctx, w, outResp.Body, limit, logger)
	if !ok {
		return
	}
	relayBody(w, outResp, rewriteBody(responseBody), logger)
}
