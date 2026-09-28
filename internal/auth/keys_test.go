package auth

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s := NewStore(filepath.Join(t.TempDir(), "keys.json"))
	if err := s.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	return s
}

func TestCreateAuthenticateRevoke(t *testing.T) {
	s := newTestStore(t)

	secret, view, err := s.Create(CreateOptions{Label: "laptop"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !strings.HasPrefix(secret, KeyPrefix) || len(secret) < 20 {
		t.Fatalf("secret = %q, want a prefixed, high-entropy key", secret)
	}
	if view.Prefix == "" || strings.Contains(view.Prefix, secret[len(secret)-4:]) {
		t.Logf("prefix = %q (display hint only)", view.Prefix)
	}

	// The store must never hold the plaintext secret.
	if err := s.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	raw := readFile(t, s.Path())
	if strings.Contains(raw, secret) {
		t.Fatal("the keys file contains the plaintext secret")
	}
	if !strings.Contains(raw, hashSecret(secret)) {
		t.Fatal("the keys file does not contain the secret hash")
	}

	key, err := s.Authenticate(secret)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if key.ID != view.ID {
		t.Fatalf("authenticated key = %s, want %s", key.ID, view.ID)
	}

	if _, err := s.Authenticate("gw-deadbeef"); err != ErrUnknownKey {
		t.Fatalf("Authenticate(unknown) = %v, want ErrUnknownKey", err)
	}

	if err := s.Revoke(view.ID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if _, err := s.Authenticate(secret); err != ErrKeyDisabled {
		t.Fatalf("Authenticate after revoke = %v, want ErrKeyDisabled", err)
	}
}

func TestExpiredKeyIsRejected(t *testing.T) {
	s := newTestStore(t)
	secret, view, err := s.Create(CreateOptions{Label: "short", TTL: time.Minute})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := s.Authenticate(secret); err != nil {
		t.Fatalf("a fresh key should authenticate: %v", err)
	}
	// Move the expiry into the past.
	if _, err := s.Update(view.ID, func(k *Key) error {
		past := time.Now().Add(-time.Minute)
		k.ExpiresAt = &past
		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if _, err := s.Authenticate(secret); err != ErrKeyExpired {
		t.Fatalf("Authenticate = %v, want ErrKeyExpired", err)
	}
	if _, err := s.Update(view.ID, func(k *Key) error {
		future := time.Now().Add(time.Hour)
		k.ExpiresAt = &future
		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if _, err := s.Authenticate(secret); err != nil {
		t.Fatalf("Authenticate after extending = %v", err)
	}
}

func TestModelAllowlist(t *testing.T) {
	cases := []struct {
		patterns []string
		model    string
		want     bool
	}{
		{nil, "vendor/model:free", true},
		{[]string{"vendor/model:free"}, "vendor/model:free", true},
		{[]string{"vendor/model:free"}, "vendor/other:free", false},
		{[]string{"*:free"}, "vendor/model:free", true},
		{[]string{"*:free"}, "vendor/model", false},
		{[]string{"vendor/*"}, "vendor/model:free", true},
		{[]string{"vendor/*"}, "other/model:free", false},
		{[]string{"*"}, "anything", true},
		{[]string{"vendor/model:fr*"}, "vendor/model:free", true},
	}
	for _, tc := range cases {
		k := &Key{ModelAllowlist: tc.patterns}
		if got := k.Allows(tc.model); got != tc.want {
			t.Errorf("Allows(%v, %q) = %v, want %v", tc.patterns, tc.model, got, tc.want)
		}
	}
}

func TestRateLimitAndQuota(t *testing.T) {
	s := newTestStore(t)
	_, view, err := s.Create(CreateOptions{Label: "limited", RPM: 1, DailyTokenCap: 10})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	key, err2 := s.authenticateByID(view.ID)
	if err2 != nil {
		t.Fatalf("locating the created key: %v", err2)
	}

	if err := s.Limit(key); err != nil {
		t.Fatalf("first request: %v", err)
	}
	if err := s.Limit(key); err != ErrRateLimited {
		t.Fatalf("second request = %v, want ErrRateLimited", err)
	}

	now := time.Date(2026, 9, 21, 12, 0, 0, 0, time.UTC)
	if s.OverQuota(key, now) {
		t.Fatal("a fresh key should not be over quota")
	}
	s.Charge(key.ID, 9, true, now)
	if s.OverQuota(key, now) {
		t.Fatal("quota should not trip below the cap")
	}
	s.Charge(key.ID, 2, true, now)
	if !s.OverQuota(key, now) {
		t.Fatal("quota should trip once the cap is reached")
	}
	// A new day resets the counters.
	if s.OverQuota(key, now.Add(24*time.Hour)) {
		t.Fatal("quota should reset with the UTC day")
	}

	got, _ := s.Get(key.ID)
	if got.Usage.Requests != 2 || got.Usage.Tokens != 11 || !got.Usage.Estimated {
		t.Fatalf("usage = %+v", got.Usage)
	}
}

func TestGuardMiddleware(t *testing.T) {
	store := newTestStore(t)
	secret, _, err := store.Create(CreateOptions{Label: "client"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	guard := NewGuard(store, true)

	handler := guard.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, ok := KeyFrom(r.Context())
		if !ok {
			// Public paths legitimately carry no key.
			if !guard.PublicPaths[r.URL.Path] {
				t.Errorf("%s ran without an authenticated key", r.URL.Path)
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("X-Key-Id", key.ID)
		w.WriteHeader(http.StatusOK)
	}))

	tests := []struct {
		name   string
		path   string
		header map[string]string
		want   int
	}{
		{"public path", "/healthz", nil, http.StatusOK},
		{"metrics without key", "/metrics", nil, http.StatusOK},
		{"missing key", "/v1/chat/completions", nil, http.StatusUnauthorized},
		{"bad key", "/v1/chat/completions", map[string]string{"Authorization": "Bearer gw-nope"}, http.StatusUnauthorized},
		{"bearer key", "/v1/chat/completions", map[string]string{"Authorization": "Bearer " + secret}, http.StatusOK},
		{"anthropic style key", "/v1/messages", map[string]string{"x-api-key": secret}, http.StatusOK},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, nil)
			for k, v := range tc.header {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tc.want, rec.Body.String())
			}
			if tc.want == http.StatusUnauthorized && !strings.Contains(rec.Body.String(), "api key") {
				t.Errorf("body = %s, want a helpful message", rec.Body.String())
			}
		})
	}
}

// TestGuardErrorsUseTheClientProtocol keeps each SDK able to parse failures.
func TestGuardErrorsUseTheClientProtocol(t *testing.T) {
	guard := NewGuard(newTestStore(t), true)
	handler := guard.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", nil))
	if body := rec.Body.String(); !strings.Contains(body, `"type":"error"`) {
		t.Fatalf("anthropic path body = %s, want the Anthropic envelope", body)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
	if body := rec.Body.String(); !strings.Contains(body, `"code":"missing_api_key"`) {
		t.Fatalf("openai path body = %s, want the OpenAI envelope", body)
	}
}

func TestOptionalKeyStillAppliesLimits(t *testing.T) {
	store := newTestStore(t)
	secret, _, _ := store.Create(CreateOptions{Label: "client", RPM: 1})
	guard := NewGuard(store, false) // keys optional

	handler := guard.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Without a key the request passes through.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("keyless request = %d, want 200", rec.Code)
	}

	// With a key the limits apply.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer "+secret)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("first keyed request = %d, want 200", rec.Code)
	}
	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer "+secret)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second keyed request = %d, want 429", rec.Code)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func TestSessionIssueVerify(t *testing.T) {
	sessions := NewSessions("admin-token", time.Hour)
	now := time.Date(2026, 9, 21, 12, 0, 0, 0, time.UTC)

	token, err := sessions.Issue(now)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if err := sessions.Verify(token, now.Add(30*time.Minute)); err != nil {
		t.Fatalf("Verify within TTL: %v", err)
	}
	if err := sessions.Verify(token, now.Add(2*time.Hour)); err != ErrBadSession {
		t.Fatalf("Verify after TTL = %v, want ErrBadSession", err)
	}
	if err := sessions.Verify(token+"x", now); err != ErrBadSession {
		t.Fatalf("Verify(tampered) = %v, want ErrBadSession", err)
	}
	if err := sessions.Verify("garbage", now); err != ErrBadSession {
		t.Fatalf("Verify(garbage) = %v, want ErrBadSession", err)
	}
	// A different secret must not accept the token.
	if err := NewSessions("other", time.Hour).Verify(token, now); err != ErrBadSession {
		t.Fatal("a token signed with another secret was accepted")
	}
}

func TestAdminAuth(t *testing.T) {
	admin := NewAdminAuth("secret-admin")
	now := time.Now()

	if !admin.Enabled() {
		t.Fatal("Enabled() = false with a token configured")
	}
	if NewAdminAuth("").Enabled() {
		t.Fatal("Enabled() = true without a token")
	}

	// Bearer token, read request.
	req := httptest.NewRequest(http.MethodGet, "/admin/api/status", nil)
	req.Header.Set("Authorization", "Bearer secret-admin")
	if err := admin.Authorized(req, now, false); err != nil {
		t.Fatalf("bearer read: %v", err)
	}
	// Bearer token, write request without the CSRF header.
	req = httptest.NewRequest(http.MethodPost, "/admin/api/keys", nil)
	req.Header.Set("Authorization", "Bearer secret-admin")
	if err := admin.Authorized(req, now, true); err == nil {
		t.Fatal("a write without the CSRF header should be rejected")
	}
	req.Header.Set(CSRFHeader, "1")
	if err := admin.Authorized(req, now, true); err != nil {
		t.Fatalf("bearer write with CSRF: %v", err)
	}
	// Wrong token.
	req = httptest.NewRequest(http.MethodGet, "/admin/api/status", nil)
	req.Header.Set("Authorization", "Bearer nope")
	if err := admin.Authorized(req, now, false); err == nil {
		t.Fatal("an invalid admin token was accepted")
	}

	// Session cookie path.
	token, _ := admin.Sessions.Issue(now)
	req = httptest.NewRequest(http.MethodGet, "/admin/api/status", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: token})
	if err := admin.Authorized(req, now, false); err != nil {
		t.Fatalf("session read: %v", err)
	}
	req = httptest.NewRequest(http.MethodPost, "/admin/api/keys", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: token})
	req.Header.Set(CSRFHeader, "1")
	if err := admin.Authorized(req, now, true); err != nil {
		t.Fatalf("session write: %v", err)
	}
}

// TestGuardRefreshDoesNotBypassAuthentication keeps the rescue path safe: a
// credential that exists nowhere still gets one refresh attempt and is then
// rejected, so the hook cannot be used to skip authentication.
func TestGuardRefreshDoesNotBypassAuthentication(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keys.json")

	// The running server holds a store with no keys yet.
	live := NewStore(path)
	if err := live.Load(); err != nil {
		t.Fatalf("load live store: %v", err)
	}
	guard := NewGuard(live, true)
	guard.PublicPaths = map[string]bool{}

	var calls int
	guard.Refresh = func() {
		calls++
		// Stand in for the CLI writing the file: a key the requester never
		// presented must not grant access.
		cli := NewStore(path)
		if err := cli.Load(); err != nil {
			t.Fatalf("load cli store: %v", err)
		}
		if _, _, err := cli.Create(CreateOptions{Label: "someone-else"}); err != nil {
			t.Fatalf("create: %v", err)
		}
		if err := cli.Save(); err != nil {
			t.Fatalf("save: %v", err)
		}
		live.ReplaceFrom(cli)
	}

	handler := guard.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer gw-presented-but-nonexistent")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if calls != 1 {
		t.Fatalf("refresh called %d times, want exactly 1", calls)
	}
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401: an unknown secret must still be rejected", rec.Code)
	}
}

// TestGuardRefreshAllowsTheKeyItFinds proves the retry actually authenticates:
// the refresh hook installs a known secret and the request that presented it
// succeeds on the same call.
func TestGuardRefreshAllowsTheKeyItFinds(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keys.json")

	live := NewStore(path)
	if err := live.Load(); err != nil {
		t.Fatalf("load live store: %v", err)
	}
	guard := NewGuard(live, true)

	// A key exists on disk but not in the live store yet.
	cli := NewStore(path)
	if err := cli.Load(); err != nil {
		t.Fatalf("load cli store: %v", err)
	}
	secret, _, err := cli.Create(CreateOptions{Label: "cli"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := cli.Save(); err != nil {
		t.Fatalf("save: %v", err)
	}

	guard.Refresh = func() { live.ReplaceFrom(cli) }

	handler := guard.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, ok := KeyFrom(r.Context())
		if !ok {
			t.Error("handler ran without an authenticated key")
		}
		w.Header().Set("X-Key-Id", key.ID)
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer "+secret)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Key-Id") == "" {
		t.Fatal("handler did not receive the refreshed key")
	}
}

// TestDeleteRemovesKeyAndHistory covers the hard delete: the key is gone, its
// usage history goes with it, and the secret stops authenticating.
//
// A personal deployment accumulates throwaway keys, and a console full of
// disabled leftovers makes it harder to see which credential is live. Revoke
// cannot fix that by design, so delete has to exist — and has to be honest that
// the history is not recoverable.
func TestDeleteRemovesKeyAndHistory(t *testing.T) {
	store := newTestStore(t)
	secret, view, err := store.Create(CreateOptions{Label: "throwaway", RPM: 5, DailyTokenCap: 100})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	store.Charge(view.ID, 40, false, time.Now().UTC())
	if _, err := store.Authenticate(secret); err != nil {
		t.Fatalf("the key should work before deletion: %v", err)
	}
	if got := store.Len(); got != 1 {
		t.Fatalf("keys = %d, want 1", got)
	}

	if err := store.Delete(view.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	if _, err := store.Authenticate(secret); err == nil {
		t.Fatal("a deleted key still authenticates")
	}
	if _, ok := store.Get(view.ID); ok {
		t.Error("the key is still listed after deletion")
	}
	if got := store.Len(); got != 0 {
		t.Errorf("keys = %d, want 0", got)
	}
}

// TestDeleteUnknownKeyIsAnError keeps a typo from looking like a successful
// deletion, which would otherwise leave the operator believing a key is gone.
func TestDeleteUnknownKeyIsAnError(t *testing.T) {
	store := newTestStore(t)
	if err := store.Delete("key_doesnotexist"); err == nil {
		t.Fatal("deleting an unknown key must fail")
	}
}

// TestRevokeKeepsTheRecord documents why both operations exist: revoke is the
// reversible one and must leave the key and its history in place.
func TestRevokeKeepsTheRecord(t *testing.T) {
	store := newTestStore(t)
	secret, view, err := store.Create(CreateOptions{Label: "real"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	store.Charge(view.ID, 10, false, time.Now().UTC())

	if err := store.Revoke(view.ID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}

	got, ok := store.Get(view.ID)
	if !ok {
		t.Fatal("revoke removed the key; it must only disable it")
	}
	if got.Enabled {
		t.Error("revoked key is still enabled")
	}
	if got.Usage.Tokens != 10 {
		t.Errorf("usage = %d, want 10: revoke must keep the history", got.Usage.Tokens)
	}
	if _, err := store.Authenticate(secret); err != ErrKeyDisabled {
		t.Errorf("Authenticate error = %v, want ErrKeyDisabled", err)
	}
}
