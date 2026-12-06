// Package policy projects the configuration's policy section onto the values
// the router and pool actually use, and the effective values the console shows.
//
// One projection is deliberate (AGENTS.md rule 6): the routing weights flow
// from config.Policy, and both the service and the console must agree on what
// those values are. The semantics are the ones router and pool apply anyway:
// zero is repaired to the default where zero is not a usable value, and a zero
// weight term stays zero because that is how a term is switched off.
package policy

import (
	"time"

	"llm-freepool/internal/config"
	"llm-freepool/internal/pool"
	"llm-freepool/internal/router"
)

// Projection is the effective form of one config.Policy: the runtime values
// routing uses, plus the effective configuration values the console displays.
type Projection struct {
	Weights router.Weights
	Breaker pool.BreakerPolicy

	WeightsConfig   config.WeightsConfig
	PenaltiesConfig config.PenaltiesConfig
	BreakerConfig   config.BreakerConfig
}

// Project returns the effective projection of p.
func Project(p config.Policy) Projection {
	weights := router.DefaultWeights()
	if w := p.Weights; w != nil {
		weights.Newest = w.Newest
		weights.Success = w.Success
		weights.Latency = w.Latency
		weights.ContextFit = w.ContextFit
		weights.Manual = w.Manual
		weights.TargetLatencyMS = w.TargetLatencyMS
		weights.RecentFailWindow = time.Duration(w.RecentFailWindowSeconds) * time.Second
	}
	// The two fields where zero is not a usable value, repaired exactly as
	// router.normaliseWeights does at construction.
	def := router.DefaultWeights()
	if weights.TargetLatencyMS <= 0 {
		weights.TargetLatencyMS = def.TargetLatencyMS
	}
	if weights.RecentFailWindow <= 0 {
		weights.RecentFailWindow = def.RecentFailWindow
	}
	if pen := p.Penalties; pen != nil {
		weights.PenaltyRateLimit = pen.RateLimit
		weights.PenaltyRecentFail = pen.RecentFail
	}

	breaker := pool.DefaultBreakerPolicy()
	if b := p.Breaker; b != nil {
		// Every field repaired as pool.setBreakerPolicy does: a stored zero is
		// never in force.
		if b.MinSamples > 0 {
			breaker.MinSamples = b.MinSamples
		}
		if b.ErrorRate > 0 {
			breaker.ErrorRate = b.ErrorRate
		}
		if b.CooldownSeconds > 0 {
			breaker.BaseCooldown = time.Duration(b.CooldownSeconds) * time.Second
		}
		if b.MaxCooldownSeconds > 0 {
			breaker.MaxCooldown = time.Duration(b.MaxCooldownSeconds) * time.Second
		}
		if b.ProbeWindowSeconds > 0 {
			breaker.ProbeWindow = time.Duration(b.ProbeWindowSeconds) * time.Second
		}
	}

	return Projection{
		Weights:         weights,
		Breaker:         breaker,
		WeightsConfig:   weightsConfig(weights),
		PenaltiesConfig: penaltiesConfig(weights),
		BreakerConfig:   breakerConfig(breaker),
	}
}

// ProjectPolicy projects one policy onto the router's policy list: the
// effective weights plus the requirement flags and sources.
func ProjectPolicy(p config.Policy, name, description string) router.Policy {
	sources := p.Sources
	if len(sources) > 0 {
		sources = append([]string(nil), sources...)
	}
	return router.Policy{
		Name:              name,
		Description:       description,
		Weights:           Project(p).Weights,
		OnlyFree:          p.FreeOnly(),
		IncludeUnverified: !p.ProbeRequired(),
		MaxAttempts:       p.MaxAttempts,
		RequireTools:      p.ToolsRequired(),
		RequireVision:     p.VisionRequired(),
		MinContext:        p.MinContext,
		Sources:           sources,
	}
}

func weightsConfig(w router.Weights) config.WeightsConfig {
	return config.WeightsConfig{
		Newest:                  w.Newest,
		Success:                 w.Success,
		Latency:                 w.Latency,
		ContextFit:              w.ContextFit,
		Manual:                  w.Manual,
		TargetLatencyMS:         w.TargetLatencyMS,
		RecentFailWindowSeconds: int(w.RecentFailWindow / time.Second),
	}
}

func penaltiesConfig(w router.Weights) config.PenaltiesConfig {
	return config.PenaltiesConfig{RateLimit: w.PenaltyRateLimit, RecentFail: w.PenaltyRecentFail}
}

func breakerConfig(b pool.BreakerPolicy) config.BreakerConfig {
	return config.BreakerConfig{
		MinSamples:         b.MinSamples,
		ErrorRate:          b.ErrorRate,
		CooldownSeconds:    int(b.BaseCooldown / time.Second),
		MaxCooldownSeconds: int(b.MaxCooldown / time.Second),
		ProbeWindowSeconds: int(b.ProbeWindow / time.Second),
	}
}
