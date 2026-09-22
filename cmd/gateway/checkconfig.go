package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"llm-api-gateway/internal/auth"
	"llm-api-gateway/internal/config"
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

	checkStateDir(&report, cfg)
	checkSources(&report, cfg)
	checkPolicy(&report, cfg)
	checkAdmin(&report, cfg)
	checkProbe(&report, cfg)
	if *checkListen {
		checkListenAddr(&report, cfg)
	}

	return emitCheckReport(report, *quiet, *jsonOut)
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
func checkSources(r *checkReport, cfg config.Config) {
	enabled := 0
	for _, src := range cfg.Sources {
		if !src.IsEnabled() {
			continue
		}
		enabled++

		envs := src.KeyEnvs()
		switch {
		case len(envs) == 0:
			r.ok("source "+src.ID, "no credentials required")
		case len(src.Secrets()) > 0:
			r.ok("source "+src.ID, fmt.Sprintf("%d/%d credential(s) present (%s)",
				len(src.Secrets()), len(envs), strings.Join(envs, ", ")))
		default:
			r.warn("source "+src.ID, fmt.Sprintf("no credential is set; export one of: %s",
				strings.Join(envs, ", ")))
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
	weights, breaker := routingConfig(cfg)
	sum := weights.Newest + weights.Success + weights.Latency + weights.ContextFit + weights.Manual
	switch {
	case sum <= 0:
		r.fail("policy", "all score weights are zero; routing would have no preference")
	case cfg.Policy.MaxAttempts < 1:
		r.fail("policy", "policy.max_attempts must be at least 1")
	default:
		r.ok("policy", fmt.Sprintf("max_attempts=%d, weight sum=%.2f, only_free=%v, require_probe_pass=%v",
			cfg.Policy.MaxAttempts, sum, cfg.Policy.FreeOnly(), cfg.Policy.ProbeRequired()))
	}
	r.ok("breaker", fmt.Sprintf("min_samples=%d error_rate=%.2f cooldown=%s max=%s",
		breaker.MinSamples, breaker.ErrorRate, breaker.BaseCooldown, breaker.MaxCooldown))

	if !cfg.Policy.ProbeRequired() {
		r.warn("policy", "require_probe_pass is off: unverified models may serve traffic")
	}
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
