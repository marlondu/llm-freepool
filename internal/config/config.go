// Package config loads and validates the gateway configuration (FR-12.1).
//
// The config file is the source of truth for sources; runtime state (pool,
// probe budget) lives in the state directory. A corrupt config refuses to
// start rather than silently rebuilding itself (FR-12.6).
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"llm-freepool/internal/account"
	"llm-freepool/internal/catalog"
	"llm-freepool/internal/store"
	"llm-freepool/internal/upstream"
)

// SchemaVersion is the current config schema.
const SchemaVersion = 1

// Config is the whole configuration file.
type Config struct {
	SchemaVersion int      `json:"schema_version"`
	StateDir      string   `json:"state_dir"`
	Server        Server   `json:"server"`
	Sources       []Source `json:"sources"`
	Probe         Probe    `json:"probe"`
	Policy        Policy   `json:"policy"`
	// Policies are additional named routing policies. Their names are the model
	// names a client may request (FR-4.7): `{"model":"vision"}` routes with the
	// `vision` policy. The unnamed `policy` above is the default policy, whose
	// name is router.DefaultPolicyName ("auto").
	//
	// Keeping the default outside this slice is what makes the change
	// migration-free: every existing config.json already describes auto, and no
	// file ever needs to say the same thing twice.
	Policies []NamedPolicy `json:"policies,omitempty"`
	Schedule Schedule      `json:"schedule"`
	Security Security      `json:"security"`
}

// Server configures the HTTP listener.
type Server struct {
	Bind string `json:"bind"`
	Port int    `json:"port"`
}

// Addr returns the listen address.
func (s Server) Addr() string {
	bind := s.Bind
	if bind == "" {
		bind = "127.0.0.1"
	}
	port := s.Port
	if port == 0 {
		port = 8787
	}
	return fmt.Sprintf("%s:%d", bind, port)
}

// Source types understood by the gateway. The values are aliases of the
// catalog vocabulary, so a type string always maps to exactly one adapter
// (FR-2.1).
const (
	TypeOpenRouter    = catalog.TypeOpenRouter
	TypeOpenAICompat  = catalog.TypeOpenAICompatible
	TypeAnthropicOnly = catalog.TypeAnthropicCompatible
	TypeModelScope    = catalog.TypeModelScope
	TypeManual        = catalog.TypeManual
)

// Source is one relay endpoint (FR-1.2).
type Source struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Type    string `json:"type"`
	BaseURL string `json:"base_url"`

	// APIKey names this relay's single credential in the encrypted secret
	// store (FR-10.2 as amended by D23). The name is not a secret; the value
	// lives in <state_dir>/secrets.json and never in this file.
	//
	// One source has exactly one credential (D24): multiple accounts behind
	// one relay is a different feature, and the old list-of-names shape made
	// the console ask for names the operator had no use for.
	APIKey string `json:"api_key"`

	// APIKeyEnv is the pre-D23 spelling, kept so an existing config keeps
	// loading. It is read only to seed the secret store on first start;
	// nothing reads the environment afterwards.
	APIKeyEnv string `json:"api_key_env,omitempty"`

	// ExtraAPIKeyEnvs is the pre-D24 spelling of "more than one credential per
	// source". It is accepted and ignored (D24): a config written by an older
	// build must keep loading, and the field is only ever a list of variable
	// names, never a credential.
	ExtraAPIKeyEnvs []string `json:"extra_api_key_envs,omitempty"`

	ExtraHeaders map[string]string `json:"extra_headers"`

	// Protocols lists the wire formats this relay accepts. Empty means
	// ["openai"]; add "anthropic" for relays that also serve /messages
	// (OpenRouter does), which lets Anthropic clients go through untouched
	// (FR-6.4).
	Protocols []string `json:"protocols"`

	// CountTokens explicitly declares support for /messages/count_tokens. Protocol
	// support alone is insufficient because many Anthropic-compatible relays omit it.
	CountTokens bool `json:"count_tokens"`

	// Enabled defaults to true; use a pointer so "absent" differs from false.
	Enabled *bool `json:"enabled"`

	// RPM caps gateway-side request rate (FR-1.6).
	RPM int `json:"rpm_limit"`

	// Weight is an operator preference used as a routing tie-break (FR-4.3).
	Weight float64 `json:"weight"`

	FreeRules FreeRules `json:"free_rules"`

	// Probe overrides the deployment-wide probe budget for this source. It
	// exists because sources differ in what a probe costs: an OpenRouter free
	// probe can be free (L1) while every ModelScope probe spends the source's
	// small daily grant.
	Probe SourceProbe `json:"probe"`
}

// SourceProbe holds per-source probe overrides.
type SourceProbe struct {
	// DailyL2Limit overrides probe.daily_l2_limit_per_source when non-nil.
	DailyL2Limit *int `json:"daily_l2_limit"`
}

// EffectiveL2Limit returns the per-source cap, falling back to the global one.
func (s Source) EffectiveL2Limit(global int) int {
	if s.Probe.DailyL2Limit != nil {
		return *s.Probe.DailyL2Limit
	}
	return global
}

// IsEnabled reports the effective enabled flag.
func (s Source) IsEnabled() bool { return s.Enabled == nil || *s.Enabled }

// EffectiveProtocols returns the protocols to declare upstream.
func (s Source) EffectiveProtocols() []string {
	if len(s.Protocols) > 0 {
		return s.Protocols
	}
	// A relay known to expose the Messages API can serve both formats, so
	// Anthropic clients can pass through without translation.
	if s.Type == TypeOpenRouter {
		return []string{upstream.ProtocolOpenAI, upstream.ProtocolAnthropic}
	}
	if s.Type == TypeAnthropicOnly {
		return []string{upstream.ProtocolAnthropic}
	}
	return []string{upstream.ProtocolOpenAI}
}

// FreeRules configures free detection per source (FR-2.2).
type FreeRules struct {
	Allowlist       []string `json:"allowlist"`
	Denylist        []string `json:"denylist"`
	EnableNameRule  bool     `json:"enable_name_rule"`
	DenyPaidRequest bool     `json:"deny_nonzero_request_price"`

	// AssumeAllFree declares the whole source free-tier (rule R6). Use it for
	// relays whose catalog carries no prices at all (type: modelscope), where
	// the price rules cannot evaluate. Denylist still wins; probing still
	// decides usability.
	AssumeAllFree bool `json:"assume_all_free"`

	// ExcludeIDPatterns drops catalog entries whose id contains any of these
	// substrings (case-insensitive), in addition to the adapter's own defaults.
	// Non-chat entries (embeddings, image editors) must never enter the pool:
	// they would occupy probe budget and fail every probe.
	ExcludeIDPatterns []string `json:"exclude_id_patterns"`

	// MinParamsB drops otherwise-free models whose estimated total parameter
	// count is below this many billions. Zero disables the gate. The estimate
	// comes from hugging_face_id, then id/name, then description (FR-2.4).
	MinParamsB float64 `json:"min_params_b"`

	// UnknownParamsKeep keeps models whose size cannot be estimated. The default
	// (false) drops them, which is the strict reading of "only large models".
	UnknownParamsKeep bool `json:"unknown_params_keep"`

	// AnonymousIDPatterns are id substrings whose models bypass the size gate.
	// Stealth and router-alias models hide their size on purpose but are often
	// worth keeping.
	AnonymousIDPatterns []string `json:"anonymous_id_patterns"`

	// PruneMissing removes pool entries that discovery no longer qualifies:
	// models that vanished from the catalog, turned paid, or fell below the size
	// threshold. Entries the operator locked, pinned or added by hand are never
	// pruned. Defaults to true.
	PruneMissing *bool `json:"prune_missing"`
}

// DefaultAnonymousPatterns are the id markers that bypass the size gate unless
// the operator replaces them.
func DefaultAnonymousPatterns() []string {
	return []string{"stealth/", "~", "openrouter/", "early-access/"}
}

// PruneMissingEnabled reports whether discovery may prune unqualified entries
// (default true).
func (f FreeRules) PruneMissingEnabled() bool { return f.PruneMissing == nil || *f.PruneMissing }

// Probe configures availability probing (FR-3).
type Probe struct {
	// Enabled and the other switch-like fields are pointers so that an omitted
	// field is distinguishable from an explicit false (which is meaningful).
	Enabled *bool `json:"enabled"`
	// DailyL2Limit is the per-source cap on quota-spending probes; negative
	// means unlimited.
	DailyL2Limit *int `json:"daily_l2_limit_per_source"`
	Concurrency  int  `json:"concurrency"`
	TimeoutMS    int  `json:"timeout_ms"`
	// TrustL1 allows a healthy endpoint report to skip the paid probe.
	TrustL1 *bool `json:"trust_l1"`
	// Levels lists the probe ladder to run.
	Levels []string `json:"levels"`
	// Interval is how often the probe job runs.
	IntervalSeconds int `json:"interval_seconds"`

	// ReserveFreeRequests is how many of the account's daily free-model requests
	// to leave for real serving traffic. Probing stops spending once the
	// remaining free allowance drops to this number. It only applies to relays
	// that report a free-model counter (OpenRouter GET /key).
	//
	// Probe requests also share the per-source RPM limiter with serving traffic
	// (sources[].rpm_limit), so raising the daily budget does not burst past the
	// relay's per-minute cap.
	ReserveFreeRequests *int `json:"reserve_free_requests"`
}

// ReserveFree returns the effective serving reserve (default 100).
func (p Probe) ReserveFree() int {
	if p.ReserveFreeRequests == nil {
		return 100
	}
	return *p.ReserveFreeRequests
}

// IsEnabled reports the effective enabled flag (default true).
func (p Probe) IsEnabled() bool { return p.Enabled == nil || *p.Enabled }

// Limit returns the effective daily quota-spending probe cap (default 10).
func (p Probe) Limit() int {
	if p.DailyL2Limit == nil {
		return 10
	}
	return *p.DailyL2Limit
}

// TrustL1Enabled reports whether endpoint statistics may stand in for a call
// (default true).
func (p Probe) TrustL1Enabled() bool { return p.TrustL1 == nil || *p.TrustL1 }

// Policy configures routing (FR-5).
type Policy struct {
	OnlyFree *bool `json:"only_free"`
	// RequireProbePass keeps unverified models out of routing (FR-5.1 rule 5).
	RequireProbePass *bool `json:"require_probe_pass"`
	MaxAttempts      int   `json:"max_attempts"`

	// Weights, Penalties and Breaker replace their defaults wholesale when
	// present: a missing sub-object means "use the defaults", but a present one
	// is taken literally, so a term can be switched off with 0.
	Weights   *WeightsConfig   `json:"weights"`
	Penalties *PenaltiesConfig `json:"penalties"`

	// Breaker is deployment-wide: the circuit state is attached to pool entries,
	// not to a policy, so only the default policy may set it. Validate rejects it
	// on a named policy rather than ignoring it, because "configured but never
	// read" is the kind of silent divergence this codebase keeps paying for.
	Breaker *BreakerConfig `json:"breaker"`

	// Hard requirements added to every request that uses this policy. They are
	// what makes a named policy more than a different set of weights: "vision"
	// means the candidate must be able to read images whatever the request looks
	// like.
	RequireTools  *bool `json:"require_tools"`
	RequireVision *bool `json:"require_vision"`
	// MinContext is a floor on the model's context window, in tokens. Zero means
	// no floor beyond what the request itself needs.
	MinContext int `json:"min_context"`
	// Sources restricts the policy to these source ids. Empty means every source.
	Sources []string `json:"sources"`
}

// NamedPolicy is one additional routing policy. Its Name is the virtual model
// name a client sends, so the field is the API contract and cannot be renamed
// without breaking callers.
type NamedPolicy struct {
	Name string `json:"name"`
	// Description is shown by clients that display model descriptions and by the
	// console, so an operator can tell two policies apart without opening them.
	Description string `json:"description,omitempty"`
	Policy
}

// ToolsRequired reports whether the policy demands tool support.
func (p Policy) ToolsRequired() bool { return p.RequireTools != nil && *p.RequireTools }

// VisionRequired reports whether the policy demands image support.
func (p Policy) VisionRequired() bool { return p.RequireVision != nil && *p.RequireVision }

// Policy name rules. A name is a model id on the wire, so it is deliberately
// narrower than a free-form label:
//
//   - no "/" or ":" — those are how catalog model ids are built, so a policy can
//     never shadow a real model by accident;
//   - lowercase only — model ids are compared byte-for-byte and clients differ in
//     whether they lowercase a name;
//   - 32 bytes is plenty for the names an operator reads out loud ("vision",
//     "long-context", "cheap").
const (
	policyNamePattern = `^[a-z][a-z0-9_-]{0,31}$`
	// MaxPolicies bounds the model list; it is a client dropdown, not a database.
	MaxPolicies = 32
)

var policyNameRe = regexp.MustCompile(policyNamePattern)

// reservedPolicyNames explains why a name cannot be created. "free" is reserved
// because RemovedVirtual() must keep answering "use auto" for clients configured
// with it; a live policy named "free" would silently change what that request
// does. "free:newest" needs no entry: the name grammar has no colon, so it can
// never be a policy.
var reservedPolicyNames = map[string]string{
	"auto": "the default policy already uses this name",
	"free": "this name was retired; clients still get a rename hint for it",
}

// ValidatePolicyName reports whether name may be used for a policy.
func ValidatePolicyName(name string) error {
	if !policyNameRe.MatchString(name) {
		return fmt.Errorf("policy name %q must match %s (lowercase letters, digits, '-' and '_'; max 32)", name, policyNamePattern)
	}
	if why, reserved := reservedPolicyNames[name]; reserved {
		return fmt.Errorf("policy name %q is reserved: %s", name, why)
	}
	return nil
}

// WeightsConfig is the routing score configuration (FR-5.1).
type WeightsConfig struct {
	Newest                  float64 `json:"newest"`
	Success                 float64 `json:"success"`
	Latency                 float64 `json:"latency"`
	ContextFit              float64 `json:"context_fit"`
	Manual                  float64 `json:"manual"`
	TargetLatencyMS         float64 `json:"target_latency_ms"`
	RecentFailWindowSeconds int     `json:"recent_fail_window_seconds"`
}

// PenaltiesConfig is the negative half of the score (FR-5.1).
type PenaltiesConfig struct {
	RateLimit  float64 `json:"rate_limit"`
	RecentFail float64 `json:"recent_fail"`
}

// BreakerConfig is the circuit-breaker policy (FR-5.4).
type BreakerConfig struct {
	MinSamples         int     `json:"min_samples"`
	ErrorRate          float64 `json:"error_rate"`
	CooldownSeconds    int     `json:"cooldown_seconds"`
	MaxCooldownSeconds int     `json:"max_cooldown_seconds"`
	ProbeWindowSeconds int     `json:"probe_window_seconds"`
}

// FreeOnly reports the effective free-only flag (default true).
func (p Policy) FreeOnly() bool { return p.OnlyFree == nil || *p.OnlyFree }

// ProbeRequired reports whether unverified models stay out of routing
// (default true).
func (p Policy) ProbeRequired() bool {
	return p.RequireProbePass == nil || *p.RequireProbePass
}

// Schedule configures periodic jobs (FR-7).
type Schedule struct {
	DiscoverSeconds int `json:"discover_seconds"`
	ProbeSeconds    int `json:"probe_seconds"`
	PersistSeconds  int `json:"persist_seconds"`
}

// Security configures the request path (FR-10).
type Security struct {
	MaxBodyBytes int64 `json:"max_body_bytes"`
	// LogPayloads would write prompts and completions to the log. Off by
	// default: the gateway stores metadata, not conversations.
	LogPayloads bool `json:"log_payloads"`

	// RequireClientKey makes /v1/* reject requests without a valid gateway key.
	// Defaults to true: exposing an unauthenticated relay is never intended.
	RequireClientKey *bool `json:"require_client_key"`
	// AdminTokenEnv names the environment variable holding the admin token for
	// the management API and console. When unset, a token is generated into
	// <state_dir>/admin-token on first start.
	AdminTokenEnv string `json:"admin_token_env"`
	// RouteLogSize is how many routing decisions to retain for tracing.
	RouteLogSize int `json:"route_log_size"`

	// EventRetentionDays is how long management write events are kept
	// (FR-13.3, FR-13.9). Zero means the package default (30 days); a negative
	// value keeps rotated files forever, which is a deliberate choice to make
	// rather than an accident to fall into.
	//
	// It is separate from the request-trace retention (7 days, D11) on purpose:
	// request traces answer "why was this request slow", audit answers "who
	// changed the policy", and the second question arrives later.
	EventRetentionDays int `json:"event_retention_days"`
	// EventMaxBytes is the size at which the event log rotates into a new file.
	// Zero means the package default (8 MiB).
	EventMaxBytes int64 `json:"event_max_bytes"`

	// TraceRetentionDays is how long request traces are kept (FR-13.4, D11).
	// Zero means the package default (7 days); a negative value keeps them
	// forever, which is a deliberate choice to make rather than an accident to
	// fall into.
	TraceRetentionDays int `json:"trace_retention_days"`
	// TraceMaxBytes is the size at which the trace log rotates. Zero means the
	// package default (8 MiB).
	TraceMaxBytes int64 `json:"trace_max_bytes"`

	// JobRetentionDays is how long task run history is kept (FR-7.6, FR-13.5).
	// Zero means the package default (7 days); a negative value keeps it forever.
	//
	// Note this is a floor, not a ceiling on what is stored: failures are always
	// kept for the whole window regardless of frequency, while a successful
	// per-second housekeeping job is not stored at all.
	JobRetentionDays int `json:"job_retention_days"`
	// JobMaxBytes is the size at which the job history rotates. Zero means the
	// package default (8 MiB).
	JobMaxBytes int64 `json:"job_max_bytes"`

	// LoginFailures is how many failed password attempts against one (username, IP)
	// pair are tolerated before backoff starts (FR-14.5). Zero means the package
	// default (5). Set it high to disable account backoff; the per-address limit
	// below still applies.
	LoginFailures int `json:"login_failures"`
	// LoginBackoffSeconds is the first delay after the threshold, in seconds; each
	// further failure doubles it. Zero means the package default (2s).
	//
	// Seconds rather than a duration string, matching the rest of this file
	// (timeout_ms, interval_seconds): the values are small, and a plain integer needs
	// no parsing rules to explain.
	LoginBackoffSeconds int `json:"login_backoff_seconds"`
	// LoginBackoffMaxSeconds caps one account's backoff. Zero means 900 (15m).
	LoginBackoffMaxSeconds int `json:"login_backoff_max_seconds"`
	// LoginIPFailures is how many failures from one source address are tolerated
	// across all usernames. Zero means 20.
	//
	// It is separate from LoginFailures because a single-account limit alone leaves a
	// password-spray open: an attacker rotating usernames gets a fresh budget for
	// each one. Higher than the per-account number because a shared NAT address
	// legitimately serves several people.
	LoginIPFailures int `json:"login_ip_failures"`
	// LoginBackoffDecaySeconds is how long a failure is remembered without an
	// attempt. Zero means 1800 (30m). This is what makes a lockout end on its own.
	LoginBackoffDecaySeconds int `json:"login_backoff_decay_seconds"`
}

// LoginThrottlePolicy projects the security settings onto the account package's
// policy type, so the admin layer does not repeat the defaulting.
func (s Security) LoginThrottlePolicy() account.ThrottlePolicy {
	return account.ThrottlePolicy{
		AccountFailures: s.LoginFailures,
		AccountBase:     time.Duration(s.LoginBackoffSeconds) * time.Second,
		AccountMax:      time.Duration(s.LoginBackoffMaxSeconds) * time.Second,
		IPFailures:      s.LoginIPFailures,
		IPMax:           time.Duration(s.LoginBackoffMaxSeconds) * time.Second,
		Decay:           time.Duration(s.LoginBackoffDecaySeconds) * time.Second,
	}
}

// EventRetention returns how long rotated event files are kept. A negative
// configured value means "keep forever" and is reported as such rather than
// clamped, so an operator who asked for no expiry can see that in the value.
func (s Security) EventRetention() time.Duration {
	return time.Duration(s.EventRetentionDays) * 24 * time.Hour
}

// EventRotateBytes returns the size at which the event log rotates.
func (s Security) EventRotateBytes() int64 { return s.EventMaxBytes }

// TraceRetention returns how long rotated request-trace files are kept (D11).
func (s Security) TraceRetention() time.Duration {
	return time.Duration(s.TraceRetentionDays) * 24 * time.Hour
}

// TraceRotateBytes returns the size at which the trace log rotates.
func (s Security) TraceRotateBytes() int64 { return s.TraceMaxBytes }

// JobHistoryRetention returns how long task run history is kept (FR-7.6).
func (s Security) JobHistoryRetention() time.Duration {
	return time.Duration(s.JobRetentionDays) * 24 * time.Hour
}

// JobHistoryRotateBytes returns the size at which the job history rotates.
func (s Security) JobHistoryRotateBytes() int64 { return s.JobMaxBytes }

// ClientKeysRequired reports the effective client-key policy (default true).
func (s Security) ClientKeysRequired() bool {
	return s.RequireClientKey == nil || *s.RequireClientKey
}

// AdminEnv returns the environment variable to read the admin token from.
func (s Security) AdminEnv() string {
	if s.AdminTokenEnv == "" {
		return "GW_ADMIN_TOKEN"
	}
	return s.AdminTokenEnv
}

// Default returns a usable configuration with no sources.
func Default() Config {
	enabled := true
	return Config{
		SchemaVersion: SchemaVersion,
		StateDir:      "state",
		Server:        Server{Bind: "127.0.0.1", Port: 8787},
		Probe: Probe{
			Enabled:             &enabled,
			DailyL2Limit:        intPtr(10),
			Concurrency:         3,
			TimeoutMS:           20000,
			TrustL1:             &enabled,
			Levels:              []string{"L0", "L1", "L2"},
			IntervalSeconds:     600,
			ReserveFreeRequests: intPtr(100),
		},
		Policy: Policy{OnlyFree: &enabled, RequireProbePass: &enabled, MaxAttempts: 2},
		Schedule: Schedule{
			DiscoverSeconds: 1800,
			ProbeSeconds:    600,
			PersistSeconds:  30,
		},
		Security: Security{
			MaxBodyBytes:     8 << 20,
			RequireClientKey: &enabled,
			AdminTokenEnv:    "GW_ADMIN_TOKEN",
			RouteLogSize:     200,
			// 30 days for the audit stream, 8 MiB per file. The count cap lives
			// in internal/eventlog as a constant, because a disk ceiling should
			// not be a tunable someone can raise by accident.
			EventRetentionDays: 30,
			EventMaxBytes:      8 << 20,
			// 7 days for request traces (D11), against 30 for the audit stream:
			// a trace answers "why was this request wrong", which is asked while
			// it still matters; audit answers "who changed what", which is not.
			TraceRetentionDays: 7,
			TraceMaxBytes:      8 << 20,
			// 7 days of task history: enough to cover a weekend and catch a
			// failure nobody was watching for.
			JobRetentionDays: 7,
			JobMaxBytes:      8 << 20,
			// Login backoff (FR-14.5). /admin is public over plaintext HTTP, so
			// without this the console is a password-guessing target with only
			// nginx's 5r/s ceiling in the way.
			LoginFailures:            5,
			LoginBackoffSeconds:      2,
			LoginBackoffMaxSeconds:   900,
			LoginIPFailures:          20,
			LoginBackoffDecaySeconds: 1800,
		},
		Sources: []Source{{
			ID:      "openrouter",
			Name:    "OpenRouter",
			Type:    TypeOpenRouter,
			BaseURL: "https://openrouter.ai/api/v1",
			APIKey:  "OPENROUTER_API_KEY",
			Enabled: &enabled,
		}},
	}
}

// Load reads path, applies defaults for omitted fields, and validates.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("config: read %s: %w", path, err)
	}

	// Decode into a zero value and fill defaults afterwards. Decoding on top of
	// a populated struct would leak default values into user-provided array
	// elements (a source written without base_url would inherit the sample one).
	var cfg Config
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("config: %s is not valid: %w", path, err)
	}
	cfg.applyDefaults()

	if err := cfg.Validate(); err != nil {
		return Config{}, fmt.Errorf("config: %s: %w", path, err)
	}
	return cfg, nil
}

// applyDefaults fills every field whose zero value means "omitted".
func (c *Config) applyDefaults() {
	def := Default()

	if c.SchemaVersion == 0 {
		c.SchemaVersion = SchemaVersion
	}
	if c.StateDir == "" {
		c.StateDir = def.StateDir
	}
	if c.Server.Bind == "" {
		c.Server.Bind = def.Server.Bind
	}
	if c.Server.Port == 0 {
		c.Server.Port = def.Server.Port
	}

	if c.Probe.Enabled == nil {
		c.Probe.Enabled = def.Probe.Enabled
	}
	if c.Probe.DailyL2Limit == nil {
		c.Probe.DailyL2Limit = def.Probe.DailyL2Limit
	}
	if c.Probe.TrustL1 == nil {
		c.Probe.TrustL1 = def.Probe.TrustL1
	}
	if c.Probe.Concurrency == 0 {
		c.Probe.Concurrency = def.Probe.Concurrency
	}
	if c.Probe.TimeoutMS == 0 {
		c.Probe.TimeoutMS = def.Probe.TimeoutMS
	}
	if len(c.Probe.Levels) == 0 {
		c.Probe.Levels = def.Probe.Levels
	}
	if c.Probe.IntervalSeconds == 0 {
		c.Probe.IntervalSeconds = def.Probe.IntervalSeconds
	}
	if c.Probe.ReserveFreeRequests == nil {
		c.Probe.ReserveFreeRequests = def.Probe.ReserveFreeRequests
	}

	// Per-source free-rule defaults. They are filled here rather than baked into
	// Default().Sources so a source added at runtime gets them too.
	for i := range c.Sources {
		fr := &c.Sources[i].FreeRules
		if fr.AnonymousIDPatterns == nil {
			fr.AnonymousIDPatterns = DefaultAnonymousPatterns()
		}
		if fr.PruneMissing == nil {
			fr.PruneMissing = boolPtr(true)
		}
	}

	if c.Policy.OnlyFree == nil {
		c.Policy.OnlyFree = def.Policy.OnlyFree
	}
	if c.Policy.RequireProbePass == nil {
		c.Policy.RequireProbePass = def.Policy.RequireProbePass
	}
	if c.Policy.MaxAttempts == 0 {
		c.Policy.MaxAttempts = def.Policy.MaxAttempts
	}
	for i := range c.Policies {
		p := &c.Policies[i]
		// Each named policy defaults independently rather than inheriting from
		// auto at load time: a policy that silently changed behaviour because
		// somebody edited auto would be the kind of coupling that is impossible
		// to debug. The console's "copy from auto" is how a policy gets auto's
		// values, and from then on it owns them.
		if p.OnlyFree == nil {
			p.OnlyFree = def.Policy.OnlyFree
		}
		if p.RequireProbePass == nil {
			p.RequireProbePass = def.Policy.RequireProbePass
		}
		if p.MaxAttempts == 0 {
			p.MaxAttempts = def.Policy.MaxAttempts
		}
	}

	if c.Schedule.DiscoverSeconds == 0 {
		c.Schedule.DiscoverSeconds = def.Schedule.DiscoverSeconds
	}
	if c.Schedule.ProbeSeconds == 0 {
		c.Schedule.ProbeSeconds = def.Schedule.ProbeSeconds
	}
	if c.Schedule.PersistSeconds == 0 {
		c.Schedule.PersistSeconds = def.Schedule.PersistSeconds
	}
	if c.Security.MaxBodyBytes == 0 {
		c.Security.MaxBodyBytes = def.Security.MaxBodyBytes
	}
	if c.Security.RequireClientKey == nil {
		c.Security.RequireClientKey = def.Security.RequireClientKey
	}
	if c.Security.AdminTokenEnv == "" {
		c.Security.AdminTokenEnv = def.Security.AdminTokenEnv
	}
	if c.Security.EventRetentionDays == 0 {
		c.Security.EventRetentionDays = def.Security.EventRetentionDays
	}
	if c.Security.EventMaxBytes == 0 {
		c.Security.EventMaxBytes = def.Security.EventMaxBytes
	}
	if c.Security.TraceRetentionDays == 0 {
		c.Security.TraceRetentionDays = def.Security.TraceRetentionDays
	}
	if c.Security.TraceMaxBytes == 0 {
		c.Security.TraceMaxBytes = def.Security.TraceMaxBytes
	}
	if c.Security.JobRetentionDays == 0 {
		c.Security.JobRetentionDays = def.Security.JobRetentionDays
	}
	if c.Security.JobMaxBytes == 0 {
		c.Security.JobMaxBytes = def.Security.JobMaxBytes
	}
	if c.Security.RouteLogSize == 0 {
		c.Security.RouteLogSize = def.Security.RouteLogSize
	}
}

// Validate reports configuration errors.
func (c *Config) Validate() error {
	var problems []string

	if c.SchemaVersion != 0 && c.SchemaVersion > SchemaVersion {
		problems = append(problems, fmt.Sprintf("schema_version %d is newer than this build understands (%d)",
			c.SchemaVersion, SchemaVersion))
	}
	if c.Server.Port < 0 || c.Server.Port > 65535 {
		problems = append(problems, fmt.Sprintf("server.port %d is out of range", c.Server.Port))
	}
	if len(c.Sources) == 0 {
		problems = append(problems, "at least one source is required")
	}

	seen := map[string]bool{}
	for i, s := range c.Sources {
		where := fmt.Sprintf("sources[%d]", i)
		if s.ID == "" {
			problems = append(problems, where+": id is required")
		} else if seen[s.ID] {
			problems = append(problems, where+": duplicate id "+s.ID)
		}
		seen[s.ID] = true

		if s.BaseURL == "" {
			problems = append(problems, where+": base_url is required")
		} else if !strings.HasPrefix(s.BaseURL, "http://") && !strings.HasPrefix(s.BaseURL, "https://") {
			problems = append(problems, where+": base_url must be http(s)")
		}
		if s.Type == "" {
			problems = append(problems, where+": type is required")
		} else if !validSourceType(s.Type) {
			problems = append(problems, where+": unknown type "+s.Type)
		}
		if s.RPM < 0 {
			problems = append(problems, where+": rpm_limit cannot be negative")
		}
		for _, p := range s.Protocols {
			switch p {
			case upstream.ProtocolOpenAI, upstream.ProtocolAnthropic:
			default:
				problems = append(problems, where+": unknown protocol "+p)
			}
		}
		if s.CountTokens {
			native := false
			for _, p := range s.EffectiveProtocols() {
				native = native || p == upstream.ProtocolAnthropic
			}
			if !native {
				problems = append(problems, where+": count_tokens requires the anthropic protocol")
			}
		}
		if s.FreeRules.MinParamsB < 0 {
			problems = append(problems, where+": free_rules.min_params_b cannot be negative")
		}
	}

	for _, l := range c.Probe.Levels {
		switch l {
		case "L0", "L1", "L2":
		default:
			problems = append(problems, "probe.levels: unknown level "+l)
		}
	}
	problems = append(problems, c.Policy.validatePolicy("policy", seen)...)
	if c.Policy.Breaker != nil {
		b := c.Policy.Breaker
		if b.ErrorRate < 0 || b.ErrorRate > 1 {
			problems = append(problems, "policy.breaker.error_rate must be within [0,1]")
		}
		if b.MinSamples < 0 {
			problems = append(problems, "policy.breaker.min_samples cannot be negative")
		}
		if b.MaxCooldownSeconds > 0 && b.CooldownSeconds > b.MaxCooldownSeconds {
			problems = append(problems, "policy.breaker.cooldown_seconds cannot exceed max_cooldown_seconds")
		}
	}
	problems = append(problems, c.validateNamedPolicies(seen)...)
	if c.Probe.DailyL2Limit != nil && c.Probe.Limit() < 0 {
		// A negative limit means unlimited, which is allowed.
	}
	if c.Probe.Concurrency < 0 {
		problems = append(problems, "probe.concurrency cannot be negative")
	}
	if c.Probe.ReserveFree() < 0 {
		problems = append(problems, "probe.reserve_free_requests cannot be negative")
	}
	if c.Security.EventMaxBytes < 0 {
		// Rotation is what keeps one append-only file from growing without
		// bound, and a negative value would disable it. Unlike the retention
		// setting, "never rotate" has no legitimate reading.
		problems = append(problems, "security.event_max_bytes cannot be negative (0 selects the default)")
	}
	if c.Security.TraceMaxBytes < 0 {
		problems = append(problems, "security.trace_max_bytes cannot be negative (0 selects the default)")
	}
	if c.Security.LoginFailures < 0 {
		problems = append(problems, "security.login_failures cannot be negative")
	}
	if c.Security.LoginIPFailures < 0 {
		problems = append(problems, "security.login_ip_failures cannot be negative")
	}
	if c.Security.LoginBackoffSeconds < 0 || c.Security.LoginBackoffMaxSeconds < 0 {
		problems = append(problems, "security.login_backoff_seconds and login_backoff_max_seconds cannot be negative")
	}
	if c.Security.JobMaxBytes < 0 {
		problems = append(problems, "security.job_max_bytes cannot be negative (0 selects the default)")
	}
	if c.Security.RouteLogSize < 0 {
		problems = append(problems, "security.route_log_size cannot be negative")
	}

	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// validatePolicy checks one policy definition. where prefixes each message so a
// config with several policies says which one is wrong; sourceIDs is the set of
// configured source ids, used by the per-policy source allowlist.
func (p Policy) validatePolicy(where string, sourceIDs map[string]bool) []string {
	var problems []string
	add := func(msg string) { problems = append(problems, where+": "+msg) }

	// Zero is "omitted" and is repaired by applyDefaults; only a negative value is
	// an error. The admin API additionally refuses < 1, because there a zero would
	// mean a live policy that never attempts anything.
	if p.MaxAttempts < 0 {
		add("max_attempts cannot be negative")
	}
	if p.MinContext < 0 {
		add("min_context cannot be negative")
	}
	if w := p.Weights; w != nil {
		for name, v := range map[string]float64{
			"newest": w.Newest, "success": w.Success, "latency": w.Latency,
			"context_fit": w.ContextFit, "manual": w.Manual,
		} {
			if v < 0 {
				add("weights." + name + " cannot be negative")
			}
		}
		if w.TargetLatencyMS < 0 {
			add("weights.target_latency_ms cannot be negative")
		}
	}
	if p.Penalties != nil && (p.Penalties.RateLimit < 0 || p.Penalties.RecentFail < 0) {
		add("penalties cannot be negative")
	}
	for _, id := range p.Sources {
		if !sourceIDs[id] {
			add("sources references unknown source " + id)
		}
	}
	return problems
}

// validateNamedPolicies checks the named policy list: names, duplicates, size and
// the fields that only make sense on the default policy.
func (c *Config) validateNamedPolicies(sourceIDs map[string]bool) []string {
	var problems []string
	if len(c.Policies) > MaxPolicies-1 {
		problems = append(problems, fmt.Sprintf(
			"policies: at most %d named policies are supported (found %d)",
			MaxPolicies-1, len(c.Policies)))
	}

	// names is local: sourceIDs belongs to the caller and must stay read-only, or
	// a policy named like a source would be reported as a duplicate.
	names := make(map[string]bool, len(c.Policies))
	for i := range c.Policies {
		np := &c.Policies[i]
		where := fmt.Sprintf("policies[%d]", i)
		if np.Name == "" {
			problems = append(problems, where+": name is required")
			continue
		}
		where = fmt.Sprintf("policies[%d] (%s)", i, np.Name)

		if err := ValidatePolicyName(np.Name); err != nil {
			problems = append(problems, where+": "+err.Error())
		}
		if names[np.Name] {
			problems = append(problems, where+": duplicate name")
		}
		names[np.Name] = true

		if len(np.Description) > 200 {
			problems = append(problems, where+": description is longer than 200 characters")
		}
		if strings.ContainsAny(np.Description, "\r\n") {
			problems = append(problems, where+": description must be a single line")
		}
		// Silently accepting a breaker here would be worse than rejecting it: the
		// console would show it, the router would never read it, and the operator
		// would have no way to notice.
		if np.Breaker != nil {
			problems = append(problems, where+": breaker is a deployment setting; set policy.breaker on the default policy instead")
		}
		problems = append(problems, np.Policy.validatePolicy(where, sourceIDs)...)
	}
	return problems
}

func validSourceType(t string) bool {
	switch t {
	case TypeOpenRouter, TypeOpenAICompat, TypeAnthropicOnly, TypeModelScope, TypeManual:
		return true
	default:
		return false
	}
}

// ApplyEnvOverrides lets the deployment override a few fields (FR-12.4).
func (c *Config) ApplyEnvOverrides() {
	if v := os.Getenv("GW_BIND"); v != "" {
		c.Server.Bind = v
	}
	if v := os.Getenv("GW_PORT"); v != "" {
		if port, err := strconv.Atoi(v); err == nil {
			c.Server.Port = port
		}
	}
	if v := os.Getenv("GW_STATE_DIR"); v != "" {
		c.StateDir = v
	}
}

func intPtr(v int) *int { return &v }

func boolPtr(v bool) *bool { return &v }

// KeyName returns the credential name for this source in the secret store.
//
// The pre-D23 env-var spelling is folded in so an existing config keeps
// working: the variable name becomes the store name. Nothing here reads the
// environment; that is the point of D23.
//
// An empty string means the source has no credential (a public relay).
func (s Source) KeyName() string {
	if s.APIKey != "" {
		return s.APIKey
	}
	return s.APIKeyEnv
}

// UsesLegacyEnv reports whether this source still relies on the pre-D23
// env-var spelling, so the wiring can seed the secret store once.
//
// ExtraAPIKeyEnvs is deliberately excluded: D24 made it a no-op, and treating
// it as legacy would re-seed credentials the operator has since replaced.
func (s Source) UsesLegacyEnv() bool { return s.APIKeyEnv != "" }

// DiscoveryInterval returns the catalog refresh period.
func (c Config) DiscoveryInterval() time.Duration {
	return durationOrDefault(c.Schedule.DiscoverSeconds, 30*time.Minute)
}

// ProbeInterval returns the probing period.
func (c Config) ProbeInterval() time.Duration {
	if c.Probe.IntervalSeconds > 0 {
		return time.Duration(c.Probe.IntervalSeconds) * time.Second
	}
	return durationOrDefault(c.Schedule.ProbeSeconds, 10*time.Minute)
}

// PersistInterval returns the state flush period.
func (c Config) PersistInterval() time.Duration {
	return durationOrDefault(c.Schedule.PersistSeconds, 30*time.Second)
}

// ProbeTimeout returns the per-probe deadline.
func (c Config) ProbeTimeout() time.Duration {
	if c.Probe.TimeoutMS > 0 {
		return time.Duration(c.Probe.TimeoutMS) * time.Millisecond
	}
	return 20 * time.Second
}

func durationOrDefault(seconds int, def time.Duration) time.Duration {
	if seconds <= 0 {
		return def
	}
	return time.Duration(seconds) * time.Second
}

// Sample returns the example configuration written by `freepool init`.
//
// It runs applyDefaults so the generated file spells out the per-source free
// rule defaults (anonymous patterns, pruning) instead of leaving them absent.
func Sample() Config {
	cfg := Default()
	cfg.SchemaVersion = SchemaVersion
	cfg.applyDefaults()
	return cfg
}

// Save writes cfg to path atomically. The admin API uses it when it edits the
// configuration at runtime, and an invalid configuration is refused rather than
// persisted (FR-12.6).
//
// The file keeps the pretty encoding even though state files are compact: an
// operator edits this one by hand (deploy/install.sh, the admin API, an editor),
// so its whitespace is legibility, not waste. It is also written rarely, which
// is the other half of why compact encoding is not worth applying here.
func Save(path string, cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("config: refusing to save an invalid configuration: %w", err)
	}
	return store.SaveIndented(path, cfg, store.DefaultBackups)
}
