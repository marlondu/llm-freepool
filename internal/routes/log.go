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
}

// Log is a fixed-size ring of decisions indexable by request id.
type Log struct {
	mu    sync.RWMutex
	size  int
	ring  []Decision
	next  int
	count int
	index map[string]int
}

// New returns a log retaining the last size decisions.
func New(size int) *Log {
	if size <= 0 {
		size = 200
	}
	return &Log{size: size, ring: make([]Decision, size), index: map[string]int{}}
}

// Record stores a decision, replacing any earlier entry with the same id.
func (l *Log) Record(d Decision) {
	if d.ID == "" {
		return
	}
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
	l.mu.RLock()
	defer l.mu.RUnlock()

	out := make([]Decision, 0, l.count)
	for i := 0; i < l.count; i++ {
		pos := (l.next - 1 - i + l.size*2) % l.size
		if l.ring[pos].ID != "" {
			out = append(out, l.ring[pos])
		}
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
