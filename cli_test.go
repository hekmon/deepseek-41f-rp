package main

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/hekmon/deepseek-41f-rp/internal/version"
)

// TestCommand guards the command line of the proxy: --help and --version are answered without
// running the proxy nor reading a configuration, the flags keep working under both spellings, and
// a flag given twice is refused rather than the last value silently winning.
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
		// an Action that ran would read the environment, then fail on the missing served model,
		// which --version answers without
		cmd := command(io.Discard, func(name string) (string, bool) {
			t.Errorf("the environment was read (%s) for the version", name)
			return "", false
		})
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
					"print the version",
				} {
					if !strings.Contains(help, want) {
						t.Errorf("Run(%q): want %q in the help, got:\n%s", arg, want, help)
					}
				}
			})
		}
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

	t.Run("a duplicated flag refuses the configuration", func(t *testing.T) {
		_, err := loadConfig([]string{"--served-model", "one", "--served-model", "two"}, noEnv)
		if err == nil || !strings.Contains(err.Error(), "can't duplicate this flag") {
			t.Errorf("want the repeated flag refused, got %v", err)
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
