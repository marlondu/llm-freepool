package gateway

import (
	"bufio"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"llm-api-gateway/internal/anthropic"
	"llm-api-gateway/internal/auth"
	"llm-api-gateway/internal/pool"
	"llm-api-gateway/internal/router"
	"llm-api-gateway/internal/upstream"
)

// discardLog keeps test output clean.
func discardLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// routerFor builds a router that accepts unverified entries, so tests exercise
// protocol handling rather than the probe gate.
func routerFor(p *pool.Pool) *router.Router {
	return router.New(router.Options{
		Pool: p, Weights: router.DefaultWeights(), IncludeUnverified: true,
	})
}

// anthropicMock is a relay that serves both wire formats, so tests can drive
// the passthrough path and the translation path against the same endpoint.
type anthropicMock struct {
	gotPath        string
	gotBody        []byte
	nativeResponse string
	nativeEvents   []string
}

func (m *anthropicMock) handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("POST /messages", func(w http.ResponseWriter, r *http.Request) {
		m.gotPath = "/messages"
		m.gotBody, _ = io.ReadAll(r.Body)
		var req struct {
			Stream bool `json:"stream"`
		}
		_ = json.Unmarshal(m.gotBody, &req)
		if !req.Stream {
			w.Header().Set("Content-Type", "application/json")
			if m.nativeResponse != "" {
				_, _ = io.WriteString(w, m.nativeResponse)
				return
			}
			_, _ = io.WriteString(w, `{
				"id":"msg_native","type":"message","role":"assistant","model":"native-model",
				"content":[{"type":"text","text":"native reply"}],
				"stop_reason":"end_turn","stop_sequence":null,
				"usage":{"input_tokens":5,"output_tokens":3}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		f := w.(http.Flusher)
		events := m.nativeEvents
		if events == nil {
			events = []string{
				`event: message_start
data: {"type":"message_start","message":{"id":"msg_native","type":"message","role":"assistant","model":"native-model","content":[],"usage":{"input_tokens":5,"output_tokens":0}}}

`,
				`event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

`,
				`event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"native"}}

`,
				`event: content_block_stop
data: {"type":"content_block_stop","index":0}

`,
				`event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}

`,
				`event: message_stop
data: {"type":"message_stop"}

`,
			}
		}
		for _, ev := range events {
			_, _ = io.WriteString(w, ev)
			f.Flush()
		}
	})

	mux.HandleFunc("POST /messages/count_tokens", func(w http.ResponseWriter, r *http.Request) {
		m.gotPath = "/messages/count_tokens"
		m.gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"input_tokens":123}`)
	})

	mux.HandleFunc("POST /chat/completions", func(w http.ResponseWriter, r *http.Request) {
		m.gotPath = "/chat/completions"
		m.gotBody, _ = io.ReadAll(r.Body)
		var req struct {
			Stream bool `json:"stream"`
		}
		_ = json.Unmarshal(m.gotBody, &req)
		if !req.Stream {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"openai-model",
				"choices":[{"index":0,"message":{"role":"assistant","content":"translated reply"},"finish_reason":"stop"}],
				"usage":{"prompt_tokens":7,"completion_tokens":4,"total_tokens":11}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		f := w.(http.Flusher)
		for _, chunk := range []string{
			`{"id":"c1","object":"chat.completion.chunk","model":"openai-model","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`,
			`{"id":"c1","object":"chat.completion.chunk","model":"openai-model","choices":[{"index":0,"delta":{"content":"trans"},"finish_reason":null}]}`,
			`{"id":"c1","object":"chat.completion.chunk","model":"openai-model","choices":[{"index":0,"delta":{"content":"lated"},"finish_reason":"stop"}]}`,
			`{"id":"c1","object":"chat.completion.chunk","model":"openai-model","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":2,"total_tokens":9}}`,
		} {
			_, _ = io.WriteString(w, "data: "+chunk+"\n\n")
			f.Flush()
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		f.Flush()
	})

	return mux
}

func newAnthropicServer(t *testing.T, mockURL string, protocols []string, entries ...pool.Entry) (*Server, *pool.Pool) {
	t.Helper()
	p := pool.New()
	for _, e := range entries {
		p.Upsert(e)
	}
	reg := upstream.NewRegistry()
	src := upstream.NewSource("src", "test", mockURL, []*upstream.Key{upstream.NewKey("k", "k")}, 0)
	src.SetProtocols(protocols)
	reg.Add(src)

	rt := routerFor(p)
	srv := &Server{
		Router:       rt,
		Pool:         p,
		Log:          discardLog(),
		MaxAttempts:  2,
		MaxBodyBytes: 1 << 20,
	}
	srv.SetSources(reg)
	return srv, p
}

func enableCountTokens(t *testing.T, srv *Server) {
	t.Helper()
	src, ok := srv.Sources().Get("src")
	if !ok {
		t.Fatal("test source is not registered")
	}
	src.CountTokens = true
}

const anthropicBody = `{
	"model":"auto",
	"max_tokens":256,
	"system":"be terse",
	"top_k":5,
	"messages":[{"role":"user","content":"hello"}]
}`

// TestMessagesTranslatedFromOpenAISource is the FR-6.2 happy path: an Anthropic
// client, an OpenAI-only relay.
func TestMessagesTranslatedFromOpenAISource(t *testing.T) {
	mock := &anthropicMock{}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	gw, _ := newAnthropicServer(t, srv.URL, []string{upstream.ProtocolOpenAI},
		entry("vendor/model:free", 1000, true, pool.StateAvailable))
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	resp, err := http.Post(public.URL+"/v1/messages", "application/json", strings.NewReader(anthropicBody))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if mock.gotPath != "/chat/completions" {
		t.Fatalf("upstream path = %q, want /chat/completions (translated)", mock.gotPath)
	}

	// The translated request must carry the system prompt and the tool-free
	// message, and must drop top_k (which OpenAI has no field for).
	var sent map[string]any
	if err := json.Unmarshal(mock.gotBody, &sent); err != nil {
		t.Fatalf("upstream body: %v", err)
	}
	if sent["model"] != "vendor/model:free" {
		t.Errorf("model = %v, want the chosen candidate", sent["model"])
	}
	if _, present := sent["top_k"]; present {
		t.Error("top_k should have been dropped for an OpenAI relay")
	}
	msgs := sent["messages"].([]any)
	first := msgs[0].(map[string]any)
	if first["role"] != "system" || first["content"] != "be terse" {
		t.Errorf("first message = %+v, want the system prompt", first)
	}

	var got anthropic.Response
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.Type != "message" || got.Role != "assistant" {
		t.Fatalf("envelope = %+v", got)
	}
	if len(got.Content) != 1 || got.Content[0].Text != "translated reply" {
		t.Fatalf("content = %+v", got.Content)
	}
	if got.StopReason != anthropic.StopEndTurn {
		t.Errorf("stop_reason = %q, want end_turn", got.StopReason)
	}
	if got.Usage.InputTokens != 7 || got.Usage.OutputTokens != 4 {
		t.Errorf("usage = %+v, want 7/4", got.Usage)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q", ct)
	}
	if got := resp.Header.Get(HeaderModel); got != "vendor/model:free" {
		t.Errorf("%s = %q", HeaderModel, got)
	}
}

// TestMessagesNativePassthrough is FR-6.4: a relay that speaks Messages gets the
// body untouched, including fields the gateway itself does not model.
func TestMessagesNativePassthrough(t *testing.T) {
	mock := &anthropicMock{}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	gw, _ := newAnthropicServer(t, srv.URL, []string{upstream.ProtocolOpenAI, upstream.ProtocolAnthropic},
		entry("vendor/model:free", 1000, true, pool.StateAvailable))
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	resp, err := http.Post(public.URL+"/v1/messages", "application/json", strings.NewReader(anthropicBody))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()

	if mock.gotPath != "/messages" {
		t.Fatalf("upstream path = %q, want /messages (native passthrough)", mock.gotPath)
	}
	var sent map[string]any
	if err := json.Unmarshal(mock.gotBody, &sent); err != nil {
		t.Fatalf("upstream body: %v", err)
	}
	if sent["top_k"].(float64) != 5 {
		t.Error("passthrough dropped top_k; the body must not be filtered")
	}
	if sent["model"] != "vendor/model:free" {
		t.Errorf("model = %v, want it rewritten to the candidate", sent["model"])
	}

	var got anthropic.Response
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.ID != "msg_native" || got.Content[0].Text != "native reply" {
		t.Fatalf("response = %+v, want the upstream message unchanged", got)
	}
}

func TestCountTokensNativeContract(t *testing.T) {
	mock := &anthropicMock{}
	upstreamServer := httptest.NewServer(mock.handler())
	defer upstreamServer.Close()
	modelEntry := entry("vendor/model:free", 1000, true, pool.StateAvailable)
	modelEntry.Tools = true
	gw, _ := newAnthropicServer(t, upstreamServer.URL, []string{upstream.ProtocolAnthropic}, modelEntry)
	enableCountTokens(t, gw)
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	body := `{"model":"auto","system":"be terse","thinking":{"type":"enabled","budget_tokens":1024},"cache_control":{"type":"ephemeral"},"tools":[{"name":"lookup","description":"find facts","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hello"}]}`
	resp, err := http.Post(public.URL+"/v1/messages/count_tokens", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, raw)
	}
	if string(raw) != `{"input_tokens":123}` {
		t.Fatalf("response changed in transit: %s", raw)
	}
	if mock.gotPath != "/messages/count_tokens" {
		t.Fatalf("upstream path = %q, want /messages/count_tokens", mock.gotPath)
	}

	var sent, want map[string]any
	if err := json.Unmarshal(mock.gotBody, &sent); err != nil {
		t.Fatalf("decode upstream request: %v", err)
	}
	wantBody := strings.Replace(body, `"model":"auto"`, `"model":"vendor/model:free"`, 1)
	if err := json.Unmarshal([]byte(wantBody), &want); err != nil {
		t.Fatalf("decode expected request: %v", err)
	}
	if !reflect.DeepEqual(sent, want) {
		t.Fatalf("upstream request changed fields other than model:\n got: %+v\nwant: %+v", sent, want)
	}
	if got := resp.Header.Get(HeaderModel); got != "vendor/model:free" {
		t.Errorf("%s = %q", HeaderModel, got)
	}
	if got := resp.Header.Get(HeaderSource); got != "src" {
		t.Errorf("%s = %q", HeaderSource, got)
	}
}

func TestCountTokensRequiresDeclaredNativeCapability(t *testing.T) {
	tests := []struct {
		name        string
		protocols   []string
		countTokens bool
	}{
		{name: "OpenAI only", protocols: []string{upstream.ProtocolOpenAI}, countTokens: true},
		{name: "endpoint not declared", protocols: []string{upstream.ProtocolAnthropic}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock := &anthropicMock{}
			upstreamServer := httptest.NewServer(mock.handler())
			defer upstreamServer.Close()
			gw, _ := newAnthropicServer(t, upstreamServer.URL, tc.protocols,
				entry("vendor/model:free", 1000, true, pool.StateAvailable))
			src, _ := gw.Sources().Get("src")
			src.CountTokens = tc.countTokens
			public := httptest.NewServer(gw.Routes())
			defer public.Close()

			body := `{"model":"auto","messages":[{"role":"user","content":"hello"}]}`
			resp, err := http.Post(public.URL+"/v1/messages/count_tokens", "application/json", strings.NewReader(body))
			if err != nil {
				t.Fatalf("post: %v", err)
			}
			defer resp.Body.Close()
			raw, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, body = %s, want 503", resp.StatusCode, raw)
			}
			if !strings.Contains(string(raw), "count_tokens_unavailable") {
				t.Fatalf("body = %s, want count_tokens_unavailable", raw)
			}
			if mock.gotPath != "" {
				t.Fatalf("incapable upstream received %s", mock.gotPath)
			}
		})
	}
}

func TestCountTokensHonorsKeyAllowlist(t *testing.T) {
	mock := &anthropicMock{}
	upstreamServer := httptest.NewServer(mock.handler())
	defer upstreamServer.Close()
	gw, _ := newAnthropicServer(t, upstreamServer.URL, []string{upstream.ProtocolAnthropic},
		entry("vendor/model:free", 1000, true, pool.StateAvailable))
	enableCountTokens(t, gw)

	keys := auth.NewStore("")
	secret, _, err := keys.Create(auth.CreateOptions{Label: "restricted", ModelAllowlist: []string{"other/model"}})
	if err != nil {
		t.Fatalf("create key: %v", err)
	}
	key, err := keys.Authenticate(secret)
	if err != nil {
		t.Fatalf("authenticate key: %v", err)
	}
	public := httptest.NewServer(authMiddleware(key, gw.Routes()))
	defer public.Close()

	resp, err := http.Post(public.URL+"/v1/messages/count_tokens", "application/json",
		strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"hello"}]}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(raw), "model_not_allowed") {
		t.Fatalf("status = %d, body = %s, want 403 model_not_allowed", resp.StatusCode, raw)
	}
	if mock.gotPath != "" {
		t.Fatalf("upstream received %s for a key-filtered request", mock.gotPath)
	}
}

func TestCountTokensSkipsOpenAICandidates(t *testing.T) {
	openAIMock := &anthropicMock{}
	openAIUpstream := httptest.NewServer(openAIMock.handler())
	defer openAIUpstream.Close()
	nativeMock := &anthropicMock{}
	nativeUpstream := httptest.NewServer(nativeMock.handler())
	defer nativeUpstream.Close()

	p := pool.New()
	openAIEntry := entry("vendor/model:free", 2000, true, pool.StateAvailable)
	openAIEntry.ID = pool.EntryID("openai", openAIEntry.ModelID)
	openAIEntry.Source.ID = "openai"
	nativeEntry := entry("vendor/model:free", 1000, true, pool.StateAvailable)
	nativeEntry.ID = pool.EntryID("native", nativeEntry.ModelID)
	nativeEntry.Source.ID = "native"
	p.Upsert(openAIEntry)
	p.Upsert(nativeEntry)

	reg := upstream.NewRegistry()
	openAISource := upstream.NewSource("openai", "openai", openAIUpstream.URL,
		[]*upstream.Key{upstream.NewKey("k", "k")}, 0)
	openAISource.SetProtocols([]string{upstream.ProtocolOpenAI})
	openAISource.CountTokens = true
	reg.Add(openAISource)
	nativeSource := upstream.NewSource("native", "native", nativeUpstream.URL,
		[]*upstream.Key{upstream.NewKey("k", "k")}, 0)
	nativeSource.SetProtocols([]string{upstream.ProtocolAnthropic})
	nativeSource.CountTokens = true
	reg.Add(nativeSource)

	gw := &Server{Router: routerFor(p), Pool: p, Log: discardLog(), MaxAttempts: 2, MaxBodyBytes: 1 << 20}
	gw.SetSources(reg)
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	body := `{"model":"auto","messages":[{"role":"user","content":"hello"}]}`
	resp, err := http.Post(public.URL+"/v1/messages/count_tokens", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if openAIMock.gotPath != "" {
		t.Fatalf("OpenAI-only candidate received %s, want no request", openAIMock.gotPath)
	}
	if nativeMock.gotPath != "/messages/count_tokens" {
		t.Fatalf("native upstream path = %q, want /messages/count_tokens", nativeMock.gotPath)
	}
}

func TestMessagesNativeThinkingContract(t *testing.T) {
	nativeResponse := `{"id":"msg_thinking","type":"message","role":"assistant","model":"vendor/model:free","content":[{"type":"thinking","thinking":"summary","signature":"new-signature"},{"type":"redacted_thinking","data":"new-redacted-data"},{"type":"text","text":"answer"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":20,"output_tokens":12,"output_tokens_details":{"thinking_tokens":7}}}`
	mock := &anthropicMock{nativeResponse: nativeResponse}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	gw, _ := newAnthropicServer(t, srv.URL, []string{upstream.ProtocolAnthropic},
		entry("vendor/model:free", 1000, true, pool.StateAvailable))
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	body := `{"model":"auto","max_tokens":4096,"thinking":{"type":"enabled","budget_tokens":2048,"display":"summarized"},"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"prior reasoning","signature":"prior-signature"},{"type":"redacted_thinking","data":"prior-redacted-data"},{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"x"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"done"}]}]}`
	resp, err := http.Post(public.URL+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, raw)
	}
	if string(raw) != nativeResponse {
		t.Fatalf("response changed in transit:\n got: %s\nwant: %s", raw, nativeResponse)
	}

	var sent, want map[string]any
	if err := json.Unmarshal(mock.gotBody, &sent); err != nil {
		t.Fatalf("decode upstream request: %v", err)
	}
	wantBody := strings.Replace(body, `"model":"auto"`, `"model":"vendor/model:free"`, 1)
	if err := json.Unmarshal([]byte(wantBody), &want); err != nil {
		t.Fatalf("decode expected request: %v", err)
	}
	if !reflect.DeepEqual(sent, want) {
		t.Fatalf("upstream request changed fields other than model:\n got: %+v\nwant: %+v", sent, want)
	}

	var decoded anthropic.Response
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if decoded.Content[0].Thinking != "summary" || decoded.Content[0].Signature != "new-signature" {
		t.Fatalf("thinking block = %+v", decoded.Content[0])
	}
	if decoded.Content[1].Data != "new-redacted-data" {
		t.Fatalf("redacted thinking block = %+v", decoded.Content[1])
	}
}

func TestServeCandidatesUsesSourceSnapshot(t *testing.T) {
	nativeMock := &anthropicMock{}
	nativeUpstream := httptest.NewServer(nativeMock.handler())
	defer nativeUpstream.Close()
	e := entry("vendor/model:free", 1000, true, pool.StateAvailable)
	gw, _ := newAnthropicServer(t, nativeUpstream.URL, []string{upstream.ProtocolAnthropic}, e)
	snapshot := gw.sourceRegistry()

	replacementMock := &anthropicMock{}
	replacementUpstream := httptest.NewServer(replacementMock.handler())
	defer replacementUpstream.Close()
	replacement := upstream.NewRegistry()
	replacementSource := upstream.NewSource("src", "replacement", replacementUpstream.URL,
		[]*upstream.Key{upstream.NewKey("k", "k")}, 0)
	replacementSource.SetProtocols([]string{upstream.ProtocolOpenAI})
	replacement.Add(replacementSource)

	prepared := make(chan struct{})
	release := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	recorder := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		gw.serveCandidates(recorder, httptest.NewRequest(http.MethodPost, "/v1/messages", nil),
			[]router.Candidate{{Entry: e}}, attemptSpec{
				clientProto: "anthropic",
				sources:     snapshot,
				prepare: func(pool.Entry) (string, []byte, error) {
					close(prepared)
					<-release
					return "/messages", []byte(anthropicBody), nil
				},
				write: func(out io.Writer, resp *http.Response, _ pool.Entry) (int64, error) {
					return copyFlush(out, resp.Body)
				},
			})
	}()

	select {
	case <-prepared:
	case <-time.After(2 * time.Second):
		t.Fatal("request did not reach the outbound handoff")
	}
	gw.SetSources(replacement)
	close(release)
	released = true
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("request did not finish")
	}

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	if nativeMock.gotPath != "/messages" {
		t.Fatalf("snapshot upstream path = %q, want /messages", nativeMock.gotPath)
	}
	if replacementMock.gotPath != "" {
		t.Fatalf("replacement upstream received %s after the snapshot was taken", replacementMock.gotPath)
	}
}

func TestMessagesThinkingSkipsOpenAICandidates(t *testing.T) {
	openAIMock := &anthropicMock{}
	openAIUpstream := httptest.NewServer(openAIMock.handler())
	defer openAIUpstream.Close()
	nativeMock := &anthropicMock{}
	nativeUpstream := httptest.NewServer(nativeMock.handler())
	defer nativeUpstream.Close()

	p := pool.New()
	openAIEntry := entry("vendor/model:free", 2000, true, pool.StateAvailable)
	openAIEntry.ID = pool.EntryID("openai", openAIEntry.ModelID)
	openAIEntry.Source.ID = "openai"
	nativeEntry := entry("vendor/model:free", 1000, true, pool.StateAvailable)
	nativeEntry.ID = pool.EntryID("native", nativeEntry.ModelID)
	nativeEntry.Source.ID = "native"
	p.Upsert(openAIEntry)
	p.Upsert(nativeEntry)

	reg := upstream.NewRegistry()
	openAISource := upstream.NewSource("openai", "openai", openAIUpstream.URL,
		[]*upstream.Key{upstream.NewKey("k", "k")}, 0)
	openAISource.SetProtocols([]string{upstream.ProtocolOpenAI})
	reg.Add(openAISource)
	nativeSource := upstream.NewSource("native", "native", nativeUpstream.URL,
		[]*upstream.Key{upstream.NewKey("k", "k")}, 0)
	nativeSource.SetProtocols([]string{upstream.ProtocolAnthropic})
	reg.Add(nativeSource)

	gw := &Server{
		Router: routerFor(p), Pool: p, Log: discardLog(), MaxAttempts: 2, MaxBodyBytes: 1 << 20,
	}
	gw.SetSources(reg)
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	body := `{"model":"auto","max_tokens":2048,"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"hi"}]}`
	resp, err := http.Post(public.URL+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if openAIMock.gotPath != "" {
		t.Fatalf("OpenAI-only candidate received %s, want no request", openAIMock.gotPath)
	}
	if nativeMock.gotPath != "/messages" {
		t.Fatalf("native upstream path = %q, want /messages", nativeMock.gotPath)
	}
}

func TestMessagesThinkingRejectsOpenAIOnlySource(t *testing.T) {
	mock := &anthropicMock{}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()
	gw, _ := newAnthropicServer(t, srv.URL, []string{upstream.ProtocolOpenAI},
		entry("vendor/model:free", 1000, true, pool.StateAvailable))
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	tests := []struct {
		name string
		body string
	}{
		{
			"enabled",
			`{"model":"auto","max_tokens":2048,"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			"adaptive",
			`{"model":"auto","max_tokens":2048,"thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			"history thinking",
			`{"model":"auto","max_tokens":2048,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"reasoning","signature":"sig"}]}]}`,
		},
		{
			"history redacted thinking",
			`{"model":"auto","max_tokens":2048,"messages":[{"role":"assistant","content":[{"type":"redacted_thinking","data":"opaque"}]}]}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock.gotPath = ""
			resp, err := http.Post(public.URL+"/v1/messages", "application/json", strings.NewReader(tc.body))
			if err != nil {
				t.Fatalf("post: %v", err)
			}
			defer resp.Body.Close()
			raw, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, body = %s, want 503", resp.StatusCode, raw)
			}
			if !strings.Contains(string(raw), "thinking_unavailable") {
				t.Fatalf("body = %s, want thinking_unavailable", raw)
			}
			if mock.gotPath != "" {
				t.Fatalf("upstream path = %q, want no upstream request", mock.gotPath)
			}
		})
	}
}

// TestMessagesStreamingTranslation covers the SSE mapping in the translated
// direction (FR-6.7).
func TestMessagesStreamingTranslation(t *testing.T) {
	mock := &anthropicMock{}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	gw, _ := newAnthropicServer(t, srv.URL, []string{upstream.ProtocolOpenAI},
		entry("vendor/model:free", 1000, true, pool.StateAvailable))
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	body := `{"model":"auto","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	resp, err := http.Post(public.URL+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}

	events := readSSE(t, resp.Body)
	names := make([]string, len(events))
	for i, ev := range events {
		names[i] = ev.name
	}
	want := []string{
		"message_start", "content_block_start", "content_block_delta",
		"content_block_delta", "content_block_stop", "message_delta", "message_stop",
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("events = %v, want %v", names, want)
	}

	var text strings.Builder
	usage := map[string]float64{}
	for _, ev := range events {
		var payload map[string]any
		if err := json.Unmarshal([]byte(ev.data), &payload); err != nil {
			t.Fatalf("event payload %q: %v", ev.data, err)
		}
		if delta, ok := payload["delta"].(map[string]any); ok {
			if t2, ok := delta["text"].(string); ok {
				text.WriteString(t2)
			}
		}
		if u, ok := payload["usage"].(map[string]any); ok {
			for k, v := range u {
				usage[k] = v.(float64)
			}
		}
	}
	if text.String() != "translated" {
		t.Fatalf("reassembled text = %q, want %q", text.String(), "translated")
	}
	if usage["input_tokens"] != 7 || usage["output_tokens"] != 2 {
		t.Fatalf("usage = %+v, want 7/2 from the upstream stream", usage)
	}
}

// TestMessagesStreamingPassthrough checks native SSE is forwarded byte-for-byte.
func TestMessagesStreamingPassthrough(t *testing.T) {
	mock := &anthropicMock{}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	gw, _ := newAnthropicServer(t, srv.URL, []string{upstream.ProtocolAnthropic},
		entry("vendor/model:free", 1000, true, pool.StateAvailable))
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	body := `{"model":"auto","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	resp, err := http.Post(public.URL+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()

	events := readSSE(t, resp.Body)
	if len(events) != 6 || events[0].name != "message_start" || events[5].name != "message_stop" {
		t.Fatalf("events = %+v, want the upstream sequence untouched", events)
	}
	if mock.gotPath != "/messages" {
		t.Fatalf("upstream path = %q, want /messages", mock.gotPath)
	}
}

func TestMessagesNativeThinkingStreamContract(t *testing.T) {
	events := []string{
		`event: message_start
data: {"type":"message_start","message":{"id":"msg_thinking","type":"message","role":"assistant","model":"vendor/model:free","content":[],"usage":{"input_tokens":20,"output_tokens":0}}}

`,
		`event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}

`,
		`event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"summary"}}

`,
		`event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"opaque-signature"}}

`,
		`event: content_block_stop
data: {"type":"content_block_stop","index":0}

`,
		`event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"opaque-redacted-data"}}

`,
		`event: content_block_stop
data: {"type":"content_block_stop","index":1}

`,
		`event: content_block_start
data: {"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}

`,
		`event: content_block_delta
data: {"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"answer"}}

`,
		`event: content_block_stop
data: {"type":"content_block_stop","index":2}

`,
		`event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":12,"output_tokens_details":{"thinking_tokens":7}}}

`,
		`event: message_stop
data: {"type":"message_stop"}

`,
	}
	mock := &anthropicMock{nativeEvents: events}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()
	gw, _ := newAnthropicServer(t, srv.URL, []string{upstream.ProtocolAnthropic},
		entry("vendor/model:free", 1000, true, pool.StateAvailable))
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	body := `{"model":"auto","max_tokens":2048,"stream":true,"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"hi"}]}`
	resp, err := http.Post(public.URL+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read stream: %v", err)
	}
	if got, want := string(raw), strings.Join(events, ""); got != want {
		t.Fatalf("stream changed in transit:\n got: %s\nwant: %s", got, want)
	}
}

func TestMessagesNativeThinkingStreamIsIncremental(t *testing.T) {
	release := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()

	upstreamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/messages" {
			http.Error(w, "wrong path", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		_, _ = io.WriteString(w, `event: message_start
data: {"type":"message_start","message":{"id":"msg_thinking","type":"message","role":"assistant","model":"vendor/model:free","content":[],"usage":{"input_tokens":5,"output_tokens":0}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"first"}}

`)
		flusher.Flush()
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, `event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"opaque-signature"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}

event: message_stop
data: {"type":"message_stop"}

`)
		flusher.Flush()
	}))
	defer upstreamServer.Close()

	gw, _ := newAnthropicServer(t, upstreamServer.URL, []string{upstream.ProtocolAnthropic},
		entry("vendor/model:free", 1000, true, pool.StateAvailable))
	public := httptest.NewServer(gw.Routes())
	defer public.Close()
	client := &http.Client{Timeout: 2 * time.Second}
	body := `{"model":"auto","max_tokens":2048,"stream":true,"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"hi"}]}`
	resp, err := client.Post(public.URL+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()

	reader := bufio.NewReader(resp.Body)
	var prefix strings.Builder
	for !strings.Contains(prefix.String(), `"thinking_delta"`) {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read before releasing upstream: %v; received %q", err, prefix.String())
		}
		prefix.WriteString(line)
	}
	close(release)
	released = true
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read remainder: %v", err)
	}
	stream := prefix.String() + string(rest)
	if !strings.Contains(stream, `"signature_delta"`) || !strings.Contains(stream, `"opaque-signature"`) {
		t.Fatalf("stream = %q, want the signature delta", stream)
	}
	if !strings.Contains(stream, "event: message_stop") {
		t.Fatalf("stream = %q, want message_stop", stream)
	}
}

// TestMessagesValidationUsesAnthropicEnvelope covers FR-6.8 for the new entry.
func TestMessagesValidationUsesAnthropicEnvelope(t *testing.T) {
	gw, _ := newAnthropicServer(t, "http://127.0.0.1:1", []string{upstream.ProtocolOpenAI})
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	tests := []struct {
		name string
		body string
		want string
	}{
		{"no max tokens", `{"model":"auto","messages":[{"role":"user","content":"hi"}]}`, "max_tokens"},
		{
			"unknown thinking type",
			`{"model":"auto","max_tokens":2048,"thinking":{"type":"bogus"},"messages":[{"role":"user","content":"hi"}]}`,
			"thinking.type",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := http.Post(public.URL+"/v1/messages", "application/json", strings.NewReader(tc.body))
			if err != nil {
				t.Fatalf("post: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", resp.StatusCode)
			}
			var e anthropic.Error
			if err := json.NewDecoder(resp.Body).Decode(&e); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if e.Type != "error" || e.Error.Type != "invalid_request_error" {
				t.Fatalf("error = %+v, want the Anthropic envelope", e)
			}
			if !strings.Contains(e.Error.Message, tc.want) {
				t.Errorf("message = %q, want it to name %s", e.Error.Message, tc.want)
			}
		})
	}
}

// TestMessagesNoModelUsesAnthropicEnvelope covers the 503 path.
func TestMessagesNoModelUsesAnthropicEnvelope(t *testing.T) {
	gw, _ := newAnthropicServer(t, "http://127.0.0.1:1", []string{upstream.ProtocolOpenAI})
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	resp, err := http.Post(public.URL+"/v1/messages", "application/json", strings.NewReader(anthropicBody))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", resp.StatusCode)
	}
	var e anthropic.Error
	if err := json.NewDecoder(resp.Body).Decode(&e); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if e.Error.Type != "api_error" {
		t.Fatalf("error type = %q, want api_error", e.Error.Type)
	}
}

// TestOpenAIClientWithAnthropicOnlySource covers the reverse translation path.
func TestOpenAIClientWithAnthropicOnlySource(t *testing.T) {
	mock := &anthropicMock{}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	gw, _ := newAnthropicServer(t, srv.URL, []string{upstream.ProtocolAnthropic},
		entry("vendor/model:free", 1000, true, pool.StateAvailable))
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	body := `{"model":"auto","messages":[{"role":"system","content":"be terse"},{"role":"user","content":"hi"}]}`
	resp, err := http.Post(public.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()

	if mock.gotPath != "/messages" {
		t.Fatalf("upstream path = %q, want /messages (translated)", mock.gotPath)
	}
	var sent map[string]any
	if err := json.Unmarshal(mock.gotBody, &sent); err != nil {
		t.Fatalf("upstream body: %v", err)
	}
	if sent["system"] != "be terse" {
		t.Errorf("system = %v, want the system message lifted to the top level", sent["system"])
	}
	if sent["max_tokens"].(float64) <= 0 {
		t.Error("max_tokens must be filled in: Anthropic requires it")
	}

	var got struct {
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Object != "chat.completion" {
		t.Errorf("object = %q", got.Object)
	}
	if len(got.Choices) != 1 || got.Choices[0].Message.Content != "native reply" {
		t.Fatalf("choices = %+v, want the translated native reply", got.Choices)
	}
	if got.Choices[0].FinishReason != "stop" {
		t.Errorf("finish_reason = %q, want stop", got.Choices[0].FinishReason)
	}
	if got.Usage.PromptTokens != 5 || got.Usage.CompletionTokens != 3 || got.Usage.TotalTokens != 8 {
		t.Errorf("usage = %+v, want 5/3/8", got.Usage)
	}
}

// TestOpenAIClientStreamingFromAnthropicSource covers the reverse SSE mapping.
func TestOpenAIClientStreamingFromAnthropicSource(t *testing.T) {
	mock := &anthropicMock{}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	gw, _ := newAnthropicServer(t, srv.URL, []string{upstream.ProtocolAnthropic},
		entry("vendor/model:free", 1000, true, pool.StateAvailable))
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	body := `{"model":"auto","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	resp, err := http.Post(public.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	text := string(raw)
	if !strings.Contains(text, `"object":"chat.completion.chunk"`) {
		t.Fatalf("stream = %q, want OpenAI chunks", text)
	}
	if !strings.Contains(text, "native") {
		t.Errorf("stream = %q, want the translated text", text)
	}
	if !strings.HasSuffix(strings.TrimSpace(text), "data: [DONE]") {
		t.Errorf("stream does not end with [DONE]: %q", text)
	}
	if !strings.Contains(text, `"finish_reason":"stop"`) {
		t.Errorf("stream is missing the terminal finish_reason: %q", text)
	}
}

// --- helpers ---

type sseLine struct {
	name string
	data string
}

func readSSE(t *testing.T, r io.Reader) []sseLine {
	t.Helper()
	var out []sseLine
	br := bufio.NewReader(r)
	var current sseLine
	for {
		line, err := br.ReadString('\n')
		if err != nil && line == "" {
			break
		}
		trimmed := strings.TrimRight(line, "\r\n")
		switch {
		case strings.HasPrefix(trimmed, "event: "):
			current.name = strings.TrimPrefix(trimmed, "event: ")
		case strings.HasPrefix(trimmed, "data: "):
			current.data = strings.TrimPrefix(trimmed, "data: ")
		case trimmed == "":
			if current.name != "" || current.data != "" {
				out = append(out, current)
				current = sseLine{}
			}
		}
		if err != nil {
			break
		}
	}
	if current.name != "" || current.data != "" {
		out = append(out, current)
	}
	return out
}
