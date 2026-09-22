package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"llm-api-gateway/internal/auth"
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
