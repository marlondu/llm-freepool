package pool

import (
	"testing"
	"time"
)

func statsPool(t *testing.T) (*Pool, time.Time) {
	t.Helper()
	p := New()
	now := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)
	p.Upsert(Entry{
		ID: EntryID("src", "m"), Source: Source{ID: "src"}, ModelID: "m",
		State: StateAvailable, IsFree: true, Created: 1000,
	})
	return p, now
}

func record(p *Pool, id string, now time.Time, o OutcomeRecord) Entry {
	o.At = now
	e, _ := p.RecordOutcome(id, o)
	return e
}

// TestStatsCountOutcomes checks FR-4.2's counters.
func TestStatsCountOutcomes(t *testing.T) {
	p, now := statsPool(t)
	id := EntryID("src", "m")

	record(p, id, now, OutcomeRecord{Success: true, LatencyMS: 100, TTFTMS: 40})
	record(p, id, now, OutcomeRecord{Success: true, LatencyMS: 300, TTFTMS: 60})
	record(p, id, now, OutcomeRecord{RateLimited: true, LatencyMS: 5})
	record(p, id, now, OutcomeRecord{ClientError: true, LatencyMS: 8})
	e := record(p, id, now, OutcomeRecord{LatencyMS: 20, Err: "boom"})

	s := e.Stats
	if s.Calls != 5 || s.Success != 2 || s.RateLimited != 1 || s.ClientErrors != 1 || s.Failures != 1 {
		t.Fatalf("stats = %+v", s)
	}
	if got := s.LatencyPercentile(0.5); got != 20 {
		t.Errorf("p50 latency = %d, want 20 (sorted: 5,8,20,100,300)", got)
	}
	if got := s.LatencyPercentile(1); got != 300 {
		t.Errorf("p100 latency = %d, want 300", got)
	}
	if got := s.TTFTPercentile(0.5); got != 40 {
		// With two samples the lower index is the median, by convention.
		t.Errorf("p50 ttft = %d, want 40", got)
	}
	// Client errors must not count against the model in the breaker sense.
	if s.ErrorRate() <= 0 || s.ErrorRate() >= 1 {
		t.Errorf("ErrorRate = %v, want the model-side share only (1 failure + 1 rate limit of 5)", s.ErrorRate())
	}
	if got := s.ErrorRate(); got != 0.4 {
		t.Errorf("ErrorRate = %v, want 0.4", got)
	}
}

func TestSuccessRateHasNeutralPrior(t *testing.T) {
	var zero Stats
	if got := zero.SuccessRate(); got != 0.5 {
		t.Errorf("SuccessRate with no history = %v, want 0.5 (Laplace prior)", got)
	}
	s := Stats{Calls: 10, Success: 10}
	if got := s.SuccessRate(); got == 1 {
		t.Errorf("SuccessRate = %v, want < 1 so a perfect record is not absolute", got)
	}
	if got := s.SuccessRate(); got < 0.9 {
		t.Errorf("SuccessRate = %v, want high for a perfect record", got)
	}
}

func TestStatsWindowRollsOver(t *testing.T) {
	p, now := statsPool(t)
	id := EntryID("src", "m")

	record(p, id, now, OutcomeRecord{})
	record(p, id, now, OutcomeRecord{})
	if e, _ := p.Get(id); e.Stats.Calls != 2 {
		t.Fatalf("calls = %d, want 2", e.Stats.Calls)
	}

	// A day and a half later the window must start fresh.
	later := now.Add(36 * time.Hour)
	e := record(p, id, later, OutcomeRecord{Success: true, LatencyMS: 50})
	if e.Stats.Calls != 1 || e.Stats.Success != 1 {
		t.Fatalf("stats after rollover = %+v, want a fresh window", e.Stats)
	}
	if len(e.Stats.RecentLatencyMS) != 1 {
		t.Fatalf("latency samples = %v, want only the post-rollover one", e.Stats.RecentLatencyMS)
	}
}

func TestLatencySamplesAreBounded(t *testing.T) {
	p, now := statsPool(t)
	id := EntryID("src", "m")
	for i := 0; i < recentSamples+10; i++ {
		record(p, id, now, OutcomeRecord{Success: true, LatencyMS: int64(i + 1)})
	}
	e, _ := p.Get(id)
	if len(e.Stats.RecentLatencyMS) != recentSamples {
		t.Fatalf("samples = %d, want the %d most recent", len(e.Stats.RecentLatencyMS), recentSamples)
	}
	if e.Stats.RecentLatencyMS[len(e.Stats.RecentLatencyMS)-1] != int32(recentSamples+10) {
		t.Errorf("newest sample not retained: %v", e.Stats.RecentLatencyMS)
	}
}

// TestBreakerOpensOnErrorRate is FR-5.4.
func TestBreakerOpensOnErrorRate(t *testing.T) {
	p, now := statsPool(t)
	id := EntryID("src", "m")
	policy := p.BreakerPolicy()

	// Below the minimum sample count nothing opens.
	for i := 0; i < policy.MinSamples-1; i++ {
		record(p, id, now, OutcomeRecord{Err: "500"})
	}
	if !p.BreakerAllows(id, now) {
		t.Fatalf("breaker opened after %d samples, want %d", policy.MinSamples-1, policy.MinSamples)
	}

	// Crossing the error rate with enough samples opens it.
	record(p, id, now, OutcomeRecord{Err: "500"})
	if p.BreakerAllows(id, now) {
		t.Fatal("breaker still allows traffic after the error rate threshold was crossed")
	}
	e, _ := p.Get(id)
	if e.Breaker.State != BreakerOpen || e.Breaker.Opens != 1 {
		t.Fatalf("breaker = %+v, want open with one open recorded", e.Breaker)
	}
	if want := now.Add(policy.BaseCooldown); !e.Breaker.OpenUntil.Equal(want) {
		t.Errorf("OpenUntil = %v, want %v", e.Breaker.OpenUntil, want)
	}
	// It stays closed to traffic until the cooldown expires.
	if p.BreakerAllows(id, now.Add(policy.BaseCooldown-time.Second)) {
		t.Error("breaker admitted traffic before the cooldown elapsed")
	}
	if !p.BreakerAllows(id, now.Add(policy.BaseCooldown+time.Second)) {
		t.Error("breaker did not half-open after the cooldown")
	}
}

// TestBreakerHalfOpenAdmissionLimitsBurst checks the probe window: once an
// expired breaker admits traffic, it must not be flooded again until the
// in-flight probe has had its chance.
func TestBreakerHalfOpenAdmissionLimitsBurst(t *testing.T) {
	p, now := statsPool(t)
	id := EntryID("src", "m")
	policy := p.BreakerPolicy()
	for i := 0; i < policy.MinSamples; i++ {
		record(p, id, now, OutcomeRecord{Err: "500"})
	}

	after := now.Add(policy.BaseCooldown + time.Second)
	if !p.BreakerAllows(id, after) {
		t.Fatal("expected the breaker to half-open")
	}
	p.AdmitRequest(id, after)

	e, _ := p.Get(id)
	if e.Breaker.State != BreakerHalfOpen {
		t.Fatalf("state = %q, want half_open", e.Breaker.State)
	}
	if !e.Breaker.OpenUntil.After(after) {
		t.Fatal("half-open should extend the probe window")
	}
	// While the probe is in flight the breaker stays closed to traffic.
	if p.BreakerAllows(id, after.Add(time.Second)) {
		t.Error("half-open breaker admitted a second request inside the probe window")
	}
	// If the probe never reports back, the window expires and a new one opens.
	if !p.BreakerAllows(id, e.Breaker.OpenUntil.Add(time.Second)) {
		t.Error("breaker never admits another probe after the window expires")
	}
}

// TestBreakerClosesOnSuccess covers recovery.
func TestBreakerClosesOnSuccess(t *testing.T) {
	p, now := statsPool(t)
	id := EntryID("src", "m")
	policy := p.BreakerPolicy()
	for i := 0; i < policy.MinSamples; i++ {
		record(p, id, now, OutcomeRecord{Err: "500"})
	}

	after := now.Add(policy.BaseCooldown + time.Second)
	p.AdmitRequest(id, after)
	e := record(p, id, after, OutcomeRecord{Success: true, LatencyMS: 100})
	if e.Breaker.State != "" || e.Breaker.Opens != 0 || e.Breaker.Cooldown != 0 {
		t.Fatalf("breaker = %+v, want fully closed after a success", e.Breaker)
	}
}

// TestBreakerEscalatesCooldownOnRepeatedOpens covers the backoff growth.
func TestBreakerEscalatesCooldownOnRepeatedOpens(t *testing.T) {
	p, now := statsPool(t)
	id := EntryID("src", "m")
	policy := p.BreakerPolicy()
	for i := 0; i < policy.MinSamples; i++ {
		record(p, id, now, OutcomeRecord{Err: "500"})
	}

	want := policy.BaseCooldown
	at := now
	for open := 1; open <= 4; open++ {
		e, _ := p.Get(id)
		if e.Breaker.Cooldown != want {
			t.Fatalf("open %d: cooldown = %v, want %v", open, e.Breaker.Cooldown, want)
		}
		if e.Breaker.Cooldown > policy.MaxCooldown {
			t.Fatalf("cooldown %v exceeded the cap %v", e.Breaker.Cooldown, policy.MaxCooldown)
		}

		// Wait out the cooldown, admit a probe, and fail it again.
		at = e.Breaker.OpenUntil.Add(time.Second)
		p.AdmitRequest(id, at)
		record(p, id, at, OutcomeRecord{Err: "500"})

		want *= 2
		if want > policy.MaxCooldown {
			want = policy.MaxCooldown
		}
	}
}

func TestBreakerIgnoresClientErrors(t *testing.T) {
	p, now := statsPool(t)
	id := EntryID("src", "m")
	for i := 0; i < 10; i++ {
		record(p, id, now, OutcomeRecord{ClientError: true})
	}
	if !p.BreakerAllows(id, now) {
		t.Fatal("a bad client request must not open the breaker")
	}
}

func TestCloseBreakerIsAnOperatorAction(t *testing.T) {
	p, now := statsPool(t)
	id := EntryID("src", "m")
	for i := 0; i < 5; i++ {
		record(p, id, now, OutcomeRecord{Err: "500"})
	}
	if p.BreakerAllows(id, now) {
		t.Fatal("expected an open breaker")
	}
	if !p.CloseBreaker(id) {
		t.Fatal("CloseBreaker returned false")
	}
	if !p.BreakerAllows(id, now) {
		t.Fatal("breaker still open after an operator reset")
	}
}

func TestSourceHealthAggregatesEntries(t *testing.T) {
	p, now := statsPool(t)
	other := Entry{
		ID: EntryID("src", "m2"), Source: Source{ID: "src"}, ModelID: "m2",
		State: StateAvailable, IsFree: true, Created: 900,
	}
	p.Upsert(other)

	record(p, EntryID("src", "m"), now, OutcomeRecord{Success: true})
	record(p, EntryID("src", "m2"), now, OutcomeRecord{Err: "500"})

	healths := p.SourceHealths()
	if len(healths) != 1 {
		t.Fatalf("healths = %+v, want one source", healths)
	}
	h := healths[0]
	if h.Entries != 2 || h.Calls != 2 || h.Success != 1 || h.Failures != 1 {
		t.Fatalf("source health = %+v", h)
	}
	if h.ErrorRate != 0.5 || h.Available != 2 {
		t.Fatalf("source health = %+v, want error rate 0.5 and 2 available", h)
	}
}

// TestStatsSurviveSnapshotRestore keeps the dashboard honest across restarts.
func TestStatsSurviveSnapshotRestore(t *testing.T) {
	p, now := statsPool(t)
	id := EntryID("src", "m")
	record(p, id, now, OutcomeRecord{Success: true, LatencyMS: 120, TTFTMS: 30})
	for i := 0; i < 5; i++ {
		record(p, id, now, OutcomeRecord{Err: "500"})
	}

	restored := New()
	restored.Restore(p.Snapshot().Entries)

	e, ok := restored.Get(id)
	if !ok {
		t.Fatal("entry lost")
	}
	if e.Stats.Calls != 6 || e.Stats.Success != 1 {
		t.Fatalf("stats not preserved: %+v", e.Stats)
	}
	if e.Breaker.State != BreakerOpen {
		t.Fatalf("breaker not preserved: %+v", e.Breaker)
	}
	if got := e.Stats.LatencyPercentile(1); got != 120 {
		t.Errorf("latency samples not preserved: %v", e.Stats.RecentLatencyMS)
	}
}
