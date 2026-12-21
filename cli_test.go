package main

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/hekmon/deepseek-41f-rp/internal/version"
)

// helpOf returns the help the command line prints for an environment, under the given help
// spelling. The command line answers the help and returns.
func helpOf(t *testing.T, arg string, getenv func(string) (string, bool)) string {
	t.Helper()
	cmd := command(io.Discard, getenv)
	var out bytes.Buffer
	cmd.Writer = &out
	if err := cmd.Run(context.Background(), []string{"deepseek-41f-rp", arg}); err != nil {
		t.Fatalf("Run(%q): %v", arg, err)
	}
	return out.String()
}

// helpFlagLine returns the line of a generated help that describes the flag named name.
func helpFlagLine(t *testing.T, help, name string) string {
	t.Helper()
	for _, line := range strings.Split(help, "\n") {
		if fields := strings.Fields(line); len(fields) > 0 && fields[0] == "--"+name {
			return line
		}
	}
	t.Fatalf("the help has no line for --%s:\n%s", name, help)
	return ""
}

// flagDefault is one flag of the generated help and the default its line must end with.
type flagDefault struct {
	flag        string
	defaultText string
}

// assertHelpDefaults fails unless the help line of every flag ends with the default text it is given:
// the help of a flag carries its default at the end of its line, after the usage it serves.
func assertHelpDefaults(t *testing.T, help string, wants []flagDefault) {
	t.Helper()
	for _, want := range wants {
		line := helpFlagLine(t, help, want.flag)
		if !strings.HasSuffix(line, want.defaultText) {
			t.Errorf("--%s: want the line to end with %q, got %q", want.flag, want.defaultText, line)
		}
	}
}

// TestCommand guards the command line of the proxy: --help and --version are answered without
// running the proxy nor loading a configuration, the help shows the values the environment
// variables give the flags, the flags keep working under both spellings, and a flag given twice
// is refused rather than the last value silently winning.
func TestCommand(t *testing.T) {
	t.Run("the version is told", func(t *testing.T) {
		for _, arg := range []string{"--version", "-v"} {
			t.Run(arg, func(t *testing.T) {
				cmd := command(io.Discard, noEnv)
				var out bytes.Buffer
				cmd.Writer = &out
				if err := cmd.Run(context.Background(), []string{"deepseek-41f-rp", arg}); err != nil {
					t.Fatalf("Run(%q): %v", arg, err)
				}
				if want := "deepseek-41f-rp version " + version.String() + "\n"; out.String() != want {
					t.Errorf("Run(%q): want %q, got %q", arg, want, out.String())
				}
			})
		}
	})

	t.Run("the version starts nothing", func(t *testing.T) {
		// building the command reads the environment for the defaults the help shows; an
		// Action that ran would fail on the missing served model instead of answering, which
		// --version does without one
		cmd := command(io.Discard, noEnv)
		cmd.Writer = io.Discard
		if err := cmd.Run(context.Background(), []string{"deepseek-41f-rp", "--version"}); err != nil {
			t.Errorf("Run(--version): %v", err)
		}
	})

	t.Run("the help is shown", func(t *testing.T) {
		for _, arg := range []string{"--help", "-h"} {
			t.Run(arg, func(t *testing.T) {
				cmd := command(io.Discard, noEnv)
				var out bytes.Buffer
				cmd.Writer = &out
				if err := cmd.Run(context.Background(), []string{"deepseek-41f-rp", arg}); err != nil {
					t.Fatalf("Run(%q): %v", arg, err)
				}
				help := out.String()
				for _, want := range []string{
					cmd.Name,
					cmd.Usage,
					"--listen",
					"--served-model",
					"--version",
					"the IP address to listen on",
					"the name of the model the backend serves",
					"an http(s) URL with an optional base path",
					"print the version",
				} {
					if !strings.Contains(help, want) {
						t.Errorf("Run(%q): want %q in the help, got:\n%s", arg, want, help)
					}
				}
			})
		}
	})

	t.Run("the help shows the environment values as the defaults", func(t *testing.T) {
		// A variable that exists is the default its flag shows, the empty string shown
		// quoted, while the variables that do not exist leave the compiled defaults alone.
		env := envLookup(map[string]string{
			"DEEPSEEK41F_RP_LISTEN":                 "127.0.0.1",
			"DEEPSEEK41F_RP_PORT":                   "9101",
			"DEEPSEEK41F_RP_LOGLEVEL":               "",
			"DEEPSEEK41F_RP_ENABLE_EXTENDED_MODELS": "true",
		})
		for _, arg := range []string{"--help", "-h"} {
			t.Run(arg, func(t *testing.T) {
				help := helpOf(t, arg, env)
				assertHelpDefaults(t, help, []flagDefault{
					{"listen", "(default: 127.0.0.1)"},
					{"port", "(default: 9101)"},
					{"loglevel", `(default: "")`},
					{"enable-extended-models", "(default: true)"},
					// the variables that do not exist leave the compiled defaults
					{"target", `(default: "http://127.0.0.1:8000")`},
					{"virtual-model-prefix", `(default: "deepseek41f")`},
				})
				// --served-model has no compiled default, and neither boolean flag without a
				// variable shows one either
				for _, flag := range []string{"served-model", "enforce-sampling-params", "chat-reasoning-effort"} {
					if line := helpFlagLine(t, help, flag); strings.Contains(line, "(default") {
						t.Errorf("--%s: want no default in the help line, got %q", flag, line)
					}
				}
			})
		}
	})

	t.Run("the help shows a malformed environment value verbatim", func(t *testing.T) {
		// The help prints what the variables hold without reading them as their flag's type:
		// an integer or boolean value the flag cannot parse is shown as it stands, and the
		// help is still answered rather than refused.
		env := envLookup(map[string]string{
			"DEEPSEEK41F_RP_PORT":                    "http",
			"DEEPSEEK41F_RP_ENFORCE_SAMPLING_PARAMS": "maybe",
			"DEEPSEEK41F_RP_SERVED_MODEL_NAME":       "deepseek-ai/DeepSeek-V4.1-Flash",
		})
		help := helpOf(t, "--help", env)
		assertHelpDefaults(t, help, []flagDefault{
			{"port", "(default: http)"},
			{"enforce-sampling-params", "(default: maybe)"},
			{"served-model", "(default: deepseek-ai/DeepSeek-V4.1-Flash)"},
		})
	})

	t.Run("a flag given twice is refused", func(t *testing.T) {
		cmd := command(io.Discard, noEnv)
		// the usage urfave/cli prints with the refusal goes nowhere in a test
		cmd.Writer, cmd.ErrWriter = io.Discard, io.Discard
		// --port 0 fails the configuration validation, so that a regression of OnlyOnce
		// fails here instead of starting the proxy on port 9000 and hanging the test
		err := cmd.Run(context.Background(), []string{"deepseek-41f-rp",
			"--port", "0", "--served-model", "one", "--served-model", "two"})
		if err == nil || !strings.Contains(err.Error(), "can't duplicate this flag") {
			t.Errorf("want the repeated flag refused, got %v", err)
		}
	})

	// Every flag of the command line is given once: a second spelling of any of them is
	// refused rather than the last value silently winning.
	t.Run("every flag given twice is refused", func(t *testing.T) {
		service := []string{"--served-model", "deepseek-ai/DeepSeek-V4.1-Flash"}
		for _, tt := range []struct {
			flag  string
			value string
		}{
			{flag: "listen", value: "127.0.0.1"},
			{flag: "port", value: "9100"},
			{flag: "target", value: "http://backend.test:8000"},
			{flag: "loglevel", value: "DEBUG"},
			{flag: "served-model", value: "deepseek-ai/DeepSeek-V4.1-Flash"},
			{flag: "virtual-model-prefix", value: "deepseek41f"},
			{flag: "enable-extended-models", value: "true"},
			{flag: "enforce-sampling-params", value: "true"},
			{flag: "chat-reasoning-effort", value: "true"},
		} {
			t.Run(tt.flag, func(t *testing.T) {
				args := append(append([]string{}, service...),
					"--"+tt.flag, tt.value, "--"+tt.flag, tt.value)
				_, err := loadConfig(args, noEnv)
				if err == nil || !strings.Contains(err.Error(), "can't duplicate this flag") {
					t.Errorf("want the repeated flag refused, got %v", err)
				}
			})
		}
	})

	// What is left after the flags is refused: a boolean flag takes no separate value, so the
	// "false" of --flag false would otherwise be dropped and the flag turned on.
	t.Run("arguments that are not flags are refused", func(t *testing.T) {
		service := []string{"--served-model", "deepseek-ai/DeepSeek-V4.1-Flash"}
		for _, args := range [][]string{
			{"--enforce-sampling-params", "false"},
			{"stray"},
			{"stray", "--port", "9100"},
			{"--", "--port", "9100"},
			{"http://user:hunter2@backend.test"},
		} {
			t.Run(strings.Join(args, " "), func(t *testing.T) {
				_, err := loadConfig(append(append([]string{}, service...), args...), noEnv)
				if err == nil || !strings.Contains(err.Error(), "unexpected argument") {
					t.Fatalf("want the stray argument refused, got %v", err)
				}
				if strings.Contains(err.Error(), "hunter2") {
					t.Errorf("want the argument not repeated, got %v", err)
				}
			})
		}
	})

	t.Run("both spellings of every flag load the same configuration", func(t *testing.T) {
		const servedModel = "deepseek-ai/DeepSeek-V4.1-Flash"
		values := []string{
			"served-model", servedModel,
			"listen", "127.0.0.1",
			"port", "9100",
			"target", "http://backend.test:8000",
			"loglevel", "DEBUG",
			"virtual-model-prefix", "custom",
		}
		switches := []string{"enable-extended-models", "enforce-sampling-params", "chat-reasoning-effort"}
		spell := func(dash string, boolValue string) []string {
			args := make([]string, 0, len(values)+2*len(switches))
			for i := 0; i < len(values); i += 2 {
				args = append(args, dash+values[i], values[i+1])
			}
			for _, name := range switches {
				args = append(args, dash+name+"="+boolValue)
			}
			return args
		}
		for _, boolValue := range []string{"true", "false"} {
			t.Run("booleans "+boolValue, func(t *testing.T) {
				single, err := loadConfig(spell("-", boolValue), noEnv)
				if err != nil {
					t.Fatalf("loadConfig with single dashes: %v", err)
				}
				double, err := loadConfig(spell("--", boolValue), noEnv)
				if err != nil {
					t.Fatalf("loadConfig with double dashes: %v", err)
				}
				if single != double {
					t.Errorf("single dashes give %+v, double dashes %+v", single, double)
				}
				want := Config{
					Listen:                "127.0.0.1",
					Port:                  9100,
					Target:                "http://backend.test:8000",
					LogLevel:              "DEBUG",
					ServedModelName:       servedModel,
					VirtualModelPrefix:    "custom",
					EnableExtendedModels:  boolValue == "true",
					EnforceSamplingParams: boolValue == "true",
					ChatReasoningEffort:   boolValue == "true",
				}
				if single != want {
					t.Errorf("want %+v, got %+v", want, single)
				}
			})
		}
	})

	t.Run("help and version do not configure the proxy", func(t *testing.T) {
		// the configuration loading of a test has no one to show a help to: it says it loaded none
		for _, arg := range []string{"--help", "-h", "--version", "-v"} {
			t.Run(arg, func(t *testing.T) {
				if _, err := loadConfig([]string{arg}, noEnv); err == nil {
					t.Errorf("loadConfig(%q): want an error, got none", arg)
				}
			})
		}
	})
}
