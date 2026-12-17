package main

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hashicorp/go-cleanhttp"
	"github.com/hekmon/httplog/v3"
	autoslog "github.com/iguanesolutions/auto-slog/v2"
	sysd "github.com/iguanesolutions/go-systemd/v6"
	sysdnotify "github.com/iguanesolutions/go-systemd/v6/notify"
)

const (
	stopTimeout = 3 * time.Minute
)

var (
	logger           *slog.Logger
	modifiedRequests atomic.Int64
)

// newServeMux builds the routing table of the proxy.
func newServeMux(httpCli *http.Client, target *url.URL, cfg Config, profiles map[string]ModelProfile,
	httplogger *httplog.Logger) *http.ServeMux {
	mux := http.NewServeMux()
	virtualModels := virtualModelNames(cfg.VirtualModelPrefix, cfg.EnableExtendedModels)
	// Explicit handlers for POST paths that need transformation
	mux.HandleFunc("POST /tokenize", httplogger.LogFunc(
		tokenize(httpCli, target, cfg, profiles),
	))
	mux.HandleFunc("POST /v1/responses", httplogger.LogFunc(
		responses(httpCli, target, cfg, profiles),
	))
	mux.HandleFunc("POST /v1/chat/completions", httplogger.LogFunc(
		transform(httpCli, target, cfg, profiles),
	))
	mux.HandleFunc("POST /v1/completions", httplogger.LogFunc(
		legacyCompletions(httpCli, target, cfg, profiles),
	))
	// Models endpoint handler (enriches backend models with virtual model names)
	mux.HandleFunc("GET /v1/models", httplogger.LogFunc(
		models(httpCli, target, cfg, profiles, virtualModels),
	))
	// Health check endpoint (not logged)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"status":"healthy"}`))
	})
	// Catch-all for all other paths (passthrough)
	mux.HandleFunc("/", httplogger.LogFunc(passthrough(httpCli, target)))
	return mux
}

func main() {
	cfg, err := LoadConfig()
	if err != nil {
		log.Fatalf("load config: %s\n", err)
	}

	// Build the virtual model registry
	profiles := buildModelProfiles(cfg.VirtualModelPrefix, cfg.EnableExtendedModels)
	virtualModels := virtualModelNames(cfg.VirtualModelPrefix, cfg.EnableExtendedModels)

	// Init
	logLevel := parseLogLevel(cfg.LogLevel)
	logger = autoslog.NewLogger(slog.HandlerOptions{
		AddSource: logLevel <= slog.LevelDebug,
		Level:     logLevel,
	})
	// Warn if COMPLETE log level is enabled
	if cfg.LogLevel == COMPLETE_LEVEL {
		logger.Warn("COMPLETE log level enabled - full request/response bodies will be logged, including potentially sensitive data",
			slog.String("log_level", cfg.LogLevel),
		)
	}
	backendURL, err := url.Parse(cfg.Target)
	if err != nil {
		logger.Error("failed to parse backend URL", slog.Any("error", err))
		os.Exit(1)
	}

	// Define HTTP handlers and middleware
	httplogger := httplog.New(logger, &httplog.Config{
		RequestDumpLogLevel:  COMPLETE,
		ResponseDumpLogLevel: COMPLETE,
	})
	// Create pooled HTTP client for forwarding requests
	httpClient := cleanhttp.DefaultPooledClient()
	server := &http.Server{
		Addr:    fmt.Sprintf("%s:%d", cfg.Listen, cfg.Port),
		Handler: newServeMux(httpClient, backendURL, cfg, profiles, httplogger),
	}
	// Prepare clean stop
	// Intentionally no ReadTimeout/WriteTimeout: LLM inference duration is client-dependent.
	// Client disconnect cancels the request context, which propagates to the upstream.
	signalStopCtx, signalStopCtxCancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer signalStopCtxCancel()
	go cleanStop(signalStopCtx, server)

	// Handle systemd if needed
	if invocationID, sysdStarted := sysd.GetInvocationID(); sysdStarted {
		logger.Info("systemd detected, activating systemd integration",
			slog.String("invocation_id", invocationID),
		)
		go systemdIntegration(signalStopCtx, httplogger)
	} else {
		logger.Debug("systemd not detected, skipping systemd integration")
	}

	// Start server
	logger.Info("starting reverse proxy server",
		slog.String("listen", cfg.Listen),
		slog.Int("port", cfg.Port),
		slog.String("target", backendURL.String()),
		slog.String("served_model", cfg.ServedModelName),
		slog.String("virtual_model_prefix", cfg.VirtualModelPrefix),
		slog.Bool("extended_models", cfg.EnableExtendedModels),
		slog.Bool("enforce_sampling_params", cfg.EnforceSamplingParams),
		slog.Bool("chat_reasoning_effort", cfg.ChatReasoningEffort),
		slog.Int("virtual_models", len(virtualModels)),
	)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		logger.Error("failed to start HTTP server", "err", err)
		os.Exit(1)
	}
}

func systemdIntegration(signalStopCtx context.Context, httplogger *httplog.Logger) {
	var err error
	if err = sysdnotify.Ready(); err != nil {
		logger.Error("failed to send systemd ready notification", "err", err)
	}
	sysdUpdateTicker := time.NewTicker(time.Minute)
	defer sysdUpdateTicker.Stop()
	for {
		select {
		case <-sysdUpdateTicker.C:
			logger.Debug("sending systemd status notification")
			if err = sysdnotify.Status(fmt.Sprintf("Modified %d requests on the %d proxified",
				modifiedRequests.Load(),
				httplogger.TotalRequests(),
			)); err != nil {
				logger.Error("failed to send systemd status notification", "err", err)
			}
		case <-signalStopCtx.Done():
			if err = sysdnotify.Stopping(); err != nil {
				logger.Error("failed to send systemd stopping notification", "err", err)
			}
			return
		}
	}
}

func cleanStop(signalStopCtx context.Context, server *http.Server) {
	<-signalStopCtx.Done()
	logger.Info("shutting down HTTP server...",
		slog.Duration("grace_period", stopTimeout),
	)
	ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		logger.Error("failed to shutdown HTTP server properly", "err", err)
	}
}
