package config

import (
	"fmt"
	"strings"
	"testing"
)

// policyConfig builds a config with one usable source, ready for Validate.
func policyConfig(policies ...NamedPolicy) Config {
	cfg := Default()
	cfg.Sources = []Source{{ID: "a", Type: TypeOpenRouter, BaseURL: "https://x"}}
	cfg.Policies = policies
	return cfg
}

func TestNamedPoliciesLoadAndDefault(t *testing.T) {
	path := write(t, `{
	  "sources": [{"id": "a", "type": "openrouter", "base_url": "https://x"}],
	  "policy": {"max_attempts": 3},
	  "policies": [
	    {"name": "vision", "description": "models that read images", "require_vision": true, "min_context": 32000},
	    {"name": "cheap", "max_attempts": 1, "sources": ["a"]}
	  ]
	}`)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Policies) != 2 {
		t.Fatalf("policies = %+v, want 2", cfg.Policies)
	}

	v := cfg.Policies[0]
	if v.Name != "vision" || v.Description != "models that read images" {
		t.Errorf("first policy = %+v", v)
	}
	if !v.VisionRequired() || v.MinContext != 32000 {
		t.Errorf("vision requirements not loaded: %+v", v)
	}
	// Omitted per-policy fields fall back to the deployment defaults, not to the
	// default policy's edited values: a policy owns its settings.
	if v.OnlyFree == nil || !*v.OnlyFree || !v.ProbeRequired() || v.MaxAttempts != 2 {
		t.Errorf("defaults not applied to vision: %+v", v)
	}

	c := cfg.Policies[1]
	if c.MaxAttempts != 1 {
		t.Errorf("cheap max_attempts = %d, want 1", c.MaxAttempts)
	}
	if len(c.Sources) != 1 || c.Sources[0] != "a" {
		t.Errorf("cheap sources = %v, want [a]", c.Sources)
	}
	// The default policy keeps its own value; a named policy's setting does not
	// leak into it.
	if cfg.Policy.MaxAttempts != 3 {
		t.Errorf("default max_attempts = %d, want 3", cfg.Policy.MaxAttempts)
	}
}

// TestPolicyNameRules pins the wire contract: the name is a model id, so it must
// look like one and must not reuse a retired alias.
func TestPolicyNameRules(t *testing.T) {
	valid := []string{"vision", "long-context", "cheap_2", "a"}
	for _, name := range valid {
		if err := ValidatePolicyName(name); err != nil {
			t.Errorf("ValidatePolicyName(%q) = %v, want nil", name, err)
		}
	}

	for _, tc := range []struct{ name, want string }{
		{"", "must match"},
		{"Vision", "must match"},
		{"with/slash", "must match"},
		{"with:colon", "must match"},
		{"-leading", "must match"},
		{"123", "must match"},
		{strings.Repeat("a", 33), "must match"},
		{"auto", "reserved"},
		{"free", "reserved"},
		{"free:newest", "must match"}, // the grammar has no colon
	} {
		err := ValidatePolicyName(tc.name)
		if err == nil {
			t.Errorf("ValidatePolicyName(%q) = nil, want an error", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("ValidatePolicyName(%q) error = %q, want it to mention %q", tc.name, err, tc.want)
		}
	}
}

func TestNamedPolicyValidation(t *testing.T) {
	tooMany := make([]NamedPolicy, 0, MaxPolicies)
	for i := 0; i < MaxPolicies; i++ {
		tooMany = append(tooMany, NamedPolicy{Name: fmt.Sprintf("p%d", i)})
	}

	tests := []struct {
		name     string
		policies []NamedPolicy
		want     string
	}{
		{
			name:     "invalid name",
			policies: []NamedPolicy{{Name: "Vision"}},
			want:     "must match",
		},
		{
			name:     "reserved name",
			policies: []NamedPolicy{{Name: "free"}},
			want:     "reserved",
		},
		{
			name:     "duplicate name",
			policies: []NamedPolicy{{Name: "vision"}, {Name: "vision"}},
			want:     "duplicate",
		},
		{
			name:     "missing name",
			policies: []NamedPolicy{{}},
			want:     "name is required",
		},
		{
			name:     "breaker on a named policy",
			policies: []NamedPolicy{{Name: "vision", Policy: Policy{Breaker: &BreakerConfig{MinSamples: 3}}}},
			want:     "deployment setting",
		},
		{
			name:     "unknown source",
			policies: []NamedPolicy{{Name: "vision", Policy: Policy{Sources: []string{"nope"}}}},
			want:     "unknown source",
		},
		{
			name:     "negative min context",
			policies: []NamedPolicy{{Name: "vision", Policy: Policy{MinContext: -1}}},
			want:     "min_context cannot be negative",
		},
		{
			name:     "negative max attempts",
			policies: []NamedPolicy{{Name: "vision", Policy: Policy{MaxAttempts: -1}}},
			want:     "max_attempts cannot be negative",
		},
		{
			name:     "multi-line description",
			policies: []NamedPolicy{{Name: "vision", Description: "one\ntwo"}},
			want:     "single line",
		},
		{
			name:     "too many policies",
			policies: tooMany,
			want:     "at most",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := policyConfig(tc.policies...)
			err := cfg.Validate()
			if err == nil {
				t.Fatal("Validate accepted an invalid policy list")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want it to mention %q", err, tc.want)
			}
		})
	}
}

// TestNamedPolicyAcceptsValidConfig is the positive control: the rules above must
// not reject a policy that only uses supported fields.
func TestNamedPolicyAcceptsValidConfig(t *testing.T) {
	cfg := policyConfig(
		NamedPolicy{
			Name:        "vision",
			Description: "models that read images",
			Policy: Policy{
				RequireVision: boolPtr(true),
				RequireTools:  boolPtr(true),
				MinContext:    32000,
				Sources:       []string{"a"},
				MaxAttempts:   1,
			},
		},
	)
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// The default policy may still carry the breaker: it is deployment-wide.
	cfg = policyConfig()
	cfg.Policy.Breaker = &BreakerConfig{MinSamples: 5, ErrorRate: 0.5}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate with a breaker on the default policy: %v", err)
	}
}

// TestPolicyNameMayMatchASourceID keeps the two namespaces separate. A policy is
// named after a model, a source has its own id; nothing stops an operator from
// calling both "a", and the duplicate check must only look at policies.
func TestPolicyNameMayMatchASourceID(t *testing.T) {
	cfg := policyConfig(NamedPolicy{Name: "a"})
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func boolPtr(v bool) *bool { return &v }
