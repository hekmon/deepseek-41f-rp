package main

import "strings"

// Virtual model suffixes.
const (
	instructSuffix = "instruct"
	thinkingSuffix = "thinking"
)

// effortLevel couples a named reasoning effort with the numeric value the backend
// receives for it.
type effortLevel struct {
	Label string
	Value int
}

// effortLadder lists the reasoning effort levels in ascending order. The proxy sends the
// numeric value rather than the label: both supported backends accept these numbers,
// while each of them resolves the labels differently on its own.
var effortLadder = []effortLevel{
	{Label: "minimal", Value: 18},
	{Label: "low", Value: 27},
	{Label: "medium", Value: 50},
	{Label: "high", Value: 61},
	{Label: "xhigh", Value: 84},
	{Label: "max", Value: 100},
}

// defaultEffortLabel is the level applied when a client names the base model and sends no
// reasoning effort: the midpoint of the ladder.
const defaultEffortLabel = "medium"

// ladderValue returns the numeric value of a ladder label.
func ladderValue(label string) (int, bool) {
	for _, level := range effortLadder {
		if level.Label == label {
			return level.Value, true
		}
	}
	return 0, false
}

// defaultEffortValue returns the numeric effort applied when the client sends none.
func defaultEffortValue() int {
	value, _ := ladderValue(defaultEffortLabel)
	return value
}

// ModelProfile describes one virtual model.
type ModelProfile struct {
	Name string
	// Off marks a model that never reasons: the proxy sends the off wire value and
	// overrides whatever effort the client asked for.
	Off bool
	// EffortLevel, when non-empty, is the ladder level the model forces on every request.
	EffortLevel string
}

// forcedEffortValue returns the numeric effort a fixed thinking model forces.
func (p ModelProfile) forcedEffortValue() (int, bool) {
	if p.EffortLevel == "" {
		return 0, false
	}
	return ladderValue(p.EffortLevel)
}

// virtualModelNames returns the virtual model names in a stable order: the base model
// always, and with the extended gate the instruct model plus one model per effort level.
func virtualModelNames(prefix string, gate bool) []string {
	names := []string{prefix}
	if !gate {
		return names
	}
	names = append(names, prefix+"-"+instructSuffix)
	for _, level := range effortLadder {
		names = append(names, prefix+"-"+thinkingSuffix+"-"+level.Label)
	}
	return names
}

// buildModelProfiles builds the virtual model registry of the given virtual model names,
// the ordered slice virtualModelNames returns.
func buildModelProfiles(prefix string, names []string) map[string]ModelProfile {
	profiles := make(map[string]ModelProfile, len(names))
	for _, name := range names {
		profiles[name] = buildModelProfile(prefix, name)
	}
	return profiles
}

// buildModelProfile classifies one virtual model name.
func buildModelProfile(prefix, name string) ModelProfile {
	profile := ModelProfile{Name: name}
	switch {
	case name == prefix+"-"+instructSuffix:
		profile.Off = true
	case strings.HasPrefix(name, prefix+"-"+thinkingSuffix+"-"):
		profile.EffortLevel = strings.TrimPrefix(name, prefix+"-"+thinkingSuffix+"-")
	}
	return profile
}
