package account

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

const goodPassword = "correct-horse-battery-staple"

// TestHashNeverContainsThePassword is the acceptance criterion stated as a test:
// the stored form must not contain the password, in any encoding a reader would
// plausibly use.
func TestHashNeverContainsThePassword(t *testing.T) {
	hash, err := HashPassword(goodPassword)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	for _, form := range []string{goodPassword, "correct-horse-battery", "staple"} {
		if strings.Contains(hash, form) {
			t.Errorf("the stored hash contains part of the password: %q", hash)
		}
	}
	if strings.Contains(hash, goodPassword) {
		t.Fatal("the stored hash contains the password")
	}
}

// TestHashFormat pins the stored format, which is what lets a future argon2id
// migration accept a second prefix instead of guessing.
func TestHashFormat(t *testing.T) {
	hash, err := HashPassword(goodPassword)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	parts := strings.Split(hash, "$")
	if len(parts) != 4 {
		t.Fatalf("hash = %q, want four $-separated parts", hash)
	}
	if parts[0] != "pbkdf2-sha256" {
		t.Errorf("algorithm = %q, want pbkdf2-sha256", parts[0])
	}
	if n := MustIterations(hash); n != DefaultIterations {
		t.Errorf("iterations = %d, want %d (>= OWASP's 210k for PBKDF2-HMAC-SHA256)", n, DefaultIterations)
	}
	if DefaultIterations < MinIterations {
		t.Errorf("DefaultIterations %d is below MinIterations %d", DefaultIterations, MinIterations)
	}
	// The iteration count is stored, not only configured, so raising the default
	// later does not invalidate existing passwords.
	if !strings.Contains(hash, "$210000$") {
		t.Errorf("hash = %q, want the iteration count in the stored value", hash)
	}
}

// TestSaltIsRandomPerHash is the other half of the acceptance criterion: two
// hashes of the same password must differ, or a stolen file is one dictionary
// attack rather than one per account.
func TestSaltIsRandomPerHash(t *testing.T) {
	const n = 25
	seen := make(map[string]bool, n)
	salts := make(map[string]bool, n)
	for i := 0; i < n; i++ {
		hash, err := HashPassword(goodPassword)
		if err != nil {
			t.Fatalf("HashPassword: %v", err)
		}
		if seen[hash] {
			t.Fatalf("two hashes of the same password are identical: %s", hash)
		}
		seen[hash] = true
		salts[strings.Split(hash, "$")[2]] = true
	}
	if len(salts) != n {
		t.Errorf("got %d distinct salts for %d hashes, want %d", len(salts), n, n)
	}
	for salt := range salts {
		if len(salt) < 16 {
			t.Errorf("salt %q is %d chars, want at least 16 bytes of base64", salt, len(salt))
		}
	}
}

// TestVerifyPassword accepts the right password and rejects everything else.
func TestVerifyPassword(t *testing.T) {
	hash, err := HashPassword(goodPassword)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if !VerifyPassword(hash, goodPassword) {
		t.Error("the correct password was rejected")
	}
	for _, wrong := range []string{
		"", goodPassword + "x", strings.ToUpper(goodPassword), goodPassword[:len(goodPassword)-1],
		"correct-horse-battery-stapl3",
	} {
		if VerifyPassword(hash, wrong) {
			t.Errorf("VerifyPassword accepted %q", wrong)
		}
	}
}

// TestVerifyRejectsMalformedAndWeakHashes covers the cases an attacker or a
// careless hand-edit could put in users.json. A verifier that "helpfully" accepts
// an unknown algorithm would accept passwords it should reject.
func TestVerifyRejectsMalformedAndWeakHashes(t *testing.T) {
	real, err := HashPassword(goodPassword)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	weak, err := hashWithIterations("weak-password-value", 1_000)
	if err != nil {
		t.Fatalf("weak hash: %v", err)
	}

	cases := []struct {
		name   string
		stored string
	}{
		{"empty", ""},
		{"not a hash at all", goodPassword},
		{"too few parts", "pbkdf2-sha256$210000"},
		{"unknown algorithm", "argon2id$210000$c2FsdA$aGFzaA"},
		{"iterations below the floor", weak},
		{"non-numeric iterations", "pbkdf2-sha256$many$c2FsdA$aGFzaA"},
		{"salt is not base64", "pbkdf2-sha256$210000$!!!$aGFzaA"},
		{"hash is not base64", "pbkdf2-sha256$210000$c2FsdA$!!!"},
		{"salt too short", "pbkdf2-sha256$210000$YQ$aGFzaA"},
		{"real hash with a trailing field", real + "$extra"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if VerifyPassword(tc.stored, goodPassword) {
				t.Error("VerifyPassword accepted a hash it should have refused")
			}
		})
	}
}

// TestWeakHashesAreRefused makes the iteration floor observable: a hash made with
// 1,000 iterations is a *valid* PBKDF2 hash, so only the floor stops it.
func TestWeakHashesAreRefused(t *testing.T) {
	weak, err := hashWithIterations(goodPassword, 1_000)
	if err != nil {
		t.Fatalf("hashWithIterations: %v", err)
	}
	if VerifyPassword(weak, goodPassword) {
		t.Error("a 1,000-iteration hash was accepted; the floor is not being enforced")
	}
	if _, _, _, _, err := parseHash(weak); err != ErrIterationsTooLow {
		t.Errorf("parseHash error = %v, want ErrIterationsTooLow", err)
	}
}

// TestNeedsRehash covers the upgrade path: a valid but old hash is reported as
// needing one, so raising the default later does not leave accounts weak forever.
func TestNeedsRehash(t *testing.T) {
	current, err := HashPassword(goodPassword)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if NeedsRehash(current) {
		t.Error("a current hash was reported as needing a rehash")
	}
	// A hash at a lower-but-accepted count would be reported; build one below the
	// floor to show the "unparseable" branch, which must also be true.
	weak, err := hashWithIterations(goodPassword, 1_000)
	if err != nil {
		t.Fatalf("hashWithIterations: %v", err)
	}
	if !NeedsRehash(weak) {
		t.Error("an old hash was not reported as needing a rehash")
	}
	if !NeedsRehash("not a hash") {
		t.Error("an unparseable hash was not reported as needing a rehash")
	}
}

// TestPasswordPolicy covers the length floor and the predictable-password check.
func TestPasswordPolicy(t *testing.T) {
	cases := []struct {
		password string
		ok       bool
		why      string
	}{
		{goodPassword, true, "a long passphrase"},
		{"aB3$xY9!qL2m", true, "12 characters with several classes"},
		{"short1!", false, "under the length floor"},
		{"password1234", false, "listed, and exactly at the floor"},
		{"123456789012", false, "listed digits"},
		{"administrator", false, "listed, and a real default people ship"},
		{"aaaaaaaaaaaaaa", false, "one character repeated"},
		{"abcabcabcabc", false, "a short unit repeated"},
		{"abababababab", false, "a two-character unit repeated"},
		{"rootroot1234", false, "listed"},
		{"gateway12345", false, "listed, and predictable for this project specifically"},
		{"   ", false, "whitespace only"},
	}
	for _, tc := range cases {
		t.Run(tc.why, func(t *testing.T) {
			err := CheckPolicy(tc.password)
			if tc.ok && err != nil {
				t.Errorf("CheckPolicy(%q) = %v, want nil", tc.password, err)
			}
			if !tc.ok && err == nil {
				t.Errorf("CheckPolicy(%q) = nil, want a rejection", tc.password)
			}
			// HashPassword must enforce the same policy, not a separate one.
			_, hashErr := HashPassword(tc.password)
			if (hashErr == nil) != tc.ok {
				t.Errorf("HashPassword(%q) error = %v, consistent with CheckPolicy = %v", tc.password, hashErr, tc.ok)
			}
		})
	}
}

// TestGeneratedPasswordsAreUsable is about the bootstrap path: T7 prints one of
// these into a log and a human types it, so it must satisfy the policy, contain
// all three character classes, and avoid the characters people mistype.
func TestGeneratedPasswordsAreUsable(t *testing.T) {
	seen := make(map[string]bool, 20)
	for i := 0; i < 20; i++ {
		pw, err := generateWithDeadline(t)
		if err != nil {
			t.Fatalf("GeneratePassword: %v", err)
		}
		if err := CheckPolicy(pw); err != nil {
			t.Fatalf("generated password %q failed the policy: %v", pw, err)
		}
		if seen[pw] {
			t.Fatalf("GeneratePassword returned %q twice", pw)
		}
		seen[pw] = true

		var hasLower, hasUpper, hasDigit bool
		for _, r := range pw {
			switch {
			case r >= 'a' && r <= 'z':
				hasLower = true
			case r >= 'A' && r <= 'Z':
				hasUpper = true
			case r >= '0' && r <= '9':
				hasDigit = true
			}
			// The characters a human mistypes when copying from a log.
			if strings.ContainsRune("O0lI1", r) {
				t.Errorf("generated password %q contains the ambiguous character %q", pw, r)
			}
		}
		if !hasLower || !hasUpper || !hasDigit {
			t.Errorf("generated password %q is missing a character class (lower=%v upper=%v digit=%v)",
				pw, hasLower, hasUpper, hasDigit)
		}
	}
}

// generateWithDeadline runs GeneratePassword with a time limit.
//
// The reason this exists: a rejection-sampling loop whose limit is computed with
// the wrong integer width does not return a wrong character, it never returns at
// all. The first version of randomFrom computed `byte(256 - 256%len)`, which is
// byte(256) == 0 for any set size that divides 256 — and the digit set has exactly
// 8 characters, so every call hung. A test that merely calls the function then
// hangs with it; this turns that into a failure with a diagnosis.
func generateWithDeadline(t *testing.T) (string, error) {
	t.Helper()
	type result struct {
		password string
		err      error
	}
	done := make(chan result, 1)
	go func() {
		pw, err := GeneratePassword()
		done <- result{pw, err}
	}()
	select {
	case r := <-done:
		return r.password, r.err
	case <-time.After(10 * time.Second):
		t.Fatal("GeneratePassword did not return within 10s: a rejection-sampling loop is not terminating")
		return "", nil
	}
}

// TestStoreFileContainsNoPlaintext is the acceptance criterion on the artefact
// rather than on the function: read the file an operator would read and grep it.
func TestStoreFileContainsNoPlaintext(t *testing.T) {
	dir := t.TempDir()
	path := DefaultPath(dir)
	s := New(path)
	if _, err := s.Create(CreateOptions{Username: "alice", Password: goodPassword, Role: RoleAdmin}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := s.Save(); err != nil {
		t.Fatalf("save: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	text := string(raw)
	if strings.Contains(text, goodPassword) {
		t.Fatalf("users.json contains the password in plaintext:\n%s", text)
	}
	// The whole password, and any fragment long enough to be a real leak.
	for _, fragment := range []string{goodPassword, "correct-horse", "battery-staple", "horse-battery"} {
		if strings.Contains(text, fragment) {
			t.Errorf("users.json contains %q", fragment)
		}
	}
	if !strings.Contains(text, "pbkdf2-sha256$") {
		t.Errorf("users.json does not look like it stores a PBKDF2 hash:\n%s", text)
	}
	// And the file is not world readable: it is a credential store.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("mode = %o, want 600", perm)
	}
}

// TestStoreRoundTrip is the load path, including the fields a hand-written file
// may be missing.
func TestStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := DefaultPath(dir)
	first := New(path)
	admin, err := first.Create(CreateOptions{Username: "root", Password: goodPassword, Role: RoleAdmin})
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}
	if _, err := first.Create(CreateOptions{Username: "bob", Password: "another-good-passphrase", Role: RoleUser}); err != nil {
		t.Fatalf("create user: %v", err)
	}
	if err := first.MarkLogin("bob"); err != nil {
		t.Fatalf("mark login: %v", err)
	}
	if err := first.Save(); err != nil {
		t.Fatalf("save: %v", err)
	}

	second := New(path)
	if err := second.Load(); err != nil {
		t.Fatalf("load: %v", err)
	}
	if second.Len() != 2 {
		t.Fatalf("loaded %d users, want 2", second.Len())
	}
	got, err := second.Get("root")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.ID != admin.ID {
		t.Errorf("id = %q, want %q (the id must be stable across a restart)", got.ID, admin.ID)
	}
	if got.Role != RoleAdmin || got.Status != StatusActive {
		t.Errorf("role=%q status=%q, want admin/active", got.Role, got.Status)
	}
	if !VerifyPassword(got.PasswordHash, goodPassword) {
		t.Error("the password does not verify after a reload")
	}
	if !second.HasAdmin() {
		t.Error("HasAdmin is false after loading a directory with an admin")
	}
	// The password hash must not travel through the view type.
	if v := got.View(); v.Username == "" {
		t.Error("View is empty")
	} else if strings.Contains(strings.ToLower(mustJSON(t, v)), "password") {
		t.Error("View carries a password field")
	}
}

// TestLoadFillsMissingFields: a hand-written or older file must not leave a user
// with an empty role that every later check has to special-case.
func TestLoadFillsMissingFields(t *testing.T) {
	dir := t.TempDir()
	path := DefaultPath(dir)
	// No role, no status, uppercase username.
	if err := os.WriteFile(path, []byte(`{"schema_version":1,"users":[{"id":"usr_x","username":"Carol"}]}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	s := New(path)
	if err := s.Load(); err != nil {
		t.Fatalf("load: %v", err)
	}
	u, err := s.Get("carol")
	if err != nil {
		t.Fatalf("get (lower-cased lookup): %v", err)
	}
	if u.Role != RoleUser {
		t.Errorf("role = %q, want the default %q", u.Role, RoleUser)
	}
	if u.Status != StatusActive {
		t.Errorf("status = %q, want the default %q", u.Status, StatusActive)
	}
	// And it must not be usable as a login, since there is no password.
	if _, err := s.Verify("carol", "anything"); err == nil {
		t.Error("an account with no password hash authenticated")
	}
}

// TestLoadRejectsCorruptFileWithoutFallingBack: a rolled-back user directory would
// silently re-grant an admin role to a demoted account, so this is an error the
// caller must see — the same reasoning that makes the key file fatal.
func TestLoadRejectsCorruptFileWithoutFallingBack(t *testing.T) {
	dir := t.TempDir()
	path := DefaultPath(dir)
	s := New(path)
	if _, err := s.Create(CreateOptions{Username: "root", Password: goodPassword, Role: RoleAdmin}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := s.Save(); err != nil {
		t.Fatalf("save: %v", err)
	}
	// Two saves so a backup exists, then corrupt the primary.
	if _, err := s.Create(CreateOptions{Username: "bob", Password: "another-good-passphrase"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := s.Save(); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("corrupt: %v", err)
	}

	fresh := New(path)
	if err := fresh.Load(); err == nil {
		t.Error("Load accepted a corrupt users.json")
	}
	if fresh.Len() != 0 {
		t.Errorf("the store holds %d users after a refused load, want 0", fresh.Len())
	}
}

// TestMissingFileIsNotAnError: the first run has no accounts yet, and T7 decides
// what to do about that.
func TestMissingFileIsNotAnError(t *testing.T) {
	s := New(t.TempDir() + "/users.json")
	if err := s.Load(); err != nil {
		t.Errorf("Load on a missing file returned %v, want nil", err)
	}
	if s.HasAdmin() {
		t.Error("HasAdmin is true on an empty directory")
	}
}

// TestVerifyGivesOneErrorForEveryFailure is FR-14.4: an unknown user, a disabled
// account and a wrong password must be indistinguishable to the caller.
func TestVerifyGivesOneErrorForEveryFailure(t *testing.T) {
	s := New("")
	if _, err := s.Create(CreateOptions{Username: "alice", Password: goodPassword}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.Create(CreateOptions{Username: "gone", Password: goodPassword}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := s.SetStatus("gone", StatusDisabled); err != nil {
		t.Fatalf("disable: %v", err)
	}

	cases := []struct {
		name     string
		username string
		password string
	}{
		{"unknown user", "nobody", goodPassword},
		{"wrong password", "alice", "not-the-password"},
		{"disabled account", "gone", goodPassword},
		{"malformed username", "!!", goodPassword},
		{"empty username", "", goodPassword},
		{"empty password", "alice", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.Verify(tc.username, tc.password)
			if err != ErrInvalidCredentials {
				t.Errorf("err = %v, want ErrInvalidCredentials for every failure mode", err)
			}
		})
	}

	// The one success, to show the check above is not vacuous.
	got, err := s.Verify("alice", goodPassword)
	if err != nil {
		t.Fatalf("alice could not log in: %v", err)
	}
	if got.Username != "alice" {
		t.Errorf("username = %q, want alice", got.Username)
	}
}

// TestVerifyIsCaseInsensitive: "Admin" and "admin" must not be two accounts.
func TestVerifyIsCaseInsensitive(t *testing.T) {
	s := New("")
	if _, err := s.Create(CreateOptions{Username: "Alice", Password: goodPassword, Role: RoleAdmin}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.Create(CreateOptions{Username: "alice", Password: goodPassword}); err == nil {
		t.Error("a second account differing only in case was created")
	}
	if _, err := s.Verify("ALICE", goodPassword); err != nil {
		t.Errorf("Verify(ALICE) = %v, want success", err)
	}
}

// TestLastAdminIsProtected covers FR-14.9: three ways to lose the last admin, all
// refused. Without this a console click can lock everyone out of the management
// surface, and the only repair is a shell on the box.
func TestLastAdminIsProtected(t *testing.T) {
	s := New("")
	if _, err := s.Create(CreateOptions{Username: "root", Password: goodPassword, Role: RoleAdmin}); err != nil {
		t.Fatalf("create: %v", err)
	}
	// A second admin, so the first is no longer the last.
	if _, err := s.Create(CreateOptions{Username: "root2", Password: goodPassword, Role: RoleAdmin}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := s.SetRole("root2", RoleUser); err != nil {
		t.Fatalf("demoting one of two admins: %v", err)
	}
	if err := s.SetStatus("root2", StatusDisabled); err != nil {
		t.Fatalf("disabling one of two admins: %v", err)
	}

	t.Run("demote the last one", func(t *testing.T) {
		if err := s.SetRole("root", RoleUser); err != ErrLastAdmin {
			t.Errorf("err = %v, want ErrLastAdmin", err)
		}
	})
	t.Run("disable the last one", func(t *testing.T) {
		if err := s.SetStatus("root", StatusDisabled); err != ErrLastAdmin {
			t.Errorf("err = %v, want ErrLastAdmin", err)
		}
	})
	t.Run("delete the last one", func(t *testing.T) {
		if err := s.Delete("root"); err != ErrLastAdmin {
			t.Errorf("err = %v, want ErrLastAdmin", err)
		}
	})
	// A disabled admin does not count as one: "the last *active* admin" is the
	// thing that must never disappear.
	if err := s.SetStatus("root2", StatusActive); err != nil {
		t.Fatalf("re-enable: %v", err)
	}
	if err := s.SetRole("root2", RoleAdmin); err != nil {
		t.Fatalf("re-promote: %v", err)
	}
	if err := s.Delete("root"); err != nil {
		t.Errorf("deleting an admin while another is active: %v", err)
	}
}

// TestSetPasswordAndRehash: both replace the stored hash, and the old password
// stops working.
func TestSetPasswordAndRehash(t *testing.T) {
	s := New("")
	if _, err := s.Create(CreateOptions{Username: "alice", Password: goodPassword}); err != nil {
		t.Fatalf("create: %v", err)
	}
	const replacement = "a-completely-different-passphrase"
	if err := s.SetPassword("alice", replacement); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	if _, err := s.Verify("alice", goodPassword); err == nil {
		t.Error("the old password still works after SetPassword")
	}
	if _, err := s.Verify("alice", replacement); err != nil {
		t.Errorf("the new password does not work: %v", err)
	}
	// Rehash upgrades the stored form without changing the password.
	if err := s.Rehash("alice", replacement); err != nil {
		t.Fatalf("Rehash: %v", err)
	}
	if _, err := s.Verify("alice", replacement); err != nil {
		t.Errorf("Rehash broke the password: %v", err)
	}
	// The policy applies to a reset too.
	if err := s.SetPassword("alice", "short"); err == nil {
		t.Error("SetPassword accepted a password that fails the policy")
	}
}

// TestSetPasswordInvalidatesSessions is FR-14.10 on the administrative path.
//
// An administrator resets a password *because* the account's sessions are suspect —
// a lost laptop, a leaver, a credential seen where it should not be. If the reset
// left those sessions working it would accomplish nothing, and the reset is the only
// moment the administrator has to act on it. So SetPassword bumps the session epoch
// and every cookie issued under the old password stops working at once.
//
// This also means "revoke all of this account's sessions" needs no separate
// endpoint: resetting the password is it.
func TestSetPasswordInvalidatesSessions(t *testing.T) {
	s := New("")
	user, err := s.Create(CreateOptions{Username: "alice", Password: goodPassword})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// A session minted under the current epoch.
	if err := s.Usable(user.ID, user.SessionEpoch); err != nil {
		t.Fatalf("a fresh session should be usable: %v", err)
	}
	stale := user.SessionEpoch

	if err := s.SetPassword("alice", "a-completely-different-passphrase"); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	if err := s.Usable(user.ID, stale); !errors.Is(err, ErrSessionStale) {
		t.Errorf("the old session survived a password reset: %v", err)
	}
	// A session minted after the reset works, so this is a revocation and not a
	// lockout of the account.
	current, err := s.Get("alice")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if err := s.Usable(current.ID, current.SessionEpoch); err != nil {
		t.Errorf("a session under the new epoch was refused: %v", err)
	}
}

// TestDisableInvalidatesSessionsWithoutChangingTheEpoch is the other half, and it
// explains why SetStatus does not need to bump anything: the guard checks the
// account's status on every request, so a disabled account's sessions stop working
// on the very next request without the epoch moving at all.
func TestDisableInvalidatesSessionsWithoutChangingTheEpoch(t *testing.T) {
	s := New("")
	user, err := s.Create(CreateOptions{Username: "alice", Password: goodPassword})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := s.SetStatus("alice", StatusDisabled); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if err := s.Usable(user.ID, user.SessionEpoch); !errors.Is(err, ErrNotActive) {
		t.Errorf("a disabled account's session is still usable: %v", err)
	}
	after, err := s.Get("alice")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if after.SessionEpoch != user.SessionEpoch {
		t.Errorf("the epoch moved (%d → %d); disabling should not need it to",
			user.SessionEpoch, after.SessionEpoch)
	}
	if err := s.SetStatus("alice", StatusActive); err != nil {
		t.Fatalf("re-enable: %v", err)
	}
	if err := s.Usable(after.ID, after.SessionEpoch); err != nil {
		t.Errorf("re-enabling did not restore the session: %v", err)
	}
}

// TestSaveIsStable: the file is sorted by username, so a save that changed nothing
// produces no diff. An unstable file makes a real change invisible in review.
func TestSaveIsStable(t *testing.T) {
	dir := t.TempDir()
	path := DefaultPath(dir)
	s := New(path)
	for _, name := range []string{"zoe", "alice", "mallory", "bob"} {
		if _, err := s.Create(CreateOptions{Username: name, Password: goodPassword}); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
	}
	if err := s.Save(); err != nil {
		t.Fatalf("save: %v", err)
	}
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if err := s.Save(); err != nil {
		t.Fatalf("save again: %v", err)
	}
	second, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	// The timestamp inside changes, so compare the user order rather than bytes.
	if !strings.Contains(string(first), `"alice"`) {
		t.Errorf("users.json looks wrong: %s", first)
	}
	if strings.Index(string(second), `"alice"`) > strings.Index(string(second), `"bob"`) {
		t.Errorf("users are not sorted by username: %s", second)
	}
}

// TestMarkLoginRecordsTheTime backs FR-14.8's "recent login" column.
func TestMarkLoginRecordsTheTime(t *testing.T) {
	s := New("")
	if _, err := s.Create(CreateOptions{Username: "alice", Password: goodPassword}); err != nil {
		t.Fatalf("create: %v", err)
	}
	before := time.Now().UTC()
	if err := s.MarkLogin("alice"); err != nil {
		t.Fatalf("MarkLogin: %v", err)
	}
	u, err := s.Get("alice")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if u.LastLoginAt == nil {
		t.Fatal("last_login_at is nil after a login")
	}
	if u.LastLoginAt.Before(before.Add(-time.Second)) {
		t.Errorf("last_login_at = %v, want about now", u.LastLoginAt)
	}
	// A never-logged-in account carries an explicit absence, not year 1.
	bob, err := s.Create(CreateOptions{Username: "bob", Password: goodPassword})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if bob.LastLoginAt != nil {
		t.Errorf("a new account has last_login_at = %v, want nil", bob.LastLoginAt)
	}
}

// mustJSON renders a value for a substring assertion.
func mustJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(data)
}

// hashWithIterations builds a hash at a chosen iteration count, so the floor can be
// tested without changing the package default.
func hashWithIterations(password string, iterations int) (string, error) {
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	sum, err := derive(password, salt, iterations)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s$%d$%s$%s", algorithmPrefix, iterations,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(sum)), nil
}

// TestVerifySpendsTheSameTimeOnRightAndWrong is the "恒定时间比较" half of the
// acceptance criterion, measured rather than asserted by reading the source.
//
// The property that matters is not that the byte comparison is constant time — it
// is that a caller cannot tell a correct password from a wrong one by how long the
// request took. A verifier that returned early on a length mismatch, or that skipped
// the derivation for a malformed stored hash, would leak exactly that.
//
// The margin is deliberately wide (0.5x to 2x) because this is a wall-clock
// measurement: both paths must do the same 210k-iteration derivation, and the only
// way to fail is for one of them to skip work entirely, which is a large difference
// rather than a marginal one.
func TestVerifySpendsTheSameTimeOnRightAndWrong(t *testing.T) {
	hash, err := HashPassword(goodPassword)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	wrong := "definitely-not-the-password"

	// Warm up, so the first call's allocation and page faults do not land in the
	// measurement.
	for i := 0; i < 3; i++ {
		VerifyPassword(hash, goodPassword)
		VerifyPassword(hash, wrong)
	}

	const rounds = 20
	start := time.Now()
	for i := 0; i < rounds; i++ {
		if !VerifyPassword(hash, goodPassword) {
			t.Fatal("the correct password was rejected")
		}
	}
	correct := time.Since(start)

	start = time.Now()
	for i := 0; i < rounds; i++ {
		if VerifyPassword(hash, wrong) {
			t.Fatal("a wrong password was accepted")
		}
	}
	incorrect := time.Since(start)

	// A path that did no work at all would be orders of magnitude faster; guard
	// against measuring nothing.
	if correct < 10*time.Millisecond {
		t.Skipf("the correct path took only %v; the machine is too fast to measure this", correct)
	}
	ratio := float64(incorrect) / float64(correct)
	if ratio < 0.5 || ratio > 2.0 {
		t.Errorf("a wrong password took %v against %v for the right one (ratio %.2f); "+
			"verification is not spending the same work on both", incorrect, correct, ratio)
	}
	t.Logf("right=%v wrong=%v ratio=%.2f", correct.Round(time.Millisecond),
		incorrect.Round(time.Millisecond), ratio)
}

// TestVerifySpendsTheSameTimeOnUnknownUser is the other half: a login for a
// username that does not exist must cost what a login for one that does, or the
// public /admin surface becomes a username oracle by timing (FR-14.4).
func TestVerifySpendsTheSameTimeOnUnknownUser(t *testing.T) {
	s := New("")
	if _, err := s.Create(CreateOptions{Username: "alice", Password: goodPassword}); err != nil {
		t.Fatalf("create: %v", err)
	}
	// Warm up.
	for i := 0; i < 3; i++ {
		s.Verify("alice", goodPassword)
		s.Verify("nobody", goodPassword)
	}

	const rounds = 20
	start := time.Now()
	for i := 0; i < rounds; i++ {
		s.Verify("alice", goodPassword)
	}
	known := time.Since(start)

	start = time.Now()
	for i := 0; i < rounds; i++ {
		if _, err := s.Verify("nobody", goodPassword); err != ErrInvalidCredentials {
			t.Fatalf("an unknown user verified: %v", err)
		}
	}
	unknown := time.Since(start)

	if known < 10*time.Millisecond {
		t.Skipf("the known-user path took only %v; the machine is too fast to measure this", known)
	}
	ratio := float64(unknown) / float64(known)
	if ratio < 0.5 || ratio > 2.0 {
		t.Errorf("an unknown user took %v against %v for a known one (ratio %.2f); "+
			"the login endpoint would enumerate usernames", unknown, known, ratio)
	}
	t.Logf("known=%v unknown=%v ratio=%.2f", known.Round(time.Millisecond),
		unknown.Round(time.Millisecond), ratio)
}
