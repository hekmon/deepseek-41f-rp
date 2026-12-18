package main

import "log/slog"

// samplingDefaults are the only sampling members the proxy sets, on every chat and
// responses request: the values every DeepSeek reasoning mode is served with.
var samplingDefaults = []struct {
	Member string
	Value  float64
}{
	{Member: "temperature", Value: 1.0},
	{Member: "top_p", Value: 1.0},
}

// applySamplingDefaults sets temperature and top_p to 1.0. With enforce false only the
// members the client omitted are set; with enforce true both are always set. No other
// sampling member is added or touched.
func applySamplingDefaults(data map[string]any, enforce bool, logger *slog.Logger) {
	for _, sampling := range samplingDefaults {
		previous, present := data[sampling.Member]
		if present && !enforce {
			continue
		}
		data[sampling.Member] = sampling.Value
		logger.Debug("applied sampling default",
			slog.String("member", sampling.Member),
			slog.Any("old_value", previous),
			slog.Any("new_value", sampling.Value),
		)
	}
}
