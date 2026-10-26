// Package probe verifies that pooled models actually work, under a strict
// request budget (FR-3).
//
// The budget matters more than it looks: relay free tiers are account-wide and
// tiny (OpenRouter's free tier allows 50 requests per day), so probing every
// discovered model with a real chat request would consume the allowance that
// serving traffic needs (FR-3.2).
package probe

import (
	"sync"
	"time"
)

// Budget tracks how many quota-consuming probes each source has spent today.
//
// Counters reset at UTC midnight, matching how relays reset free-tier windows.
type Budget struct {
	mu      sync.Mutex
	sources map[string]*sourceBudget
}

type sourceBudget struct {
	Day    string `json:"day"`
	L2Used int    `json:"l2_used"`
}

// BudgetData is the persistable budget shape.
type BudgetData struct {
	SchemaVersion int                      `json:"schema_version"`
	SavedAt       time.Time                `json:"saved_at"`
	Sources       map[string]*sourceBudget `json:"sources"`
}

// NewBudget returns an empty budget.
func NewBudget() *Budget {
	return &Budget{sources: make(map[string]*sourceBudget)}
}

func utcDay(t time.Time) string { return t.UTC().Format("2006-01-02") }

// entry returns the source's counter for the current UTC day, rolling it over
// when the day changed.
func (b *Budget) entry(sourceID string, now time.Time, reset bool) *sourceBudget {
	day := utcDay(now)
	sb, ok := b.sources[sourceID]
	if !ok || sb.Day != day {
		sb = &sourceBudget{Day: day}
		b.sources[sourceID] = sb
		return sb
	}
	if reset {
		sb.L2Used = 0
	}
	return sb
}

// Used reports how many quota-consuming probes the source has spent today.
func (b *Budget) Used(sourceID string, now time.Time) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	sb, ok := b.sources[sourceID]
	if !ok || sb.Day != utcDay(now) {
		return 0
	}
	return sb.L2Used
}

// Allow reports whether a quota-consuming probe is still permitted.
// A limit of 0 or less means "no budget tracking" (unlimited).
func (b *Budget) Allow(sourceID string, limit int, now time.Time) bool {
	if limit <= 0 {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.entry(sourceID, now, false).L2Used < limit
}

// Consume records one quota-consuming probe, reporting whether it was allowed.
func (b *Budget) Consume(sourceID string, limit int, now time.Time) (allowed bool, used int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	sb := b.entry(sourceID, now, false)
	if limit > 0 && sb.L2Used >= limit {
		return false, sb.L2Used
	}
	sb.L2Used++
	return true, sb.L2Used
}

// Refund returns one reserved slot to the budget.
//
// The prober reserves a slot when it dispatches an entry (so the budget is
// spent in priority order, not in goroutine-scheduling order) and refunds it
// when the entry turned out not to need a paid probe after all.
func (b *Budget) Refund(sourceID string, now time.Time) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	sb := b.entry(sourceID, now, false)
	if sb.L2Used > 0 {
		sb.L2Used--
	}
	return sb.L2Used
}

// Snapshot returns the persistable budget contents.
func (b *Budget) Snapshot() BudgetData {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]*sourceBudget, len(b.sources))
	for k, v := range b.sources {
		cp := *v
		out[k] = &cp
	}
	return BudgetData{SchemaVersion: 1, SavedAt: time.Now().UTC(), Sources: out}
}

// Restore loads persisted counters, replacing whatever is in memory and
// dropping entries from previous days.
func (b *Budget) Restore(data BudgetData) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	day := utcDay(now)
	b.sources = make(map[string]*sourceBudget, len(data.Sources))
	for k, v := range data.Sources {
		if v == nil || v.Day != day {
			continue
		}
		cp := *v
		b.sources[k] = &cp
	}
}
