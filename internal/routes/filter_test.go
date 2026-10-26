package routes

import (
	"fmt"
	"testing"
	"time"
)

// TestEmptyKeyIDsMatchNothing is the load-bearing distinction in TraceFilter: a nil
// KeyIDs means "no restriction" and a non-nil empty one means "nothing matches".
//
// If these two were treated alike, the admin layer's account-with-no-keys case
// would return the entire request trace of the deployment. The failure would only
// ever appear for an account that has just been created and has not made a
// request yet, which is exactly the account nobody thinks to test.
func TestEmptyKeyIDsMatchNothing(t *testing.T) {
	store := ringWith(t, 3)

	all, err := store.Trace().Query(TraceFilter{Limit: 10})
	if err != nil {
		t.Fatalf("unfiltered: %v", err)
	}
	if len(all.Decisions) != 3 {
		t.Fatalf("unfiltered returned %d, want all 3", len(all.Decisions))
	}

	empty, err := store.Trace().Query(TraceFilter{Limit: 10, KeyIDs: []string{}})
	if err != nil {
		t.Fatalf("empty set: %v", err)
	}
	if len(empty.Decisions) != 0 {
		t.Errorf("an empty key set returned %d records, want 0 — an account with no keys "+
			"must not see the deployment's traffic", len(empty.Decisions))
	}
}

// TestNilKeyIDsIsNotAnEmptySet states the other half: an omitted filter must stay
// unrestricted even though it also has length zero.
func TestNilKeyIDsIsNotAnEmptySet(t *testing.T) {
	store := ringWith(t, 3)
	f := TraceFilter{Limit: 10}
	if !f.Unrestricted() {
		t.Error("a filter with no criteria should report itself unrestricted")
	}
	got, err := store.Trace().Query(f)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(got.Decisions) != 3 {
		t.Errorf("an omitted key set returned %d records, want 3", len(got.Decisions))
	}
}

// TestKeyIDsMatchAnyOfTheSet: "my account's requests" is the union over its keys,
// not a single one.
func TestKeyIDsMatchAnyOfTheSet(t *testing.T) {
	store := ringWith(t, 3) // key_0, key_1, key_2

	got, err := store.Trace().Query(TraceFilter{Limit: 10, KeyIDs: []string{"key_0", "key_2"}})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(got.Decisions) != 2 {
		t.Fatalf("got %d records, want the 2 belonging to the set", len(got.Decisions))
	}
	for _, d := range got.Decisions {
		if d.KeyID == "key_1" {
			t.Error("a record outside the set came back")
		}
	}
}

// TestKeyIDAndKeyIDsBothApply: the two are independent restrictions, so combining
// them is an intersection. That is what lets the admin layer keep the caller's own
// ?key= parameter instead of discarding it — asking for someone else's key then
// narrows to nothing, which is the right answer without a special case.
func TestKeyIDAndKeyIDsBothApply(t *testing.T) {
	store := ringWith(t, 3)

	inside, err := store.Trace().Query(TraceFilter{
		Limit: 10, KeyID: "key_1", KeyIDs: []string{"key_0", "key_1"},
	})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(inside.Decisions) != 1 || inside.Decisions[0].KeyID != "key_1" {
		t.Errorf("intersection inside the set = %+v, want just key_1", inside.Decisions)
	}

	outside, err := store.Trace().Query(TraceFilter{
		Limit: 10, KeyID: "key_2", KeyIDs: []string{"key_0", "key_1"},
	})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(outside.Decisions) != 0 {
		t.Errorf("intersection outside the set = %+v, want nothing", outside.Decisions)
	}
}

// TestRingAndTraceAgree is the property that keeps the two code paths honest: the
// live ring and the persisted trace must answer the same filter identically.
// Otherwise the console shows a request in one view and not the other, and the
// operator has no way to tell which is the bug.
func TestRingAndTraceAgree(t *testing.T) {
	store := ringWith(t, 6)

	cases := []TraceFilter{
		{Limit: 10},
		{Limit: 10, KeyIDs: []string{"key_1"}},
		{Limit: 10, KeyIDs: []string{"key_1", "key_3"}},
		{Limit: 10, KeyIDs: []string{}},
		{Limit: 10, KeyID: "key_2", KeyIDs: []string{"key_1", "key_2"}},
		{Limit: 10, Status: 200},
	}
	for i, f := range cases {
		live := store.RecentWhere(f.Limit, f.Matches)
		onDisk, err := store.Trace().Query(f)
		if err != nil {
			t.Fatalf("case %d: %v", i, err)
		}
		if len(live) != len(onDisk.Decisions) {
			t.Errorf("case %d: ring returned %d, trace returned %d",
				i, len(live), len(onDisk.Decisions))
			continue
		}
		for j := range live {
			if live[j].ID != onDisk.Decisions[j].ID {
				t.Errorf("case %d: position %d is %q in the ring and %q on disk",
					i, j, live[j].ID, onDisk.Decisions[j].ID)
			}
		}
	}
}

// TestRecentWhereAppliesTheLimitAfterFiltering is the reason RecentWhere exists
// rather than filtering Recent's output. With a limit of 2 over a ring of mostly
// foreign records, the caller must receive a full page of its own.
func TestRecentWhereAppliesTheLimitAfterFiltering(t *testing.T) {
	store := ringWith(t, 9) // key_0 .. key_8
	keep := TraceFilter{KeyIDs: []string{"key_0", "key_1"}}.Matches

	got := store.RecentWhere(2, keep)
	if len(got) != 2 {
		t.Fatalf("got %d records, want a full page of 2 — the limit must apply to "+
			"matching records, not to the whole ring", len(got))
	}
	for _, d := range got {
		if d.KeyID != "key_0" && d.KeyID != "key_1" {
			t.Errorf("a foreign record came back: %s", d.KeyID)
		}
	}
}

// ringWith builds a Log holding n decisions, one per key_0..key_(n-1), with a
// durable trace attached and flushed.
//
// The trace is attached before recording so that both stores hold the same records:
// comparing the ring against an empty trace would prove nothing.
func ringWith(t *testing.T, n int) *Log {
	t.Helper()
	trace, err := OpenTrace(TraceOptions{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("open trace: %v", err)
	}
	t.Cleanup(func() { _ = trace.Close() })
	l := New(50)
	l.AttachTrace(trace)
	base := time.Now().Add(-time.Duration(n) * time.Minute)
	for i := 0; i < n; i++ {
		l.Record(Decision{
			ID: fmt.Sprintf("req_%d", i), At: base.Add(time.Duration(i) * time.Minute),
			Protocol: "openai", RequestedModel: "auto", Chosen: "vendor/model:free",
			Source: "openrouter", KeyID: fmt.Sprintf("key_%d", i),
			Status: 200, LatencyMS: 100,
		})
	}
	// The trace buffers; a query has to see what the ring holds for the comparison
	// to mean anything.
	if err := trace.Flush(); err != nil {
		t.Fatalf("flush trace: %v", err)
	}
	return l
}
