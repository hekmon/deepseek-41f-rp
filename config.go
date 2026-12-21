package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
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
	target, err := url.Parse(c.Target)
	if err != nil {
		// The parser names the target it could not read in its error, credentials and all: what
		// the proxy reports stays about the configuration, never about what it holds.
		return errors.New("target is not a URL")
	}
	if target.User != nil {
		// The proxy never sent the credentials of the target anywhere, and a target carrying them
		// is a mistake it says out loud rather than drops silently: neither the name nor the
		// password is repeated back.
		return errors.New("target must not carry credentials (a username or a password)")
	}
	if target.Scheme != "http" && target.Scheme != "https" {
		return errors.New("target must be an http or https URL")
	}
	if target.Host == "" {
		return errors.New("target must name a host")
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

// The environment variable of each flag: it supplies the default of the flag it is named
// after, every flag reading DEEPSEEK41F_RP_<UPPER_SNAKE_FLAG> but --served-model, which reads
// DEEPSEEK41F_RP_SERVED_MODEL_NAME.
const (
	envListen                = "DEEPSEEK41F_RP_LISTEN"
	envPort                  = "DEEPSEEK41F_RP_PORT"
	envTarget                = "DEEPSEEK41F_RP_TARGET"
	envLogLevel              = "DEEPSEEK41F_RP_LOGLEVEL"
	envServedModelName       = "DEEPSEEK41F_RP_SERVED_MODEL_NAME"
	envVirtualModelPrefix    = "DEEPSEEK41F_RP_VIRTUAL_MODEL_PREFIX"
	envEnableExtendedModels  = "DEEPSEEK41F_RP_ENABLE_EXTENDED_MODELS"
	envEnforceSamplingParams = "DEEPSEEK41F_RP_ENFORCE_SAMPLING_PARAMS"
	envChatReasoningEffort   = "DEEPSEEK41F_RP_CHAT_REASONING_EFFORT"
)

// envKind is how the value of an environment variable is read for the flag it feeds.
type envKind int

const (
	// kindString takes the environment value literally, the empty string included.
	kindString envKind = iota
	// kindInt and kindBool read an integer or a boolean, and no value at all when the
	// environment value is not one: what an empty or unparseable value means for such a
	// flag is configFromCommand's business, not urfave/cli's.
	kindInt
	kindBool
)

// envDefault gives one flag its default from its environment variable, through urfave/cli's
// value source chain: the command line wins over this source, which wins over the compiled
// default of the flag.
//
// urfave/cli asks the sources of a flag for a value only when the command line did not give
// that flag, and it counts a value this source supplies as a value of the flag. A flag
// urfave/cli holds no value for is therefore a flag the command line left out that this source
// could not fill either, and configFromCommand reads such an integer or boolean flag from the
// environment itself, where an empty or unparseable value is an error rather than a default.
type envDefault struct {
	envName string
	kind    envKind
	getenv  func(string) (string, bool)
}

// Lookup returns the default urfave/cli gives the flag: the environment value as it stands for
// a string flag, and for an integer or a boolean flag the value normalized to the form its
// flag parses. An integer or boolean value that does not parse is no default at all: urfave/cli
// would fail on it in its own words and count the flag as given, and what such a value is
// reported as belongs to configFromCommand, which names the variable it came from.
func (s *envDefault) Lookup() (string, bool) {
	raw, exists := s.getenv(s.envName)
	if !exists {
		return "", false
	}
	switch s.kind {
	case kindString:
		return raw, true
	case kindInt:
		value, err := strconv.Atoi(raw)
		if err != nil {
			return "", false
		}
		return strconv.Itoa(value), true
	default:
		value, err := strconv.ParseBool(raw)
		if err != nil {
			return "", false
		}
		return strconv.FormatBool(value), true
	}
}

// String and GoString name the source in the errors urfave/cli tells about a value it cannot
// read.
func (s *envDefault) String() string { return fmt.Sprintf("environment variable %q", s.envName) }

func (s *envDefault) GoString() string { return fmt.Sprintf("&envDefault{envName:%q}", s.envName) }

// defaultText returns what the help shows as the flag's default: the environment value
// verbatim when the variable exists and holds something, the empty string quoted when it
// exists and is empty, and nothing when it does not exist, which leaves urfave/cli to print
// the compiled default.
func (s *envDefault) defaultText() string {
	raw, exists := s.getenv(s.envName)
	switch {
	case !exists:
		return ""
	case raw == "":
		return `""`
	default:
		return raw
	}
}

// configFlags returns the flags of the command line of the proxy and the environment source of
// each flag's default. A new set at each call: a flag keeps the value it was given on the last
// run. Each flag is given once, as the last value silently winning would hide a mistake in a
// copied command line.
func configFlags(getenv func(string) (string, bool)) ([]cli.Flag, map[string]*envDefault) {
	sources := make(map[string]*envDefault, 9)
	source := func(flagName, envName string, kind envKind) *envDefault {
		src := &envDefault{envName: envName, kind: kind, getenv: getenv}
		sources[flagName] = src
		return src
	}
	stringFlag := func(name, envName, value, usage string) *cli.StringFlag {
		src := source(name, envName, kindString)
		return &cli.StringFlag{
			Name:        name,
			OnlyOnce:    true,
			Value:       value,
			Usage:       usage,
			Sources:     cli.NewValueSourceChain(src),
			DefaultText: src.defaultText(),
		}
	}
	intFlag := func(name, envName string, value int, usage string) *cli.IntFlag {
		src := source(name, envName, kindInt)
		return &cli.IntFlag{
			Name:        name,
			OnlyOnce:    true,
			Value:       value,
			Usage:       usage,
			Sources:     cli.NewValueSourceChain(src),
			DefaultText: src.defaultText(),
		}
	}
	boolFlag := func(name, envName, usage string) *cli.BoolFlag {
		src := source(name, envName, kindBool)
		return &cli.BoolFlag{
			Name:        name,
			OnlyOnce:    true,
			Usage:       usage,
			Sources:     cli.NewValueSourceChain(src),
			DefaultText: src.defaultText(),
		}
	}
	return []cli.Flag{
		stringFlag("listen", envListen, "0.0.0.0",
			"the IP address to listen on"),
		intFlag("port", envPort, 9000,
			"the port to listen on, between 1 and 65535"),
		stringFlag("target", envTarget, "http://127.0.0.1:8000",
			"the backend to forward requests to, an http(s) URL with an optional base path, the default being a local vLLM"),
		stringFlag("loglevel", envLogLevel, slog.LevelInfo.String(),
			"the minimum level of the logs: COMPLETE, DEBUG, INFO, WARN or ERROR"),
		stringFlag("served-model", envServedModelName, "",
			"the name of the model the backend serves, which the proxy forwards as"),
		stringFlag("virtual-model-prefix", envVirtualModelPrefix, "deepseek41f",
			"the prefix of the virtual model names the proxy exposes"),
		boolFlag("enable-extended-models", envEnableExtendedModels,
			"also expose the preset models on top of the base one: <prefix>-instruct and <prefix>-thinking-<level> for every effort level"),
		boolFlag("enforce-sampling-params", envEnforceSamplingParams,
			"always set temperature and top_p to 1.0, even when the client sent its own values"),
		boolFlag("chat-reasoning-effort", envChatReasoningEffort,
			"ask for reasoning off with the chat template's own value instead of the one inference servers accept"),
	}, sources
}

// configFromCommand returns the configuration the flags of cmd and the environment give. A flag
// given on the command line always wins, even over an environment variable that holds nothing
// or holds what its type cannot read; a flag left out takes the value of its environment
// variable as its default, and the compiled default when that variable does not exist. An
// integer or boolean variable that is empty or unparseable is an error, and the configuration
// is validated before it is returned. An argument that is not a flag is an error as well.
func configFromCommand(cmd *cli.Command, sources map[string]*envDefault) (Config, error) {
	var cfg Config
	// Every setting is a flag, and a boolean flag takes no separate value: the "false" of
	// --flag false is left here with the flag turned on. The argument is not repeated, as it may
	// be a target carrying credentials.
	if cmd.Args().Present() {
		return cfg, errors.New("unexpected argument that is not a flag (a boolean flag takes its value as --flag=false)")
	}
	// A string flag needs nothing more than the command: urfave/cli has already resolved it
	// from the command line, then the environment source, then the compiled default, and an
	// environment value is taken literally, the empty string included.
	cfg.Listen = cmd.String("listen")
	cfg.Target = cmd.String("target")
	cfg.LogLevel = cmd.String("loglevel")
	cfg.ServedModelName = cmd.String("served-model")
	cfg.VirtualModelPrefix = cmd.String("virtual-model-prefix")

	var err error
	if cfg.Port, err = intFlagValue(cmd, "port", sources["port"]); err != nil {
		return cfg, err
	}
	if cfg.EnableExtendedModels, err = boolFlagValue(cmd, "enable-extended-models", sources["enable-extended-models"]); err != nil {
		return cfg, err
	}
	if cfg.EnforceSamplingParams, err = boolFlagValue(cmd, "enforce-sampling-params", sources["enforce-sampling-params"]); err != nil {
		return cfg, err
	}
	if cfg.ChatReasoningEffort, err = boolFlagValue(cmd, "chat-reasoning-effort", sources["chat-reasoning-effort"]); err != nil {
		return cfg, err
	}

	return cfg, cfg.Validate()
}

// intFlagValue returns the value an integer flag takes: the command line's when the flag was
// given there, whatever the environment holds — the environment value is then never read, so
// it cannot fail the load — the environment variable's when the flag was left out and the
// variable exists, and the compiled default when it does not. A variable that exists and holds
// nothing, only whitespace or no integer at all is an error naming it. A parsed value goes
// through Validate like any other.
func intFlagValue(cmd *cli.Command, flagName string, src *envDefault) (int, error) {
	value := cmd.Int(flagName)
	// urfave/cli holds a value for the flag when the command line gave it one, and when the
	// command line left it out and this source could fill it: value is the flag's either way.
	// A flag urfave/cli holds no value for is one the command line left out whose variable is
	// missing or unreadable, which is what this reads.
	if cmd.IsSet(flagName) {
		return value, nil
	}
	raw, exists := src.getenv(src.envName)
	if !exists {
		return value, nil
	}
	if _, err := strconv.Atoi(raw); err != nil {
		return 0, invalidEnvValue(src.envName, raw, err)
	}
	return value, nil
}

// boolFlagValue returns the value a boolean flag takes, on the same terms as intFlagValue.
func boolFlagValue(cmd *cli.Command, flagName string, src *envDefault) (bool, error) {
	value := cmd.Bool(flagName)
	if cmd.IsSet(flagName) {
		return value, nil
	}
	raw, exists := src.getenv(src.envName)
	if !exists {
		return value, nil
	}
	if _, err := strconv.ParseBool(raw); err != nil {
		return false, invalidEnvValue(src.envName, raw, err)
	}
	return value, nil
}

// invalidEnvValue is the error of an environment value the type of its flag cannot read.
func invalidEnvValue(envName, raw string, err error) error {
	return fmt.Errorf("invalid value for %s=%q: %w", envName, raw, err)
}

// loadConfig parses args and the environment into a Config. Every call builds its own command,
// so a process (or a test) can load a configuration more than once.
func loadConfig(args []string, getenv func(string) (string, bool)) (Config, error) {
	flags, sources := configFlags(getenv)
	var cfg Config
	loaded := false
	cmd := &cli.Command{
		Name:    "deepseek-41f-rp",
		Version: version.String(),
		Flags:   flags,
		// a configuration loading shows nothing: it only gives a Config or an error, and what
		// shows the help and the errors to a person is command()
		Writer:    io.Discard,
		ErrWriter: io.Discard,
		Action: func(_ context.Context, cmd *cli.Command) error {
			var err error
			if cfg, err = configFromCommand(cmd, sources); err != nil {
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
// through getenv. A new one at each call: a command keeps the state of its last run. Building
// it reads the environment as well, so that the help shows the values the variables give the
// flags.
func command(logs io.Writer, getenv func(string) (string, bool)) *cli.Command {
	flags, sources := configFlags(getenv)
	return &cli.Command{
		Name:    "deepseek-41f-rp",
		Usage:   "proxy an OpenAI-compatible client to DeepSeek v4.1 Flash, spreading reasoning efforts across the model's scale",
		Version: version.String(),
		Flags:   flags,
		Action: func(ctx context.Context, cmd *cli.Command) error {
			cfg, err := configFromCommand(cmd, sources)
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}
			ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			// The proxy is handed what ends it on a second signal: the handler of its own is
			// installed first, so that the signals are never left at their default disposition,
			// which a second signal needs to be delivered to the handler rather than to a PID 1
			// the kernel drops it for.
			return runProxy(ctx, logs, cfg, func() {
				armSecondSignal()
				stop()
			})
		},
	}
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
