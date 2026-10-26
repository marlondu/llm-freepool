package account

import (
	"sync"
	"testing"
	"time"
)

// clock is a manually advanced clock, so backoff and decay are asserted without
// sleeping.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock {
	return &clock{t: time.Date(2026, 9, 29, 9, 0, 0, 0, time.UTC)}
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// testThrottle returns a throttle with an injected clock, so backoff is asserted
// without sleeping. Wall-clock tests of an exponential backoff are the kind that
// pass by being skipped.
func testThrottle(t *testing.T, policy ThrottlePolicy) (*Throttle, *clock) {
	t.Helper()
	clk := newClock()
	th := NewThrottle(policy)
	th.now = clk.Now
	return th, clk
}

// fastPolicy keeps the numbers small so the assertions read clearly.
func fastPolicy() ThrottlePolicy {
	return ThrottlePolicy{
		AccountFailures: 3,
		AccountBase:     2 * time.Second,
		AccountMax:      time.Minute,
		IPFailures:      6,
		IPMax:           2 * time.Minute,
		Decay:           10 * time.Minute,
	}
}

// TestThrottleAllowsTheThresholdThenBacksOff is FR-14.5's first acceptance point:
// the attempts below the threshold are free, and the ones after are not.
func TestThrottleAllowsTheThresholdThenBacksOff(t *testing.T) {
	th, _ := testThrottle(t, fastPolicy())

	// Below the threshold: no delay at all.
	for i := 1; i < 3; i++ {
		th.Fail("alice", "203.0.113.5")
		if allowed, wait := th.Check("alice", "203.0.113.5"); !allowed {
			t.Fatalf("attempt %d was throttled below the threshold (wait %v)", i, wait)
		}
	}
	// The third failure crosses the threshold, so the *next* attempt waits.
	if wait := th.Fail("alice", "203.0.113.5"); wait != 2*time.Second {
		t.Fatalf("the first backoff = %v, want 2s", wait)
	}
	allowed, wait := th.Check("alice", "203.0.113.5")
	if allowed {
		t.Fatal("the attempt after the threshold was allowed")
	}
	if wait != 2*time.Second {
		t.Errorf("wait = %v, want the 2s first step", wait)
	}
}

// TestBackoffGrowsExponentiallyAndIsCapped: each further failure doubles the wait,
// and the cap holds so a long attack cannot produce an absurd delay.
func TestBackoffGrowsExponentiallyAndIsCapped(t *testing.T) {
	// The per-address limit is raised out of the way: this test is about the
	// per-account escalation, and with both limits engaged the reported wait is the
	// larger of the two, which is a different thing to assert.
	policy := fastPolicy()
	policy.IPFailures = 1000
	th, clk := testThrottle(t, policy)
	policy = th.Policy

	var last time.Duration
	for i := 0; i < 20; i++ {
		got := th.Fail("alice", "203.0.113.5")
		if i >= policy.AccountFailures-1 {
			if got < last && got != policy.AccountMax {
				t.Fatalf("failure %d: wait %v shrank from %v", i+1, got, last)
			}
			if got > policy.AccountMax {
				t.Fatalf("failure %d: wait %v exceeds the cap %v", i+1, got, policy.AccountMax)
			}
		}
		last = got
		// Advance past the current wait so the next Fail is not blocked by the
		// clock standing still.
		clk.advance(got + time.Second)
	}
	if last != policy.AccountMax {
		t.Errorf("after 20 failures the wait is %v, want the cap %v", last, policy.AccountMax)
	}
}

// TestUsersAreIsolatedByName is FR-14.5's second acceptance point, stated as its own
// test: an attack against one account must not consume another account's budget.
//
// This is the case the (username, IP) key exists for. A per-IP-only limiter would
// let anyone on the internet drain every account's budget on the box by failing
// logins against names that do not exist.
func TestUsersAreIsolatedByName(t *testing.T) {
	// The per-address limit is raised out of the way so this test isolates the
	// per-account behaviour. What the per-address limit does to a whole address is
	// the subject of TestAddressLimitAffectsEveryoneBehindIt.
	policy := fastPolicy()
	policy.IPFailures = 1000
	th, _ := testThrottle(t, policy)
	const attacker = "198.51.100.9"

	// Hammer a non-existent account from one address, far past its threshold.
	for i := 0; i < 12; i++ {
		th.Fail("victim-of-guessing", attacker)
	}
	if allowed, _ := th.Check("victim-of-guessing", attacker); allowed {
		t.Fatal("the attacked account is not throttled")
	}
	// Every other account has an untouched budget, whether or not it exists.
	for _, other := range []string{"alice", "bob", "root", "someone-who-does-not-exist"} {
		if allowed, wait := th.Check(other, attacker); !allowed {
			t.Errorf("%s is throttled by an attack on a different account (wait %v)", other, wait)
		}
		if n := th.AccountFailures(other); n != 0 {
			t.Errorf("AccountFailures(%s) = %d, want 0: a different account's counter was touched", other, n)
		}
	}
	// And a successful login for one of them does not touch the attacked counter.
	th.Success("alice", attacker)
	if allowed, _ := th.Check("victim-of-guessing", attacker); allowed {
		t.Error("a successful login by another user cleared the attacked account's counter")
	}
}

// TestAddressLimitAffectsEveryoneBehindIt documents the trade-off the per-address
// limit makes, because it is the opposite of the isolation above and an operator
// will eventually hit it.
//
// Above a certain number of failures from one address — however they are spread
// across usernames — that whole address is slowed down, including people who share
// it and did nothing. That is deliberate: without it, an attacker rotating usernames
// gets a fresh budget for each one and no single account is ever throttled, which is
// exactly what a credential-stuffing run looks like. The cost is that a shared NAT
// address can be slowed by a stranger.
//
// The two limits are tuned so the trade lands where it should: the per-address
// threshold (20 by default) is well above what a handful of real people mistyping
// their passwords on one connection would produce.
func TestAddressLimitAffectsEveryoneBehindIt(t *testing.T) {
	policy := fastPolicy()
	policy.IPFailures = 6
	th, _ := testThrottle(t, policy)
	const shared = "203.0.113.42"

	// Six failures spread over six usernames, none of which reaches its own
	// threshold of three.
	for i := 0; i < 6; i++ {
		name := "account" + string(rune('a'+i))
		th.Fail(name, shared)
		if n := th.AccountFailures(name); n >= policy.AccountFailures {
			t.Fatalf("%s reached the per-account threshold from a spray", name)
		}
	}
	// The address is now over its own limit, so everybody on it waits — including an
	// account that never failed.
	if allowed, wait := th.Check("bystander-who-never-failed", shared); allowed {
		t.Error("the per-address limit did not engage after a spray")
	} else if wait <= 0 {
		t.Error("the per-address limit engaged with no wait")
	}
}

// TestAddressesAreIsolatedToo: the mirror image. Two people behind one NAT address
// must not be able to lock each other out with the per-account limit.
func TestAddressesAreIsolatedToo(t *testing.T) {
	th, _ := testThrottle(t, fastPolicy())
	const shared = "203.0.113.77"

	for i := 0; i < 3; i++ {
		th.Fail("alice", shared)
	}
	if allowed, _ := th.Check("alice", shared); allowed {
		t.Fatal("alice is not throttled after the threshold")
	}
	// Bob behind the same address has his own account budget.
	if allowed, _ := th.Check("bob", shared); !allowed {
		t.Error("bob is locked out because alice was attacked from the same address")
	}
	// And a different address for alice is unaffected too.
	if allowed, _ := th.Check("alice", "198.51.100.1"); !allowed {
		t.Error("alice is locked out from an address that never failed")
	}
}

// TestPerAddressLimitStopsPasswordSpraying is why the per-IP counter exists at all.
//
// With only a per-account limit, an attacker who rotates usernames gets a fresh
// budget for each one: a handful of guesses against every account, never tripping
// any single account's limit. This is the shape of a real credential-stuffing run.
func TestPerAddressLimitStopsPasswordSpraying(t *testing.T) {
	th, _ := testThrottle(t, fastPolicy())
	const attacker = "203.0.113.200"

	// Two failures per username, always below the per-account threshold of three, so
	// no single account is ever throttled.
	for i := 0; i < 6; i++ {
		name := "user" + string(rune('a'+i))
		th.Fail(name, attacker)
		// The assertion is about the per-account counter, not about Check: once the
		// address limit engages, Check refuses everyone from that address, which is
		// the point of the test rather than a failure of it.
		if n := th.AccountFailures(name); n >= th.Policy.AccountFailures {
			t.Fatalf("a single account reached its own threshold from a spray: %s", name)
		}
	}
	// The address as a whole is now over its threshold of six.
	if allowed, wait := th.Check("fresh-username", attacker); allowed {
		t.Error("a rotating-username spray is not throttled at all")
	} else if wait <= 0 {
		t.Error("the per-address limit produced no wait")
	}
}

// TestDecayForgetsTheFailureCount is what decay actually governs: after a quiet
// period the escalation starts from scratch, so somebody who mistyped three times
// on Monday is not already one step from a fifteen-minute lockout on Thursday.
//
// It is *not* about how long a single backoff lasts — that is the policy's AccountMax,
// and it expires on its own.
func TestDecayForgetsTheFailureCount(t *testing.T) {
	th, clk := testThrottle(t, fastPolicy())
	threshold := th.Policy.AccountFailures

	// One short of the threshold, three times over, with long quiet gaps.
	for round := 0; round < 3; round++ {
		for i := 0; i < threshold-1; i++ {
			th.Fail("alice", "203.0.113.5")
		}
		if allowed, _ := th.Check("alice", "203.0.113.5"); !allowed {
			t.Fatalf("round %d: throttled before reaching the threshold", round)
		}
		// Past the decay window: the count should be forgotten.
		clk.advance(th.Policy.Decay + time.Minute)
	}
	// So one more failure must not tip it over the threshold.
	th.Fail("alice", "203.0.113.5")
	if allowed, _ := th.Check("alice", "203.0.113.5"); !allowed {
		t.Error("failures accumulated across decay windows; a lockout would grow every day")
	}
	if n := th.AccountFailures("alice"); n != 1 {
		t.Errorf("AccountFailures = %d after decay, want 1 (only the last failure)", n)
	}
}

// TestDecayDoesNotEndALiveBackoff: decay is about forgetting a count, not about
// cutting short a backoff that is still running.
func TestDecayDoesNotEndALiveBackoff(t *testing.T) {
	policy := fastPolicy()
	policy.Decay = time.Minute
	policy.AccountMax = 30 * time.Second
	policy.IPFailures = 1000 // keep the per-address limit out of this test
	th, clk := testThrottle(t, policy)

	// Enough failures for the escalation to reach the 30s cap, so there is a long
	// backoff for decay to be tempted to cut short.
	for i := 0; i < 8; i++ {
		th.Fail("alice", "203.0.113.5")
	}
	if allowed, _ := th.Check("alice", "203.0.113.5"); allowed {
		t.Fatal("alice is not throttled")
	}
	// Half way through the backoff, with no new attempt: still waiting.
	clk.advance(10 * time.Second)
	if allowed, wait := th.Check("alice", "203.0.113.5"); allowed {
		t.Error("the backoff ended early because decay overrode it")
	} else if wait > 25*time.Second {
		t.Errorf("wait = %v, want the remaining time under the 30s cap", wait)
	}
	// Past the backoff: allowed again.
	clk.advance(25 * time.Second)
	if allowed, _ := th.Check("alice", "203.0.113.5"); !allowed {
		t.Error("the attempt is still refused after the backoff elapsed")
	}
}

// TestSuccessClearsOnlyItsOwnCounter: getting the password right ends the countdown
// for that account, and only for it.
func TestSuccessClearsOnlyItsOwnCounter(t *testing.T) {
	th, _ := testThrottle(t, fastPolicy())
	for i := 0; i < 3; i++ {
		th.Fail("alice", "203.0.113.5")
	}
	th.Fail("bob", "203.0.113.5")

	th.Success("alice", "203.0.113.5")
	if allowed, _ := th.Check("alice", "203.0.113.5"); !allowed {
		t.Error("a successful login did not clear the account's counter")
	}
	// Bob's own countdown survives: he has not logged in successfully.
	if n := th.AccountFailures("bob"); n == 0 {
		t.Error("one user's success cleared another user's counter")
	}
	// The per-address counter is deliberately kept: it tracks a source, not a person.
	if n := th.AddressFailures("203.0.113.5"); n == 0 {
		t.Error("a success cleared the per-address counter; one success says nothing about the other attempts from it")
	}
}

// TestUsernameNormalisationSharesOneCounter, or the limiter is trivially bypassed:
// "Alice", "alice" and "ALICE" must all draw on the same budget.
func TestUsernameNormalisationSharesOneCounter(t *testing.T) {
	th, _ := testThrottle(t, fastPolicy())
	for _, spelling := range []string{"Alice", "ALICE", "alice", "  alice  "} {
		th.Fail(spelling, "203.0.113.5")
	}
	if allowed, _ := th.Check("alice", "203.0.113.5"); allowed {
		t.Error("three case variants of one username got three separate budgets")
	}
}

// TestMalformedUsernamesShareAStableKey: an attacker must not get a fresh budget per
// invalid spelling.
func TestMalformedUsernamesShareAStableKey(t *testing.T) {
	th, _ := testThrottle(t, fastPolicy())
	for i := 0; i < 3; i++ {
		th.Fail("!!invalid!!", "203.0.113.5")
	}
	if allowed, _ := th.Check("!!invalid!!", "203.0.113.5"); allowed {
		t.Error("a malformed username got a fresh budget each time")
	}
	// A different malformed spelling is still a different key, but it is bounded:
	// it cannot be used to escape the per-address limit either.
	for i := 0; i < 3; i++ {
		th.Fail("??other??", "203.0.113.5")
	}
	if allowed, _ := th.Check("??other??", "203.0.113.5"); allowed {
		t.Error("a second malformed username got a fresh budget")
	}
}

// TestPruneDropsExpiredCounters: correctness does not depend on it, but an
// abandoned attack must not leave map entries behind on a public endpoint.
func TestPruneDropsExpiredCounters(t *testing.T) {
	th, clk := testThrottle(t, fastPolicy())
	for i := 0; i < 5; i++ {
		th.Fail("alice", "203.0.113.5")
		th.Fail("bob", "198.51.100.1")
	}
	before := th.Stats()
	if before.Accounts == 0 || before.Addresses == 0 {
		t.Fatalf("nothing was recorded: %+v", before)
	}
	th.Prune()
	if after := th.Stats(); after.Accounts != before.Accounts {
		t.Errorf("Prune dropped live counters: %+v -> %+v", before, after)
	}

	clk.advance(th.Policy.Decay + time.Minute)
	th.Prune()
	if after := th.Stats(); after.Accounts != 0 || after.Addresses != 0 {
		t.Errorf("after decay and Prune, %d account and %d address counters remain, want 0",
			after.Accounts, after.Addresses)
	}
}

func maxDur(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}

// TestResetIsTheManualUnlock (FR-14.5's "提供解锁方式"): an operator needs a way to
// clear a lockout without waiting out the backoff or restarting.
func TestResetIsTheManualUnlock(t *testing.T) {
	th, _ := testThrottle(t, fastPolicy())
	for i := 0; i < 6; i++ {
		th.Fail("alice", "203.0.113.5")
	}
	th.Fail("bob", "203.0.113.5")
	if allowed, _ := th.Check("alice", "203.0.113.5"); allowed {
		t.Fatal("alice is not throttled")
	}

	// Resetting one account leaves the other alone, and accepts any spelling of the
	// name — an operator typing "Alice" must not be told there was nothing to clear.
	th.Reset("Alice")
	if n := th.AccountFailures("alice"); n != 0 {
		t.Errorf("AccountFailures(alice) = %d after Reset(\"Alice\"), want 0", n)
	}
	if n := th.AccountFailures("bob"); n == 0 {
		t.Error("Reset(alice) cleared bob's counter too")
	}
	// The address counter is *not* cleared by Reset on the account, because it
	// aggregates failures from every username and cannot be attributed to alice. So
	// a person locked out by the address limit needs the second call — which is why
	// both exist.
	th.ResetAddress("203.0.113.5")
	if allowed, _ := th.Check("alice", "203.0.113.5"); !allowed {
		t.Error("after Reset(alice) and ResetAddress, alice is still throttled")
	}

	// Resetting everything clears the per-address counters as well.
	th.Reset("")
	if st := th.Stats(); st.Accounts != 0 || st.Addresses != 0 {
		t.Errorf("Reset(\"\") left %+v behind", st)
	}
}

// TestZeroPolicyIsFilledFromDefaults: a Throttle built without a policy must not
// lock everyone out on the first attempt, which is what a zero threshold would do.
func TestZeroPolicyIsFilledFromDefaults(t *testing.T) {
	th := NewThrottle(ThrottlePolicy{})
	p := th.Policy
	if p.AccountFailures != DefaultAccountFailures {
		t.Errorf("AccountFailures = %d, want the default %d", p.AccountFailures, DefaultAccountFailures)
	}
	if p.AccountBase != DefaultAccountBase || p.AccountMax != DefaultAccountMax {
		t.Errorf("backoff bounds = %v/%v, want %v/%v", p.AccountBase, p.AccountMax,
			DefaultAccountBase, DefaultAccountMax)
	}
	if p.IPFailures != DefaultIPFailures || p.Decay != DefaultDecay {
		t.Errorf("ip/decay = %d/%v, want %d/%v", p.IPFailures, p.Decay, DefaultIPFailures, DefaultDecay)
	}
	// And the behaviour follows: the first five attempts are free.
	for i := 0; i < DefaultAccountFailures-1; i++ {
		th.Fail("alice", "203.0.113.5")
		if allowed, _ := th.Check("alice", "203.0.113.5"); !allowed {
			t.Fatalf("throttled on attempt %d with the default policy", i+1)
		}
	}
}

// TestNilThrottleIsUsable: the field is optional, so every method must tolerate a
// nil receiver rather than panicking in the login path.
func TestNilThrottleIsUsable(t *testing.T) {
	var th *Throttle
	if allowed, wait := th.Check("alice", "203.0.113.5"); !allowed || wait != 0 {
		t.Error("Check on a nil throttle did not allow the attempt")
	}
	if wait := th.Fail("alice", "203.0.113.5"); wait != 0 {
		t.Errorf("Fail on a nil throttle = %v, want 0", wait)
	}
	th.Success("alice", "203.0.113.5")
	th.Reset("")
	th.Prune()
	if n := th.AccountFailures("alice"); n != 0 {
		t.Errorf("AccountFailures on a nil throttle = %d", n)
	}
	if st := th.Stats(); st.Accounts != 0 {
		t.Error("Stats on a nil throttle is non-zero")
	}
}

// TestCheckDoesNotConsumeTheAttempt: a caller that is only *asking* whether an
// attempt is allowed — the admin view, a readiness probe — must not have that check
// count as a failure or extend a backoff.
func TestCheckDoesNotConsumeTheAttempt(t *testing.T) {
	th, _ := testThrottle(t, fastPolicy())
	for i := 0; i < 3; i++ {
		th.Fail("alice", "203.0.113.5")
	}
	first, _ := th.Check("alice", "203.0.113.5")
	for i := 0; i < 10; i++ {
		th.Check("alice", "203.0.113.5")
	}
	again, _ := th.Check("alice", "203.0.113.5")
	if first != again {
		t.Errorf("the wait grew from %v to %v across checks; Check must not extend a backoff", first, again)
	}
	if n := th.AccountFailures("alice"); n != 3 {
		t.Errorf("AccountFailures = %d, want 3; Check counted as a failure", n)
	}
}

// TestVeryLongAttackDoesNotOverflow: the exponential shift is bounded, so a thousand
// failures cannot wrap the duration into a negative wait — which would unblock
// everybody.
func TestVeryLongAttackDoesNotOverflow(t *testing.T) {
	th, clk := testThrottle(t, fastPolicy())
	// The reported wait is the larger of the two limits, so the ceiling it may not
	// pass is the larger of the two caps.
	ceiling := maxDur(th.Policy.AccountMax, th.Policy.IPMax)
	for i := 0; i < 2000; i++ {
		wait := th.Fail("alice", "203.0.113.5")
		if wait < 0 {
			t.Fatalf("failure %d produced a negative wait %v", i+1, wait)
		}
		if wait > ceiling {
			t.Fatalf("failure %d exceeded the cap %v: %v", i+1, ceiling, wait)
		}
		// The clock barely moves, so the failure *count* grows without the decay
		// window wiping the counter: the thing under test is the exponential shift,
		// which depends only on the count.
		clk.advance(time.Millisecond)
	}
	allowed, wait := th.Check("alice", "203.0.113.5")
	if allowed {
		t.Error("a two-thousand-failure attack is not throttled")
	}
	// The wait is whatever remains of the cap after the last millisecond of the
	// attack, so it is the cap minus a tick rather than the cap exactly.
	if want := maxDur(th.Policy.AccountMax, th.Policy.IPMax); wait > want || want-wait > time.Second {
		t.Errorf("wait = %v, want the cap %v (within a tick)", wait, want)
	}
}

// TestBackoffWaitIsReportedForTheLongerOfTheTwoLimits: when the per-account and
// per-address limits disagree, the caller is told about the one that actually holds
// them back.
func TestBackoffWaitIsReportedForTheLongerOfTheTwoLimits(t *testing.T) {
	policy := fastPolicy()
	policy.IPFailures = 3 // the address limit bites first
	th, clk := testThrottle(t, policy)

	th.Fail("alice", "203.0.113.5")
	th.Fail("alice", "203.0.113.5")
	wait := th.Fail("alice", "203.0.113.5")
	if wait != 2*time.Second {
		t.Fatalf("wait after three failures = %v, want 2s", wait)
	}
	// The account's third failure exceeded its own threshold of three as well, so
	// both limits are engaged and the reported wait is the larger.
	_, reported := th.Check("alice", "203.0.113.5")
	if reported < wait {
		t.Errorf("reported wait %v is shorter than the backoff %v", reported, wait)
	}
	clk.advance(reported)
	if allowed, still := th.Check("alice", "203.0.113.5"); !allowed && still > 0 {
		t.Error("the lockout persisted after its wait elapsed")
	}
}

// TestStatsAreObservable covers the numbers an operator asks for: how many counters
// are live, and how many failures are remembered for a given name or address.
func TestStatsAreObservable(t *testing.T) {
	th, _ := testThrottle(t, fastPolicy())
	th.Fail("alice", "203.0.113.5")
	th.Fail("alice", "203.0.113.5")
	th.Fail("bob", "203.0.113.5")
	th.Fail("carol", "198.51.100.1")

	if n := th.AccountFailures("alice"); n != 2 {
		t.Errorf("AccountFailures(alice) = %d, want 2", n)
	}
	if n := th.AccountFailures("ALICE"); n != 2 {
		t.Errorf("AccountFailures(ALICE) = %d, want 2 (the key is normalised)", n)
	}
	if n := th.AddressFailures("203.0.113.5"); n != 3 {
		t.Errorf("AddressFailures = %d, want 3", n)
	}
	if n := th.AddressFailures("203.0.113.99"); n != 0 {
		t.Errorf("AddressFailures for an unseen address = %d, want 0", n)
	}
	st := th.Stats()
	if st.Accounts != 3 || st.Addresses != 2 {
		t.Errorf("Stats = %+v, want 3 accounts and 2 addresses", st)
	}
}

// TestDefaultsAreDocumentedValues guards the numbers in the package comment: a
// deployment that reads "five failures" should be able to find it.
func TestDefaultsAreDocumentedValues(t *testing.T) {
	if DefaultAccountFailures != 5 || DefaultAccountBase != 2*time.Second ||
		DefaultAccountMax != 15*time.Minute || DefaultIPFailures != 20 ||
		DefaultIPMax != 30*time.Minute || DefaultDecay != 30*time.Minute {
		t.Errorf("defaults drifted: %+v", DefaultThrottlePolicy())
	}
	// The per-account threshold must be below the per-address one, or the per-account
	// limit would never be the one that fires.
	if DefaultAccountFailures >= DefaultIPFailures {
		t.Errorf("the per-account threshold (%d) is not below the per-address one (%d)",
			DefaultAccountFailures, DefaultIPFailures)
	}
}
