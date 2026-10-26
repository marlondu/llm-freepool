package main

import (
	"strings"
	"testing"

	"llm-api-gateway/internal/account"
	"llm-api-gateway/internal/config"
)

// The login-backoff check is the one piece of T15 that lives in Go rather than in
// deploy/verify.sh, because computing the *effective* policy means applying the
// package defaults — and doing that in shell would be a second implementation that
// eventually disagrees with the first.

func findingsFor(t *testing.T, cfg config.Config) map[string][]finding {
	t.Helper()
	r := &checkReport{}
	checkLoginBackoff(r, cfg)
	out := map[string][]finding{}
	for _, f := range r.Findings {
		if f.Check == "login_backoff" {
			out[f.Level] = append(out[f.Level], f)
		}
	}
	return out
}

// TestLoginBackoffPassesOnDefaults is the case that must not produce a false alarm:
// a default deployment has all-zero security settings, which mean "use the package
// defaults", and a check that read the zeros literally would fail every fresh
// install.
func TestLoginBackoffPassesOnDefaults(t *testing.T) {
	cfg := config.Default()
	got := findingsFor(t, cfg)
	if len(got["error"]) != 0 {
		t.Errorf("a default configuration was reported as broken: %v", got["error"])
	}
	oks := got["ok"]
	if len(oks) != 1 {
		t.Fatalf("want one ok finding, got %d", len(oks))
	}
	// The effective numbers are printed, because the raw configuration is all zeros
	// and "0" reads like "no protection" to anybody reading the output.
	for _, want := range []string{"5 failures per account", "2s", "20 per address", "30m0s"} {
		if !strings.Contains(oks[0].Detail, want) {
			t.Errorf("detail %q does not mention %q", oks[0].Detail, want)
		}
	}
}

// TestLoginBackoffPassesOnAHarsherPolicy: making the protection *stronger* is a
// legitimate operator choice and must not be reported as a problem.
func TestLoginBackoffPassesOnAHarsherPolicy(t *testing.T) {
	cfg := config.Default()
	cfg.Security.LoginFailures = 2
	cfg.Security.LoginBackoffSeconds = 10
	cfg.Security.LoginBackoffMaxSeconds = 3600
	cfg.Security.LoginIPFailures = 30
	cfg.Security.LoginBackoffDecaySeconds = 600

	if got := findingsFor(t, cfg); len(got["error"]) != 0 {
		t.Errorf("a stricter policy was reported as broken: %v", got["error"])
	}
}

// TestLoginBackoffRefusesAPolicyThatIsEffectivelyOff is the point of the check: a
// configuration that leaves the deployment without the protection, on a surface that
// may be reachable from the internet.
func TestLoginBackoffRefusesAPolicyThatIsEffectivelyOff(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mutate  func(*config.Config)
		wantHas string
	}{
		{
			name:    "account threshold beyond what guessing is deterred by",
			mutate:  func(c *config.Config) { c.Security.LoginFailures = 100000 },
			wantHas: "login_failures",
		},
		{
			name:    "per-address limit so high a spray gets a fresh budget each time",
			mutate:  func(c *config.Config) { c.Security.LoginIPFailures = 100000 },
			wantHas: "login_ip_failures",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			tc.mutate(&cfg)
			got := findingsFor(t, cfg)
			if len(got["error"]) == 0 {
				t.Fatalf("a disabled login backoff was not reported: %v", got)
			}
			if tc.wantHas == "" {
				return
			}
			joined := findingsDetail(got["error"])
			if !strings.Contains(joined, tc.wantHas) {
				t.Errorf("the finding does not name the setting to fix: %s", joined)
			}
		})
	}
}

// TestLoginBackoffFloorsAreReachable guards the constants themselves: a floor that no
// configuration can satisfy would make every deployment fail, and one that the default
// already violates would make the check noise.
func TestLoginBackoffFloorsAreReachable(t *testing.T) {
	if account.DefaultAccountFailures > maxAccountFailures {
		t.Errorf("the package default (%d) already exceeds the floor (%d), so every "+
			"deployment would be reported as broken",
			account.DefaultAccountFailures, maxAccountFailures)
	}
	// The first delay has no floor to be reachable against, and that is a property of
	// the config type rather than an oversight: the field is an integer number of
	// seconds, so 1 is the smallest value an operator can express. The assertion here
	// is the absence of a constant to trip over — if one is ever added, this test is
	// where the reasoning about whether it can fire belongs.
	_ = account.DefaultAccountBase
	if account.DefaultIPFailures > maxIPFailures {
		t.Errorf("the package default per-address limit (%d) exceeds the floor (%d)",
			account.DefaultIPFailures, maxIPFailures)
	}
	// Exactly at the floor must pass: an operator who sets the threshold to the
	// documented maximum should not be told to lower it.
	cfg := config.Default()
	cfg.Security.LoginFailures = maxAccountFailures
	cfg.Security.LoginIPFailures = maxIPFailures
	cfg.Security.LoginBackoffSeconds = 1
	if got := findingsFor(t, cfg); len(got["error"]) != 0 {
		t.Errorf("a policy exactly at the documented limits was reported as broken: %v",
			got["error"])
	}
}

func findingsDetail(list []finding) string {
	parts := make([]string, 0, len(list))
	for _, f := range list {
		parts = append(parts, f.Detail)
	}
	return strings.Join(parts, " | ")
}
