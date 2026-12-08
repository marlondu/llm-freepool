// Package pool holds the model pool: one entry per (source, model) pair, each
// with a lifecycle state and the health history that routing and probing need
// (FR-4, FR-3.4).
package pool

import (
	"fmt"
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
	// StateDegraded is usable but recently hit rate limits or a probe failure.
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

// Verdict is the outcome of one probe (FR-3.3).
type Verdict string

const (
	VerdictPass           Verdict = "pass"
	VerdictFail           Verdict = "fail"
	VerdictTimeout        Verdict = "timeout"
	VerdictRateLimited    Verdict = "rate_limited"
	VerdictUnauthorized   Verdict = "unauthorized"
	VerdictQuotaExhausted Verdict = "quota_exhausted"
	// VerdictNetworkError is a gateway-side fault (DNS, connect, TLS) before the
	// request reached the upstream. It must never count against a model (FR-5.9).
	VerdictNetworkError Verdict = "network_error"
	// VerdictSkipped means the check was inconclusive (e.g. an optional metadata
	// endpoint is unsupported), so the next level should decide.
	VerdictSkipped Verdict = "skipped"
)

// Penalizing reports whether a verdict may count against a model's health.
func (v Verdict) Penalizing() bool {
	switch v {
	case VerdictFail, VerdictTimeout, VerdictRateLimited:
		return true
	default:
		return false
	}
}

// ProbeRecord is one retained probe result (FR-3.8).
type ProbeRecord struct {
	At            time.Time `json:"at"`
	Level         string    `json:"level"`
	Verdict       Verdict   `json:"verdict"`
	LatencyMS     int64     `json:"latency_ms,omitempty"`
	HTTPStatus    int       `json:"http_status,omitempty"`
	Error         string    `json:"error,omitempty"`
	ReturnedModel string    `json:"returned_model,omitempty"`
	Evidence      string    `json:"evidence,omitempty"`
}

// Health is an entry's accumulated probe history.
type Health struct {
	ConsecutiveFailures  int           `json:"consecutive_failures"`
	ConsecutiveSuccesses int           `json:"consecutive_successes"`
	Probes               int           `json:"probes"`
	LastProbeAt          time.Time     `json:"last_probe_at,omitempty"`
	LastSuccessAt        time.Time     `json:"last_success_at,omitempty"`
	LastFailureAt        time.Time     `json:"last_failure_at,omitempty"`
	LastVerdict          Verdict       `json:"last_verdict,omitempty"`
	LastError            string        `json:"last_error,omitempty"`
	LastLatencyMS        int64         `json:"last_latency_ms,omitempty"`
	NextProbeAt          time.Time     `json:"next_probe_at,omitempty"`
	History              []ProbeRecord `json:"history,omitempty"`
}

// HistoryLimit is how many probe records are retained per entry (FR-3.8).
const HistoryLimit = 20

// Policy configures the state machine thresholds (FR-3.4).
type Policy struct {
	// FailureThreshold is how many consecutive failures quarantine an entry.
	FailureThreshold int
	// RequiredSuccesses is how many consecutive successes release an entry from
	// quarantine.
	RequiredSuccesses int
	// Backoff escalates for consecutive quarantine rounds.
	Backoff []time.Duration
	// RecheckInterval is how long an available entry stays trusted.
	RecheckInterval time.Duration
	// RateLimitCooldown is used when a probe is answered with 429 and the
	// upstream sent no Retry-After.
	RateLimitCooldown time.Duration
	// NetworkRetryDelay is how soon a gateway-side network failure is retried.
	NetworkRetryDelay time.Duration
}

// DefaultPolicy returns the FR-3.4 defaults.
func DefaultPolicy() Policy {
	return Policy{
		FailureThreshold:  3,
		RequiredSuccesses: 2,
		Backoff: []time.Duration{
			5 * time.Minute,
			15 * time.Minute,
			time.Hour,
			6 * time.Hour,
			24 * time.Hour,
		},
		RecheckInterval:   6 * time.Hour,
		RateLimitCooldown: 60 * time.Second,
		NetworkRetryDelay: time.Minute,
	}
}

func (p Policy) backoffFor(failures int) time.Duration {
	if len(p.Backoff) == 0 {
		return time.Hour
	}
	i := failures - 1
	if i < 0 {
		i = 0
	}
	if i >= len(p.Backoff) {
		i = len(p.Backoff) - 1
	}
	return p.Backoff[i]
}

// Entry is one (source, model) pair in the pool.
type Entry struct {
	ID     string `json:"id"` // "<source_id>::<model_id>"
	Source Source `json:"source"`

	ModelID       string `json:"model_id"`
	DisplayName   string `json:"display_name,omitempty"`
	Canonical     string `json:"canonical,omitempty"`
	IsFree        bool   `json:"is_free"`
	FreeEvidence  string `json:"free_evidence,omitempty"`
	ContextLength int    `json:"context_length,omitempty"`
	Created       int64  `json:"created,omitempty"` // upstream creation time; drives "newest first"
	Tools         bool   `json:"tools,omitempty"`
	Vision        bool   `json:"vision,omitempty"`
	JSON          bool   `json:"json,omitempty"`

	// EstimatedParamsB is the model's estimated total parameter count in
	// billions, and SizeEvidence says where that estimate came from. They are
	// recorded so the console can show why a model survived the size gate.
	EstimatedParamsB float64 `json:"estimated_params_b,omitempty"`
	SizeEvidence     string  `json:"size_evidence,omitempty"`

	State       State  `json:"state"`
	StateReason string `json:"state_reason,omitempty"`

	Health Health `json:"health"`

	// Stats holds real request outcomes; Health holds probe outcomes.
	Stats   Stats   `json:"stats"`
	Breaker Breaker `json:"breaker"`

	Manual Manual `json:"manual"`

	FirstSeen time.Time `json:"first_seen"`
	UpdatedAt time.Time `json:"updated_at"`
}

// EntryID builds the pool key for a (source, model) pair.
func EntryID(sourceID, modelID string) string {
	return sourceID + "::" + modelID
}

// Manual holds operator overrides (FR-4.3).
type Manual struct {
	Pinned   bool    `json:"pinned"`
	Locked   bool    `json:"locked"`
	Disabled bool    `json:"disabled"`
	Weight   float64 `json:"weight"`
	Note     string  `json:"note"`
}

// Source identifies the upstream a model came from.
type Source struct {
	ID       string `json:"id"`
	Name     string `json:"name,omitempty"`
	BaseURL  string `json:"base_url,omitempty"`
	Disabled bool   `json:"disabled,omitempty"`
}

// Age returns how old the upstream model is at t; zero Created means unknown.
func (e Entry) Age(t time.Time) time.Duration {
	if e.Created == 0 {
		return 0
	}
	return t.Sub(time.Unix(e.Created, 0))
}

// StateData is the persisted pool shape (FR-12.2).
type StateData struct {
	SchemaVersion int       `json:"schema_version"`
	SavedAt       time.Time `json:"saved_at"`
	Entries       []Entry   `json:"entries"`
}

// Pool is a concurrency-safe set of entries.
type Pool struct {
	mu      sync.RWMutex
	entries map[string]*Entry
	policy  Policy
	breaker BreakerPolicy
	rev     uint64
	// metaRev counts only the mutations that change an entry's identity,
	// capabilities, health or state — not the ones that only move its request
	// statistics.
	//
	// Why a second counter: the request path is by far the most frequent
	// mutator (every request outcome), and it only ever touches Stats and
	// Breaker. Persistence splits the entry into a cold plane and a hot plane
	// (see internal/state), so the persister needs to know whether the cold
	// plane moved. Deriving that by comparing snapshots on every tick would cost
	// a full copy of the pool per tick to answer a single question.
	metaRev uint64
}

// Revision increments on every mutation. Callers use it to persist only when
// something actually changed, which keeps the backup history meaningful.
func (p *Pool) Revision() uint64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.rev
}

// MetaRevision increments on every mutation outside the request-statistics path:
// discovery, probing, state transitions, operator actions and source changes.
//
// A persister that writes the two planes separately uses this to decide whether
// the cold plane needs rewriting at all. It is not a public knob: callers should
// treat "Revision changed but MetaRevision did not" as "only statistics moved".
func (p *Pool) MetaRevision() uint64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.metaRev
}

// New returns an empty pool using DefaultPolicy.
func New() *Pool { return NewWithPolicy(DefaultPolicy()) }

// NewWithPolicy returns an empty pool with explicit state-machine thresholds.
func NewWithPolicy(policy Policy) *Pool {
	p := &Pool{entries: make(map[string]*Entry), policy: policy}
	p.setBreakerPolicy(DefaultBreakerPolicy())
	return p
}

// SetBreakerPolicy installs an explicit circuit-breaker policy (FR-5.4).
func (p *Pool) SetBreakerPolicy(b BreakerPolicy) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.setBreakerPolicy(b)
}

// BreakerPolicy returns the pool's breaker policy.
func (p *Pool) BreakerPolicy() BreakerPolicy {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.breaker
}

// Policy returns the pool's state-machine policy.
func (p *Pool) Policy() Policy { return p.policy }

// Upsert inserts or updates an entry, preserving operator overrides, health,
// and any already-established state so a catalog refresh cannot silently reset
// health (FR-2.6).
func (p *Pool) Upsert(e Entry) (inserted bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.upsertLocked(e, time.Now())
}

func (p *Pool) upsertLocked(e Entry, now time.Time) bool {
	p.rev++
	p.metaRev++
	if e.State == "" {
		e.State = StateCandidate
	}
	existing, ok := p.entries[e.ID]
	if !ok {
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
	existing.JSON = e.JSON
	existing.EstimatedParamsB = e.EstimatedParamsB
	existing.SizeEvidence = e.SizeEvidence
	existing.Source = e.Source
	existing.UpdatedAt = now
	return false
}

// Restore loads persisted entries, keeping their health and state (FR-12.2).
func (p *Pool) Restore(entries []Entry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for _, e := range entries {
		if e.ID == "" {
			continue
		}
		p.upsertLocked(e, now)
		// upsertLocked only merges catalog fields, so write the persisted state
		// back explicitly after a restore.
		stored := p.entries[e.ID]
		stored.State = e.State
		stored.StateReason = e.StateReason
		stored.Health = e.Health
		stored.Manual = e.Manual
		stored.FirstSeen = e.FirstSeen
	}
}

// Snapshot returns the persistable pool contents, newest entry first.
func (p *Pool) Snapshot() StateData {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]Entry, 0, len(p.entries))
	for _, e := range p.entries {
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return StateData{SchemaVersion: 1, SavedAt: time.Now().UTC(), Entries: out}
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

// SetState transitions an entry's state, used for runtime feedback from the
// request path (FR-5.3).
func (p *Pool) SetState(id string, state State, reason string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.entries[id]
	if !ok {
		return false
	}
	p.rev++
	p.metaRev++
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

// All returns a snapshot of every entry, ordered by state then id.
func (p *Pool) All() []Entry {
	return p.List(ListOptions{}).Entries
}

// Outcome is what a prober reports about one entry.
type Outcome struct {
	At            time.Time
	Level         string
	Verdict       Verdict
	LatencyMS     int64
	HTTPStatus    int
	Error         string
	ReturnedModel string
	Evidence      string
	// RetryAfter overrides RateLimitCooldown when the upstream sent the header.
	RetryAfter time.Duration
}

// Effect reports the source-level signals a probe produced, so the caller can
// stop probing a source whose key is dead or whose daily quota is spent.
type Effect struct {
	State                State
	NextProbeAt          time.Time
	SourceAuthFailed     bool
	SourceQuotaExhausted bool
}

// ApplyProbe folds one probe outcome into an entry's health and state.
//
// This is the single place FR-3.4's transitions live, which keeps them testable
// without any network.
func (p *Pool) ApplyProbe(id string, o Outcome) (Effect, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	e, ok := p.entries[id]
	if !ok {
		return Effect{}, false
	}
	p.rev++
	p.metaRev++
	now := o.At
	if now.IsZero() {
		now = time.Now()
	}

	rec := ProbeRecord{
		At:            now,
		Level:         o.Level,
		Verdict:       o.Verdict,
		LatencyMS:     o.LatencyMS,
		HTTPStatus:    o.HTTPStatus,
		Error:         o.Error,
		ReturnedModel: o.ReturnedModel,
		Evidence:      o.Evidence,
	}
	e.Health.History = append([]ProbeRecord{rec}, e.Health.History...)
	if len(e.Health.History) > HistoryLimit {
		e.Health.History = e.Health.History[:HistoryLimit]
	}
	e.Health.Probes++
	e.Health.LastProbeAt = now
	e.Health.LastVerdict = o.Verdict
	e.Health.LastLatencyMS = o.LatencyMS
	e.UpdatedAt = now

	effect := Effect{State: e.State}

	switch o.Verdict {
	case VerdictPass:
		e.Health.ConsecutiveSuccesses++
		e.Health.ConsecutiveFailures = 0
		e.Health.LastSuccessAt = now
		e.Health.LastError = ""

		switch e.State {
		case StateQuarantined:
			if e.Health.ConsecutiveSuccesses >= p.policy.RequiredSuccesses {
				p.setState(e, StateAvailable, fmt.Sprintf("recovered after %d probe passes", e.Health.ConsecutiveSuccesses))
			}
		default:
			p.setState(e, StateAvailable, "probe pass")
		}
		e.Health.NextProbeAt = now.Add(p.policy.RecheckInterval)

	case VerdictRateLimited:
		cooldown := o.RetryAfter
		if cooldown <= 0 {
			cooldown = p.policy.RateLimitCooldown
		}
		e.Health.LastError = o.Error
		p.setState(e, StateDegraded, "rate limited")
		e.Health.NextProbeAt = now.Add(cooldown)

	case VerdictUnauthorized:
		e.Health.LastError = o.Error
		p.setState(e, StateQuarantined, "unauthorized: check source api key")
		effect.SourceAuthFailed = true
		e.Health.NextProbeAt = now.Add(p.policy.backoffFor(max1(e.Health.ConsecutiveFailures)))

	case VerdictQuotaExhausted:
		// Not the model's fault: leave the state alone and wait for the quota
		// window to reset (FR-3.2).
		e.Health.LastError = o.Error
		e.Health.NextProbeAt = nextUTCMidnight(now)
		effect.SourceQuotaExhausted = true

	case VerdictNetworkError:
		// Gateway-side fault: record it, but never penalize the model (FR-5.9).
		e.Health.LastError = o.Error
		e.Health.NextProbeAt = now.Add(p.policy.NetworkRetryDelay)

	case VerdictSkipped:
		e.Health.LastError = o.Error
		// Inconclusive: leave both state and schedule untouched so the next
		// level or the next cycle picks it up.
		e.Health.NextProbeAt = now

	default: // VerdictFail, VerdictTimeout, and anything unknown
		e.Health.ConsecutiveFailures++
		e.Health.ConsecutiveSuccesses = 0
		e.Health.LastFailureAt = now
		e.Health.LastError = o.Error

		if e.Health.ConsecutiveFailures >= p.policy.FailureThreshold {
			p.setState(e, StateQuarantined,
				fmt.Sprintf("%d consecutive failures: %s", e.Health.ConsecutiveFailures, truncate(o.Error, 120)))
			e.Health.NextProbeAt = now.Add(p.policy.backoffFor(e.Health.ConsecutiveFailures))
		} else {
			if e.State == StateAvailable {
				p.setState(e, StateDegraded, "probe failed")
			}
			e.Health.NextProbeAt = now.Add(p.policy.backoffFor(e.Health.ConsecutiveFailures))
		}
	}

	effect.State = e.State
	effect.NextProbeAt = e.Health.NextProbeAt
	return effect, true
}

func (p *Pool) setState(e *Entry, state State, reason string) {
	e.State = state
	e.StateReason = reason
}

func max1(n int) int {
	if n < 1 {
		return 1
	}
	return n
}

func nextUTCMidnight(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, 1)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// Delete removes one entry, returning whether it existed (FR-8.3).
func (p *Pool) Delete(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.entries[id]; !ok {
		return false
	}
	delete(p.entries, id)
	p.rev++
	p.metaRev++
	return true
}

// RemoveSource deletes every entry of a source, used when a source is removed
// (FR-4.4 cascade).
func (p *Pool) RemoveSource(sourceID string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	removed := 0
	for id, e := range p.entries {
		if e.Source.ID == sourceID {
			delete(p.entries, id)
			removed++
		}
	}
	if removed > 0 {
		p.rev++
		p.metaRev++
	}
	return removed
}

// SetManual applies operator overrides to an entry (FR-4.3).
func (p *Pool) SetManual(id string, mutate func(*Manual)) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.entries[id]
	if !ok {
		return false
	}
	mutate(&e.Manual)
	e.UpdatedAt = time.Now()
	p.rev++
	p.metaRev++
	return true
}

// SetSourceEnabled toggles routing for every entry of a source (FR-1.5).
func (p *Pool) SetSourceEnabled(sourceID string, enabled bool) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	changed := 0
	for _, e := range p.entries {
		if e.Source.ID != sourceID {
			continue
		}
		if e.Source.Disabled == !enabled {
			continue
		}
		e.Source.Disabled = !enabled
		e.UpdatedAt = time.Now()
		changed++
	}
	if changed > 0 {
		p.rev++
		p.metaRev++
	}
	return changed
}

// SelectOptions filters candidates (FR-5.2).
type SelectOptions struct {
	OnlyFree   bool
	NeedTools  bool
	NeedVision bool
	NeedJSON   bool
	MinContext int

	// Sources restricts candidates to these source ids. Empty means every source.
	// A policy uses it to pin itself to one upstream (say, an account with a
	// larger daily quota).
	Sources []string

	// IncludeUnverified allows candidate/quarantined states in. FR-5.1 requires
	// it off for normal routing.
	IncludeUnverified bool
}

// Candidates returns routable entries ordered "newest free first" (FR-5.1).
//
// Ordering: manual pin, then newest upstream model, then manual weight, then a
// stable id tie-break so results are deterministic and testable.
func (p *Pool) Candidates(opts SelectOptions) []Entry {
	p.mu.RLock()
	defer p.mu.RUnlock()

	out := make([]Entry, 0, len(p.entries))
	for _, e := range p.entries {
		if e.Manual.Disabled || e.State == StateDisabled || e.Source.Disabled {
			continue
		}
		if len(opts.Sources) > 0 && !containsString(opts.Sources, e.Source.ID) {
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
		if opts.NeedJSON && !e.JSON {
			continue
		}
		if opts.MinContext > 0 && e.ContextLength > 0 && e.ContextLength < opts.MinContext {
			continue
		}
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

// containsString reports whether list holds want. Used by the source allowlist;
// the slices are tiny (a handful of source ids), so a scan is cheaper than a map.
func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// ProbeQueueOptions selects what the prober should look at next.
type ProbeQueueOptions struct {
	Now      time.Time
	SourceID string
	// EntryID narrows the queue to one entry, which is what a manual probe of a
	// single row asks for. Without it the caller would have to filter the
	// results afterwards — but by then the prober has already spent budget on
	// every other entry of the same source.
	EntryID string
	// Force ignores NextProbeAt scheduling (manual "probe everything").
	Force bool
	// Limit caps the returned entries; 0 means no cap.
	Limit int
}

// ProbeQueue returns entries that are due for a probe, in priority order
// (FR-3.2b): never-probed candidates, then entries whose last probe failed,
// then entries due for a routine recheck. Not-yet-due entries are only included
// when Force is set.
func (p *Pool) ProbeQueue(opts ProbeQueueOptions) []Entry {
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}

	p.mu.RLock()
	defer p.mu.RUnlock()

	type ranked struct {
		entry Entry
		rank  int
		due   time.Time
	}
	items := make([]ranked, 0, len(p.entries))
	for _, e := range p.entries {
		if opts.SourceID != "" && e.Source.ID != opts.SourceID {
			continue
		}
		if opts.EntryID != "" && e.ID != opts.EntryID {
			continue
		}
		if e.Manual.Disabled || e.State == StateDisabled || e.Source.Disabled {
			continue
		}
		due := e.Health.NextProbeAt
		isDue := due.IsZero() || !due.After(now)

		var rank int
		switch {
		case e.Health.Probes == 0 && e.State == StateCandidate:
			rank = 0 // never verified: highest priority
		case isDue && e.Health.LastVerdict.Penalizing():
			rank = 1 // broken and due for a retry
		case isDue:
			rank = 2 // routine recheck
		default:
			rank = 3 // not due
		}
		if rank == 3 && !opts.Force {
			continue
		}
		items = append(items, ranked{entry: *e, rank: rank, due: due})
	}

	sort.SliceStable(items, func(i, j int) bool {
		if items[i].rank != items[j].rank {
			return items[i].rank < items[j].rank
		}
		if !items[i].due.Equal(items[j].due) {
			return items[i].due.Before(items[j].due)
		}
		// Prefer the newest upstream models when everything else ties.
		if items[i].entry.Created != items[j].entry.Created {
			return items[i].entry.Created > items[j].entry.Created
		}
		return items[i].entry.ID < items[j].entry.ID
	})

	out := make([]Entry, 0, len(items))
	for _, it := range items {
		out = append(out, it.entry)
	}
	if opts.Limit > 0 && len(out) > opts.Limit {
		out = out[:opts.Limit]
	}
	return out
}
