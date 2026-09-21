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

	"llm-api-gateway/internal/anthropic"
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
	gotPath string
	gotBody []byte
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
		for _, ev := range []string{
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
		} {
			_, _ = io.WriteString(w, ev)
			f.Flush()
		}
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

// TestMessagesValidationUsesAnthropicEnvelope covers FR-6.8 for the new entry.
func TestMessagesValidationUsesAnthropicEnvelope(t *testing.T) {
	gw, _ := newAnthropicServer(t, "http://127.0.0.1:1", []string{upstream.ProtocolOpenAI})
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	body := `{"model":"auto","messages":[{"role":"user","content":"hi"}]}` // no max_tokens
	resp, err := http.Post(public.URL+"/v1/messages", "application/json", strings.NewReader(body))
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
	if !strings.Contains(e.Error.Message, "max_tokens") {
		t.Errorf("message = %q, want it to name max_tokens", e.Error.Message)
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
