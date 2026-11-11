// Package router turns the pool into an ordered candidate list.
//
// Ordering implements FR-5.1: hard filters first (capabilities, context, probe
// state, circuit breakers), then a weighted score in which the newest model is
// the strongest single term — the "newest free model first" default that
// removes manual model switching.
package router

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"llm-api-gateway/internal/pool"
)

// Weights configures the routing score (FR-5.1). Every weight is exposed so the
// web console can tune it later.
type Weights struct {
	Newest     float64
	Success    float64
	Latency    float64
	ContextFit float64
	Manual     float64

	PenaltyRateLimit  float64
	PenaltyRecentFail float64

	// TargetLatencyMS is the latency at which the latency term scores 0.5.
	TargetLatencyMS float64

	// RecentFailWindow is how long a failure keeps hurting a model.
	RecentFailWindow time.Duration
}

// DefaultWeights returns the FR-5.1 defaults, where "newest" dominates.
func DefaultWeights() Weights {
	return Weights{
		Newest:            0.35,
		Success:           0.25,
		Latency:           0.20,
		ContextFit:        0.10,
		Manual:            0.10,
		PenaltyRateLimit:  0.50,
		PenaltyRecentFail: 0.30,
		TargetLatencyMS:   5000,
		RecentFailWindow:  10 * time.Minute,
	}
}

// Requirements are the request-level constraints (FR-5.2).
type Requirements struct {
	NeedTools  bool
	NeedVision bool
	NeedJSON   bool
	// RequiredContext estimates the tokens the request needs, prompt plus the
	// requested output.
	RequiredContext int
}

// Options configures a Router.
type Options struct {
	Pool     *pool.Pool
	Weights  Weights
	OnlyFree bool

	// IncludeUnverified lets unverified entries through; it is the negation of
	// policy.require_probe_pass and defaults to off (FR-5.1 rule 5).
	IncludeUnverified bool

	// Policies are the named routing policies, in advertised order. The first is
	// the default. They are treated as an immutable snapshot: Update replaces the
	// whole slice and no element is ever mutated in place, which is what makes a
	// shallow copy under Options() safe.
	//
	// Empty is a valid state: normalise synthesises a single "auto" policy from
	// Weights/OnlyFree/IncludeUnverified, so callers that only know those fields
	// keep the pre-named-policy behaviour. A list that lacks "auto" gets it
	// prepended, because an omitted model name resolves to it (FR-4.7).
	Policies []Policy

	// Source-level breaker (FR-5.4): a source whose observed error rate is at
	// least SourceErrorRate over MinSourceSamples requests is avoided while
	// other sources are usable.
	MinSourceSamples int
	SourceErrorRate  float64

	// Now is injectable for tests.
	Now func() time.Time
}

// Router selects and orders candidates. Its options are guarded so the admin
// API can retune weights while traffic is flowing (FR-8.5).
type Router struct {
	mu   sync.RWMutex
	opts Options
}

// New builds a Router.
func New(opts Options) *Router {
	return &Router{opts: normalise(opts)}
}

// normalise fills the defaults that keep a zero option usable.
func normalise(opts Options) Options {
	opts.Weights = normaliseWeights(opts.Weights)
	if opts.MinSourceSamples <= 0 {
		opts.MinSourceSamples = 5
	}
	if opts.SourceErrorRate <= 0 {
		opts.SourceErrorRate = 0.6
	}

	if len(opts.Policies) == 0 {
		opts.Policies = []Policy{defaultPolicy(opts)}
	} else if !hasDefaultPolicy(opts.Policies) {
		// An omitted "model" resolves to DefaultPolicyName, so a router without
		// that policy would reject the request every client sends before it has
		// chosen one. Prepending is what makes "auto always exists" true no matter
		// how the caller built the list.
		opts.Policies = append([]Policy{defaultPolicy(opts)}, opts.Policies...)
	}
	for i := range opts.Policies {
		opts.Policies[i].Weights = normaliseWeights(opts.Policies[i].Weights)
	}
	return opts
}

func hasDefaultPolicy(policies []Policy) bool {
	for _, p := range policies {
		if p.Name == DefaultPolicyName {
			return true
		}
	}
	return false
}

// normaliseWeights repairs the two fields where zero is not a usable value. The
// weight terms are left alone: zero there is a decision (switch the term off).
func normaliseWeights(w Weights) Weights {
	if w == (Weights{}) {
		w = DefaultWeights()
	}
	if w.TargetLatencyMS <= 0 {
		w.TargetLatencyMS = DefaultWeights().TargetLatencyMS
	}
	if w.RecentFailWindow <= 0 {
		w.RecentFailWindow = DefaultWeights().RecentFailWindow
	}
	return w
}

// Candidate is one scored entry.
type Candidate struct {
	Entry  pool.Entry
	Score  float64
	Detail string
}

// Options returns a copy of the router's configuration, so callers (the model
// list handler, the admin surface) can reuse the same pool and policy view.
func (r *Router) Options() Options {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.opts
}

// Update mutates the router's options under lock. The pool, weights and
// breakers are all rebuilt from the result.
func (r *Router) Update(mutate func(*Options)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	mutate(&r.opts)
	r.opts = normalise(r.opts)
}

// Candidates returns the ordered candidate list for a request, or an
// *UnavailableError when the request named a specific model that cannot be served.
//
// Two paths, and the difference between them is the whole point (FR-5.10):
//
//   - A **virtual** name (`auto`, or an omitted one) asks for a policy. The full
//     pool is scored and the best entry wins, exactly as before.
//
//   - A **concrete** name asks for a model. The candidate list is narrowed to the
//     entries with that exact ModelID — the same model on a different upstream, and
//     nothing else. If none can serve the request, this returns an error rather
//     than substituting a different model.
//
// The second path exists because the first one was answering a question nobody
// asked. A client that configured `vendor/model-x` and got `vendor/model-y` back,
// with HTTP 200 and no signal, has no way to notice: the substitution is invisible
// from the client's side. The worst measured instance was a request for a
// tool-capable model that was served a model without tool support, again 200.
func (r *Router) Candidates(req Requirements, requested string) ([]Candidate, error) {
	opts := r.Options()
	if opts.Pool == nil {
		return nil, nil
	}
	now := r.clock()

	if replacement, removed := RemovedVirtual(requested); removed {
		return nil, &UnavailableError{
			Kind:        NameRemoved,
			Model:       strings.TrimSpace(requested),
			Replacement: replacement,
		}
	}

	if pol, ok := r.policyLocked(requested); ok {
		return r.candidatesForPolicy(req, pol, now, opts)
	}
	return r.candidatesForModel(req, strings.TrimSpace(requested), now, opts)
}

// candidatesForPolicy implements the virtual path: score the whole pool with one
// policy's filters and weights (FR-5.1).
func (r *Router) candidatesForPolicy(req Requirements, pol Policy, now time.Time, opts Options) ([]Candidate, error) {
	entries := opts.Pool.Candidates(pool.SelectOptions{
		OnlyFree:          pol.OnlyFree,
		NeedTools:         req.NeedTools || pol.RequireTools,
		NeedVision:        req.NeedVision || pol.RequireVision,
		NeedJSON:          req.NeedJSON,
		MinContext:        max(req.RequiredContext, pol.MinContext),
		IncludeUnverified: pol.IncludeUnverified,
		Sources:           pol.Sources,
	})
	if len(entries) == 0 {
		return nil, nil
	}

	entries, breakerNotes := r.applyBreakers(entries, now, opts)

	ctx := scoreContext{
		weights:         pol.Weights,
		requiredContext: max(req.RequiredContext, pol.MinContext),
		now:             now,
		entries:         entries,
	}
	ctx.observe()

	out := make([]Candidate, 0, len(entries))
	for _, e := range entries {
		score, detail := ctx.score(e)
		if note, ok := breakerNotes[e.ID]; ok {
			detail = note + " " + detail
		}
		out = append(out, Candidate{Entry: e, Score: score, Detail: detail})
	}

	sortEntries(out)

	return out, nil
}

// candidatesForModel implements the concrete-model path: narrow to the entries
// that carry the requested name, and say precisely why if none of them can serve.
//
// The order of the checks is the order of how actionable each answer is for the
// caller, and it deliberately runs *before* the breaker filter: "that model is
// quarantined until 14:32" is more useful than "we tried it and got a 502".
func (r *Router) candidatesForModel(req Requirements, requested string, now time.Time, opts Options) ([]Candidate, error) {
	matches := opts.Pool.ByModelID(requested)
	if len(matches) == 0 {
		return nil, &UnavailableError{Kind: UnknownName, Model: requested}
	}

	capable := make([]pool.Entry, 0, len(matches))
	missing := map[string]bool{}
	for _, e := range matches {
		var absent []string
		if req.NeedTools && !e.Tools {
			absent = append(absent, "tools")
		}
		if req.NeedVision && !e.Vision {
			absent = append(absent, "vision")
		}
		if req.NeedJSON && !e.JSON {
			absent = append(absent, "json")
		}
		if req.RequiredContext > 0 && e.ContextLength > 0 && e.ContextLength < req.RequiredContext {
			absent = append(absent, "context")
		}
		if len(absent) > 0 {
			for _, a := range absent {
				missing[a] = true
			}
			continue
		}
		capable = append(capable, e)
	}
	if len(capable) == 0 {
		return nil, &UnavailableError{Kind: LacksCapability, Model: requested, Missing: sortedKeys(missing)}
	}

	routable := make([]pool.Entry, 0, len(capable))
	states := make([]StateInfo, 0, len(capable))
	for _, e := range capable {
		if e.State.Routable() && !e.Manual.Disabled && !e.Source.Disabled {
			routable = append(routable, e)
			continue
		}
		states = append(states, StateInfo{
			Source: e.Source.ID,
			State:  e.State,
			Reason: e.StateReason,
			// A disabled *state* counts as "an operator turned it off" just as much
			// as the manual flag does, and the gateway maps that to 409 rather than
			// 503. Leaving it out would report a deliberate decision as a transient
			// condition and tell the client to retry something that will not change.
			Disabled: e.Manual.Disabled || e.Source.Disabled || e.State == pool.StateDisabled,
		})
	}
	if len(routable) == 0 {
		return nil, &UnavailableError{Kind: NotRoutable, Model: requested, States: states, RetryAfter: backoffHint(capable, now)}
	}

	// From here the request is a normal one that happens to have a short candidate
	// list: breakers, scoring and the attempt budget all behave as they do for a
	// virtual request.
	kept, breakerNotes := r.applyBreakers(routable, now, opts)

	ctx := scoreContext{
		weights:         opts.Weights,
		requiredContext: req.RequiredContext,
		now:             now,
		entries:         kept,
	}
	ctx.observe()

	out := make([]Candidate, 0, len(kept))
	for _, e := range kept {
		score, detail := ctx.score(e)
		if note, ok := breakerNotes[e.ID]; ok {
			detail = note + " " + detail
		}
		out = append(out, Candidate{Entry: e, Score: score, Detail: detail})
	}
	sortEntries(out)
	return out, nil
}

// sortEntries orders candidates: operator pins first, then score, then newest.
// Shared by both paths so a pinned model on two upstreams is chosen by the same
// rules a virtual request would use.
func sortEntries(out []Candidate) {
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Entry.Manual.Pinned != b.Entry.Manual.Pinned {
			return a.Entry.Manual.Pinned
		}
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		if a.Entry.Created != b.Entry.Created {
			return a.Entry.Created > b.Entry.Created
		}
		return a.Entry.ID < b.Entry.ID
	})
}

// backoffHint reports when the prober will next look at the entries that
// blocked the request, so the caller can say "ask again in a bit" instead of
// "this will never work".
//
// It is deliberately Health.NextProbeAt and not the backoff schedule: that field
// is the moment the entry is scheduled to be re-evaluated, which is the only
// honest answer available. It is a hint about *when we will check*, not a promise
// that the model will be available then — a quarantined entry can fail its next
// probe and go straight back to a longer backoff.
//
// A manually disabled entry has no scheduled probe, so it yields zero, and the
// gateway reports "retrying will not help" rather than a delay that never arrives.
func backoffHint(entries []pool.Entry, now time.Time) time.Duration {
	var soonest time.Time
	for _, e := range entries {
		// A disabled entry is skipped even though it has a scheduled probe. The
		// probe cannot make it routable while it is switched off, so offering a
		// delay would contradict the same response's "retrying will not help" and
		// teach the client to wait for something that never arrives.
		if e.Manual.Disabled || e.Source.Disabled || e.State == pool.StateDisabled {
			continue
		}
		next := e.Health.NextProbeAt
		if next.IsZero() || !next.After(now) {
			continue
		}
		if soonest.IsZero() || next.Before(soonest) {
			soonest = next
		}
	}
	if soonest.IsZero() {
		return 0
	}
	return soonest.Sub(now)
}

func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// applyBreakers drops entries whose breaker is open, unless that would leave
// nothing to try: a hard failure is worse than a risky attempt, and the request
// path still has failover.
func (r *Router) applyBreakers(entries []pool.Entry, now time.Time, opts Options) ([]pool.Entry, map[string]string) {
	notes := map[string]string{}

	open := make([]pool.Entry, 0, len(entries))
	for _, e := range entries {
		if opts.Pool.BreakerAllows(e.ID, now) {
			open = append(open, e)
			continue
		}
		notes[e.ID] = fmt.Sprintf("breaker=open(until %s)", e.Breaker.OpenUntil.UTC().Format("15:04:05"))
	}
	if len(open) > 0 {
		// Note the excluded ones for the route log, but do not return them.
		entries = open
	} else {
		for id := range notes {
			notes[id] = "breaker=open(only option kept)"
		}
	}

	// Source-level breaker: avoid a source that is failing broadly.
	healths := opts.Pool.SourceHealths()
	bad := map[string]bool{}
	for _, h := range healths {
		if h.Calls >= int64(opts.MinSourceSamples) && h.ErrorRate >= opts.SourceErrorRate {
			bad[h.SourceID] = true
		}
	}
	if len(bad) == 0 {
		return entries, notes
	}

	kept := make([]pool.Entry, 0, len(entries))
	for _, e := range entries {
		if bad[e.Source.ID] {
			continue
		}
		kept = append(kept, e)
	}
	if len(kept) == 0 {
		for _, e := range entries {
			notes[e.ID] = fmt.Sprintf("source=%s(error rate, only source left) ", e.Source.ID) + notes[e.ID]
		}
		return entries, notes
	}
	for _, e := range entries {
		if bad[e.Source.ID] {
			notes[e.ID] = fmt.Sprintf("source=%s(error rate)", e.Source.ID)
		}
	}
	return kept, notes
}

func (r *Router) clock() time.Time {
	if r.opts.Now != nil {
		return r.opts.Now()
	}
	return time.Now()
}

// scoreContext precomputes the normalisation ranges over the candidate set.
type scoreContext struct {
	weights         Weights
	requiredContext int
	now             time.Time
	entries         []pool.Entry

	minCreated, maxCreated int64
	maxManualAbs           float64
}

func (c *scoreContext) observe() {
	if len(c.entries) == 0 {
		return
	}
	c.minCreated, c.maxCreated = c.entries[0].Created, c.entries[0].Created
	for _, e := range c.entries {
		if e.Created < c.minCreated {
			c.minCreated = e.Created
		}
		if e.Created > c.maxCreated {
			c.maxCreated = e.Created
		}
		if abs := math.Abs(e.Manual.Weight); abs > c.maxManualAbs {
			c.maxManualAbs = abs
		}
	}
}

// score returns the weighted score and a human-readable breakdown (FR-5.7).
func (c *scoreContext) score(e pool.Entry) (float64, string) {
	w := c.weights

	newest := 1.0
	if c.maxCreated != c.minCreated {
		newest = float64(e.Created-c.minCreated) / float64(c.maxCreated-c.minCreated)
	}

	success := e.Stats.SuccessRate()

	latency := 0.5 // neutral until there is a sample
	if p50 := e.Stats.LatencyPercentile(0.5); p50 > 0 {
		latency = 1 / (1 + float64(p50)/w.TargetLatencyMS)
	}

	contextFit := 0.5
	if c.requiredContext > 0 && e.ContextLength > 0 {
		headroom := float64(e.ContextLength-c.requiredContext) / float64(e.ContextLength)
		contextFit = clamp(headroom, 0, 1)
	}

	manual := 0.0
	if c.maxManualAbs > 0 {
		manual = clamp(e.Manual.Weight/c.maxManualAbs, -1, 1)
	}

	ratePenalty := w.PenaltyRateLimit * e.Stats.RateLimitRatio()
	recentPenalty := w.PenaltyRecentFail * c.recentFailFactor(e)

	score := w.Newest*newest +
		w.Success*success +
		w.Latency*latency +
		w.ContextFit*contextFit +
		w.Manual*manual -
		ratePenalty -
		recentPenalty

	detail := fmt.Sprintf("newest=%.2f success=%.2f latency=%.2f ctx=%.2f manual=%.2f rate=%.2f recent=%.2f",
		newest, success, latency, contextFit, manual, ratePenalty, recentPenalty)
	return score, detail
}

// recentFailFactor scales a recent failure by how long ago it was.
func (c *scoreContext) recentFailFactor(e pool.Entry) float64 {
	if e.Health.LastFailureAt.IsZero() {
		return 0
	}
	age := c.now.Sub(e.Health.LastFailureAt)
	window := c.weights.RecentFailWindow
	if age < 0 || age > window {
		return 0
	}
	recency := 1 - float64(age)/float64(window)
	// Scale by how deep the failure streak is, saturating at three.
	depth := clamp(float64(e.Health.ConsecutiveFailures)/3, 0, 1)
	return recency * depth
}

func clamp(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
