package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/hekmon/deepseek-41f-rp/internal/version"

	"github.com/urfave/cli/v3"
)

// COMPLETE is a log level more verbose than DEBUG for complete request/response dumps
const COMPLETE = slog.LevelDebug - 4
const COMPLETE_LEVEL = "COMPLETE"

type Config struct {
	Listen                string
	Port                  int
	Target                string
	LogLevel              string
	ServedModelName       string
	VirtualModelPrefix    string
	EnableExtendedModels  bool
	EnforceSamplingParams bool
	ChatReasoningEffort   bool
}

// Validate rejects missing and out of range configuration values.
func (c Config) Validate() error {
	if c.Listen == "" {
		return errors.New("listen address cannot be empty")
	}
	if c.Port < 1 || c.Port > 65535 {
		return errors.New("port must be between 1 and 65535")
	}
	if c.Target == "" {
		return errors.New("target cannot be empty")
	}
	if c.LogLevel == "" {
		return errors.New("log level cannot be empty")
	}
	if c.ServedModelName == "" {
		return errors.New("served model name cannot be empty")
	}
	if c.VirtualModelPrefix == "" {
		return errors.New("virtual model prefix cannot be empty")
	}
	return nil
}

// offWireValue returns the reasoning_effort value that turns reasoning off on the
// backend: the value every inference server accepts, or the DeepSeek chat template's own
// value when it is explicitly requested.
func (c Config) offWireValue() string {
	if c.ChatReasoningEffort {
		return offAliasChat
	}
	return offAliasNone
}

// LoadConfig parses the command line and the environment into a Config.
func LoadConfig() (Config, error) {
	return loadConfig(os.Args[1:], os.LookupEnv)
}

// configFlags returns the flags of the command line of the proxy. A new set at each call: a flag
// keeps the value it was given on the last run. Each flag is given once, as the last value
// silently winning would hide a mistake in a copied command line.
func configFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:     "listen",
			OnlyOnce: true,
			Value:    "0.0.0.0",
			Usage:    "the IP address to listen on",
		},
		&cli.IntFlag{
			Name:     "port",
			OnlyOnce: true,
			Value:    9000,
			Usage:    "the port to listen on, between 1 and 65535",
		},
		&cli.StringFlag{
			Name:     "target",
			OnlyOnce: true,
			Value:    "http://127.0.0.1:8000",
			Usage:    "the backend to forward requests to, the default being a local vLLM; a path in this URL prefixes every forwarded path",
		},
		&cli.StringFlag{
			Name:     "loglevel",
			OnlyOnce: true,
			Value:    slog.LevelInfo.String(),
			Usage:    "the minimum level of the logs: COMPLETE, DEBUG, INFO, WARN or ERROR",
		},
		&cli.StringFlag{
			Name:     "served-model",
			OnlyOnce: true,
			Usage:    "the name of the model the backend serves, which the proxy forwards as",
		},
		&cli.StringFlag{
			Name:     "virtual-model-prefix",
			OnlyOnce: true,
			Value:    "deepseek41f",
			Usage:    "the prefix of the virtual model names the proxy exposes",
		},
		&cli.BoolFlag{
			Name:     "enable-extended-models",
			OnlyOnce: true,
			Usage:    "also expose the preset models on top of the base one: <prefix>-instruct and <prefix>-thinking-<level> for every effort level",
		},
		&cli.BoolFlag{
			Name:     "enforce-sampling-params",
			OnlyOnce: true,
			Usage:    "always set temperature and top_p to 1.0, even when the client sent its own values",
		},
		&cli.BoolFlag{
			Name:     "chat-reasoning-effort",
			OnlyOnce: true,
			Usage:    "ask for reasoning off with the chat template's own value instead of the one inference servers accept",
		},
	}
}

// configFromCommand returns the configuration the flags of cmd and the environment give: a set
// environment variable wins over its flag, an integer or boolean variable that is empty or
// unparseable is an error, and the configuration is validated before it is returned.
func configFromCommand(cmd *cli.Command, getenv func(string) (string, bool)) (Config, error) {
	var cfg Config
	cfg.Listen = getEnvOrFlag(cmd.String("listen"), "DEEPSEEK41F_RP_LISTEN", getenv)
	cfg.Target = getEnvOrFlag(cmd.String("target"), "DEEPSEEK41F_RP_TARGET", getenv)
	cfg.LogLevel = getEnvOrFlag(cmd.String("loglevel"), "DEEPSEEK41F_RP_LOGLEVEL", getenv)
	cfg.ServedModelName = getEnvOrFlag(cmd.String("served-model"), "DEEPSEEK41F_RP_SERVED_MODEL_NAME", getenv)
	cfg.VirtualModelPrefix = getEnvOrFlag(cmd.String("virtual-model-prefix"), "DEEPSEEK41F_RP_VIRTUAL_MODEL_PREFIX", getenv)

	var err error
	if cfg.Port, err = getEnvOrFlagInt(cmd.Int("port"), "DEEPSEEK41F_RP_PORT", getenv); err != nil {
		return cfg, err
	}
	if cfg.EnableExtendedModels, err = getEnvOrFlagBool(cmd.Bool("enable-extended-models"), "DEEPSEEK41F_RP_ENABLE_EXTENDED_MODELS", getenv); err != nil {
		return cfg, err
	}
	if cfg.EnforceSamplingParams, err = getEnvOrFlagBool(cmd.Bool("enforce-sampling-params"), "DEEPSEEK41F_RP_ENFORCE_SAMPLING_PARAMS", getenv); err != nil {
		return cfg, err
	}
	if cfg.ChatReasoningEffort, err = getEnvOrFlagBool(cmd.Bool("chat-reasoning-effort"), "DEEPSEEK41F_RP_CHAT_REASONING_EFFORT", getenv); err != nil {
		return cfg, err
	}

	return cfg, cfg.Validate()
}

// loadConfig parses args and the environment into a Config. Every call builds its own command,
// so a process (or a test) can load a configuration more than once.
func loadConfig(args []string, getenv func(string) (string, bool)) (Config, error) {
	var cfg Config
	loaded := false
	cmd := &cli.Command{
		Name:    "deepseek-41f-rp",
		Version: version.String(),
		Flags:   configFlags(),
		// a configuration loading shows nothing: it only gives a Config or an error, and what
		// shows the help and the errors to a person is command()
		Writer:    io.Discard,
		ErrWriter: io.Discard,
		Action: func(_ context.Context, cmd *cli.Command) error {
			var err error
			if cfg, err = configFromCommand(cmd, getenv); err != nil {
				return err
			}
			loaded = true
			return nil
		},
	}
	if err := cmd.Run(context.Background(), append([]string{"deepseek-41f-rp"}, args...)); err != nil {
		return Config{}, err
	}
	if !loaded {
		// --help or --version was asked: urfave/cli answers it and returns without an Action
		return Config{}, errors.New("no configuration on this command line: it asked for the help or the version")
	}
	return cfg, nil
}

// command returns the command line of the proxy, logging to logs, and reading the environment
// through getenv. A new one at each call: a command keeps the state of its last run.
func command(logs io.Writer, getenv func(string) (string, bool)) *cli.Command {
	return &cli.Command{
		Name:    "deepseek-41f-rp",
		Usage:   "proxy an OpenAI-compatible client to DeepSeek v4.1 Flash, spreading reasoning efforts across the model's scale",
		Version: version.String(),
		Flags:   configFlags(),
		Action: func(ctx context.Context, cmd *cli.Command) error {
			cfg, err := configFromCommand(cmd, getenv)
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}
			ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			return runProxy(ctx, logs, cfg)
		},
	}
}

// getEnvOrFlag returns the environment value when the variable is set, the flag value
// otherwise. An environment variable set to the empty string overrides the flag.
func getEnvOrFlag(flagVal string, envName string, getenv func(string) (string, bool)) string {
	if envVal, exists := getenv(envName); exists {
		return envVal
	}
	return flagVal
}

// getEnvOrFlagInt returns the environment value parsed as an integer when the variable is
// set, the flag value otherwise. An empty or unparseable value is an error.
func getEnvOrFlagInt(flagVal int, envName string, getenv func(string) (string, bool)) (int, error) {
	if envVal, exists := getenv(envName); exists {
		intVal, err := strconv.Atoi(envVal)
		if err != nil {
			return 0, fmt.Errorf("invalid value for %s=%q: %w", envName, envVal, err)
		}
		return intVal, nil
	}
	return flagVal, nil
}

// getEnvOrFlagBool returns the environment value parsed as a boolean when the variable is
// set, the flag value otherwise. An empty or unparseable value is an error.
func getEnvOrFlagBool(flagVal bool, envName string, getenv func(string) (string, bool)) (bool, error) {
	if envVal, exists := getenv(envName); exists {
		boolVal, err := strconv.ParseBool(envVal)
		if err != nil {
			return false, fmt.Errorf("invalid value for %s=%q: %w", envName, envVal, err)
		}
		return boolVal, nil
	}
	return flagVal, nil
}

// parseLogLevel parses a log level string, including the COMPLETE level
func parseLogLevel(levelStr string) slog.Level {
	switch strings.ToUpper(levelStr) {
	case COMPLETE_LEVEL:
		return COMPLETE
	case "DEBUG":
		return slog.LevelDebug
	case "INFO":
		return slog.LevelInfo
	case "WARN":
		return slog.LevelWarn
	case "ERROR":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
