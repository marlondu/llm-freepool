package upstream

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestKeyRotationOnRateLimit is FR-1.3: an exhausted account must not take the
// whole source down.
func TestKeyRotationOnRateLimit(t *testing.T) {
	var gotKeys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		gotKeys = append(gotKeys, key)
		if key == "bad-key" {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":"rate limited"}`)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()

	src := NewSource("s1", "test", srv.URL, []*Key{NewKey("k1", "bad-key"), NewKey("k2", "good-key")}, 0)

	resp, err := src.Do(context.Background(), "/chat/completions", []byte(`{}`), nil)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 after rotating keys", resp.StatusCode)
	}
	if len(gotKeys) != 2 {
		t.Fatalf("requests = %v, want 2 (rejected key then healthy key)", gotKeys)
	}

	// The rejected key must be parked, so the next call goes straight to k2.
	states := src.KeyStates()
	var cooled int
	for _, s := range states {
		if !s.CooldownUntil.IsZero() {
			cooled++
		}
	}
	if cooled != 1 {
		t.Fatalf("cooldown count = %d, want 1 (%+v)", cooled, states)
	}
	before := len(gotKeys)
	resp2, err := src.Do(context.Background(), "/chat/completions", []byte(`{}`), nil)
	if err != nil {
		t.Fatalf("second Do: %v", err)
	}
	resp2.Body.Close()
	if len(gotKeys) != before+1 {
		t.Fatalf("second call made %d requests, want 1 (cooled key must be skipped)", len(gotKeys)-before)
	}
	if gotKeys[len(gotKeys)-1] != "good-key" {
		t.Fatalf("second call used %q, want the healthy key", gotKeys[len(gotKeys)-1])
	}
}

// TestCooledKeysAreStillUsedAsFallback documents the deliberate choice to keep
// calling a source whose only key is parked: failing locally would turn an
// upstream rate limit into a gateway error.
func TestCooledKeysAreStillUsedAsFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	src := NewSource("s1", "test", srv.URL, []*Key{NewKey("k1", "dead")}, 0)

	resp, err := src.Do(context.Background(), "/x", []byte(`{}`), nil)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}

	// The key is now parked, but a later call must still reach the upstream and
	// report its status rather than failing locally.
	resp2, err := src.Do(context.Background(), "/x", []byte(`{}`), nil)
	if err != nil {
		t.Fatalf("Do after cooldown: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want the upstream 401 to pass through", resp2.StatusCode)
	}
}

func TestRetryAfterIsHonoured(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	src := NewSource("s1", "test", srv.URL, []*Key{NewKey("k1", "k")}, 0)
	resp, err := src.Do(context.Background(), "/x", []byte(`{}`), nil)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	resp.Body.Close()

	until := src.KeyStates()[0].CooldownUntil
	if d := time.Until(until); d < 100*time.Second || d > 130*time.Second {
		t.Fatalf("cooldown = %v, want ~120s from Retry-After", d)
	}
}

// TestCredentialsAreNotForwarded is FR-10.3: the client's own Authorization
// header must never reach the relay.
func TestCredentialsAreNotForwarded(t *testing.T) {
	var sawAuth, sawAnthropic string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		sawAnthropic = r.Header.Get("Anthropic-Version")
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()

	src := NewSource("s1", "test", srv.URL, []*Key{NewKey("k1", "upstream-key")}, 0)
	clientHeaders := http.Header{}
	clientHeaders.Set("Authorization", "Bearer gw-client-key")
	clientHeaders.Set("Anthropic-Version", "2023-06-01")

	resp, err := src.Do(context.Background(), "/x", []byte(`{}`), clientHeaders)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	resp.Body.Close()

	if sawAuth != "Bearer upstream-key" {
		t.Fatalf("Authorization seen upstream = %q, want the gateway key only", sawAuth)
	}
	if sawAnthropic != "2023-06-01" {
		t.Fatalf("Anthropic-Version was not forwarded (%q)", sawAnthropic)
	}
}

// TestLimiterWiring checks the bucket derived from rpm_limit (FR-1.6).
func TestLimiterWiring(t *testing.T) {
	if NewSource("s", "S", "http://x", nil, 0).limiter != nil {
		t.Error("rpm=0 should disable the limiter")
	}
	src := NewSource("s", "S", "http://x", nil, 60)
	if src.limiter == nil {
		t.Fatal("rpm=60 should install a limiter")
	}
	if src.limiter.capacity != maxBurst {
		t.Errorf("capacity = %v, want the burst cap %d", src.limiter.capacity, maxBurst)
	}
	if perMinute := time.Minute / src.limiter.perToken; perMinute != 60 {
		t.Errorf("refill = %v/min, want 60", perMinute)
	}
	small := NewSource("s", "S", "http://x", nil, 3)
	if small.limiter.capacity != 3 {
		t.Errorf("capacity for rpm=3 = %v, want 3 (rpm below the burst cap)", small.limiter.capacity)
	}
}

// TestLimiterPacesAfterBurst checks the refill behaviour directly, with a short
// interval so the test stays fast and deterministic.
func TestLimiterPacesAfterBurst(t *testing.T) {
	l := &limiter{capacity: 2, tokens: 2, perToken: 40 * time.Millisecond, last: time.Now()}

	for i := 0; i < 2; i++ {
		start := time.Now()
		if err := l.wait(context.Background()); err != nil {
			t.Fatalf("burst wait %d: %v", i, err)
		}
		if elapsed := time.Since(start); elapsed > 20*time.Millisecond {
			t.Fatalf("burst request %d waited %v; it should be immediate", i, elapsed)
		}
	}

	start := time.Now()
	if err := l.wait(context.Background()); err != nil {
		t.Fatalf("paced wait: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 25*time.Millisecond {
		t.Fatalf("third request waited %v, want >= ~40ms of pacing", elapsed)
	}
}

func TestRateLimiterRespectsContextCancel(t *testing.T) {
	l := newLimiter(1) // one request per minute
	if err := l.wait(context.Background()); err != nil {
		t.Fatalf("first wait: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := l.wait(ctx); err == nil {
		t.Fatal("wait should fail when the context expires before a token is free")
	}
}

func TestMask(t *testing.T) {
	if got := Mask("sk-or-v1-abcdef123456"); got != "sk-or-v1…3456" {
		t.Fatalf("Mask = %q", got)
	}
	if got := Mask("short"); got != "…" {
		t.Fatalf("Mask(short) = %q, want fully hidden", got)
	}
	if got := Mask(""); got != "" {
		t.Fatalf("Mask(\"\") = %q, want empty", got)
	}
}

func TestRegistryLookup(t *testing.T) {
	r := NewRegistry()
	r.Add(NewSource("a", "A", "http://a", nil, 0))
	r.Add(NewSource("b", "B", "http://b", nil, 0))
	if r.Len() != 2 {
		t.Fatalf("Len = %d, want 2", r.Len())
	}
	if _, ok := r.Get("b"); !ok {
		t.Fatal("Get(b) missing")
	}
	if _, err := r.Do(context.Background(), "nope", "/x", nil, nil); err == nil {
		t.Fatal("Do with unknown source should fail")
	}
	all := r.All()
	if len(all) != 2 || all[0].ID != "a" || all[1].ID != "b" {
		t.Fatalf("All = %+v, want configuration order", all)
	}
}
