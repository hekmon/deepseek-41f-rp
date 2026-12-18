package main

import "testing"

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
