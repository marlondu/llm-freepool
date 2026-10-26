package pool

import (
	"fmt"
	"strings"
	"testing"
)

// listEntry builds an entry with the measurements the sort keys read, so the
// ordering assertions are about the query layer and not about the state machine.
func listEntry(modelID string, created int64, state State, calls, success int64, latencies ...int32) Entry {
	e := mk(modelID, created, true, state)
	e.Stats.Calls = calls
	e.Stats.Success = success
	for _, l := range latencies {
		e.Stats.record(OutcomeRecord{Success: true, LatencyMS: int64(l)})
	}
	// Record() also incremented Calls, so undo it: the fixture states the counts
	// itself and mixing the two would make the sort keys depend on test order.
	e.Stats.Calls = calls
	e.Stats.Success = success
	return e
}

func listPool(t *testing.T) *Pool {
	t.Helper()
	p := New()
	// Deliberately shuffled insertion order: a query that relies on the map's
	// iteration order or on insertion order will fail, which is the point.
	p.Upsert(listEntry("delta", 4000, StateDegraded, 100, 90, 40))
	p.Upsert(listEntry("alpha", 1000, StateAvailable, 100, 50, 10))
	p.Upsert(listEntry("charlie", 3000, StateAvailable, 0, 0))
	p.Upsert(listEntry("bravo", 2000, StateQuarantined, 10, 10, 500))
	p.Upsert(listEntry("echo", 5000, StateDegraded, 0, 0))
	return p
}

// TestListDefaultMatchesAllOrdering pins the default to what All() used to
// return. The console calls the endpoint without a limit and renders every row,
// so the zero value of ListOptions must stay "everything, state then id" — a
// default page size introduced here would silently hide models from it.
func TestListDefaultMatchesAllOrdering(t *testing.T) {
	p := listPool(t)
	got := p.List(ListOptions{})

	if got.Total != 5 {
		t.Fatalf("Total = %d, want 5", got.Total)
	}
	if len(got.Entries) != 5 {
		t.Fatalf("returned %d entries, want all 5 without a limit", len(got.Entries))
	}
	// State names order lexicographically, so the default groups them as
	// available, degraded, quarantined.
	want := []string{"alpha", "charlie", "delta", "echo", "bravo"}
	if strings.Join(ids(got.Entries), ",") != strings.Join(want, ",") {
		t.Fatalf("order = %v, want %v", ids(got.Entries), want)
	}
	// All() must agree, since it is now a wrapper over List.
	if strings.Join(ids(p.All()), ",") != strings.Join(want, ",") {
		t.Errorf("All() diverged from List(): %v", ids(p.All()))
	}
}

// TestListPagingCoversEveryRowExactlyOnce is the paging contract: walking with
// offset/limit must yield the whole ordered list with no gap and no repeat.
// A partial order (equal sort keys left to chance) would break this.
func TestListPagingCoversEveryRowExactlyOnce(t *testing.T) {
	p := listPool(t)
	all := ids(p.List(ListOptions{}).Entries)

	var walked []string
	for offset := 0; ; offset += 2 {
		page := p.List(ListOptions{Limit: 2, Offset: offset})
		if len(page.Entries) == 0 {
			break
		}
		if page.Total != 5 {
			t.Fatalf("page at offset %d reports Total=%d, want 5", offset, page.Total)
		}
		walked = append(walked, ids(page.Entries)...)
	}
	if strings.Join(walked, ",") != strings.Join(all, ",") {
		t.Fatalf("paged walk = %v, want the full order %v", walked, all)
	}
}

// TestListFiltersCombine covers the filter set, including that they AND together
// rather than each matching independently.
func TestListFiltersCombine(t *testing.T) {
	p := listPool(t)
	p.Upsert(func() Entry {
		e := mk("paid-gamma", 1500, false, StateAvailable)
		e.Source = Source{ID: "other"}
		return e
	}())

	cases := []struct {
		name string
		opts ListOptions
		want []string
	}{
		{"state", ListOptions{State: StateDegraded}, []string{"delta", "echo"}},
		{"source", ListOptions{SourceID: "other"}, []string{"paid-gamma"}},
		{"free only drops the priced one", ListOptions{FreeOnly: true}, []string{"alpha", "charlie", "delta", "echo", "bravo"}},
		// Still in the default (state) order: charlie is available, bravo quarantined.
		{"contains matches a fragment", ListOptions{Contains: "r"}, []string{"charlie", "bravo"}},
		{"contains is case-insensitive", ListOptions{Contains: "ALPH"}, []string{"alpha"}},
		// The two conditions must intersect, not union: "a" matches three
		// available entries, but only one of them is degraded.
		{"state and contains together", ListOptions{State: StateDegraded, Contains: "ech"}, []string{"echo"}},
		{"no match", ListOptions{Contains: "zzz"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := p.List(tc.opts)
			if strings.Join(ids(got.Entries), ",") != strings.Join(tc.want, ",") {
				t.Fatalf("got %v, want %v", ids(got.Entries), tc.want)
			}
			if got.Total != len(tc.want) {
				t.Errorf("Total = %d, want %d", got.Total, len(tc.want))
			}
		})
	}
}

// TestListSortKeys covers every advertised sort key in both directions.
func TestListSortKeys(t *testing.T) {
	p := listPool(t)
	cases := []struct {
		sort     string
		desc     bool
		wantHead string
	}{
		{SortCreated, false, "alpha"},
		{SortCreated, true, "echo"},
		{SortCalls, true, "alpha"},    // 100 calls, best
		{SortCalls, false, "charlie"}, // 0 calls first
		{SortSuccess, true, "bravo"},  // 100% success
		{SortSuccess, false, "alpha"}, // worst measured rate; never-called goes last
		{SortLatency, false, "alpha"}, // 10ms
		{SortLatency, true, "bravo"},  // 500ms
		{SortModel, false, "alpha"},
		{SortModel, true, "echo"},
		{SortState, false, "alpha"},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%s/desc=%v", tc.sort, tc.desc), func(t *testing.T) {
			got := p.List(ListOptions{Sort: tc.sort, Desc: tc.desc})
			if len(got.Entries) == 0 {
				t.Fatal("empty result")
			}
			if got.Entries[0].ModelID != tc.wantHead {
				t.Fatalf("head = %q, want %q (full order %v)", got.Entries[0].ModelID, tc.wantHead, ids(got.Entries))
			}
			if got.Total != 5 {
				t.Errorf("Total = %d, want 5", got.Total)
			}
		})
	}
}

// TestListNeverCalledSortsLastInBothDirections is the rule that keeps an
// unmeasured model from looking like the best one: sorting by success rate or
// latency must not present a model with no data as a 100% / 0ms winner.
//
// A sentinel alone is not enough in either direction. A negative sentinel
// (success = -1) sorts first ascending; a zero sentinel (latency = 0) sorts
// first ascending too, and sorts last descending — but under descending *success*
// the negative sentinel would sort first as well. Handling only one branch leaves
// the console showing an unprobed model at the top of its "best" list, which is
// the one thing this ordering is for.
func TestListNeverCalledSortsLastInBothDirections(t *testing.T) {
	measured := map[string]bool{"alpha": true, "bravo": true, "delta": true}
	p := listPool(t)

	for _, key := range []string{SortSuccess, SortLatency} {
		for _, desc := range []bool{false, true} {
			got := ids(p.List(ListOptions{Sort: key, Desc: desc}).Entries)
			seenMeasured := 0
			for i, id := range got {
				if measured[id] {
					seenMeasured++
					continue
				}
				if seenMeasured != 3 {
					t.Fatalf("sort=%s desc=%v put unmeasured %q at position %d, before measured entries: %v",
						key, desc, id, i, got)
				}
			}
		}
	}

	// The measured entries are still ordered by value within their group.
	for _, tc := range []struct {
		key  string
		desc bool
		want string
	}{
		{SortSuccess, false, "alpha,delta,bravo"}, // 50%, 90%, 100%
		{SortSuccess, true, "bravo,delta,alpha"},
		{SortLatency, false, "alpha,delta,bravo"}, // 10ms, 40ms, 500ms
		{SortLatency, true, "bravo,delta,alpha"},
	} {
		got := ids(p.List(ListOptions{Sort: tc.key, Desc: tc.desc}).Entries)
		head := strings.Join(got[:3], ",")
		if head != tc.want {
			t.Errorf("sort=%s desc=%v measured group = %s, want %s", tc.key, tc.desc, head, tc.want)
		}
	}
}

// TestListOrderIsStableAcrossRepeatedCalls is the acceptance criterion "same
// parameters twice give the same result": the ID tie-break makes the order a
// total order, so a console that re-paginates cannot see rows swap places.
func TestListOrderIsStableAcrossRepeatedCalls(t *testing.T) {
	p := listPool(t)
	// Equal sort keys are the interesting case: bravo and alpha both have
	// records, and every pair of never-called entries ties on calls.
	var first string
	for i := 0; i < 20; i++ {
		page := p.List(ListOptions{Sort: SortCalls, Desc: true, Limit: 3, Offset: 2})
		got := strings.Join(ids(page.Entries), ",")
		if i == 0 {
			first = got
			continue
		}
		if got != first {
			t.Fatalf("call %d returned %q, first call returned %q", i, got, first)
		}
	}
	// And the tie-break really is the ID: the never-called entries come out in
	// ascending ID order, not map order.
	// Calls desc: alpha and delta both 100 (ID breaks the tie), bravo 10, then
	// the two never-called entries in ascending ID order.
	tie := ids(p.List(ListOptions{Sort: SortCalls, Desc: true}).Entries)
	want := "alpha,delta,bravo,charlie,echo"
	if strings.Join(tie, ",") != want {
		t.Fatalf("tie-break order = %v, want %s", tie, want)
	}
}

// TestListOffsetAndLimitEdges covers the boundary inputs a console can produce.
func TestListOffsetAndLimitEdges(t *testing.T) {
	p := listPool(t)
	cases := []struct {
		name      string
		opts      ListOptions
		wantCount int
		wantTotal int
	}{
		{"offset beyond the end", ListOptions{Offset: 99}, 0, 5},
		{"offset exactly at the end", ListOptions{Offset: 5}, 0, 5},
		{"last page holds the remainder", ListOptions{Offset: 4, Limit: 10}, 1, 5},
		{"limit larger than total", ListOptions{Limit: 1000}, 5, 5},
		{"negative offset is clamped, not a panic", ListOptions{Offset: -3, Limit: 2}, 2, 5},
		{"negative limit means no limit, as before", ListOptions{Limit: -1}, 5, 5},
		{"limit zero means no limit, as before", ListOptions{}, 5, 5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := p.List(tc.opts)
			if len(got.Entries) != tc.wantCount {
				t.Errorf("returned %d rows, want %d", len(got.Entries), tc.wantCount)
			}
			if got.Total != tc.wantTotal {
				t.Errorf("Total = %d, want %d", got.Total, tc.wantTotal)
			}
			// An empty page must still be a non-nil slice, so the console's
			// length check and the JSON array shape do not surprise anyone.
			if got.Entries == nil {
				t.Error("Entries is nil; an empty page should marshal as []")
			}
		})
	}
}

// TestListUnknownSortFallsBack guards an older console against a newer gateway:
// an unrecognised sort value must not error or produce a shuffled list.
func TestListUnknownSortFallsBack(t *testing.T) {
	p := listPool(t)
	got := ids(p.List(ListOptions{Sort: "colour"}).Entries)
	want := ids(p.List(ListOptions{Sort: SortState}).Entries)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("unknown sort = %v, want the default order %v", got, want)
	}
}

// TestListReturnsCopiesNotLivePointers matters because a page is handed to an
// HTTP handler and rendered after the lock is released: if Entry carried a
// slice or map header, the caller must still get the pool's own value, and must
// not be able to mutate the pool through it.
func TestListReturnsCopiesNotLivePointers(t *testing.T) {
	p := listPool(t)
	page := p.List(ListOptions{Sort: SortModel})
	if len(page.Entries) == 0 {
		t.Fatal("empty result")
	}
	before := page.Entries[0].ModelID
	page.Entries[0].ModelID = "tampered"
	page.Entries[0].Stats.Calls = -1

	again := p.List(ListOptions{Sort: SortModel})
	if again.Entries[0].ModelID != before {
		t.Errorf("mutating the returned entry changed the pool: %q", again.Entries[0].ModelID)
	}
	if again.Entries[0].Stats.Calls == -1 {
		t.Error("mutating the returned stats changed the pool")
	}
}

// benchmarkPool builds a pool of the given size with varied states, free flags
// and measurements, so the sort keys are not all equal — a benchmark on uniform
// data would let the sort quit early and flatter the result.
func benchmarkPool(size int) *Pool {
	p := New()
	for i := 0; i < size; i++ {
		state := StateAvailable
		switch i % 3 {
		case 0:
			state = StateDegraded
		case 1:
			state = StateCandidate
		}
		e := listEntry(fmt.Sprintf("model-%04d", i), int64(1000+i), state, int64(i%50), int64(i%40))
		if i%7 == 0 {
			e.IsFree = false
		}
		p.Upsert(e)
	}
	return p
}

// BenchmarkListPage measures what a 50-row page costs as the pool grows. The
// point of pushing the query into the pool is that the *response* stays 50 rows
// regardless of pool size; what remains is one filter scan and one sort of
// pointers. The scaling is linear in the pool, not flat — claiming otherwise
// would be false, since filtering 2000 entries cannot cost what filtering 100
// does without an index.
func BenchmarkListPage(b *testing.B) {
	for _, size := range []int{100, 500, 2000} {
		b.Run(fmt.Sprintf("pool=%d/page=50", size), func(b *testing.B) {
			p := benchmarkPool(size)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				page := p.List(ListOptions{Sort: SortSuccess, Desc: true, Limit: 50, Offset: (i % 3) * 50})
				if len(page.Entries) > 50 {
					b.Fatalf("returned %d rows, want at most 50", len(page.Entries))
				}
				if page.Total == 0 {
					b.Fatal("Total is zero")
				}
			}
		})
	}
}

// BenchmarkListPageOldStyle reproduces the handler code T4 replaced, so the
// improvement is a measured number rather than an assertion. The old path copied
// every entry out of the pool, sorted the copies, copied the matches into a second
// slice and only then truncated to the page.
func BenchmarkListPageOldStyle(b *testing.B) {
	for _, size := range []int{100, 500, 2000} {
		b.Run(fmt.Sprintf("pool=%d/page=50", size), func(b *testing.B) {
			p := benchmarkPool(size)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				entries := p.All()
				kept := make([]Entry, 0, len(entries))
				for _, e := range entries {
					kept = append(kept, e)
				}
				if len(kept) > 50 {
					kept = kept[:50]
				}
				_ = kept
			}
		})
	}
}
