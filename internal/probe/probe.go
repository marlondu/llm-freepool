package probe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"llm-freepool/internal/catalog"
	"llm-freepool/internal/pool"
	"llm-freepool/internal/upstream"
)

// Levels, cheapest first (FR-3.1).
const (
	LevelL0 = "L0" // metadata validation, no network
	LevelL1 = "L1" // endpoint statistics, no request quota
	LevelL2 = "L2" // minimal chat completion, spends quota
)

// DefaultLevels is the probe ladder used unless overridden.
var DefaultLevels = []string{LevelL0, LevelL1, LevelL2}

// ClassifyStatus maps an HTTP status to a probe verdict (FR-3.3).
func ClassifyStatus(status int) pool.Verdict {
	switch {
	case status >= 200 && status < 300:
		return pool.VerdictPass
	case status == http.StatusUnauthorized, status == http.StatusForbidden:
		return pool.VerdictUnauthorized
	case status == http.StatusPaymentRequired:
		return pool.VerdictQuotaExhausted
	case status == http.StatusTooManyRequests:
		return pool.VerdictRateLimited
	case status == http.StatusRequestTimeout, status == http.StatusGatewayTimeout:
		return pool.VerdictTimeout
	default:
		return pool.VerdictFail
	}
}

// ClassifyTransportError decides whether a failed call was the gateway's fault
// or the upstream's.
//
// Transport failures are always gateway-side here (DNS, connect, TLS, reset
// before a response), so they never penalize a model (FR-5.9). A dead upstream
// host surfaces through the source health check instead.
func ClassifyTransportError(err error) pool.Verdict {
	if err == nil {
		return pool.VerdictPass
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return pool.VerdictTimeout
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return pool.VerdictNetworkError
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return pool.VerdictTimeout
	}
	return pool.VerdictNetworkError
}

// Prober runs probes against pooled entries.
type Prober struct {
	Pool       *pool.Pool
	Registry   *upstream.Registry
	Budget     *Budget
	Log        *slog.Logger
	HTTPClient *http.Client

	// Concurrency caps in-flight probes (FR-3.5).
	Concurrency int
	// Timeout bounds a single probe call.
	Timeout time.Duration
	// DailyL2Limit caps quota-spending probes per source per UTC day.
	DailyL2Limit int
	// L2Limit resolves the per-source cap, overriding DailyL2Limit when set.
	// Sources differ in what a probe costs: ModelScope spends its daily grant
	// on every probe, while OpenRouter usually decides at L1 for free.
	L2Limit func(sourceID string) int
	// ReserveFree is how many of a relay's account-level free requests to leave
	// for serving traffic. Probing stops spending once the reported remaining
	// drops to this number (relays that report a counter, e.g. OpenRouter).
	ReserveFree int
	// TrustL1 lets a healthy endpoint report mark a model available without
	// spending a chat request (default true; see docs/tech-spike.md).
	TrustL1 bool

	// Levels restricts which levels run.
	Levels []string

	// now is injectable for tests.
	now func() time.Time
}

// Options narrows one probing run.
type Options struct {
	Max      int
	Force    bool
	SourceID string
	// EntryID narrows a run to one entry. A manual probe of a single row must
	// pass this: filtering results after the run is too late, because the budget
	// has already been spent on the rest of the source.
	EntryID string
}

// Result is one entry's probe outcome.
type Result struct {
	EntryID    string       `json:"entry_id"`
	SourceID   string       `json:"source_id"`
	ModelID    string       `json:"model_id"`
	Level      string       `json:"level"`
	Verdict    pool.Verdict `json:"verdict"`
	State      pool.State   `json:"state"`
	LatencyMS  int64        `json:"latency_ms"`
	HTTPStatus int          `json:"http_status,omitempty"`
	Error      string       `json:"error,omitempty"`
	Evidence   string       `json:"evidence,omitempty"`
}

// Report summarizes a probing run (FR-3.6).
type Report struct {
	Started       time.Time         `json:"started"`
	DurationMS    int64             `json:"duration_ms"`
	Considered    int               `json:"considered"`
	Probed        int               `json:"probed"`
	SkippedBudget int               `json:"skipped_budget"`
	SkippedSource int               `json:"skipped_source"`
	SkippedLevels int               `json:"skipped_levels"`
	ByVerdict     map[string]int    `json:"by_verdict"`
	Results       []Result          `json:"results"`
	StoppedSource map[string]string `json:"stopped_sources,omitempty"`
}

func (p *Prober) logger() *slog.Logger {
	if p.Log != nil {
		return p.Log
	}
	return slog.Default()
}

func (p *Prober) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

func (p *Prober) levels() []string {
	if len(p.Levels) > 0 {
		return p.Levels
	}
	return DefaultLevels
}

func (p *Prober) hasLevel(l string) bool {
	for _, x := range p.levels() {
		if x == l {
			return true
		}
	}
	return false
}

func (p *Prober) concurrency() int {
	if p.Concurrency > 0 {
		return p.Concurrency
	}
	return 3
}

func (p *Prober) timeout() time.Duration {
	if p.Timeout > 0 {
		return p.Timeout
	}
	return 20 * time.Second
}

// l2Limit returns the daily quota cap for one source.
func (p *Prober) l2Limit(sourceID string) int {
	if p.L2Limit != nil {
		return p.L2Limit(sourceID)
	}
	return p.DailyL2Limit
}

// freeRemaining asks a relay for its account-level free-request counter
// (OpenRouter GET /key). It costs no inference quota. ok is false when the relay
// has no such counter, in which case only the local budget applies.
func (p *Prober) freeRemaining(ctx context.Context, sourceID string) (remaining int, ok bool) {
	src, found := p.Registry.Get(sourceID)
	if !found {
		return 0, false
	}
	provider := catalog.ProviderFor(catalog.KindForType(src.Type), catalog.Options{
		BaseURL: src.BaseURL,
		APIKey:  src.PrimaryKey(),
		HTTP:    p.HTTPClient,
	})
	inspector, isInspector := provider.(catalog.KeyInspector)
	if !isInspector {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(ctx, p.timeout())
	defer cancel()
	info, err := inspector.GetKey(ctx)
	if err != nil || info.FreeDaily.Limit <= 0 {
		return 0, false
	}
	return info.FreeDaily.Remaining, true
}

// Run probes every entry the pool says is due, subject to the budget.
func (p *Prober) Run(ctx context.Context, opts Options) Report {
	started := p.clock()
	report := Report{
		Started:       started,
		ByVerdict:     map[string]int{},
		StoppedSource: map[string]string{},
	}

	queue := p.Pool.ProbeQueue(pool.ProbeQueueOptions{
		Now:      started,
		SourceID: opts.SourceID,
		EntryID:  opts.EntryID,
		Force:    opts.Force,
		Limit:    opts.Max,
	})
	report.Considered = len(queue)

	// Account-level free-request guard. The relay's counter includes serving
	// traffic, which the local per-source budget cannot see; when it drops to the
	// configured reserve, this run stops spending. It is read once per source and
	// decremented locally per dispatched entry, which makes it a coarse but safe
	// ceiling rather than exact accounting.
	allowance := map[string]int{}
	allowanceKnown := map[string]bool{}
	if p.ReserveFree > 0 && p.hasLevel(LevelL2) {
		for _, entry := range queue {
			sid := entry.Source.ID
			if _, seen := allowanceKnown[sid]; seen {
				continue
			}
			remaining, ok := p.freeRemaining(ctx, sid)
			allowanceKnown[sid] = ok
			if ok {
				allowance[sid] = remaining - p.ReserveFree
			}
		}
	}

	// Sources stop for the rest of the run once their key is dead or their
	// daily quota is gone: continuing would burn requests for nothing.
	var mu sync.Mutex
	stopped := map[string]string{}
	sem := make(chan struct{}, p.concurrency())
	var wg sync.WaitGroup
	results := make([]Result, 0, len(queue))

	for _, entry := range queue {
		mu.Lock()
		reason, isStopped := stopped[entry.Source.ID]
		mu.Unlock()
		if isStopped {
			mu.Lock()
			report.SkippedSource++
			report.StoppedSource[entry.Source.ID] = reason
			mu.Unlock()
			continue
		}

		// Reserve the daily quota slot in queue order, before dispatching. Doing
		// it inside the worker would let goroutine scheduling decide who gets
		// the last slot, so the lowest-priority entry could win it.
		//
		// Exhausted budget only blocks L2. L0/L1 are free, so an exhausted source
		// still gets its free checks (otherwise a manual probe against a source
		// whose paid budget is gone could never even read endpoint statistics).
		// Such entries are dispatched with l2Allowed=false; probeOne reports a
		// budget skip only if the ladder actually reaches L2.
		l2Allowed, reserved := true, false
		if p.hasLevel(LevelL2) {
			allowed, _ := p.Budget.Consume(entry.Source.ID, p.l2Limit(entry.Source.ID), started)
			if allowed {
				reserved = true
			} else {
				l2Allowed = false
				// With no free networking level there is nothing left to do.
				if !p.hasLevel(LevelL1) {
					mu.Lock()
					report.SkippedBudget++
					mu.Unlock()
					continue
				}
			}
		}
		// The account-level free counter is a second, independent ceiling.
		if l2Allowed && allowanceKnown[entry.Source.ID] {
			if allowance[entry.Source.ID] <= 0 {
				l2Allowed = false
			} else {
				allowance[entry.Source.ID]--
			}
		}

		wg.Add(1)
		sem <- struct{}{}
		go func(entry pool.Entry) {
			defer wg.Done()
			defer func() { <-sem }()

			// Re-check under the semaphore: an earlier probe may have stopped
			// this source while this goroutine was waiting for a slot.
			mu.Lock()
			stopReason, isStopped := stopped[entry.Source.ID]
			mu.Unlock()
			if isStopped {
				if reserved {
					p.Budget.Refund(entry.Source.ID, started)
				}
				mu.Lock()
				report.SkippedSource++
				report.StoppedSource[entry.Source.ID] = stopReason
				mu.Unlock()
				return
			}

			res, effect, skipped := p.probeOne(ctx, entry, opts, l2Allowed, reserved)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case skipped == "budget":
				report.SkippedBudget++
			case skipped == "level":
				report.SkippedLevels++
			default:
				report.Probed++
				report.ByVerdict[string(res.Verdict)]++
				results = append(results, res)
			}
			if effect.SourceAuthFailed {
				stopped[entry.Source.ID] = "unauthorized: check the source api key"
			}
			if effect.SourceQuotaExhausted {
				stopped[entry.Source.ID] = "quota exhausted: waiting for reset"
			}
		}(entry)
	}
	wg.Wait()

	sort.Slice(results, func(i, j int) bool { return results[i].EntryID < results[j].EntryID })
	report.Results = results
	report.DurationMS = p.clock().Sub(started).Milliseconds()

	p.logger().Info("probe run finished",
		"considered", report.Considered,
		"probed", report.Probed,
		"skipped_budget", report.SkippedBudget,
		"skipped_source", report.SkippedSource,
		"duration_ms", report.DurationMS,
	)
	return report
}

// probeOne runs the level ladder for a single entry and folds the outcome into
// the pool. The returned string is "" or the reason the entry was skipped.
//
// reserved says whether the caller already took a budget slot for this entry;
// unused slots are refunded so a free L1 pass does not consume quota.
//
// l2Allowed is false when the source's daily budget is exhausted. The free
// levels still run in that case; only the reach for L2 turns into a budget skip.
func (p *Prober) probeOne(ctx context.Context, entry pool.Entry, opts Options, l2Allowed, reserved bool) (Result, pool.Effect, string) {
	res := Result{EntryID: entry.ID, SourceID: entry.Source.ID, ModelID: entry.ModelID}
	refund := func() {
		if reserved {
			p.Budget.Refund(entry.Source.ID, p.clock())
		}
	}

	if p.hasLevel(LevelL0) {
		if outcome, ok := checkMetadata(entry, p.clock()); !ok {
			outcome.Level = LevelL0
			effect, _ := p.Pool.ApplyProbe(entry.ID, outcome)
			refund()
			return fill(res, outcome, effect), effect, ""
		}
	}

	if p.hasLevel(LevelL1) {
		outcome, inconclusive := p.probeL1(ctx, entry)
		// A conclusive L1 verdict is applied as-is. It is conclusive when the
		// relay has endpoint statistics; "no traffic yet" is inconclusive, so
		// the entry falls through to a real call.
		if !inconclusive && (outcome.Verdict != pool.VerdictPass || p.TrustL1) {
			effect, _ := p.Pool.ApplyProbe(entry.ID, outcome)
			refund()
			return fill(res, outcome, effect), effect, ""
		}
	}

	if !p.hasLevel(LevelL2) {
		refund()
		return res, pool.Effect{}, "level"
	}

	if !l2Allowed {
		refund()
		return res, pool.Effect{}, "budget"
	}

	// The slot reserved by the caller is now spent for real.
	outcome := p.probeL2(ctx, entry, p.clock())
	effect, _ := p.Pool.ApplyProbe(entry.ID, outcome)
	return fill(res, outcome, effect), effect, ""
}

func fill(res Result, o pool.Outcome, effect pool.Effect) Result {
	res.Level = o.Level
	res.Verdict = o.Verdict
	res.State = effect.State
	res.LatencyMS = o.LatencyMS
	res.HTTPStatus = o.HTTPStatus
	res.Error = o.Error
	res.Evidence = o.Evidence
	return res
}

// checkMetadata is L0: it only rejects entries that cannot be used at all, and
// records which optional fields are missing so the gap is visible (FR-3.1).
func checkMetadata(entry pool.Entry, now time.Time) (pool.Outcome, bool) {
	if entry.ModelID == "" || entry.Source.ID == "" {
		return pool.Outcome{
			At: now, Verdict: pool.VerdictFail,
			Error: "entry is missing a model id or source id", Evidence: "L0 structural",
		}, false
	}

	var missing []string
	if entry.ContextLength <= 0 {
		missing = append(missing, "context_length")
	}
	if entry.Created == 0 {
		missing = append(missing, "created")
	}
	if entry.FreeEvidence == "" {
		missing = append(missing, "free_evidence")
	}

	evidence := "metadata complete"
	if len(missing) > 0 {
		evidence = "missing " + strings.Join(missing, ",")
	}
	return pool.Outcome{At: now, Verdict: pool.VerdictPass, Evidence: evidence}, true
}

// probeL1 asks the relay for endpoint statistics, which costs no request quota.
// It returns inconclusive=true when the relay has no such data.
func (p *Prober) probeL1(ctx context.Context, entry pool.Entry) (pool.Outcome, bool) {
	src, ok := p.Registry.Get(entry.Source.ID)
	if !ok {
		return pool.Outcome{}, true
	}

	// Only relays that publish endpoint statistics have a free L1 probe
	// (FR-3.1). For the rest this returns inconclusive immediately, so the entry
	// falls through to the paid L2 probe instead of failing on a 404.
	provider := catalog.ProviderFor(catalog.KindForType(src.Type), catalog.Options{
		BaseURL: src.BaseURL,
		APIKey:  src.PrimaryKey(),
		HTTP:    p.HTTPClient,
	})
	endpointer, ok := provider.(catalog.Endpointer)
	if !ok {
		return pool.Outcome{}, true
	}

	ctx, cancel := context.WithTimeout(ctx, p.timeout())
	defer cancel()

	start := p.clock()
	stats, err := endpointer.ListEndpoints(ctx, entry.ModelID)
	outcome := pool.Outcome{
		At:        p.clock(),
		Level:     LevelL1,
		LatencyMS: p.clock().Sub(start).Milliseconds(),
	}
	switch {
	case errors.Is(err, catalog.ErrEndpointsUnsupported):
		outcome.Verdict = pool.VerdictSkipped
		outcome.Evidence = "relay has no endpoint statistics"
		return outcome, true
	case err != nil:
		outcome.Verdict = ClassifyTransportError(err)
		outcome.Error = err.Error()
		return outcome, false
	}

	if healthy, evidence := stats.Healthy(); healthy {
		outcome.Verdict = pool.VerdictPass
		outcome.Evidence = evidence
		return outcome, false
	} else {
		// No traffic recorded is inconclusive, not unhealthy: a brand-new free
		// model legitimately has no uptime yet.
		outcome.Verdict = pool.VerdictSkipped
		outcome.Evidence = evidence
		return outcome, true
	}
}

// probeL2 performs the minimal chat request: one token, one user message.
func (p *Prober) probeL2(ctx context.Context, entry pool.Entry, now time.Time) pool.Outcome {
	outcome := pool.Outcome{At: now, Level: LevelL2}

	body, _ := json.Marshal(map[string]any{
		"model":      entry.ModelID,
		"max_tokens": 1,
		"stream":     false,
		"messages":   []map[string]string{{"role": "user", "content": "ping"}},
	})

	ctx, cancel := context.WithTimeout(ctx, p.timeout())
	defer cancel()

	start := p.clock()
	resp, err := p.Registry.Do(ctx, entry.Source.ID, "/chat/completions", body, nil)
	outcome.LatencyMS = p.clock().Sub(start).Milliseconds()
	if err != nil {
		outcome.Verdict = ClassifyTransportError(err)
		outcome.Error = err.Error()
		return outcome
	}
	defer resp.Body.Close()

	outcome.HTTPStatus = resp.StatusCode
	outcome.Verdict = ClassifyStatus(resp.StatusCode)

	if resp.StatusCode == http.StatusTooManyRequests {
		if ra := parseRetryAfter(resp); ra > 0 {
			outcome.RetryAfter = ra
		}
	}

	if outcome.Verdict == pool.VerdictPass {
		outcome.ReturnedModel, outcome.Evidence = inspectCompletion(resp.Body)
		return outcome
	}

	outcome.Error = readError(resp.Body)
	return outcome
}

// inspectCompletion pulls the served model name out of a 200 response. A
// response that is not parseable is still a pass: the model answered.
func inspectCompletion(body io.Reader) (returnedModel, evidence string) {
	raw, err := io.ReadAll(io.LimitReader(body, 64<<10))
	if err != nil {
		return "", "200 but the body could not be read"
	}
	var out struct {
		Model   string `json:"model"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", "200 with a non-JSON body"
	}
	evidence = fmt.Sprintf("200, %d choice(s)", len(out.Choices))
	if len(out.Choices) > 0 && out.Choices[0].FinishReason != "" {
		evidence += ", finish_reason=" + out.Choices[0].FinishReason
	}
	return out.Model, evidence
}

func readError(body io.Reader) string {
	raw, err := io.ReadAll(io.LimitReader(body, 4096))
	if err != nil {
		return ""
	}
	s := strings.TrimSpace(string(raw))
	// Relays wrap errors in a JSON envelope; keep the raw text but bound it.
	if len(s) > 500 {
		s = s[:500] + "…"
	}
	return s
}

// parseRetryAfter reads Retry-After in seconds (the form the probes need).
func parseRetryAfter(resp *http.Response) time.Duration {
	v := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if v == "" {
		return 0
	}
	secs, err := time.ParseDuration(v + "s")
	if err != nil {
		if t, perr := http.ParseTime(v); perr == nil {
			if d := time.Until(t); d > 0 {
				return d
			}
		}
		return 0
	}
	return secs
}
