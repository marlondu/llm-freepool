package config

import "testing"

// TestCloneIsDeep is the guard for the admin API's transactional write: a rejected
// edit mutates a clone, so every mutable container must be independent or the
// rejection would be a lie.
func TestCloneIsDeep(t *testing.T) {
	enabled, disabled := true, false
	limit := 7
	cfg := Default()
	cfg.Sources = []Source{{
		ID:              "a",
		Type:            TypeOpenRouter,
		BaseURL:         "https://x",
		ExtraAPIKeyEnvs: []string{"K1"},
		ExtraHeaders:    map[string]string{"X": "1"},
		Protocols:       []string{"openai"},
		Enabled:         &enabled,
		FreeRules: FreeRules{
			Allowlist:         []string{"keep"},
			Denylist:          []string{"drop"},
			ExcludeIDPatterns: []string{"embed"},
		},
	}}
	cfg.Probe.Enabled = &enabled
	cfg.Probe.DailyL2Limit = &limit
	cfg.Probe.TrustL1 = &enabled
	cfg.Probe.Levels = []string{"L0"}
	cfg.Policy.OnlyFree = &enabled
	cfg.Policy.RequireProbePass = &enabled
	cfg.Policy.RequireTools = &enabled
	cfg.Policy.RequireVision = &disabled
	cfg.Policy.Weights = &WeightsConfig{Newest: 1}
	cfg.Policy.Penalties = &PenaltiesConfig{RateLimit: 1}
	cfg.Policy.Breaker = &BreakerConfig{MinSamples: 5}
	cfg.Policy.Sources = []string{"a"}
	cfg.Policies = []NamedPolicy{{
		Name: "vision",
		Policy: Policy{
			OnlyFree: &enabled,
			Sources:  []string{"a"},
			Weights:  &WeightsConfig{Newest: 2},
		},
	}}
	cfg.Security.RequireClientKey = &enabled

	clone := cfg.Clone()

	clone.Sources[0].ExtraAPIKeyEnvs[0] = "mutated"
	clone.Sources[0].Protocols[0] = "mutated"
	clone.Sources[0].ExtraHeaders["X"] = "mutated"
	clone.Sources[0].FreeRules.Allowlist[0] = "mutated"
	clone.Sources[0].FreeRules.Denylist[0] = "mutated"
	clone.Sources[0].FreeRules.ExcludeIDPatterns[0] = "mutated"
	*clone.Sources[0].Enabled = false
	clone.Probe.Levels[0] = "mutated"
	*clone.Probe.Enabled = false
	*clone.Probe.DailyL2Limit = 0
	*clone.Probe.TrustL1 = false
	*clone.Policy.OnlyFree = false
	*clone.Policy.RequireProbePass = false
	*clone.Policy.RequireTools = false
	*clone.Policy.RequireVision = true
	clone.Policy.Weights.Newest = 99
	clone.Policy.Penalties.RateLimit = 99
	clone.Policy.Breaker.MinSamples = 99
	clone.Policy.Sources[0] = "mutated"
	*clone.Policies[0].OnlyFree = false
	clone.Policies[0].Sources[0] = "mutated"
	clone.Policies[0].Weights.Newest = 99
	*clone.Security.RequireClientKey = false

	// The original must be byte-for-byte what it was. Checking the containers is
	// enough: only they can be shared.
	if got := cfg.Sources[0]; got.ExtraAPIKeyEnvs[0] != "K1" || got.Protocols[0] != "openai" ||
		got.ExtraHeaders["X"] != "1" || got.FreeRules.Allowlist[0] != "keep" ||
		got.FreeRules.Denylist[0] != "drop" || got.FreeRules.ExcludeIDPatterns[0] != "embed" ||
		!*got.Enabled {
		t.Errorf("source was mutated through the clone: %+v", got)
	}
	if cfg.Probe.Levels[0] != "L0" || !*cfg.Probe.Enabled || *cfg.Probe.DailyL2Limit != 7 || !*cfg.Probe.TrustL1 {
		t.Errorf("probe was mutated through the clone: %+v", cfg.Probe)
	}
	if !*cfg.Policy.OnlyFree || !*cfg.Policy.RequireProbePass || !*cfg.Policy.RequireTools ||
		*cfg.Policy.RequireVision || cfg.Policy.Weights.Newest != 1 ||
		cfg.Policy.Penalties.RateLimit != 1 || cfg.Policy.Breaker.MinSamples != 5 ||
		cfg.Policy.Sources[0] != "a" {
		t.Errorf("default policy was mutated through the clone: %+v", cfg.Policy)
	}
	if !*cfg.Policies[0].OnlyFree || cfg.Policies[0].Sources[0] != "a" || cfg.Policies[0].Weights.Newest != 2 {
		t.Errorf("named policy was mutated through the clone: %+v", cfg.Policies[0])
	}
	if !*cfg.Security.RequireClientKey {
		t.Error("security was mutated through the clone")
	}
}

// TestClonePreservesNilAndEmpty keeps a meaningful distinction intact: nil means
// "omitted, use the default", while an empty slice is a set the operator cleared.
func TestClonePreservesNilAndEmpty(t *testing.T) {
	cfg := Default()
	cfg.Policies = []NamedPolicy{{Name: "vision", Policy: Policy{Sources: []string{}}}}

	clone := cfg.Clone()
	if clone.Policy.Weights != nil || clone.Policy.Breaker != nil {
		t.Errorf("nil pointers became non-nil: %+v", clone.Policy)
	}
	if clone.Policies[0].Sources == nil || len(clone.Policies[0].Sources) != 0 {
		t.Errorf("empty sources did not survive the clone: %#v", clone.Policies[0].Sources)
	}
}
