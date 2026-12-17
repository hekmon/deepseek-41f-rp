package main

import (
	"log/slog"
	"os"
	"strings"
	"testing"
)

// envLookup returns a lookup function over a fixed environment, so a config test never
// reads the process environment.
func envLookup(env map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		value, exists := env[name]
		return value, exists
	}
}

// noEnv is an environment in which no variable is set.
var noEnv = envLookup(nil)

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

	// Every flag has an environment variable: -served-model reads
	// DEEPSEEK41F_RP_SERVED_MODEL_NAME, every other flag DEEPSEEK41F_RP_<UPPER_SNAKE_FLAG>.
	// A set variable wins over the flag value.
	envOverrides := []struct {
		name  string
		env   map[string]string
		args  []string
		check func(t *testing.T, cfg Config)
	}{
		{
			name: "served model",
			env:  map[string]string{"DEEPSEEK41F_RP_SERVED_MODEL_NAME": "from-env"},
			args: []string{"-served-model", servedModel},
			check: func(t *testing.T, cfg Config) {
				if cfg.ServedModelName != "from-env" {
					t.Errorf("served-model: want from-env, got %q", cfg.ServedModelName)
				}
			},
		},
		{
			name: "listen",
			env:  map[string]string{"DEEPSEEK41F_RP_LISTEN": "127.0.0.1"},
			args: []string{"-served-model", servedModel, "-listen", "10.0.0.1"},
			check: func(t *testing.T, cfg Config) {
				if cfg.Listen != "127.0.0.1" {
					t.Errorf("listen: want 127.0.0.1, got %q", cfg.Listen)
				}
			},
		},
		{
			name: "port",
			env:  map[string]string{"DEEPSEEK41F_RP_PORT": "9999"},
			args: []string{"-served-model", servedModel, "-port", "9001"},
			check: func(t *testing.T, cfg Config) {
				if cfg.Port != 9999 {
					t.Errorf("port: want 9999, got %d", cfg.Port)
				}
			},
		},
		{
			name: "target",
			env:  map[string]string{"DEEPSEEK41F_RP_TARGET": "http://from-env.test:8000"},
			args: []string{"-served-model", servedModel, "-target", "http://flag.test:8000"},
			check: func(t *testing.T, cfg Config) {
				if cfg.Target != "http://from-env.test:8000" {
					t.Errorf("target: want http://from-env.test:8000, got %q", cfg.Target)
				}
			},
		},
		{
			name: "loglevel",
			env:  map[string]string{"DEEPSEEK41F_RP_LOGLEVEL": "WARN"},
			args: []string{"-served-model", servedModel, "-loglevel", "DEBUG"},
			check: func(t *testing.T, cfg Config) {
				if cfg.LogLevel != "WARN" {
					t.Errorf("loglevel: want WARN, got %q", cfg.LogLevel)
				}
			},
		},
		{
			name: "virtual model prefix",
			env:  map[string]string{"DEEPSEEK41F_RP_VIRTUAL_MODEL_PREFIX": "from-env"},
			args: []string{"-served-model", servedModel, "-virtual-model-prefix", "from-flag"},
			check: func(t *testing.T, cfg Config) {
				if cfg.VirtualModelPrefix != "from-env" {
					t.Errorf("virtual-model-prefix: want from-env, got %q", cfg.VirtualModelPrefix)
				}
			},
		},
		{
			name: "enable extended models",
			env:  map[string]string{"DEEPSEEK41F_RP_ENABLE_EXTENDED_MODELS": "true"},
			args: []string{"-served-model", servedModel},
			check: func(t *testing.T, cfg Config) {
				if !cfg.EnableExtendedModels {
					t.Error("enable-extended-models: want true, got false")
				}
			},
		},
		{
			name: "enforce sampling params",
			env:  map[string]string{"DEEPSEEK41F_RP_ENFORCE_SAMPLING_PARAMS": "true"},
			args: []string{"-served-model", servedModel, "-enforce-sampling-params=false"},
			check: func(t *testing.T, cfg Config) {
				if !cfg.EnforceSamplingParams {
					t.Error("enforce-sampling-params: want true, got false")
				}
			},
		},
		{
			name: "chat reasoning effort",
			env:  map[string]string{"DEEPSEEK41F_RP_CHAT_REASONING_EFFORT": "true"},
			args: []string{"-served-model", servedModel},
			check: func(t *testing.T, cfg Config) {
				if !cfg.ChatReasoningEffort {
					t.Error("chat-reasoning-effort: want true, got false")
				}
			},
		},
	}
	for _, tt := range envOverrides {
		t.Run("env overrides flag/"+tt.name, func(t *testing.T) {
			cfg, err := loadConfig(tt.args, envLookup(tt.env))
			if err != nil {
				t.Fatalf("loadConfig: %v", err)
			}
			tt.check(t, cfg)
		})
	}

	t.Run("empty env overrides a string flag with the empty string", func(t *testing.T) {
		// The flag value is valid, so the load only fails because the empty environment
		// value replaced it and validation rejects the empty string.
		for _, tt := range []struct {
			name   string
			env    map[string]string
			args   []string
			detail string
		}{
			{
				name:   "served model",
				env:    map[string]string{"DEEPSEEK41F_RP_SERVED_MODEL_NAME": ""},
				args:   []string{"-served-model", servedModel},
				detail: "served model name",
			},
			{
				name:   "virtual model prefix",
				env:    map[string]string{"DEEPSEEK41F_RP_VIRTUAL_MODEL_PREFIX": ""},
				args:   []string{"-served-model", servedModel, "-virtual-model-prefix", "from-flag"},
				detail: "virtual model prefix",
			},
			{
				name:   "target",
				env:    map[string]string{"DEEPSEEK41F_RP_TARGET": ""},
				args:   []string{"-served-model", servedModel, "-target", "http://flag.test:8000"},
				detail: "target",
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
			{"empty enable extended models", map[string]string{"DEEPSEEK41F_RP_ENABLE_EXTENDED_MODELS": ""}},
			{"unparseable enforce sampling params", map[string]string{"DEEPSEEK41F_RP_ENFORCE_SAMPLING_PARAMS": "maybe"}},
			{"empty chat reasoning effort", map[string]string{"DEEPSEEK41F_RP_CHAT_REASONING_EFFORT": ""}},
		} {
			t.Run(tt.name, func(t *testing.T) {
				if _, err := loadConfig([]string{"-served-model", servedModel}, envLookup(tt.env)); err == nil {
					t.Fatal("loadConfig: want an error, got none")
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
		} {
			t.Run(tt.name, func(t *testing.T) {
				if err := tt.cfg(valid).Validate(); err == nil {
					t.Error("Validate: want an error, got none")
				}
			})
		}
	})
}

func TestConfigValidate(t *testing.T) {
	valid := Config{
		Listen:             "0.0.0.0",
		Port:               9000,
		Target:             "http://localhost:8000",
		LogLevel:           "INFO",
		ServedModelName:    "deepseek-ai/DeepSeek-V4.1-Flash",
		VirtualModelPrefix: "deepseek41f",
	}

	tests := []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{"valid", valid, false},
		{"empty listen", func() Config { c := valid; c.Listen = ""; return c }(), true},
		{"port zero", func() Config { c := valid; c.Port = 0; return c }(), true},
		{"port too high", func() Config { c := valid; c.Port = 70000; return c }(), true},
		{"empty target", func() Config { c := valid; c.Target = ""; return c }(), true},
		{"empty log level", func() Config { c := valid; c.LogLevel = ""; return c }(), true},
		{"empty model", func() Config { c := valid; c.ServedModelName = ""; return c }(), true},
		{"empty prefix", func() Config { c := valid; c.VirtualModelPrefix = ""; return c }(), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			if tt.wantErr && err == nil {
				t.Error("expected error, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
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
