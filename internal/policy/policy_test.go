package policy

import (
	"reflect"
	"testing"
	"time"

	"llm-freepool/internal/config"
	"llm-freepool/internal/pool"
	"llm-freepool/internal/router"
)

// TestProjectDefaults covers the nil sub-objects: everything falls back to the
// router and pool defaults.
func TestProjectDefaults(t *testing.T) {
	proj := Project(config.Policy{})
	if proj.Weights != router.DefaultWeights() {
		t.Errorf("weights = %+v, want defaults", proj.Weights)
	}
	if proj.Breaker != pool.DefaultBreakerPolicy() {
		t.Errorf("breaker = %+v, want defaults", proj.Breaker)
	}
	defW := router.DefaultWeights()
	defB := pool.DefaultBreakerPolicy()
	if proj.WeightsConfig != (config.WeightsConfig{
		Newest: defW.Newest, Success: defW.Success, Latency: defW.Latency,
		ContextFit: defW.ContextFit, Manual: defW.Manual,
		TargetLatencyMS:         defW.TargetLatencyMS,
		RecentFailWindowSeconds: int(defW.RecentFailWindow / time.Second),
	}) {
		t.Errorf("weights config = %+v", proj.WeightsConfig)
	}
	if proj.BreakerConfig != (config.BreakerConfig{
		MinSamples:         defB.MinSamples,
		ErrorRate:          defB.ErrorRate,
		CooldownSeconds:    int(defB.BaseCooldown / time.Second),
		MaxCooldownSeconds: int(defB.MaxCooldown / time.Second),
		ProbeWindowSeconds: int(defB.ProbeWindow / time.Second),
	}) {
		t.Errorf("breaker config = %+v", proj.BreakerConfig)
	}
	if proj.PenaltiesConfig != (config.PenaltiesConfig{
		RateLimit: defW.PenaltyRateLimit, RecentFail: defW.PenaltyRecentFail,
	}) {
		t.Errorf("penalties config = %+v", proj.PenaltiesConfig)
	}
}

// TestProjectRepairsZeroWindow covers the two weight fields where zero is not
// a usable value: they are repaired to the default, like router.normaliseWeights.
func TestProjectRepairsZeroWindow(t *testing.T) {
	def := router.DefaultWeights()
	proj := Project(config.Policy{Weights: &config.WeightsConfig{Newest: 2.5}})
	if proj.Weights.Newest != 2.5 {
		t.Errorf("newest = %v, want 2.5", proj.Weights.Newest)
	}
	if proj.Weights.TargetLatencyMS != def.TargetLatencyMS {
		t.Errorf("target latency = %v, want default %v", proj.Weights.TargetLatencyMS, def.TargetLatencyMS)
	}
	if proj.Weights.RecentFailWindow != def.RecentFailWindow {
		t.Errorf("recent fail window = %v, want default %v", proj.Weights.RecentFailWindow, def.RecentFailWindow)
	}
}

// TestProjectKeepsZeroWeightTerms guards the other side of the rule: a zero
// weight term is a decision (switch the term off) and must survive.
func TestProjectKeepsZeroWeightTerms(t *testing.T) {
	proj := Project(config.Policy{Weights: &config.WeightsConfig{Newest: 0, Success: 0}})
	if proj.Weights.Newest != 0 || proj.Weights.Success != 0 {
		t.Fatalf("weights = %+v, want the zero terms kept", proj.Weights)
	}
}

// TestProjectBreakerRepairsEveryField covers pool.setBreakerPolicy's rule: a
// stored zero is never in force, for every field.
func TestProjectBreakerRepairsEveryField(t *testing.T) {
	def := pool.DefaultBreakerPolicy()
	proj := Project(config.Policy{Breaker: &config.BreakerConfig{}})
	if proj.Breaker != def {
		t.Fatalf("breaker = %+v, want defaults %+v", proj.Breaker, def)
	}
	proj = Project(config.Policy{Breaker: &config.BreakerConfig{
		MinSamples: 10, ErrorRate: 0.4, CooldownSeconds: 120, MaxCooldownSeconds: 600,
	}})
	if proj.Breaker.MinSamples != 10 || proj.Breaker.ErrorRate != 0.4 ||
		proj.Breaker.BaseCooldown != 120*time.Second || proj.Breaker.MaxCooldown != 600*time.Second {
		t.Errorf("breaker = %+v, want the overrides", proj.Breaker)
	}
	if proj.Breaker.ProbeWindow != def.ProbeWindow {
		t.Errorf("probe window = %v, want default %v", proj.Breaker.ProbeWindow, def.ProbeWindow)
	}
}

// TestProjectMatchesRouterConstruction is the parity guard: what the console
// displays is what the router keeps after construction.
func TestProjectMatchesRouterConstruction(t *testing.T) {
	cases := []config.Policy{
		{},
		{Weights: &config.WeightsConfig{Newest: 2.5}},
		{Weights: &config.WeightsConfig{TargetLatencyMS: 0, RecentFailWindowSeconds: 0, Latency: 0.5}},
		{Weights: &config.WeightsConfig{TargetLatencyMS: 3000, RecentFailWindowSeconds: 600}},
		{Penalties: &config.PenaltiesConfig{RateLimit: 0.2, RecentFail: 0.3}},
	}
	for _, p := range cases {
		proj := Project(p)
		got := router.New(router.Options{Weights: proj.Weights}).Options().Weights
		if !reflect.DeepEqual(got, proj.Weights) {
			t.Errorf("router kept %+v, projection said %+v", got, proj.Weights)
		}
	}
}

// TestProjectPolicyMapping covers the config.Policy → router.Policy projection
// used for the named policy list.
func TestProjectPolicyMapping(t *testing.T) {
	p := config.Policy{
		OnlyFree:         ptrBool(true),
		RequireProbePass: ptrBool(false),
		MaxAttempts:      4,
		RequireTools:     ptrBool(true),
		RequireVision:    ptrBool(false),
		MinContext:       8000,
		Sources:          []string{"a", "b"},
	}
	got := ProjectPolicy(p, "named", "desc")
	if got.Name != "named" || got.Description != "desc" {
		t.Errorf("name/desc = %q/%q", got.Name, got.Description)
	}
	if !got.OnlyFree || !got.IncludeUnverified || got.MaxAttempts != 4 ||
		!got.RequireTools || got.RequireVision || got.MinContext != 8000 {
		t.Errorf("requirements = %+v", got)
	}
	if !reflect.DeepEqual(got.Sources, []string{"a", "b"}) {
		t.Errorf("sources = %v", got.Sources)
	}
}

func ptrBool(b bool) *bool { return &b }
