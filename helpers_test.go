package main

import (
	"errors"
	"net/http"
	"testing"
)

func TestApplySamplingDefaults(t *testing.T) {
	logger := testLogger()

	tests := []struct {
		name     string
		data     map[string]any
		enforce  bool
		wantTemp any
		wantTopP any
	}{
		{
			name:     "sets missing params",
			data:     map[string]any{},
			wantTemp: 1.0,
			wantTopP: 1.0,
		},
		{
			name:     "preserves existing when filling",
			data:     map[string]any{"temperature": 0.5},
			wantTemp: 0.5,
			wantTopP: 1.0,
		},
		{
			name:     "overrides existing when enforcing",
			data:     map[string]any{"temperature": 0.5, "top_p": 0.9},
			enforce:  true,
			wantTemp: 1.0,
			wantTopP: 1.0,
		},
		{
			name:     "keeps a client value when filling",
			data:     map[string]any{"temperature": 0.5, "top_p": 0.9, "top_k": 20},
			wantTemp: 0.5,
			wantTopP: 0.9,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := make(map[string]any, len(tt.data))
			for k, v := range tt.data {
				data[k] = v
			}
			applySamplingDefaults(data, tt.enforce, logger)
			if data["temperature"] != tt.wantTemp {
				t.Errorf("temperature: want %v, got %v", tt.wantTemp, data["temperature"])
			}
			if data["top_p"] != tt.wantTopP {
				t.Errorf("top_p: want %v, got %v", tt.wantTopP, data["top_p"])
			}
			// No other sampling member may be added: the map may only hold the client's
			// members plus temperature and top_p.
			for key := range data {
				switch key {
				case "temperature", "top_p":
				default:
					if _, clientProvided := tt.data[key]; !clientProvided {
						t.Errorf("%s: no other sampling member may be added, got %v", key, data[key])
					}
				}
			}
		})
	}
}

func TestReadBodyStatusCode(t *testing.T) {
	if readBodyStatusCode(errors.New("random")) != http.StatusInternalServerError {
		t.Error("expected 500 for random error")
	}
	if readBodyStatusCode(&http.MaxBytesError{Limit: 100}) != http.StatusRequestEntityTooLarge {
		t.Error("expected 413 for MaxBytesError")
	}
}

func TestParseEffortInput(t *testing.T) {
	tests := []struct {
		input  string
		want   resolvedEffort
		wantOK bool
	}{
		{input: "minimal", want: resolvedEffort{number: 18}, wantOK: true},
		{input: "low", want: resolvedEffort{number: 27}, wantOK: true},
		{input: "medium", want: resolvedEffort{number: 50}, wantOK: true},
		{input: "high", want: resolvedEffort{number: 61}, wantOK: true},
		{input: "xhigh", want: resolvedEffort{number: 84}, wantOK: true},
		{input: "max", want: resolvedEffort{number: 100}, wantOK: true},
		{input: "none", want: resolvedEffort{off: true}, wantOK: true},
		{input: "chat", want: resolvedEffort{off: true}, wantOK: true},
		{input: "1", want: resolvedEffort{number: 1}, wantOK: true},
		{input: "50", want: resolvedEffort{number: 50}, wantOK: true},
		{input: "100", want: resolvedEffort{number: 100}, wantOK: true},
		{input: "0"},
		{input: "101"},
		{input: "018"},
		{input: "-1"},
		{input: "1.5"},
		{input: ""},
		{input: "bogus"},
		{input: "Low"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got, ok := parseEffortInput(tt.input)
			if ok != tt.wantOK {
				t.Fatalf("parseEffortInput(%q) ok = %v, want %v", tt.input, ok, tt.wantOK)
			}
			if !tt.wantOK {
				return
			}
			if got != tt.want {
				t.Errorf("parseEffortInput(%q) = %+v, want %+v", tt.input, got, tt.want)
			}
		})
	}
}
