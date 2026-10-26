// Package metrics exposes Prometheus text metrics without pulling in a client
// library (FR-11.2). Everything is computed on scrape, so the hot path only
// pays for a mutex-guarded counter bump.
package metrics

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"llm-api-gateway/internal/pool"
)

// buckets are the request-latency histogram bounds in seconds.
var buckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}

type counters map[string]float64

// Registry collects gateway metrics.
type Registry struct {
	mu sync.Mutex

	requests    counters // key: protocol|status_class
	durations   counters // key: protocol|le
	durationSum counters
	durationCnt counters

	probes   counters // key: verdict
	attempts counters // key: protocol|outcome

	inFlight int64
	started  time.Time

	// poolStats and sourceStats are supplied by the wiring so the scrape
	// reflects live state rather than a copy.
	poolStats   func() map[pool.State]int
	sourceStats func() []pool.SourceHealth
	keyCount    func() int
}

// New returns an empty registry.
func New() *Registry {
	return &Registry{
		requests:    counters{},
		durations:   counters{},
		durationSum: counters{},
		durationCnt: counters{},
		probes:      counters{},
		attempts:    counters{},
		started:     time.Now(),
	}
}

// SetStateSources installs the live-state callbacks used at scrape time.
func (r *Registry) SetStateSources(poolStats func() map[pool.State]int, sources func() []pool.SourceHealth, keys func() int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.poolStats = poolStats
	r.sourceStats = sources
	r.keyCount = keys
}

// InFlight tracks concurrent requests.
func (r *Registry) InFlight(delta int64) {
	r.mu.Lock()
	r.inFlight += delta
	r.mu.Unlock()
}

// ObserveRequest records one finished client request.
func (r *Registry) ObserveRequest(protocol string, status int, seconds float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests[protocol+"|"+statusClass(status)]++
	r.durationSum[protocol] += seconds
	r.durationCnt[protocol]++
	for _, b := range buckets {
		if seconds <= b {
			r.durations[protocol+"|"+formatFloat(b)]++
		}
	}
}

// ObserveProbe records one probe result (FR-11.2).
func (r *Registry) ObserveProbe(verdict string) {
	r.mu.Lock()
	r.probes[verdict]++
	r.mu.Unlock()
}

// ObserveAttempt records how an upstream attempt ended.
func (r *Registry) ObserveAttempt(protocol, outcome string) {
	r.mu.Lock()
	r.attempts[protocol+"|"+outcome]++
	r.mu.Unlock()
}

// Handler serves the Prometheus text exposition format.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = io.WriteString(w, r.Render())
	})
}

// Render builds the exposition body.
func (r *Registry) Render() string {
	r.mu.Lock()
	requests := copyCounters(r.requests)
	durations := copyCounters(r.durations)
	durSum := copyCounters(r.durationSum)
	durCnt := copyCounters(r.durationCnt)
	probes := copyCounters(r.probes)
	attempts := copyCounters(r.attempts)
	inFlight := r.inFlight
	started := r.started
	poolStats, sourceStats, keyCount := r.poolStats, r.sourceStats, r.keyCount
	r.mu.Unlock()

	var b strings.Builder

	b.WriteString("# HELP gateway_uptime_seconds Seconds since the gateway started.\n")
	b.WriteString("# TYPE gateway_uptime_seconds gauge\n")
	fmt.Fprintf(&b, "gateway_uptime_seconds %.3f\n", time.Since(started).Seconds())

	b.WriteString("# HELP gateway_requests_total Client requests by protocol and status class.\n")
	b.WriteString("# TYPE gateway_requests_total counter\n")
	for _, key := range sortedKeys(requests) {
		protocol, status := split2(key)
		fmt.Fprintf(&b, "gateway_requests_total{protocol=%q,status=%q} %s\n",
			protocol, status, formatFloat(requests[key]))
	}

	b.WriteString("# HELP gateway_requests_in_flight Requests currently being served.\n")
	b.WriteString("# TYPE gateway_requests_in_flight gauge\n")
	fmt.Fprintf(&b, "gateway_requests_in_flight %d\n", inFlight)

	b.WriteString("# HELP gateway_request_duration_seconds Request duration in seconds.\n")
	b.WriteString("# TYPE gateway_request_duration_seconds histogram\n")
	for _, protocol := range protocols(durCnt) {
		for _, bucket := range buckets {
			key := protocol + "|" + formatFloat(bucket)
			fmt.Fprintf(&b, "gateway_request_duration_seconds_bucket{protocol=%q,le=%q} %s\n",
				protocol, formatFloat(bucket), formatFloat(durations[key]))
		}
		fmt.Fprintf(&b, "gateway_request_duration_seconds_bucket{protocol=%q,le=\"+Inf\"} %s\n",
			protocol, formatFloat(durCnt[protocol]))
		fmt.Fprintf(&b, "gateway_request_duration_seconds_sum{protocol=%q} %s\n", protocol, formatFloat(durSum[protocol]))
		fmt.Fprintf(&b, "gateway_request_duration_seconds_count{protocol=%q} %s\n", protocol, formatFloat(durCnt[protocol]))
	}

	b.WriteString("# HELP gateway_upstream_attempts_total Upstream attempts by protocol and outcome.\n")
	b.WriteString("# TYPE gateway_upstream_attempts_total counter\n")
	for _, key := range sortedKeys(attempts) {
		protocol, outcome := split2(key)
		fmt.Fprintf(&b, "gateway_upstream_attempts_total{protocol=%q,outcome=%q} %s\n",
			protocol, outcome, formatFloat(attempts[key]))
	}

	b.WriteString("# HELP gateway_probes_total Probes by verdict.\n")
	b.WriteString("# TYPE gateway_probes_total counter\n")
	for _, key := range sortedKeys(probes) {
		fmt.Fprintf(&b, "gateway_probes_total{verdict=%q} %s\n", key, formatFloat(probes[key]))
	}

	if poolStats != nil {
		b.WriteString("# HELP gateway_pool_entries Model pool entries by state.\n")
		b.WriteString("# TYPE gateway_pool_entries gauge\n")
		counts := poolStats()
		states := make([]string, 0, len(counts))
		for state := range counts {
			states = append(states, string(state))
		}
		sort.Strings(states)
		for _, state := range states {
			fmt.Fprintf(&b, "gateway_pool_entries{state=%q} %d\n", state, counts[pool.State(state)])
		}
	}
	if sourceStats != nil {
		b.WriteString("# HELP gateway_source_requests_total Requests observed per source.\n")
		b.WriteString("# TYPE gateway_source_requests_total counter\n")
		b.WriteString("# HELP gateway_source_error_rate Observed error rate per source.\n")
		b.WriteString("# TYPE gateway_source_error_rate gauge\n")
		for _, h := range sourceStats() {
			fmt.Fprintf(&b, "gateway_source_requests_total{source=%q,result=\"success\"} %d\n", h.SourceID, h.Success)
			fmt.Fprintf(&b, "gateway_source_requests_total{source=%q,result=\"failure\"} %d\n", h.SourceID, h.Failures)
			fmt.Fprintf(&b, "gateway_source_error_rate{source=%q} %s\n", h.SourceID, formatFloat(h.ErrorRate))
		}
	}
	if keyCount != nil {
		b.WriteString("# HELP gateway_api_keys Number of configured client keys.\n")
		b.WriteString("# TYPE gateway_api_keys gauge\n")
		fmt.Fprintf(&b, "gateway_api_keys %d\n", keyCount())
	}

	return b.String()
}

func copyCounters(src counters) counters {
	out := make(counters, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func sortedKeys(m counters) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// protocols lists the protocols present in a counter set.
func protocols(m counters) []string {
	seen := map[string]bool{}
	var out []string
	for key := range m {
		protocol, _ := split2(key)
		if !seen[protocol] {
			seen[protocol] = true
			out = append(out, protocol)
		}
	}
	sort.Strings(out)
	return out
}

func split2(key string) (string, string) {
	parts := strings.SplitN(key, "|", 2)
	if len(parts) == 2 {
		return parts[0], parts[1]
	}
	return key, ""
}

func statusClass(status int) string {
	return strconv.Itoa(status/100) + "xx"
}

func formatFloat(f float64) string {
	return strconv.FormatFloat(f, 'g', -1, 64)
}
