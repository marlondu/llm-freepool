package auth

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestTokenSessionShapeIsUnchanged is the compatibility half of FR-14.13: a
// session issued against the static token must still be the three-part value the
// previous build wrote, or every open console is logged out by the upgrade and any
// script that parses a cookie breaks.
func TestTokenSessionShapeIsUnchanged(t *testing.T) {
	now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	s := NewSessions("token-secret", time.Hour)

	value, err := s.Issue(now)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	parts := strings.Split(value, ".")
	if len(parts) != 3 {
		t.Fatalf("token session has %d parts, want 3: %q", len(parts), value)
	}
	p, err := s.Parse(value, now)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !p.Token {
		t.Error("a token session did not report Token")
	}
	if p.UserID != "" {
		t.Errorf("a token session carries a user id %q", p.UserID)
	}
}

// TestAccountSessionCarriesIDAndRole is FR-14.4's payload requirement.
func TestAccountSessionCarriesIDAndRole(t *testing.T) {
	now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	s := NewSessions("token-secret", time.Hour)

	value, err := s.IssueFor(now, Principal{UserID: "usr_abc123", Role: "user"})
	if err != nil {
		t.Fatalf("IssueFor: %v", err)
	}
	if strings.Count(value, ".") != 5 {
		t.Fatalf("account session = %q, want six parts carrying id, role and epoch", value)
	}
	p, err := s.Parse(value, now)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.Token {
		t.Error("an account session reported Token")
	}
	if p.UserID != "usr_abc123" {
		t.Errorf("user id = %q, want usr_abc123", p.UserID)
	}
	if p.Role != "user" {
		t.Errorf("role = %q, want user", p.Role)
	}
	if got := p.String(); got != "user:usr_abc123" {
		t.Errorf("String() = %q, want user:usr_abc123", got)
	}
	// With a name resolved, the label prefers the name.
	if got := p.Named("alice").String(); got != "user:alice" {
		t.Errorf("Named().String() = %q, want user:alice", got)
	}
}

// TestEpochRoundTrips is what makes a stateless session revocable: the epoch the
// account had when the cookie was minted must come back out of it.
func TestEpochRoundTrips(t *testing.T) {
	now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	s := NewSessions("token-secret", time.Hour)
	for _, epoch := range []int{0, 1, 7, 4294967296} {
		value, err := s.IssueFor(now, Principal{UserID: "usr_abc", Role: "admin", Epoch: epoch})
		if err != nil {
			t.Fatalf("IssueFor(epoch=%d): %v", epoch, err)
		}
		p, err := s.Parse(value, now)
		if err != nil {
			t.Fatalf("Parse(epoch=%d): %v", epoch, err)
		}
		if p.Epoch != epoch {
			t.Errorf("epoch = %d, want %d", p.Epoch, epoch)
		}
	}
}

// TestEpochCannotBeTampered: bumping the epoch server-side has to actually
// invalidate the cookie, so the epoch must be inside the signature.
func TestEpochCannotBeTampered(t *testing.T) {
	now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	s := NewSessions("token-secret", time.Hour)
	value, err := s.IssueFor(now, Principal{UserID: "usr_abc", Role: "user", Epoch: 0})
	if err != nil {
		t.Fatalf("IssueFor: %v", err)
	}
	parts := strings.Split(value, ".")
	// Claim a higher epoch while keeping the old signature.
	forged := strings.Join([]string{parts[0], parts[1], parts[2], parts[3], "999", parts[5]}, ".")
	if _, err := s.Parse(forged, now); err == nil {
		t.Error("a cookie with a rewritten epoch verified; bumping the epoch would revoke nothing")
	}
	// A negative or non-numeric epoch is malformed, not "epoch 0".
	for _, bad := range []string{"-1", "abc"} {
		attempt := strings.Join([]string{parts[0], parts[1], parts[2], parts[3], bad, parts[5]}, ".")
		if _, err := s.Parse(attempt, now); err == nil {
			t.Errorf("an epoch of %q was accepted", bad)
		}
	}
}

// TestFivePartAccountSessionIsAccepted: the brief T8 shape must keep verifying with
// epoch 0, so a cookie minted between T8 and T7 is not a logout.
func TestFivePartAccountSessionIsAccepted(t *testing.T) {
	now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	s := NewSessions("token-secret", time.Hour)
	payload := strconv.FormatInt(now.Add(time.Hour).Unix(), 10) + ".0011223344.usr_abc.user"
	legacy := payload + "." + s.sign(payload)

	p, err := s.Parse(legacy, now)
	if err != nil {
		t.Fatalf("a five-part session was rejected: %v", err)
	}
	if p.UserID != "usr_abc" || p.Role != "user" {
		t.Errorf("parsed %+v, want usr_abc/user", p)
	}
	if p.Epoch != 0 {
		t.Errorf("epoch = %d, want 0 for the epoch-less shape", p.Epoch)
	}
}

// TestIssueForRefusesAnAccountSessionWithoutARole: a session with an id and no
// role would authorise nothing and confuse every later reader.
func TestIssueForRefusesAnAccountSessionWithoutARole(t *testing.T) {
	s := NewSessions("token-secret", time.Hour)
	if _, err := s.IssueFor(time.Now(), Principal{UserID: "usr_abc"}); err == nil {
		t.Error("a session with a user id and no role was issued")
	}
}

// TestPayloadCannotBeTampered is the whole security argument for putting the role
// in the payload: an unsigned role would be a suggestion.
func TestPayloadCannotBeTampered(t *testing.T) {
	now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	s := NewSessions("token-secret", time.Hour)
	value, err := s.IssueFor(now, Principal{UserID: "usr_abc123", Role: "user"})
	if err != nil {
		t.Fatalf("IssueFor: %v", err)
	}
	parts := strings.Split(value, ".")

	tampered := []struct {
		name  string
		value string
	}{
		{"role escalated to admin", strings.Join([]string{parts[0], parts[1], parts[2], "admin", parts[4]}, ".")},
		{"user id swapped", strings.Join([]string{parts[0], parts[1], "usr_other", parts[3], parts[4]}, ".")},
		{"expiry extended", strings.Join([]string{"99999999999", parts[1], parts[2], parts[3], parts[4]}, ".")},
		{"role dropped", parts[0] + "." + parts[1] + "." + parts[4]},
		{"signature dropped", strings.Join(parts[:4], ".")},
		{"extra field", value + ".extra"},
		{"empty", ""},
		{"not a session", "hello"},
	}
	for _, tc := range tampered {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.Parse(tc.value, now); err == nil {
				t.Error("a tampered session verified")
			}
		})
	}
}

// TestAnotherSecretCannotVerify: the signature must bind to the secret, so a
// session from one deployment is not valid in another that happens to share a
// cookie name.
func TestAnotherSecretCannotVerify(t *testing.T) {
	now := time.Now()
	mine := NewSessions("secret-one", time.Hour)
	theirs := NewSessions("secret-two", time.Hour)
	value, err := mine.IssueFor(now, Principal{UserID: "usr_abc", Role: "admin"})
	if err != nil {
		t.Fatalf("IssueFor: %v", err)
	}
	if _, err := theirs.Parse(value, now); err == nil {
		t.Error("a session signed with a different secret verified")
	}
}

// TestExpiredSessionIsRejected, including the boundary: a session is valid up to
// the second it expires and not after.
func TestExpiredSessionIsRejected(t *testing.T) {
	issued := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	s := NewSessions("token-secret", time.Hour)
	value, err := s.IssueFor(issued, Principal{UserID: "usr_abc", Role: "admin"})
	if err != nil {
		t.Fatalf("IssueFor: %v", err)
	}
	if _, err := s.Parse(value, issued.Add(59*time.Minute)); err != nil {
		t.Errorf("a session 59 minutes old was rejected: %v", err)
	}
	if _, err := s.Parse(value, issued.Add(61*time.Minute)); err == nil {
		t.Error("a session 61 minutes old with a 1h TTL was accepted")
	}
}

// TestOldFormatStillVerifies is the upgrade path: a cookie written by the previous
// build (three parts) must keep working, or the deployment logs everyone out.
func TestOldFormatStillVerifies(t *testing.T) {
	now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	s := NewSessions("token-secret", time.Hour)

	// Hand-built exactly as the pre-T8 code did: expiry, nonce, signature. The
	// expiry is computed rather than hardcoded — a literal one is a fixture that
	// silently expires and then fails as "invalid session" for the wrong reason.
	payload := strconv.FormatInt(now.Add(time.Hour).Unix(), 10) + ".0011223344556677"
	legacy := payload + "." + s.sign(payload)

	p, err := s.Parse(legacy, now)
	if err != nil {
		t.Fatalf("a pre-T8 cookie was rejected: %v", err)
	}
	if !p.Token {
		t.Error("a pre-T8 cookie did not parse as a token session")
	}
	// And Verify, the old entry point, still works.
	if err := s.Verify(legacy, now); err != nil {
		t.Errorf("Verify on a pre-T8 cookie: %v", err)
	}
}

// TestEveryFailureIsTheSameError: a caller cannot tell an expired cookie from a
// forged one, and the caller has nothing useful to do differently. Telling them
// apart would tell an attacker holding a stolen cookie whether it is worth
// replaying.
func TestEveryFailureIsTheSameError(t *testing.T) {
	now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	s := NewSessions("token-secret", time.Hour)
	good, err := s.IssueFor(now, Principal{UserID: "usr_abc", Role: "admin"})
	if err != nil {
		t.Fatalf("IssueFor: %v", err)
	}
	for _, bad := range []string{
		"", "x", "a.b", "a.b.c.d", good + "x", strings.ToUpper(good),
	} {
		if _, err := s.Parse(bad, now); err != ErrBadSession {
			t.Errorf("Parse(%q) = %v, want ErrBadSession for every failure", bad, err)
		}
	}
}
