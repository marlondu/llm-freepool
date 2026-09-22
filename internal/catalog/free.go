package catalog

import (
	"strconv"
	"strings"
)

// Rule identifies which free-detection rule matched, so every free verdict is
// explainable (FR-2.2 / FR-2.3: free_evidence).
type Rule string

const (
	RuleFreeSuffix  Rule = "R1:id_endswith_free"
	RuleZeroPricing Rule = "R2:zero_pricing"
	RuleZeroRequest Rule = "R3:zero_request_price"
	RuleNameFree    Rule = "R4:name_contains_free"
	RuleAllowlist   Rule = "R5:allowlist"
	RuleDenylist    Rule = "R5:denylist"
	RuleSourceFree  Rule = "R6:source_free_tier"
	RuleNone        Rule = ""
)

// FreePolicy configures free detection. The zero value applies R1/R2/R3 only.
type FreePolicy struct {
	// Denylist always wins, then Allowlist, then the ordered rules below.
	Allowlist []string
	Denylist  []string

	// EnableNameRule turns on the weaker "name mentions free" heuristic.
	EnableNameRule bool

	// DenyNonZeroRequest rejects models that are free per-token but charge a
	// per-request fee.
	DenyNonZeroRequest bool

	// AssumeAllFree marks every model of the source as free (R6).
	//
	// It exists for relays whose catalog carries no price information at all
	// (ModelScope API-Inference), so the price rules R2/R3 cannot evaluate and
	// every model would be rejected as unknown. It is an operator statement
	// about the source ("this relay is a free-tier service"), not an
	// inference: the denylist still wins, and probing still decides usability.
	//
	// Because such a source usually charges from a renewing daily grant, the
	// pool entries are free in the sense of "inside the free allowance", so
	// the probe budget (FR-3.2) is what keeps this honest.
	AssumeAllFree bool
}

// Classify decides whether m is a free model and records why.
//
// Rules are evaluated in order (FR-2.2):
//
//	R5 denylist / allowlist  (highest priority)
//	R6 the whole source is declared free-tier (opt-in)
//	R1 id ends with ":free"  (OpenRouter free catalog variant)
//	R2 prompt and completion are both zero
//	R3 request price is zero
//	R4 the display name mentions "free" (opt-in)
func Classify(m Model, p FreePolicy) (free bool, evidence Rule) {
	if matchAny(p.Denylist, m) {
		return false, RuleDenylist
	}
	if matchAny(p.Allowlist, m) {
		return true, RuleAllowlist
	}
	if p.AssumeAllFree {
		return true, RuleSourceFree
	}
	if strings.HasSuffix(m.ID, ":free") {
		return true, RuleFreeSuffix
	}

	promptZero := isZeroPrice(m.Pricing.Prompt)
	completionZero := isZeroPrice(m.Pricing.Completion)
	switch {
	case promptZero && completionZero && !p.DenyNonZeroRequest:
		return true, RuleZeroPricing
	case promptZero && completionZero:
		if isZeroPrice(m.Pricing.Request) {
			return true, RuleZeroRequest
		}
	case p.DenyNonZeroRequest:
		// not fully free
	}

	if p.EnableNameRule && strings.Contains(strings.ToLower(m.Name), "free") {
		return true, RuleNameFree
	}
	return false, RuleNone
}

// isZeroPrice reports whether a decimal price string is an explicit zero.
//
// An empty or unparsable value counts as unknown (false), never as free: a
// missing price must not silently widen the pool.
func isZeroPrice(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return false
	}
	return f == 0
}

func matchAny(patterns []string, m Model) bool {
	for _, p := range patterns {
		if p == "" {
			continue
		}
		if p == m.ID || p == m.Canonical() || strings.HasSuffix(m.ID, p) {
			return true
		}
	}
	return false
}
