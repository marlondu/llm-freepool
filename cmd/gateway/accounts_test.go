package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"llm-api-gateway/internal/account"
	"llm-api-gateway/internal/config"
)

// The accounts command is what deploy/verify.sh asks about the account directory,
// so its output shape is a contract: the shell reads specific keys and treats a
// missing one as a failure rather than a zero. These tests pin the keys, the counts
// and the "never pass on silence" behaviour.

// runAccounts executes the command against a state directory and returns stdout.
func runAccounts(t *testing.T, stateDir string, extra ...string) string {
	t.Helper()
	// No subcommand name: main dispatches on it and hands the rest to the command, so
	// including it would make Go's flag parser stop at the first positional argument
	// and silently ignore every flag after it.
	args := append([]string{"-state-dir", stateDir, "-tsv"}, extra...)
	// loadConfig wants a config file; the synthetic one is enough because the command
	// reads only the state directory.
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(cfgPath, []byte(configSource(t)), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	args = append(args, "-config", cfgPath)

	old := captureStdout(t)
	err := cmdAccounts(args)
	out := old()
	if err != nil {
		t.Fatalf("accounts: %v (output %q)", err, out)
	}
	return out
}

// configSource builds the minimum configuration loadConfig accepts. The accounts
// command reads only the state directory, but loadConfig validates the whole file,
// so the source still has to be well formed.
func configSource(t *testing.T) string {
	t.Helper()
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	cfg.Sources = []config.Source{{
		ID: "openrouter", Name: "OpenRouter", Type: config.TypeOpenRouter,
		BaseURL: "https://openrouter.ai/api/v1", APIKeyEnv: "OPENROUTER_API_KEY",
	}}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	return string(data)
}

func tsvValue(t *testing.T, out, key string) string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if ok && k == key {
			return v
		}
	}
	t.Fatalf("key %q not in output:\n%s", key, out)
	return ""
}

// TestAccountsTSVReportsTheWholeRoster pins the contract verify.sh depends on.
func TestAccountsTSVReportsTheWholeRoster(t *testing.T) {
	dir := t.TempDir()
	store := account.New(account.DefaultPath(dir))
	if _, err := store.Create(account.CreateOptions{
		Username: "root", Password: "a-long-root-passphrase", Role: account.RoleAdmin,
	}); err != nil {
		t.Fatalf("create root: %v", err)
	}
	if _, err := store.Create(account.CreateOptions{
		Username: "dana", Password: "a-long-dana-passphrase", Role: account.RoleUser,
	}); err != nil {
		t.Fatalf("create dana: %v", err)
	}
	if err := store.SetStatus("dana", account.StatusDisabled); err != nil {
		t.Fatalf("disable dana: %v", err)
	}
	if err := store.SetMustChangePassword("root", true); err != nil {
		t.Fatalf("set pending: %v", err)
	}
	if err := store.Save(); err != nil {
		t.Fatalf("save: %v", err)
	}

	out := runAccounts(t, dir)
	for key, want := range map[string]string{
		"total": "2", "admins": "1", "active": "1", "disabled": "1", "pending": "1",
	} {
		if got := tsvValue(t, out, key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	// The roster is named, because "1 admin" does not tell an operator who to log in
	// as. Usernames are labels, not credentials.
	names := tsvValue(t, out, "names")
	if !strings.Contains(names, "root(admin)") || !strings.Contains(names, "dana(user,disabled)") {
		t.Errorf("names = %q, want both accounts with their role and state", names)
	}
	// Nothing that could be a credential.
	for _, forbidden := range []string{"passphrase", "hash", "pbkdf2", "salt"} {
		if strings.Contains(strings.ToLower(out), forbidden) {
			t.Errorf("output contains %q:\n%s", forbidden, out)
		}
	}
}

// TestAccountsTSVOnAnEmptyDirectory: the state a fresh install is in. The counts are
// all zero and the command still succeeds, because "no accounts yet" is a fact the
// verification reports rather than a crash.
func TestAccountsTSVOnAnEmptyDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	out := runAccounts(t, dir)
	for key, want := range map[string]string{
		"total": "0", "admins": "0", "active": "0", "disabled": "0", "pending": "0",
	} {
		if got := tsvValue(t, out, key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	// names is absent when there is nobody: the shell treats an empty value as
	// "print no roster line", and a names line with an empty value would be noise.
	if strings.Contains(out, "names") {
		t.Errorf("an empty directory should not emit a names line:\n%s", out)
	}
}

// TestAccountsTSVIsStable: verify.sh output is pasted into tickets, and a diff of two
// runs is only useful if the lines come out in the same order.
func TestAccountsTSVIsStable(t *testing.T) {
	dir := t.TempDir()
	store := account.New(account.DefaultPath(dir))
	for _, name := range []string{"zoe", "adam", "mia"} {
		if _, err := store.Create(account.CreateOptions{
			Username: name, Password: "a-long-enough-passphrase", Role: account.RoleUser,
		}); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
	}
	if err := store.Save(); err != nil {
		t.Fatalf("save: %v", err)
	}
	first := runAccounts(t, dir)
	for i := 0; i < 5; i++ {
		if got := runAccounts(t, dir); got != first {
			t.Fatalf("run %d differs:\n%s\nvs\n%s", i, got, first)
		}
	}
	// And the roster itself is sorted by username.
	names := tsvValue(t, first, "names")
	if names != "adam(user), mia(user), zoe(user)" {
		t.Errorf("names = %q, want them sorted by username", names)
	}
}
