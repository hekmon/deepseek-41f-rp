package main

import "testing"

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
