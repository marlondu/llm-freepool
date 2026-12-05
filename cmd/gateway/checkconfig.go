package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"llm-api-gateway/internal/account"
	"llm-api-gateway/internal/auth"
	"llm-api-gateway/internal/config"
	"llm-api-gateway/internal/secretstore"
)

// finding is one pre-flight result.
type finding struct {
	Level  string `json:"level"` // ok | warn | error
	Check  string `json:"check"`
	Detail string `json:"detail"`
}

type checkReport struct {
	ConfigPath string    `json:"config_path"`
	StateDir   string    `json:"state_dir"`
	Listen     string    `json:"listen"`
	Findings   []finding `json:"findings"`
	Errors     int       `json:"errors"`
	Warnings   int       `json:"warnings"`
}

func (r *checkReport) ok(check, detail string)   { r.add("ok", check, detail) }
func (r *checkReport) warn(check, detail string) { r.add("warn", check, detail) }
func (r *checkReport) fail(check, detail string) { r.add("error", check, detail) }

func (r *checkReport) add(level, check, detail string) {
	r.Findings = append(r.Findings, finding{Level: level, Check: check, Detail: detail})
	switch level {
	case "error":
		r.Errors++
	case "warn":
		r.Warnings++
	}
}

// cmdCheckConfig validates the configuration and the environment before start
// (NFR-5). It never mutates anything except creating the state directory, and it
// exits non-zero when an error-level finding is present.
func cmdCheckConfig(args []string) error {
	fs := newFlagSet("check-config", args)
	var cf commonFlags
	addCommon(fs, &cf, true)
	quiet := fs.Bool("quiet", false, "print nothing unless there is a problem")
	jsonOut := fs.Bool("json", false, "emit the report as JSON")
	checkListen := fs.Bool("check-listen", false, "also try to bind the listen address (skip while the gateway is running)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	log := newLogger(cf.logFormat)
	report := checkReport{ConfigPath: configFile(cf)}

	cfg, err := loadConfig(cf, log)
	if err != nil {
		report.fail("config", err.Error())
		return emitCheckReport(report, *quiet, *jsonOut)
	}
	report.StateDir = cfg.StateDir
	report.Listen = cfg.Server.Addr()
	report.ok("config", fmt.Sprintf("loaded %d source(s) from %s", len(cfg.Sources), report.ConfigPath))

	// Credentials live in the encrypted store, so the check needs it open. A
	// store that cannot be opened is itself a finding rather than a fatal
	// error: check-config's job is to report, and refusing to report because
	// one artifact is unreadable would hide the rest.
	secrets, secretErr := secretstore.Open(cfg.StateDir)
	if secretErr != nil {
		report.fail("secrets", secretErr.Error())
	}

	checkStateDir(&report, cfg)
	checkSources(&report, cfg, secrets)
	checkPolicy(&report, cfg)
	checkAdmin(&report, cfg)
	checkProbe(&report, cfg)
	checkLoginBackoff(&report, cfg)
	if *checkListen {
		checkListenAddr(&report, cfg)
	}

	return emitCheckReport(report, *quiet, *jsonOut)
}

// Backoff floors, chosen against the measured 24 ms PBKDF2 derivation cost and the
// fact that /admin is reachable from the internet in some deployments (FR-14.5).
//
// They are floors rather than "the defaults" on purpose: an operator may legitimately
// make the backoff *harsher* (a lower threshold, a longer delay), and this check must
// not report that as a problem. What it refuses is a configuration in which the
// protection has effectively been switched off.
const (
	// maxAccountFailures is the highest per-(username, IP) failure count that still
	// makes guessing pointless. Five is the default; twenty is roughly where a
	// 24 ms derivation turns a 20-request budget into a plausible search.
	maxAccountFailures = 20
	// maxIPFailures is the same reasoning for the per-address limit, which exists to
	// close the password-spray hole (one account's limit alone gives each sprayed
	// username a fresh budget).
	maxIPFailures = 100
)

// checkLoginBackoff reports the login throttling that will actually be in force, and
// refuses one that is effectively disabled (T15, FR-14.5).
//
// It lives here rather than in deploy/verify.sh for one reason: the configured values
// are mostly zero, and zero means "the package default". Computing the effective
// numbers in shell would be a second implementation of those defaulting rules, and the
// two would eventually disagree — at which point the check reports a problem that does
// not exist, which is how a verification script loses the trust it exists to earn.
//
// The effective values are printed even when they pass, because the raw configuration
// is all zeros in a default deployment and "0" reads like "no protection" to anybody
// reading the output.
func checkLoginBackoff(r *checkReport, cfg config.Config) {
	p := cfg.Security.LoginThrottlePolicy()

	accountFailures := p.AccountFailures
	if accountFailures <= 0 {
		accountFailures = account.DefaultAccountFailures
	}
	firstDelay := p.AccountBase
	if firstDelay <= 0 {
		firstDelay = account.DefaultAccountBase
	}
	ipFailures := p.IPFailures
	if ipFailures <= 0 {
		ipFailures = account.DefaultIPFailures
	}
	decay := p.Decay
	if decay <= 0 {
		decay = account.DefaultDecay
	}

	summary := fmt.Sprintf("%d failures per account, first delay %s, %d per address, "+
		"failures forgotten after %s",
		accountFailures, firstDelay.Round(time.Second), ipFailures, decay.Round(time.Second))

	// One finding per problem, and a single ok when there are none, so the output
	// says what is in force rather than only what is wrong.
	var problems []string
	if accountFailures > maxAccountFailures {
		problems = append(problems, fmt.Sprintf(
			"login_failures is %d; above %d the per-account backoff no longer slows a "+
				"guess down (a derivation costs 24ms)", accountFailures, maxAccountFailures))
	}
	// There is deliberately no floor on the first delay. login_backoff_seconds is an
	// integer number of seconds and zero means "use the default", so the smallest
	// value an operator can express is 1s — which is already the shortest delay worth
	// having. A check for "shorter than that" could never fire, and a check that can
	// never fire is worse than no check: it reads as coverage. If the field ever
	// becomes a duration string, this is where the floor belongs.
	if ipFailures > maxIPFailures {
		problems = append(problems, fmt.Sprintf(
			"login_ip_failures is %d; above %d a password spray gets a fresh budget per "+
				"username for long enough to matter", ipFailures, maxIPFailures))
	}
	if decay <= 0 {
		problems = append(problems, "login_backoff_decay_seconds leaves failures "+
			"remembered forever, so one bad afternoon locks an account until it is reset by hand")
	}
	if len(problems) > 0 {
		for _, p := range problems {
			r.fail("login_backoff", p)
		}
		return
	}
	r.ok("login_backoff", summary)
}

// checkStateDir verifies the state directory exists and is writable, because
// the pool, the probe budget and the client keys all live there (FR-12.2).
func checkStateDir(r *checkReport, cfg config.Config) {
	if cfg.StateDir == "" {
		r.fail("state_dir", "state_dir is empty")
		return
	}
	if err := auth.EnsureDir(cfg.StateDir); err != nil {
		r.fail("state_dir", fmt.Sprintf("%s is not usable: %v", cfg.StateDir, err))
		return
	}

	probe := filepath.Join(cfg.StateDir, ".write-check")
	if err := os.WriteFile(probe, []byte("ok"), 0o600); err != nil {
		r.fail("state_dir", fmt.Sprintf("%s is not writable: %v", cfg.StateDir, err))
		return
	}
	_ = os.Remove(probe)
	r.ok("state_dir", cfg.StateDir+" is writable")
}

// checkSources reports credential availability and protocol coverage without
// ever printing a secret (FR-10.2): only environment variable names appear.
func checkSources(r *checkReport, cfg config.Config, secrets *secretstore.Store) {
	enabled := 0
	for _, src := range cfg.Sources {
		if !src.IsEnabled() {
			continue
		}
		enabled++

		names := src.KeyNames()
		present := 0
		if secrets != nil {
			for _, name := range names {
				if secrets.Get(name) != "" {
					present++
				}
			}
		}
		switch {
		case len(names) == 0:
			r.ok("source "+src.ID, "no credentials required")
		case present > 0:
			r.ok("source "+src.ID, fmt.Sprintf("%d/%d credential(s) present (%s)",
				present, len(names), strings.Join(names, ", ")))
		default:
			r.warn("source "+src.ID, fmt.Sprintf("no credential is set; add one in the console or with 'gateway setkey' (%s)",
				strings.Join(names, ", ")))
		}

		if len(src.EffectiveProtocols()) == 0 {
			r.fail("source "+src.ID, "declare at least one protocol")
		}
		if src.RPM < 0 {
			r.fail("source "+src.ID, "rpm_limit cannot be negative")
		}
	}
	if enabled == 0 {
		r.fail("sources", "no enabled source; the gateway could not serve anything")
	}
}

// checkPolicy validates the routing configuration the router will actually use.
func checkPolicy(r *checkReport, cfg config.Config) {
	_, breaker := routingConfig(cfg)
	policies := buildPolicies(cfg)

	for _, p := range policies {
		label := "policy " + p.Name
		sum := p.Weights.Newest + p.Weights.Success + p.Weights.Latency + p.Weights.ContextFit + p.Weights.Manual
		switch {
		case sum <= 0:
			r.fail(label, "all score weights are zero; routing would have no preference")
		case p.MaxAttempts < 1:
			r.fail(label, "max_attempts must be at least 1")
		}
		if !p.OnlyFree {
			r.warn(label, "only_free is off: paid models may serve traffic")
		}
		if p.IncludeUnverified {
			r.warn(label, "require_probe_pass is off: unverified models may serve traffic")
		}
	}

	first := policies[0]
	r.ok("policy", fmt.Sprintf("%d policies (default=%s, max_attempts=%d, weight sum=%.2f, only_free=%v, require_probe_pass=%v)",
		len(policies), first.Name, first.MaxAttempts,
		first.Weights.Newest+first.Weights.Success+first.Weights.Latency+first.Weights.ContextFit+first.Weights.Manual,
		first.OnlyFree, !first.IncludeUnverified))
	r.ok("breaker", fmt.Sprintf("min_samples=%d error_rate=%.2f cooldown=%s max=%s",
		breaker.MinSamples, breaker.ErrorRate, breaker.BaseCooldown, breaker.MaxCooldown))
}

// checkProbe reports the quota budget the probing may spend (FR-3.2).
func checkProbe(r *checkReport, cfg config.Config) {
	if !cfg.Probe.IsEnabled() {
		r.warn("probe", "probing is disabled: the pool will only learn from real traffic")
		return
	}
	limit := cfg.Probe.Limit()
	switch {
	case limit < 0:
		r.warn("probe", "daily_l2_limit_per_source is negative (unlimited): free-tier quota could be exhausted")
	case limit == 0:
		r.warn("probe", "daily_l2_limit_per_source is 0: no paid probe will ever run")
	default:
		r.ok("probe", fmt.Sprintf("daily L2 limit=%d per source, levels=%s, trust_l1=%v, concurrency=%d",
			limit, strings.Join(cfg.Probe.Levels, "+"), cfg.Probe.TrustL1Enabled(), cfg.Probe.Concurrency))
	}
}

// checkAdmin reports how the management surface will be authenticated (FR-10.7).
func checkAdmin(r *checkReport, cfg config.Config) {
	env := cfg.Security.AdminEnv()
	if os.Getenv(env) != "" {
		r.ok("admin", fmt.Sprintf("token read from %s", env))
	} else {
		path := filepath.Join(cfg.StateDir, "admin-token")
		if _, err := os.Stat(path); err == nil {
			r.ok("admin", "token will be read from "+path)
		} else {
			r.warn("admin", fmt.Sprintf("%s is unset; a token will be generated into %s on first start", env, path))
		}
	}
	if !cfg.Security.ClientKeysRequired() {
		r.warn("security", "require_client_key is false: anyone who can reach the port can spend upstream quota")
	} else {
		r.ok("security", fmt.Sprintf("client keys required; keys file %s", auth.DefaultPath(cfg.StateDir)))
	}
}

// checkListenAddr verifies the port is free. It is opt-in because the running
// gateway itself holds the port.
func checkListenAddr(r *checkReport, cfg config.Config) {
	ln, err := net.Listen("tcp", cfg.Server.Addr())
	if err != nil {
		r.fail("listen", fmt.Sprintf("%s is not bindable: %v", cfg.Server.Addr(), err))
		return
	}
	_ = ln.Close()
	r.ok("listen", cfg.Server.Addr()+" is free")
}

// emitCheckReport renders the report and turns findings into an exit status.
func emitCheckReport(r checkReport, quiet, jsonOut bool) error {
	switch {
	case jsonOut:
		data, _ := json.MarshalIndent(r, "", "  ")
		fmt.Println(string(data))
	case !quiet:
		for _, f := range r.Findings {
			mark := "OK  "
			switch f.Level {
			case "warn":
				mark = "WARN"
			case "error":
				mark = "FAIL"
			}
			fmt.Printf("%s %-14s %s\n", mark, f.Check, f.Detail)
		}
		fmt.Printf("\n%d error(s), %d warning(s); config=%s state=%s listen=%s\n",
			r.Errors, r.Warnings, r.ConfigPath, r.StateDir, r.Listen)
	}

	if r.Errors > 0 {
		return fmt.Errorf("check-config: %d error(s) found", r.Errors)
	}
	return nil
}
