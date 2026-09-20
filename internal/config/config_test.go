package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

// TestSecretsComeFromEnv keeps credentials out of the config file (FR-10.2).
func TestSecretsComeFromEnv(t *testing.T) {
	t.Setenv("OR_KEY_1", "sk-one")
	t.Setenv("OR_KEY_2", "sk-two")

	path := write(t, `{"sources": [{"id":"or","type":"openrouter","base_url":"https://x",
		"api_key_env":"OR_KEY_1","extra_api_key_envs":["OR_KEY_2","OR_MISSING"]}]}`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	secrets := cfg.Sources[0].Secrets()
	if len(secrets) != 2 {
		t.Fatalf("secrets = %+v, want 2 (unset env vars are skipped)", secrets)
	}
	if secrets[0].Value != "sk-one" || secrets[1].Value != "sk-two" {
		t.Fatalf("secrets = %+v", secrets)
	}
	if got := cfg.Sources[0].KeyEnvs(); len(got) != 3 {
		t.Fatalf("KeyEnvs = %v, want 3 entries including the unset one", got)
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
