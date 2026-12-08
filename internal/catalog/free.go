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
	// RuleSizeBelow and RuleSizeUnknown are not free rules: they explain why an
	// otherwise-free model was dropped by the size gate.
	RuleSizeBelow   Rule = "R7:size_below_min"
	RuleSizeUnknown Rule = "R7:size_unknown"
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

	// MinParamsB drops models whose estimated total parameter count is known and
	// below this threshold, in billions. Zero disables the gate.
	//
	// It exists because a free catalog fills up with tiny models: re-probing them
	// spends the same scarce daily quota as probing a frontier model, while they
	// are rarely what an operator wants routed.
	MinParamsB float64

	// UnknownParamsKeep decides what to do when no size can be estimated. The
	// default (false) drops unknowns; setting it true keeps them. Operators who
	// trust "no size stated = likely a closed frontier model" turn it on.
	UnknownParamsKeep bool

	// AnonymousPatterns are id substrings whose models bypass the size gate.
	// Stealth and router-alias models ("stealth/...", "~vendor/...-latest",
	// "openrouter/free", "early-access/...") do not state a size but are often
	// exactly the models worth keeping.
	AnonymousPatterns []string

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
		return sizeGate(m, p, RuleSourceFree)
	}
	if strings.HasSuffix(m.ID, ":free") {
		return sizeGate(m, p, RuleFreeSuffix)
	}

	promptZero := isZeroPrice(m.Pricing.Prompt)
	completionZero := isZeroPrice(m.Pricing.Completion)
	switch {
	case promptZero && completionZero && !p.DenyNonZeroRequest:
		return sizeGate(m, p, RuleZeroPricing)
	case promptZero && completionZero:
		if isZeroPrice(m.Pricing.Request) {
			return sizeGate(m, p, RuleZeroRequest)
		}
	case p.DenyNonZeroRequest:
		// not fully free
	}

	if p.EnableNameRule && strings.Contains(strings.ToLower(m.Name), "free") {
		return sizeGate(m, p, RuleNameFree)
	}
	return false, RuleNone
}

// sizeGate applies the parameter-size policy to a model that is otherwise free.
//
// The allowlist and denylist are handled before this runs, so an explicit
// operator choice always wins. Anonymous patterns bypass the gate too: a model
// that hides its size is often a frontier model in disguise, not a small one.
func sizeGate(m Model, p FreePolicy, rule Rule) (bool, Rule) {
	if p.MinParamsB <= 0 {
		return true, rule
	}
	if matchAnonymous(p.AnonymousPatterns, m) {
		return true, rule
	}
	est := EstimateParams(m)
	switch {
	case !est.Known:
		if p.UnknownParamsKeep {
			return true, rule
		}
		return false, RuleSizeUnknown
	case est.Billions < p.MinParamsB:
		return false, RuleSizeBelow
	default:
		return true, rule
	}
}

// matchAnonymous reports whether a model's id matches one of the configured
// anonymous substrings. Substring rather than suffix matching: the markers are
// prefixes or router aliases ("stealth/", "~", "openrouter/", "early-access/"),
// and a suffix rule would never match them.
func matchAnonymous(patterns []string, m Model) bool {
	for _, p := range patterns {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.Contains(m.ID, p) || strings.Contains(m.Canonical(), p) {
			return true
		}
	}
	return false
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
