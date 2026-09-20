// Package pool holds the model pool: one entry per (source, model) pair, each
// with a lifecycle state and the metadata routing needs (FR-4).
package pool

import (
	"sort"
	"strings"
	"sync"
	"time"
)

// State is a pool entry's lifecycle state (FR-3.4 / FR-4.2).
type State string

const (
	// StateCandidate is discovered but not yet verified as usable.
	StateCandidate State = "candidate"
	// StateAvailable has passed probing and may be routed to.
	StateAvailable State = "available"
	// StateDegraded is usable but recently hit rate limits.
	StateDegraded State = "degraded"
	// StateQuarantined failed repeatedly and is being backed off.
	StateQuarantined State = "quarantined"
	// StateDisabled was disabled by an operator.
	StateDisabled State = "disabled"
)

// Routable reports whether a state may be handed to the router at all.
func (s State) Routable() bool {
	switch s {
	case StateAvailable, StateDegraded:
		return true
	default:
		return false
	}
}

// Entry is one (source, model) pair in the pool.
type Entry struct {
	ID     string // "<source_id>::<model_id>"
	Source Source

	ModelID       string
	DisplayName   string
	Canonical     string
	IsFree        bool
	FreeEvidence  string
	ContextLength int
	Created       int64 // upstream creation time; drives "newest first"
	Tools         bool
	Vision        bool

	State       State
	StateReason string

	// Manual holds operator overrides (FR-4.3).
	Manual Manual

	FirstSeen time.Time
	UpdatedAt time.Time
}

// Manual holds operator overrides.
type Manual struct {
	Pinned   bool    `json:"pinned"`
	Locked   bool    `json:"locked"`
	Disabled bool    `json:"disabled"`
	Weight   float64 `json:"weight"`
	Note     string  `json:"note"`
}

// Source identifies the upstream a model came from.
type Source struct {
	ID      string
	Name    string
	BaseURL string
}

// Age returns how old the upstream model is at t; zero Created means unknown.
func (e Entry) Age(t time.Time) time.Duration {
	if e.Created == 0 {
		return 0
	}
	return t.Sub(time.Unix(e.Created, 0))
}

// Pool is a concurrency-safe set of entries.
type Pool struct {
	mu      sync.RWMutex
	entries map[string]*Entry
}

// New returns an empty pool.
func New() *Pool {
	return &Pool{entries: make(map[string]*Entry)}
}

// Upsert inserts or updates an entry, preserving operator overrides and any
// already-established state so a catalog refresh cannot silently reset health.
func (p *Pool) Upsert(e Entry) (inserted bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	existing, ok := p.entries[e.ID]
	if !ok {
		if e.State == "" {
			e.State = StateCandidate
		}
		if e.FirstSeen.IsZero() {
			e.FirstSeen = now
		}
		e.UpdatedAt = now
		p.entries[e.ID] = &e
		return true
	}

	existing.DisplayName = e.DisplayName
	existing.Canonical = e.Canonical
	existing.IsFree = e.IsFree
	existing.FreeEvidence = e.FreeEvidence
	existing.ContextLength = e.ContextLength
	existing.Created = e.Created
	existing.Tools = e.Tools
	existing.Vision = e.Vision
	existing.Source = e.Source
	existing.UpdatedAt = now
	return false
}

// Get returns a copy of one entry.
func (p *Pool) Get(id string) (Entry, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.entries[id]
	if !ok {
		return Entry{}, false
	}
	return *e, true
}

// SetState transitions an entry's state (FR-3.4).
func (p *Pool) SetState(id string, state State, reason string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.entries[id]
	if !ok {
		return false
	}
	e.State = state
	e.StateReason = reason
	e.UpdatedAt = time.Now()
	return true
}

// Len returns the number of entries.
func (p *Pool) Len() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.entries)
}

// CountByState summarizes pool composition for the dashboard (FR-9.1).
func (p *Pool) CountByState() map[State]int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make(map[State]int, 5)
	for _, e := range p.entries {
		out[e.State]++
	}
	return out
}

// All returns a snapshot of every entry.
func (p *Pool) All() []Entry {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]Entry, 0, len(p.entries))
	for _, e := range p.entries {
		out = append(out, *e)
	}
	return out
}

// SelectOptions filters candidates (FR-5.2).
type SelectOptions struct {
	OnlyFree   bool
	NeedTools  bool
	NeedVision bool
	MinContext int

	// IncludeUnverified allows candidate/quarantined states in, used when the
	// pool has nothing verified yet. FR-5.1 requires it to be off by default.
	IncludeUnverified bool
}

// Candidates returns routable entries ordered "newest free first" (FR-5.1).
//
// Ordering: newest upstream model first, then manual weight, then a stable
// id tie-break so results are deterministic and testable.
func (p *Pool) Candidates(opts SelectOptions) []Entry {
	p.mu.RLock()
	defer p.mu.RUnlock()

	out := make([]Entry, 0, len(p.entries))
	for _, e := range p.entries {
		if e.Manual.Disabled || e.State == StateDisabled {
			continue
		}
		if opts.OnlyFree && !e.IsFree {
			continue
		}
		if opts.NeedTools && !e.Tools {
			continue
		}
		if opts.NeedVision && !e.Vision {
			continue
		}
		if opts.MinContext > 0 && e.ContextLength > 0 && e.ContextLength < opts.MinContext {
			continue
		}
		// Candidates and quarantined entries stay out of routing unless the
		// caller explicitly opts in (FR-5.1 requires verified models only).
		if !e.State.Routable() && !opts.IncludeUnverified {
			continue
		}
		out = append(out, *e)
	}

	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Manual.Pinned != b.Manual.Pinned {
			return a.Manual.Pinned
		}
		if a.Created != b.Created {
			return a.Created > b.Created
		}
		if a.Manual.Weight != b.Manual.Weight {
			return a.Manual.Weight > b.Manual.Weight
		}
		return strings.Compare(a.ID, b.ID) < 0
	})
	return out
}
