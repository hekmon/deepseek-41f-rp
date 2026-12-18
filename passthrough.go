package main

import (
	"log/slog"
	"net/http"
	"net/url"

	"github.com/hekmon/httplog/v3"
)

// passthroughHandler handles every path the proxy does not serve itself: it forwards the
// request to the backend's address with its method, query string, body and end-to-end
// headers as they come (hop-by-hop headers removed), then relays the backend's status,
// headers and body.
func passthroughHandler(httpCli *http.Client, target *url.URL, logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Prepare
		logger := logger.With(httplog.GetReqIDSLogAttr(r.Context()))
		ctx := r.Context()
		// Create the outgoing request
		outreq := r.Clone(ctx)
		rewriteRequestURL(outreq, target)
		stripHopByHopHeaders(outreq)
		requestIdentityEncoding(outreq)
		outreq.RequestURI = "" // Clear RequestURI for client request
		// Send the request
		outResp, err := httpCli.Do(outreq)
		if err != nil {
			logger.Error("failed to send upstream request", slog.Any("error", err))
			httpError(ctx, w, transportErrorStatus(err), logger)
			return
		}
		defer func() { _ = outResp.Body.Close() }()
		// The backend's status, its end-to-end headers and its body as they arrive, flushed as
		// they are read.
		relayStream(w, outResp, logger)
	}
}
