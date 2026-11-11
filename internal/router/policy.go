package router

import "strings"

// DefaultPolicyName is the name of the built-in policy. It is also the name a
// client sends to ask for it; an omitted "model" is equivalent (see Policy).
const DefaultPolicyName = "auto"

// DefaultPolicyDescription is what /v1/models advertises for the default policy.
// Without it an agent user sees a bare "auto" and has to guess what it resolves
// to. A named policy's description comes from the configuration.
const DefaultPolicyDescription = "gateway default: newest available free model, auto-selected per request"

// Policy is one resolved routing policy: the values the router actually uses,
// with every default already substituted.
//
// A policy's Name is a virtual model name (FR-4.7): `{"model":"vision"}` and
// `{"model":"auto"}` both ask for a policy, and the name is what /v1/models
// advertises. Keeping the resolution here rather than in the gateway is what
// makes the advertised list and the accepted names the same thing (D8).
type Policy struct {
	Name        string
	Description string

	Weights           Weights
	OnlyFree          bool
	IncludeUnverified bool

	// MaxAttempts is how many candidates one request may try. Zero means "use the
	// server's fallback", which is what a policy built by an older caller gets.
	MaxAttempts int

	// Hard requirements. They are merged with the request's own requirements with
	// OR: a policy cannot loosen what the request needs, only tighten it.
	RequireTools  bool
	RequireVision bool
	MinContext    int

	// Sources restricts candidates to these source ids. Empty means any source.
	Sources []string
}

// Policy returns the policy with this name and whether it exists.
//
// The empty name and whitespace-only names resolve to the default policy, because
// a client that omits "model" has always meant "use the default" (FR-4.7). The
// lookup trims, so " auto " is the default too.
//
// The returned Sources slice aliases the router's snapshot: callers may read it
// but must not modify it. Policies() returns copies; this accessor is the one the
// request path uses, where an allocation per request is not worth paying.
func (r *Router) Policy(name string) (Policy, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.policyLocked(name)
}

func (r *Router) policyLocked(name string) (Policy, bool) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		trimmed = DefaultPolicyName
	}
	for i := range r.opts.Policies {
		if r.opts.Policies[i].Name == trimmed {
			return r.opts.Policies[i], true
		}
	}
	return Policy{}, false
}

// Policies returns the configured policies in advertised order.
//
// The default policy is first because that is what a user should reach without
// scrolling past the rest. The slice and every Sources slice are copies: a caller
// that sorts the result must not reorder routing for the next request.
func (r *Router) Policies() []Policy {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]Policy, len(r.opts.Policies))
	for i, p := range r.opts.Policies {
		out[i] = p
		if len(p.Sources) > 0 {
			out[i].Sources = append([]string(nil), p.Sources...)
		}
	}
	return out
}

// defaultPolicy builds the policy used when a caller supplied none. It exists so
// router.New(Options{Weights: ..., OnlyFree: ...}) keeps working: every test and
// every embedding that predates named policies gets the old behaviour under the
// name "auto".
func defaultPolicy(opts Options) Policy {
	return Policy{
		Name:              DefaultPolicyName,
		Description:       DefaultPolicyDescription,
		Weights:           opts.Weights,
		OnlyFree:          opts.OnlyFree,
		IncludeUnverified: opts.IncludeUnverified,
	}
}
