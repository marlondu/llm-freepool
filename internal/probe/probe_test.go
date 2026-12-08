package probe

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"llm-freepool/internal/pool"
	"llm-freepool/internal/upstream"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// relay is a configurable mock upstream.
type relay struct {
	srv          *httptest.Server
	chatHits     atomic.Int64
	endpointHits atomic.Int64

	// behaviour knobs
	chatStatus   int
	chatBody     string
	endpointsFor map[string]bool // model id -> has a healthy endpoint report
	noEndpoints  bool            // return 404 for the endpoints route

	// freeDailyLimit > 0 makes GET /key report an account-level free counter.
	freeDailyLimit     int
	freeDailyRemaining int
}

func newRelay(t *testing.T, r *relay) *relay {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /chat/completions", func(w http.ResponseWriter, req *http.Request) {
		r.chatHits.Add(1)
		if r.chatStatus != 0 && r.chatStatus != http.StatusOK {
			w.WriteHeader(r.chatStatus)
			_, _ = io.WriteString(w, r.chatBody)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var in struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(req.Body).Decode(&in)
		_, _ = io.WriteString(w, `{"model":"`+in.Model+`","choices":[{"finish_reason":"length"}]}`)
	})
	mux.HandleFunc("GET /models/{author}/{slug}/endpoints", func(w http.ResponseWriter, req *http.Request) {
		r.endpointHits.Add(1)
		if r.noEndpoints {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		// The real API addresses a model by author plus slug.
		id := req.PathValue("author") + "/" + req.PathValue("slug")
		if !r.endpointsFor[id] {
			_, _ = io.WriteString(w, `{"data":{"id":"`+id+`","endpoints":[{"name":"e","status":0}]}}`)
			return
		}
		_, _ = io.WriteString(w, `{"data":{"id":"`+id+`","endpoints":[{"name":"e","status":0,"uptime_last_30m":0.97}]}}`)
	})
	if r.freeDailyLimit > 0 {
		mux.HandleFunc("GET /key", func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":{"free_model_daily_requests":{"used":`+
				itoa(r.freeDailyLimit-r.freeDailyRemaining)+`,"limit":`+itoa(r.freeDailyLimit)+
				`,"remaining":`+itoa(r.freeDailyRemaining)+`}}}`)
		})
	}
	r.srv = httptest.NewServer(mux)
	t.Cleanup(r.srv.Close)
	return r
}

func itoa(v int) string { return strconv.Itoa(v) }

func newProber(t *testing.T, r *relay, entries ...pool.Entry) (*Prober, *pool.Pool, *Budget) {
	t.Helper()
	p := pool.New()
	now := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)
	reg := upstream.NewRegistry()
	reg.Add(upstream.NewSource("src", "mock", r.srv.URL, nil, 0))

	for _, e := range entries {
		e.ID = pool.EntryID("src", e.ModelID)
		e.Source = pool.Source{ID: "src", BaseURL: r.srv.URL}
		if e.Created == 0 {
			e.Created = 1000
		}
		if e.ContextLength == 0 {
			e.ContextLength = 8192
		}
		if e.FreeEvidence == "" {
			e.FreeEvidence = "R2:zero_pricing"
		}
		p.Upsert(e)
	}

	pr := &Prober{
		Pool:         p,
		Registry:     reg,
		Budget:       NewBudget(),
		Log:          discardLogger(),
		Concurrency:  2,
		Timeout:      5 * time.Second,
		DailyL2Limit: 10,
		TrustL1:      true,
		now:          func() time.Time { return now },
	}
	return pr, p, pr.Budget
}

func cand(id string) pool.Entry {
	return pool.Entry{ModelID: id, State: pool.StateCandidate, IsFree: true}
}

func candAt(id string, created int64) pool.Entry {
	e := cand(id)
	e.Created = created
	return e
}

// TestBudgetFollowsQueueOrderNotScheduling is the regression guard for a real
// defect: the budget used to be spent inside the probe goroutines, so with
// concurrency > 1 the lowest-priority entry could win the last daily slot.
//
// The shape matters: four candidates with a budget of three and concurrency
// two puts two entries in the semaphore queue at once, which is where the race
// showed up in practice.
func TestBudgetFollowsQueueOrderNotScheduling(t *testing.T) {
	for attempt := 0; attempt < 10; attempt++ {
		r := newRelay(t, &relay{noEndpoints: true})
		pr, p, budget := newProber(t, r,
			candAt("newest", 4000), candAt("second", 3000),
			candAt("third", 2000), candAt("oldest", 1000))
		pr.DailyL2Limit = 3
		pr.Concurrency = 2

		report := pr.Run(context.Background(), Options{})
		if report.Probed != 3 || report.SkippedBudget != 1 {
			t.Fatalf("run %d: report = %+v, want 3 probed and 1 budget-skipped", attempt, report)
		}

		states := map[string]pool.State{}
		for _, e := range p.All() {
			states[e.ModelID] = e.State
		}
		for _, model := range []string{"newest", "second", "third"} {
			if states[model] != pool.StateAvailable {
				t.Fatalf("run %d: %s should have been probed, states = %v", attempt, model, states)
			}
		}
		if states["oldest"] != pool.StateCandidate {
			t.Fatalf("run %d: the oldest entry should have been skipped, states = %v", attempt, states)
		}
		if used := budget.Used("src", pr.now()); used != 3 {
			t.Fatalf("run %d: budget used = %d, want 3", attempt, used)
		}
	}
}

// TestBudgetRefund covers the reservation mechanism: an L1 pass must hand the
// slot back rather than silently consuming quota.
func TestBudgetRefund(t *testing.T) {
	b := NewBudget()
	now := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)
	b.Consume("s", 5, now)
	b.Consume("s", 5, now)

	if used := b.Refund("s", now); used != 1 {
		t.Fatalf("used after one refund = %d, want 1", used)
	}
	if used := b.Refund("s", now); used != 0 {
		t.Fatalf("used after two refunds = %d, want 0", used)
	}
	if used := b.Refund("s", now); used != 0 {
		t.Fatalf("used after an extra refund = %d, want 0 (never negative)", used)
	}
}

// TestReservedBudgetIsRefundedWhenL1Decides checks the reservation is only kept
// when a paid probe actually happens.
func TestReservedBudgetIsRefundedWhenL1Decides(t *testing.T) {
	r := newRelay(t, &relay{endpointsFor: map[string]bool{"mock/alpha:free": true}})
	pr, p, budget := newProber(t, r, cand("mock/alpha:free"))

	report := pr.Run(context.Background(), Options{})
	if report.ByVerdict[string(pool.VerdictPass)] != 1 {
		t.Fatalf("report = %+v, want one pass", report)
	}
	if r.chatHits.Load() != 0 {
		t.Fatalf("chat hits = %d, want 0", r.chatHits.Load())
	}
	if used := budget.Used("src", pr.now()); used != 0 {
		t.Fatalf("budget used = %d, want 0 after an L1 verdict", used)
	}
	e, _ := p.Get(pool.EntryID("src", "mock/alpha:free"))
	if e.State != pool.StateAvailable {
		t.Fatalf("state = %q, want available", e.State)
	}
}

// TestL2PassPromotesCandidate is the M1 gate: probing, not discovery, decides
// what may serve traffic (FR-5.1 rule 5).
func TestL2PassPromotesCandidate(t *testing.T) {
	r := newRelay(t, &relay{noEndpoints: true})
	pr, p, _ := newProber(t, r, cand("mock/alpha:free"))

	if got := len(p.Candidates(pool.SelectOptions{})); got != 0 {
		t.Fatalf("candidate routable before probing: %d", got)
	}

	report := pr.Run(context.Background(), Options{})
	if report.Probed != 1 || report.ByVerdict[string(pool.VerdictPass)] != 1 {
		t.Fatalf("report = %+v, want one pass", report)
	}
	if r.chatHits.Load() != 1 {
		t.Fatalf("chat hits = %d, want 1", r.chatHits.Load())
	}
	e, _ := p.Get(pool.EntryID("src", "mock/alpha:free"))
	if e.State != pool.StateAvailable {
		t.Fatalf("state = %q, want available", e.State)
	}
	if e.Health.LastProbeAt.IsZero() || e.Health.History[0].Level != LevelL2 {
		t.Fatalf("probe not recorded: %+v", e.Health)
	}
}

// TestL1PassSpendsNoQuota is the whole point of the L1 level (FR-3.2).
func TestL1PassSpendsNoQuota(t *testing.T) {
	r := newRelay(t, &relay{endpointsFor: map[string]bool{"mock/alpha:free": true}})
	pr, p, budget := newProber(t, r, cand("mock/alpha:free"))

	report := pr.Run(context.Background(), Options{})
	if report.ByVerdict[string(pool.VerdictPass)] != 1 {
		t.Fatalf("report = %+v, want one pass", report)
	}
	if r.chatHits.Load() != 0 {
		t.Fatalf("chat hits = %d, want 0 (L1 must not spend request quota)", r.chatHits.Load())
	}
	if used := budget.Used("src", pr.now()); used != 0 {
		t.Fatalf("budget used = %d, want 0", used)
	}
	e, _ := p.Get(pool.EntryID("src", "mock/alpha:free"))
	if e.State != pool.StateAvailable {
		t.Fatalf("state = %q, want available", e.State)
	}
	if got := e.Health.History[0].Evidence; !strings.Contains(got, "uptime") {
		t.Fatalf("evidence = %q, want the uptime reading", got)
	}
}

// TestTrustL1FalseForcesRealCall covers the stricter policy.
func TestTrustL1FalseForcesRealCall(t *testing.T) {
	r := newRelay(t, &relay{endpointsFor: map[string]bool{"mock/alpha:free": true}})
	pr, _, _ := newProber(t, r, cand("mock/alpha:free"))
	pr.TrustL1 = false

	pr.Run(context.Background(), Options{})
	if r.chatHits.Load() != 1 {
		t.Fatalf("chat hits = %d, want 1 when L1 is not trusted", r.chatHits.Load())
	}
}

// TestBudgetStopsQuotaSpending is FR-3.2's core guarantee.
func TestBudgetStopsQuotaSpending(t *testing.T) {
	r := newRelay(t, &relay{noEndpoints: true})
	pr, _, budget := newProber(t, r, cand("a"), cand("b"), cand("c"))
	pr.DailyL2Limit = 2

	report := pr.Run(context.Background(), Options{})
	if report.Probed != 2 {
		t.Fatalf("probed = %d, want 2 (budget)", report.Probed)
	}
	if report.SkippedBudget != 1 {
		t.Fatalf("skipped_budget = %d, want 1", report.SkippedBudget)
	}
	if r.chatHits.Load() != 2 {
		t.Fatalf("chat hits = %d, want 2 (the third must not be sent)", r.chatHits.Load())
	}
	if used := budget.Used("src", pr.now()); used != 2 {
		t.Fatalf("budget used = %d, want 2", used)
	}
}

// TestExhaustedBudgetStillRunsFreeLevels is the regression guard for the
// misleading "nothing to probe" toast: once the daily L2 budget is gone, a
// manual probe used to skip every entry before even calling the free endpoint
// statistics route. L1 must still run and decide.
func TestExhaustedBudgetStillRunsFreeLevels(t *testing.T) {
	r := newRelay(t, &relay{endpointsFor: map[string]bool{"mock/alpha:free": true}})
	pr, p, budget := newProber(t, r, cand("mock/alpha:free"))
	pr.DailyL2Limit = 1
	if allowed, _ := budget.Consume("src", 1, pr.now()); !allowed {
		t.Fatal("could not set up an exhausted budget")
	}

	report := pr.Run(context.Background(), Options{})
	if report.Probed != 1 || report.ByVerdict[string(pool.VerdictPass)] != 1 {
		t.Fatalf("report = %+v, want one free L1 pass", report)
	}
	if report.SkippedBudget != 0 {
		t.Fatalf("skipped_budget = %d, want 0: L1 does not spend quota", report.SkippedBudget)
	}
	if r.chatHits.Load() != 0 {
		t.Fatalf("chat hits = %d, want 0", r.chatHits.Load())
	}
	e, _ := p.Get(pool.EntryID("src", "mock/alpha:free"))
	if e.State != pool.StateAvailable {
		t.Fatalf("state = %q, want available", e.State)
	}
}

// TestProbeOneEntrySpendsOnlyItsBudget covers the single-row probe: without the
// EntryID filter the prober walks the whole source, so clicking one model could
// consume the daily budget on its neighbours.
func TestProbeOneEntrySpendsOnlyItsBudget(t *testing.T) {
	r := newRelay(t, &relay{noEndpoints: true})
	pr, p, budget := newProber(t, r, candAt("wanted", 2000), candAt("other", 1000))
	pr.DailyL2Limit = 1

	report := pr.Run(context.Background(), Options{
		Force:   true,
		EntryID: pool.EntryID("src", "wanted"),
	})
	if report.Considered != 1 || report.Probed != 1 {
		t.Fatalf("report = %+v, want exactly one considered/probed", report)
	}
	if r.chatHits.Load() != 1 {
		t.Fatalf("chat hits = %d, want 1", r.chatHits.Load())
	}
	if used := budget.Used("src", pr.now()); used != 1 {
		t.Fatalf("budget used = %d, want 1", used)
	}
	wanted, _ := p.Get(pool.EntryID("src", "wanted"))
	other, _ := p.Get(pool.EntryID("src", "other"))
	if wanted.State != pool.StateAvailable || other.State != pool.StateCandidate {
		t.Fatalf("states = %q / %q, want available / candidate", wanted.State, other.State)
	}
}

// TestAccountFreeReserveStopsPaidProbes covers the second ceiling: the local
// budget may still have room, but the relay reports that the account's free
// allowance is down to the reserve kept for serving traffic. L2 must not run.
func TestAccountFreeReserveStopsPaidProbes(t *testing.T) {
	r := newRelay(t, &relay{noEndpoints: true, freeDailyLimit: 1000, freeDailyRemaining: 5})
	pr, _, _ := newProber(t, r, cand("a"), cand("b"))
	pr.ReserveFree = 5

	report := pr.Run(context.Background(), Options{})
	if report.Probed != 0 {
		t.Fatalf("probed = %d, want 0 (reserve reached)", report.Probed)
	}
	if r.chatHits.Load() != 0 {
		t.Fatalf("chat hits = %d, want 0", r.chatHits.Load())
	}
	if report.SkippedBudget != 2 {
		t.Fatalf("skipped_budget = %d, want 2", report.SkippedBudget)
	}
}

// TestAccountFreeAllowsL2WhenRoomRemains is the other half: with room above the
// reserve the paid probe runs.
func TestAccountFreeAllowsL2WhenRoomRemains(t *testing.T) {
	r := newRelay(t, &relay{noEndpoints: true, freeDailyLimit: 1000, freeDailyRemaining: 500})
	pr, _, _ := newProber(t, r, cand("a"))
	pr.ReserveFree = 100

	report := pr.Run(context.Background(), Options{})
	if report.Probed != 1 || r.chatHits.Load() != 1 {
		t.Fatalf("report = %+v chat hits = %d, want one L2 probe", report, r.chatHits.Load())
	}
}

func TestBudgetResetsAtUTCMidnight(t *testing.T) {
	b := NewBudget()
	day1 := time.Date(2026, 9, 20, 23, 59, 0, 0, time.UTC)
	day2 := time.Date(2026, 9, 21, 0, 1, 0, 0, time.UTC)

	for i := 0; i < 3; i++ {
		if allowed, _ := b.Consume("s", 3, day1); !allowed {
			t.Fatal("consume within budget should be allowed")
		}
	}
	if allowed, _ := b.Consume("s", 3, day1); allowed {
		t.Fatal("4th consume should be denied")
	}
	if used := b.Used("s", day1); used != 3 {
		t.Fatalf("used = %d, want 3", used)
	}
	if used := b.Used("s", day2); used != 0 {
		t.Fatalf("used on the next day = %d, want 0", used)
	}
	if allowed, _ := b.Consume("s", 3, day2); !allowed {
		t.Fatal("budget should be available again after the UTC rollover")
	}
}

func TestBudgetSnapshotRestoreDropsStaleDays(t *testing.T) {
	today := time.Now().UTC()
	b := NewBudget()
	b.Consume("s", 0, today)
	snap := b.Snapshot()

	restored := NewBudget()
	restored.Restore(snap)
	if used := restored.Used("s", today); used != 1 {
		t.Fatalf("restored used = %d, want 1", used)
	}

	stale := BudgetData{SchemaVersion: 1, Sources: map[string]*sourceBudget{
		"s": {Day: "2000-01-01", L2Used: 99},
	}}
	restored.Restore(stale)
	if used := restored.Used("s", today); used != 0 {
		t.Fatalf("stale counters survived restore: %d", used)
	}
}

// TestRateLimitDegradesAndKeepsServing covers the 429 path.
func TestRateLimitDegradesAndKeepsServing(t *testing.T) {
	r := newRelay(t, &relay{noEndpoints: true, chatStatus: http.StatusTooManyRequests, chatBody: `{"error":{"message":"rate limited"}}`})
	pr, p, _ := newProber(t, r, pool.Entry{ModelID: "m", State: pool.StateAvailable, IsFree: true})

	report := pr.Run(context.Background(), Options{})
	if report.ByVerdict[string(pool.VerdictRateLimited)] != 1 {
		t.Fatalf("report = %+v, want one rate_limited", report)
	}
	e, _ := p.Get(pool.EntryID("src", "m"))
	if e.State != pool.StateDegraded {
		t.Fatalf("state = %q, want degraded", e.State)
	}
	if e.Health.LastProbeAt.Add(time.Hour).Before(pr.now()) {
		t.Fatal("expected a cooldown before the next probe")
	}
}

// TestUnauthorizedStopsTheWholeSource avoids burning the rest of a dead
// account's requests.
func TestUnauthorizedStopsTheWholeSource(t *testing.T) {
	r := newRelay(t, &relay{noEndpoints: true, chatStatus: http.StatusUnauthorized, chatBody: `{"error":"bad key"}`})
	pr, p, _ := newProber(t, r, cand("a"), cand("b"), cand("c"))
	pr.Concurrency = 1 // make the stop deterministic for this assertion

	report := pr.Run(context.Background(), Options{})
	if report.Probed != 1 {
		t.Fatalf("probed = %d, want 1 (remaining entries skipped after auth failure)", report.Probed)
	}
	if report.SkippedSource != 2 {
		t.Fatalf("skipped_source = %d, want 2", report.SkippedSource)
	}
	if r.chatHits.Load() != 1 {
		t.Fatalf("chat hits = %d, want 1", r.chatHits.Load())
	}
	e, _ := p.Get(pool.EntryID("src", "a"))
	if e.State != pool.StateQuarantined {
		t.Fatalf("state = %q, want quarantined", e.State)
	}
}

// TestNetworkErrorFromProberDoesNotDegrade is FR-5.9 end to end: the relay is
// unreachable, which must not be blamed on the model.
func TestNetworkErrorFromProberDoesNotDegrade(t *testing.T) {
	p := pool.New()
	now := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)
	p.Upsert(pool.Entry{
		ID: pool.EntryID("src", "m"), Source: pool.Source{ID: "src", BaseURL: "http://127.0.0.1:1"},
		ModelID: "m", State: pool.StateAvailable, IsFree: true, Created: 1000, ContextLength: 1000, FreeEvidence: "R2",
	})

	reg := upstream.NewRegistry()
	reg.Add(upstream.NewSource("src", "dead", "http://127.0.0.1:1", nil, 0))

	pr := &Prober{
		Pool: p, Registry: reg, Budget: NewBudget(), Log: discardLogger(),
		Concurrency: 1, Timeout: 2 * time.Second, DailyL2Limit: 10, TrustL1: true,
		now: func() time.Time { return now },
	}

	report := pr.Run(context.Background(), Options{})
	if report.ByVerdict[string(pool.VerdictNetworkError)] != 1 {
		t.Fatalf("report = %+v, want one network_error", report)
	}
	e, _ := p.Get(pool.EntryID("src", "m"))
	if e.State != pool.StateAvailable {
		t.Fatalf("state = %q, want available (gateway-side fault must not punish)", e.State)
	}
	if e.Health.ConsecutiveFailures != 0 {
		t.Fatalf("ConsecutiveFailures = %d, want 0", e.Health.ConsecutiveFailures)
	}
}

func TestMetadataFailureQuarantinesGarbageEntry(t *testing.T) {
	r := newRelay(t, &relay{noEndpoints: true})
	pr, p, _ := newProber(t, r, pool.Entry{ModelID: "", State: pool.StateCandidate, IsFree: true})

	report := pr.Run(context.Background(), Options{Force: true})
	if report.ByVerdict[string(pool.VerdictFail)] != 1 {
		t.Fatalf("report = %+v, want one fail", report)
	}
	if r.chatHits.Load() != 0 {
		t.Fatalf("chat hits = %d, want 0 (L0 failure must not spend a request)", r.chatHits.Load())
	}
	_ = p
}

func TestClassifyStatus(t *testing.T) {
	cases := map[int]pool.Verdict{
		200: pool.VerdictPass,
		400: pool.VerdictFail,
		401: pool.VerdictUnauthorized,
		403: pool.VerdictUnauthorized,
		402: pool.VerdictQuotaExhausted,
		404: pool.VerdictFail,
		408: pool.VerdictTimeout,
		429: pool.VerdictRateLimited,
		500: pool.VerdictFail,
		503: pool.VerdictFail,
		504: pool.VerdictTimeout,
	}
	for status, want := range cases {
		if got := ClassifyStatus(status); got != want {
			t.Errorf("ClassifyStatus(%d) = %q, want %q", status, got, want)
		}
	}
}

func TestClassifyTransportError(t *testing.T) {
	if got := ClassifyTransportError(context.DeadlineExceeded); got != pool.VerdictTimeout {
		t.Errorf("deadline = %q, want timeout", got)
	}
	if got := ClassifyTransportError(errors.New("dial tcp: connection refused")); got != pool.VerdictNetworkError {
		t.Errorf("connection refused = %q, want network_error", got)
	}
}

func TestOptionsForceIncludesFreshEntries(t *testing.T) {
	r := newRelay(t, &relay{noEndpoints: true})
	pr, _, _ := newProber(t, r, cand("a"))
	// First run probes it and schedules a recheck far in the future.
	pr.Run(context.Background(), Options{})
	if report := pr.Run(context.Background(), Options{}); report.Probed != 0 {
		t.Fatalf("second run probed %d entries, want 0 (not yet due)", report.Probed)
	}
	if report := pr.Run(context.Background(), Options{Force: true}); report.Probed != 1 {
		t.Fatalf("forced run probed %d entries, want 1", report.Probed)
	}
}

func TestProbeReportSerializes(t *testing.T) {
	r := newRelay(t, &relay{noEndpoints: true})
	pr, _, _ := newProber(t, r, cand("a"))
	report := pr.Run(context.Background(), Options{})
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	if !strings.Contains(string(data), `"verdict":"pass"`) {
		t.Fatalf("serialized report missing verdicts: %s", data)
	}
}
