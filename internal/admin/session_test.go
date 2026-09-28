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
)

const testPassword = "a-long-enough-passphrase"

// loginServer builds a server with an account directory holding one admin and one
// ordinary user.
func loginServer(t *testing.T) (*Server, *account.Store) {
	t.Helper()
	accounts := account.New("")
	if _, err := accounts.Create(account.CreateOptions{
		Username: "root", Password: testPassword, Role: account.RoleAdmin,
	}); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	if _, err := accounts.Create(account.CreateOptions{
		Username: "alice", Password: testPassword, Role: account.RoleUser,
	}); err != nil {
		t.Fatalf("create user: %v", err)
	}
	// Pool is wired because handleStatus reads it; a fixture that omits it turns
	// every session assertion into a nil-pointer panic instead of a real result.
	return &Server{Accounts: accounts, Pool: pool.New(), Started: time.Now()}, accounts
}

// postLogin performs a login and returns the recorder.
func postLogin(t *testing.T, s *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	return do(t, s, http.MethodPost, "/admin/api/login", body, map[string]string{auth.CSRFHeader: "1"})
}

// sessionCookie extracts the session cookie from a login response.
func sessionCookie(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == auth.SessionCookie {
			return c
		}
	}
	t.Fatalf("no session cookie in the login response (status %d, body %s)", rec.Code, rec.Body.String())
	return nil
}

// TestLoginWithTokenIsUnchanged is FR-14.13 stated as a test: the token channel must
// behave exactly as before, because deploy/verify.sh and the acceptance suite
// depend on it.
func TestLoginWithTokenIsUnchanged(t *testing.T) {
	s, _ := loginServer(t)

	rec := postLogin(t, s, `{"token":"`+adminToken+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("token login = %d (body %s)", rec.Code, rec.Body.String())
	}
	cookie := sessionCookie(t, rec)
	// The pre-existing shape: three parts, and no account behind it.
	if strings.Count(cookie.Value, ".") != 2 {
		t.Errorf("token session = %q, want the pre-T8 three-part shape", cookie.Value)
	}
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode {
		t.Errorf("cookie flags = %+v, want HttpOnly and SameSite=Strict", cookie)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["ok"] != true {
		t.Errorf("body = %v, want ok", body)
	}
	// A token session must not be given a role, or T10's capability guard would
	// have a second source of truth.
	if _, present := body["role"]; present {
		t.Errorf("a token login reported a role: %v", body["role"])
	}
	if body["channel"] != "token" {
		t.Errorf("channel = %v, want token", body["channel"])
	}
}

// TestTokenErrorCodesAreUnchanged: scripts may match on these, and FR-14.13 says the
// token channel is preserved. Only the password channel gets a unified error.
func TestTokenErrorCodesAreUnchanged(t *testing.T) {
	s, _ := loginServer(t)

	rec := postLogin(t, s, `{"token":"wrong"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("a wrong token = %d, want 401", rec.Code)
	}
	if code := errorCode(t, rec); code != "invalid_token" {
		t.Errorf("code = %q, want invalid_token", code)
	}

	rec = postLogin(t, s, `{}`)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("no credentials = %d, want 401", rec.Code)
	}
	if code := errorCode(t, rec); code != "missing_credentials" {
		t.Errorf("code = %q, want missing_credentials", code)
	}
}

// TestLoginWithPassword is the new channel.
func TestLoginWithPassword(t *testing.T) {
	s, _ := loginServer(t)

	rec := postLogin(t, s, `{"username":"root","password":"`+testPassword+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("password login = %d (body %s)", rec.Code, rec.Body.String())
	}
	cookie := sessionCookie(t, rec)
	if strings.Count(cookie.Value, ".") != 5 {
		t.Errorf("account session = %q, want six parts carrying the id, role and epoch", cookie.Value)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["channel"] != "password" {
		t.Errorf("channel = %v, want password", body["channel"])
	}
	if body["role"] != "admin" {
		t.Errorf("role = %v, want admin", body["role"])
	}
	if id, _ := body["user_id"].(string); !strings.HasPrefix(id, "usr_") {
		t.Errorf("user_id = %v, want an account id", body["user_id"])
	}

	// The session must actually work. /admin/api/models is used rather than
	// /admin/api/status because status also reads the budget and the scheduler, and
	// a session test should not depend on subsystems it is not about.
	status := do(t, s, http.MethodGet, "/admin/api/models", "",
		map[string]string{"Cookie": auth.SessionCookie + "=" + cookie.Value})
	if status.Code != http.StatusOK {
		t.Errorf("a request with the new session = %d, want 200 (body %s)", status.Code, status.Body.String())
	}
}

// TestPasswordLoginFailuresAreIndistinguishable is FR-14.4, and the strongest
// version of it: the entire response must be byte-identical, not merely the status.
func TestPasswordLoginFailuresAreIndistinguishable(t *testing.T) {
	s, _ := loginServer(t)
	if err := s.Accounts.SetStatus("alice", account.StatusDisabled); err != nil {
		t.Fatalf("disable alice: %v", err)
	}

	cases := []struct {
		name string
		body string
	}{
		{"unknown user", `{"username":"nobody","password":"` + testPassword + `"}`},
		{"wrong password", `{"username":"root","password":"not-the-password"}`},
		{"disabled account", `{"username":"alice","password":"` + testPassword + `"}`},
		{"empty password", `{"username":"root","password":""}`},
		{"malformed username", `{"username":"!!","password":"` + testPassword + `"}`},
	}
	var reference string
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := postLogin(t, s, tc.body)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", rec.Code)
			}
			if len(rec.Result().Cookies()) != 0 {
				t.Error("a failed login set a cookie")
			}
			got := rec.Body.String()
			if reference == "" {
				reference = got
				return
			}
			if got != reference {
				t.Errorf("body = %s\nwant identical to every other failure: %s", got, reference)
			}
		})
	}
}

// TestUsernameIsCaseInsensitiveAtTheEndpoint pins a decision from T6 so nobody
// "fixes" it later: usernames are stored and compared lower-cased, so a person
// typing Root or ROOT is the same account. Without this, someone would eventually
// add a case-sensitive comparison to "be strict", and half the directory would stop
// being able to log in.
func TestUsernameIsCaseInsensitiveAtTheEndpoint(t *testing.T) {
	s, _ := loginServer(t)
	for _, spelling := range []string{"root", "Root", "ROOT", "rOoT", " root "} {
		rec := postLogin(t, s, `{"username":"`+spelling+`","password":"`+testPassword+`"}`)
		if rec.Code != http.StatusOK {
			t.Errorf("login as %q = %d, want 200 (the username is canonicalised)", spelling, rec.Code)
		}
	}
}

// TestSessionCarriesTheAccount checks the payload, not just the response.
func TestSessionCarriesTheAccount(t *testing.T) {
	s, accounts := loginServer(t)
	rec := postLogin(t, s, `{"username":"root","password":"`+testPassword+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("login = %d", rec.Code)
	}
	cookie := sessionCookie(t, rec)

	adminAuth := auth.NewAdminAuth(adminToken)
	p, err := adminAuth.Sessions.Parse(cookie.Value, time.Now())
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	user, err := accounts.GetByID(p.UserID)
	if err != nil {
		t.Fatalf("the session names an account that does not exist: %v", err)
	}
	if user.Username != "root" {
		t.Errorf("the session resolves to %q, want root", user.Username)
	}
	if p.Role != string(user.Role) {
		t.Errorf("role = %q, want %q", p.Role, user.Role)
	}
	if p.Token {
		t.Error("an account session reported Token")
	}
}

// TestDisabledAccountLosesItsSessionImmediately is FR-14.10. Without this check a
// disable would only take effect at the next login, up to twelve hours later.
func TestDisabledAccountLosesItsSessionImmediately(t *testing.T) {
	s, accounts := loginServer(t)
	rec := postLogin(t, s, `{"username":"alice","password":"`+testPassword+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("login = %d", rec.Code)
	}
	cookie := auth.SessionCookie + "=" + sessionCookie(t, rec).Value

	// A second admin, so disabling alice does not hit the last-admin guard.
	if _, err := accounts.Create(account.CreateOptions{
		Username: "root2", Password: testPassword, Role: account.RoleAdmin,
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if got := do(t, s, http.MethodGet, "/admin/api/models", "", map[string]string{"Cookie": cookie}); got.Code != http.StatusOK {
		t.Fatalf("the session does not work while the account is enabled: %d", got.Code)
	}

	if err := accounts.SetStatus("alice", account.StatusDisabled); err != nil {
		t.Fatalf("disable: %v", err)
	}
	got := do(t, s, http.MethodGet, "/admin/api/models", "", map[string]string{"Cookie": cookie})
	if got.Code != http.StatusUnauthorized {
		t.Errorf("after disabling, the session still works: HTTP %d (body %s)", got.Code, got.Body.String())
	}
	// And re-enabling restores it, which shows the check reads live state.
	if err := accounts.SetStatus("alice", account.StatusActive); err != nil {
		t.Fatalf("re-enable: %v", err)
	}
	if got := do(t, s, http.MethodGet, "/admin/api/models", "", map[string]string{"Cookie": cookie}); got.Code != http.StatusOK {
		t.Errorf("after re-enabling: HTTP %d, want 200", got.Code)
	}
}

// TestDeletedAccountLosesItsSession: deleting is a separate operation from
// disabling, and it must be just as final.
func TestDeletedAccountLosesItsSession(t *testing.T) {
	s, accounts := loginServer(t)
	rec := postLogin(t, s, `{"username":"alice","password":"`+testPassword+`"}`)
	cookie := auth.SessionCookie + "=" + sessionCookie(t, rec).Value

	if _, err := accounts.Create(account.CreateOptions{
		Username: "root2", Password: testPassword, Role: account.RoleAdmin,
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := accounts.Delete("alice"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if got := do(t, s, http.MethodGet, "/admin/api/models", "", map[string]string{"Cookie": cookie}); got.Code != http.StatusUnauthorized {
		t.Errorf("a deleted account's session still works: HTTP %d", got.Code)
	}
}

// TestTokenSessionIsNotSubjectToAccountState is the other half of FR-14.13: the
// emergency channel must keep working whatever the account directory says, or
// disabling every account would lock the operator out of the console.
func TestTokenSessionIsNotSubjectToAccountState(t *testing.T) {
	s, _ := loginServer(t)
	rec := postLogin(t, s, `{"token":"`+adminToken+`"}`)
	cookie := auth.SessionCookie + "=" + sessionCookie(t, rec).Value

	// Break the account directory as thoroughly as it can be broken.
	for _, name := range []string{"root", "alice"} {
		if err := s.Accounts.Delete(name); err != nil {
			t.Logf("delete %s: %v", name, err)
		}
	}
	if got := do(t, s, http.MethodGet, "/admin/api/models", "", map[string]string{"Cookie": cookie}); got.Code != http.StatusOK {
		t.Errorf("the token session stopped working when accounts changed: HTTP %d", got.Code)
	}
}

// TestPasswordLoginWithoutADirectoryIsRefused: a deployment that cannot see its
// accounts must not accept account logins on the word of the cookie alone.
func TestPasswordLoginWithoutADirectoryIsRefused(t *testing.T) {
	s, _ := loginServer(t)
	s.Accounts = nil

	rec := postLogin(t, s, `{"username":"root","password":"`+testPassword+`"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401 with no account directory", rec.Code)
	}
	if code := errorCode(t, rec); code != "invalid_credentials" {
		t.Errorf("code = %q, want invalid_credentials", code)
	}
	// The token channel is unaffected.
	if rec := postLogin(t, s, `{"token":"`+adminToken+`"}`); rec.Code != http.StatusOK {
		t.Errorf("the token channel = %d with no account directory, want 200", rec.Code)
	}
}

// TestBearerTokenStillLogsIn: the pre-existing header form must keep working.
func TestBearerTokenStillLogsIn(t *testing.T) {
	s, _ := loginServer(t)
	resp := do(t, s, http.MethodPost, "/admin/api/login", "",
		map[string]string{"Authorization": "Bearer " + adminToken, auth.CSRFHeader: "1"})
	if resp.Code != http.StatusOK {
		t.Errorf("bearer login = %d (body %s)", resp.Code, resp.Body.String())
	}
}

// TestLoginRecordsTheTime backs the "recent login" column T13 will show.
func TestLoginRecordsTheTime(t *testing.T) {
	s, accounts := loginServer(t)
	user, err := accounts.Get("alice")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if user.LastLoginAt != nil {
		t.Fatalf("last_login_at was already set before a login: %v", user.LastLoginAt)
	}
	if rec := postLogin(t, s, `{"username":"alice","password":"`+testPassword+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("login = %d", rec.Code)
	}
	user, err = accounts.Get("alice")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if user.LastLoginAt == nil {
		t.Error("a successful login did not record the time")
	}
}

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return body.Error.Code
}
