package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"llm-api-gateway/internal/auth"
	"llm-api-gateway/internal/config"
	"llm-api-gateway/internal/secretstore"
)

func testLogger() logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
}

// mintKey writes a real key file through the auth store and returns the file
// body plus the plaintext secret. Using the store's own encoding keeps the
// fixture from drifting from the real key format.
func mintKey(t *testing.T, dir, label string) (body, secret string) {
	t.Helper()
	path := filepath.Join(dir, "mint-"+label+".json")
	store := auth.NewStore(path)
	if err := store.Load(); err != nil {
		t.Fatalf("load mint store: %v", err)
	}
	secret, _, err := store.Create(auth.CreateOptions{Label: label})
	if err != nil {
		t.Fatalf("create key: %v", err)
	}
	if err := store.Save(); err != nil {
		t.Fatalf("save mint store: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read minted store: %v", err)
	}
	return string(data), secret
}

// writeKeys writes a keys file directly, standing in for the CLI.
func writeKeys(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write keys: %v", err)
	}
	// The reloader compares mtime and size, so make each write visibly distinct
	// even on coarse filesystem timestamps.
	now := time.Now().Add(time.Duration(len(body)%97) * time.Millisecond)
	if err := os.Chtimes(path, now, now); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
}

// TestKeyReloaderPicksUpCliCreatedKey covers the regression found while wiring
// up a second source: a key minted by the CLI only became usable on the next
// 30s state flush, so the first request with a brand-new key returned an
// unexplained 401.
func TestKeyReloaderPicksUpCliCreatedKey(t *testing.T) {
	dir := t.TempDir()
	watched := filepath.Join(dir, "keys.json")

	writeKeys(t, watched, `{"keys":[]}`)
	store := auth.NewStore(watched)
	if err := store.Load(); err != nil {
		t.Fatalf("load: %v", err)
	}
	watch := newKeyReloader(watched, store)

	if got := store.Len(); got != 0 {
		t.Fatalf("keys before = %d, want 0", got)
	}

	// A CLI-created key appears on disk only.
	body, secret := mintKey(t, dir, "cli")
	writeKeys(t, watched, body)

	watch.reloadIfChanged(testLogger())

	if _, err := store.Authenticate(secret); err != nil {
		t.Fatalf("a key written by the CLI was not picked up: %v", err)
	}

	// A second call with no file change must be a no-op, not a reload.
	before := store.Len()
	watch.reloadIfChanged(testLogger())
	if after := store.Len(); after != before {
		t.Fatalf("unchanged file triggered a reload: %d -> %d", before, after)
	}
}

// TestKeyReloaderSurvivesCorruptFile keeps a broken write from wiping the keys
// that are already accepted: a half-written file must not lock every client out.
func TestKeyReloaderSurvivesCorruptFile(t *testing.T) {
	dir := t.TempDir()
	watched := filepath.Join(dir, "keys.json")

	body, secret := mintKey(t, dir, "survivor")
	writeKeys(t, watched, body)
	store := auth.NewStore(watched)
	if err := store.Load(); err != nil {
		t.Fatalf("load: %v", err)
	}
	watch := newKeyReloader(watched, store)

	writeKeys(t, watched, `{"keys":[{"id":`) // truncated write
	watch.reloadIfChanged(testLogger())

	if _, err := store.Authenticate(secret); err != nil {
		t.Fatalf("a corrupt keys file dropped the keys already loaded: %v", err)
	}
}

// TestKeyReloaderNilPathIsSafe documents that servers started without client
// keys must not crash on the reload tick.
func TestKeyReloaderNilPathIsSafe(t *testing.T) {
	watch := newKeyReloader("", auth.NewStore(""))
	watch.reloadIfChanged(testLogger())
	if err := context.Background().Err(); err != nil {
		t.Fatalf("ctx: %v", err)
	}
}

// captureLogger returns a logger writing into buf, so a test can assert on what
// the server would have written to the journal.
func captureLogger() (*bytes.Buffer, logger) {
	buf := &bytes.Buffer{}
	return buf, slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// TestKeyReloaderWarnsOncePerDistinctError covers the log-spam half of the
// ownership failure: the reload check runs every second, so an unreadable keys
// file (the symptom of a root-run CLI taking ownership) used to emit an
// identical warning tens of thousands of times a day, burying real events.
// The failure must still be reported — once.
func TestKeyReloaderWarnsOncePerDistinctError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keys.json")
	writeKeys(t, path, `{"keys":[]}`)

	store := auth.NewStore(path)
	if err := store.Load(); err != nil {
		t.Fatalf("load: %v", err)
	}
	watch := newKeyReloader(path, store)

	// Make the file unreadable even for its owner (root bypasses this, which is
	// why the test is meaningful for an ordinary user too).
	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

	buf, log := captureLogger()
	for i := 0; i < 5; i++ {
		watch.reloadIfChanged(log)
	}
	if n := strings.Count(buf.String(), "could not reload"); n != 1 {
		t.Fatalf("warned %d times over 5 ticks, want 1:\n%s", n, buf.String())
	}
	if !strings.Contains(buf.String(), "owned by the service user") {
		t.Fatalf("warning lacks the actionable hint:\n%s", buf.String())
	}

	// Once the file is readable again the reloader must recover and say so.
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("chmod back: %v", err)
	}
	buf.Reset()
	watch.reloadIfChanged(log)
	if !strings.Contains(buf.String(), "became readable again") {
		t.Fatalf("no recovery message:\n%s", buf.String())
	}

	// A later, different failure must warn again rather than stay silent
	// forever: de-duplication must not become suppression.
	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	buf.Reset()
	watch.reloadIfChanged(log)
	if n := strings.Count(buf.String(), "could not reload"); n != 1 {
		t.Fatalf("after recovery a new failure warned %d times, want 1:\n%s", n, buf.String())
	}
}

// TestKeyReloaderKeepsWorkingAfterOwnershipFailure is the security-relevant
// half: while the live file is unreadable the service must keep serving the keys
// it already had. Losing them would lock out every client, and resurrecting a
// revoked key from a backup is worse.
func TestKeyReloaderKeepsWorkingAfterOwnershipFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keys.json")
	body, secret := mintKey(t, dir, "keeper")

	writeKeys(t, path, body)
	store := auth.NewStore(path)
	if err := store.Load(); err != nil {
		t.Fatalf("load: %v", err)
	}
	watch := newKeyReloader(path, store)

	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

	_, log := captureLogger()
	watch.reloadIfChanged(log)

	if _, err := store.Authenticate(secret); err != nil {
		t.Fatalf("an unreadable keys file revoked the keys already loaded: %v", err)
	}
}

// TestKeysCreateEchoesItsLimits keeps the create output honest about what it
// actually applied.
//
// The operator passes -rpm and -daily-tokens precisely because the endpoint is
// reachable from the internet; a key that silently ended up unlimited looks
// protected and is not. The secret is printed once and never stored, so this
// output is the only confirmation the operator will ever get.
func TestKeysCreateEchoesItsLimits(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keys.json")
	store := auth.NewStore(path)
	if err := store.Load(); err != nil {
		t.Fatalf("load: %v", err)
	}

	_, view, err := store.Create(auth.CreateOptions{
		Label:          "public",
		ModelAllowlist: []string{"*"},
		RPM:            20,
		DailyTokenCap:  150000,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if view.RPM != 20 || view.DailyTokenCap != 150000 {
		t.Fatalf("stored limits = rpm %d / cap %d, want 20 / 150000", view.RPM, view.DailyTokenCap)
	}
}

func TestBuildRegistryCarriesCountTokensCapability(t *testing.T) {
	reg, _ := buildRegistry(config.Config{Sources: []config.Source{{
		ID: "claude", Type: config.TypeAnthropicOnly, BaseURL: "http://upstream", CountTokens: true,
	}}}, nil, quietLogger())
	src, ok := reg.Get("claude")
	if !ok || !src.CountTokens {
		t.Fatal("buildRegistry dropped the count_tokens capability")
	}
}

// TestBuildRegistryResolvesCredentialsFromTheStore pins D23: keys come from
// the encrypted store, and a source with no stored value is reported missing
// rather than silently unauthenticated.
func TestBuildRegistryResolvesCredentialsFromTheStore(t *testing.T) {
	dir := t.TempDir()
	store, err := secretstore.Open(dir)
	if err != nil {
		t.Fatalf("open secret store: %v", err)
	}
	if err := store.Set("openrouter", "sk-or-v1-test"); err != nil {
		t.Fatalf("set credential: %v", err)
	}

	cfg := config.Config{Sources: []config.Source{{
		ID: "or", Type: config.TypeOpenRouter, BaseURL: "http://upstream",
		APIKeys: []string{"openrouter", "absent"},
	}}}
	reg, missing := buildRegistry(cfg, store, quietLogger())
	src, ok := reg.Get("or")
	if !ok {
		t.Fatal("source was not registered")
	}
	if got := src.KeyStates(); len(got) != 1 {
		t.Fatalf("keys = %+v, want exactly the stored one", got)
	}
	if len(missing) != 0 {
		t.Fatalf("missing = %v, want none: one credential was found", missing)
	}
}
