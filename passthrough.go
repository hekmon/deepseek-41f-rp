package main

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"syscall"

	"github.com/hekmon/httplog/v3"
)

// passthrough handles every path the proxy does not serve itself: it forwards the request to
// the backend's address with its method, query string, body and end-to-end headers as they
// come (hop-by-hop headers removed), then relays the backend's status, headers and body.
func passthrough(httpCli *http.Client, target *url.URL) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Prepare
		logger := logger.With(httplog.GetReqIDSLogAttr(r.Context()))
		ctx := r.Context()
		// Create the outgoing request
		outreq := r.Clone(ctx)
		rewriteRequestURL(outreq, target)
		stripHopByHopHeaders(outreq)
		outreq.RequestURI = "" // Clear RequestURI for client request
		// Send the request
		outResp, err := httpCli.Do(outreq)
		if err != nil {
			logger.Error("failed to send upstream request", slog.Any("error", err))
			switch {
			case errors.Is(err, syscall.ECONNREFUSED):
				httpError(ctx, w, http.StatusBadGateway)
			default:
				httpError(ctx, w, http.StatusInternalServerError)
			}
			return
		}
		defer func() { _ = outResp.Body.Close() }()
		copyHeaders(w, outResp)
		w.WriteHeader(outResp.StatusCode)
		if _, err = io.Copy(w, outResp.Body); err != nil {
			logger.Error("failed to stream back response", slog.String("error", err.Error()))
		}
	}
}
