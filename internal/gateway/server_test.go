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

func newTestServer(t *testing.T, upstreamURL string, entries ...pool.Entry) (*Server, *pool.Pool) {
	t.Helper()
	p := pool.New()
	for _, e := range entries {
		p.Upsert(e)
	}
	reg := upstream.NewRegistry()
	reg.Add(upstream.NewSource("src", "test", upstreamURL, []*upstream.Key{upstream.NewKey("k1", "test-key")}, 0))
	return &Server{
		Selector:     Selector{Pool: p, IncludeUnverified: true},
		Sources:      reg,
		Pool:         p,
		Log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		MaxAttempts:  2,
		MaxBodyBytes: 1 << 20,
	}, p
}

func entry(modelID string, created int64, free bool, state pool.State) pool.Entry {
	return pool.Entry{
		ID:            "src::" + modelID,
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

	srv, _ := newTestServer(t, mock.URL, entry("mock/one:free", 1000, true, pool.StateAvailable))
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

	// "newest first" puts new:free ahead of old:free; force the bad one first by
	// requesting it explicitly.
	srv, p := newTestServer(t, mock.URL,
		entry("mock/old:free", 1000, true, pool.StateAvailable),
		entry("mock/new:free", 2000, true, pool.StateAvailable),
	)
	public := httptest.NewServer(srv.Routes())
	defer public.Close()

	body := `{"model":"mock/old:free","messages":[{"role":"user","content":"hi"}]}`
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
		t.Errorf("%s = %q, want mock/new:free", HeaderModel, got)
	}

	st, ok := p.Get("src::mock/old:free")
	if !ok {
		t.Fatal("rejected entry missing from pool")
	}
	if st.State != pool.StateDegraded {
		t.Errorf("state of rate-limited entry = %q, want %q", st.State, pool.StateDegraded)
	}
}

// TestNoModelInPool checks the structured error path (AT-8).
func TestNoModelInPool(t *testing.T) {
	srv, _ := newTestServer(t, "http://127.0.0.1:1")
	srv.Selector.IncludeUnverified = false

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

// TestModelListOnlyExposesRoutableModels covers FR-4.6.
func TestModelListOnlyExposesRoutableModels(t *testing.T) {
	srv, _ := newTestServer(t, "http://127.0.0.1:1",
		entry("mock/ready:free", 2000, true, pool.StateAvailable),
		entry("mock/pending:free", 3000, true, pool.StateCandidate),
	)
	srv.Selector.IncludeUnverified = false

	public := httptest.NewServer(srv.Routes())
	defer public.Close()

	resp, err := http.Get(public.URL + "/v1/models")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()

	var list modelList
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(list.Data) != 1 || list.Data[0].ID != "mock/ready:free" {
		t.Fatalf("models = %+v, want only mock/ready:free", list.Data)
	}
}
