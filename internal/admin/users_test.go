package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"llm-api-gateway/internal/account"
	"llm-api-gateway/internal/auth"
	"llm-api-gateway/internal/pool"
	"llm-api-gateway/internal/probe"
)

// userAdmin builds a server with one administrator, used for the management routes.
func userAdmin(t *testing.T, extra ...struct {
	name string
	role account.Role
}) *Server {
	t.Helper()
	accounts := account.New("")
	mk := func(name string, role account.Role) {
		if _, err := accounts.Create(account.CreateOptions{
			Username: name, Password: testPassword, Role: role,
		}); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
	}
	mk("root", account.RoleAdmin)
	for _, e := range extra {
		mk(e.name, e.role)
	}
	keys := auth.NewStore(t.TempDir() + "/keys.json")
	if err := keys.Load(); err != nil {
		t.Fatalf("keys load: %v", err)
	}
	return &Server{
		Accounts: accounts, Keys: keys, Pool: pool.New(),
		Budget:   probe.NewBudget(),
		Throttle: account.NewThrottle(account.ThrottlePolicy{}),
		Started:  time.Now(),
	}
}

func adminCookie(t *testing.T, s *Server) string {
	t.Helper()
	return sessionFor(t, s, "root", testPassword)
}

func userIDOf(t *testing.T, s *Server, username string) string {
	t.Helper()
	u, err := s.Accounts.Get(username)
	if err != nil {
		t.Fatalf("get %s: %v", username, err)
	}
	return u.ID
}

func decodeUser(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v (body %s)", err, rec.Body.String())
	}
	return out
}

func errorCodeOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var out struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v (body %s)", err, rec.Body.String())
	}
	return out.Error.Code
}

// TestAdminCreatesAnAccount is the create path, including the two ways a password
// can arrive.
func TestAdminCreatesAnAccount(t *testing.T) {
	s := userAdmin(t)
	cookie := adminCookie(t, s)

	t.Run("with an administrator-chosen password", func(t *testing.T) {
		rec := call(t, s, http.MethodPost, "/admin/api/users", cookie,
			`{"username":"dana","password":"chosen-by-the-admin","role":"user"}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create = %d (body %s)", rec.Code, rec.Body.String())
		}
		body := decodeUser(t, rec)
		if _, leaked := body["password"]; leaked {
			t.Error("an administrator-chosen password must not be echoed back")
		}
		user := body["user"].(map[string]any)
		if user["role"] != "user" || user["status"] != "active" {
			t.Errorf("user = %+v, want an active user-role account", user)
		}
		if user["must_change_password"] != false {
			t.Error("an administrator-chosen password should not force a change")
		}
		// And it must actually work.
		if got := sessionFor(t, s, "dana", "chosen-by-the-admin"); got == "" {
			t.Error("the new account cannot log in with the password that was set")
		}
	})

	t.Run("with a generated password", func(t *testing.T) {
		rec := call(t, s, http.MethodPost, "/admin/api/users", cookie, `{"username":"kai"}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create = %d (body %s)", rec.Code, rec.Body.String())
		}
		body := decodeUser(t, rec)
		pw, _ := body["password"].(string)
		if pw == "" {
			t.Fatal("a generated password must be returned exactly once")
		}
		if body["must_change_password"] != true {
			t.Error("an account whose password was printed rather than chosen must be " +
				"required to change it")
		}
		// It is returned once and only once: a second read of the account must not
		// produce it again.
		rec = call(t, s, http.MethodGet, "/admin/api/keys", cookie, "")
		if strings.Contains(rec.Body.String(), pw) {
			t.Error("the generated password appeared in a later response")
		}
	})
}

// TestCreateRejectsBadInput: the obvious ways to get this wrong, so a caller gets a
// clear answer instead of a 500 from a hash function.
func TestCreateRejectsBadInput(t *testing.T) {
	s := userAdmin(t)
	cookie := adminCookie(t, s)

	for _, tc := range []struct{ name, body string }{
		{"no username", `{"password":"x"}`},
		{"unknown role", `{"username":"x","role":"superuser","password":"whatever-long"}`},
		{"weak password", `{"username":"weak","password":"root"}`},
		{"short password", `{"username":"short","password":"abc"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := call(t, s, http.MethodPost, "/admin/api/users", cookie, tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("= %d (body %s), want 400", rec.Code, rec.Body.String())
			}
		})
	}
	// A duplicate name is a conflict, not a bad request: the request was fine, the
	// world already had that account.
	if rec := call(t, s, http.MethodPost, "/admin/api/users", cookie,
		`{"username":"taken","password":"a-long-enough-password"}`); rec.Code != http.StatusCreated {
		t.Fatalf("setup: create = %d (body %s)", rec.Code, rec.Body.String())
	}
	rec := call(t, s, http.MethodPost, "/admin/api/users", cookie,
		`{"username":"taken","password":"a-long-enough-password"}`)
	if rec.Code != http.StatusConflict {
		t.Errorf("duplicate username = %d, want 409", rec.Code)
	}
	if code := errorCodeOf(t, rec); code != "username_taken" {
		t.Errorf("code = %q, want username_taken", code)
	}
}

// TestLastAdminCannotBeDemotedDisabledOrDeleted is FR-14.9's core rule. Each of
// the three paths is checked, and checked twice: once through the API, and once by
// looking at the directory afterwards, because an API that answers 409 while the
// account changed anyway would be worse than no API.
func TestLastAdminCannotBeDemotedDisabledOrDeleted(t *testing.T) {
	for _, tc := range []struct {
		name, method, path, body string
	}{
		{"demote", http.MethodPatch, "/admin/api/users/{id}", `{"role":"user"}`},
		{"disable", http.MethodPatch, "/admin/api/users/{id}", `{"status":"disabled"}`},
		{"delete", http.MethodDelete, "/admin/api/users/{id}", ``},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := userAdmin(t)
			cookie := adminCookie(t, s)
			id := userIDOf(t, s, "root")
			path := strings.ReplaceAll(tc.path, "{id}", id)

			rec := call(t, s, tc.method, path, cookie, tc.body)
			if rec.Code != http.StatusConflict {
				t.Fatalf("= %d (body %s), want 409", rec.Code, rec.Body.String())
			}
			if code := errorCodeOf(t, rec); code != "last_admin" {
				t.Errorf("code = %q, want last_admin", code)
			}
			// The refusal must be a refusal, not a warning.
			u, err := s.Accounts.Get("root")
			if err != nil {
				t.Fatalf("the account is gone: %v", err)
			}
			if u.Role != account.RoleAdmin || u.Status != account.StatusActive {
				t.Errorf("the last admin is now role=%s status=%s", u.Role, u.Status)
			}
		})
	}
}

// TestSecondAdminCanBeChanged: the rule is about the *last* one, so it has to stop
// being a veto the moment there is a second administrator, or the deployment could
// never be reorganised.
func TestSecondAdminCanBeChanged(t *testing.T) {
	s := userAdmin(t, extraUser("ops", account.RoleAdmin))
	cookie := adminCookie(t, s)

	rec := call(t, s, http.MethodPatch, "/admin/api/users/"+userIDOf(t, s, "ops"), cookie,
		`{"role":"user"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("demoting a second admin = %d (body %s)", rec.Code, rec.Body.String())
	}
	// Now root is the only admin again, and the veto is back.
	rec = call(t, s, http.MethodPatch, "/admin/api/users/"+userIDOf(t, s, "root"), cookie,
		`{"role":"user"}`)
	if rec.Code != http.StatusConflict {
		t.Errorf("demoting the now-last admin = %d, want 409", rec.Code)
	}
}

// TestDisabledAccountsSessionsDieImmediately is the other half of the acceptance:
// disabling an account must take effect on the next request, not at the next login.
func TestDisabledAccountsSessionsDieImmediately(t *testing.T) {
	s := userAdmin(t)
	cookie := adminCookie(t, s)
	if _, err := s.Accounts.Create(account.CreateOptions{
		Username: "dana", Password: testPassword, Role: account.RoleUser,
	}); err != nil {
		t.Fatalf("create dana: %v", err)
	}
	dana := sessionFor(t, s, "dana", testPassword)

	// Working before.
	if rec := call(t, s, http.MethodGet, "/admin/api/status", dana, ""); rec.Code != http.StatusOK {
		t.Fatalf("dana cannot read status before being disabled: %d", rec.Code)
	}
	rec := call(t, s, http.MethodPatch, "/admin/api/users/"+userIDOf(t, s, "dana"), cookie,
		`{"status":"disabled"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable = %d (body %s)", rec.Code, rec.Body.String())
	}
	// Dead on the very next request, with the same cookie.
	rec = call(t, s, http.MethodGet, "/admin/api/status", dana, "")
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("a disabled account's session still works: %d (body %s)", rec.Code, rec.Body.String())
	}
	// And it cannot log in again either.
	if rec := call(t, s, http.MethodPost, "/admin/api/login", "",
		`{"username":"dana","password":"`+testPassword+`"}`); rec.Code != http.StatusUnauthorized {
		t.Errorf("a disabled account can log in: %d", rec.Code)
	}
	// Re-enabling restores it.
	if rec := call(t, s, http.MethodPatch, "/admin/api/users/"+userIDOf(t, s, "dana"), cookie,
		`{"status":"active"}`); rec.Code != http.StatusOK {
		t.Fatalf("re-enable = %d", rec.Code)
	}
	if rec := call(t, s, http.MethodPost, "/admin/api/login", "",
		`{"username":"dana","password":"`+testPassword+`"}`); rec.Code != http.StatusOK {
		t.Errorf("a re-enabled account cannot log in: %d (body %s)", rec.Code, rec.Body.String())
	}
}

// TestPasswordResetInvalidatesSessions covers the epoch bump on the administrative
// path (FR-14.10).
//
// This is the case the store's own comment used to argue against itself about: an
// administrator resets a password *because* the sessions are suspect, so leaving
// them alive defeats the point. It also means "revoke all sessions" needs no
// separate endpoint — resetting the password is it.
func TestPasswordResetInvalidatesSessions(t *testing.T) {
	s := userAdmin(t)
	cookie := adminCookie(t, s)
	if _, err := s.Accounts.Create(account.CreateOptions{
		Username: "dana", Password: testPassword, Role: account.RoleUser,
	}); err != nil {
		t.Fatalf("create dana: %v", err)
	}
	dana := sessionFor(t, s, "dana", testPassword)
	if rec := call(t, s, http.MethodGet, "/admin/api/status", dana, ""); rec.Code != http.StatusOK {
		t.Fatalf("dana cannot read status: %d", rec.Code)
	}

	rec := call(t, s, http.MethodPost, "/admin/api/users/"+userIDOf(t, s, "dana")+"/password",
		cookie, `{"password":"a-brand-new-password"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("reset = %d (body %s)", rec.Code, rec.Body.String())
	}
	if body := decodeUser(t, rec); body["sessions_invalidated"] != true {
		t.Error("the response should say the sessions were invalidated")
	}
	// The old session is dead.
	if rec := call(t, s, http.MethodGet, "/admin/api/status", dana, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("the old session survived a password reset: %d", rec.Code)
	}
	// The old password does not work, and the new one does.
	if rec := call(t, s, http.MethodPost, "/admin/api/login", "",
		`{"username":"dana","password":"`+testPassword+`"}`); rec.Code != http.StatusUnauthorized {
		t.Errorf("the old password still works: %d", rec.Code)
	}
	if rec := call(t, s, http.MethodPost, "/admin/api/login", "",
		`{"username":"dana","password":"a-brand-new-password"}`); rec.Code != http.StatusOK {
		t.Errorf("the new password does not work: %d (body %s)", rec.Code, rec.Body.String())
	}
}

// TestGeneratedPasswordResetIsForcedToChange: a password the holder never chose has
// to be replaced by one they did, or the reset accomplished nothing.
func TestGeneratedPasswordResetIsForcedToChange(t *testing.T) {
	s := userAdmin(t)
	cookie := adminCookie(t, s)
	if _, err := s.Accounts.Create(account.CreateOptions{
		Username: "dana", Password: testPassword, Role: account.RoleUser,
	}); err != nil {
		t.Fatalf("create dana: %v", err)
	}
	rec := call(t, s, http.MethodPost, "/admin/api/users/"+userIDOf(t, s, "dana")+"/password",
		cookie, `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("reset = %d (body %s)", rec.Code, rec.Body.String())
	}
	body := decodeUser(t, rec)
	pw, _ := body["password"].(string)
	if pw == "" {
		t.Fatal("a generated password must be returned once")
	}
	if body["must_change_password"] != true {
		t.Error("the account must be required to change a password it never chose")
	}
	// Logging in with it works, but the account can do almost nothing: the
	// forced-change gate is an allowlist of four paths, and everything else is
	// refused until the account has chosen its own password.
	got := sessionFor(t, s, "dana", pw)
	for _, path := range []string{
		"/admin/api/keys", "/admin/api/sources", "/admin/api/models",
		"/admin/api/tasks", "/admin/api/events", "/admin/api/policy",
	} {
		rec := call(t, s, http.MethodGet, path, got, "")
		if rec.Code != http.StatusForbidden {
			t.Errorf("a forced-change account reached %s: %d (body %s)", path, rec.Code, rec.Body.String())
		}
	}
	// Status is on the allowlist on purpose: the console reads it to learn that it
	// must show the password page, and an account that cannot ask that question
	// would see a blank console instead of an explanation.
	if rec := call(t, s, http.MethodGet, "/admin/api/status", got, ""); rec.Code != http.StatusOK {
		t.Errorf("status should be reachable during a forced change: %d (body %s)",
			rec.Code, rec.Body.String())
	}
	// And the change itself works, which is the point of the whole state.
	rec = call(t, s, http.MethodPost, passwordPath, got,
		`{"current_password":"`+pw+`","new_password":"chosen-by-the-holder"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("the account cannot change its own password: %d (body %s)", rec.Code, rec.Body.String())
	}
	after := sessionFor(t, s, "dana", "chosen-by-the-holder")
	if rec := call(t, s, http.MethodGet, "/admin/api/keys", after, ""); rec.Code != http.StatusOK {
		t.Errorf("after changing its password the account is still gated: %d (body %s)",
			rec.Code, rec.Body.String())
	}
}

// TestDeleteRefusesWhileTheAccountOwnsKeys: the orphaning hazard. Keys keep an owner
// id, so removing the account would leave credentials that work, that their creator
// can no longer see, and that nobody but an administrator can revoke.
func TestDeleteRefusesWhileTheAccountOwnsKeys(t *testing.T) {
	s := userAdmin(t)
	cookie := adminCookie(t, s)
	if _, err := s.Accounts.Create(account.CreateOptions{
		Username: "dana", Password: testPassword, Role: account.RoleUser,
	}); err != nil {
		t.Fatalf("create dana: %v", err)
	}
	danaID := userIDOf(t, s, "dana")
	if _, _, err := s.Keys.Create(auth.CreateOptions{Label: "dana-laptop", OwnerID: danaID}); err != nil {
		t.Fatalf("create key: %v", err)
	}

	rec := call(t, s, http.MethodDelete, "/admin/api/users/"+danaID, cookie, "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete = %d (body %s), want 409", rec.Code, rec.Body.String())
	}
	if code := errorCodeOf(t, rec); code != "owns_keys" {
		t.Errorf("code = %q, want owns_keys", code)
	}
	if !strings.Contains(rec.Body.String(), "1 client key") {
		t.Errorf("the error should say how many keys are in the way: %s", rec.Body.String())
	}
	// Once the key is gone, the account can be.
	if err := s.Keys.Delete(mustKeyID(t, s, danaID)); err != nil {
		t.Fatalf("delete key: %v", err)
	}
	if rec := call(t, s, http.MethodDelete, "/admin/api/users/"+danaID, cookie, ""); rec.Code != http.StatusOK {
		t.Errorf("delete after removing the key = %d (body %s)", rec.Code, rec.Body.String())
	}
}

func mustKeyID(t *testing.T, s *Server, ownerID string) string {
	t.Helper()
	owned := s.Keys.ListByOwner(ownerID)
	if len(owned) == 0 {
		t.Fatal("expected a key owned by this account")
	}
	return owned[0].ID
}

// TestUserRoleCannotReachUserManagement: the whole point of CapManageUser. A `user`
// account must not be able to create accounts, promote itself, or delete anybody.
func TestUserRoleCannotReachUserManagement(t *testing.T) {
	s := userAdmin(t)
	if _, err := s.Accounts.Create(account.CreateOptions{
		Username: "dana", Password: testPassword, Role: account.RoleUser,
	}); err != nil {
		t.Fatalf("create dana: %v", err)
	}
	dana := sessionFor(t, s, "dana", testPassword)
	danaID := userIDOf(t, s, "dana")

	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/admin/api/users", `{"username":"sneaky","password":"a-long-password"}`},
		{http.MethodPatch, "/admin/api/users/" + danaID, `{"role":"admin"}`},
		{http.MethodPatch, "/admin/api/users/" + userIDOf(t, s, "root"), `{"status":"disabled"}`},
		{http.MethodPost, "/admin/api/users/" + userIDOf(t, s, "root") + "/password", `{"password":"a-long-password"}`},
		{http.MethodDelete, "/admin/api/users/" + userIDOf(t, s, "root"), ``},
	} {
		rec := call(t, s, tc.method, tc.path, dana, tc.body)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s %s = %d (body %s), want 403", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
	// Nothing changed.
	if u, _ := s.Accounts.Get("root"); u.Role != account.RoleAdmin || u.Status != account.StatusActive {
		t.Error("a user account changed the administrator")
	}
	if u, _ := s.Accounts.Get("dana"); u.Role != account.RoleUser {
		t.Error("a user account promoted itself")
	}
	if s.Accounts.Len() != 2 {
		t.Errorf("account count = %d, want 2: a user account created one", s.Accounts.Len())
	}
}

// TestManagementChangesSurviveAReload is the T9 lesson applied: a management change
// that is acknowledged and then lost on the next restart is worse than a refusal,
// because the operator believes it happened.
func TestManagementChangesSurviveAReload(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/users.json"
	store := account.New(path)
	if _, err := store.Create(account.CreateOptions{
		Username: "root", Password: testPassword, Role: account.RoleAdmin,
	}); err != nil {
		t.Fatalf("create root: %v", err)
	}
	keys := auth.NewStore(dir + "/keys.json")
	if err := keys.Load(); err != nil {
		t.Fatalf("keys load: %v", err)
	}
	s := &Server{Accounts: store, Keys: keys, Pool: pool.New(),
		Budget: probe.NewBudget(), Started: time.Now()}

	rec := call(t, s, http.MethodPost, "/admin/api/users", adminCookie(t, s),
		`{"username":"dana","password":"a-long-enough-password","role":"user"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d (body %s)", rec.Code, rec.Body.String())
	}

	// A fresh store reading the same file, which is what a restart does.
	reloaded := account.New(path)
	if err := reloaded.Load(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if _, err := reloaded.Get("dana"); err != nil {
		t.Fatalf("the created account did not survive: %v", err)
	}
}

// TestUnknownUserIs404 covers the id path on every mutating route.
func TestUnknownUserIs404(t *testing.T) {
	s := userAdmin(t)
	cookie := adminCookie(t, s)
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPatch, "/admin/api/users/usr_nope", `{"role":"user"}`},
		{http.MethodPost, "/admin/api/users/usr_nope/password", `{"password":"a-long-password"}`},
		{http.MethodDelete, "/admin/api/users/usr_nope", ``},
	} {
		rec := call(t, s, tc.method, tc.path, cookie, tc.body)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404", tc.method, tc.path, rec.Code)
		}
	}
}

// TestUpdateWithNothingToChangeIsRejected: a PATCH that changes nothing should say
// so rather than report success, or a console will show "saved" for a no-op and the
// operator will think a change took effect.
func TestUpdateWithNothingToChangeIsRejected(t *testing.T) {
	s := userAdmin(t)
	rec := call(t, s, http.MethodPatch, "/admin/api/users/"+userIDOf(t, s, "root"),
		adminCookie(t, s), `{}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("= %d, want 400", rec.Code)
	}
}

// TestBadStatusAndRoleValues: the enums are checked before anything is applied, so a
// typo does not half-apply.
func TestBadStatusAndRoleValues(t *testing.T) {
	s := userAdmin(t)
	cookie := adminCookie(t, s)
	id := userIDOf(t, s, "root")
	for _, body := range []string{`{"status":"paused"}`, `{"role":"root"}`} {
		rec := call(t, s, http.MethodPatch, "/admin/api/users/"+id, cookie, body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("PATCH %s = %d, want 400", body, rec.Code)
		}
	}
	if u, _ := s.Accounts.Get("root"); u.Role != account.RoleAdmin || u.Status != account.StatusActive {
		t.Error("a rejected update still changed the account")
	}
}

func extraUser(name string, role account.Role) struct {
	name string
	role account.Role
} {
	return struct {
		name string
		role account.Role
	}{name, role}
}
