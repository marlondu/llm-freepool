package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"llm-api-gateway/internal/account"
	"llm-api-gateway/internal/auth"
	"llm-api-gateway/internal/pool"
	"llm-api-gateway/internal/probe"
	"llm-api-gateway/internal/routes"
)

// ownedServer builds a gateway with two accounts, one key per account, and one
// system key — the three ownership states that have to be told apart.
func ownedServer(t *testing.T) (*Server, map[string]string) {
	t.Helper()
	accounts := account.New("")
	for _, spec := range []struct {
		name string
		role account.Role
	}{{"root", account.RoleAdmin}, {"dana", account.RoleUser}} {
		if _, err := accounts.Create(account.CreateOptions{
			Username: spec.name, Password: testPassword, Role: spec.role,
		}); err != nil {
			t.Fatalf("create %s: %v", spec.name, err)
		}
	}

	keys := auth.NewStore(t.TempDir() + "/keys.json")
	if err := keys.Load(); err != nil {
		t.Fatalf("keys load: %v", err)
	}
	// One key per account, plus a system key. Their ids are returned so the tests
	// can ask for each one by name instead of hard-coding ids.
	ids := map[string]string{}
	for name, owner := range map[string]string{"dana": "", "root": "", "system": ""} {
		owner := owner
		switch name {
		case "dana":
			u, _ := accounts.Get("dana")
			owner = u.ID
		case "root":
			u, _ := accounts.Get("root")
			owner = u.ID
		}
		_, view, err := keys.Create(auth.CreateOptions{Label: name, OwnerID: owner})
		if err != nil {
			t.Fatalf("create key %s: %v", name, err)
		}
		ids[name] = view.ID
	}

	trace, err := routes.OpenTrace(routes.TraceOptions{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("open trace: %v", err)
	}
	t.Cleanup(func() { _ = trace.Close() })
	ring := routes.New(50)
	ring.AttachTrace(trace)

	s := &Server{
		Accounts: accounts, Keys: keys, RouteLog: ring,
		Throttle: account.NewThrottle(account.ThrottlePolicy{}),
		Pool:     pool.New(), Budget: probe.NewBudget(), Started: time.Now(),
	}

	// One request per key, so the trace has an owner-attributable entry for each.
	base := time.Now().Add(-10 * time.Minute)
	for i, name := range []string{"dana", "root", "system"} {
		ring.Record(routes.Decision{
			ID: fmt.Sprintf("req_%s", name), At: base.Add(time.Duration(i) * time.Minute),
			Protocol: "openai", RequestedModel: "auto", Chosen: "vendor/model:free",
			Source: "openrouter", KeyID: ids[name], Status: 200, LatencyMS: 100,
		})
	}
	return s, ids
}

func keyIDs(t *testing.T, s *Server, cookie string) []string {
	t.Helper()
	rec := call(t, s, http.MethodGet, "/admin/api/keys", cookie, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list keys = %d (body %s)", rec.Code, rec.Body.String())
	}
	var out struct {
		Keys []struct {
			ID      string `json:"id"`
			Label   string `json:"label"`
			OwnerID string `json:"owner_id"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode keys: %v", err)
	}
	ids := make([]string, 0, len(out.Keys))
	for _, k := range out.Keys {
		ids = append(ids, k.ID+":"+k.Label+":"+k.OwnerID)
	}
	return ids
}

// TestUserSeesOnlyItsOwnKeys is the acceptance criterion of FR-14.7.
func TestUserSeesOnlyItsOwnKeys(t *testing.T) {
	s, ids := ownedServer(t)
	dana := sessionFor(t, s, "dana", testPassword)

	got := keyIDs(t, s, dana)
	if len(got) != 1 {
		t.Fatalf("a user account listed %d keys, want only its own: %v", len(got), got)
	}
	if want := ids["dana"] + ":dana:" + ownerOf(t, s, "dana"); !contains(got, want) {
		t.Errorf("listed %v, want it to contain %s", got, want)
	}
}

func ownerOf(t *testing.T, s *Server, username string) string {
	t.Helper()
	u, err := s.Accounts.Get(username)
	if err != nil {
		t.Fatalf("get %s: %v", username, err)
	}
	return u.ID
}

func contains(hay []string, needle string) bool {
	for _, h := range hay {
		if h == needle {
			return true
		}
	}
	return false
}

// TestUserCannotReachAnotherAccountsKeys is the other half, and the one that would
// catch a real leak: every write path on somebody else's key has to fail.
func TestUserCannotReachAnotherAccountsKeys(t *testing.T) {
	s, ids := ownedServer(t)
	dana := sessionFor(t, s, "dana", testPassword)

	for _, victim := range []struct{ what, id string }{
		{"another account's key", ids["root"]},
		{"a system key", ids["system"]},
	} {
		t.Run(victim.what, func(t *testing.T) {
			for _, tc := range []struct {
				method, path, body string
			}{
				{http.MethodPatch, "/admin/api/keys/" + victim.id, `{"label":"hijacked"}`},
				{http.MethodDelete, "/admin/api/keys/" + victim.id, ""},
				{http.MethodPost, "/admin/api/keys/delete", `{"id":"` + victim.id + `"}`},
			} {
				rec := call(t, s, tc.method, tc.path, dana, tc.body)
				// 404, not 403: whether the key exists is itself information the
				// matrix denies, and a 403 would confirm it.
				if rec.Code != http.StatusNotFound {
					t.Errorf("%s %s = %d (body %s), want 404", tc.method, tc.path,
						rec.Code, rec.Body.String())
				}
			}
			// And the key must be untouched.
			if v, ok := s.Keys.Get(victim.id); !ok || v.Label == "hijacked" {
				t.Errorf("the key was modified: %+v", v)
			}
		})
	}
}

// TestUserManagesItsOwnKeys is the other direction, and the reason the routes were
// not simply left admin-only: an ordinary account must be able to run its own
// credentials.
func TestUserManagesItsOwnKeys(t *testing.T) {
	s, ids := ownedServer(t)
	dana := sessionFor(t, s, "dana", testPassword)

	rec := call(t, s, http.MethodPatch, "/admin/api/keys/"+ids["dana"], dana, `{"label":"renamed"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch own key = %d (body %s)", rec.Code, rec.Body.String())
	}
	if v, _ := s.Keys.Get(ids["dana"]); v.Label != "renamed" {
		t.Errorf("label = %q, want the edit to have landed", v.Label)
	}

	rec = call(t, s, http.MethodDelete, "/admin/api/keys/"+ids["dana"], dana, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke own key = %d (body %s)", rec.Code, rec.Body.String())
	}
	if v, _ := s.Keys.Get(ids["dana"]); v.Enabled {
		t.Error("the key is still enabled after revoke")
	}
}

// TestCreatedKeyIsOwnedByItsCreator pins where ownership comes from, including the
// token case: a session with no account identity leaves the key system-level, which
// is the same rule the CLI follows.
func TestCreatedKeyIsOwnedByItsCreator(t *testing.T) {
	s, _ := ownedServer(t)
	dana := sessionFor(t, s, "dana", testPassword)

	rec := call(t, s, http.MethodPost, "/admin/api/keys", dana, `{"label":"mine"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d (body %s)", rec.Code, rec.Body.String())
	}
	var out struct {
		Key struct {
			ID      string `json:"id"`
			OwnerID string `json:"owner_id"`
		} `json:"key"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if want := ownerOf(t, s, "dana"); out.Key.OwnerID != want {
		t.Errorf("owner_id = %q, want the creator's account id %q", out.Key.OwnerID, want)
	}

	// A token session has no account, so its key stays system-level — visible to
	// administrators, invisible to every ordinary account.
	rec = do(t, s, http.MethodPost, "/admin/api/keys", `{"label":"via-token"}`, authed(nil))
	if rec.Code != http.StatusCreated {
		t.Fatalf("token create = %d (body %s)", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Key.OwnerID != "" {
		t.Errorf("owner_id = %q, want empty for a token session", out.Key.OwnerID)
	}
}

// TestExistingKeysBecomeSystemLevel is the migration requirement: a keys.json
// written before accounts existed must come back with every key unowned, and
// specifically not owned by the bootstrap administrator.
//
// The second half is the one that matters. "Empty means nobody" is a safe default;
// "empty means root" would have handed one account every credential in the
// deployment without anyone deciding to.
func TestExistingKeysBecomeSystemLevel(t *testing.T) {
	dir := t.TempDir()
	// A file in the pre-account shape: no owner_id field anywhere.
	legacy := `{"schema_version":1,"keys":[` +
		`{"id":"key_old1","label":"legacy-a","prefix":"gw-abc123","hash":"` + legacyHash + `","enabled":true,"created_at":"2026-01-01T00:00:00Z"},` +
		`{"id":"key_old2","label":"legacy-b","prefix":"gw-def456","hash":"` + legacyHash + `","enabled":true,"created_at":"2026-01-02T00:00:00Z"}` +
		`]}`
	path := dir + "/keys.json"
	if err := writeFile(path, legacy); err != nil {
		t.Fatalf("write legacy file: %v", err)
	}

	keys := auth.NewStore(path)
	if err := keys.Load(); err != nil {
		t.Fatalf("load legacy keys: %v", err)
	}
	if got := keys.Len(); got != 2 {
		t.Fatalf("loaded %d keys, want 2", got)
	}
	for _, id := range []string{"key_old1", "key_old2"} {
		owner, ok := keys.OwnerOf(id)
		if !ok {
			t.Errorf("key %s vanished", id)
			continue
		}
		if owner != "" {
			t.Errorf("key %s has owner %q, want the system level (empty)", id, owner)
		}
	}
	// The acceptance criterion, stated directly: the bootstrap administrator owns
	// none of the pre-existing keys.
	if owned := keys.ListByOwner("usr_root"); len(owned) != 0 {
		t.Errorf("root owns %d migrated keys, want 0", len(owned))
	}
	// And they stay visible to an administrator, because "unowned" must not mean
	// "unmanageable".
	if got := keys.List(); len(got) != 2 {
		t.Errorf("List returned %d keys, want all 2", len(got))
	}
}

const legacyHash = "0000000000000000000000000000000000000000000000000000000000000000"

func writeFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o600)
}

// TestUserSeesOnlyItsOwnRequests covers the other half of the matrix row: 查看自己
// 密钥的请求记录.
func TestUserSeesOnlyItsOwnRequests(t *testing.T) {
	s, ids := ownedServer(t)
	dana := sessionFor(t, s, "dana", testPassword)

	rec := call(t, s, http.MethodGet, "/admin/api/requests", dana, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list requests = %d (body %s)", rec.Code, rec.Body.String())
	}
	var out struct {
		Requests []struct {
			ID    string `json:"request_id"`
			KeyID string `json:"key_id"`
		} `json:"requests"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v (body %s)", err, rec.Body.String())
	}
	if len(out.Requests) != 1 {
		t.Fatalf("a user account saw %d requests, want only its own: %+v",
			len(out.Requests), out.Requests)
	}
	if out.Requests[0].KeyID != ids["dana"] {
		t.Errorf("saw a request made with key %q, want its own %q",
			out.Requests[0].KeyID, ids["dana"])
	}
}

// TestUserCannotReadAnotherAccountsRequest pins the id path, which is the one that
// could have been missed: a request id is handed to clients in a response header,
// so it is the easiest id in the system to obtain.
func TestUserCannotReadAnotherAccountsRequest(t *testing.T) {
	s, _ := ownedServer(t)
	dana := sessionFor(t, s, "dana", testPassword)

	for _, id := range []string{"req_root", "req_system"} {
		rec := call(t, s, http.MethodGet, "/admin/api/requests/"+id, dana, "")
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET request %s = %d, want 404 (body %s)", id, rec.Code, rec.Body.String())
		}
	}
	// Its own is still reachable — otherwise the restriction would just be a denial
	// of service dressed up as a permission.
	if rec := call(t, s, http.MethodGet, "/admin/api/requests/req_dana", dana, ""); rec.Code != http.StatusOK {
		t.Errorf("GET own request = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
}

// TestUserAskingForAnotherKeyGetsNothing: the ?key= parameter must not become a way
// around the ownership filter.
func TestUserAskingForAnotherKeyGetsNothing(t *testing.T) {
	s, ids := ownedServer(t)
	dana := sessionFor(t, s, "dana", testPassword)

	rec := call(t, s, http.MethodGet, "/admin/api/requests?key="+ids["root"], dana, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d (body %s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"requests":[]`) {
		t.Errorf("asking for another account's key returned something: %s", rec.Body.String())
	}
	// Its own key still works, so the parameter is honoured rather than dropped.
	rec = call(t, s, http.MethodGet, "/admin/api/requests?key="+ids["dana"], dana, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "req_dana") {
		t.Errorf("asking for its own key returned %d: %s", rec.Code, rec.Body.String())
	}
}

// TestAccountWithNoKeysSeesNoRequests is the trap the nil-vs-empty distinction in
// TraceFilter exists for. An account that has just been created owns nothing, and
// the worst possible answer it could get is the whole deployment's traffic.
func TestAccountWithNoKeysSeesNoRequests(t *testing.T) {
	s, _ := ownedServer(t)
	if _, err := s.Accounts.Create(account.CreateOptions{
		Username: "newbie", Password: testPassword, Role: account.RoleUser,
	}); err != nil {
		t.Fatalf("create newbie: %v", err)
	}
	cookie := sessionFor(t, s, "newbie", testPassword)

	rec := call(t, s, http.MethodGet, "/admin/api/requests", cookie, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d (body %s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"requests":[]`) {
		t.Errorf("an account with no keys was shown requests: %s", rec.Body.String())
	}
	// The key list is empty too, and the status count does not leak the total.
	if got := keyIDs(t, s, cookie); len(got) != 0 {
		t.Errorf("an account with no keys listed %v", got)
	}
	rec = call(t, s, http.MethodGet, "/admin/api/status", cookie, "")
	if !strings.Contains(rec.Body.String(), `"api_keys":0`) {
		t.Errorf("status leaked the deployment's key count: %s", rec.Body.String())
	}
}

// TestAdminStillSeesEverything is the regression guard on the other side: the
// ownership filter must not have quietly narrowed the administrator too.
func TestAdminStillSeesEverything(t *testing.T) {
	s, _ := ownedServer(t)
	admin := sessionFor(t, s, "root", testPassword)

	if got := keyIDs(t, s, admin); len(got) != 3 {
		t.Errorf("an administrator listed %d keys, want all 3: %v", len(got), got)
	}
	rec := call(t, s, http.MethodGet, "/admin/api/requests", admin, "")
	for _, want := range []string{"req_dana", "req_root", "req_system"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("an administrator cannot see %s: %s", want, rec.Body.String())
		}
	}
	// And can still manage a key that belongs to nobody.
	ids := map[string]string{}
	for _, v := range s.Keys.List() {
		ids[v.Label] = v.ID
	}
	rec = call(t, s, http.MethodPatch, "/admin/api/keys/"+ids["system"], admin, `{"label":"adopted"}`)
	if rec.Code != http.StatusOK {
		t.Errorf("admin could not patch a system key: %d (body %s)", rec.Code, rec.Body.String())
	}
}
