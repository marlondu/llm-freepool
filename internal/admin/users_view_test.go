package admin

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"llm-api-gateway/internal/account"
	"llm-api-gateway/internal/auth"
)

// userPage reads the user list and returns the decoded rows plus the envelope.
type userPage struct {
	Users   []userSummary `json:"users"`
	Count   int           `json:"count"`
	Admins  int           `json:"admins"`
	Enabled int           `json:"enabled"`
}

func listUsers(t *testing.T, s *Server, cookie string) userPage {
	t.Helper()
	rec := call(t, s, http.MethodGet, "/admin/api/users", cookie, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET users = %d (body %s)", rec.Code, rec.Body.String())
	}
	var out userPage
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v (body %s)", err, rec.Body.String())
	}
	return out
}

func rowFor(t *testing.T, page userPage, username string) userSummary {
	t.Helper()
	for _, u := range page.Users {
		if u.Username == username {
			return u
		}
	}
	t.Fatalf("no row for %q in %+v", username, page.Users)
	return userSummary{}
}

// TestUserListCarriesEveryFieldFR148Wants walks the fields the requirement names,
// one by one, because "the list exists" is not the same as "the list answers the
// question the console is going to ask".
func TestUserListCarriesEveryFieldFR148Wants(t *testing.T) {
	s := userAdmin(t)
	cookie := adminCookie(t, s)
	if _, err := s.Accounts.Create(account.CreateOptions{
		Username: "dana", Password: testPassword, Role: account.RoleUser,
	}); err != nil {
		t.Fatalf("create dana: %v", err)
	}
	if err := s.Accounts.MarkLogin("dana"); err != nil {
		t.Fatalf("mark login: %v", err)
	}
	if err := s.Accounts.SetStatus("dana", account.StatusDisabled); err != nil {
		t.Fatalf("disable dana: %v", err)
	}

	page := listUsers(t, s, cookie)
	if page.Count != 2 || len(page.Users) != 2 {
		t.Fatalf("count = %d, rows = %d, want 2 and 2", page.Count, len(page.Users))
	}
	// The envelope's own tallies must agree with the rows, or the console header
	// will contradict the table under it.
	if page.Admins != 1 {
		t.Errorf("admins = %d, want 1", page.Admins)
	}
	if page.Enabled != 1 {
		t.Errorf("enabled = %d, want 1 (dana is disabled)", page.Enabled)
	}

	root := rowFor(t, page, "root")
	if root.Role != account.RoleAdmin || root.Status != account.StatusActive {
		t.Errorf("root = %+v, want an active administrator", root)
	}
	if root.CreatedAt.IsZero() {
		t.Error("created_at is missing")
	}
	if root.LastLoginAt == nil {
		t.Error("root has logged in, so last_login_at should be set")
	}

	dana := rowFor(t, page, "dana")
	if dana.Status != account.StatusDisabled {
		t.Errorf("dana status = %s, want disabled", dana.Status)
	}
	if dana.LastLoginAt == nil {
		t.Error("dana logged in, so last_login_at should be set")
	}
	if dana.MustChangePassword {
		t.Error("an account created with a known password should not be flagged for a change")
	}
	if dana.KeyCount != 0 || dana.EnabledKeys != 0 {
		t.Errorf("dana owns no keys, so counts are %d/%d, want 0/0",
			dana.KeyCount, dana.EnabledKeys)
	}
}

// TestKeyCountAndUsageAreDerived pins the numbers that come from the key store.
func TestKeyCountAndUsageAreDerived(t *testing.T) {
	s := userAdmin(t)
	cookie := adminCookie(t, s)
	if _, err := s.Accounts.Create(account.CreateOptions{
		Username: "dana", Password: testPassword, Role: account.RoleUser,
	}); err != nil {
		t.Fatalf("create dana: %v", err)
	}
	danaID := userIDOf(t, s, "dana")

	// Three keys, one of them revoked, with traffic on two of them.
	// Create returns the secret first and the view second; the id is in the view.
	_, laptop, err := s.Keys.Create(auth.CreateOptions{Label: "laptop", OwnerID: danaID})
	if err != nil {
		t.Fatalf("create laptop: %v", err)
	}
	_, dead, err := s.Keys.Create(auth.CreateOptions{Label: "retired", OwnerID: danaID})
	if err != nil {
		t.Fatalf("create retired: %v", err)
	}
	if err := s.Keys.Revoke(dead.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	s.Keys.Charge(laptop.ID, 100, false, time.Now())
	s.Keys.Charge(laptop.ID, 250, true, time.Now())
	s.Keys.Charge(dead.ID, 7, false, time.Now())

	// A system key and another account's key, neither of which may be counted.
	if _, _, err := s.Keys.Create(auth.CreateOptions{Label: "public"}); err != nil {
		t.Fatalf("create system key: %v", err)
	}
	if _, err := s.Accounts.Create(account.CreateOptions{
		Username: "kai", Password: testPassword, Role: account.RoleUser,
	}); err != nil {
		t.Fatalf("create kai: %v", err)
	}
	if _, _, err := s.Keys.Create(auth.CreateOptions{
		Label: "kai-laptop", OwnerID: userIDOf(t, s, "kai"),
	}); err != nil {
		t.Fatalf("create kai key: %v", err)
	}

	dana := rowFor(t, listUsers(t, s, cookie), "dana")
	if dana.KeyCount != 2 {
		t.Errorf("key_count = %d, want 2 (only dana's own)", dana.KeyCount)
	}
	if dana.EnabledKeys != 1 || dana.DisabledKeys != 1 {
		t.Errorf("enabled/disabled = %d/%d, want 1/1 — a revoked key still counts as owned",
			dana.EnabledKeys, dana.DisabledKeys)
	}
	if dana.UsageToday.Requests != 3 || dana.UsageToday.Tokens != 357 {
		t.Errorf("usage_today = %+v, want 3 requests / 357 tokens summed over both keys",
			dana.UsageToday)
	}
	if !dana.UsageToday.Estimated {
		t.Error("usage_today.estimated should be true: one of the charges was an estimate")
	}
	if dana.UsageToday.Day == "" {
		t.Error("usage_today.day must be reported; the counters reset at midnight UTC " +
			"and a number without its day reads as cumulative")
	}
}

// TestUsageDayIsReportedOnlyWhenThereIsTraffic: an account with keys but no traffic
// has no day, and inventing one would be a claim that it used nothing *on* a
// particular day rather than that it has not been used since the counters existed.
func TestUsageDayIsReportedOnlyWhenThereIsTraffic(t *testing.T) {
	s := userAdmin(t)
	cookie := adminCookie(t, s)
	if _, err := s.Accounts.Create(account.CreateOptions{
		Username: "dana", Password: testPassword, Role: account.RoleUser,
	}); err != nil {
		t.Fatalf("create dana: %v", err)
	}
	if _, _, err := s.Keys.Create(auth.CreateOptions{
		Label: "unused", OwnerID: userIDOf(t, s, "dana"),
	}); err != nil {
		t.Fatalf("create key: %v", err)
	}
	dana := rowFor(t, listUsers(t, s, cookie), "dana")
	if dana.KeyCount != 1 {
		t.Fatalf("key_count = %d, want 1", dana.KeyCount)
	}
	if dana.UsageToday.Day != "" {
		t.Errorf("usage_today.day = %q, want empty for an unused key", dana.UsageToday.Day)
	}
}

// TestUserDetailIncludesOnlyThatAccountsKeys is the answer to "which credential did
// this person create", which is the question the delete refusal points operators at.
func TestUserDetailIncludesOnlyThatAccountsKeys(t *testing.T) {
	s := userAdmin(t)
	cookie := adminCookie(t, s)
	if _, err := s.Accounts.Create(account.CreateOptions{
		Username: "dana", Password: testPassword, Role: account.RoleUser,
	}); err != nil {
		t.Fatalf("create dana: %v", err)
	}
	if _, _, err := s.Keys.Create(auth.CreateOptions{
		Label: "dana-laptop", OwnerID: userIDOf(t, s, "dana"),
	}); err != nil {
		t.Fatalf("create dana key: %v", err)
	}
	if _, _, err := s.Keys.Create(auth.CreateOptions{Label: "public"}); err != nil {
		t.Fatalf("create system key: %v", err)
	}
	if _, err := s.Accounts.Create(account.CreateOptions{
		Username: "kai", Password: testPassword, Role: account.RoleUser,
	}); err != nil {
		t.Fatalf("create kai: %v", err)
	}
	if _, _, err := s.Keys.Create(auth.CreateOptions{
		Label: "kai-laptop", OwnerID: userIDOf(t, s, "kai"),
	}); err != nil {
		t.Fatalf("create kai key: %v", err)
	}

	rec := call(t, s, http.MethodGet, "/admin/api/users/"+userIDOf(t, s, "dana"), cookie, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET user = %d (body %s)", rec.Code, rec.Body.String())
	}
	var out struct {
		User userDetail `json:"user"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v (body %s)", err, rec.Body.String())
	}
	if len(out.User.Keys) != 1 || out.User.Keys[0].Label != "dana-laptop" {
		t.Errorf("keys = %+v, want only dana-laptop", out.User.Keys)
	}
	// The summary is repeated in the detail, so the console's detail card and its
	// list row cannot disagree.
	if out.User.Username != "dana" || out.User.KeyCount != 1 {
		t.Errorf("detail summary = %+v, want dana with one key", out.User.Username)
	}
	// No hash, ever.
	if strings.Contains(rec.Body.String(), `"hash"`) {
		t.Error("the detail response carries a key hash")
	}
}

// TestSystemKeysHaveNoOwnerPage: an unowned key must not appear under anybody.
func TestSystemKeysHaveNoOwnerPage(t *testing.T) {
	s := userAdmin(t)
	cookie := adminCookie(t, s)
	if _, _, err := s.Keys.Create(auth.CreateOptions{Label: "public"}); err != nil {
		t.Fatalf("create system key: %v", err)
	}
	for _, u := range listUsers(t, s, cookie).Users {
		if u.KeyCount != 0 {
			t.Errorf("%s is credited with %d keys; a system key belongs to nobody",
				u.Username, u.KeyCount)
		}
	}
}

// TestUserRoleCannotListAccounts: reading the directory is administrators-only, and
// a `user` account must not learn who else exists — a roster is a small thing to
// leak and a useful thing to leak.
func TestUserRoleCannotListAccounts(t *testing.T) {
	s := userAdmin(t)
	if _, err := s.Accounts.Create(account.CreateOptions{
		Username: "dana", Password: testPassword, Role: account.RoleUser,
	}); err != nil {
		t.Fatalf("create dana: %v", err)
	}
	dana := sessionFor(t, s, "dana", testPassword)
	for _, path := range []string{"/admin/api/users", "/admin/api/users/" + userIDOf(t, s, "root")} {
		rec := call(t, s, http.MethodGet, path, dana, "")
		if rec.Code != http.StatusForbidden {
			t.Errorf("GET %s = %d, want 403 (body %s)", path, rec.Code, rec.Body.String())
		}
	}
}

// TestCreateAndUpdateResponsesMatchTheList is the drift guard: the create and update
// handlers return the same type as the list, so a console that renders a row from
// one and re-reads from the other cannot show two different key counts.
func TestCreateAndUpdateResponsesMatchTheList(t *testing.T) {
	s := userAdmin(t)
	cookie := adminCookie(t, s)

	rec := call(t, s, http.MethodPost, "/admin/api/users", cookie,
		`{"username":"dana","password":"a-long-enough-password","role":"user"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d (body %s)", rec.Code, rec.Body.String())
	}
	var created struct {
		User userSummary `json:"user"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	fromList := rowFor(t, listUsers(t, s, cookie), "dana")
	assertSameRow(t, "create", created.User, fromList)

	rec = call(t, s, http.MethodPatch, "/admin/api/users/"+created.User.ID, cookie,
		`{"role":"admin"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update = %d (body %s)", rec.Code, rec.Body.String())
	}
	var updated struct {
		User userSummary `json:"user"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode update: %v", err)
	}
	fromList = rowFor(t, listUsers(t, s, cookie), "dana")
	assertSameRow(t, "update", updated.User, fromList)
	// The envelope's admin count followed along.
	if page := listUsers(t, s, cookie); page.Admins != 2 {
		t.Errorf("admins = %d, want 2 after promoting dana", page.Admins)
	}
}

// TestUnknownUserDetailIs404: the detail route on an id that does not exist.
func TestUnknownUserDetailIs404(t *testing.T) {
	s := userAdmin(t)
	rec := call(t, s, http.MethodGet, "/admin/api/users/usr_nope", adminCookie(t, s), "")
	if rec.Code != http.StatusNotFound {
		t.Errorf("= %d, want 404 (body %s)", rec.Code, rec.Body.String())
	}
}

// TestListIsOrderedByUsername comes from the directory, so the console's rows do not
// jump around between polls.
func TestListIsOrderedByUsername(t *testing.T) {
	s := userAdmin(t)
	cookie := adminCookie(t, s)
	for _, name := range []string{"zoe", "adam", "mia"} {
		if _, err := s.Accounts.Create(account.CreateOptions{
			Username: name, Password: testPassword, Role: account.RoleUser,
		}); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
	}
	page := listUsers(t, s, cookie)
	for i := 1; i < len(page.Users); i++ {
		if page.Users[i-1].Username >= page.Users[i].Username {
			t.Fatalf("rows are not sorted by username: %q then %q",
				page.Users[i-1].Username, page.Users[i].Username)
		}
	}
}

// assertSameRow compares the fields a console would render. Whole-struct equality
// is not used because it would also compare time.Time's internal representation,
// which is not what this test is about and would make it fail for a reason nobody
// could act on.
func assertSameRow(t *testing.T, what string, fromResponse, fromList userSummary) {
	t.Helper()
	if fromResponse.Username != fromList.Username ||
		fromResponse.ID != fromList.ID ||
		fromResponse.Role != fromList.Role ||
		fromResponse.Status != fromList.Status ||
		fromResponse.MustChangePassword != fromList.MustChangePassword ||
		fromResponse.KeyCount != fromList.KeyCount ||
		fromResponse.EnabledKeys != fromList.EnabledKeys ||
		fromResponse.UsageToday != fromList.UsageToday {
		t.Errorf("%s response says %+v but the list says %+v", what, fromResponse, fromList)
	}
}
