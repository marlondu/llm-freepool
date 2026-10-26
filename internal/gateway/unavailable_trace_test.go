package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"llm-api-gateway/internal/auth"
	"llm-api-gateway/internal/pool"
	"llm-api-gateway/internal/router"
	"llm-api-gateway/internal/routes"
	"llm-api-gateway/internal/upstream"
)

// These cover the observability of the refused-request path (FR-5.10).
//
// The feature answers a client that named a model it cannot have. It is only useful
// if the operator can see it happening: a client stuck on a quarantined model that
// leaves no trace row, no status and no attempt count is indistinguishable from a
// client that stopped calling. So the assertions are about the *record*; the
// response codes are covered in model_pinning_test.go.

// tracedServer builds a server with the observability sinks wired, which
// newTestServer deliberately leaves nil.
func tracedServer(t *testing.T, entries []pool.Entry, upstreamURL string) (*Server, *routes.Log, *auth.Store) {
	t.Helper()
	p := pool.New()
	for _, e := range entries {
		p.Upsert(e)
	}
	reg := upstream.NewRegistry()
	reg.Add(upstream.NewSource("src", "test", upstreamURL,
		[]*upstream.Key{upstream.NewKey("k1", "test-key")}, 0))
	srv := &Server{
		Router:       router.New(router.Options{Pool: p, Weights: router.DefaultWeights()}),
		Pool:         p,
		Log:          discardLog(),
		RouteLog:     routes.New(64),
		Keys:         auth.NewStore(""),
		MaxAttempts:  2,
		MaxBodyBytes: 1 << 20,
	}
	srv.SetSources(reg)
	return srv, srv.RouteLog, srv.Keys
}

// serveTraced starts the server behind a middleware that injects an authenticated
// key into the request context.
//
// Routes() deliberately contains no auth middleware — authentication is wired in
// cmd/gateway — so without this the key would never reach the request context and
// the billing assertions below would pass for the wrong reason: nothing was charged
// because nothing was ever charged against.
func serveTraced(t *testing.T, srv *Server, keys *auth.Store) (url string, keyID string) {
	t.Helper()
	secret, view, err := keys.Create(auth.CreateOptions{Label: "probe"})
	if err != nil {
		t.Fatalf("create key: %v", err)
	}
	key, err := keys.Authenticate(secret)
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	public := httptest.NewServer(authMiddleware(key, srv.Routes()))
	t.Cleanup(public.Close)
	return public.URL, view.ID
}

func authMiddleware(key *auth.Key, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(auth.WithKey(r.Context(), key)))
	})
}

func askModel(t *testing.T, url, model string) int {
	t.Helper()
	resp, err := http.Post(url+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func lastDecision(t *testing.T, log *routes.Log) routes.Decision {
	t.Helper()
	got := log.Recent(1)
	if len(got) != 1 {
		t.Fatalf("trace has %d decisions, want 1", len(got))
	}
	return got[0]
}

func TestRefusedRequestIsRecordedInTheTrace(t *testing.T) {
	srv, log, keys := tracedServer(t, []pool.Entry{
		capableEntry("mock/one:free", 1000, pool.StateAvailable),
	}, "http://127.0.0.1:1")
	url, keyID := serveTraced(t, srv, keys)

	if code := askModel(t, url, "vendor/typo:free"); code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", code)
	}

	d := lastDecision(t, log)
	if d.Unavailable != "unknown_model" {
		t.Errorf("Unavailable = %q, want unknown_model", d.Unavailable)
	}
	if d.Status != http.StatusNotFound {
		t.Errorf("Status = %d, want 404", d.Status)
	}
	if d.RequestedModel != "vendor/typo:free" {
		t.Errorf("RequestedModel = %q, want the requested name", d.RequestedModel)
	}
	if d.Chosen != "" {
		t.Errorf("Chosen = %q, want empty: nothing was served", d.Chosen)
	}
	// A synthetic candidate list would suggest the gateway had options and gave up.
	if len(d.Candidates) != 0 || len(d.Attempts) != 0 {
		t.Errorf("candidates=%d attempts=%d, want none: no upstream was tried",
			len(d.Candidates), len(d.Attempts))
	}
	if d.Protocol != "openai" {
		t.Errorf("Protocol = %q, want openai", d.Protocol)
	}
	if d.ID == "" {
		t.Error("ID is empty; the row cannot be correlated with the client's request id")
	}
	if d.KeyID != keyID {
		t.Errorf("KeyID = %q, want %q: an operator must be able to tell whose request this was",
			d.KeyID, keyID)
	}
}

// TestRefusedRequestIsNotCharged is the half that is easy to get wrong. Recording the
// request is right; billing it is not. No upstream was reached, so no model tokens
// were consumed, and the byte-based estimate would invent usage out of nothing —
// inflating exactly the counters an operator watches to judge key health.
func TestRefusedRequestIsNotCharged(t *testing.T) {
	srv, _, keys := tracedServer(t, []pool.Entry{
		capableEntry("mock/one:free", 1000, pool.StateAvailable),
	}, "http://127.0.0.1:1")
	url, keyID := serveTraced(t, srv, keys)

	if code := askModel(t, url, "vendor/typo:free"); code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", code)
	}

	after, ok := keys.Get(keyID)
	if !ok {
		t.Fatal("key disappeared")
	}
	if after.Usage.Requests != 0 || after.Usage.Tokens != 0 {
		t.Errorf("usage = %+v, want zero: a refused request consumed no upstream tokens",
			after.Usage)
	}
}

// TestServedRequestStillRecordsAndCharges is the other half: splitting recordDecision
// out of finishRequest must not have broken the normal path.
func TestServedRequestStillRecordsAndCharges(t *testing.T) {
	srv, log, keys := tracedServer(t, []pool.Entry{
		capableEntry("mock/one:free", 1000, pool.StateAvailable),
	}, okUpstream(t).URL)
	url, keyID := serveTraced(t, srv, keys)

	if code := askModel(t, url, "mock/one:free"); code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}

	d := lastDecision(t, log)
	if d.Chosen != "mock/one:free" {
		t.Errorf("Chosen = %q, want mock/one:free", d.Chosen)
	}
	if d.Unavailable != "" {
		t.Errorf("Unavailable = %q, want empty on a served request", d.Unavailable)
	}
	after, _ := keys.Get(keyID)
	if after.Usage.Requests != 1 {
		t.Errorf("usage.requests = %d, want 1: the normal path must still charge",
			after.Usage.Requests)
	}
}

func TestCountTokensRecordsWithoutChargingTokenBudget(t *testing.T) {
	mock := &anthropicMock{}
	upstreamServer := httptest.NewServer(mock.handler())
	defer upstreamServer.Close()
	srv, log, keys := tracedServer(t, []pool.Entry{
		capableEntry("mock/one:free", 1000, pool.StateAvailable),
	}, upstreamServer.URL)
	src, _ := srv.Sources().Get("src")
	src.SetProtocols([]string{upstream.ProtocolAnthropic})
	src.CountTokens = true
	url, keyID := serveTraced(t, srv, keys)

	resp, err := http.Post(url+"/v1/messages/count_tokens", "application/json",
		strings.NewReader(`{"model":"mock/one:free","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	after, ok := keys.Get(keyID)
	if !ok {
		t.Fatal("key disappeared")
	}
	if after.Usage.Requests != 0 || after.Usage.Tokens != 0 {
		t.Errorf("usage = %+v, want zero token-budget charge", after.Usage)
	}
	decision := lastDecision(t, log)
	if decision.Status != http.StatusOK || decision.Chosen != "mock/one:free" {
		t.Errorf("decision = %+v, want the successful count_tokens route", decision)
	}
}

// TestUnavailableKindsAreNamedInTheTrace pins the vocabulary. The trace is read by
// humans during an incident; "2" tells them nothing, and a kind that silently
// serialised as the zero value would make every refusal look like unknown_model.
func TestUnavailableKindsAreNamedInTheTrace(t *testing.T) {
	for _, tc := range []struct {
		kind router.UnavailableKind
		want string
	}{
		{router.UnknownName, "unknown_model"},
		{router.LacksCapability, "model_lacks_capability"},
		{router.NotRoutable, "model_unavailable"},
		{router.NameRemoved, "model_name_removed"},
	} {
		if got := unavailableKindName(tc.kind); got != tc.want {
			t.Errorf("unavailableKindName(%d) = %q, want %q", tc.kind, got, tc.want)
		}
	}
}

// TestTraceNeverCarriesTheRefusalMessage guards the boundary the field was designed
// around: the fixed vocabulary goes in, the upstream-derived prose does not.
func TestTraceNeverCarriesTheRefusalMessage(t *testing.T) {
	sick := capableEntry("mock/sick:free", 2000, pool.StateQuarantined)
	sick.StateReason = `upstream said: {"error":{"message":"key sk-live-SECRET rejected"}}`
	srv, log, keys := tracedServer(t, []pool.Entry{
		sick,
		capableEntry("mock/other:free", 1000, pool.StateAvailable),
	}, "http://127.0.0.1:1")
	url, _ := serveTraced(t, srv, keys)

	if code := askModel(t, url, "mock/sick:free"); code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", code)
	}
	d := lastDecision(t, log)
	if d.Unavailable != "model_unavailable" {
		t.Errorf("Unavailable = %q, want model_unavailable", d.Unavailable)
	}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(raw), "SECRET") || strings.Contains(string(raw), "upstream said") {
		t.Errorf("trace row leaked upstream prose or a credential: %s", raw)
	}
}
