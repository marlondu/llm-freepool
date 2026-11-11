package router

import (
	"strings"
	"testing"
	"time"

	"llm-api-gateway/internal/pool"
)

func withPaid() entryOpt { return func(e *pool.Entry) { e.IsFree = false } }

// policiesRouter builds a router over p with the given named policies, bypassing
// the config layer (which the router must not depend on).
func policiesRouter(p *pool.Pool, policies ...Policy) *Router {
	return New(Options{Pool: p, Policies: policies, Now: func() time.Time { return testNow }})
}

// TestDefaultPolicyIsAuto is the compatibility contract: a caller that supplies
// no policies gets exactly the old behaviour, under the name every client already
// knows.
func TestDefaultPolicyIsAuto(t *testing.T) {
	r := newRouter(pool.New(), DefaultWeights())

	got := r.Policies()
	if len(got) != 1 {
		t.Fatalf("policies = %d, want the synthesised default only", len(got))
	}
	if got[0].Name != DefaultPolicyName {
		t.Errorf("name = %q, want %q", got[0].Name, DefaultPolicyName)
	}
	if got[0].Description == "" {
		t.Error("the default policy has no description; agent clients would show a bare name")
	}
	if got[0].MaxAttempts != 0 {
		t.Errorf("MaxAttempts = %d, want 0 (server fallback) for a synthesised policy", got[0].MaxAttempts)
	}
}

// TestDefaultPolicyIsAlwaysPresent pins the fallback: an omitted "model" means
// "auto", so a router built without that policy would reject the request every
// client sends before it has picked a name.
func TestDefaultPolicyIsAlwaysPresent(t *testing.T) {
	r := policiesRouter(pool.New(), Policy{Name: "vision", Weights: DefaultWeights()})

	names := make([]string, 0, len(r.Policies()))
	for _, p := range r.Policies() {
		names = append(names, p.Name)
	}
	if len(names) != 2 || names[0] != DefaultPolicyName || names[1] != "vision" {
		t.Fatalf("policies = %v, want [%s vision]", names, DefaultPolicyName)
	}
	if _, ok := r.Policy(""); !ok {
		t.Fatal("an omitted model name does not resolve to a policy")
	}
}

// TestPolicyResolution pins the name rules: omitted and whitespace-only names mean
// the default, and an unknown name is not a policy (so it can still be a model).
func TestPolicyResolution(t *testing.T) {
	r := policiesRouter(pool.New(),
		Policy{Name: DefaultPolicyName, Weights: DefaultWeights()},
		Policy{Name: "vision", Weights: DefaultWeights(), RequireVision: true},
	)

	for _, tc := range []struct {
		name string
		want string
		ok   bool
	}{
		{"", DefaultPolicyName, true},
		{"   ", DefaultPolicyName, true},
		{"auto", DefaultPolicyName, true},
		{" auto ", DefaultPolicyName, true},
		{"vision", "vision", true},
		{" vision ", "vision", true},
		{"autopilot", "", false}, // superstring of auto
		{"free", "", false},      // retired, handled by RemovedVirtual
		{"vendor/model:free", "", false},
	} {
		got, ok := r.Policy(tc.name)
		if ok != tc.ok {
			t.Errorf("Policy(%q) ok = %v, want %v", tc.name, ok, tc.ok)
			continue
		}
		if ok && got.Name != tc.want {
			t.Errorf("Policy(%q) = %q, want %q", tc.name, got.Name, tc.want)
		}
	}
}

// TestNamedPolicyAppliesItsOwnFilters is the feature: two policies over the same
// pool choose different models because their filters differ.
func TestNamedPolicyAppliesItsOwnFilters(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{
		"paid-newest": {withCreated(3000), withPaid()},
		"free-old":    {withCreated(1000)},
	})
	r := policiesRouter(p,
		Policy{Name: DefaultPolicyName, Weights: DefaultWeights(), OnlyFree: true},
		Policy{Name: "paid", Weights: DefaultWeights(), OnlyFree: false},
	)

	if got := order(r.Candidates(Requirements{}, DefaultPolicyName)); got[0] != "free-old" {
		t.Errorf("%s chose %v, want the free entry only", DefaultPolicyName, got)
	}
	if got := order(r.Candidates(Requirements{}, "paid")); got[0] != "paid-newest" {
		t.Errorf("paid policy chose %v, want the paid entry", got)
	}
}

// TestNamedPolicyHardRequirements: a policy's requirements are merged with the
// request's, never used to relax them.
func TestNamedPolicyHardRequirements(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{
		"plain-newest": {withCreated(3000)},
		"eyes-old":     {withCreated(1000), withVision()},
	})
	r := policiesRouter(p,
		Policy{Name: DefaultPolicyName, Weights: DefaultWeights()},
		Policy{Name: "vision", Weights: DefaultWeights(), RequireVision: true},
	)

	if got := order(r.Candidates(Requirements{}, DefaultPolicyName)); got[0] != "plain-newest" {
		t.Errorf("default chose %v, want the newest entry regardless of vision", got)
	}
	if got := order(r.Candidates(Requirements{}, "vision")); len(got) != 1 || got[0] != "eyes-old" {
		t.Errorf("vision policy chose %v, want only the vision-capable entry", got)
	}
	// The request's own requirement still wins when the policy is weaker.
	if got := order(r.Candidates(Requirements{NeedVision: true}, DefaultPolicyName)); len(got) != 1 || got[0] != "eyes-old" {
		t.Errorf("request-level vision chose %v, want only the vision-capable entry", got)
	}
}

// TestNamedPolicyMinContext and TestNamedPolicySources cover the two other
// per-policy restrictions.
func TestNamedPolicyMinContext(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{
		"small": {withCreated(3000), withContext(8000)},
		"big":   {withCreated(1000), withContext(200000)},
	})
	r := policiesRouter(p, Policy{Name: "long", Weights: DefaultWeights(), MinContext: 100000})

	if got := order(r.Candidates(Requirements{}, "long")); len(got) != 1 || got[0] != "big" {
		t.Errorf("long policy chose %v, want only the big-context entry", got)
	}
}

func TestNamedPolicySources(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{
		"on-a": {withCreated(3000), withSource("a")},
		"on-b": {withCreated(1000), withSource("b")},
	})
	r := policiesRouter(p, Policy{Name: "only-b", Weights: DefaultWeights(), Sources: []string{"b"}})

	if got := order(r.Candidates(Requirements{}, "only-b")); len(got) != 1 || got[0] != "on-b" {
		t.Errorf("only-b chose %v, want only the entry from source b", got)
	}
}

// TestUnknownNameIsStillAConcreteModel keeps policy resolution narrow: a name that
// is not a policy must reach the pinned-model path, or adding a policy would start
// swallowing real model ids.
func TestUnknownNameIsStillAConcreteModel(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{
		"vendor/real": {withCreated(1000)},
		"other":       {withCreated(3000)},
	})
	r := policiesRouter(p, Policy{Name: "vision", Weights: DefaultWeights(), RequireVision: true})

	cands, err := r.Candidates(Requirements{}, "vendor/real")
	if err != nil {
		t.Fatalf("Candidates: %v", err)
	}
	if got := order(cands); len(got) != 1 || got[0] != "vendor/real" {
		t.Fatalf("candidates = %v, want only the named model", got)
	}
}

// TestRemovedVirtualNamesAreNotPolicies pins the boundary: a retired name must not
// be accepted as a policy, because the client needs to be told it was renamed.
func TestRemovedVirtualNamesAreNotPolicies(t *testing.T) {
	r := policiesRouter(pool.New(), Policy{Name: DefaultPolicyName, Weights: DefaultWeights()})

	for _, name := range []string{"free", "free:newest"} {
		if _, ok := r.Policy(name); ok {
			t.Errorf("Policy(%q) = true, want false", name)
		}
		replacement, removed := RemovedVirtual(name)
		if !removed || replacement != DefaultPolicyName {
			t.Errorf("RemovedVirtual(%q) = (%q, %v), want (%q, true)", name, replacement, removed, DefaultPolicyName)
		}
	}
}

// TestRemovedVirtualIgnoresRealNames keeps the rename table from swallowing a real
// model that happens to look like an old alias.
func TestRemovedVirtualIgnoresRealNames(t *testing.T) {
	for _, name := range []string{"openrouter/free", "qwen/qwen3.8-27b:free", "free:oldest"} {
		if _, removed := RemovedVirtual(name); removed {
			t.Errorf("RemovedVirtual(%q) = true, want false", name)
		}
	}
}

// TestPoliciesIsACopy keeps the router's snapshot immutable through the accessor:
// a caller that sorted the list or edited a policy would otherwise change routing
// for every later request.
func TestPoliciesIsACopy(t *testing.T) {
	r := policiesRouter(pool.New(),
		Policy{Name: DefaultPolicyName, Weights: DefaultWeights()},
		Policy{Name: "vision", Weights: DefaultWeights(), Sources: []string{"a"}},
	)

	first := r.Policies()
	first[0].Name = "mutated"
	first[1].Sources[0] = "mutated"

	second := r.Policies()
	if second[0].Name != DefaultPolicyName {
		t.Errorf("name was mutated through the accessor: %q", second[0].Name)
	}
	if len(second[1].Sources) != 1 || second[1].Sources[0] != "a" {
		t.Errorf("sources were mutated through the accessor: %v", second[1].Sources)
	}
}

// TestPolicyWeightsAreNormalised: a policy with a zero Weights struct gets the
// defaults, exactly as the top-level Options did before named policies.
func TestPolicyWeightsAreNormalised(t *testing.T) {
	r := policiesRouter(pool.New(), Policy{Name: "fresh"})

	got, ok := r.Policy("fresh")
	if !ok {
		t.Fatal("policy missing")
	}
	if got.Weights.Newest == 0 || got.Weights.TargetLatencyMS == 0 || got.Weights.RecentFailWindow == 0 {
		t.Errorf("weights were not normalised: %+v", got.Weights)
	}
}

// TestPolicyNamesAreTrimmedInCandidates keeps " auto " working end to end, not
// only through Policy().
func TestPolicyNamesAreTrimmedInCandidates(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{"m": {withCreated(1000)}})
	r := policiesRouter(p, Policy{Name: DefaultPolicyName, Weights: DefaultWeights()})

	for _, name := range []string{"", "   ", DefaultPolicyName, " auto "} {
		if got := order(r.Candidates(Requirements{}, name)); strings.Join(got, ",") != "m" {
			t.Errorf("name %q: candidates = %v, want [m]", name, got)
		}
	}
}
