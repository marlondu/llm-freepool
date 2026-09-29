package account

import (
	"strings"
	"sync"
	"time"
)

// Throttle limits how often a credential may be tried, with exponential backoff
// (FR-14.5).
//
// Why this is a necessary part of the account module rather than a nicety: the
// management surface is reachable from the internet over plaintext HTTP, and one
// login attempt costs a 210,000-iteration PBKDF2 derivation — about 24 ms measured
// on this deployment's hardware. nginx's 5r/s limit on /admin is a coarse ceiling
// on request rate; it does not know that every one of those requests is a password
// guess, and it never remembers that the fifth guess already failed. A limiter
// inside the gateway sees the failures and stops them, which also stops the CPU
// spend: the check runs *before* the derivation, so a blocked attempt is cheap.
//
// Two counters, because one is not enough:
//
//   - per (username, IP): the tight one. It protects a specific account from being
//     guessed, and — because the username is part of the key — an attacker hammering
//     one account cannot lock out somebody else who happens to share the source IP.
//     That isolation is the acceptance criterion for FR-14.5: a normal user must not
//     suffer for a neighbour's attack.
//   - per IP: the loose one. Without it, an attacker who rotates usernames gets a
//     fresh budget for each one, which is a password spray: a few guesses against
//     every account, never tripping any single account's limit. The per-IP ceiling
//     caps attempts regardless of how many usernames are involved.
//
// State is in memory and is lost on restart. That is a feature: restarting the
// gateway is a legitimate way to clear a lockout, and a persisted failure count
// would make a lockout survive the very restart an operator reaches for.
type Throttle struct {
	mu sync.Mutex

	// Policy holds the configurable thresholds. Zero fields are filled from
	// DefaultThrottlePolicy by NewThrottle, so a zero Throttle is never usable —
	// which is deliberate, because a limiter with a zero threshold locks everyone out.
	Policy ThrottlePolicy

	// byUserAndIP is keyed by username + "\x00" + ip.
	byUserAndIP map[string]*throttleEntry
	// byIP counts attempts per address across all usernames.
	byIP map[string]*throttleEntry

	// now is the clock, injectable so decay is testable without sleeping.
	now func() time.Time
}

// ThrottlePolicy is the configurable part (FR-14.5's "可配阈值").
type ThrottlePolicy struct {
	// AccountFailures is how many failures against one (username, IP) pair are
	// tolerated before backoff starts. 0 means DefaultAccountFailures.
	AccountFailures int
	// AccountBase is the first backoff step; each further failure doubles it.
	// Zero means DefaultAccountBase.
	AccountBase time.Duration
	// AccountMax caps the per-account backoff. Zero means DefaultAccountMax.
	AccountMax time.Duration
	// IPFailures is how many failures from one address are tolerated across all
	// usernames before backoff starts. 0 means DefaultIPFailures.
	IPFailures int
	// IPMax caps the per-address backoff. Zero means DefaultIPMax.
	IPMax time.Duration
	// Decay is how long a counter survives without an attempt. After that the
	// failures are forgotten.
	//
	// This is what makes the lockout end on its own: a person who mistyped their
	// password a few times is not locked out for the maximum delay hours later. Zero
	// means DefaultDecay.
	Decay time.Duration
}

// Throttle defaults, chosen against the measured 24 ms derivation cost: the first
// backoff is long enough to make guessing pointless but short enough that a
// legitimate user who mistyped waits seconds, not minutes.
const (
	// DefaultAccountFailures allows a handful of real typos before slowing down.
	DefaultAccountFailures = 5
	// DefaultAccountBase is the first delay after the threshold.
	DefaultAccountBase = 2 * time.Second
	// DefaultAccountMax is the ceiling for one account's backoff.
	DefaultAccountMax = 15 * time.Minute
	// DefaultIPFailures is the per-address allowance across all usernames. It is
	// higher than the per-account one because a shared NAT address legitimately
	// serves several people.
	DefaultIPFailures = 20
	// DefaultIPMax is the ceiling for the per-address backoff.
	DefaultIPMax = 30 * time.Minute
	// DefaultDecay forgets failures after a quiet period.
	DefaultDecay = 30 * time.Minute
)

// DefaultThrottlePolicy returns the defaults.
func DefaultThrottlePolicy() ThrottlePolicy {
	return ThrottlePolicy{
		AccountFailures: DefaultAccountFailures,
		AccountBase:     DefaultAccountBase,
		AccountMax:      DefaultAccountMax,
		IPFailures:      DefaultIPFailures,
		IPMax:           DefaultIPMax,
		Decay:           DefaultDecay,
	}
}

func (p ThrottlePolicy) withDefaults() ThrottlePolicy {
	d := DefaultThrottlePolicy()
	if p.AccountFailures <= 0 {
		p.AccountFailures = d.AccountFailures
	}
	if p.AccountBase <= 0 {
		p.AccountBase = d.AccountBase
	}
	if p.AccountMax <= 0 {
		p.AccountMax = d.AccountMax
	}
	if p.IPFailures <= 0 {
		p.IPFailures = d.IPFailures
	}
	if p.IPMax <= 0 {
		p.IPMax = d.IPMax
	}
	if p.Decay <= 0 {
		p.Decay = d.Decay
	}
	return p
}

// throttleEntry is one counter.
type throttleEntry struct {
	failures int
	last     time.Time
	// blockedUntil is set once the threshold is crossed, so the delay does not have
	// to be recomputed from scratch on every check and a caller can be told exactly
	// how long to wait.
	blockedUntil time.Time
}

// NewThrottle returns a throttle with the policy's zero fields filled in.
func NewThrottle(policy ThrottlePolicy) *Throttle {
	return &Throttle{
		Policy:      policy.withDefaults(),
		byUserAndIP: map[string]*throttleEntry{},
		byIP:        map[string]*throttleEntry{},
		now:         time.Now,
	}
}

// SetClock replaces the throttle's clock. It exists for tests: backoff and decay
// are time-dependent, and a wall-clock test of a thirty-minute window is a test
// that gets skipped.
func (t *Throttle) SetClock(now func() time.Time) {
	if t == nil || now == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.now = now
}

// Check reports whether an attempt may proceed, and if not, how long the caller
// should wait.
//
// It is called before the password is verified, so a blocked attempt costs a map
// lookup rather than a 24 ms derivation. That ordering is the point of the whole
// mechanism: a limiter that runs afterwards limits nothing that matters.
func (t *Throttle) Check(username, ip string) (bool, time.Duration) {
	if t == nil {
		return true, 0
	}
	now := t.now()

	t.mu.Lock()
	defer t.mu.Unlock()

	key := accountKey(username, ip)
	var wait time.Duration
	if e := t.byUserAndIP[key]; e != nil {
		if t.expiredLocked(e, now) {
			delete(t.byUserAndIP, key)
		} else if now.Before(e.blockedUntil) {
			if w := e.blockedUntil.Sub(now); w > wait {
				wait = w
			}
		}
	}
	if e := t.byIP[ip]; e != nil {
		if t.expiredLocked(e, now) {
			delete(t.byIP, ip)
		} else if now.Before(e.blockedUntil) {
			if w := e.blockedUntil.Sub(now); w > wait {
				wait = w
			}
		}
	}
	return wait == 0, wait
}

// Fail records a failed attempt and returns how long the caller would now have to
// wait before its next attempt.
func (t *Throttle) Fail(username, ip string) time.Duration {
	if t == nil {
		return 0
	}
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()

	account := t.bumpLocked(t.byUserAndIP, accountKey(username, ip), now,
		t.Policy.AccountFailures, t.Policy.AccountBase, t.Policy.AccountMax)
	perIP := t.bumpLocked(t.byIP, ip, now, t.Policy.IPFailures, t.Policy.AccountBase, t.Policy.IPMax)
	if perIP > account {
		return perIP
	}
	return account
}

// Success clears the counters for a successful login.
//
// Clearing the per-address counter is the more interesting half: a person who
// mistyped a few times and then got it right should not leave a live countdown
// behind for the next person on that address. The per-IP counter is not cleared —
// it tracks a source, not a person, and one success says nothing about the other
// attempts from it.
func (t *Throttle) Success(username, ip string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.byUserAndIP, accountKey(username, ip))
}

// Reset clears every counter, for a specific account or entirely. This is the
// manual unlock (FR-14.5's "提供解锁方式").
func (t *Throttle) Reset(username string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if username == "" {
		t.byUserAndIP = map[string]*throttleEntry{}
		t.byIP = map[string]*throttleEntry{}
		return
	}
	prefix := NormaliseKey(username) + "\x00"
	for k := range t.byUserAndIP {
		if len(k) > len(prefix) && k[:len(prefix)] == prefix {
			delete(t.byUserAndIP, k)
		}
	}
}

// ResetAddress clears the per-address counters for one source address.
//
// It exists because Reset on its own is not always enough to let somebody back in:
// a person can be locked out by the *address* limit rather than by their own
// account's, and an operator's "unlock this user" action then appears to do nothing.
// The per-address counter aggregates failures from every username, so it cannot be
// attributed to the account being reset — which is why clearing it is a separate,
// deliberate act rather than a side effect.
func (t *Throttle) ResetAddress(ip string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.byIP, ip)
}

// Stats reports the counters, for the admin view and for tests that assert on
// remembered state rather than on timing.
type Stats struct {
	// Accounts is how many (username, IP) pairs are being counted right now.
	Accounts int
	// Addresses is how many source addresses are being counted.
	Addresses int
}

// AccountFailures reports the remembered failures for one username, summed over
// addresses. It is the number an operator needs when somebody says "I am locked
// out", and it exists because the answer is otherwise only visible as a 429.
func (t *Throttle) AccountFailures(username string) int {
	if t == nil {
		return 0
	}
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	// The prefix has to be built from the normalised name, or asking about "ALICE"
	// would report zero failures while "alice" is being throttled — and the one
	// person asking that question is an operator trying to work out why somebody is
	// locked out.
	prefix := NormaliseKey(username) + "\x00"
	n := 0
	for k, e := range t.byUserAndIP {
		if len(k) > len(prefix) && k[:len(prefix)] == prefix {
			if t.expiredLocked(e, now) {
				continue
			}
			n += e.failures
		}
	}
	return n
}

// AddressFailures reports the remembered failures for one source address.
func (t *Throttle) AddressFailures(ip string) int {
	if t == nil {
		return 0
	}
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.byIP[ip]
	if !ok || t.expiredLocked(e, now) {
		return 0
	}
	return e.failures
}

// Stats reports the current counter sizes.
func (t *Throttle) Stats() Stats {
	if t == nil {
		return Stats{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return Stats{Accounts: len(t.byUserAndIP), Addresses: len(t.byIP)}
}

// Prune drops counters past their decay, so an abandoned attack does not leave
// state behind forever.
//
// It is not a correctness requirement — an expired counter is treated as absent
// wherever it is read — but unbounded growth is a real problem: every distinct
// (username, IP) pair an attacker invents is a map entry, and this endpoint is on
// the public internet. The admin API and the periodic job call it.
func (t *Throttle) Prune() {
	if t == nil {
		return
	}
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, e := range t.byUserAndIP {
		if t.expiredLocked(e, now) {
			delete(t.byUserAndIP, k)
		}
	}
	for k, e := range t.byIP {
		if t.expiredLocked(e, now) {
			delete(t.byIP, k)
		}
	}
}

// bumpLocked increments a counter and returns the resulting backoff.
func (t *Throttle) bumpLocked(m map[string]*throttleEntry, key string, now time.Time,
	threshold int, base, max time.Duration) time.Duration {

	e, ok := m[key]
	if !ok || t.expiredLocked(e, now) {
		e = &throttleEntry{}
		m[key] = e
	}
	e.failures++
	e.last = now
	if e.failures < threshold {
		return 0
	}
	// Exponential from the threshold: the (threshold)th failure waits base, the
	// next waits 2*base, and so on up to the cap. The shift is bounded so a long
	// attack cannot overflow the duration into a negative wait.
	steps := e.failures - threshold
	if steps > 30 {
		steps = 30
	}
	wait := base << uint(steps)
	if wait > max || wait <= 0 {
		wait = max
	}
	e.blockedUntil = now.Add(wait)
	return wait
}

// expiredLocked reports whether a counter has decayed. The caller holds the lock.
func (t *Throttle) expiredLocked(e *throttleEntry, now time.Time) bool {
	return t.Policy.Decay > 0 && now.Sub(e.last) > t.Policy.Decay
}

// accountKey builds the composite key. The separator is a byte that cannot appear
// in a validated username, so "ab"+"c" and "a"+"bc" cannot collide.
func accountKey(username, ip string) string {
	return NormaliseKey(username) + "\x00" + ip
}

// NormaliseKey canonicalises a username for use as a key, matching the store's own
// normalisation so "Alice" and "alice" share one counter.
func NormaliseKey(username string) string {
	name, err := NormaliseUsername(username)
	if err != nil {
		// A malformed username still needs a stable key, or an attacker could send a
		// thousand different invalid spellings and get a thousand fresh budgets.
		return strings.ToLower(strings.TrimSpace(username))
	}
	return name
}
