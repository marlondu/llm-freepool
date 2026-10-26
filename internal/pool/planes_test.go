package pool

import (
	"encoding/json"
	"testing"
	"time"
)

// coldProjection returns the entry as the cold plane would persist it: the same
// struct with the hot fields (Stats, Breaker) removed.
//
// It is duplicated here rather than imported from internal/state because that
// package depends on this one, and the point of these tests is to pin the
// invariant from the domain side: which mutations may move a field that the cold
// plane does not carry.
func coldProjection(t *testing.T, e Entry) string {
	t.Helper()
	c := e
	c.Stats = Stats{}
	c.Breaker = Breaker{}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(raw)
}

func outcomePool(t *testing.T) (*Pool, string, time.Time) {
	t.Helper()
	p := New()
	now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	id := EntryID("src", "m")
	p.Upsert(Entry{
		ID: id, Source: Source{ID: "src"}, ModelID: "m",
		State: StateAvailable, IsFree: true, Created: 1000,
	})
	return p, id, now
}

func currentEntry(t *testing.T, p *Pool, id string) Entry {
	t.Helper()
	for _, e := range p.All() {
		if e.ID == id {
			return e
		}
	}
	t.Fatalf("entry %s vanished", id)
	return Entry{}
}

// TestRecordOutcomeLeavesTheColdPlaneUntouched is the load-bearing invariant of
// the two-plane split (FR-13.2).
//
// Persisting splits an entry into a cold plane (identity, capabilities, health,
// state) and a hot plane (request statistics and breaker). The persister decides
// which plane to write by comparing MetaRevision, and it only skips the cold
// write when the request path is the only thing that moved. If RecordOutcome
// ever started changing a cold field, that skip would persist stale routing data
// with no error anywhere — so the test compares the serialized cold projection
// before and after, which is stronger than comparing a counter.
func TestRecordOutcomeLeavesTheColdPlaneUntouched(t *testing.T) {
	p, id, now := outcomePool(t)
	before := coldProjection(t, currentEntry(t, p, id))
	metaBefore := p.MetaRevision()

	// A success, a failure, a rate limit and a client error: the four shapes a
	// request outcome takes, and between them they cover every branch.
	for _, o := range []OutcomeRecord{
		{Success: true, LatencyMS: 100, TTFTMS: 40},
		{LatencyMS: 20, Err: "boom"},
		{RateLimited: true, LatencyMS: 5},
		{ClientError: true, LatencyMS: 8},
	} {
		o.At = now
		if _, ok := p.RecordOutcome(id, o); !ok {
			t.Fatalf("RecordOutcome(%+v) was rejected", o)
		}
		if got := coldProjection(t, currentEntry(t, p, id)); got != before {
			t.Fatalf("a request changed a cold-plane field:\n before %s\n after  %s", before, got)
		}
	}

	if p.MetaRevision() != metaBefore {
		t.Fatalf("MetaRevision moved on the request path: %d -> %d; the cold plane would be rewritten on every tick",
			metaBefore, p.MetaRevision())
	}
}

// TestRecordOutcomeStillMovesRevision guards the other half: the statistics must
// still count as a change, or persistState would skip the hot plane too.
func TestRecordOutcomeStillMovesRevision(t *testing.T) {
	p, id, now := outcomePool(t)
	before := p.Revision()
	beforeCalls := currentEntry(t, p, id).Stats.Calls

	o := OutcomeRecord{Success: true, LatencyMS: 100}
	o.At = now
	if _, ok := p.RecordOutcome(id, o); !ok {
		t.Fatal("RecordOutcome was rejected")
	}
	if p.Revision() == before {
		t.Error("Revision did not move; a statistics-only change would never be persisted")
	}
	if got := currentEntry(t, p, id).Stats.Calls; got != beforeCalls+1 {
		t.Errorf("calls = %d, want %d", got, beforeCalls+1)
	}
}

// TestMetadataMutationsMoveMetaRevision is the counterpart: everything that is
// not a request outcome must move MetaRevision, because those changes live in
// the cold plane. A new mutator that forgets to bump the counter would leave the
// cold plane stale with no error — so each mutator is listed explicitly here.
func TestMetadataMutationsMoveMetaRevision(t *testing.T) {
	now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	id := EntryID("src", "m")

	cases := []struct {
		name   string
		setup  func(*Pool)
		assert func(*testing.T, *Pool)
	}{
		{
			name:  "discovery upserts a new model",
			setup: func(p *Pool) { p.Upsert(Entry{ID: EntryID("src", "new"), ModelID: "new", State: StateCandidate}) },
		},
		{
			name:   "a probe records a verdict",
			setup:  func(p *Pool) { p.ApplyProbe(id, Outcome{At: now, Level: "L1", Verdict: VerdictPass, LatencyMS: 10}) },
			assert: func(t *testing.T, p *Pool) {},
		},
		{
			name:  "a state transition",
			setup: func(p *Pool) { p.SetState(id, StateQuarantined, "failing") },
		},
		{
			name:  "an operator note",
			setup: func(p *Pool) { p.SetManual(id, func(m *Manual) { m.Pinned = true }) },
		},
		{
			name:  "an operator closes a breaker",
			setup: func(p *Pool) { p.CloseBreaker(id) },
		},
		{
			name:  "a source is disabled",
			setup: func(p *Pool) { p.SetSourceEnabled("src", false) },
		},
		{
			name:  "an entry is deleted",
			setup: func(p *Pool) { p.Delete(id) },
		},
		{
			name:  "a source is removed",
			setup: func(p *Pool) { p.RemoveSource("src") },
		},
		{
			name:  "state is restored from disk",
			setup: func(p *Pool) { p.Restore([]Entry{{ID: id, ModelID: "m", State: StateAvailable}}) },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, _, _ := outcomePool(t)
			before := p.MetaRevision()
			tc.setup(p)
			if p.MetaRevision() == before {
				t.Fatalf("MetaRevision did not move (%d): this change lives in the cold plane and would be lost", before)
			}
			if tc.assert != nil {
				tc.assert(t, p)
			}
		})
	}
}

// TestMetaRevisionAndRevisionAreNotRedundant documents the two counters' roles:
// MetaRevision only ever moves with Revision, never on its own.
func TestMetaRevisionAndRevisionAreNotRedundant(t *testing.T) {
	p, id, now := outcomePool(t)
	meta, all := p.MetaRevision(), p.Revision()

	o := OutcomeRecord{Success: true, LatencyMS: 1}
	o.At = now
	p.RecordOutcome(id, o)

	if p.MetaRevision() != meta {
		t.Error("MetaRevision moved for a statistics-only change")
	}
	if p.Revision() == all {
		t.Error("Revision did not move for a real change")
	}
}
