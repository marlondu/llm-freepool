package metrics

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"llm-api-gateway/internal/pool"
)

func scrape(t *testing.T, r *Registry) string {
	t.Helper()
	srv := httptest.NewServer(r.Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("scrape: %v", err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("Content-Type = %q, want text/plain exposition", ct)
	}
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

func TestRenderCountersAndHistogram(t *testing.T) {
	r := New()
	r.InFlight(1)
	r.ObserveRequest("openai", 200, 0.12)
	r.ObserveRequest("openai", 502, 1.4)
	r.ObserveRequest("anthropic", 200, 0.3)
	r.ObserveAttempt("openai", "success")
	r.ObserveAttempt("openai", "rate_limited")
	r.ObserveProbe("pass")
	r.ObserveProbe("rate_limited")

	body := scrape(t, r)

	for _, want := range []string{
		`gateway_requests_total{protocol="openai",status="2xx"} 1`,
		`gateway_requests_total{protocol="openai",status="5xx"} 1`,
		`gateway_requests_total{protocol="anthropic",status="2xx"} 1`,
		`gateway_requests_in_flight 1`,
		`gateway_upstream_attempts_total{protocol="openai",outcome="rate_limited"} 1`,
		`gateway_probes_total{verdict="pass"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("exposition is missing %q\n%s", want, body)
		}
	}

	// Histogram buckets must be cumulative: 0.12s falls in every bucket >= 0.25
	// and in the +Inf bucket, and the count must match the observations.
	if !strings.Contains(body, `gateway_request_duration_seconds_bucket{protocol="openai",le="0.25"} 1`) {
		t.Errorf("histogram bucket missing or not cumulative\n%s", body)
	}
	if !strings.Contains(body, `gateway_request_duration_seconds_count{protocol="openai"} 2`) {
		t.Errorf("histogram count missing\n%s", body)
	}
	if !strings.Contains(body, `gateway_request_duration_seconds_bucket{protocol="openai",le="+Inf"} 2`) {
		t.Errorf("histogram +Inf bucket missing\n%s", body)
	}
}

func TestRenderLiveState(t *testing.T) {
	r := New()
	r.SetStateSources(
		func() map[pool.State]int {
			return map[pool.State]int{pool.StateAvailable: 3, pool.StateQuarantined: 1}
		},
		func() []pool.SourceHealth {
			return []pool.SourceHealth{{
				SourceID: "openrouter", Calls: 10, Success: 8, Failures: 2, ErrorRate: 0.2,
			}}
		},
		func() int { return 2 },
	)

	body := scrape(t, r)
	for _, want := range []string{
		`gateway_pool_entries{state="available"} 3`,
		`gateway_pool_entries{state="quarantined"} 1`,
		`gateway_source_requests_total{source="openrouter",result="success"} 8`,
		`gateway_source_requests_total{source="openrouter",result="failure"} 2`,
		`gateway_source_error_rate{source="openrouter"} 0.2`,
		`gateway_api_keys 2`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("exposition is missing %q\n%s", want, body)
		}
	}
}

func TestRenderIsStableWithoutState(t *testing.T) {
	body := scrape(t, New())
	if !strings.Contains(body, "gateway_uptime_seconds") {
		t.Errorf("uptime missing:\n%s", body)
	}
	if strings.Contains(body, "gateway_pool_entries") {
		t.Error("pool metrics should be absent until the wiring installs its callbacks")
	}
}

func TestStatusClass(t *testing.T) {
	cases := map[int]string{200: "2xx", 301: "3xx", 429: "4xx", 503: "5xx"}
	for status, want := range cases {
		if got := statusClass(status); got != want {
			t.Errorf("statusClass(%d) = %q, want %q", status, got, want)
		}
	}
}
