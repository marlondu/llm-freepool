package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"llm-api-gateway/internal/account"
	"llm-api-gateway/internal/auth"
	"llm-api-gateway/internal/pool"
	"llm-api-gateway/internal/probe"
)

// throttlePolicy is a small, readable policy: three failures per account, a two
// second first step, and the per-address limit far away so the account limit is the
// one under test.
func throttlePolicy() account.ThrottlePolicy {
	return account.ThrottlePolicy{
		AccountFailures: 3,
		AccountBase:     2 * time.Second,
		AccountMax:      time.Minute,
		IPFailures:      1000,
		IPMax:           time.Minute,
		Decay:           10 * time.Minute,
	}
}

// throttledServer is a server with an account directory and a throttle with an
// injectable clock.
func throttledServer(t *testing.T) (*Server, *account.Store, *account.Throttle, *manualClock) {
	t.Helper()
	accounts := account.New("")
	if _, err := accounts.Create(account.CreateOptions{
		Username: "alice", Password: testPassword, Role: account.RoleUser,
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := accounts.Create(account.CreateOptions{
		Username: "root", Password: testPassword, Role: account.RoleAdmin,
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	th := account.NewThrottle(throttlePolicy())
	clk := &manualClock{t: time.Date(2026, 9, 29, 9, 0, 0, 0, time.UTC)}
	th.SetClock(clk.Now)
	return &Server{
		Accounts: accounts, Throttle: th, Pool: pool.New(),
		Budget: probe.NewBudget(), Started: time.Now(),
	}, accounts, th, clk
}

// manualClock lets a test move time forward without sleeping.
type manualClock struct{ t time.Time }

func (c *manualClock) Now() time.Time          { return c.t }
func (c *manualClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// attempt performs a password login from an address.
func attempt(t *testing.T, s *Server, username, password, ip string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/admin/api/login",
		strings.NewReader(`{"username":"`+username+`","password":"`+password+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(auth.CSRFHeader, "1")
	req.RemoteAddr = ip + ":54321"
	rec := httptest.NewRecorder()
	s.Routes(auth.NewAdminAuth(adminToken)).ServeHTTP(rec, req)
	return rec
}

// TestConsecutiveFailuresTriggerBackoff is FR-14.5's acceptance point at the
// endpoint: the attempts below the threshold are refused normally, and the one after
// gets 429 with a Retry-After.
func TestConsecutiveFailuresTriggerBackoff(t *testing.T) {
	s, _, _, _ := throttledServer(t)
	const ip = "203.0.113.30"

	for i := 1; i <= 3; i++ {
		rec := attempt(t, s, "alice", "wrong", ip)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("failure %d = %d, want 401", i, rec.Code)
		}
	}
	rec := attempt(t, s, "alice", "wrong", ip)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("the attempt after the threshold = %d, want 429 (body %s)", rec.Code, rec.Body.String())
	}
	if code := errorCode(t, rec); code != "login_throttled" {
		t.Errorf("code = %q, want login_throttled", code)
	}
	retry := rec.Header().Get("Retry-After")
	if retry == "" {
		t.Fatal("a 429 without Retry-After; a client cannot know when to come back")
	}
	seconds, err := strconv.Atoi(retry)
	if err != nil || seconds < 1 {
		t.Errorf("Retry-After = %q, want a positive number of seconds", retry)
	}
}

// TestCorrectPasswordDoesNotBypassBackoff: the limiter must not be fooled by
// sending the right password, or it would be a lockout an attacker can ignore.
func TestCorrectPasswordDoesNotBypassBackoff(t *testing.T) {
	s, _, _, _ := throttledServer(t)
	const ip = "203.0.113.31"
	for i := 0; i < 3; i++ {
		attempt(t, s, "alice", "wrong", ip)
	}
	rec := attempt(t, s, "alice", testPassword, ip)
	if rec.Code != http.StatusTooManyRequests {
		t.Errorf("the correct password during a backoff = %d, want 429", rec.Code)
	}
}

// TestBackoffExpiresWithoutRestarting: the wait is real but finite, and time
// passing is enough. Nothing about it needs a restart or an operator.
func TestBackoffExpiresWithoutRestarting(t *testing.T) {
	s, _, _, clk := throttledServer(t)
	const ip = "203.0.113.32"
	for i := 0; i < 3; i++ {
		attempt(t, s, "alice", "wrong", ip)
	}
	if rec := attempt(t, s, "alice", testPassword, ip); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("during the backoff = %d, want 429", rec.Code)
	}
	clk.advance(3 * time.Second)
	if rec := attempt(t, s, "alice", testPassword, ip); rec.Code != http.StatusOK {
		t.Errorf("after the wait elapsed = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
}

// TestNeighboursAttackIsNotOurProblem is the isolation criterion at the endpoint:
// brute-forcing one account must not lock out another.
func TestNeighboursAttackIsNotOurProblem(t *testing.T) {
	s, _, _, _ := throttledServer(t)
	const attacker = "198.51.100.66"

	for i := 0; i < 6; i++ {
		attempt(t, s, "alice", "wrong", attacker)
	}
	if rec := attempt(t, s, "alice", testPassword, attacker); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("the attacked account is not throttled: %d", rec.Code)
	}
	// Somebody else, from the same address, logs in normally.
	rec := attempt(t, s, "root", testPassword, attacker)
	if rec.Code != http.StatusOK {
		t.Errorf("root is locked out by an attack on alice: %d (body %s)", rec.Code, rec.Body.String())
	}
}

// TestBackoffIsPerAddress: alice being attacked from one address says nothing about
// alice logging in from another, which is what a person whose IP changed looks like.
func TestBackoffIsPerAddress(t *testing.T) {
	s, _, _, _ := throttledServer(t)
	for i := 0; i < 3; i++ {
		attempt(t, s, "alice", "wrong", "203.0.113.40")
	}
	if rec := attempt(t, s, "alice", "wrong", "203.0.113.40"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("the attacked address is not throttled: %d", rec.Code)
	}
	if rec := attempt(t, s, "alice", testPassword, "198.51.100.41"); rec.Code != http.StatusOK {
		t.Errorf("alice cannot log in from an address that never failed: %d", rec.Code)
	}
}

// TestSuccessClearsTheCounter: getting it right after a couple of typos should not
// leave a countdown running for the next attempt.
func TestSuccessClearsTheCounter(t *testing.T) {
	s, _, th, _ := throttledServer(t)
	const ip = "203.0.113.43"
	attempt(t, s, "alice", "wrong", ip)
	attempt(t, s, "alice", "wrong", ip)
	if n := th.AccountFailures("alice"); n != 2 {
		t.Fatalf("AccountFailures = %d, want 2", n)
	}
	if rec := attempt(t, s, "alice", testPassword, ip); rec.Code != http.StatusOK {
		t.Fatalf("login = %d", rec.Code)
	}
	if n := th.AccountFailures("alice"); n != 0 {
		t.Errorf("AccountFailures = %d after a successful login, want 0", n)
	}
}

// TestThrottleIsCheckedBeforeTheExpensiveHash is the reason the limiter is in the
// gateway rather than only in nginx: a verification costs a 210,000-iteration
// derivation, about 24 ms measured here. A blocked attempt that still paid that
// would be spending the CPU the backoff exists to save.
//
// The assertion is on the wall clock, with a margin wide enough to be about the
// difference between "one derivation" and "none" rather than about noise.
func TestThrottleIsCheckedBeforeTheExpensiveHash(t *testing.T) {
	s, _, _, _ := throttledServer(t)
	const ip = "203.0.113.44"
	for i := 0; i < 3; i++ {
		attempt(t, s, "alice", "wrong", ip)
	}

	// Warm up, so the first measurement does not carry allocation and page faults.
	attempt(t, s, "alice", testPassword, "203.0.113.45")
	attempt(t, s, "alice", "wrong", "203.0.113.45")

	const rounds = 10
	start := time.Now()
	for i := 0; i < rounds; i++ {
		attempt(t, s, "alice", "wrong", ip) // throttled
	}
	blocked := time.Since(start)

	start = time.Now()
	for i := 0; i < rounds; i++ {
		attempt(t, s, "bob-not-a-user", "wrong", "203.0.113.46") // not throttled
	}
	allowed := time.Since(start)

	// One derivation is ~24 ms, so ten of them is ~240 ms. If the blocked path were
	// paying it too, the two would be indistinguishable. A generous factor of two
	// still catches the failure mode without depending on machine speed.
	if blocked > allowed/2 {
		t.Errorf("throttled attempts took %v against %v for allowed ones; "+
			"the backoff check is running after the expensive verification", blocked, allowed)
	}
	t.Logf("throttled(10) = %v, allowed(10) = %v", blocked.Round(time.Millisecond),
		allowed.Round(time.Millisecond))
}

// TestTokenChannelIsNeverThrottled: the emergency path must not be closed by the
// limiter, or a lockout on the password channel would lock an operator out of the
// console entirely (FR-14.13).
func TestTokenChannelIsNeverThrottled(t *testing.T) {
	s, _, _, _ := throttledServer(t)
	const ip = "203.0.113.47"
	for i := 0; i < 8; i++ {
		attempt(t, s, "alice", "wrong", ip)
	}
	if rec := attempt(t, s, "alice", "wrong", ip); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("the password channel is not throttled: %d", rec.Code)
	}
	for i := 0; i < 3; i++ {
		rec := do(t, s, http.MethodPost, "/admin/api/login", `{"token":"`+adminToken+`"}`,
			map[string]string{auth.CSRFHeader: "1"})
		if rec.Code != http.StatusOK {
			t.Errorf("token login %d = %d, want 200: the emergency channel must never be throttled", i, rec.Code)
		}
	}
}

// TestThrottleResponseCarriesNoInformation: a 429 must look the same for an account
// that exists and one that does not, or the endpoint is a username oracle with a
// different status code.
func TestThrottleResponseCarriesNoInformation(t *testing.T) {
	s, _, _, _ := throttledServer(t)
	const ip = "203.0.113.48"
	// Both names have to be throttled for the comparison to mean anything: an
	// unthrottled name answers 401 and a throttled one 429, which is the throttle
	// working rather than a leak. The per-address limit is far away in this policy,
	// so each name has to be failed on its own.
	for _, name := range []string{"alice", "no-such-account"} {
		for i := 0; i < 3; i++ {
			attempt(t, s, name, "wrong", ip)
		}
	}

	real := attempt(t, s, "alice", "wrong", ip)
	fake := attempt(t, s, "no-such-account", "wrong", ip)
	if real.Code != http.StatusTooManyRequests || fake.Code != http.StatusTooManyRequests {
		t.Fatalf("both should be throttled: real=%d fake=%d", real.Code, fake.Code)
	}
	if real.Code != fake.Code {
		t.Errorf("status differs for a real and a fake username: %d vs %d", real.Code, fake.Code)
	}
	var a, b map[string]any
	if err := json.Unmarshal(real.Body.Bytes(), &a); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if err := json.Unmarshal(fake.Body.Bytes(), &b); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// Same body apart from nothing: compare the error objects.
	ea, _ := json.Marshal(a["error"])
	eb, _ := json.Marshal(b["error"])
	if string(ea) != string(eb) {
		t.Errorf("the error body differs: %s vs %s", ea, eb)
	}
}

// TestNoThrottleIsStillUsable: the field is optional, so a server without one must
// keep accepting logins.
func TestNoThrottleIsStillUsable(t *testing.T) {
	s, _, _, _ := throttledServer(t)
	s.Throttle = nil
	const ip = "203.0.113.49"
	for i := 0; i < 10; i++ {
		rec := attempt(t, s, "alice", "wrong", ip)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d = %d, want 401 with no throttle configured", i, rec.Code)
		}
	}
	if rec := attempt(t, s, "alice", testPassword, ip); rec.Code != http.StatusOK {
		t.Errorf("login = %d, want 200", rec.Code)
	}
}
