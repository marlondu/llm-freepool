package router

import (
	"strings"
	"testing"
	"time"

	"llm-api-gateway/internal/pool"
)

var testNow = time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)

type entryOpt func(*pool.Entry)

func withCreated(created int64) entryOpt { return func(e *pool.Entry) { e.Created = created } }
func withWeight(w float64) entryOpt      { return func(e *pool.Entry) { e.Manual.Weight = w } }
func withPinned() entryOpt               { return func(e *pool.Entry) { e.Manual.Pinned = true } }
func withTools() entryOpt                { return func(e *pool.Entry) { e.Tools = true } }
func withVision() entryOpt               { return func(e *pool.Entry) { e.Vision = true } }
func withContext(ctx int) entryOpt       { return func(e *pool.Entry) { e.ContextLength = ctx } }
func withSource(id string) entryOpt      { return func(e *pool.Entry) { e.Source = pool.Source{ID: id} } }
func withState(s pool.State) entryOpt    { return func(e *pool.Entry) { e.State = s } }
func withStats(s pool.Stats) entryOpt    { return func(e *pool.Entry) { e.Stats = s } }

func buildPool(t *testing.T, specs map[string][]entryOpt) *pool.Pool {
	t.Helper()
	p := pool.New()
	for model, opts := range specs {
		e := pool.Entry{
			ID:            pool.EntryID("src", model),
			Source:        pool.Source{ID: "src"},
			ModelID:       model,
			Canonical:     model,
			IsFree:        true,
			State:         pool.StateAvailable,
			Created:       1000,
			ContextLength: 131072,
		}
		for _, opt := range opts {
			opt(&e)
		}
		// The pool key must follow the source actually assigned above.
		e.ID = pool.EntryID(e.Source.ID, model)
		p.Upsert(e)
	}
	return p
}

func newRouter(p *pool.Pool, weights Weights) *Router {
	return New(Options{Pool: p, Weights: weights, Now: func() time.Time { return testNow }})
}

func order(cands []Candidate) []string {
	out := make([]string, len(cands))
	for i, c := range cands {
		out[i] = c.Entry.ModelID
	}
	return out
}

// TestNewestWinsByDefault is the headline behaviour of FR-5.1.
func TestNewestWinsByDefault(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{
		"old":    {withCreated(1000)},
		"newest": {withCreated(3000)},
		"middle": {withCreated(2000)},
	})
	r := newRouter(p, DefaultWeights())

	got := order(r.Candidates(Requirements{}, "auto"))
	want := []string{"newest", "middle", "old"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("order = %v, want %v", got, want)
	}
}

// TestWeightsAreConfigurable shows success rate can outweigh recency.
func TestWeightsAreConfigurable(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{
		"newest-but-flaky": {withCreated(3000), withStats(pool.Stats{
			Calls: 10, Success: 2, Failures: 8, WindowStart: testNow,
		})},
		"older-but-solid": {withCreated(1000), withStats(pool.Stats{
			Calls: 10, Success: 10, WindowStart: testNow,
		})},
	})

	newestFirst := newRouter(p, DefaultWeights())
	if got := order(newestFirst.Candidates(Requirements{}, ""))[0]; got != "newest-but-flaky" {
		t.Fatalf("default weights picked %q, want the newest model despite its record", got)
	}

	successFirst := newRouter(p, Weights{
		Newest: 0, Success: 1, TargetLatencyMS: 5000, RecentFailWindow: time.Minute,
	})
	if got := order(successFirst.Candidates(Requirements{}, ""))[0]; got != "older-but-solid" {
		t.Fatalf("success-weighted router picked %q, want the reliable model", got)
	}
}

func TestRateLimitPenaltyDemotes(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{
		"newest-limited": {withCreated(3000), withStats(pool.Stats{
			Calls: 10, Success: 8, RateLimited: 2, WindowStart: testNow,
		})},
		"slightly-older": {withCreated(2900), withStats(pool.Stats{
			Calls: 10, Success: 10, WindowStart: testNow,
		})},
	})

	// With the newest weight dominant the limited model still leads ...
	if got := order(newRouter(p, DefaultWeights()).Candidates(Requirements{}, ""))[0]; got != "newest-limited" {
		t.Fatalf("picked %q, want the newest model to keep its edge at default weights", got)
	}

	// ... but a heavier rate-limit penalty flips it.
	heavy := DefaultWeights()
	heavy.PenaltyRateLimit = 5
	if got := order(newRouter(p, heavy).Candidates(Requirements{}, ""))[0]; got != "slightly-older" {
		t.Fatalf("picked %q, want the rate-limited model demoted once the penalty dominates", got)
	}
}

func TestRecentFailurePenaltyDemotes(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{
		"newest":        {withCreated(3000)},
		"older-healthy": {withCreated(2900)},
	})
	// Two probe failures: degraded (still routable) with a fresh failure streak.
	id := pool.EntryID("src", "newest")
	for i := 0; i < 2; i++ {
		p.ApplyProbe(id, pool.Outcome{
			At: testNow.Add(-time.Minute), Level: "L2", Verdict: pool.VerdictFail, Error: "500",
		})
	}

	weights := DefaultWeights()
	weights.PenaltyRecentFail = 3
	if got := order(newRouter(p, weights).Candidates(Requirements{}, ""))[0]; got != "older-healthy" {
		t.Fatalf("picked %q, want a recently failing model to be demoted", got)
	}

	// The same pool at default penalties keeps the newer model on top.
	if got := order(newRouter(p, DefaultWeights()).Candidates(Requirements{}, ""))[0]; got != "newest" {
		t.Fatalf("picked %q, want recency to win when the penalty is light", got)
	}
}

func TestManualWeightIsConfigurable(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{
		"newest":    {withCreated(3000)},
		"preferred": {withCreated(2900), withWeight(1)},
	})

	weights := DefaultWeights()
	weights.Manual = 1
	if got := order(newRouter(p, weights).Candidates(Requirements{}, ""))[0]; got != "preferred" {
		t.Fatalf("picked %q, want the manually weighted entry ahead once its weight dominates", got)
	}
	// At default weights (Manual = 0.10) recency still outweighs a max weight.
	if got := order(newRouter(p, DefaultWeights()).Candidates(Requirements{}, ""))[0]; got != "newest" {
		t.Fatalf("picked %q, want recency to keep the edge at default weights", got)
	}
}

func TestPinnedAlwaysFirst(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{
		"newest": {withCreated(3000)},
		"pinned": {withCreated(500), withPinned()},
	})

	got := order(newRouter(p, DefaultWeights()).Candidates(Requirements{}, ""))
	if len(got) != 2 || got[0] != "pinned" {
		t.Fatalf("order = %v, want the pinned entry first even though it is oldest", got)
	}
}

func TestCapabilityFilters(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{
		"plain":  {withCreated(3000), withContext(200000)},
		"tools":  {withCreated(2000), withTools()},
		"vision": {withCreated(1000), withVision()},
		"small":  {withCreated(500), withContext(8192)},
	})
	r := newRouter(p, DefaultWeights())

	got := order(r.Candidates(Requirements{NeedTools: true}, ""))
	if len(got) != 1 || got[0] != "tools" {
		t.Fatalf("NeedTools = %v, want [tools]", got)
	}

	got = order(r.Candidates(Requirements{NeedVision: true}, ""))
	if len(got) != 1 || got[0] != "vision" {
		t.Fatalf("NeedVision = %v, want [vision]", got)
	}

	got = order(r.Candidates(Requirements{RequiredContext: 100000}, ""))
	for _, id := range got {
		if id == "small" {
			t.Fatalf("RequiredContext let %q through: %v", id, got)
		}
	}
}

// TestContextFitPrefersHeadroom checks the context term is not inert.
func TestContextFitPrefersHeadroom(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{
		"tight": {withCreated(1000), withContext(16000)},
		"roomy": {withCreated(1000), withContext(200000)},
	})
	weights := Weights{ContextFit: 1, TargetLatencyMS: 5000, RecentFailWindow: time.Minute}
	r := newRouter(p, weights)

	got := order(r.Candidates(Requirements{RequiredContext: 16000}, ""))
	if got[0] != "roomy" {
		t.Fatalf("order = %v, want the model with more headroom first", got)
	}
}

// TestUnverifiedExcludedByDefault is FR-5.1 rule 5.
func TestUnverifiedExcludedByDefault(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{
		"verified":   {withCreated(1000), withState(pool.StateAvailable)},
		"unverified": {withCreated(9999), withState(pool.StateCandidate)},
	})
	r := newRouter(p, DefaultWeights())
	if got := order(r.Candidates(Requirements{}, "")); len(got) != 1 || got[0] != "verified" {
		t.Fatalf("candidates = %v, want only the verified model", got)
	}

	loose := New(Options{Pool: p, Weights: DefaultWeights(), IncludeUnverified: true,
		Now: func() time.Time { return testNow }})
	if got := order(loose.Candidates(Requirements{}, "")); len(got) != 2 {
		t.Fatalf("candidates with IncludeUnverified = %v, want both", got)
	}
}

// TestOpenBreakerIsAvoidedButNotFatal covers FR-5.4 at selection time.
func TestOpenBreakerIsAvoidedButNotFatal(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{
		"tripped": {withCreated(3000)},
		"healthy": {withCreated(1000)},
	})
	for i := 0; i < 5; i++ {
		p.RecordOutcome(pool.EntryID("src", "tripped"), pool.OutcomeRecord{At: testNow, Err: "500"})
	}

	r := newRouter(p, DefaultWeights())
	got := order(r.Candidates(Requirements{}, ""))
	if len(got) != 1 || got[0] != "healthy" {
		t.Fatalf("candidates = %v, want the tripped entry skipped", got)
	}

	// When every entry is tripped the router must still return something.
	all := buildPool(t, map[string][]entryOpt{"only": {withCreated(1000)}})
	for i := 0; i < 5; i++ {
		all.RecordOutcome(pool.EntryID("src", "only"), pool.OutcomeRecord{At: testNow, Err: "500"})
	}
	got = order(newRouter(all, DefaultWeights()).Candidates(Requirements{}, ""))
	if len(got) != 1 {
		t.Fatalf("candidates = %v, want the tripped entry kept when it is the only option", got)
	}
}

// TestUnhealthySourceIsAvoided covers the source-level breaker.
func TestUnhealthySourceIsAvoided(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{
		"good-source": {withCreated(1000), withSource("stable")},
		"bad-source":  {withCreated(3000), withSource("flaky")},
	})
	for i := 0; i < 10; i++ {
		p.RecordOutcome(pool.EntryID("flaky", "bad-source"), pool.OutcomeRecord{At: testNow, Err: "500"})
	}

	r := newRouter(p, DefaultWeights())
	got := order(r.Candidates(Requirements{}, ""))
	if len(got) != 1 || got[0] != "good-source" {
		t.Fatalf("candidates = %v, want the flaky source avoided", got)
	}
}

func TestRequestedModelIsPromoted(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{
		"newest": {withCreated(3000)},
		"picked": {withCreated(1000)},
	})
	r := newRouter(p, DefaultWeights())

	got := order(r.Candidates(Requirements{}, "picked"))
	if got[0] != "picked" {
		t.Fatalf("order = %v, want the requested model first", got)
	}
	if len(got) != 2 {
		t.Fatalf("order = %v, want the others kept as fallbacks", got)
	}

	// An unknown request falls back to scoring.
	if got := order(r.Candidates(Requirements{}, "vendor/unknown")); got[0] != "newest" {
		t.Fatalf("order = %v, want the scored order for an unknown model", got)
	}
	// Aliases are not model names.
	for _, alias := range []string{"auto", "free", "free:newest", ""} {
		if got := order(r.Candidates(Requirements{}, alias)); got[0] != "newest" {
			t.Fatalf("alias %q order = %v, want the scored order", alias, got)
		}
	}
}

func TestScoreDetailIsRecorded(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{"m": {withCreated(1000)}})
	r := newRouter(p, DefaultWeights())
	cands := r.Candidates(Requirements{}, "")
	if len(cands) != 1 {
		t.Fatalf("candidates = %v", cands)
	}
	for _, want := range []string{"newest=", "success=", "latency=", "ctx=", "rate=", "recent="} {
		if !strings.Contains(cands[0].Detail, want) {
			t.Errorf("detail %q is missing %q (FR-5.7 route log)", cands[0].Detail, want)
		}
	}
}

func TestEmptyPoolReturnsNothing(t *testing.T) {
	r := newRouter(pool.New(), DefaultWeights())
	if got := r.Candidates(Requirements{}, "auto"); len(got) != 0 {
		t.Fatalf("candidates = %v, want none", got)
	}
}
