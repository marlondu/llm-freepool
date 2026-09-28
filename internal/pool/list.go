package pool

import (
	"cmp"
	"slices"
	"strings"
)

// ListOptions selects, orders and pages a slice of the pool (FR-13.6).
//
// The zero value reproduces the historical behaviour: every entry, ordered by
// state then id. That matters because the console calls this endpoint without a
// limit and renders every row — introducing a default page size would silently
// hide models from it.
type ListOptions struct {
	// State, when set, keeps only entries in that state.
	State State
	// SourceID, when set, keeps only entries of that source.
	SourceID string
	// FreeOnly keeps only entries that passed free detection.
	FreeOnly bool
	// Contains, when set, keeps entries whose model id or display name contains
	// it, case-insensitively. The console's search box needs this and it costs
	// one substring test per entry.
	Contains string
	// Sort orders the result: "state" (default), "created", "success", "latency",
	// "calls" or "id". An unknown value falls back to "state" rather than
	// failing: a console built against an older gateway should still work.
	Sort string
	// Desc reverses the primary key.
	Desc bool
	// Limit caps the returned page; 0 returns every match.
	Limit int
	// Offset skips matches before the page.
	Offset int
}

// ListResult is one page of a listing plus the unpaged match count.
type ListResult struct {
	// Entries is the requested page, in the requested order.
	Entries []Entry
	// Total is how many entries matched before Offset and Limit were applied.
	// A console needs it to render "page 2 of 7" and to decide whether paging
	// controls belong on screen at all.
	Total int
}

// sortable pairs an entry with its precomputed sort key.
//
// The key is computed once per entry rather than inside the comparator. That is
// not a micro-optimisation: success rate and the p50 both derive from sample
// arrays, and recomputing them per comparison would turn a sort into thousands
// of redundant sorts.
type sortable struct {
	e   *Entry
	num float64
	str string
}

// List returns the entries matching opts, ordered and paged.
//
// It exists so the query lives with the data instead of in an HTTP handler. The
// handler used to call All(), which copied and sorted every entry, then copied
// the matches again, and only then truncated to the requested limit — so
// answering "give me 50 rows" cost two full copies and a full sort. Here only
// the page is copied, and the sort moves pointers.
func (p *Pool) List(opts ListOptions) ListResult {
	p.mu.RLock()
	defer p.mu.RUnlock()

	// The sort key is resolved once, not per entry: normalising it inside the
	// loop cost two calls and a string switch for every one of 2000 entries.
	key := normaliseSort(opts.Sort)
	needle := strings.ToLower(strings.TrimSpace(opts.Contains))
	matches := make([]sortable, 0, len(p.entries))
	total := 0

	for _, e := range p.entries {
		if !matchesFilters(e, opts, needle) {
			continue
		}
		total++
		matches = append(matches, sortable{e: e, num: numericKey(e, key), str: stringKey(e, key)})
	}

	order := comparator(key, opts.Desc)
	// The ID tie-break is always ascending and always applied, so the order is a
	// total order: the same query twice returns the same rows in the same order,
	// which is what a refreshing console needs and what makes paging usable at
	// all (a partial order would let equal-keyed rows swap between pages).
	//
	// slices.SortFunc rather than sort.Slice: the latter swaps through
	// reflection, which for a 32-byte element costs more than the comparison
	// itself. And the comparison is a single three-way call, not two boolean
	// ones — the previous shape asked "less(a,b)?" and, when the answer was no,
	// "less(b,a)?", doubling the comparator work for every tied or reversed pair.
	slices.SortFunc(matches, func(a, b sortable) int {
		if c := order(a, b); c != 0 {
			return c
		}
		return cmp.Compare(a.e.ID, b.e.ID)
	})

	out := ListResult{Total: total}
	start := opts.Offset
	if start < 0 {
		start = 0
	}
	if start >= total {
		out.Entries = []Entry{}
		return out
	}
	end := total
	if opts.Limit > 0 && start+opts.Limit < total {
		end = start + opts.Limit
	}
	page := matches[start:end]
	out.Entries = make([]Entry, 0, len(page))
	for _, m := range page {
		out.Entries = append(out.Entries, *m.e)
	}
	return out
}

func matchesFilters(e *Entry, opts ListOptions, needle string) bool {
	if opts.State != "" && e.State != opts.State {
		return false
	}
	if opts.SourceID != "" && e.Source.ID != opts.SourceID {
		return false
	}
	if opts.FreeOnly && !e.IsFree {
		return false
	}
	if needle != "" {
		if !strings.Contains(strings.ToLower(e.ModelID), needle) &&
			!strings.Contains(strings.ToLower(e.DisplayName), needle) {
			return false
		}
	}
	return true
}

// Sort keys. Exported so the console and the CLI can offer the same vocabulary
// without inventing their own strings.
const (
	SortState   = "state"
	SortCreated = "created"
	SortSuccess = "success"
	SortLatency = "latency"
	SortCalls   = "calls"
	SortModel   = "id"
	defaultSort = SortState
)

// normaliseSort maps an unrecognised value to the default rather than failing.
func normaliseSort(s string) string {
	switch s {
	case SortState, SortCreated, SortSuccess, SortLatency, SortCalls, SortModel:
		return s
	default:
		return defaultSort
	}
}

// numericKey is the numeric part of a sort key; the key must already be
// normalised by the caller.
func numericKey(e *Entry, sortKey string) float64 {
	switch sortKey {
	case SortCreated:
		return float64(e.Created)
	case SortCalls:
		return float64(e.Stats.Calls)
	case SortLatency:
		// A model with no measurements yields 0, which would read as "fastest".
		// The comparator recognises that case and moves it to the end instead:
		// unseen is not fast, and it is not a 0ms measurement either.
		return float64(e.Stats.LatencyPercentile(0.5))
	case SortSuccess:
		if e.Stats.Calls == 0 {
			return -1 // never called yet: last, whatever the direction
		}
		return float64(e.Stats.Success) / float64(e.Stats.Calls)
	default:
		return 0
	}
}

// stringKey is the string part of a sort key.
func stringKey(e *Entry, sortKey string) string {
	switch sortKey {
	case SortModel:
		return e.ModelID
	default:
		return string(e.State)
	}
}

// comparator returns the primary ordering as a three-way comparison.
//
// Descending applies only to the primary key: the ID tie-break stays ascending,
// so that paging cannot shuffle between pages. The key must already be
// normalised.
func comparator(key string, desc bool) func(a, b sortable) int {
	byString := func(a, b sortable) int { return cmp.Compare(a.str, b.str) }
	byNumber := func(a, b sortable) int {
		if desc {
			return cmp.Compare(b.num, a.num)
		}
		return cmp.Compare(a.num, b.num)
	}
	if key == SortState || key == SortModel {
		if desc {
			return func(a, b sortable) int { return -byString(a, b) }
		}
		return byString
	}
	// A never-measured model must not look like the best one, and the fix has to
	// cover both directions. Under descending, a sentinel of 0 (latency) or -1
	// (success) would put the model with no data at the very top of the "best
	// first" list a console shows; under ascending, a 0 latency would put it
	// first as "fastest". So an unmeasured entry always goes last, and only
	// measured entries are compared by value.
	return func(a, b sortable) int {
		am, bm := unseen(a, key), unseen(b, key)
		if am != bm {
			if am {
				return 1 // seen before unseen
			}
			return -1
		}
		return byNumber(a, b)
	}
}

// unseen reports whether an entry has no measurement for the given key.
func unseen(s sortable, key string) bool {
	switch key {
	case SortSuccess:
		return s.num < 0
	case SortLatency:
		return s.num == 0 && s.e.Stats.Calls == 0
	default:
		return false
	}
}
