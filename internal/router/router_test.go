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

// withCreatedState composes the two attributes that decide whether an entry is
// routable, for the map form that holds a single entryOpt.
func withCreatedState(created int64, s pool.State) entryOpt {
	return func(e *pool.Entry) { e.Created, e.State = created, s }
}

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

// order renders a candidate list as model ids.
//
// It takes the error as a trailing variadic so the many virtual-path tests can
// pass Candidates' result straight through. Discarding it is safe *for those
// tests only*: the virtual path never returns an error, which is the property
// TestVirtualNamesRoute asserts. Tests that exercise the concrete-model path call
// Candidates directly so they can assert on the *UnavailableError.
func order(cands []Candidate, _ ...error) []string {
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

// TestConcreteModelIsPinnedToItsOwnName is the FR-5.10 behaviour that replaced
// "promote the requested model and keep the rest as fallbacks".
//
// The deleted test asserted the opposite — that the other models stayed in the list
// as fallbacks. That behaviour is what this change removes: a client that asked
// for one model and silently received another had no way to notice.
func TestConcreteModelIsPinnedToItsOwnName(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{
		"newest": {withCreated(3000)},
		"picked": {withCreated(1000)},
	})
	r := newRouter(p, DefaultWeights())

	cands, err := r.Candidates(Requirements{}, "picked")
	if err != nil {
		t.Fatalf("Candidates = %v, want the requested model served", err)
	}
	if got := order(cands); len(got) != 1 || got[0] != "picked" {
		t.Fatalf("candidates = %v, want only the requested model", got)
	}
}

// TestConcreteModelWithNoPoolEntryIsAnError covers the case that used to return
// HTTP 200 with an unrelated model: a name that is not in the pool at all.
func TestConcreteModelWithNoPoolEntryIsAnError(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{"newest": {withCreated(3000)}})
	r := newRouter(p, DefaultWeights())

	_, err := r.Candidates(Requirements{}, "vendor/unknown")
	u, ok := err.(*UnavailableError)
	if !ok {
		t.Fatalf("err = %v (%T), want *UnavailableError", err, err)
	}
	if u.Kind != UnknownName {
		t.Fatalf("Kind = %v, want UnknownName", u.Kind)
	}
	if u.Model != "vendor/unknown" {
		t.Errorf("Model = %q, want the requested name", u.Model)
	}
}

// TestVirtualNamesRoute is the regression guard for "auto is unchanged": it
// asserts the scored order, which is what the virtual path has always done.
func TestVirtualNamesRoute(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{
		"newest": {withCreated(3000)},
		"old":    {withCreated(1000)},
	})
	r := newRouter(p, DefaultWeights())

	for _, name := range []string{"auto", ""} {
		cands, err := r.Candidates(Requirements{}, name)
		if err != nil {
			t.Fatalf("name %q: err = %v, want the scored order", name, err)
		}
		got := order(cands)
		want := []string{"newest", "old"}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("name %q order = %v, want %v", name, got, want)
		}
	}
}

// TestRemovedVirtualNamesError covers the rename. It matters because a client
// configured with "free" is not broken by anything the gateway did, and telling it
// "no such model" would read as a typo.
func TestRemovedVirtualNamesError(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{"m": {withCreated(1000)}})
	r := newRouter(p, DefaultWeights())

	for _, name := range []string{"free", "free:newest"} {
		_, err := r.Candidates(Requirements{}, name)
		u, ok := err.(*UnavailableError)
		if !ok {
			t.Fatalf("name %q: err = %v (%T), want *UnavailableError", name, err, err)
		}
		if u.Kind != NameRemoved {
			t.Errorf("name %q: Kind = %v, want NameRemoved", name, u.Kind)
		}
		if u.Replacement != DefaultPolicyName {
			t.Errorf("name %q: Replacement = %q, want %q", name, u.Replacement, DefaultPolicyName)
		}
	}
}

func TestScoreDetailIsRecorded(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{"m": {withCreated(1000)}})
	r := newRouter(p, DefaultWeights())
	cands, err := r.Candidates(Requirements{}, "")
	if err != nil {
		t.Fatalf("Candidates = %v", err)
	}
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
	if got, err := r.Candidates(Requirements{}, "auto"); err != nil || len(got) != 0 {
		t.Fatalf("candidates = %v, err = %v, want none", got, err)
	}
}

// buildSameModelPool constructs the one shape buildPool cannot express: the same
// ModelID served by two upstreams. The pool is keyed by source::model, so this is
// a legitimate pair, not a duplicate.
func buildSameModelPool(t *testing.T, modelID string, opts map[string]entryOpt) *pool.Pool {
	t.Helper()
	p := pool.New()
	for srcID, opt := range opts {
		e := pool.Entry{
			Source:        pool.Source{ID: srcID},
			ModelID:       modelID,
			Canonical:     strings.TrimSuffix(modelID, ":free"),
			IsFree:        true,
			State:         pool.StateAvailable,
			Created:       1000,
			ContextLength: 131072,
		}
		e.ID = pool.EntryID(srcID, modelID)
		opt(&e)
		p.Upsert(e)
	}
	return p
}

// TestSameModelOnTwoSourcesOffersBoth is the reason the pinned path keeps a
// candidate list at all instead of resolving to one entry: two upstreams serving
// the same model are interchangeable to the client, so the request may fail over
// between them — but only between them.
func TestSameModelOnTwoSourcesOffersBoth(t *testing.T) {
	p := buildSameModelPool(t, "vendor/model:free", map[string]entryOpt{
		"alpha": withCreated(1000),
		"beta":  withCreated(2000),
	})
	r := newRouter(p, DefaultWeights())

	cands, err := r.Candidates(Requirements{}, "vendor/model:free")
	if err != nil {
		t.Fatalf("Candidates = %v, want the requested model served", err)
	}
	if len(cands) != 2 {
		t.Fatalf("candidates = %v, want both sources offering the same model", order(cands))
	}
	// Newest first, same as any other ranking (D24: the pinned path reuses the
	// scored order rather than inventing a new one).
	if cands[0].Entry.Source.ID != "beta" {
		t.Errorf("first candidate source = %q, want beta (newest)", cands[0].Entry.Source.ID)
	}
}

// TestOneSourceQuarantinedStillRoutesOnTheOther is the partial-availability case,
// and the reason the pinned path checks routability per entry instead of rejecting
// the model outright. Rejecting here would take down a healthy upstream's model
// because an unrelated one was sick.
func TestOneSourceQuarantinedStillRoutesOnTheOther(t *testing.T) {
	p := buildSameModelPool(t, "vendor/model:free", map[string]entryOpt{
		"healthy": withCreated(2000),
		"sick":    withCreatedState(1000, pool.StateQuarantined),
	})
	r := newRouter(p, DefaultWeights())

	cands, err := r.Candidates(Requirements{}, "vendor/model:free")
	if err != nil {
		t.Fatalf("Candidates = %v, want the healthy source to serve it", err)
	}
	if len(cands) != 1 || cands[0].Entry.Source.ID != "healthy" {
		t.Fatalf("candidates = %v, want only the healthy source", cands)
	}
}

// TestCanonicalIsNotMatched pins D22: only the exact ModelID is honoured. The
// Canonical slug is not in GET /v1/models, so a client cannot discover it, and
// honouring it would make "the same model name" ambiguous — one slug would match
// both the ":free" and the non-":free" entry of the same model.
func TestCanonicalIsNotMatched(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{
		"vendor/model:free": {withCreated(1000)},
	})
	r := newRouter(p, DefaultWeights())

	_, err := r.Candidates(Requirements{}, "vendor/model")
	u, ok := err.(*UnavailableError)
	if !ok {
		t.Fatalf("err = %v (%T), want *UnavailableError", err, err)
	}
	if u.Kind != UnknownName {
		t.Errorf("Kind = %v, want UnknownName: the canonical slug is not a requestable name", u.Kind)
	}
}

// TestPinnedRequestIsTrimmed covers whitespace tolerance, which the virtual path
// has always had: a client that sends " auto " means auto.
func TestPinnedRequestIsTrimmed(t *testing.T) {
	p := buildPool(t, map[string][]entryOpt{"m": {withCreated(1000)}})
	r := newRouter(p, DefaultWeights())

	for _, name := range []string{"m", " m "} {
		cands, err := r.Candidates(Requirements{}, name)
		if err != nil {
			t.Fatalf("name %q: err = %v, want it served", name, err)
		}
		if len(cands) != 1 {
			t.Fatalf("name %q: candidates = %v, want one", name, order(cands))
		}
	}
}
