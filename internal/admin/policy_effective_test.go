package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"llm-api-gateway/internal/config"
	"llm-api-gateway/internal/pool"
	"llm-api-gateway/internal/router"
)

// policyReported is the shape of GET /admin/api/policy, limited to the fields
// these tests assert on.
type policyReported struct {
	Weights struct {
		Newest                  float64 `json:"newest"`
		Success                 float64 `json:"success"`
		Manual                  float64 `json:"manual"`
		TargetLatencyMS         float64 `json:"target_latency_ms"`
		RecentFailWindowSeconds int     `json:"recent_fail_window_seconds"`
	} `json:"weights"`
	Breaker struct {
		MinSamples         int `json:"min_samples"`
		ProbeWindowSeconds int `json:"probe_window_seconds"`
	} `json:"breaker"`
}

func getPolicy(t *testing.T, cfg config.Config) policyReported {
	t.Helper()
	s := &Server{GetConfig: func() config.Config { return cfg }}
	rec := httptest.NewRecorder()
	s.handlePolicyGet(rec, httptest.NewRequest(http.MethodGet, "/admin/api/policy", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET policy = %d, body %s", rec.Code, rec.Body.String())
	}
	var out policyReported
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode policy: %v (body %s)", err, rec.Body.String())
	}
	return out
}

// zeroTuningConfig is a configuration whose tuning knobs are stored as zero — the
// shape a console GET→PUT round-trip or a hand-edited file produces.
func zeroTuningConfig() config.Config {
	cfg := config.Default()
	cfg.Policy.Weights = &config.WeightsConfig{
		Newest: 0.35, Success: 0.25, Latency: 0.2, ContextFit: 0.1, Manual: 0.1,
		TargetLatencyMS: 0, RecentFailWindowSeconds: 0,
	}
	cfg.Policy.Breaker = &config.BreakerConfig{
		MinSamples: 5, ErrorRate: 0.6, CooldownSeconds: 120, MaxCooldownSeconds: 900,
		ProbeWindowSeconds: 0,
	}
	return cfg
}

// TestPolicyGetReportsWhatIsInForce is the property that matters: the number the
// API reports must be the number that will actually be used.
//
// Both consumption points already substitute a default for a non-positive value —
// router.normalise for the two weight knobs, pool.setBreakerPolicy for the probe
// window — because zero is not a usable value for any of them. Reporting the
// stored zero instead would be a lie with consequences: the console would render
// "0 ms" as the latency target and, because the console PUTs back what it read,
// write that zero into config.json and make the drift permanent.
func TestPolicyGetReportsWhatIsInForce(t *testing.T) {
	got := getPolicy(t, zeroTuningConfig())

	// What the router really uses, as computed by the router itself.
	want := router.New(router.Options{Weights: router.Weights{
		Newest: 0.35, Success: 0.25, Latency: 0.2, ContextFit: 0.1, Manual: 0.1,
		TargetLatencyMS: 0, RecentFailWindow: 0,
	}}).Options().Weights

	if got.Weights.TargetLatencyMS != want.TargetLatencyMS {
		t.Errorf("reported target_latency_ms = %v, but the router uses %v",
			got.Weights.TargetLatencyMS, want.TargetLatencyMS)
	}
	if got.Weights.RecentFailWindowSeconds != int(want.RecentFailWindow/time.Second) {
		t.Errorf("reported recent_fail_window_seconds = %d, but the router uses %v",
			got.Weights.RecentFailWindowSeconds, want.RecentFailWindow)
	}
	// And neither may be reported as the useless zero it is stored as.
	if got.Weights.TargetLatencyMS == 0 || got.Weights.RecentFailWindowSeconds == 0 {
		t.Error("a knob with no usable zero was reported as 0")
	}

	p := pool.New()
	p.SetBreakerPolicy(pool.BreakerPolicy{MinSamples: 5, ErrorRate: 0.6, ProbeWindow: 0})
	if got.Breaker.ProbeWindowSeconds != int(p.BreakerPolicy().ProbeWindow/time.Second) {
		t.Errorf("reported probe_window_seconds = %d, but the breaker uses %v",
			got.Breaker.ProbeWindowSeconds, p.BreakerPolicy().ProbeWindow)
	}
}

// TestPolicyGetKeepsMeaningfulZeroes is the other half, and the reason the repair
// is narrow: for the weight *terms* zero is a decision, not an omission. Giving a
// term weight 0 switches it off, which is exactly what an operator does when they
// do not want that term counted, so the report must not paper over it.
func TestPolicyGetKeepsMeaningfulZeroes(t *testing.T) {
	cfg := zeroTuningConfig()
	cfg.Policy.Weights.Manual = 0  // switch off the manual-pin term
	cfg.Policy.Weights.Success = 0 // switch off the success-rate term

	got := getPolicy(t, cfg)
	if got.Weights.Manual != 0 {
		t.Errorf("manual weight = %v, want the operator's 0 to survive", got.Weights.Manual)
	}
	if got.Weights.Success != 0 {
		t.Errorf("success weight = %v, want the operator's 0 to survive", got.Weights.Success)
	}
	// ... while the knobs that have no usable zero are still repaired.
	if got.Weights.TargetLatencyMS != router.DefaultWeights().TargetLatencyMS {
		t.Errorf("target_latency_ms = %v, want the default %v",
			got.Weights.TargetLatencyMS, router.DefaultWeights().TargetLatencyMS)
	}
}

// TestPolicyGetWithNoWeightsAtAll covers the case the helpers always handled: a
// config that omits policy.weights entirely leaves a nil pointer.
func TestPolicyGetWithNoWeightsAtAll(t *testing.T) {
	cfg := config.Default()
	cfg.Policy.Weights = nil
	cfg.Policy.Penalties = nil
	cfg.Policy.Breaker = nil

	got := getPolicy(t, cfg)
	d := router.DefaultWeights()
	if got.Weights.TargetLatencyMS != d.TargetLatencyMS {
		t.Errorf("target_latency_ms = %v, want %v", got.Weights.TargetLatencyMS, d.TargetLatencyMS)
	}
	if got.Weights.Newest != d.Newest {
		t.Errorf("newest = %v, want %v", got.Weights.Newest, d.Newest)
	}
	if got.Breaker.ProbeWindowSeconds != int(pool.DefaultBreakerPolicy().ProbeWindow/time.Second) {
		t.Errorf("probe_window_seconds = %d, want the default", got.Breaker.ProbeWindowSeconds)
	}
}
