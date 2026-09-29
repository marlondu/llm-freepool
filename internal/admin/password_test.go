package admin

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"llm-api-gateway/internal/account"
	"llm-api-gateway/internal/auth"
	"llm-api-gateway/internal/pool"
	"llm-api-gateway/internal/probe"
)

const changedPassword = "a-different-long-passphrase"

// bootstrapped builds a server whose only account is a freshly bootstrapped admin
// that must change its password.
func bootstrapped(t *testing.T) (*Server, *account.Store, account.Bootstrap) {
	t.Helper()
	accounts := account.New("")
	boot, err := accounts.Bootstrap()
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if !boot.Created {
		t.Fatal("Bootstrap did not create an account")
	}
	return &Server{
		Accounts: accounts, Pool: pool.New(), Budget: probe.NewBudget(), Started: time.Now(),
	}, accounts, boot
}

// loginAs performs a password login and returns the session cookie header value.
func loginAs(t *testing.T, s *Server, username, password string) string {
	t.Helper()
	rec := do(t, s, http.MethodPost, "/admin/api/login",
		`{"username":"`+username+`","password":"`+password+`"}`, map[string]string{auth.CSRFHeader: "1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("login as %s = %d (body %s)", username, rec.Code, rec.Body.String())
	}
	return auth.SessionCookie + "=" + sessionCookie(t, rec).Value
}

// TestBootstrapCreatesAnAdminWithAGeneratedPassword is FR-14.3's first
// acceptance point: a first start produces an administrator, and its password is
// random rather than a documented default.
func TestBootstrapCreatesAnAdminWithAGeneratedPassword(t *testing.T) {
	_, accounts, boot := bootstrapped(t)

	if boot.User.Username != account.BootstrapUsername {
		t.Errorf("username = %q, want %q", boot.User.Username, account.BootstrapUsername)
	}
	if boot.User.Role != account.RoleAdmin {
		t.Errorf("role = %q, want admin", boot.User.Role)
	}
	if len(boot.Password) < account.MinPasswordLen {
		t.Errorf("generated password is %d characters, want at least %d",
			len(boot.Password), account.MinPasswordLen)
	}
	// It is a generated password, not a documented one.
	if err := account.CheckDefaultPassword(boot.User.Username, boot.Password); err != nil {
		t.Errorf("the generated password is the documented default: %v", err)
	}
	if boot.Password == "root" || boot.Password == "rootroot1234" {
		t.Errorf("the generated password is %q", boot.Password)
	}
	// And the account must change it.
	if !boot.User.MustChangePassword {
		t.Error("the bootstrapped account is not required to change its password")
	}
	// The stored hash verifies the printed password, which is what ties the log line
	// to the account.
	stored, err := accounts.Get(boot.User.Username)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !account.VerifyPassword(stored.PasswordHash, boot.Password) {
		t.Error("the printed password does not verify against the stored hash")
	}
}

// TestBootstrapIsIdempotent: it runs on every start, so a second call must change
// nothing — in particular it must not print a second password or reset the flag on
// an account that has already chosen one.
func TestBootstrapIsIdempotent(t *testing.T) {
	_, accounts, first := bootstrapped(t)

	second, err := accounts.Bootstrap()
	if err != nil {
		t.Fatalf("second bootstrap: %v", err)
	}
	if second.Created {
		t.Error("a second bootstrap created another account")
	}
	if second.Password != "" {
		t.Error("a second bootstrap produced a password; it would be printed again")
	}
	if accounts.Len() != 1 {
		t.Errorf("the directory holds %d accounts after two bootstraps, want 1", accounts.Len())
	}
	// A bootstrapped-and-unmodified admin keeps the flag; one that changed its
	// password must not get it back.
	if err := accounts.ChangePassword(account.BootstrapUsername, first.Password, changedPassword); err != nil {
		t.Fatalf("change password: %v", err)
	}
	third, err := accounts.Bootstrap()
	if err != nil {
		t.Fatalf("third bootstrap: %v", err)
	}
	if third.Created {
		t.Error("a third bootstrap created an account although one was active")
	}
	if accounts.NeedsPasswordChange(account.BootstrapUsername) {
		t.Error("bootstrap re-armed the forced change on an account that already set a password")
	}
}

// TestForcedChangeGatesEverythingElse is FR-14.3's second acceptance point: until the
// password is changed, the management surface answers 403.
func TestForcedChangeGatesEverythingElse(t *testing.T) {
	s, _, boot := bootstrapped(t)
	cookie := loginAs(t, s, boot.User.Username, boot.Password)

	// Reads and writes alike: a half-configured account must not be able to change
	// the service's behaviour any more than it can look around.
	refused := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/admin/api/models", ""},
		{http.MethodGet, "/admin/api/keys", ""},
		{http.MethodGet, "/admin/api/sources", ""},
		{http.MethodGet, "/admin/api/tasks", ""},
		{http.MethodPost, "/admin/api/keys", `{"label":"x","allow":["*"]}`},
		{http.MethodPost, "/admin/api/sources/delete", `{"id":"x"}`},
		{http.MethodPost, "/admin/api/models/probe", `{"id":"x"}`},
		{http.MethodPost, "/admin/api/tasks/run", `{"name":"probe"}`},
	}
	for _, tc := range refused {
		headers := map[string]string{"Cookie": cookie, auth.CSRFHeader: "1"}
		if tc.body != "" {
			headers["Content-Type"] = "application/json"
		}
		rec := do(t, s, tc.method, tc.path, tc.body, headers)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s %s = %d, want 403 while a password change is required (body %s)",
				tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// The two it may reach.
	if rec := do(t, s, http.MethodGet, passwordPath, "", map[string]string{"Cookie": cookie}); rec.Code == http.StatusForbidden {
		t.Error("the password endpoint is gated; an account that must change its password cannot")
	}
	if rec := do(t, s, http.MethodPost, "/admin/api/logout", "", map[string]string{"Cookie": cookie}); rec.Code != http.StatusOK {
		t.Errorf("logout = %d, want 200 while a password change is required", rec.Code)
	}
}

// TestPasswordChangeClearsTheGate is the other half: after the change, everything
// works.
func TestPasswordChangeClearsTheGate(t *testing.T) {
	s, accounts, boot := bootstrapped(t)
	cookie := loginAs(t, s, boot.User.Username, boot.Password)

	body := `{"current_password":"` + boot.Password + `","new_password":"` + changedPassword + `"}`
	rec := do(t, s, http.MethodPost, passwordPath, body, map[string]string{
		"Cookie": cookie, auth.CSRFHeader: "1", "Content-Type": "application/json",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("password change = %d (body %s)", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out["reauthenticate"] != true {
		t.Errorf("body = %v, want reauthenticate=true so the console re-logs in", out)
	}

	// The gate is gone for a new session.
	if accounts.NeedsPasswordChange(boot.User.Username) {
		t.Error("the forced change is still required after the password was changed")
	}
	fresh := loginAs(t, s, boot.User.Username, changedPassword)
	if rec := do(t, s, http.MethodGet, "/admin/api/models", "", map[string]string{"Cookie": fresh}); rec.Code != http.StatusOK {
		t.Errorf("the models list = %d after a password change, want 200", rec.Code)
	}
	// And the old password no longer works.
	if rec := do(t, s, http.MethodPost, "/admin/api/login",
		`{"username":"root","password":"`+boot.Password+`"}`,
		map[string]string{auth.CSRFHeader: "1"}); rec.Code != http.StatusUnauthorized {
		t.Errorf("the old password still logs in: HTTP %d", rec.Code)
	}
}

// TestPasswordChangeInvalidatesExistingSessions is FR-14.3's third acceptance
// point, and the reason the session payload carries an epoch.
func TestPasswordChangeInvalidatesExistingSessions(t *testing.T) {
	s, _, boot := bootstrapped(t)
	stale := loginAs(t, s, boot.User.Username, boot.Password)

	// A second session, so the change is not the only one in existence.
	alsoStale := loginAs(t, s, boot.User.Username, boot.Password)

	body := `{"current_password":"` + boot.Password + `","new_password":"` + changedPassword + `"}`
	rec := do(t, s, http.MethodPost, passwordPath, body, map[string]string{
		"Cookie": stale, auth.CSRFHeader: "1", "Content-Type": "application/json",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("password change = %d (body %s)", rec.Code, rec.Body.String())
	}

	// The session that made the change is dead too: the client re-logs in. Keeping
	// it alive would mean a password change did not end the old credential's reach.
	for name, cookie := range map[string]string{"the changing session": stale, "another session": alsoStale} {
		got := do(t, s, http.MethodGet, "/admin/api/models", "", map[string]string{"Cookie": cookie})
		if got.Code != http.StatusUnauthorized {
			t.Errorf("%s still works after a password change: HTTP %d (body %s)",
				name, got.Code, got.Body.String())
		}
	}
	// A new session works.
	fresh := loginAs(t, s, boot.User.Username, changedPassword)
	if got := do(t, s, http.MethodGet, "/admin/api/models", "", map[string]string{"Cookie": fresh}); got.Code != http.StatusOK {
		t.Errorf("a session issued after the change = %d, want 200", got.Code)
	}
}

// TestPasswordChangeRequiresTheCurrentPassword: a session can be a leftover from a
// shared machine, so this endpoint is the one place where possession of a session is
// not enough.
func TestPasswordChangeRequiresTheCurrentPassword(t *testing.T) {
	s, _, boot := bootstrapped(t)
	cookie := loginAs(t, s, boot.User.Username, boot.Password)

	for _, wrong := range []string{"", "not-the-password", boot.Password + "x"} {
		body := `{"current_password":"` + wrong + `","new_password":"` + changedPassword + `"}`
		rec := do(t, s, http.MethodPost, passwordPath, body, map[string]string{
			"Cookie": cookie, auth.CSRFHeader: "1", "Content-Type": "application/json",
		})
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("current_password=%q was accepted: HTTP %d", wrong, rec.Code)
		}
	}
	// The password is unchanged, so the old one still works.
	if rec := do(t, s, http.MethodPost, "/admin/api/login",
		`{"username":"root","password":"`+boot.Password+`"}`,
		map[string]string{auth.CSRFHeader: "1"}); rec.Code != http.StatusOK {
		t.Errorf("the original password stopped working after a rejected change: HTTP %d", rec.Code)
	}
}

// TestPasswordChangeEnforcesThePolicy: a forced change must not be a way to set a
// weak password.
func TestPasswordChangeEnforcesThePolicy(t *testing.T) {
	s, _, boot := bootstrapped(t)
	cookie := loginAs(t, s, boot.User.Username, boot.Password)

	for _, weak := range []string{"short", "password1234", "aaaaaaaaaaaaaa"} {
		body := `{"current_password":"` + boot.Password + `","new_password":"` + weak + `"}`
		rec := do(t, s, http.MethodPost, passwordPath, body, map[string]string{
			"Cookie": cookie, auth.CSRFHeader: "1", "Content-Type": "application/json",
		})
		if rec.Code != http.StatusBadRequest {
			t.Errorf("new_password=%q was accepted: HTTP %d (body %s)", weak, rec.Code, rec.Body.String())
		}
	}
	// The account is still gated, because none of those changes took effect.
	if rec := do(t, s, http.MethodGet, "/admin/api/models", "", map[string]string{"Cookie": cookie}); rec.Code != http.StatusForbidden {
		t.Errorf("the account is no longer gated after only rejected changes: HTTP %d", rec.Code)
	}
}

// TestTokenSessionIsNotGated: the emergency channel must not be caught by the
// forced-change rule, or losing the generated password would mean losing the console
// entirely (FR-14.13).
func TestTokenSessionIsNotGated(t *testing.T) {
	s, _, _ := bootstrapped(t)
	rec := do(t, s, http.MethodPost, "/admin/api/login", `{"token":"`+adminToken+`"}`,
		map[string]string{auth.CSRFHeader: "1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("token login = %d", rec.Code)
	}
	cookie := auth.SessionCookie + "=" + sessionCookie(t, rec).Value
	if got := do(t, s, http.MethodGet, "/admin/api/models", "", map[string]string{"Cookie": cookie}); got.Code != http.StatusOK {
		t.Errorf("a token session is gated by the forced change: HTTP %d", got.Code)
	}
}

// TestPasswordChangeRefusesATokenSession: a token has no password to change, and
// pretending otherwise would leave an operator with no way to rotate it.
func TestPasswordChangeRefusesATokenSession(t *testing.T) {
	s, _, _ := bootstrapped(t)
	rec := do(t, s, http.MethodPost, "/admin/api/login", `{"token":"`+adminToken+`"}`,
		map[string]string{auth.CSRFHeader: "1"})
	cookie := auth.SessionCookie + "=" + sessionCookie(t, rec).Value

	got := do(t, s, http.MethodPost, passwordPath, `{"current_password":"x","new_password":"y"}`,
		map[string]string{"Cookie": cookie, auth.CSRFHeader: "1", "Content-Type": "application/json"})
	if got.Code != http.StatusBadRequest {
		t.Errorf("a token session could reach the password change: HTTP %d (body %s)", got.Code, got.Body.String())
	}
	if code := errorCode(t, got); code != "no_account" {
		t.Errorf("code = %q, want no_account", code)
	}
}

// TestPasswordChangeRequiresASession: the endpoint must not be usable anonymously.
func TestPasswordChangeRequiresASession(t *testing.T) {
	s, _, boot := bootstrapped(t)
	got := do(t, s, http.MethodPost, passwordPath,
		`{"current_password":"`+boot.Password+`","new_password":"`+changedPassword+`"}`,
		map[string]string{auth.CSRFHeader: "1", "Content-Type": "application/json"})
	if got.Code != http.StatusUnauthorized {
		t.Errorf("an anonymous password change = %d, want 401", got.Code)
	}
}

// TestPasswordChangeRequiresTheCSRFHeader: it is a write, so FR-10.7 applies like
// any other.
func TestPasswordChangeRequiresTheCSRFHeader(t *testing.T) {
	s, _, boot := bootstrapped(t)
	cookie := loginAs(t, s, boot.User.Username, boot.Password)

	got := do(t, s, http.MethodPost, passwordPath,
		`{"current_password":"`+boot.Password+`","new_password":"`+changedPassword+`"}`,
		map[string]string{"Cookie": cookie, "Content-Type": "application/json"})
	if got.Code != http.StatusUnauthorized {
		t.Errorf("a password change without the CSRF header = %d, want 401", got.Code)
	}
}

// TestForcedChangeIsAudited: a refused attempt is a management action, and FR-14.11
// does not carve out the forced-change gate.
func TestForcedChangeIsAudited(t *testing.T) {
	rec := &recorder{}
	accounts := account.New("")
	boot, err := accounts.Bootstrap()
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	s := &Server{Accounts: accounts, Pool: pool.New(), Events: rec, Started: time.Now()}
	cookie := loginAs(t, s, boot.User.Username, boot.Password)

	if len(rec.all()) != 0 {
		t.Fatalf("the login itself was audited: %d events", len(rec.all()))
	}
	do(t, s, http.MethodPost, "/admin/api/keys", `{"label":"x"}`, map[string]string{
		"Cookie": cookie, auth.CSRFHeader: "1", "Content-Type": "application/json",
	})
	events := rec.all()
	if len(events) != 1 {
		t.Fatalf("got %d events for a refused write, want 1", len(events))
	}
	if events[0].Status != http.StatusForbidden {
		t.Errorf("audited status = %d, want 403", events[0].Status)
	}
	if !strings.HasPrefix(events[0].Route, "/admin/api/keys") {
		t.Errorf("audited route = %q, want the attempted path", events[0].Route)
	}
}

// TestDefaultPasswordIsRefused documents the deliberate omission: FR-14.3 asks for
// `root/root` to be an explicit opt-in, and this build does not offer it, so the
// honest answer is a refusal rather than a well-known credential.
func TestDefaultPasswordIsRefused(t *testing.T) {
	if err := account.CheckDefaultPassword("root", "root"); err == nil {
		t.Error("the root/root default was accepted")
	}
	// Anything else is not the default and is not this function's business.
	if err := account.CheckDefaultPassword("root", changedPassword); err != nil {
		t.Errorf("a non-default password was refused by the default check: %v", err)
	}
}

// TestGateOnlyAppliesToForcedAccounts: an ordinary account is not gated, or every
// existing user would suddenly be locked out of the console.
func TestGateOnlyAppliesToForcedAccounts(t *testing.T) {
	s, _, boot := bootstrapped(t)
	// Change the password, which clears the flag.
	body := `{"current_password":"` + boot.Password + `","new_password":"` + changedPassword + `"}`
	if rec := do(t, s, http.MethodPost, passwordPath, body, map[string]string{
		"Cookie": loginAs(t, s, boot.User.Username, boot.Password), auth.CSRFHeader: "1",
		"Content-Type": "application/json",
	}); rec.Code != http.StatusOK {
		t.Fatalf("password change = %d (body %s)", rec.Code, rec.Body.String())
	}
	cookie := loginAs(t, s, account.BootstrapUsername, changedPassword)
	if got := do(t, s, http.MethodGet, "/admin/api/models", "", map[string]string{"Cookie": cookie}); got.Code != http.StatusOK {
		t.Errorf("an account that already set a password is gated: HTTP %d", got.Code)
	}
}

// TestPasswordChangeIsPersistedImmediately is the bug this test was written for.
//
// A password change that only reached memory works until the next restart, then
// silently reverts — and the operator who "just changed it" is locked out with no
// obvious cause. It is invisible to every other test in this file, because they all
// use the same in-memory store.
func TestPasswordChangeIsPersistedImmediately(t *testing.T) {
	dir := t.TempDir()
	accounts := account.New(account.DefaultPath(dir))
	boot, err := accounts.Bootstrap()
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if err := accounts.Save(); err != nil {
		t.Fatalf("initial save: %v", err)
	}
	s := &Server{Accounts: accounts, Pool: pool.New(), Started: time.Now()}
	cookie := loginAs(t, s, boot.User.Username, boot.Password)

	body := `{"current_password":"` + boot.Password + `","new_password":"` + changedPassword + `"}`
	rec := do(t, s, http.MethodPost, passwordPath, body, map[string]string{
		"Cookie": cookie, auth.CSRFHeader: "1", "Content-Type": "application/json",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("password change = %d (body %s)", rec.Code, rec.Body.String())
	}

	// A brand new process, reading only what is on disk.
	reloaded := account.New(account.DefaultPath(dir))
	if err := reloaded.Load(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if _, err := reloaded.Verify(boot.User.Username, changedPassword); err != nil {
		t.Errorf("the new password does not survive a reload: %v", err)
	}
	if _, err := reloaded.Verify(boot.User.Username, boot.Password); err == nil {
		t.Error("the old password still works after a reload; the change was not persisted")
	}
	if reloaded.NeedsPasswordChange(boot.User.Username) {
		t.Error("the forced change is still required after a reload; the change was not persisted")
	}
	// And the epoch survived, which is what makes old sessions stay dead across a
	// restart rather than coming back to life.
	user, err := reloaded.Get(boot.User.Username)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if user.SessionEpoch == 0 {
		t.Error("the session epoch did not survive the reload; old sessions would revive")
	}
}

// TestPasswordChangeReportsAFailedPersist: if the directory cannot be written, the
// change must not be reported as done.
func TestPasswordChangeReportsAFailedPersist(t *testing.T) {
	dir := t.TempDir()
	accounts := account.New(account.DefaultPath(dir))
	boot, err := accounts.Bootstrap()
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if err := accounts.Save(); err != nil {
		t.Fatalf("initial save: %v", err)
	}
	// Make the save fail by putting a directory where the file belongs: the atomic
	// write needs to create a temp file beside it, and a directory of that name
	// cannot be replaced by a rename.
	path := account.DefaultPath(dir)
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove the file: %v", err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatalf("block the path: %v", err)
	}
	s := &Server{Accounts: accounts, Pool: pool.New(), Started: time.Now()}
	cookie := loginAs(t, s, boot.User.Username, boot.Password)

	body := `{"current_password":"` + boot.Password + `","new_password":"` + changedPassword + `"}`
	rec := do(t, s, http.MethodPost, passwordPath, body, map[string]string{
		"Cookie": cookie, auth.CSRFHeader: "1", "Content-Type": "application/json",
	})
	if rec.Code == http.StatusOK {
		t.Error("a password change reported success although the directory could not be written")
	}
	if code := errorCode(t, rec); code != "persist_failed" {
		t.Errorf("code = %q, want persist_failed", code)
	}
}

// TestForcedChangeAccountCanStillAskWhoItIs covers the dependency that shipped
// broken once: the console discovers a forced change by reading GET /session, and
// while that route was not on the allowlist below, a half-configured account was
// refused at precisely the endpoint that explains why. The console then fell back to
// its login form and the change-password page could never be reached.
//
// The allowlist is deliberately closed (a new admin route must be opened to a
// half-configured account on purpose), so this test is what stops a route the
// console depends on from being left out of it.
func TestForcedChangeAccountCanStillAskWhoItIs(t *testing.T) {
	s := userAdmin(t)
	if _, err := s.Accounts.Create(account.CreateOptions{
		Username: "dana", Password: testPassword, Role: account.RoleUser,
	}); err != nil {
		t.Fatalf("create dana: %v", err)
	}
	if err := s.Accounts.SetMustChangePassword("dana", true); err != nil {
		t.Fatalf("set flag: %v", err)
	}
	cookie := sessionFor(t, s, "dana", testPassword)

	// The console's two round trips on this screen.
	for _, path := range []string{"/admin/api/session", "/admin/api/status"} {
		rec := call(t, s, http.MethodGet, path, cookie, "")
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d (body %s), want 200: the console cannot render the "+
				"change-password page without it", path, rec.Code, rec.Body.String())
		}
	}
	// And the answer it needs must actually say the password must change, or the
	// console would show the ordinary interface and every control would 403.
	rec := call(t, s, http.MethodGet, "/admin/api/session", cookie, "")
	if !strings.Contains(rec.Body.String(), `"must_change_password":true`) {
		t.Errorf("session does not report the forced change: %s", rec.Body.String())
	}

	// Everything else is still refused, which is the point of the allowlist.
	for _, path := range []string{
		"/admin/api/keys", "/admin/api/sources", "/admin/api/models",
		"/admin/api/tasks", "/admin/api/events", "/admin/api/policy",
		"/admin/api/users",
	} {
		rec := call(t, s, http.MethodGet, path, cookie, "")
		if rec.Code != http.StatusForbidden {
			t.Errorf("GET %s = %d, want 403 while a password change is required",
				path, rec.Code)
		}
	}
}

// TestForcedChangeAllowlistIsNotADenylist is the shape of the allowlist itself: a
// route added later is refused by default, and adding a line to the list is the
// deliberate act this file documents.
func TestForcedChangeAllowlistIsNotADenylist(t *testing.T) {
	if !allowedDuringForcedChange["/admin/api/session"] {
		t.Error("/admin/api/session must be reachable during a forced change; the " +
			"console reads it to learn that it must show the password page")
	}
	if !allowedDuringForcedChange[passwordPath] {
		t.Error("the password route itself must be reachable, or the account can never comply")
	}
	// Nothing outside the management surface may be in here.
	for path := range allowedDuringForcedChange {
		if !strings.HasPrefix(path, "/admin/api/") {
			t.Errorf("allowlist contains %q, which is not an admin API route", path)
		}
	}
}
