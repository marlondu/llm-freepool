package pool

import (
	"testing"
	"time"
)

func healthPool(t *testing.T, entries ...Entry) (*Pool, time.Time) {
	t.Helper()
	p := New()
	now := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)
	for _, e := range entries {
		e.ID = EntryID("src", e.ModelID)
		e.Source = Source{ID: "src"}
		if e.Created == 0 {
			e.Created = 1000
		}
		p.upsertLocked(e, now)
	}
	return p, now
}

func stateOf(t *testing.T, p *Pool, id string) Entry {
	t.Helper()
	e, ok := p.Get(id)
	if !ok {
		t.Fatalf("entry %s missing", id)
	}
	return e
}

// TestProbeCandidateBecomesAvailable is the FR-5.1 rule 5 gate: a new model only
// enters routing after it passes a probe.
func TestProbeCandidateBecomesAvailable(t *testing.T) {
	p, now := healthPool(t, Entry{ModelID: "m", State: StateCandidate})
	id := EntryID("src", "m")

	if got := len(p.Candidates(SelectOptions{})); got != 0 {
		t.Fatalf("candidate is routable before probing (%d candidates)", got)
	}

	effect, _ := p.ApplyProbe(id, Outcome{At: now, Level: "L2", Verdict: VerdictPass, LatencyMS: 120})
	if effect.State != StateAvailable {
		t.Fatalf("state after first pass = %q, want available", effect.State)
	}
	if got := len(p.Candidates(SelectOptions{})); got != 1 {
		t.Fatalf("candidates after pass = %d, want 1", got)
	}
	e := stateOf(t, p, id)
	if !effect.NextProbeAt.Equal(now.Add(p.Policy().RecheckInterval)) {
		t.Errorf("NextProbeAt = %v, want now+recheck", effect.NextProbeAt)
	}
	if e.Health.LastVerdict != VerdictPass || e.Health.ConsecutiveSuccesses != 1 {
		t.Errorf("health = %+v", e.Health)
	}
}

// TestFailureEscalationQuarantines covers available -> degraded -> quarantined.
func TestFailureEscalationQuarantines(t *testing.T) {
	p, now := healthPool(t, Entry{ModelID: "m", State: StateAvailable})
	id := EntryID("src", "m")
	policy := p.Policy()

	// 1st failure: soft degradation, still routable.
	if effect, _ := p.ApplyProbe(id, Outcome{At: now, Level: "L2", Verdict: VerdictFail, Error: "500"}); effect.State != StateDegraded {
		t.Fatalf("after 1 failure state = %q, want degraded", effect.State)
	}
	if got := len(p.Candidates(SelectOptions{})); got != 1 {
		t.Fatalf("degraded entry should still be routable, got %d candidates", got)
	}

	// 2nd failure: still degraded, not yet quarantined.
	if effect, _ := p.ApplyProbe(id, Outcome{At: now, Level: "L2", Verdict: VerdictFail}); effect.State != StateDegraded {
		t.Fatalf("after 2 failures state = %q, want degraded", effect.State)
	}

	// 3rd failure: quarantined and out of routing.
	effect, _ := p.ApplyProbe(id, Outcome{At: now, Level: "L2", Verdict: VerdictFail})
	if effect.State != StateQuarantined {
		t.Fatalf("after %d failures state = %q, want quarantined", policy.FailureThreshold, effect.State)
	}
	if got := len(p.Candidates(SelectOptions{})); got != 0 {
		t.Fatalf("quarantined entry is still routable (%d candidates)", got)
	}
	if want := now.Add(policy.Backoff[2]); !effect.NextProbeAt.Equal(want) {
		t.Errorf("NextProbeAt = %v, want %v (escalating backoff)", effect.NextProbeAt, want)
	}
}

// TestQuarantineNeedsConsecutiveSuccesses covers FR-3.4's recovery rule.
func TestQuarantineNeedsConsecutiveSuccesses(t *testing.T) {
	p, now := healthPool(t, Entry{ModelID: "m", State: StateQuarantined})
	id := EntryID("src", "m")

	if effect, _ := p.ApplyProbe(id, Outcome{At: now, Level: "L2", Verdict: VerdictPass}); effect.State != StateQuarantined {
		t.Fatalf("one pass released quarantine, want it to stay quarantined")
	}
	effect, _ := p.ApplyProbe(id, Outcome{At: now, Level: "L2", Verdict: VerdictPass})
	if effect.State != StateAvailable {
		t.Fatalf("state after required successes = %q, want available", effect.State)
	}
}

// TestFailureResetsSuccessStreak makes sure a failure in the middle of a
// recovery does not count toward the streak.
func TestFailureResetsSuccessStreak(t *testing.T) {
	p, now := healthPool(t, Entry{ModelID: "m", State: StateQuarantined})
	id := EntryID("src", "m")

	p.ApplyProbe(id, Outcome{At: now, Level: "L2", Verdict: VerdictPass})
	p.ApplyProbe(id, Outcome{At: now, Level: "L2", Verdict: VerdictFail})
	effect, _ := p.ApplyProbe(id, Outcome{At: now, Level: "L2", Verdict: VerdictPass})
	if effect.State != StateQuarantined {
		t.Fatalf("state = %q, want still quarantined (streak was broken)", effect.State)
	}
	if e := stateOf(t, p, id); e.Health.ConsecutiveSuccesses != 1 {
		t.Errorf("ConsecutiveSuccesses = %d, want 1", e.Health.ConsecutiveSuccesses)
	}
}

// TestNetworkErrorDoesNotPenalize is FR-5.9, derived from the M0 finding that a
// gateway-side DNS timeout must not degrade a healthy model.
func TestNetworkErrorDoesNotPenalize(t *testing.T) {
	p, now := healthPool(t, Entry{ModelID: "m", State: StateAvailable})
	id := EntryID("src", "m")
	before := stateOf(t, p, id)

	effect, _ := p.ApplyProbe(id, Outcome{
		At: now, Level: "L2", Verdict: VerdictNetworkError,
		Error: "dial tcp: lookup openrouter.ai: i/o timeout",
	})

	if effect.State != StateAvailable {
		t.Fatalf("state after network error = %q, want available (FR-5.9)", effect.State)
	}
	after := stateOf(t, p, id)
	if after.Health.ConsecutiveFailures != before.Health.ConsecutiveFailures {
		t.Errorf("ConsecutiveFailures = %d, want unchanged (%d)",
			after.Health.ConsecutiveFailures, before.Health.ConsecutiveFailures)
	}
	if after.Health.NextProbeAt.IsZero() {
		t.Error("network error should schedule a retry")
	}
	// Three network errors in a row must still leave the model routable.
	for i := 0; i < 3; i++ {
		p.ApplyProbe(id, Outcome{At: now, Level: "L2", Verdict: VerdictNetworkError, Error: "timeout"})
	}
	if got := len(p.Candidates(SelectOptions{})); got != 1 {
		t.Fatalf("model dropped out of routing because of gateway network faults (%d candidates)", got)
	}
}

func TestRateLimitedDegradesWithCooldown(t *testing.T) {
	p, now := healthPool(t, Entry{ModelID: "m", State: StateAvailable})
	id := EntryID("src", "m")

	effect, _ := p.ApplyProbe(id, Outcome{
		At: now, Level: "L2", Verdict: VerdictRateLimited, HTTPStatus: 429,
		RetryAfter: 90 * time.Second, Error: "rate limited",
	})
	if effect.State != StateDegraded {
		t.Fatalf("state = %q, want degraded", effect.State)
	}
	if want := now.Add(90 * time.Second); !effect.NextProbeAt.Equal(want) {
		t.Errorf("NextProbeAt = %v, want %v (Retry-After honoured)", effect.NextProbeAt, want)
	}

	effect, _ = p.ApplyProbe(id, Outcome{At: now, Level: "L2", Verdict: VerdictRateLimited, HTTPStatus: 429})
	if want := now.Add(p.Policy().RateLimitCooldown); !effect.NextProbeAt.Equal(want) {
		t.Errorf("NextProbeAt = %v, want default cooldown %v", effect.NextProbeAt, want)
	}
}

func TestUnauthorizedQuarantinesAndFlagsSource(t *testing.T) {
	p, now := healthPool(t, Entry{ModelID: "m", State: StateAvailable})
	id := EntryID("src", "m")

	effect, _ := p.ApplyProbe(id, Outcome{At: now, Level: "L2", Verdict: VerdictUnauthorized, HTTPStatus: 401})
	if !effect.SourceAuthFailed {
		t.Error("SourceAuthFailed = false, want true so the source is paused")
	}
	if effect.State != StateQuarantined {
		t.Errorf("state = %q, want quarantined", effect.State)
	}
}

// TestQuotaExhaustedWaitsForReset covers FR-3.2: spending the daily budget is not
// the model's fault, so its state is preserved.
func TestQuotaExhaustedWaitsForReset(t *testing.T) {
	p, now := healthPool(t, Entry{ModelID: "m", State: StateAvailable})
	id := EntryID("src", "m")

	effect, _ := p.ApplyProbe(id, Outcome{At: now, Level: "L2", Verdict: VerdictQuotaExhausted, HTTPStatus: 402})
	if !effect.SourceQuotaExhausted {
		t.Error("SourceQuotaExhausted = false, want true")
	}
	if effect.State != StateAvailable {
		t.Errorf("state = %q, want available", effect.State)
	}
	want := time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC)
	if !effect.NextProbeAt.Equal(want) {
		t.Errorf("NextProbeAt = %v, want next UTC midnight %v", effect.NextProbeAt, want)
	}
}

func TestSkippedLeavesStateAndScheduleAlone(t *testing.T) {
	p, now := healthPool(t, Entry{ModelID: "m", State: StateCandidate})
	id := EntryID("src", "m")

	effect, _ := p.ApplyProbe(id, Outcome{At: now, Level: "L1", Verdict: VerdictSkipped, Evidence: "endpoints endpoint unsupported"})
	if effect.State != StateCandidate {
		t.Fatalf("state = %q, want candidate (inconclusive must not promote)", effect.State)
	}
	if !effect.NextProbeAt.Equal(now) {
		t.Errorf("NextProbeAt = %v, want now so L2 runs immediately", effect.NextProbeAt)
	}
	if e := stateOf(t, p, id); e.Health.ConsecutiveFailures != 0 || e.Health.ConsecutiveSuccesses != 0 {
		t.Errorf("health counters moved on a skipped probe: %+v", e.Health)
	}
}

func TestProbeHistoryIsCapped(t *testing.T) {
	p, now := healthPool(t, Entry{ModelID: "m", State: StateAvailable})
	id := EntryID("src", "m")

	for i := 0; i < HistoryLimit+5; i++ {
		p.ApplyProbe(id, Outcome{At: now.Add(time.Duration(i) * time.Second), Level: "L2", Verdict: VerdictPass})
	}
	e := stateOf(t, p, id)
	if len(e.Health.History) != HistoryLimit {
		t.Fatalf("history length = %d, want %d", len(e.Health.History), HistoryLimit)
	}
	if e.Health.Probes != HistoryLimit+5 {
		t.Errorf("total probes = %d, want %d (counter keeps counting)", e.Health.Probes, HistoryLimit+5)
	}
	// Newest first.
	if !e.Health.History[0].At.After(e.Health.History[1].At) {
		t.Error("history is not newest-first")
	}
}

// TestProbeQueuePriority covers FR-3.2b ordering.
func TestProbeQueuePriority(t *testing.T) {
	now := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)

	// rank 0: discovered, never probed
	never := Entry{ModelID: "never-probed", Created: 100, State: StateCandidate}
	// rank 1: verified before, last probe failed, retry is due
	broken := Entry{ModelID: "broken", Created: 200, State: StateDegraded}
	broken.Health = Health{Probes: 3, LastVerdict: VerdictFail, NextProbeAt: now.Add(-time.Minute)}
	// rank 2: healthy but its routine recheck is due
	tired := Entry{ModelID: "tired", Created: 300, State: StateAvailable}
	tired.Health = Health{Probes: 2, LastVerdict: VerdictPass, NextProbeAt: now.Add(-time.Minute)}
	// rank 3: healthy and not yet due
	fresh := Entry{ModelID: "fresh", Created: 400, State: StateAvailable}
	fresh.Health = Health{Probes: 2, LastVerdict: VerdictPass, NextProbeAt: now.Add(time.Hour)}

	p, _ := healthPool(t, never, broken, tired, fresh)

	queue := p.ProbeQueue(ProbeQueueOptions{Now: now})
	got := make([]string, len(queue))
	for i, e := range queue {
		got[i] = e.ModelID
	}
	want := []string{"never-probed", "broken", "tired"}
	if len(got) != len(want) {
		t.Fatalf("queue = %v, want %v (fresh is not due)", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("queue = %v, want %v", got, want)
		}
	}

	// Force includes the not-yet-due entry.
	if queue := p.ProbeQueue(ProbeQueueOptions{Now: now, Force: true}); len(queue) != 4 {
		t.Fatalf("forced queue length = %d, want 4", len(queue))
	}
	// Limit is applied after ordering.
	if queue := p.ProbeQueue(ProbeQueueOptions{Now: now, Limit: 1}); len(queue) != 1 || queue[0].ModelID != "never-probed" {
		t.Fatalf("limited queue = %+v, want just never-probed", queue)
	}
	// Source filter.
	if queue := p.ProbeQueue(ProbeQueueOptions{Now: now, SourceID: "other"}); len(queue) != 0 {
		t.Fatalf("source filter leaked %d entries", len(queue))
	}
	// Entry filter: a manual probe of one row must not drag the whole source in.
	if queue := p.ProbeQueue(ProbeQueueOptions{Now: now, Force: true, EntryID: EntryID("src", "fresh")}); len(queue) != 1 || queue[0].ModelID != "fresh" {
		t.Fatalf("entry filter = %+v, want just fresh", queue)
	}
}

// TestSnapshotRestorePreservesHealth is the persistence contract behind F5.
func TestSnapshotRestorePreservesHealth(t *testing.T) {
	p, now := healthPool(t, Entry{ModelID: "m", State: StateCandidate})
	id := EntryID("src", "m")
	p.ApplyProbe(id, Outcome{At: now, Level: "L2", Verdict: VerdictPass, LatencyMS: 77})
	p.ApplyProbe(id, Outcome{At: now, Level: "L2", Verdict: VerdictFail, Error: "500"})

	snap := p.Snapshot()
	if snap.SchemaVersion != 1 || len(snap.Entries) != 1 {
		t.Fatalf("snapshot = %+v", snap)
	}

	restored := New()
	restored.Restore(snap.Entries)
	got, ok := restored.Get(id)
	if !ok {
		t.Fatal("entry lost across snapshot/restore")
	}
	if got.State != StateDegraded {
		t.Errorf("state = %q, want degraded", got.State)
	}
	if got.Health.Probes != 2 || got.Health.ConsecutiveFailures != 1 {
		t.Errorf("health not preserved: %+v", got.Health)
	}
	if len(got.Health.History) != 2 {
		t.Fatalf("history not preserved: %d records", len(got.Health.History))
	}
	// The first probe's latency must survive the later failure.
	if got.Health.History[1].LatencyMS != 77 {
		t.Errorf("history latency = %d, want 77", got.Health.History[1].LatencyMS)
	}
	if got.Health.History[0].Verdict != VerdictFail {
		t.Errorf("newest history record = %q, want fail", got.Health.History[0].Verdict)
	}
}

// TestDisabledSourceLeavesRouting covers FR-1.5.
func TestDisabledSourceLeavesRouting(t *testing.T) {
	p, now := healthPool(t, Entry{ModelID: "m", State: StateAvailable})
	id := EntryID("src", "m")

	if got := len(p.Candidates(SelectOptions{})); got != 1 {
		t.Fatalf("candidates = %d, want 1", got)
	}

	e := stateOf(t, p, id)
	e.Source.Disabled = true
	p.upsertLocked(e, now)

	if got := len(p.Candidates(SelectOptions{})); got != 0 {
		t.Fatalf("disabled source still routes (%d candidates)", got)
	}
	if got := p.ProbeQueue(ProbeQueueOptions{Now: now, Force: true}); len(got) != 0 {
		t.Fatalf("disabled source is still probed (%d entries)", len(got))
	}
}
