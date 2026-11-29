package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"llm-api-gateway/internal/pool"
	"llm-api-gateway/internal/router"
)

// fetchModels performs GET /v1/models (with the given query) and decodes it.
func fetchModels(t *testing.T, public *httptest.Server, query string) modelList {
	t.Helper()
	resp, err := http.Get(public.URL + "/v1/models" + query)
	if err != nil {
		t.Fatalf("get %q: %v", query, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var list modelList
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return list
}

// policyEntries returns the advertised policies as a set keyed by name.
func policyEntries(t *testing.T, list modelList) map[string]modelListEntry {
	t.Helper()
	out := make(map[string]modelListEntry)
	for _, e := range list.Data {
		if e.OwnedBy == virtualModelOwner {
			out[e.ID] = e
		}
	}
	return out
}

// visionPolicy is a named policy that only accepts models able to read images.
func visionPolicy() router.Policy {
	return router.Policy{
		Name:          "vision",
		Description:   "models that accept images",
		Weights:       router.DefaultWeights(),
		RequireVision: true,
	}
}

// TestModelListAdvertisesPolicies is the feature: an agent client picks a model
// from GET /v1/models, so a policy name the gateway accepts but does not list is
// a name that client can never choose. The default policy is listed even though
// it lives outside the `policies` array in the configuration.
func TestModelListAdvertisesPolicies(t *testing.T) {
	srv, _ := newTestServer(t, testServerOptions{
		upstreamURL: "http://127.0.0.1:1",
		strict:      true,
		entries: []pool.Entry{
			entry("mock/ready:free", 2000, true, pool.StateAvailable),
		},
		policies: []router.Policy{
			{Name: router.DefaultPolicyName, Description: router.DefaultPolicyDescription, Weights: router.DefaultWeights()},
			visionPolicy(),
		},
	})
	public := httptest.NewServer(srv.Routes())
	defer public.Close()

	got := policyEntries(t, fetchModels(t, public, ""))
	for _, p := range srv.Router.Policies() {
		e, ok := got[p.Name]
		if !ok {
			t.Fatalf("%q is missing from /v1/models; an agent client cannot select it", p.Name)
		}
		if e.Object != "model" {
			t.Errorf("%q object = %q, want \"model\"", p.Name, e.Object)
		}
		if e.Description == "" {
			t.Errorf("%q has no description", p.Name)
		}
		if e.Created != 0 {
			t.Errorf("%q created = %d, want 0: a policy has no release date", p.Name, e.Created)
		}
	}
	if len(got) != len(srv.Router.Policies()) {
		t.Errorf("advertised policies = %v, want exactly %v", got, srv.Router.Policies())
	}
}

// TestModelListListsPoliciesInConfigOrder puts the default policy first, where a
// user sees it without scrolling, and keeps the configured order after it.
func TestModelListListsPoliciesFirst(t *testing.T) {
	srv, _ := newTestServer(t, testServerOptions{
		upstreamURL: "http://127.0.0.1:1",
		strict:      true,
		entries: []pool.Entry{
			entry("mock/ready:free", 2000, true, pool.StateAvailable),
		},
		policies: []router.Policy{
			{Name: router.DefaultPolicyName, Description: router.DefaultPolicyDescription, Weights: router.DefaultWeights()},
			visionPolicy(),
		},
	})
	public := httptest.NewServer(srv.Routes())
	defer public.Close()

	list := fetchModels(t, public, "")
	if len(list.Data) == 0 || list.Data[0].ID != router.DefaultPolicyName {
		t.Fatalf("first entry = %+v, want %q", list.Data, router.DefaultPolicyName)
	}
	if len(list.Data) < 2 || list.Data[1].ID != "vision" {
		t.Fatalf("second entry = %+v, want the named policy", list.Data)
	}
	// Every entry is a policy: the real catalog is not advertised (D22).
	for _, e := range list.Data {
		if e.OwnedBy != virtualModelOwner {
			t.Fatalf("entry = %+v, want owned_by=gateway only", e)
		}
		if e.Created != 0 {
			t.Errorf("%q created = %d, want 0: a policy has no release date", e.ID, e.Created)
		}
	}
}

// TestPoliciesAreListedForEveryScope keeps the advertised choices stable. A scope
// filter describes the pool, and the policies are not part of it, so ?scope=all
// must not change what a client can select (nor re-expose the catalog, D22).
func TestPoliciesAreListedForEveryScope(t *testing.T) {
	srv, _ := newTestServer(t, testServerOptions{
		upstreamURL: "http://127.0.0.1:1",
		strict:      true,
		entries: []pool.Entry{
			entry("mock/ready:free", 2000, true, pool.StateAvailable),
			entry("mock/pending:free", 3000, true, pool.StateCandidate),
		},
		policies: []router.Policy{visionPolicy()},
	})
	public := httptest.NewServer(srv.Routes())
	defer public.Close()

	for _, query := range []string{"", "?scope=all", "?scope=available", "?scope=free", "?scope=bogus"} {
		list := fetchModels(t, public, query)
		got := policyEntries(t, list)
		for _, name := range []string{router.DefaultPolicyName, "vision"} {
			if _, ok := got[name]; !ok {
				t.Errorf("query %q: %q missing from the list", query, name)
			}
		}
		if real := realModelIDs(list); len(real) != 0 {
			t.Errorf("query %q leaked catalog models = %v", query, real)
		}
	}
}

// TestPoliciesAreListedOnAnEmptyPool covers the fresh-install moment, which is
// when a client most needs a name to send: discovery has not run yet, so the
// pool is empty. The policy names are still valid requests, and hiding them
// would leave a client with nothing to select.
func TestPoliciesAreListedOnAnEmptyPool(t *testing.T) {
	srv, _ := newTestServer(t, testServerOptions{
		upstreamURL: "http://127.0.0.1:1",
		strict:      true,
		policies:    []router.Policy{visionPolicy()},
	})
	public := httptest.NewServer(srv.Routes())
	defer public.Close()

	list := fetchModels(t, public, "")
	if len(realModelIDs(list)) != 0 {
		t.Fatalf("expected an empty catalog, got %v", realModelIDs(list))
	}
	if got := len(policyEntries(t, list)); got != 2 {
		t.Fatalf("list = %+v, want the default policy and vision", list.Data)
	}
	if len(list.Data) != 2 {
		t.Fatalf("list = %+v, want exactly the two policies", list.Data)
	}
}

// TestAdvertisedPolicyIsRoutable closes the loop: every name the list advertises
// must be usable as a request model, or the feature would advertise something the
// gateway then refuses.
func TestAdvertisedPolicyIsRoutable(t *testing.T) {
	p := entry("mock/ready:free", 2000, true, pool.StateAvailable)
	p.Vision = true
	srv, _ := newTestServer(t, testServerOptions{
		upstreamURL: "http://127.0.0.1:1",
		strict:      true,
		entries:     []pool.Entry{p},
		policies:    []router.Policy{visionPolicy()},
	})

	for _, pol := range srv.Router.Policies() {
		if got, ok := srv.Router.Policy(pol.Name); !ok || got.Name != pol.Name {
			t.Fatalf("advertised %q but the router does not accept it", pol.Name)
		}
		if cands, err := srv.Router.Candidates(router.Requirements{}, pol.Name); err != nil || len(cands) == 0 {
			t.Fatalf("policy %q has no candidate (err=%v)", pol.Name, err)
		}
	}
}

// TestNamedPolicyRoutesWithItsOwnFilters is the end-to-end shape of the feature:
// the same request routed by two policies reaches two different models because
// the policies' hard requirements differ. Nothing about the request changes.
func TestNamedPolicyRoutesWithItsOwnFilters(t *testing.T) {
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"cmpl-1","model":"`+req.Model+`","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer mock.Close()

	eyes := entry("mock/eyes:free", 1000, true, pool.StateAvailable)
	eyes.Vision = true

	srv, _ := newTestServer(t, testServerOptions{
		upstreamURL: mock.URL,
		entries: []pool.Entry{
			entry("mock/plain:free", 3000, true, pool.StateAvailable),
			eyes,
		},
		policies: []router.Policy{
			{Name: router.DefaultPolicyName, Description: router.DefaultPolicyDescription, Weights: router.DefaultWeights()},
			visionPolicy(),
		},
	})
	public := httptest.NewServer(srv.Routes())
	defer public.Close()

	for _, tc := range []struct{ model, want string }{
		{"auto", "mock/plain:free"},
		{"vision", "mock/eyes:free"},
	} {
		body := `{"model":"` + tc.model + `","messages":[{"role":"user","content":"hi"}]}`
		resp, err := http.Post(public.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("%s: post: %v", tc.model, err)
		}
		got := resp.Header.Get(HeaderModel)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200", tc.model, resp.StatusCode)
		}
		if got != tc.want {
			t.Errorf("%s routed to %q, want %q", tc.model, got, tc.want)
		}
	}
}

// TestPerPolicyAttemptLimit covers the setting that a policy owns: a policy that
// allows one attempt must not fail over, even when the server default allows two.
// It also guards the reason the limit is read from the router per request: an
// edited policy has to take effect without a restart.
func TestPerPolicyAttemptLimit(t *testing.T) {
	var calls atomic.Int64
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"rate limited"}}`)
	}))
	defer mock.Close()

	srv, _ := newTestServer(t, testServerOptions{
		upstreamURL: mock.URL,
		entries: []pool.Entry{
			entry("mock/first:free", 3000, true, pool.StateAvailable),
			entry("mock/second:free", 2000, true, pool.StateAvailable),
		},
		policies: []router.Policy{
			{Name: "once", Description: "one attempt only", Weights: router.DefaultWeights(), MaxAttempts: 1},
		},
	})
	public := httptest.NewServer(srv.Routes())
	defer public.Close()

	body := `{"model":"once","messages":[{"role":"user","content":"hi"}]}`
	resp, err := http.Post(public.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 after the single allowed attempt", resp.StatusCode)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1: the policy allows one attempt", got)
	}
}
