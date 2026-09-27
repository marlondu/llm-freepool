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
	if opts.Weights == (Weights{}) {
		opts.Weights = DefaultWeights()
	}
	if opts.Weights.TargetLatencyMS <= 0 {
		opts.Weights.TargetLatencyMS = DefaultWeights().TargetLatencyMS
	}
	if opts.Weights.RecentFailWindow <= 0 {
		opts.Weights.RecentFailWindow = DefaultWeights().RecentFailWindow
	}
	if opts.MinSourceSamples <= 0 {
		opts.MinSourceSamples = 5
	}
	if opts.SourceErrorRate <= 0 {
		opts.SourceErrorRate = 0.6
	}
	return opts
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

// Candidates returns the ordered candidate list for a request.
func (r *Router) Candidates(req Requirements, requested string) []Candidate {
	opts := r.Options()
	if opts.Pool == nil {
		return nil
	}
	now := r.clock()

	entries := opts.Pool.Candidates(pool.SelectOptions{
		OnlyFree:          opts.OnlyFree,
		NeedTools:         req.NeedTools,
		NeedVision:        req.NeedVision,
		NeedJSON:          req.NeedJSON,
		MinContext:        req.RequiredContext,
		IncludeUnverified: opts.IncludeUnverified,
	})
	if len(entries) == 0 {
		return nil
	}

	entries, breakerNotes := r.applyBreakers(entries, now, opts)

	ctx := scoreContext{
		weights:         opts.Weights,
		requiredContext: req.RequiredContext,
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

	// Pinned entries keep their precedence; everything else is ranked by score.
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

	return r.promoteRequested(out, requested)
}

// promoteRequested floats an explicitly requested model to the front, keeping
// the scored order behind it as fallbacks (FR-4.7).
func (r *Router) promoteRequested(cands []Candidate, requested string) []Candidate {
	requested = strings.TrimSpace(requested)
	// A virtual model asks for a policy, not for an entry, so the scored order
	// already is the answer. See virtual.go for the vocabulary.
	if IsVirtual(requested) {
		return cands
	}

	matches := make([]Candidate, 0, len(cands))
	rest := make([]Candidate, 0, len(cands))
	for _, c := range cands {
		if c.Entry.ModelID == requested || c.Entry.Canonical == requested {
			matches = append(matches, c)
			continue
		}
		rest = append(rest, c)
	}
	return append(matches, rest...)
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
