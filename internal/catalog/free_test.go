package catalog

import "testing"

func TestClassify(t *testing.T) {
	tests := []struct {
		name     string
		model    Model
		policy   FreePolicy
		wantFree bool
		wantRule Rule
	}{
		{
			name:     "R1 free variant suffix",
			model:    Model{ID: "z-ai/glm-4.5:free", Pricing: Pricing{Prompt: "0.5", Completion: "0.5"}},
			wantFree: true,
			wantRule: RuleFreeSuffix,
		},
		{
			name:     "R2 both prices zero",
			model:    Model{ID: "vendor/model", Pricing: Pricing{Prompt: "0", Completion: "0.0"}},
			wantFree: true,
			wantRule: RuleZeroPricing,
		},
		{
			name:     "R2 fractional zero forms",
			model:    Model{ID: "vendor/model", Pricing: Pricing{Prompt: "0.000000", Completion: "0"}},
			wantFree: true,
			wantRule: RuleZeroPricing,
		},
		{
			name:     "R3 free per token but paid per request",
			model:    Model{ID: "vendor/model", Pricing: Pricing{Prompt: "0", Completion: "0", Request: "0.01"}},
			policy:   FreePolicy{DenyNonZeroRequest: true},
			wantFree: false,
			wantRule: RuleNone,
		},
		{
			name:     "R3 per-request price zero",
			model:    Model{ID: "vendor/model", Pricing: Pricing{Prompt: "0", Completion: "0", Request: "0"}},
			policy:   FreePolicy{DenyNonZeroRequest: true},
			wantFree: true,
			wantRule: RuleZeroRequest,
		},
		{
			name:     "paid model stays out",
			model:    Model{ID: "openai/gpt-5", Pricing: Pricing{Prompt: "0.0000025", Completion: "0.00001"}},
			wantFree: false,
			wantRule: RuleNone,
		},
		{
			name:     "unknown price is not free",
			model:    Model{ID: "vendor/model", Pricing: Pricing{Prompt: "", Completion: ""}},
			wantFree: false,
			wantRule: RuleNone,
		},
		{
			name:     "dynamic pricing (-1) is not free",
			model:    Model{ID: "vendor/model", Pricing: Pricing{Prompt: "-1", Completion: "-1"}},
			wantFree: false,
			wantRule: RuleNone,
		},
		{
			name:     "R4 name rule is opt-in",
			model:    Model{ID: "vendor/model", Name: "Model Free Edition", Pricing: Pricing{Prompt: "0.1", Completion: "0.1"}},
			policy:   FreePolicy{EnableNameRule: true},
			wantFree: true,
			wantRule: RuleNameFree,
		},
		{
			name:     "R4 disabled by default",
			model:    Model{ID: "vendor/model", Name: "Model Free Edition", Pricing: Pricing{Prompt: "0.1", Completion: "0.1"}},
			wantFree: false,
			wantRule: RuleNone,
		},
		{
			name:     "allowlist overrides paid pricing",
			model:    Model{ID: "vendor/special", Pricing: Pricing{Prompt: "1", Completion: "1"}},
			policy:   FreePolicy{Allowlist: []string{"vendor/special"}},
			wantFree: true,
			wantRule: RuleAllowlist,
		},
		{
			name:     "denylist beats the free suffix",
			model:    Model{ID: "vendor/bad:free", Pricing: Pricing{Prompt: "0", Completion: "0"}},
			policy:   FreePolicy{Denylist: []string{"vendor/bad:free"}},
			wantFree: false,
			wantRule: RuleDenylist,
		},
		{
			name:     "size gate drops a known small model",
			model:    Model{ID: "vendor/small:free", Name: "Small 7B"},
			policy:   FreePolicy{MinParamsB: 120},
			wantFree: false,
			wantRule: RuleSizeBelow,
		},
		{
			name:     "size gate drops an unknown model by default",
			model:    Model{ID: "vendor/mystery:free", Name: "Mystery"},
			policy:   FreePolicy{MinParamsB: 120},
			wantFree: false,
			wantRule: RuleSizeUnknown,
		},
		{
			name:     "size gate keeps an unknown model when asked",
			model:    Model{ID: "vendor/mystery:free", Name: "Mystery"},
			policy:   FreePolicy{MinParamsB: 120, UnknownParamsKeep: true},
			wantFree: true,
			wantRule: RuleFreeSuffix,
		},
		{
			name:     "size gate keeps a large model",
			model:    Model{ID: "vendor/big:free", Name: "Big 550B"},
			policy:   FreePolicy{MinParamsB: 120},
			wantFree: true,
			wantRule: RuleFreeSuffix,
		},
		{
			name:     "anonymous models bypass the size gate",
			model:    Model{ID: "stealth/mystery", Pricing: Pricing{Prompt: "0", Completion: "0"}},
			policy:   FreePolicy{MinParamsB: 120, AnonymousPatterns: []string{"stealth/", "~", "openrouter/", "early-access/"}},
			wantFree: true,
			wantRule: RuleZeroPricing,
		},
		{
			name:     "allowlist bypasses the size gate",
			model:    Model{ID: "vendor/kept", Name: "Tiny 1B", Pricing: Pricing{Prompt: "1", Completion: "1"}},
			policy:   FreePolicy{MinParamsB: 120, Allowlist: []string{"vendor/kept"}},
			wantFree: true,
			wantRule: RuleAllowlist,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotFree, gotRule := Classify(tc.model, tc.policy)
			if gotFree != tc.wantFree || gotRule != tc.wantRule {
				t.Fatalf("Classify() = (%v, %q), want (%v, %q)", gotFree, gotRule, tc.wantFree, tc.wantRule)
			}
		})
	}
}

func TestModelCapabilities(t *testing.T) {
	m := Model{
		SupportedParameters: []string{"tools", "temperature"},
		Architecture:        Architecture{InputModalities: []string{"text", "image"}},
	}
	if !m.SupportsTools() {
		t.Error("SupportsTools() = false, want true")
	}
	if !m.SupportsVision() {
		t.Error("SupportsVision() = false, want true")
	}
	if got := m.Canonical(); got != m.ID {
		t.Errorf("Canonical() = %q, want %q", got, m.ID)
	}
	m.CanonicalSlug = "vendor/base"
	if got := m.Canonical(); got != "vendor/base" {
		t.Errorf("Canonical() = %q, want %q", got, "vendor/base")
	}
}
