package gateway

import (
	"bufio"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"llm-api-gateway/internal/pool"
	"llm-api-gateway/internal/router"
	"llm-api-gateway/internal/upstream"
)

// gatedUpstream is a mock relay that emits its first SSE chunk immediately and
// then blocks until the test releases it. That makes "is the gateway really
// streaming?" a deterministic question instead of a timing race: if the
// gateway buffered, the test would never see chunk 1 before releasing chunk 2.
type gatedUpstream struct {
	release chan struct{}
	sent    chan string
}

func newGatedUpstream() *gatedUpstream {
	return &gatedUpstream{release: make(chan struct{}), sent: make(chan string, 4)}
}

func (g *gatedUpstream) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		if !req.Stream {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"cmpl-1","object":"chat.completion","model":"`+req.Model+
				`","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)

		chunk := func(id, model, content string) string {
			return `data: {"id":"` + id + `","object":"chat.completion.chunk","model":"` + model +
				`","choices":[{"index":0,"delta":{"content":"` + content + `"},"finish_reason":null}]}` + "\n\n"
		}

		_, _ = io.WriteString(w, chunk("c1", req.Model, "first"))
		flusher.Flush()
		g.sent <- "chunk1"

		select {
		case <-g.release:
		case <-time.After(5 * time.Second):
		case <-r.Context().Done():
			return
		}

		_, _ = io.WriteString(w, chunk("c2", req.Model, "second"))
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		flusher.Flush()
		g.sent <- "chunk2"
	})
	return mux
}

type testServerOptions struct {
	upstreamURL string
	entries     []pool.Entry
	// strict keeps unverified entries out of routing (the production default).
	strict bool
	// policies are the named routing policies. Empty means the synthesised
	// default policy only, which is what a config without a `policies` array
	// produces.
	policies []router.Policy
}

func newTestServer(t *testing.T, opts testServerOptions) (*Server, *pool.Pool) {
	t.Helper()
	p := pool.New()
	for _, e := range opts.entries {
		p.Upsert(e)
	}
	reg := upstream.NewRegistry()
	reg.Add(upstream.NewSource("src", "test", opts.upstreamURL,
		[]*upstream.Key{upstream.NewKey("k1", "test-key")}, 0))

	rt := router.New(router.Options{
		Pool:              p,
		Weights:           router.DefaultWeights(),
		IncludeUnverified: !opts.strict,
		Policies:          opts.policies,
	})
	srv := &Server{
		Router:       rt,
		Pool:         p,
		Log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		MaxAttempts:  2,
		MaxBodyBytes: 1 << 20,
	}
	srv.SetSources(reg)
	return srv, p
}

func entry(modelID string, created int64, free bool, state pool.State) pool.Entry {
	return pool.Entry{
		ID:            pool.EntryID("src", modelID),
		Source:        pool.Source{ID: "src", Name: "test", BaseURL: "http://upstream"},
		ModelID:       modelID,
		DisplayName:   modelID,
		Canonical:     strings.TrimSuffix(modelID, ":free"),
		IsFree:        free,
		Created:       created,
		ContextLength: 131072,
		State:         state,
	}
}

// TestStreamingIsIncremental proves the gateway does not buffer SSE (NFR-1).
func TestStreamingIsIncremental(t *testing.T) {
	g := newGatedUpstream()
	mock := httptest.NewServer(g.handler())
	defer mock.Close()

	srv, _ := newTestServer(t, testServerOptions{
		upstreamURL: mock.URL,
		entries:     []pool.Entry{entry("mock/one:free", 1000, true, pool.StateAvailable)},
	})
	public := httptest.NewServer(srv.Routes())
	defer public.Close()

	body := `{"model":"auto","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	resp, err := http.Post(public.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()

	if got := resp.Header.Get(HeaderModel); got != "mock/one:free" {
		t.Errorf("%s = %q, want %q", HeaderModel, got, "mock/one:free")
	}
	if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/event-stream") {
		t.Errorf("Content-Type = %q, want text/event-stream", got)
	}

	br := bufio.NewReader(resp.Body)
	firstLine := make(chan string, 1)
	firstErr := make(chan error, 1)
	go func() {
		line, err := br.ReadString('\n')
		if err != nil {
			firstErr <- err
			return
		}
		firstLine <- line
	}()

	select {
	case line := <-firstLine:
		if !strings.Contains(line, "first") {
			t.Fatalf("first SSE line = %q, want it to contain chunk 1", line)
		}
	case err := <-firstErr:
		t.Fatalf("reading first SSE line: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("chunk 1 never arrived: gateway appears to buffer the stream")
	}

	// Only now let the upstream produce its second chunk.
	close(g.release)

	var rest strings.Builder
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(&rest, br)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("draining stream: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stream did not finish after release")
	}
	if !strings.Contains(rest.String(), "second") || !strings.Contains(rest.String(), "[DONE]") {
		t.Fatalf("tail of stream = %q, want chunk 2 and [DONE]", rest.String())
	}
}

// TestFailoverOnRateLimit covers FR-5.3: a 429 makes the gateway move on and
// leaves the rejected entry degraded.
func TestFailoverOnRateLimit(t *testing.T) {
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Model == "mock/old:free" {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"rate limited"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"cmpl-2","model":"`+req.Model+`","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer mock.Close()

	// The rate-limited entry is the newest, so the default policy tries it first.
	//
	// This used to request the bad model *by name* to force the order. That is no
	// longer a thing a client can do: naming a model pins the request to it
	// (FR-5.10), and a pinned request has one candidate and no failover. The
	// behaviour under test — a 429 on the first candidate falls through to the
	// next, and the client still gets 200 — is unchanged and still covered; only
	// the way the order is forced has moved from the request to the pool.
	srv, p := newTestServer(t, testServerOptions{
		upstreamURL: mock.URL,
		entries: []pool.Entry{
			entry("mock/old:free", 2000, true, pool.StateAvailable), // newest, and 429s
			entry("mock/new:free", 1000, true, pool.StateAvailable),
		},
	})
	public := httptest.NewServer(srv.Routes())
	defer public.Close()

	body := `{"model":"auto","messages":[{"role":"user","content":"hi"}]}`
	resp, err := http.Post(public.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get(HeaderAttempts); got != "2" {
		t.Errorf("%s = %q, want \"2\"", HeaderAttempts, got)
	}
	if got := resp.Header.Get(HeaderModel); got != "mock/new:free" {
		t.Errorf("%s = %q, want the model that did not rate-limit", HeaderModel, got)
	}

	st, ok := p.Get(pool.EntryID("src", "mock/old:free"))
	if !ok {
		t.Fatal("rejected entry missing from pool")
	}
	if st.State != pool.StateDegraded {
		t.Errorf("state of rate-limited entry = %q, want %q", st.State, pool.StateDegraded)
	}
	if st.Stats.RateLimited != 1 {
		t.Errorf("RateLimited = %d, want 1 (FR-4.2 write-back)", st.Stats.RateLimited)
	}
}

// TestNoModelInPool checks the structured error path (AT-8).
func TestNoModelInPool(t *testing.T) {
	srv, _ := newTestServer(t, testServerOptions{
		upstreamURL: "http://127.0.0.1:1",
		strict:      true,
	})
	public := httptest.NewServer(srv.Routes())
	defer public.Close()

	body := `{"model":"auto","messages":[{"role":"user","content":"hi"}]}`
	resp, err := http.Post(public.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", resp.StatusCode)
	}
	var e errorBody
	if err := json.NewDecoder(resp.Body).Decode(&e); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	if e.Error.Code != "no_model" || e.Error.Type != "api_error" {
		t.Errorf("error = %+v, want code=no_model type=api_error", e.Error)
	}
}

// TestModelListHidesRealModels is the point of the change: a client must not be
// able to pin a specific upstream model through /v1/models. Only the routing
// policies are advertised, whatever the pool holds and whatever scope asks for.
func TestModelListHidesRealModels(t *testing.T) {
	srv, _ := newTestServer(t, testServerOptions{
		upstreamURL: "http://127.0.0.1:1",
		strict:      true,
		entries: []pool.Entry{
			entry("mock/ready:free", 2000, true, pool.StateAvailable),
			entry("mock/pending:free", 3000, true, pool.StateCandidate),
		},
	})
	public := httptest.NewServer(srv.Routes())
	defer public.Close()

	for _, query := range []string{"", "?scope=all", "?scope=available"} {
		list := fetchModels(t, public, query)
		if real := realModelIDs(list); len(real) != 0 {
			t.Fatalf("query %q leaked catalog models = %v, want none", query, real)
		}
		if got := policyEntries(t, list); len(got) == 0 {
			t.Fatalf("query %q: no policy listed", query)
		}
	}
}

// TestModelListOnlyExposesRoutableModels covers FR-4.6.
//
// The list carries the routing policies (auto and any named policy), which are
// not pool entries. Real catalog entries are not advertised at all (D22), so
// this test pins the policy half and the absence of the catalog half.
func TestModelListOnlyExposesRoutableModels(t *testing.T) {
	srv, _ := newTestServer(t, testServerOptions{
		upstreamURL: "http://127.0.0.1:1",
		strict:      true,
		entries: []pool.Entry{
			entry("mock/ready:free", 2000, true, pool.StateAvailable),
			entry("mock/pending:free", 3000, true, pool.StateCandidate),
		},
	})
	public := httptest.NewServer(srv.Routes())
	defer public.Close()

	list := fetchModels(t, public, "")
	if real := realModelIDs(list); len(real) != 0 {
		t.Fatalf("catalog models = %v, want none: /v1/models advertises policies only", real)
	}
	// The caller can still name a real model directly; hiding it from the list
	// is an advertisement choice, not a routing restriction.
	if cands, err := srv.Router.Candidates(router.Requirements{}, "mock/ready:free"); err != nil || len(cands) == 0 {
		t.Fatalf("a hidden model must stay routable when named (err=%v)", err)
	}
}

// realModelIDs returns the ids of catalog entries, skipping the routing policies,
// which the list carries first. `owned_by` is the marker: the gateway sets it on
// policies only, so this stays correct when a policy is named after a source's
// model.
func realModelIDs(l modelList) []string {
	out := make([]string, 0, len(l.Data))
	for _, e := range l.Data {
		if e.OwnedBy == virtualModelOwner {
			continue
		}
		out = append(out, e.ID)
	}
	return out
}

// TestRequestCapabilitiesFilterCandidates is FR-5.2: a request that needs tools
// must not be sent to a model that cannot call them.
func TestRequestCapabilitiesFilterCandidates(t *testing.T) {
	var hits []string
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		hits = append(hits, req.Model)
		_, _ = io.WriteString(w, `{"model":"`+req.Model+`","choices":[{"finish_reason":"stop"}]}`)
	}))
	defer mock.Close()

	plain := entry("mock/plain:free", 3000, true, pool.StateAvailable)
	withTools := entry("mock/tools:free", 1000, true, pool.StateAvailable)
	withTools.Tools = true

	srv, _ := newTestServer(t, testServerOptions{
		upstreamURL: mock.URL,
		entries:     []pool.Entry{plain, withTools},
	})
	public := httptest.NewServer(srv.Routes())
	defer public.Close()

	body := `{"model":"auto","messages":[{"role":"user","content":"hi"}],
		"tools":[{"type":"function","function":{"name":"f","parameters":{}}}]}`
	resp, err := http.Post(public.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()

	if got := resp.Header.Get(HeaderModel); got != "mock/tools:free" {
		t.Fatalf("%s = %q, want the tool-capable model even though it is older", HeaderModel, got)
	}
	if len(hits) != 1 || hits[0] != "mock/tools:free" {
		t.Fatalf("upstream saw %v, want only the tool-capable model", hits)
	}

	// A request without tools keeps the newest model.
	resp2, err := http.Post(public.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("post 2: %v", err)
	}
	defer resp2.Body.Close()
	if got := resp2.Header.Get(HeaderModel); got != "mock/plain:free" {
		t.Fatalf("%s = %q, want the newest model for a plain request", HeaderModel, got)
	}
}

// TestClientErrorsDoNotCountAgainstTheModel covers FR-5.3: a 400 describes the
// request, so it is recorded as such and the next model still gets a chance.
func TestClientErrorsDoNotCountAgainstTheModel(t *testing.T) {
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Model == "mock/strict:free" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"unsupported parameter"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"model":"`+req.Model+`","choices":[{"finish_reason":"stop"}]}`)
	}))
	defer mock.Close()

	srv, p := newTestServer(t, testServerOptions{
		upstreamURL: mock.URL,
		entries: []pool.Entry{
			entry("mock/strict:free", 2000, true, pool.StateAvailable),
			entry("mock/lenient:free", 1000, true, pool.StateAvailable),
		},
	})
	public := httptest.NewServer(srv.Routes())
	defer public.Close()

	// The strict model is the newest, so the default policy tries it first. Naming
	// it in the request would pin the request to it and there would be nothing to
	// fail over to — see TestFailoverOnRateLimit.
	resp, err := http.Post(public.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 after failing over", resp.StatusCode)
	}
	if got := resp.Header.Get(HeaderModel); got != "mock/lenient:free" {
		t.Fatalf("%s = %q, want the lenient model", HeaderModel, got)
	}

	st, _ := p.Get(pool.EntryID("src", "mock/strict:free"))
	if st.Stats.ClientErrors != 1 {
		t.Errorf("ClientErrors = %d, want 1", st.Stats.ClientErrors)
	}
	if st.Stats.Failures != 0 {
		t.Errorf("Failures = %d, want 0 (a bad request is not the model's fault)", st.Stats.Failures)
	}
	if !p.BreakerAllows(st.ID, time.Now()) {
		t.Error("a 400 must not open the breaker")
	}
}

// TestSuccessRecordsLatencyAndTTFT covers FR-4.2's write-back.
func TestSuccessRecordsLatencyAndTTFT(t *testing.T) {
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(20 * time.Millisecond)
		_, _ = io.WriteString(w, `{"model":"m","choices":[{"finish_reason":"stop"}]}`)
	}))
	defer mock.Close()

	srv, p := newTestServer(t, testServerOptions{
		upstreamURL: mock.URL,
		entries:     []pool.Entry{entry("m", 1000, true, pool.StateAvailable)},
	})
	public := httptest.NewServer(srv.Routes())
	defer public.Close()

	resp, err := http.Post(public.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	st, _ := p.Get(pool.EntryID("src", "m"))
	if st.Stats.Calls != 1 || st.Stats.Success != 1 {
		t.Fatalf("stats = %+v, want one success", st.Stats)
	}
	if st.Stats.LatencyPercentile(0.5) < 20 {
		t.Errorf("p50 latency = %d, want >= 20ms", st.Stats.LatencyPercentile(0.5))
	}
	if st.Stats.TTFTPercentile(0.5) < 20 {
		t.Errorf("p50 ttft = %d, want >= 20ms", st.Stats.TTFTPercentile(0.5))
	}
	if st.Breaker.State != "" {
		t.Errorf("breaker = %+v, want closed after a success", st.Breaker)
	}
}

// TestTransportFailureDoesNotPenalizeModel is FR-5.9 on the request path.
func TestTransportFailureDoesNotPenalizeModel(t *testing.T) {
	srv, p := newTestServer(t, testServerOptions{
		upstreamURL: "http://127.0.0.1:1", // nothing listens here
		entries:     []pool.Entry{entry("m", 1000, true, pool.StateAvailable)},
	})
	public := httptest.NewServer(srv.Routes())
	defer public.Close()

	resp, err := http.Post(public.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	st, _ := p.Get(pool.EntryID("src", "m"))
	if st.State != pool.StateAvailable {
		t.Errorf("state = %q, want available (gateway-side fault)", st.State)
	}
	if st.Stats.Calls != 0 {
		t.Errorf("Calls = %d, want 0 (a transport failure is not a model outcome)", st.Stats.Calls)
	}
	if st.Breaker.State != "" {
		t.Errorf("breaker = %+v, want untouched", st.Breaker)
	}
}

// TestReadyzReportsTheConfiguredVersion guards the drift that made /readyz
// answer "0.4.0-m4" on a build stamped 4a1a20f. A readiness endpoint that names
// a version nobody shipped is worse than one that names none, because during an
// incident its answer looks authoritative.
func TestReadyzReportsTheConfiguredVersion(t *testing.T) {
	srv, _ := newTestServer(t, testServerOptions{
		upstreamURL: "http://127.0.0.1:1",
		strict:      true,
		entries: []pool.Entry{
			entry("mock/ready:free", 2000, true, pool.StateAvailable),
		},
	})
	srv.Version = "test-build (abc1234) go1.99"
	public := httptest.NewServer(srv.Routes())
	defer public.Close()

	resp, err := http.Get(public.URL + "/readyz")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()

	var body struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Version != srv.Version {
		t.Fatalf("/readyz version = %q, want %q", body.Version, srv.Version)
	}
}
