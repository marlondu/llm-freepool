package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"llm-api-gateway/internal/auth"
	"llm-api-gateway/internal/config"
	"llm-api-gateway/internal/eventlog"
	"llm-api-gateway/internal/pool"
	"llm-api-gateway/internal/probe"
)

// recorder is an in-memory EventStore. The admin server depends on the
// interface, not on the file log, which is what lets these tests assert on audit
// records without touching a disk — and it is the concrete payoff of putting the
// seam in internal/state.
type recorder struct {
	mu     sync.Mutex
	events []eventlog.Event
	// appendErr makes the store fail, so the "auditing never breaks the
	// operation" guarantee can be tested rather than assumed.
	appendErr error
	closed    bool
}

func (r *recorder) Append(e eventlog.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.appendErr != nil {
		return r.appendErr
	}
	if e.At.IsZero() {
		e.At = time.Now()
	}
	r.events = append(r.events, e)
	return nil
}

func (r *recorder) Query(f eventlog.Filter) (eventlog.QueryResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]eventlog.Event, 0, len(r.events))
	for i := len(r.events) - 1; i >= 0; i-- {
		e := r.events[i]
		if f.Actor != "" && e.Actor != f.Actor {
			continue
		}
		if f.Contains != "" && !strings.Contains(e.Route, f.Contains) {
			continue
		}
		if !f.From.IsZero() && e.At.Before(f.From) {
			continue
		}
		if !f.To.IsZero() && !e.At.Before(f.To) {
			continue
		}
		out = append(out, e)
		if f.Limit > 0 && len(out) >= f.Limit {
			break
		}
	}
	return eventlog.QueryResult{Events: out, FilesRead: 1}, nil
}

func (r *recorder) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	return nil
}

func (r *recorder) all() []eventlog.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]eventlog.Event(nil), r.events...)
}

// auditServer builds an admin server wired to an in-memory audit sink, with a
// real config so the write handlers have something to work on.
func auditServer(t *testing.T) (*Server, *recorder) {
	t.Helper()
	rec := &recorder{}
	keys := auth.NewStore(t.TempDir() + "/keys.json")
	if err := keys.Load(); err != nil {
		t.Fatalf("keys load: %v", err)
	}
	s := &Server{
		GetConfig: func() config.Config { return config.Default() },
		Pool:      pool.New(),
		Keys:      keys,
		Budget:    probe.NewBudget(),
		Events:    rec,
		Started:   time.Now(),
	}
	return s, rec
}

const adminToken = "test-admin-token"

func do(t *testing.T, s *Server, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.Routes(auth.NewAdminAuth(adminToken)).ServeHTTP(rec, r)
	return rec
}

func authed(extra map[string]string) map[string]string {
	h := map[string]string{"Authorization": "Bearer " + adminToken, auth.CSRFHeader: "1"}
	for k, v := range extra {
		h[k] = v
	}
	return h
}

// TestWriteOperationsAreAudited is the core of FR-14.11: a management change
// leaves a record saying who did what, when, and what came back.
func TestWriteOperationsAreAudited(t *testing.T) {
	s, rec := auditServer(t)

	// Creating a client key needs only the key store, so this test is about
	// auditing rather than about a handler that happens to be wired up.
	resp := do(t, s, http.MethodPost, "/admin/api/keys",
		`{"label":"audited","allow":["*"],"rpm_limit":5,"daily_token_cap":100}`, authed(nil))
	if resp.Code != http.StatusOK && resp.Code != http.StatusCreated {
		t.Fatalf("key create returned %d (body %s)", resp.Code, resp.Body.String())
	}

	events := rec.all()
	if len(events) != 1 {
		t.Fatalf("got %d events, want exactly 1", len(events))
	}
	e := events[0]
	if e.Method != http.MethodPost {
		t.Errorf("method = %q, want POST", e.Method)
	}
	// The route is the pattern with the method stripped, so records for the same
	// operation group together no matter which id was targeted.
	if e.Route != "/admin/api/keys" {
		t.Errorf("route = %q, want /admin/api/keys", e.Route)
	}
	if e.Path != "/admin/api/keys" {
		t.Errorf("path = %q, want the concrete request path", e.Path)
	}
	if e.Status != resp.Code {
		t.Errorf("recorded status %d, client saw %d", e.Status, resp.Code)
	}
	if e.Actor != "token" {
		t.Errorf("actor = %q, want %q", e.Actor, "token")
	}
	if e.At.IsZero() {
		t.Error("event has no timestamp")
	}
}

// TestReadsAreNotAudited: the console polls every few seconds. Recording reads
// would bury the writes that matter under thousands of GETs.
func TestReadsAreNotAudited(t *testing.T) {
	s, rec := auditServer(t)

	for _, path := range []string{"/admin/api/status", "/admin/api/models", "/admin/api/keys", "/admin/api/events"} {
		resp := do(t, s, http.MethodGet, path, "", authed(nil))
		if resp.Code != http.StatusOK {
			t.Fatalf("GET %s = %d (body %s)", path, resp.Code, resp.Body.String())
		}
	}
	if got := len(rec.all()); got != 0 {
		t.Fatalf("got %d events for 4 reads, want 0", got)
	}
}

// TestDeniedWriteIsAudited is the other half, and the more valuable one: a
// rejected write is what a credential guess looks like. Recording only successes
// would make the log a changelog rather than an audit trail.
func TestDeniedWriteIsAudited(t *testing.T) {
	s, rec := auditServer(t)

	// No credentials at all.
	resp := do(t, s, http.MethodPost, "/admin/api/keys", `{"label":"x"}`, nil)
	if resp.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous write = %d, want 401", resp.Code)
	}
	// A wrong token.
	resp = do(t, s, http.MethodPost, "/admin/api/keys", `{"label":"x"}`,
		map[string]string{"Authorization": "Bearer wrong", auth.CSRFHeader: "1"})
	if resp.Code != http.StatusUnauthorized {
		t.Fatalf("bad-token write = %d, want 401", resp.Code)
	}

	events := rec.all()
	if len(events) != 2 {
		t.Fatalf("got %d events, want 2 (one per denied attempt)", len(events))
	}
	for i, e := range events {
		if e.Actor != "anonymous" {
			// A wrong token still arrives as a bearer credential, so it is
			// labelled "token" — which is exactly right: from the log's point of
			// view a guessed token looks like the real thing, and that is what
			// makes the pair of records worth having.
			if i == 0 {
				t.Errorf("actor = %q for an anonymous write, want %q", e.Actor, "anonymous")
			}
		}
		if e.Status != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", e.Status)
		}
		if e.Result != eventlog.ResultDenied {
			t.Errorf("result = %q, want %q; a denied write must never read as a success",
				e.Result, eventlog.ResultDenied)
		}
	}
}

// TestAuditNeverBlocksTheOperation is the availability half of the design: if the
// audit write fails, the operator's change still happened and must still be
// reported as done. Refusing it, or rolling it back, would punish the operator
// for a disk problem.
func TestAuditNeverBlocksTheOperation(t *testing.T) {
	s, rec := auditServer(t)
	rec.appendErr = errAuditUnavailable{}

	resp := do(t, s, http.MethodPost, "/admin/api/keys",
		`{"label":"despite-audit-failure","allow":["*"],"rpm_limit":5,"daily_token_cap":100}`, authed(nil))
	if resp.Code != http.StatusOK && resp.Code != http.StatusCreated {
		t.Fatalf("write returned %d while the audit sink was failing; the operation must not be refused", resp.Code)
	}
	// The change really did happen: a failed audit must not mean a lost write.
	if n := len(s.Keys.List()); n == 0 {
		t.Error("no key exists; the audit failure changed the outcome of the operation")
	}
}

type errAuditUnavailable struct{}

func (errAuditUnavailable) Error() string { return "audit: disk unavailable" }

// TestNilEventStoreDisablesAuditing: a server built without auditing still serves
// every write. This is what keeps the field optional in tests and in any future
// embedding that does not want an audit trail.
func TestNilEventStoreDisablesAuditing(t *testing.T) {
	s, _ := auditServer(t)
	s.Events = nil

	resp := do(t, s, http.MethodPost, "/admin/api/keys",
		`{"label":"unaudited","allow":["*"],"rpm_limit":5,"daily_token_cap":100}`, authed(nil))
	if resp.Code != http.StatusOK && resp.Code != http.StatusCreated {
		t.Fatalf("write returned %d with auditing disabled", resp.Code)
	}
	// And the read endpoint reports an empty trail rather than an error, so a
	// console cannot mistake "no auditing" for "broken".
	resp = do(t, s, http.MethodGet, "/admin/api/events", "", authed(nil))
	if resp.Code != http.StatusOK {
		t.Fatalf("GET events = %d, want 200", resp.Code)
	}
	if !strings.Contains(resp.Body.String(), `"events":[]`) {
		t.Errorf("body = %s, want an empty events array", resp.Body.String())
	}
}

// TestNoSecretReachesTheAuditLog is the guarantee that makes the log safe to keep
// and to read: creating a client key returns the secret exactly once, and that
// value must not be recoverable from the audit trail.
//
// This is checked against a real key creation rather than a synthetic event,
// because the risk is precisely that some handler's response or request happens
// to get captured.
func TestNoSecretReachesTheAuditLog(t *testing.T) {
	s, rec := auditServer(t)

	resp := do(t, s, http.MethodPost, "/admin/api/keys",
		`{"label":"audit-probe","allow":["*"],"rpm_limit":10,"daily_token_cap":1000}`, authed(nil))
	if resp.Code != http.StatusOK && resp.Code != http.StatusCreated {
		t.Fatalf("key create = %d (body %s)", resp.Code, resp.Body.String())
	}
	var created struct {
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	if created.Secret == "" {
		t.Skip("key creation did not return a secret; nothing to assert about leakage")
	}

	// Now delete it too, so both a create and a destructive op are covered.
	do(t, s, http.MethodPost, "/admin/api/keys/delete", `{"id":"nope"}`, authed(nil))

	if len(rec.all()) < 2 {
		t.Fatalf("got %d events, want at least 2 (create + delete)", len(rec.all()))
	}
	for _, e := range rec.all() {
		blob, err := json.Marshal(e)
		if err != nil {
			t.Fatalf("marshal event: %v", err)
		}
		if strings.Contains(string(blob), created.Secret) {
			t.Fatalf("the audit log contains the key secret: %s", blob)
		}
		// The raw line the operator would grep is what matters, so check the
		// serialized form rather than only the struct.
		if strings.Contains(e.Path, created.Secret) || strings.Contains(e.Route, created.Secret) {
			t.Fatalf("event path/route leaks the secret: %+v", e)
		}
	}
}

// TestAuditRecordsClientIP checks the address an operator uses to tell a person
// from an attack, including the case that matters when a proxy is in front.
func TestAuditRecordsClientIP(t *testing.T) {
	s, rec := auditServer(t)

	do(t, s, http.MethodPost, "/admin/api/keys", `{"label":"ip-one","allow":["*"],"rpm_limit":5,"daily_token_cap":100}`, authed(nil))
	if len(rec.all()) != 1 {
		t.Fatalf("got %d events, want 1", len(rec.all()))
	}
	direct := rec.all()[0].IP
	if direct == "" {
		t.Error("no client address recorded for a direct request")
	}

	// A forged leading entry must not win: nginx appends the address it saw, so
	// the last entry is the trustworthy one. An audit log whose actor IP the
	// caller chooses is not an audit log.
	do(t, s, http.MethodPost, "/admin/api/keys", `{"label":"ip-two","allow":["*"],"rpm_limit":5,"daily_token_cap":100}`,
		authed(map[string]string{"X-Forwarded-For": "1.2.3.4, 203.0.113.9"}))
	forwarded := rec.all()[1].IP
	if forwarded != "203.0.113.9" {
		t.Errorf("ip = %q, want the last X-Forwarded-For entry 203.0.113.9", forwarded)
	}
}

// TestEventsEndpoint serves the trail to an operator.
func TestEventsEndpoint(t *testing.T) {
	s, rec := auditServer(t)

	do(t, s, http.MethodPost, "/admin/api/keys", `{"label":"one","allow":["*"],"rpm_limit":5,"daily_token_cap":100}`, authed(nil))
	do(t, s, http.MethodPost, "/admin/api/keys", `{"label":"x"}`, authed(nil))
	do(t, s, http.MethodPost, "/admin/api/sources/delete", `{"id":"nope"}`, authed(nil))

	resp := do(t, s, http.MethodGet, "/admin/api/events", "", authed(nil))
	if resp.Code != http.StatusOK {
		t.Fatalf("GET events = %d", resp.Code)
	}
	var out struct {
		Events []struct {
			Actor  string `json:"actor"`
			Method string `json:"method"`
			Route  string `json:"route"`
			Path   string `json:"path"`
			Status int    `json:"status"`
			Result string `json:"result"`
			IP     string `json:"ip"`
		} `json:"events"`
		Count     int `json:"count"`
		FilesRead int `json:"files_read"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Count != 3 || len(out.Events) != 3 {
		t.Fatalf("count = %d with %d events, want 3", out.Count, len(out.Events))
	}
	// Newest first, so the most recent change is the first row an operator reads.
	if out.Events[0].Route != "/admin/api/sources/delete" {
		t.Errorf("first event = %q, want the newest one", out.Events[0].Route)
	}
	for _, e := range out.Events {
		if e.Actor == "" || e.Method == "" || e.Route == "" || e.Result == "" {
			t.Errorf("event is missing audit fields: %+v", e)
		}
	}
	_ = rec
}

// TestEventsEndpointFiltersAndValidation covers the query surface.
func TestEventsEndpointFiltersAndValidation(t *testing.T) {
	s, _ := auditServer(t)
	do(t, s, http.MethodPost, "/admin/api/models/probe", `{}`, authed(nil))
	do(t, s, http.MethodPost, "/admin/api/keys", `{"label":"x"}`, authed(nil))
	do(t, s, http.MethodPost, "/admin/api/sources/delete", `{}`, authed(nil))

	count := func(query string) int {
		resp := do(t, s, http.MethodGet, "/admin/api/events"+query, "", authed(nil))
		if resp.Code != http.StatusOK {
			t.Fatalf("GET events%s = %d", query, resp.Code)
		}
		var out struct {
			Count int `json:"count"`
		}
		if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return out.Count
	}

	if got := count("?route=keys"); got != 1 {
		t.Errorf("?route=keys returned %d events, want 1", got)
	}
	if got := count("?actor=token"); got != 3 {
		t.Errorf("?actor=token returned %d events, want 3", got)
	}
	if got := count("?actor=anonymous"); got != 0 {
		t.Errorf("?actor=anonymous returned %d events, want 0", got)
	}
	if got := count("?limit=2"); got != 2 {
		t.Errorf("?limit=2 returned %d events, want 2", got)
	}
	if got := count("?since=24h"); got != 3 {
		t.Errorf("?since=24h returned %d events, want 3", got)
	}
	// A window in the past sees nothing.
	if got := count("?since=2000-01-01T00:00:00Z&until=2000-01-02T00:00:00Z"); got != 0 {
		t.Errorf("a past window returned %d events, want 0", got)
	}

	// Bad input is rejected rather than silently ignored, so a console bug shows
	// up as an error instead of as an unexpectedly short audit trail.
	for _, bad := range []string{"?since=not-a-time", "?until=yesterday", "?limit=-1", "?limit=abc"} {
		resp := do(t, s, http.MethodGet, "/admin/api/events"+bad, "", authed(nil))
		if resp.Code != http.StatusBadRequest {
			t.Errorf("GET events%s = %d, want 400", bad, resp.Code)
		}
	}
}

// TestReadingEventsDoesNotCreateEvents: an audit trail that grows every time it
// is read is a feedback loop, and it would also mean reading it is a write
// operation, which it is not.
func TestReadingEventsDoesNotCreateEvents(t *testing.T) {
	s, rec := auditServer(t)
	do(t, s, http.MethodPost, "/admin/api/keys", `{"label":"loop","allow":["*"],"rpm_limit":5,"daily_token_cap":100}`, authed(nil))
	before := len(rec.all())

	for i := 0; i < 3; i++ {
		do(t, s, http.MethodGet, "/admin/api/events", "", authed(nil))
	}
	if got := len(rec.all()); got != before {
		t.Errorf("event count went from %d to %d by reading; reads must not be audited", before, got)
	}
}

// TestEventsEndpointRequiresAuth keeps the trail as protected as the operations
// it describes. An audit log that anonymous callers can read tells an attacker
// exactly which operations exist and how they are spelled.
func TestEventsEndpointRequiresAuth(t *testing.T) {
	s, _ := auditServer(t)
	for _, q := range []string{"", "?limit=10", "?route=keys"} {
		resp := do(t, s, http.MethodGet, "/admin/api/events"+q, "", nil)
		if resp.Code != http.StatusUnauthorized {
			t.Errorf("anonymous GET events%s = %d, want 401", q, resp.Code)
		}
	}
}
