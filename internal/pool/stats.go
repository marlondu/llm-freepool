package pool

import (
	"sort"
	"time"
)

// Stats is a rolling window of real request outcomes for one entry (FR-4.2).
//
// Latency samples are kept as a small ring of the most recent values, which is
// enough to report p50/p95 honestly without unbounded memory or histograms.
type Stats struct {
	WindowStart time.Time `json:"window_start,omitempty"`
	LastUsedAt  time.Time `json:"last_used_at,omitempty"`

	Calls       int64 `json:"calls"`
	Success     int64 `json:"success"`
	Failures    int64 `json:"failures"`
	RateLimited int64 `json:"rate_limited"`
	// ClientErrors counts 4xx that describe the request, not the model.
	ClientErrors int64 `json:"client_errors"`

	RecentLatencyMS []int32 `json:"recent_latency_ms,omitempty"`
	RecentTTFTMS    []int32 `json:"recent_ttft_ms,omitempty"`
}

// StatsWindow is how long request counters are kept before rolling over.
const StatsWindow = 24 * time.Hour

// recentSamples is how many latency samples are retained per entry.
const recentSamples = 32

// OutcomeRecord is one terminal request outcome.
type OutcomeRecord struct {
	At          time.Time
	Success     bool
	RateLimited bool
	// ClientError marks a 4xx caused by the request itself.
	ClientError bool
	LatencyMS   int64
	TTFTMS      int64
	Err         string
}

// SuccessRate returns a Laplace-smoothed success rate, so a model with no
// history scores 0.5 instead of 0 (FR-5.1 needs an unbiased prior).
func (s Stats) SuccessRate() float64 {
	return float64(s.Success+1) / float64(s.Calls+2)
}

// ErrorRate returns the share of outcomes that were the model's or the
// source's fault (rate limits included, client errors excluded).
func (s Stats) ErrorRate() float64 {
	if s.Calls == 0 {
		return 0
	}
	return float64(s.Failures+s.RateLimited) / float64(s.Calls)
}

// RateLimitRatio returns how often the entry was rate limited.
func (s Stats) RateLimitRatio() float64 {
	if s.Calls == 0 {
		return 0
	}
	return float64(s.RateLimited) / float64(s.Calls)
}

// LatencyPercentile returns the p-th percentile of recent total latency, or 0
// when there is no sample yet.
func (s Stats) LatencyPercentile(p float64) int32 {
	return percentile(s.RecentLatencyMS, p)
}

// TTFTPercentile returns the p-th percentile of recent time-to-first-token.
func (s Stats) TTFTPercentile(p float64) int32 {
	return percentile(s.RecentTTFTMS, p)
}

func percentile(samples []int32, p float64) int32 {
	if len(samples) == 0 {
		return 0
	}
	sorted := make([]int32, len(samples))
	copy(sorted, samples)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })

	if p <= 0 {
		return sorted[0]
	}
	if p >= 1 {
		return sorted[len(sorted)-1]
	}
	idx := int(p * float64(len(sorted)-1))
	return sorted[idx]
}

func (s *Stats) record(o OutcomeRecord) {
	now := o.At
	if now.IsZero() {
		now = time.Now()
	}
	if s.WindowStart.IsZero() || now.Sub(s.WindowStart) > StatsWindow {
		*s = Stats{WindowStart: now}
	}

	s.Calls++
	switch {
	case o.Success:
		s.Success++
	case o.RateLimited:
		s.RateLimited++
	case o.ClientError:
		s.ClientErrors++
	default:
		s.Failures++
	}
	s.LastUsedAt = now

	if o.LatencyMS > 0 {
		s.RecentLatencyMS = appendSample(s.RecentLatencyMS, int32(o.LatencyMS))
	}
	if o.TTFTMS > 0 {
		s.RecentTTFTMS = appendSample(s.RecentTTFTMS, int32(o.TTFTMS))
	}
}

func appendSample(samples []int32, v int32) []int32 {
	samples = append(samples, v)
	if len(samples) > recentSamples {
		samples = samples[len(samples)-recentSamples:]
	}
	return samples
}

// Breaker states.
const (
	BreakerClosed   = "closed"
	BreakerOpen     = "open"
	BreakerHalfOpen = "half_open"
)

// BreakerPolicy configures the per-entry circuit breaker (FR-5.4).
type BreakerPolicy struct {
	// MinSamples is how many outcomes are needed before the error rate counts.
	MinSamples int
	// ErrorRate is the share of failures that opens the breaker.
	ErrorRate float64
	// BaseCooldown is the first cooldown; it doubles on repeated opens.
	BaseCooldown time.Duration
	// MaxCooldown caps the escalation.
	MaxCooldown time.Duration
	// ProbeWindow keeps a re-opened breaker from being flooded once it admits
	// traffic again, effectively limiting the half-open state to one burst.
	ProbeWindow time.Duration
}

// DefaultBreakerPolicy returns the FR-5.4 defaults.
func DefaultBreakerPolicy() BreakerPolicy {
	return BreakerPolicy{
		MinSamples:   5,
		ErrorRate:    0.6,
		BaseCooldown: 2 * time.Minute,
		MaxCooldown:  15 * time.Minute,
		ProbeWindow:  15 * time.Second,
	}
}

// Breaker is the persisted breaker state of one entry.
type Breaker struct {
	State     string        `json:"state,omitempty"`
	OpenUntil time.Time     `json:"open_until,omitempty"`
	OpenedAt  time.Time     `json:"opened_at,omitempty"`
	Opens     int           `json:"opens,omitempty"`
	Cooldown  time.Duration `json:"cooldown,omitempty"`
}

// tripped reports whether the breaker should be open for the current stats.
func (b Breaker) tripped(s Stats, p BreakerPolicy) bool {
	if s.Calls < int64(p.MinSamples) {
		return false
	}
	return s.ErrorRate() >= p.ErrorRate
}

// BreakerAllows reports whether an entry may receive a request without
// changing any state. Admission is recorded separately (AdmitRequest), so
// selection stays side-effect free.
func (p *Pool) BreakerAllows(id string, now time.Time) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.entries[id]
	if !ok {
		return false
	}
	return e.breakerAllows(now)
}

// breakerAllows reports whether the entry may receive a request now.
//
// A half-open breaker admits nothing until its probe window expires: the
// request that moved it out of the open state is still in flight, and its
// outcome decides whether the breaker closes or reopens.
func (e *Entry) breakerAllows(now time.Time) bool {
	switch e.Breaker.State {
	case BreakerOpen, BreakerHalfOpen:
		return !now.Before(e.Breaker.OpenUntil)
	default:
		return true
	}
}

// AdmitRequest records that an entry is about to serve a request, moving an
// expired open breaker into its half-open window.
func (p *Pool) AdmitRequest(id string, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.entries[id]
	if !ok {
		return
	}
	if e.Breaker.State == BreakerOpen && !now.Before(e.Breaker.OpenUntil) {
		e.Breaker.State = BreakerHalfOpen
		e.Breaker.OpenUntil = now.Add(p.breaker.ProbeWindow)
	}
}

// RecordOutcome folds a request outcome into an entry's stats and breaker.
func (p *Pool) RecordOutcome(id string, o OutcomeRecord) (Entry, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	e, ok := p.entries[id]
	if !ok {
		return Entry{}, false
	}
	if o.At.IsZero() {
		o.At = time.Now()
	}

	e.Stats.record(o)
	p.rev++

	if o.Success {
		// A successful request closes the breaker, including from half-open.
		e.Breaker = Breaker{}
		return *e, true
	}

	halfOpen := e.Breaker.State == BreakerHalfOpen
	if halfOpen || e.Breaker.tripped(e.Stats, p.breaker) {
		e.openBreaker(o.At, p.breaker)
	}
	return *e, true
}

// openBreaker opens the breaker, doubling the cooldown on repeated opens.
func (e *Entry) openBreaker(now time.Time, policy BreakerPolicy) {
	if e.Breaker.Cooldown <= 0 {
		e.Breaker.Cooldown = policy.BaseCooldown
	} else {
		e.Breaker.Cooldown *= 2
	}
	if e.Breaker.Cooldown > policy.MaxCooldown {
		e.Breaker.Cooldown = policy.MaxCooldown
	}
	e.Breaker.State = BreakerOpen
	e.Breaker.OpenedAt = now
	e.Breaker.OpenUntil = now.Add(e.Breaker.Cooldown)
	e.Breaker.Opens++
}

// setBreakerPolicy installs the policy used when opening breakers.
func (p *Pool) setBreakerPolicy(b BreakerPolicy) {
	if b.MinSamples <= 0 {
		b.MinSamples = DefaultBreakerPolicy().MinSamples
	}
	if b.ErrorRate <= 0 {
		b.ErrorRate = DefaultBreakerPolicy().ErrorRate
	}
	if b.BaseCooldown <= 0 {
		b.BaseCooldown = DefaultBreakerPolicy().BaseCooldown
	}
	if b.MaxCooldown <= 0 {
		b.MaxCooldown = DefaultBreakerPolicy().MaxCooldown
	}
	if b.ProbeWindow <= 0 {
		b.ProbeWindow = DefaultBreakerPolicy().ProbeWindow
	}
	p.breaker = b
}

// CloseBreaker resets an entry's breaker (operator action, FR-4.3).
func (p *Pool) CloseBreaker(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.entries[id]
	if !ok {
		return false
	}
	e.Breaker = Breaker{}
	p.rev++
	p.metaRev++
	return true
}

// SourceHealth aggregates the request stats of every entry of a source, used
// for the source-level breaker (FR-5.4).
type SourceHealth struct {
	SourceID  string  `json:"source_id"`
	Entries   int     `json:"entries"`
	Calls     int64   `json:"calls"`
	Success   int64   `json:"success"`
	Failures  int64   `json:"failures"`
	ErrorRate float64 `json:"error_rate"`
	Available int     `json:"available"`
}

// SourceHealths returns per-source aggregates, newest-error-rate first.
func (p *Pool) SourceHealths() []SourceHealth {
	p.mu.RLock()
	defer p.mu.RUnlock()

	bySource := map[string]*SourceHealth{}
	for _, e := range p.entries {
		h, ok := bySource[e.Source.ID]
		if !ok {
			h = &SourceHealth{SourceID: e.Source.ID}
			bySource[e.Source.ID] = h
		}
		h.Entries++
		h.Calls += e.Stats.Calls
		h.Success += e.Stats.Success
		h.Failures += e.Stats.Failures + e.Stats.RateLimited
		if e.State == StateAvailable {
			h.Available++
		}
	}

	out := make([]SourceHealth, 0, len(bySource))
	for _, h := range bySource {
		if h.Calls > 0 {
			h.ErrorRate = float64(h.Failures) / float64(h.Calls)
		}
		out = append(out, *h)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SourceID < out[j].SourceID })
	return out
}
