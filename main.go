package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hekmon/deepseek-41f-rp/internal/version"

	"github.com/hekmon/httplog/v3"
)

const (
	stopTimeout = 3 * time.Minute
	// maxLoggedBodyBytes is the largest request or response body the COMPLETE log level dumps:
	// a larger body is not logged, only its size is, and the request is served as usual.
	maxLoggedBodyBytes = 64 * 1024
	// statusInterval is how often the proxy renders its status for systemd, which it sends only
	// when it changed.
	statusInterval = 10 * time.Second
)

// sanitizedHeaders are the request headers whose value the request logger replaces with
// "<redacted>" before logging: the middleware's defaults (Authorization, Proxy-Authorization and
// Cookie) and the API key headers a client of local inference servers carries. Every other
// header is logged as it came.
func sanitizedHeaders() []string {
	headers := append([]string(nil), httplog.DefaultSanitizeHeaders...)
	return append(headers, "X-Api-Key", "Api-Key")
}

// newHTTPLogger returns the request logger of the proxy: the middleware of the router, which logs
// every request with the request ID its handlers read, and dumps the request and response bodies
// at the COMPLETE log level up to maxLoggedBodyBytes.
func newHTTPLogger(logger *slog.Logger) *httplog.Logger {
	return httplog.New(logger, &httplog.Config{
		RequestDumpLogLevel:  COMPLETE,
		ResponseDumpLogLevel: COMPLETE,
		BodyMaxRead:          maxLoggedBodyBytes,
		SanitizeHeaders:      sanitizedHeaders(),
	})
}

// newServeMux builds the routing table of the proxy, serving the given ordered virtual
// model names. The handlers log through logger and count the requests they rewrote in
// modifiedRequests.
func newServeMux(httpCli *http.Client, target *url.URL, cfg Config, profiles map[string]ModelProfile,
	virtualModels []string, limits bodyLimits, httplogger *httplog.Logger, logger *slog.Logger,
	modifiedRequests *atomic.Int64) *http.ServeMux {
	mux := http.NewServeMux()
	// Explicit handlers for POST paths that need transformation
	mux.HandleFunc("POST /tokenize", httplogger.LogFunc(
		tokenizeHandler(httpCli, target, cfg, profiles, logger, modifiedRequests, limits),
	))
	mux.HandleFunc("POST /v1/responses", httplogger.LogFunc(
		responsesHandler(httpCli, target, cfg, profiles, logger, modifiedRequests, limits),
	))
	mux.HandleFunc("POST /v1/chat/completions", httplogger.LogFunc(
		chatCompletionsHandler(httpCli, target, cfg, profiles, logger, modifiedRequests, limits),
	))
	mux.HandleFunc("POST /v1/completions", httplogger.LogFunc(
		legacyCompletionsHandler(httpCli, target, cfg, profiles, logger, modifiedRequests, limits),
	))
	// Models endpoint handler (enriches backend models with virtual model names)
	mux.HandleFunc("GET /v1/models", httplogger.LogFunc(
		modelsHandler(httpCli, target, cfg, profiles, virtualModels, limits, logger),
	))
	// Health check endpoint (not logged)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"healthy"}`))
	})
	// Catch-all for all other paths (passthrough)
	mux.HandleFunc("/", httplogger.LogFunc(passthroughHandler(httpCli, target, logger)))
	return mux
}

// newHTTPClient returns the HTTP client forwarding requests to the backend, from the default
// transport of the process.
func newHTTPClient() (*http.Client, error) {
	return newHTTPClientFrom(http.DefaultTransport)
}

// newHTTPClientFrom returns an HTTP client whose transport is a clone of defaultTransport: the
// connections are its own, setting the configuration on http.DefaultTransport would change a
// global of the process, and a bare http.Transport loses the defaults (proxy from the environment,
// dial and handshake timeouts, expect-continue timeout, idle connections, HTTP/2 attempt). It has
// no timeout: LLM inference duration is client-dependent, and a client disconnect cancels the
// request upstream. It follows no redirect: one is the backend's answer, relayed like any other,
// and following it would turn a POST into a GET and send the client's headers to another host.
func newHTTPClientFrom(defaultTransport http.RoundTripper) (*http.Client, error) {
	transport, ok := defaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("the default HTTP transport was replaced")
	}
	return &http.Client{
		Transport: transport.Clone(),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

func main() {
	if err := command(os.Stderr, os.LookupEnv).Run(context.Background(), os.Args); err != nil {
		printExitError(os.Stderr, err)
		os.Exit(1)
	}
}

// runProxy serves the proxy configured by cfg, logging to logs, until ctx is done. The steps of
// the startup run in order, a failure returning its error before anything tells systemd the proxy
// is ready: the notifier is taken first, so that nothing started inherits NOTIFY_SOCKET, then the
// logs open, the HTTP client and the listener are made, and the server serves. armSecondSignal,
// when not nil, is what makes a second signal end the process at once once the graceful shutdown
// started; see serve and armSecondSignal.
func runProxy(ctx context.Context, logs io.Writer, cfg Config, armSecondSignal func()) error {
	// before anything inherits the environment it names the socket in
	notifier := takeNotifySocket()

	// Build the virtual model registry: the ordered virtual model names are derived once
	// and everything that names them reads this slice.
	virtualModels := virtualModelNames(cfg.VirtualModelPrefix, cfg.EnableExtendedModels)
	profiles := buildModelProfiles(cfg.VirtualModelPrefix, virtualModels)

	// Init
	logLevel := parseLogLevel(cfg.LogLevel)
	logger := slog.New(newLogHandler(logs, logLevel))
	// Warn if COMPLETE log level is enabled: the level is parsed as everywhere else, so every
	// accepted spelling of it warns.
	if logLevel == COMPLETE {
		logger.Warn("COMPLETE log level enabled - request header values outside the sanitized list and original request, rewritten request and response bodies up to 64 KiB will be logged, including potentially sensitive data",
			slog.Int("max_logged_body_bytes", maxLoggedBodyBytes),
			slog.String("log_level", cfg.LogLevel),
		)
	}
	backendURL, err := url.Parse(cfg.Target)
	if err != nil {
		// What the parser could not read it would name, credentials and all: the message stays
		// about the configuration, not about what it holds. The configuration refuses a target
		// that does not parse before this runs, and a caller that hands runProxy one is refused
		// here rather than served with no URL to forward to.
		return errors.New("failed to parse the backend URL")
	}

	// Define HTTP handlers and middleware
	httplogger := newHTTPLogger(logger)
	// The counter of the requests this proxy rewrote, which its status line reports
	var modifiedRequests atomic.Int64
	// Create pooled HTTP client for forwarding requests
	httpClient, err := newHTTPClient()
	if err != nil {
		return fmt.Errorf("failed to build the HTTP client: %w", err)
	}
	server := newServer(newServeMux(httpClient, backendURL, cfg, profiles, virtualModels,
		defaultBodyLimits(), httplogger, logger, &modifiedRequests), cfg, logger)
	// Listening is the last step of the startup: a port already taken fails it here, before
	// anything tells systemd the proxy is ready.
	listener, err := net.Listen("tcp", listenAddress(cfg.Listen, cfg.Port))
	if err != nil {
		return fmt.Errorf("failed to start the HTTP server: %w", err)
	}

	// Start server
	logger.Info("starting reverse proxy server",
		slog.String("version", version.String()),
		slog.String("listen", cfg.Listen),
		slog.Int("port", cfg.Port),
		slog.String("target", backendURL.Redacted()),
		slog.String("served_model", cfg.ServedModelName),
		slog.String("virtual_model_prefix", cfg.VirtualModelPrefix),
		slog.Bool("extended_models", cfg.EnableExtendedModels),
		slog.Bool("enforce_sampling_params", cfg.EnforceSamplingParams),
		slog.Bool("chat_reasoning_effort", cfg.ChatReasoningEffort),
		slog.Int("virtual_models", len(virtualModels)),
	)
	return serve(ctx, logger, listener, notifier, server, httplogger, &modifiedRequests, statusInterval, armSecondSignal)
}

// armSecondSignal makes the next SIGINT or SIGTERM end the process at once, instead of waiting for
// the drain the first one started. It installs a handler of its own rather than leaving the signals
// at their default disposition: a process that is the container's PID 1 is not ended by a signal
// left at its default disposition, which Linux discards, so the handler is what ends it there. The
// process exits with 128+signal, the status a shell reports of a process the signal ended.
func armSecondSignal() {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-signals
		code := 1
		if number, isNumber := sig.(syscall.Signal); isNumber {
			code = 128 + int(number)
		}
		os.Exit(code)
	}()
}

// listenAddress returns the address the proxy listens on: the host and port of the configuration,
// with an IPv6 host between brackets.
func listenAddress(listen string, port int) string {
	return net.JoinHostPort(listen, strconv.Itoa(port))
}

// newServer returns the HTTP server of the proxy serving handler on the configured address. It
// bounds how long a client may take to send the headers of a request and how long an idle
// connection is kept, and leaves the read and the write of a request unbounded: LLM inference
// duration is client-dependent, and a client disconnect cancels the request context, which
// propagates to the upstream.
func newServer(handler http.Handler, cfg Config, logger *slog.Logger) *http.Server {
	return &http.Server{
		Addr:              listenAddress(cfg.Listen, cfg.Port),
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// net/http would otherwise print its errors through the log package, outside the logs
		ErrorLog: log.New(&errorLog{logger: logger}, "", 0),
	}
}

// serve serves the proxy on listener until ctx is done. It returns early if serving fails, the
// error of the server (a closed listener, http.ErrServerClosed, counting as a clean end).
// Started by systemd with Type=notify, it tells it the proxy is ready once the server accepts, its
// status while serving (see runStatus), and stopping before the in-flight requests are drained: the
// listener is closed at once, and Shutdown gets stopTimeout to let the requests under way end
// before the remaining connections are cut. interval is how often runStatus renders the status line.
// The status line stops before systemd is told the proxy is stopping, so nothing is reported as
// status while the requests in flight drain. armSecondSignal, when not nil, is called as the drain
// starts, before anything is logged about it: the signal that stopped the proxy has done its work,
// so the handling it needed is replaced by one that ends the process on a second signal instead of
// waiting for the drain.
func serve(ctx context.Context, logger *slog.Logger, listener net.Listener, notifier notifier, server *http.Server,
	httplogger *httplog.Logger, modifiedRequests *atomic.Int64, interval time.Duration,
	armSecondSignal func()) error {
	served := make(chan error, 1)
	go func() {
		served <- server.Serve(listener)
	}()
	// The listener accepts already: with Type=notify, systemctl start returns now, or reports the
	// failure of any step of the startup before.
	if err := notifier.notify("READY=1"); err != nil {
		logger.Warn("failed to tell systemd the proxy is ready", "error", err)
	}
	// The status reporter is stopped by the drain, not by ctx: it is the drain that tells systemd
	// the proxy is stopping, and no status line is rendered once it did.
	statusCtx, stopStatus := context.WithCancel(context.WithoutCancel(ctx))
	statusDone := make(chan struct{})
	go func() {
		defer close(statusDone)
		runStatus(statusCtx, logger, notifier, listener.Addr().String(),
			func() uint64 { return httplogger.TotalRequests() },
			func() int64 { return modifiedRequests.Load() },
			interval,
		)
	}()
	defer func() {
		stopStatus()
		<-statusDone
	}()
	select {
	case err := <-served:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("failed to serve: %w", err)
		}
		return nil
	case <-ctx.Done():
	}
	// Whatever stops the proxy (SIGINT or SIGTERM from systemd), systemd shows it stopping while the
	// requests in flight drain. The status line is no longer reported once it is: the reporter is
	// stopped and waited for before systemd is told, so a line it was rendering cannot follow the
	// stopping notification.
	stopStatus()
	<-statusDone
	if err := notifier.notify("STOPPING=1"); err != nil {
		logger.Warn("failed to tell systemd the proxy is stopping", "error", err)
	}
	// The signal the drain was started by has done its work: the handling it needed is replaced by
	// one that ends the process on a second signal, so that signal ends it at once instead of
	// waiting for the requests in flight to end.
	if armSecondSignal != nil {
		armSecondSignal()
	}
	logger.Info("shutting down HTTP server...",
		slog.Duration("grace_period", stopTimeout),
	)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), stopTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		logger.Error("failed to shutdown HTTP server properly", "error", err)
		_ = server.Close()
	}
	return nil
}

// runStatus tells systemd the status line of the proxy serving at address, now then every
// interval, until ctx is done. requests and modified give the counts the line shows, once
// serving: the line is sent only when it changed since it was last told, and a failure to tell it
// is logged once, until a notification succeeds again.
func runStatus(ctx context.Context, logger *slog.Logger, notifier notifier, address string,
	requests func() uint64, modified func() int64, interval time.Duration) {
	line := func() string {
		return fmt.Sprintf("serving on %s · %d requests served · %d modified",
			address, requests(), modified())
	}
	sent, failing := "", false
	tell := func() {
		status := line()
		if status == sent {
			return
		}
		if err := notifier.notify("STATUS=" + status); err != nil {
			if !failing {
				logger.Warn("failed to tell systemd the status of the proxy", "error", err)
				failing = true
			}
			return
		}
		sent, failing = status, false
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		tell()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
