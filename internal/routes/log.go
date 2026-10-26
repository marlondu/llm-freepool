// Package routes keeps a bounded, queryable log of routing decisions so an
// operator can answer "why did this request use that model" (FR-5.7, FR-11.4).
package routes

import (
	"sort"
	"sync"
	"time"
)

// Candidate is one scored entry as shown to the operator.
type Candidate struct {
	ModelID string  `json:"model_id"`
	Source  string  `json:"source"`
	Score   float64 `json:"score"`
	Detail  string  `json:"detail,omitempty"`
}

// Attempt is one upstream try.
type Attempt struct {
	ModelID   string `json:"model_id"`
	Source    string `json:"source"`
	Outcome   string `json:"outcome"`
	Status    int    `json:"status,omitempty"`
	LatencyMS int64  `json:"latency_ms,omitempty"`
	Error     string `json:"error,omitempty"`
}

// Decision is one served request.
type Decision struct {
	ID             string      `json:"request_id"`
	At             time.Time   `json:"at"`
	Protocol       string      `json:"protocol"`
	RequestedModel string      `json:"requested_model"`
	Chosen         string      `json:"chosen_model,omitempty"`
	Source         string      `json:"source,omitempty"`
	Score          float64     `json:"score,omitempty"`
	Candidates     []Candidate `json:"candidates,omitempty"`
	Attempts       []Attempt   `json:"attempts,omitempty"`
	KeyID          string      `json:"key_id,omitempty"`
	Stream         bool        `json:"stream"`
	Status         int         `json:"status"`
	Bytes          int64       `json:"bytes,omitempty"`
	LatencyMS      int64       `json:"latency_ms,omitempty"`
	TTFTMS         int64       `json:"ttft_ms,omitempty"`

	// Unavailable names the router.UnavailableKind when the router refused the
	// request rather than substituting a model (FR-5.10): "unknown_model",
	// "model_lacks_capability", "model_disabled", "model_unavailable",
	// "model_name_removed".
	//
	// It is recorded because without it the trace shows a bare 404 or 503 that is
	// indistinguishable from a dozen other causes — the console cannot answer "why
	// was this request refused", which is the one question an operator has when a
	// pinned model starts failing.
	//
	// Only this fixed vocabulary goes in, never the human-readable message and never
	// the per-source StateReason. Both are derived from upstream probe text, which
	// is unbounded and outside our control; the reason a client was refused is
	// already spelled out in the response it received. This is the same reasoning
	// that keeps request and response bodies out of the trace (FR-10.3).
	Unavailable string `json:"unavailable,omitempty"`
}

// Log is a fixed-size ring of decisions indexable by request id.
//
// When a TraceStore is attached, every recorded decision is also appended to the
// durable trace, so the request path has a single call site and cannot end up
// recording to one and not the other (FR-13.4).
type Log struct {
	mu    sync.RWMutex
	size  int
	ring  []Decision
	next  int
	count int
	index map[string]int

	// trace is the durable sink, set by AttachTrace. Guarded by mu so a late
	// Attach cannot race a request already in Record.
	trace *TraceStore
}

// New returns a log retaining the last size decisions.
func New(size int) *Log {
	if size <= 0 {
		size = 200
	}
	return &Log{size: size, ring: make([]Decision, size), index: map[string]int{}}
}

// AttachTrace makes every subsequent Record also append to the durable trace.
//
// It is separate from New so the ring stays usable on its own — the gateway's
// tests and the mock upstream do not want a file written per request.
func (l *Log) AttachTrace(t *TraceStore) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.trace = t
}

// Trace returns the attached durable store, or nil.
func (l *Log) Trace() *TraceStore {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.trace
}

// Warm repopulates the ring from persisted decisions, newest first, so ids a
// client was given before a restart still resolve (FR-13.4).
//
// Only ids the ring does not already have are added: a warm-up racing live
// traffic must not overwrite a decision that is still current.
func (l *Log) Warm(decisions []Decision) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	added := 0
	for _, d := range decisions {
		if d.ID == "" {
			continue
		}
		if _, exists := l.index[d.ID]; exists {
			continue
		}
		if old := l.ring[l.next]; old.ID != "" {
			delete(l.index, old.ID)
		}
		l.ring[l.next] = d
		l.index[d.ID] = l.next
		l.next = (l.next + 1) % l.size
		if l.count < l.size {
			l.count++
		}
		added++
	}
	return added
}

// Record stores a decision, replacing any earlier entry with the same id, and
// appends it to the durable trace when one is attached.
func (l *Log) Record(d Decision) {
	if d.ID == "" {
		return
	}
	l.record(d)
	// The durable append happens outside the ring's lock and is deliberately not
	// allowed to fail the request: a trace that cannot be written is a lost
	// diagnostic, not a reason to refuse a completion.
	if trace := l.Trace(); trace != nil {
		_ = trace.Record(d)
	}
}

func (l *Log) record(d Decision) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if pos, ok := l.index[d.ID]; ok {
		l.ring[pos] = d
		return
	}
	// Evict the entry being overwritten from the index.
	if old := l.ring[l.next]; old.ID != "" {
		delete(l.index, old.ID)
	}
	l.ring[l.next] = d
	l.index[d.ID] = l.next
	l.next = (l.next + 1) % l.size
	if l.count < l.size {
		l.count++
	}
}

// Get returns one decision by request id.
func (l *Log) Get(id string) (Decision, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	pos, ok := l.index[id]
	if !ok {
		return Decision{}, false
	}
	return l.ring[pos], true
}

// Recent returns the newest decisions first.
func (l *Log) Recent(limit int) []Decision {
	return l.RecentWhere(limit, nil)
}

// RecentWhere returns the newest decisions that match, capped at limit.
//
// The predicate is applied while walking the ring, before the limit, and that
// ordering is the whole reason this method exists. Filtering the result of Recent
// would apply the limit first, so an account whose traffic is mostly other
// people's would be handed a short page and conclude it had been idle — a
// confidently wrong answer, which is worse than an obviously incomplete one.
func (l *Log) RecentWhere(limit int, keep func(Decision) bool) []Decision {
	l.mu.RLock()
	defer l.mu.RUnlock()

	out := make([]Decision, 0, l.count)
	for i := 0; i < l.count; i++ {
		pos := (l.next - 1 - i + l.size*2) % l.size
		d := l.ring[pos]
		if d.ID == "" {
			continue
		}
		if keep != nil && !keep(d) {
			continue
		}
		out = append(out, d)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// Len reports how many decisions are retained.
func (l *Log) Len() int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.count
}
