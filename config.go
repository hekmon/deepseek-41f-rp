package main

import (
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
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

// loadConfig parses args and the environment into a Config. Every call builds its own
// flag set, so a process (or a test) can load a configuration more than once.
func loadConfig(args []string, getenv func(string) (string, bool)) (Config, error) {
	var cfg Config

	flags := flag.NewFlagSet("deepseek-41f-rp", flag.ContinueOnError)
	listen := flags.String("listen", "0.0.0.0", "IP address to listen on")
	port := flags.Int("port", 9000, "Port to listen on")
	target := flags.String("target", "http://127.0.0.1:8000", "Backend target, default is for a local vLLM")
	loglevel := flags.String("loglevel", slog.LevelInfo.String(), "Log level (COMPLETE, DEBUG, INFO, WARN, ERROR)")
	servedModel := flags.String("served-model", "", "Name of the served model")
	enableExtended := flags.Bool("enable-extended-models", false,
		"Expose the extended virtual models: <prefix>-instruct and <prefix>-thinking-<level> for every effort level")
	enforceSampling := flags.Bool("enforce-sampling-params", false,
		"Always set temperature and top_p to 1.0, even when the client sent its own values")
	chatReasoningEffort := flags.Bool("chat-reasoning-effort", false,
		"Send the chat template's own reasoning_effort value for reasoning off instead of the value inference servers accept")
	virtualModelPrefix := flags.String("virtual-model-prefix", "deepseek41f",
		"Prefix for virtual model names exposed by the proxy")

	if err := flags.Parse(args); err != nil {
		return cfg, err
	}

	cfg.Listen = getEnvOrFlag(*listen, "DEEPSEEK41F_RP_LISTEN", getenv)
	cfg.Target = getEnvOrFlag(*target, "DEEPSEEK41F_RP_TARGET", getenv)
	cfg.LogLevel = getEnvOrFlag(*loglevel, "DEEPSEEK41F_RP_LOGLEVEL", getenv)
	cfg.ServedModelName = getEnvOrFlag(*servedModel, "DEEPSEEK41F_RP_SERVED_MODEL_NAME", getenv)
	cfg.VirtualModelPrefix = getEnvOrFlag(*virtualModelPrefix, "DEEPSEEK41F_RP_VIRTUAL_MODEL_PREFIX", getenv)

	var err error
	if cfg.Port, err = getEnvOrFlagInt(*port, "DEEPSEEK41F_RP_PORT", getenv); err != nil {
		return cfg, err
	}
	if cfg.EnableExtendedModels, err = getEnvOrFlagBool(*enableExtended, "DEEPSEEK41F_RP_ENABLE_EXTENDED_MODELS", getenv); err != nil {
		return cfg, err
	}
	if cfg.EnforceSamplingParams, err = getEnvOrFlagBool(*enforceSampling, "DEEPSEEK41F_RP_ENFORCE_SAMPLING_PARAMS", getenv); err != nil {
		return cfg, err
	}
	if cfg.ChatReasoningEffort, err = getEnvOrFlagBool(*chatReasoningEffort, "DEEPSEEK41F_RP_CHAT_REASONING_EFFORT", getenv); err != nil {
		return cfg, err
	}

	return cfg, cfg.Validate()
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
