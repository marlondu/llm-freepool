package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"llm-api-gateway/internal/catalog"
	"llm-api-gateway/internal/upstream"
)

func write(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

// TestLoadPartialFileUsesDefaults keeps hand-written configs short.
func TestLoadPartialFileUsesDefaults(t *testing.T) {
	path := write(t, `{
	  "sources": [{"id": "or", "type": "openrouter", "base_url": "https://openrouter.ai/api/v1"}]
	}`)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.Addr() != "127.0.0.1:8787" {
		t.Errorf("addr = %q, want the default", cfg.Server.Addr())
	}
	if cfg.Probe.Limit() != 10 || cfg.Policy.MaxAttempts != 2 {
		t.Errorf("defaults not applied: probe=%+v policy=%+v", cfg.Probe, cfg.Policy)
	}
	if !cfg.Policy.ProbeRequired() {
		t.Error("RequireProbePass should default to true (FR-5.1 rule 5)")
	}
	if !cfg.Sources[0].IsEnabled() {
		t.Error("a source without an explicit enabled flag must be enabled")
	}
}

func TestLoadRejectsUnknownFields(t *testing.T) {
	path := write(t, `{"sources": [{"id":"a","type":"openrouter","base_url":"https://x"}], "surprise": 1}`)
	if _, err := Load(path); err == nil {
		t.Fatal("unknown top-level field should be rejected (typos must not be ignored)")
	}
}

// TestLoadRejectsCorruptConfig is FR-12.6: never silently rebuild a broken file.
func TestLoadRejectsCorruptConfig(t *testing.T) {
	path := write(t, `{"sources": [`)
	if _, err := Load(path); err == nil {
		t.Fatal("broken JSON should be rejected")
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Fatal("missing config should be reported")
	}
}

func TestValidateProblems(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "no sources",
			body: `{"sources": []}`,
			want: "at least one source",
		},
		{
			name: "duplicate ids",
			body: `{"sources": [
				{"id":"a","type":"openrouter","base_url":"https://x"},
				{"id":"a","type":"openrouter","base_url":"https://y"}]}`,
			want: "duplicate id",
		},
		{
			name: "bad type",
			body: `{"sources": [{"id":"a","type":"telepathy","base_url":"https://x"}]}`,
			want: "unknown type",
		},
		{
			name: "bad base url",
			body: `{"sources": [{"id":"a","type":"openrouter","base_url":"ftp://x"}]}`,
			want: "must be http(s)",
		},
		{
			name: "missing base url",
			body: `{"sources": [{"id":"a","type":"openrouter"}]}`,
			want: "base_url is required",
		},
		{
			name: "bad level",
			body: `{"sources": [{"id":"a","type":"openrouter","base_url":"https://x"}],
				"probe": {"levels": ["L9"]}}`,
			want: "unknown level",
		},
		{
			name: "port range",
			body: `{"server": {"port": 99999},
				"sources": [{"id":"a","type":"openrouter","base_url":"https://x"}]}`,
			want: "out of range",
		},
		{
			name: "future schema",
			body: `{"schema_version": 99,
				"sources": [{"id":"a","type":"openrouter","base_url":"https://x"}]}`,
			want: "newer than this build",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(write(t, tc.body))
			if err == nil {
				t.Fatalf("Load accepted invalid config")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want it to mention %q", err, tc.want)
			}
		})
	}
}

// TestLegacyEnvNameBecomesKeyName keeps an existing config loading unchanged:
// the pre-D23 env-var spelling becomes the credential name, and the
// environment is no longer consulted (FR-10.2, D23).
func TestLegacyEnvNameBecomesKeyName(t *testing.T) {
	path := write(t, `{"sources": [{"id":"or","type":"openrouter","base_url":"https://x",
		"api_key_env":"OR_KEY_1"}]}`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Sources[0].KeyName(); got != "OR_KEY_1" {
		t.Fatalf("KeyName = %q, want OR_KEY_1", got)
	}
	if !cfg.Sources[0].UsesLegacyEnv() {
		t.Fatal("UsesLegacyEnv = false, want true for the old spelling")
	}
}

// TestAPIKeyIsANameNotASecret pins the new spelling: the config carries the
// credential's name, and nothing in the file is the credential itself.
func TestAPIKeyIsANameNotASecret(t *testing.T) {
	path := write(t, `{"sources": [{"id":"or","type":"openrouter","base_url":"https://x",
		"api_key":"openrouter"}]}`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	src := cfg.Sources[0]
	if got := src.KeyName(); got != "openrouter" {
		t.Fatalf("KeyName = %q", got)
	}
	if src.UsesLegacyEnv() {
		t.Fatal("UsesLegacyEnv = true, want false for the new spelling")
	}
}

// TestPreD24ExtraKeyEnvsStillLoads guards a real deployment failure: a config
// written by the D23 build carried "extra_api_key_envs", and rejecting the
// unknown field crash-looped the service on upgrade. The field is accepted and
// ignored (D24), and it must not re-seed credentials.
func TestPreD24ExtraKeyEnvsStillLoads(t *testing.T) {
	t.Setenv("OR_KEY_2", "sk-two")

	path := write(t, `{"sources": [{"id":"or","type":"openrouter","base_url":"https://x",
		"api_key":"openrouter","extra_api_key_envs":["OR_KEY_2"]}]}`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	src := cfg.Sources[0]
	if got := src.KeyName(); got != "openrouter" {
		t.Fatalf("KeyName = %q, want openrouter", got)
	}
	if src.UsesLegacyEnv() {
		t.Fatal("UsesLegacyEnv = true: extra_api_key_envs must be a no-op under D24")
	}
}

func TestOptionalPolicySections(t *testing.T) {
	base := `{"sources": [{"id":"a","type":"openrouter","base_url":"https://x"}]`

	// Absent: routing defaults apply (checked in main through router.DefaultWeights).
	cfg, err := Load(write(t, base+`}`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Policy.Weights != nil || cfg.Policy.Penalties != nil || cfg.Policy.Breaker != nil {
		t.Fatalf("optional sections should stay nil when omitted: %+v", cfg.Policy)
	}

	// Present: taken literally, so a zero weight really disables that term.
	cfg, err = Load(write(t, base+`,
		"policy": {
			"weights": {"newest": 0, "success": 1, "latency": 0.1, "target_latency_ms": 3000},
			"penalties": {"rate_limit": 2, "recent_fail": 0.5},
			"breaker": {"min_samples": 3, "error_rate": 0.5, "cooldown_seconds": 30,
				"max_cooldown_seconds": 300, "probe_window_seconds": 5}
		}}`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Policy.Weights.Newest != 0 || cfg.Policy.Weights.Success != 1 {
		t.Fatalf("weights = %+v, want them taken literally", cfg.Policy.Weights)
	}
	if cfg.Policy.Breaker.MinSamples != 3 || cfg.Policy.Breaker.ErrorRate != 0.5 {
		t.Fatalf("breaker = %+v", cfg.Policy.Breaker)
	}
}

func TestPolicyValidation(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "negative weight",
			body: `{"sources": [{"id":"a","type":"openrouter","base_url":"https://x"}],
				"policy": {"weights": {"newest": -1}}}`,
			want: "cannot be negative",
		},
		{
			name: "error rate out of range",
			body: `{"sources": [{"id":"a","type":"openrouter","base_url":"https://x"}],
				"policy": {"breaker": {"error_rate": 1.5}}}`,
			want: "within [0,1]",
		},
		{
			name: "cooldown exceeds cap",
			body: `{"sources": [{"id":"a","type":"openrouter","base_url":"https://x"}],
				"policy": {"breaker": {"cooldown_seconds": 600, "max_cooldown_seconds": 60}}}`,
			want: "cannot exceed",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(write(t, tc.body))
			if err == nil {
				t.Fatal("Load accepted an invalid policy")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestEnvOverrides(t *testing.T) {
	t.Setenv("GW_PORT", "9999")
	t.Setenv("GW_BIND", "0.0.0.0")
	t.Setenv("GW_STATE_DIR", "/var/lib/gw")

	cfg := Default()
	cfg.ApplyEnvOverrides()

	if cfg.Server.Addr() != "0.0.0.0:9999" {
		t.Errorf("addr = %q, want 0.0.0.0:9999", cfg.Server.Addr())
	}
	if cfg.StateDir != "/var/lib/gw" {
		t.Errorf("state dir = %q", cfg.StateDir)
	}
}

func TestIntervalsFallBackToDefaults(t *testing.T) {
	cfg := Config{}
	if cfg.DiscoveryInterval() != 30*time.Minute {
		t.Errorf("DiscoveryInterval = %v", cfg.DiscoveryInterval())
	}
	if cfg.ProbeInterval() != 10*time.Minute {
		t.Errorf("ProbeInterval = %v", cfg.ProbeInterval())
	}
	if cfg.PersistInterval() != 30*time.Second {
		t.Errorf("PersistInterval = %v", cfg.PersistInterval())
	}
	if cfg.ProbeTimeout() != 20*time.Second {
		t.Errorf("ProbeTimeout = %v", cfg.ProbeTimeout())
	}

	cfg = Config{
		Schedule: Schedule{DiscoverSeconds: 60, ProbeSeconds: 5, PersistSeconds: 1},
		Probe:    Probe{IntervalSeconds: 90, TimeoutMS: 1500},
	}
	if cfg.DiscoveryInterval() != time.Minute || cfg.ProbeInterval() != 90*time.Second {
		t.Errorf("explicit intervals ignored: %v %v", cfg.DiscoveryInterval(), cfg.ProbeInterval())
	}
	if cfg.PersistInterval() != time.Second || cfg.ProbeTimeout() != 1500*time.Millisecond {
		t.Errorf("explicit durations ignored")
	}
}

// TestModelScopeSourceIsAccepted pins the config side of adding a relay type:
// the type must validate, resolve to OpenAI-only protocols (ModelScope serves
// no Anthropic /messages endpoint), and carry the free rules that make its
// price-less catalog usable.
func TestModelScopeSourceIsAccepted(t *testing.T) {
	path := write(t, `{"sources":[{
		"id":"modelscope",
		"name":"ModelScope",
		"type":"modelscope",
		"base_url":"https://api-inference.modelscope.cn/v1",
		"api_key_env":"MODELSCOPE_API_KEY",
		"free_rules":{"assume_all_free":true,"exclude_id_patterns":["-Image"]}
	}]}`)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Sources) != 1 {
		t.Fatalf("sources = %d, want 1", len(cfg.Sources))
	}
	src := cfg.Sources[0]
	if !src.FreeRules.AssumeAllFree {
		t.Fatal("assume_all_free was dropped during load")
	}
	if len(src.FreeRules.ExcludeIDPatterns) != 1 || src.FreeRules.ExcludeIDPatterns[0] != "-Image" {
		t.Fatalf("exclude_id_patterns = %v", src.FreeRules.ExcludeIDPatterns)
	}
	protocols := src.EffectiveProtocols()
	if len(protocols) != 1 || protocols[0] != upstream.ProtocolOpenAI {
		t.Fatalf("EffectiveProtocols() = %v, want [openai]", protocols)
	}
}

func TestCountTokensSourceConfig(t *testing.T) {
	path := write(t, `{"sources":[{
		"id":"claude","type":"anthropic_compatible","base_url":"https://anthropic.example/v1","count_tokens":true
	}]}`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load count_tokens source: %v", err)
	}
	if !cfg.Sources[0].CountTokens {
		t.Fatal("count_tokens capability was dropped during load")
	}

	path = write(t, `{"sources":[{
		"id":"openai","type":"openai_compatible","base_url":"https://openai.example/v1","count_tokens":true
	}]}`)
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "count_tokens requires") {
		t.Fatalf("Load OpenAI-only count_tokens source error = %v", err)
	}
}

// TestSourceTypeVocabularyMatchesCatalog prevents the two type vocabularies
// from drifting: internal/config aliases the catalog constants, and this test
// fails loudly if that aliasing is ever replaced by duplicated literals.
func TestSourceTypeVocabularyMatchesCatalog(t *testing.T) {
	if TypeModelScope != catalog.TypeModelScope {
		t.Fatalf("config type %q != catalog type %q", TypeModelScope, catalog.TypeModelScope)
	}
	if TypeOpenRouter != catalog.TypeOpenRouter {
		t.Fatalf("config type %q != catalog type %q", TypeOpenRouter, catalog.TypeOpenRouter)
	}
	if catalog.KindForType(TypeModelScope) != catalog.KindModelScope {
		t.Fatal("modelscope type does not resolve to the modelscope adapter")
	}
}
