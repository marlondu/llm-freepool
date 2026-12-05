package secretstore

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func open(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s, dir
}

func TestSetGetRoundTrip(t *testing.T) {
	s, _ := open(t)
	if err := s.Set("openrouter", "sk-or-v1-abcdef"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if got := s.Get("openrouter"); got != "sk-or-v1-abcdef" {
		t.Fatalf("Get = %q", got)
	}
	if got := s.Get("absent"); got != "" {
		t.Fatalf("Get(absent) = %q, want empty", got)
	}
}

func TestValueIsEncryptedOnDisk(t *testing.T) {
	s, dir := open(t)
	const secret = "sk-or-v1-plaintext-marker"
	if err := s.Set("openrouter", secret); err != nil {
		t.Fatalf("Set: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatalf("read store: %v", err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("plaintext credential in %s: %s", FileName, raw)
	}
	var f struct {
		Values map[string]string `json:"values"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("store is not valid JSON: %v", err)
	}
	if f.Values["openrouter"] == "" {
		t.Fatal("no ciphertext stored")
	}
}

func TestKeyFileIsSeparateFromStore(t *testing.T) {
	_, dir := open(t)
	if _, err := os.Stat(filepath.Join(dir, keyFileName)); err != nil {
		t.Fatalf("key file missing: %v", err)
	}
}

func TestRenameMovesTheValue(t *testing.T) {
	s, _ := open(t)
	if err := s.Set("OPENROUTER_API_KEY", "sk-or-v1-x"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if err := s.Rename("OPENROUTER_API_KEY", "openrouter"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if got := s.Get("openrouter"); got != "sk-or-v1-x" {
		t.Fatalf("Get(new) = %q", got)
	}
	if got := s.Get("OPENROUTER_API_KEY"); got != "" {
		t.Fatalf("Get(old) = %q, want empty", got)
	}
}

// TestRenameOntoExistingIsRefused guards the silent-loss case: overwriting would
// leave the other credential unreachable with no trace.
func TestRenameOntoExistingIsRefused(t *testing.T) {
	s, _ := open(t)
	if err := s.Set("a", "sk-a"); err != nil {
		t.Fatalf("Set a: %v", err)
	}
	if err := s.Set("b", "sk-b"); err != nil {
		t.Fatalf("Set b: %v", err)
	}
	if err := s.Rename("a", "b"); err == nil {
		t.Fatal("Rename onto an existing name succeeded, want an error")
	}
	if got := s.Get("a"); got != "sk-a" {
		t.Fatalf("Get(a) = %q, want the original", got)
	}
	if got := s.Get("b"); got != "sk-b" {
		t.Fatalf("Get(b) = %q, want the original", got)
	}
}

func TestRenameUnknownIsAnError(t *testing.T) {
	s, _ := open(t)
	if err := s.Rename("absent", "new"); err == nil {
		t.Fatal("Rename of an unknown name succeeded, want an error")
	}
}

func TestDeleteRemovesOnlyThatValue(t *testing.T) {
	s, _ := open(t)
	if err := s.Set("a", "sk-a"); err != nil {
		t.Fatalf("Set a: %v", err)
	}
	if err := s.Set("b", "sk-b"); err != nil {
		t.Fatalf("Set b: %v", err)
	}
	if err := s.Delete("a"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if s.Get("a") != "" || s.Get("b") != "sk-b" {
		t.Fatalf("after delete: a=%q b=%q", s.Get("a"), s.Get("b"))
	}
}

// TestEmptyValueClearsTheCredential pins Set("") as "remove", which is how the
// console expresses "clear this key".
func TestEmptyValueClearsTheCredential(t *testing.T) {
	s, _ := open(t)
	if err := s.Set("a", "sk-a"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if err := s.Set("a", ""); err != nil {
		t.Fatalf("Set empty: %v", err)
	}
	if s.Len() != 0 {
		t.Fatalf("Len = %d, want 0", s.Len())
	}
}

func TestValuesSurviveReopen(t *testing.T) {
	s, dir := open(t)
	if err := s.Set("openrouter", "sk-or-v1-persist"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	again, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if got := again.Get("openrouter"); got != "sk-or-v1-persist" {
		t.Fatalf("after reopen = %q", got)
	}
}

// TestMissingStoreIsNotAnError covers the first run: no file yet is normal.
func TestMissingStoreIsNotAnError(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open on an empty dir: %v", err)
	}
	if s.Len() != 0 {
		t.Fatalf("Len = %d, want 0", s.Len())
	}
}

// TestTamperedCiphertextIsAnError: a flipped byte must not decrypt to
// something plausible, or a corrupted file would silently change a credential.
func TestTamperedCiphertextIsAnError(t *testing.T) {
	s, dir := open(t)
	if err := s.Set("a", "sk-or-v1-secret"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	path := filepath.Join(dir, FileName)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	// Flip a byte inside the base64 payload.
	idx := strings.Index(string(raw), ":")
	if idx < 0 {
		t.Fatal("no payload separator")
	}
	flipped := []byte(string(raw))
	flipped[idx+3] = 'A'
	if err := os.WriteFile(path, flipped, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := Open(dir); err == nil {
		t.Fatal("tampered store opened without error")
	}
}
