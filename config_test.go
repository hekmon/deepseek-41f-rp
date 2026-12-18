package main

import (
	"log/slog"
	"os"
	"strconv"
	"strings"
	"testing"
)

func TestConfigLoad(t *testing.T) {
	const servedModel = "deepseek-ai/DeepSeek-V4.1-Flash"

	t.Run("documented defaults", func(t *testing.T) {
		cfg, err := loadConfig([]string{"-served-model", servedModel}, noEnv)
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		if cfg.Listen != "0.0.0.0" {
			t.Errorf("listen: want 0.0.0.0, got %q", cfg.Listen)
		}
		if cfg.Port != 9000 {
			t.Errorf("port: want 9000, got %d", cfg.Port)
		}
		if cfg.Target != "http://127.0.0.1:8000" {
			t.Errorf("target: want http://127.0.0.1:8000, got %q", cfg.Target)
		}
		if cfg.LogLevel != "INFO" {
			t.Errorf("loglevel: want INFO, got %q", cfg.LogLevel)
		}
		if cfg.VirtualModelPrefix != "deepseek41f" {
			t.Errorf("virtual-model-prefix: want deepseek41f, got %q", cfg.VirtualModelPrefix)
		}
		if cfg.EnableExtendedModels {
			t.Error("enable-extended-models: want false, got true")
		}
		if cfg.EnforceSamplingParams {
			t.Error("enforce-sampling-params: want false, got true")
		}
		if cfg.ChatReasoningEffort {
			t.Error("chat-reasoning-effort: want false, got true")
		}
		if cfg.ServedModelName != servedModel {
			t.Errorf("served-model: want %q, got %q", servedModel, cfg.ServedModelName)
		}
	})

	t.Run("flags override the defaults", func(t *testing.T) {
		cfg, err := loadConfig([]string{
			"-served-model", servedModel,
			"-listen", "127.0.0.1",
			"-port", "9100",
			"-target", "http://backend.test:8000",
			"-loglevel", "DEBUG",
			"-virtual-model-prefix", "custom",
			"-enable-extended-models",
			"-enforce-sampling-params",
			"-chat-reasoning-effort",
		}, noEnv)
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		if cfg.Listen != "127.0.0.1" || cfg.Port != 9100 {
			t.Errorf("listen: want 127.0.0.1:9100, got %s:%d", cfg.Listen, cfg.Port)
		}
		if cfg.Target != "http://backend.test:8000" {
			t.Errorf("target: want http://backend.test:8000, got %q", cfg.Target)
		}
		if cfg.LogLevel != "DEBUG" {
			t.Errorf("loglevel: want DEBUG, got %q", cfg.LogLevel)
		}
		if cfg.VirtualModelPrefix != "custom" {
			t.Errorf("virtual-model-prefix: want custom, got %q", cfg.VirtualModelPrefix)
		}
		if !cfg.EnableExtendedModels || !cfg.EnforceSamplingParams || !cfg.ChatReasoningEffort {
			t.Errorf("boolean flags: want all true, got extended=%v enforce=%v chat=%v",
				cfg.EnableExtendedModels, cfg.EnforceSamplingParams, cfg.ChatReasoningEffort)
		}
	})

	// Every flag has an environment variable: --served-model reads
	// DEEPSEEK41F_RP_SERVED_MODEL_NAME, every other flag DEEPSEEK41F_RP_<UPPER_SNAKE_FLAG>.
	// A variable that exists is the default of the flag it is named after: the flag left out
	// of the command line takes its value, and the flag given on the command line keeps its
	// own value, whatever the variable holds.
	//
	// Each entry spells the flag both ways: left out with the variable as its default, and
	// given on the command line, its value the compiled default or --flag=false included.
	// flagSpelling is a command line that gives a flag a value of its own, and what the flag reads
	// with it.
	type flagSpelling struct {
		name string
		args []string
		want string
	}
	// withServedModel is the command line of the cases whose flag is not the served model: the
	// served model has no default of its own, so it is the one flag the others have to give.
	withServedModel := []string{"-served-model", servedModel}
	envDefaults := []struct {
		name string
		env  map[string]string
		read func(Config) string
		// fromEnv is what the flag reads when it is left out: the variable's value
		fromEnv string
		// args is the command line the case is given, before the spelling of the flag it tests
		args []string
		// spellings are command lines that give the flag a value of its own, and what the
		// flag reads with them
		spellings []flagSpelling
	}{
		{
			name:    "served model",
			args:    nil,
			env:     map[string]string{"DEEPSEEK41F_RP_SERVED_MODEL_NAME": "from-env"},
			read:    func(c Config) string { return c.ServedModelName },
			fromEnv: "from-env",
			spellings: []flagSpelling{
				{"another value", []string{"--served-model", servedModel}, servedModel},
			},
		},
		{
			name:    "listen",
			args:    withServedModel,
			env:     map[string]string{"DEEPSEEK41F_RP_LISTEN": "127.0.0.1"},
			read:    func(c Config) string { return c.Listen },
			fromEnv: "127.0.0.1",
			spellings: []flagSpelling{
				{"another value", []string{"--listen", "10.0.0.1"}, "10.0.0.1"},
				{"its compiled default", []string{"--listen", "0.0.0.0"}, "0.0.0.0"},
			},
		},
		{
			name:    "port",
			args:    withServedModel,
			env:     map[string]string{"DEEPSEEK41F_RP_PORT": "9999"},
			read:    func(c Config) string { return strconv.Itoa(c.Port) },
			fromEnv: "9999",
			spellings: []flagSpelling{
				{"another value", []string{"--port", "9001"}, "9001"},
				{"its compiled default", []string{"--port", "9000"}, "9000"},
			},
		},
		{
			name:    "target",
			args:    withServedModel,
			env:     map[string]string{"DEEPSEEK41F_RP_TARGET": "http://from-env.test:8000"},
			read:    func(c Config) string { return c.Target },
			fromEnv: "http://from-env.test:8000",
			spellings: []flagSpelling{
				{"another value", []string{"--target", "http://flag.test:8000"}, "http://flag.test:8000"},
				{"its compiled default", []string{"--target", "http://127.0.0.1:8000"}, "http://127.0.0.1:8000"},
			},
		},
		{
			name:    "loglevel",
			args:    withServedModel,
			env:     map[string]string{"DEEPSEEK41F_RP_LOGLEVEL": "WARN"},
			read:    func(c Config) string { return c.LogLevel },
			fromEnv: "WARN",
			spellings: []flagSpelling{
				{"another value", []string{"--loglevel", "DEBUG"}, "DEBUG"},
				{"its compiled default", []string{"--loglevel", "INFO"}, "INFO"},
			},
		},
		{
			name:    "virtual model prefix",
			args:    withServedModel,
			env:     map[string]string{"DEEPSEEK41F_RP_VIRTUAL_MODEL_PREFIX": "from-env"},
			read:    func(c Config) string { return c.VirtualModelPrefix },
			fromEnv: "from-env",
			spellings: []flagSpelling{
				{"another value", []string{"--virtual-model-prefix", "from-flag"}, "from-flag"},
				{"its compiled default", []string{"--virtual-model-prefix", "deepseek41f"}, "deepseek41f"},
			},
		},
		{
			name:    "enable extended models",
			args:    withServedModel,
			env:     map[string]string{"DEEPSEEK41F_RP_ENABLE_EXTENDED_MODELS": "true"},
			read:    func(c Config) string { return strconv.FormatBool(c.EnableExtendedModels) },
			fromEnv: "true",
			spellings: []flagSpelling{
				{"its compiled default, spelled out", []string{"--enable-extended-models=false"}, "false"},
			},
		},
		{
			name:    "enforce sampling params",
			args:    withServedModel,
			env:     map[string]string{"DEEPSEEK41F_RP_ENFORCE_SAMPLING_PARAMS": "true"},
			read:    func(c Config) string { return strconv.FormatBool(c.EnforceSamplingParams) },
			fromEnv: "true",
			spellings: []flagSpelling{
				{"its compiled default, spelled out", []string{"--enforce-sampling-params=false"}, "false"},
			},
		},
		{
			name:    "chat reasoning effort",
			args:    withServedModel,
			env:     map[string]string{"DEEPSEEK41F_RP_CHAT_REASONING_EFFORT": "true"},
			read:    func(c Config) string { return strconv.FormatBool(c.ChatReasoningEffort) },
			fromEnv: "true",
			spellings: []flagSpelling{
				{"its compiled default, spelled out", []string{"--chat-reasoning-effort=false"}, "false"},
			},
		},
	}
	for _, tt := range envDefaults {
		t.Run("the environment supplies the default/"+tt.name, func(t *testing.T) {
			cfg, err := loadConfig(tt.args, envLookup(tt.env))
			if err != nil {
				t.Fatalf("loadConfig: %v", err)
			}
			if got := tt.read(cfg); got != tt.fromEnv {
				t.Errorf("want %q from the environment, got %q", tt.fromEnv, got)
			}
		})
		for _, spelling := range tt.spellings {
			t.Run("the flag wins over the environment/"+tt.name+"/"+spelling.name, func(t *testing.T) {
				cfg, err := loadConfig(append(append([]string(nil), tt.args...), spelling.args...), envLookup(tt.env))
				if err != nil {
					t.Fatalf("loadConfig: %v", err)
				}
				if got := tt.read(cfg); got != spelling.want {
					t.Errorf("want %q from the flag, got %q", spelling.want, got)
				}
			})
		}
	}

	t.Run("an explicit flag wins over an empty or unparseable environment value", func(t *testing.T) {
		// The environment value is never read for a flag given on the command line, so it
		// cannot replace the flag's value nor make the load fail.
		for _, tt := range []struct {
			name string
			env  map[string]string
			args []string
			read func(Config) string
			want string
		}{
			{
				name: "empty port",
				env:  map[string]string{"DEEPSEEK41F_RP_PORT": ""},
				args: []string{"--served-model", servedModel, "--port", "9100"},
				read: func(c Config) string { return strconv.Itoa(c.Port) },
				want: "9100",
			},
			{
				name: "unparseable port",
				env:  map[string]string{"DEEPSEEK41F_RP_PORT": "http"},
				args: []string{"--served-model", servedModel, "--port", "9100"},
				read: func(c Config) string { return strconv.Itoa(c.Port) },
				want: "9100",
			},
			{
				name: "unparseable enable extended models",
				env:  map[string]string{"DEEPSEEK41F_RP_ENABLE_EXTENDED_MODELS": "maybe"},
				args: []string{"--served-model", servedModel, "--enable-extended-models=false"},
				read: func(c Config) string { return strconv.FormatBool(c.EnableExtendedModels) },
				want: "false",
			},
			{
				name: "empty chat reasoning effort",
				env:  map[string]string{"DEEPSEEK41F_RP_CHAT_REASONING_EFFORT": ""},
				args: []string{"--served-model", servedModel, "--chat-reasoning-effort"},
				read: func(c Config) string { return strconv.FormatBool(c.ChatReasoningEffort) },
				want: "true",
			},
			{
				name: "empty target",
				env:  map[string]string{"DEEPSEEK41F_RP_TARGET": ""},
				args: []string{"--served-model", servedModel, "--target", "http://flag.test:8000"},
				read: func(c Config) string { return c.Target },
				want: "http://flag.test:8000",
			},
			{
				name: "empty virtual model prefix",
				env:  map[string]string{"DEEPSEEK41F_RP_VIRTUAL_MODEL_PREFIX": ""},
				args: []string{"--served-model", servedModel, "--virtual-model-prefix", "from-flag"},
				read: func(c Config) string { return c.VirtualModelPrefix },
				want: "from-flag",
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				cfg, err := loadConfig(tt.args, envLookup(tt.env))
				if err != nil {
					t.Fatalf("loadConfig: %v", err)
				}
				if got := tt.read(cfg); got != tt.want {
					t.Errorf("want %q from the flag, got %q", tt.want, got)
				}
			})
		}
	})

	// A flag token consumed as another flag's value, or appearing after --, is not a flag the
	// command line gives: the value it spells is the other flag's, and the flag it names is left
	// out, to its environment variable or its compiled default. Each case names the served model
	// the command line reads, which is the flag token when one was taken as its value.
	t.Run("arguments that are not a flag", func(t *testing.T) {
		for _, tt := range []struct {
			name string
			args []string
			// wantServedModel is the served model the command line reads.
			wantServedModel string
		}{
			{
				name:            "a flag token consumed as the value of the previous flag",
				args:            []string{"--served-model", "--port"},
				wantServedModel: "--port",
			},
			{
				name:            "a flag token after --",
				args:            []string{"--served-model", servedModel, "--", "--port", "9100"},
				wantServedModel: servedModel,
			},
		} {
			for _, env := range []struct {
				name string
				env  map[string]string
				want string
			}{
				{name: "no environment variable", env: nil, want: "9000"},
				{
					name: "its environment variable",
					env:  map[string]string{"DEEPSEEK41F_RP_PORT": "9999"},
					want: "9999",
				},
			} {
				t.Run(tt.name+"/"+env.name, func(t *testing.T) {
					cfg, err := loadConfig(tt.args, envLookup(env.env))
					if err != nil {
						t.Fatalf("loadConfig: %v", err)
					}
					if got := strconv.Itoa(cfg.Port); got != env.want {
						t.Errorf("port: want %q, got %q", env.want, got)
					}
					if cfg.ServedModelName != tt.wantServedModel {
						t.Errorf("served-model: want %q, got %q", tt.wantServedModel, cfg.ServedModelName)
					}
				})
			}
		}
	})

	t.Run("the served model has no default of its own", func(t *testing.T) {
		// Left out and without an environment variable, the served model stays empty, which
		// the validation of the configuration rejects.
		cfg, err := loadConfig(nil, noEnv)
		if err == nil {
			t.Fatalf("loadConfig: want an error for the missing served model, got %+v", cfg)
		}
		if !strings.Contains(err.Error(), "served model name") {
			t.Errorf("loadConfig: want an error about the served model name, got %v", err)
		}
		if cfg.ServedModelName != "" {
			t.Errorf("served-model: want it empty, got %q", cfg.ServedModelName)
		}
	})

	t.Run("an empty string env makes a required field empty", func(t *testing.T) {
		// A string environment value is taken literally, the empty string included, and the
		// flag it fills is left out, so the empty value is the configuration's and the
		// validation rejects it.
		for _, tt := range []struct {
			name   string
			env    map[string]string
			args   []string
			detail string
		}{
			{
				name:   "served model",
				env:    map[string]string{"DEEPSEEK41F_RP_SERVED_MODEL_NAME": ""},
				args:   nil,
				detail: "served model name",
			},
			{
				name:   "listen",
				env:    map[string]string{"DEEPSEEK41F_RP_LISTEN": ""},
				args:   []string{"-served-model", servedModel},
				detail: "listen address",
			},
			{
				name:   "target",
				env:    map[string]string{"DEEPSEEK41F_RP_TARGET": ""},
				args:   []string{"-served-model", servedModel},
				detail: "target",
			},
			{
				name:   "loglevel",
				env:    map[string]string{"DEEPSEEK41F_RP_LOGLEVEL": ""},
				args:   []string{"-served-model", servedModel},
				detail: "log level",
			},
			{
				name:   "virtual model prefix",
				env:    map[string]string{"DEEPSEEK41F_RP_VIRTUAL_MODEL_PREFIX": ""},
				args:   []string{"-served-model", servedModel},
				detail: "virtual model prefix",
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				_, err := loadConfig(tt.args, envLookup(tt.env))
				if err == nil {
					t.Fatal("loadConfig: want an error for an empty environment value, got none")
				}
				if !strings.Contains(err.Error(), tt.detail) {
					t.Errorf("loadConfig: want an error about %q, got %v", tt.detail, err)
				}
			})
		}
	})

	t.Run("empty or unparseable env for an integer or boolean flag", func(t *testing.T) {
		for _, tt := range []struct {
			name string
			env  map[string]string
		}{
			{"empty port", map[string]string{"DEEPSEEK41F_RP_PORT": ""}},
			{"unparseable port", map[string]string{"DEEPSEEK41F_RP_PORT": "http"}},
			{"whitespace-only port", map[string]string{"DEEPSEEK41F_RP_PORT": " "}},
			{"port with surrounding whitespace", map[string]string{"DEEPSEEK41F_RP_PORT": " 9000 "}},
			{"empty enable extended models", map[string]string{"DEEPSEEK41F_RP_ENABLE_EXTENDED_MODELS": ""}},
			{"unparseable enforce sampling params", map[string]string{"DEEPSEEK41F_RP_ENFORCE_SAMPLING_PARAMS": "maybe"}},
			{"whitespace-only enforce sampling params", map[string]string{"DEEPSEEK41F_RP_ENFORCE_SAMPLING_PARAMS": " "}},
			{"empty chat reasoning effort", map[string]string{"DEEPSEEK41F_RP_CHAT_REASONING_EFFORT": ""}},
		} {
			t.Run(tt.name, func(t *testing.T) {
				_, err := loadConfig([]string{"-served-model", servedModel}, envLookup(tt.env))
				if err == nil {
					t.Fatal("loadConfig: want an error, got none")
				}
				// the error names the variable the value came from
				for envName := range tt.env {
					if !strings.Contains(err.Error(), envName) {
						t.Errorf("loadConfig: want an error about %s, got %v", envName, err)
					}
				}
			})
		}
	})

	t.Run("a parsed environment value is validated", func(t *testing.T) {
		// the port parses, so the load reaches the validation, which rejects the range
		for _, port := range []string{"0", "65536", "-1"} {
			t.Run(port, func(t *testing.T) {
				_, err := loadConfig([]string{"-served-model", servedModel}, envLookup(map[string]string{"DEEPSEEK41F_RP_PORT": port}))
				if err == nil {
					t.Fatal("loadConfig: want an error for an out of range port, got none")
				}
				if !strings.Contains(err.Error(), "port must be between 1 and 65535") {
					t.Errorf("loadConfig: want the port range error, got %v", err)
				}
			})
		}
	})

	t.Run("the process environment is read", func(t *testing.T) {
		for name, value := range map[string]string{
			"DEEPSEEK41F_RP_LISTEN":                  "127.0.0.1",
			"DEEPSEEK41F_RP_PORT":                    "9101",
			"DEEPSEEK41F_RP_TARGET":                  "http://from-env.test:8000",
			"DEEPSEEK41F_RP_LOGLEVEL":                "WARN",
			"DEEPSEEK41F_RP_SERVED_MODEL_NAME":       "from-env",
			"DEEPSEEK41F_RP_VIRTUAL_MODEL_PREFIX":    "from-env",
			"DEEPSEEK41F_RP_ENABLE_EXTENDED_MODELS":  "true",
			"DEEPSEEK41F_RP_ENFORCE_SAMPLING_PARAMS": "true",
			"DEEPSEEK41F_RP_CHAT_REASONING_EFFORT":   "true",
		} {
			t.Setenv(name, value)
		}
		cfg, err := loadConfig(nil, os.LookupEnv)
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		if cfg.Listen != "127.0.0.1" || cfg.Port != 9101 || cfg.Target != "http://from-env.test:8000" ||
			cfg.LogLevel != "WARN" || cfg.ServedModelName != "from-env" || cfg.VirtualModelPrefix != "from-env" ||
			!cfg.EnableExtendedModels || !cfg.EnforceSamplingParams || !cfg.ChatReasoningEffort {
			t.Errorf("the environment values were not all applied: %+v", cfg)
		}
	})

	t.Run("validation", func(t *testing.T) {
		valid := Config{
			Listen:             "0.0.0.0",
			Port:               9000,
			Target:             "http://localhost:8000",
			LogLevel:           "INFO",
			ServedModelName:    servedModel,
			VirtualModelPrefix: testPrefix,
		}
		if err := valid.Validate(); err != nil {
			t.Errorf("a config with a non-empty served model and prefix and the documented defaults must be accepted, got %v", err)
		}
		for _, tt := range []struct {
			name string
			cfg  func(Config) Config
		}{
			{"empty served model", func(c Config) Config { c.ServedModelName = ""; return c }},
			{"empty prefix", func(c Config) Config { c.VirtualModelPrefix = ""; return c }},
			{"empty listen", func(c Config) Config { c.Listen = ""; return c }},
			{"empty target", func(c Config) Config { c.Target = ""; return c }},
			{"empty log level", func(c Config) Config { c.LogLevel = ""; return c }},
			{"port zero", func(c Config) Config { c.Port = 0; return c }},
			{"port too high", func(c Config) Config { c.Port = 65536; return c }},
			{"target that is not a URL", func(c Config) Config { c.Target = "http://[::1"; return c }},
			{"target without a scheme", func(c Config) Config { c.Target = "://backend.test"; return c }},
			{"target without a host", func(c Config) Config { c.Target = "http://"; return c }},
			{"target with a host and no scheme", func(c Config) Config { c.Target = "backend.test:8000"; return c }},
			{"target with another scheme", func(c Config) Config { c.Target = "ftp://backend.test:8000"; return c }},
			{"target with no scheme at all", func(c Config) Config { c.Target = "backend.test"; return c }},
		} {
			t.Run(tt.name, func(t *testing.T) {
				if err := tt.cfg(valid).Validate(); err == nil {
					t.Error("Validate: want an error, got none")
				}
			})
		}

		// A target is an http or https URL, whose base path prefixes every forwarded path.
		for _, target := range []string{
			"http://127.0.0.1:8000",
			"https://backend.test",
			"http://backend.test:8000/base/path",
			"https://backend.test/my%2Fbase/",
			"http://[::1]:8000",
		} {
			t.Run("accepted target "+target, func(t *testing.T) {
				accepted := valid
				accepted.Target = target
				if err := accepted.Validate(); err != nil {
					t.Errorf("Validate(%q): want it accepted, got %v", target, err)
				}
			})
		}
	})
}

// TestTargetCredentialsRejected covers a configured target carrying credentials: the proxy never
// sends them anywhere, so such a target is refused, whichever way it was configured, and the error
// the proxy answers with repeats neither the username nor the password. A malformed target says
// nothing of what it held either, as the error of the URL parser names the URL it could not read.
func TestTargetCredentialsRejected(t *testing.T) {
	const (
		username = "target-user-must-not-be-echoed"
		password = "target-password-must-not-be-echoed"
	)
	// credentialed are the targets a configuration may name, and which the proxy refuses.
	credentialed := []struct {
		name   string
		target string
	}{
		{name: "a username and a password", target: "http://" + username + ":" + password + "@backend.test:8000"},
		{name: "a username only", target: "http://" + username + "@backend.test:8000"},
		{name: "a password only", target: "http://:" + password + "@backend.test:8000"},
		{name: "a username and a password under a base path",
			target: "https://" + username + ":" + password + "@backend.test:8000/base/path"},
	}

	// The two ways a configuration is given: the flag of the command line, and the environment
	// variable of that flag.
	sources := []struct {
		name string
		args func(target string) []string
		env  func(target string) map[string]string
	}{
		{
			name: "flag",
			args: func(target string) []string {
				return []string{"--served-model", testServedModel, "--target", target}
			},
			env: func(string) map[string]string { return nil },
		},
		{
			name: "environment",
			args: func(string) []string { return []string{"--served-model", testServedModel} },
			env: func(target string) map[string]string {
				return map[string]string{"DEEPSEEK41F_RP_TARGET": target}
			},
		},
	}

	// noCredential fails unless the error names neither the username nor the password it was
	// given.
	noCredential := func(t *testing.T, err error) {
		t.Helper()
		for _, secret := range []string{username, password} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("the error repeats %q: %v", secret, err)
			}
		}
	}

	for _, source := range sources {
		for _, tt := range credentialed {
			t.Run(source.name+"/"+tt.name, func(t *testing.T) {
				_, err := loadConfig(source.args(tt.target), envLookup(source.env(tt.target)))
				if err == nil {
					t.Fatalf("loadConfig(%q): want a target with credentials refused, got no error", tt.target)
				}
				noCredential(t, err)
			})
		}

		// A malformed target is refused as well, and its error names none of what it held.
		for _, tt := range []struct {
			name   string
			target string
		}{
			{name: "a host that does not close", target: "http://" + username + ":" + password + "@[::1"},
			{name: "a port that is not a number", target: "http://" + username + ":" + password + "@backend.test:port"},
		} {
			t.Run(source.name+"/a malformed target/"+tt.name, func(t *testing.T) {
				_, err := loadConfig(source.args(tt.target), envLookup(source.env(tt.target)))
				if err == nil {
					t.Fatalf("loadConfig(%q): want a malformed target refused, got no error", tt.target)
				}
				noCredential(t, err)
			})
		}
	}

	// A target naming no credentials is accepted, as every credential-free target is.
	for _, target := range []string{
		"http://127.0.0.1:8000",
		"https://backend.test",
		"http://backend.test:8000/base/path",
		"http://[::1]:8000",
	} {
		for _, source := range sources {
			t.Run("an accepted target/"+source.name+"/"+target, func(t *testing.T) {
				cfg, err := loadConfig(source.args(target), envLookup(source.env(target)))
				if err != nil {
					t.Fatalf("loadConfig(%q): want it accepted, got %v", target, err)
				}
				if cfg.Target != target {
					t.Errorf("target: want %q, got %q", target, cfg.Target)
				}
			})
		}
	}

	// Validate says the same of a configuration it is given directly.
	valid := Config{
		Listen:             "0.0.0.0",
		Port:               9000,
		Target:             "http://localhost:8000",
		LogLevel:           "INFO",
		ServedModelName:    testServedModel,
		VirtualModelPrefix: testPrefix,
	}
	for _, tt := range credentialed {
		t.Run("Validate/"+tt.name, func(t *testing.T) {
			cfg := valid
			cfg.Target = tt.target
			err := cfg.Validate()
			if err == nil {
				t.Fatalf("Validate(%q): want it refused, got no error", tt.target)
			}
			noCredential(t, err)
		})
	}
}

func TestParseLogLevel(t *testing.T) {
	tests := []struct {
		input string
		want  slog.Level
	}{
		{"COMPLETE", COMPLETE},
		{"DEBUG", slog.LevelDebug},
		{"INFO", slog.LevelInfo},
		{"WARN", slog.LevelWarn},
		{"ERROR", slog.LevelError},
		{"unknown", slog.LevelInfo},
		{"info", slog.LevelInfo},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := parseLogLevel(tt.input)
			if got != tt.want {
				t.Errorf("parseLogLevel(%q) = %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}
