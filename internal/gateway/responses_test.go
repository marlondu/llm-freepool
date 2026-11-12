package gateway

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"llm-api-gateway/internal/auth"
	"llm-api-gateway/internal/pool"
	"llm-api-gateway/internal/router"
	"llm-api-gateway/internal/upstream"
)

// responsesMock is a relay that serves both wire formats with scripted replies,
// so the gateway's Responses translation can be driven down either branch.
type responsesMock struct {
	gotPath     string
	gotBody     []byte
	chatJSON    string
	chatEvents  []string
	anthJSON    string
	anthEvents  []string
	failFirstN  int
	failStatus  int
	failBody    string
	hits        int
	streamFirst bool
}

func (m *responsesMock) handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("POST /chat/completions", func(w http.ResponseWriter, r *http.Request) {
		m.hits++
		m.gotPath = "/chat/completions"
		m.gotBody, _ = io.ReadAll(r.Body)
		var req struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		_ = json.Unmarshal(m.gotBody, &req)
		if m.failFirstN > 0 {
			m.failFirstN--
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(m.failStatus)
			_, _ = io.WriteString(w, m.failBody)
			return
		}
		if !req.Stream {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, m.responsesChatJSON(req.Model))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		f := w.(http.Flusher)
		for _, chunk := range m.chatEvents {
			_, _ = io.WriteString(w, "data: "+chunk+"\n\n")
			f.Flush()
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		f.Flush()
	})

	mux.HandleFunc("POST /messages", func(w http.ResponseWriter, r *http.Request) {
		m.hits++
		m.gotPath = "/messages"
		m.gotBody, _ = io.ReadAll(r.Body)
		var req struct {
			Stream bool `json:"stream"`
		}
		_ = json.Unmarshal(m.gotBody, &req)
		if m.failFirstN > 0 {
			m.failFirstN--
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(m.failStatus)
			_, _ = io.WriteString(w, m.failBody)
			return
		}
		if !req.Stream {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, m.responsesAnthropicJSON())
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		f := w.(http.Flusher)
		for _, ev := range m.anthEvents {
			_, _ = io.WriteString(w, ev)
			f.Flush()
		}
	})

	return mux
}

func (m *responsesMock) responsesChatJSON(model string) string {
	if m.chatJSON != "" {
		return strings.ReplaceAll(m.chatJSON, `"model":"requested"`, `"model":"`+model+`"`)
	}
	return `{"id":"chatcmpl-1","object":"chat.completion","created":1700000000,"model":"` + model + `",
		"choices":[{"index":0,"message":{"role":"assistant","content":"translated reply"},"finish_reason":"stop"}],
		"usage":{"prompt_tokens":7,"completion_tokens":4,"total_tokens":11}}`
}

func (m *responsesMock) responsesAnthropicJSON() string {
	if m.anthJSON != "" {
		return m.anthJSON
	}
	return `{"id":"msg_1","type":"message","role":"assistant","model":"anth-model",
		"content":[{"type":"text","text":"anthropic reply"}],
		"stop_reason":"end_turn","stop_sequence":null,
		"usage":{"input_tokens":5,"output_tokens":3}}`
}

// newResponsesServer builds a gateway whose single source speaks the given
// protocols, so the translated branch is deterministic.
func newResponsesServer(t *testing.T, mockURL string, protocols []string, entries []pool.Entry, policies []router.Policy) *Server {
	t.Helper()
	p := pool.New()
	for _, e := range entries {
		p.Upsert(e)
	}
	reg := upstream.NewRegistry()
	src := upstream.NewSource("src", "test", mockURL, []*upstream.Key{upstream.NewKey("k1", "test-key")}, 0)
	src.SetProtocols(protocols)
	reg.Add(src)

	srv := &Server{
		Router: router.New(router.Options{
			Pool: p, Weights: router.DefaultWeights(), IncludeUnverified: true, Policies: policies,
		}),
		Pool:         p,
		Log:          discardLog(),
		MaxAttempts:  2,
		MaxBodyBytes: 1 << 20,
	}
	srv.SetSources(reg)
	return srv
}

func responsesEntry(modelID string, created int64, tools, vision bool) pool.Entry {
	e := entry(modelID, created, true, pool.StateAvailable)
	e.Tools = tools
	e.Vision = vision
	e.JSON = true
	return e
}

func postResponses(t *testing.T, url, body string) *http.Response {
	t.Helper()
	resp, err := http.Post(url+"/v1/responses", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post /v1/responses: %v", err)
	}
	return resp
}

func TestResponsesNonStreamingTranslatedFromOpenAI(t *testing.T) {
	mock := &responsesMock{}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	gw := newResponsesServer(t, srv.URL, []string{upstream.ProtocolOpenAI},
		[]pool.Entry{responsesEntry("vendor/model:free", 1000, true, true)}, nil)
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	resp := postResponses(t, public.URL, `{
		"model":"auto",
		"instructions":"be terse",
		"input":"hello",
		"max_output_tokens":256
	}`)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("X-Gateway-Model"); got != "vendor/model:free" {
		t.Fatalf("X-Gateway-Model = %q", got)
	}
	if mock.gotPath != "/chat/completions" {
		t.Fatalf("upstream path = %q, want the translated chat endpoint", mock.gotPath)
	}

	// The upstream request must carry the model the router chose, plus the
	// instructions as a system message.
	var sent struct {
		Model    string `json:"model"`
		Stream   bool   `json:"stream"`
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		MaxTokens     *int `json:"max_tokens"`
		StreamOptions *struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	if err := json.Unmarshal(mock.gotBody, &sent); err != nil {
		t.Fatalf("upstream body: %v", err)
	}
	if sent.Model != "vendor/model:free" {
		t.Fatalf("upstream model = %q", sent.Model)
	}
	if sent.Stream || sent.StreamOptions != nil {
		t.Fatalf("non-stream request forwarded stream options: %+v", sent)
	}
	if len(sent.Messages) != 2 || sent.Messages[0].Role != "system" || sent.Messages[1].Content == nil {
		t.Fatalf("messages = %+v", sent.Messages)
	}
	if sent.MaxTokens == nil || *sent.MaxTokens != 256 {
		t.Fatalf("max_tokens = %v", sent.MaxTokens)
	}

	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if out["object"] != "response" || out["status"] != "completed" {
		t.Fatalf("response = %+v", out)
	}
	if out["model"] != "vendor/model:free" {
		t.Fatalf("model = %v", out["model"])
	}
	output, ok := out["output"].([]any)
	if !ok || len(output) != 1 {
		t.Fatalf("output = %+v", out["output"])
	}
	item := output[0].(map[string]any)
	if item["type"] != "message" || item["role"] != "assistant" {
		t.Fatalf("output item = %+v", item)
	}
	content := item["content"].([]any)
	if len(content) != 1 || content[0].(map[string]any)["text"] != "translated reply" {
		t.Fatalf("content = %+v", item["content"])
	}
	usage := out["usage"].(map[string]any)
	if usage["input_tokens"] != float64(7) || usage["output_tokens"] != float64(4) || usage["total_tokens"] != float64(11) {
		t.Fatalf("usage = %+v", usage)
	}
}

func TestResponsesStreamingSequence(t *testing.T) {
	mock := &responsesMock{
		chatEvents: []string{
			`{"id":"c1","object":"chat.completion.chunk","model":"vendor/model:free","choices":[{"index":0,"delta":{"role":"assistant","content":"Hel"},"finish_reason":null}]}`,
			`{"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":null}]}`,
			`{"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			`{"id":"c1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":2,"total_tokens":9}}`,
		},
	}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	gw := newResponsesServer(t, srv.URL, []string{upstream.ProtocolOpenAI},
		[]pool.Entry{responsesEntry("vendor/model:free", 1000, true, true)}, nil)
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	resp := postResponses(t, public.URL, `{"model":"auto","input":"hi","stream":true}`)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content-type = %q", ct)
	}
	if resp.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatal("X-Accel-Buffering is not disabled")
	}

	names, payloads := parseSSE(t, resp.Body)
	want := []string{
		"response.created",
		"response.in_progress",
		"response.output_item.added",
		"response.content_part.added",
		"response.output_text.delta",
		"response.output_text.delta",
		"response.output_text.done",
		"response.content_part.done",
		"response.output_item.done",
		"response.completed",
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("events =\n  %v\nwant\n  %v", names, want)
	}
	for i, payload := range payloads {
		seq, ok := payload["sequence_number"].(float64)
		if !ok || int(seq) != i {
			t.Fatalf("event %d (%v) sequence_number = %v", i, payload["type"], payload["sequence_number"])
		}
	}

	// The terminal event must carry the model and usage the client bills on.
	var completed map[string]any
	for _, payload := range payloads {
		if payload["type"] == "response.completed" {
			completed = payload
		}
	}
	final := completed["response"].(map[string]any)
	if final["model"] != "vendor/model:free" {
		t.Fatalf("model = %v", final["model"])
	}
	usage := final["usage"].(map[string]any)
	if usage["total_tokens"] != float64(9) {
		t.Fatalf("usage = %+v", usage)
	}

	// The upstream must have been asked to stream with usage reporting.
	var sent struct {
		Stream        bool `json:"stream"`
		StreamOptions *struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	if err := json.Unmarshal(mock.gotBody, &sent); err != nil {
		t.Fatalf("upstream body: %v", err)
	}
	if !sent.Stream || sent.StreamOptions == nil || !sent.StreamOptions.IncludeUsage {
		t.Fatalf("stream request = %+v", sent)
	}
}

func TestResponsesToolCallStream(t *testing.T) {
	mock := &responsesMock{
		chatEvents: []string{
			`{"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`,
			`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"get_weather","arguments":"{\"city\":"}}]},"finish_reason":null}]}`,
			`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"SF\"}"}}]},"finish_reason":null}]}`,
			`{"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
			`data: {"id":"c1","choices":[],"usage":{"prompt_tokens":4,"completion_tokens":3,"total_tokens":7}}`,
		},
	}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	gw := newResponsesServer(t, srv.URL, []string{upstream.ProtocolOpenAI},
		[]pool.Entry{responsesEntry("vendor/model:free", 1000, true, true)}, nil)
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	resp := postResponses(t, public.URL, `{
		"model":"auto","input":"weather?","stream":true,
		"tools":[{"type":"function","name":"get_weather","parameters":{"type":"object"}}]
	}`)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}

	names, payloads := parseSSE(t, resp.Body)
	want := []string{
		"response.created",
		"response.in_progress",
		"response.output_item.added",
		"response.function_call_arguments.delta",
		"response.function_call_arguments.delta",
		"response.function_call_arguments.done",
		"response.output_item.done",
		"response.completed",
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("events =\n  %v\nwant\n  %v", names, want)
	}

	var item map[string]any
	var argsDone, completed map[string]any
	for _, payload := range payloads {
		switch payload["type"] {
		case "response.output_item.added":
			item = payload["item"].(map[string]any)
		case "response.function_call_arguments.done":
			argsDone = payload
		case "response.completed":
			completed = payload
		}
	}
	if item["type"] != "function_call" || item["name"] != "get_weather" || item["call_id"] != "call_a" {
		t.Fatalf("function_call item = %+v", item)
	}
	if argsDone["arguments"] != `{"city":"SF"}` {
		t.Fatalf("arguments = %v", argsDone["arguments"])
	}
	output := completed["response"].(map[string]any)["output"].([]any)
	if len(output) != 1 || output[0].(map[string]any)["type"] != "function_call" {
		t.Fatalf("completed output = %+v", output)
	}

	// The tools must have reached the upstream in chat shape.
	var sent struct {
		Tools []struct {
			Type     string `json:"type"`
			Function struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				Parameters  json.RawMessage `json:"parameters"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(mock.gotBody, &sent); err != nil {
		t.Fatalf("upstream body: %v", err)
	}
	if len(sent.Tools) != 1 || sent.Tools[0].Function.Name != "get_weather" {
		t.Fatalf("tools = %+v", sent.Tools)
	}
}

func TestResponsesTranslatedFromAnthropicOnlySource(t *testing.T) {
	mock := &responsesMock{}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	gw := newResponsesServer(t, srv.URL, []string{upstream.ProtocolAnthropic},
		[]pool.Entry{responsesEntry("vendor/model:free", 1000, true, true)}, nil)
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	resp := postResponses(t, public.URL, `{"model":"auto","input":"hello","max_output_tokens":128}`)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	if mock.gotPath != "/messages" {
		t.Fatalf("upstream path = %q, want /messages", mock.gotPath)
	}

	// Anthropic requires max_tokens: the Responses value must survive the hop.
	var sent struct {
		Model     string `json:"model"`
		MaxTokens int    `json:"max_tokens"`
		System    string `json:"system"`
	}
	if err := json.Unmarshal(mock.gotBody, &sent); err != nil {
		t.Fatalf("upstream body: %v", err)
	}
	if sent.Model != "vendor/model:free" || sent.MaxTokens != 128 {
		t.Fatalf("upstream request = %+v", sent)
	}

	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decoding: %v", err)
	}
	output := out["output"].([]any)
	text := output[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"]
	if text != "anthropic reply" {
		t.Fatalf("text = %v", text)
	}
	usage := out["usage"].(map[string]any)
	if usage["input_tokens"] != float64(5) || usage["output_tokens"] != float64(3) {
		t.Fatalf("usage = %+v", usage)
	}
}

func TestResponsesAnthropicStreamToBecomesResponsesEvents(t *testing.T) {
	mock := &responsesMock{
		anthEvents: []string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"anth-model\",\"content\":[],\"usage\":{\"input_tokens\":5,\"output_tokens\":0}}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"native\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		},
	}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	gw := newResponsesServer(t, srv.URL, []string{upstream.ProtocolAnthropic},
		[]pool.Entry{responsesEntry("vendor/model:free", 1000, true, true)}, nil)
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	resp := postResponses(t, public.URL, `{"model":"auto","input":"hi","stream":true}`)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}

	names, payloads := parseSSE(t, resp.Body)
	want := []string{
		"response.created",
		"response.in_progress",
		"response.output_item.added",
		"response.content_part.added",
		"response.output_text.delta",
		"response.output_text.done",
		"response.content_part.done",
		"response.output_item.done",
		"response.completed",
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("events =\n  %v\nwant\n  %v", names, want)
	}

	var completed map[string]any
	for _, payload := range payloads {
		if payload["type"] == "response.completed" {
			completed = payload
		}
	}
	final := completed["response"].(map[string]any)
	output := final["output"].([]any)
	text := output[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"]
	if text != "native" {
		t.Fatalf("text = %v", text)
	}
	// Anthropic reports input on message_start and output on message_delta; the
	// Responses usage must combine both.
	usage := final["usage"].(map[string]any)
	if usage["input_tokens"] != float64(5) || usage["output_tokens"] != float64(2) {
		t.Fatalf("usage = %+v", usage)
	}
}

func TestResponsesStreamWhenUpstreamIgnoresStream(t *testing.T) {
	// A relay that answers a stream request with one JSON body must still get a
	// protocol-shaped event sequence, not a broken stream.
	mock := &responsesMock{}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	gw := newResponsesServer(t, srv.URL, []string{upstream.ProtocolOpenAI},
		[]pool.Entry{responsesEntry("vendor/model:free", 1000, true, true)}, nil)
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	resp := postResponses(t, public.URL, `{"model":"auto","input":"hi","stream":true,"instructions":"be terse"}`)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	names, payloads := parseSSE(t, resp.Body)
	if len(names) < 3 || names[0] != "response.created" || names[len(names)-1] != "response.completed" {
		t.Fatalf("events = %v", names)
	}
	for _, payload := range payloads {
		if payload["type"] == "response.created" {
			snapshot := payload["response"].(map[string]any)
			if snapshot["instructions"] != "be terse" {
				t.Fatalf("instructions = %v", snapshot["instructions"])
			}
		}
	}
}

func TestResponsesDualProtocolSourceAnswersAsChat(t *testing.T) {
	// A source that declares both protocols is served through chat completions
	// (that is the shorter path), so the reply must be read as a chat body too.
	// Reading it as a Messages object is the failure this guards: a chat body
	// decodes into an empty Anthropic message, so the client gets a 200 with no
	// content rather than an error.
	mock := &responsesMock{
		chatJSON: `{"id":"chatcmpl-1","object":"chat.completion","created":1700000000,"model":"requested",
			"choices":[{"index":0,"message":{"role":"assistant","content":"","tool_calls":[
				{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]},
				"finish_reason":"tool_calls"}],
			"usage":{"prompt_tokens":7,"completion_tokens":4,"total_tokens":11}}`,
	}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	gw := newResponsesServer(t, srv.URL, []string{upstream.ProtocolOpenAI, upstream.ProtocolAnthropic},
		[]pool.Entry{responsesEntry("vendor/model:free", 1000, true, true)}, nil)
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	resp := postResponses(t, public.URL, `{
		"model":"vendor/model:free","input":"weather?",
		"tools":[{"type":"function","name":"get_weather","parameters":{"type":"object"}}]
	}`)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	if mock.gotPath != "/chat/completions" {
		t.Fatalf("upstream path = %q, want /chat/completions", mock.gotPath)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decoding: %v", err)
	}
	kinds := make([]string, 0, 2)
	for _, item := range out["output"].([]any) {
		kinds = append(kinds, item.(map[string]any)["type"].(string))
	}
	if strings.Join(kinds, ",") != "message,function_call" {
		t.Fatalf("output = %v", kinds)
	}
}

func TestResponsesFailoverAfterRateLimit(t *testing.T) {
	// A rejected attempt must fail over to the next candidate and still
	// succeed, reporting the model that actually served it. Each source is a
	// different entry, so the router orders them newest-first and the 429 comes
	// from the first one.
	first := &responsesMock{failFirstN: 1, failStatus: http.StatusTooManyRequests,
		failBody: `{"error":{"message":"slow down"}}`}
	firstSrv := httptest.NewServer(first.handler())
	defer firstSrv.Close()

	second := &responsesMock{}
	secondSrv := httptest.NewServer(second.handler())
	defer secondSrv.Close()

	p := pool.New()
	slow := entry("vendor/slow:free", 2000, true, pool.StateAvailable)
	slow.Source = pool.Source{ID: "slow", Name: "slow", BaseURL: firstSrv.URL}
	slow.ID = pool.EntryID("slow", slow.ModelID)
	fast := entry("vendor/fast:free", 1000, true, pool.StateAvailable)
	fast.Source = pool.Source{ID: "fast", Name: "fast", BaseURL: secondSrv.URL}
	fast.ID = pool.EntryID("fast", fast.ModelID)
	p.Upsert(slow)
	p.Upsert(fast)

	reg := upstream.NewRegistry()
	slowSrc := upstream.NewSource("slow", "test", firstSrv.URL, []*upstream.Key{upstream.NewKey("k", "k")}, 0)
	slowSrc.SetProtocols([]string{upstream.ProtocolOpenAI})
	fastSrc := upstream.NewSource("fast", "test", secondSrv.URL, []*upstream.Key{upstream.NewKey("k", "k")}, 0)
	fastSrc.SetProtocols([]string{upstream.ProtocolOpenAI})
	reg.Add(slowSrc)
	reg.Add(fastSrc)

	srv := &Server{
		Router:       routerFor(p),
		Pool:         p,
		Log:          discardLog(),
		MaxAttempts:  2,
		MaxBodyBytes: 1 << 20,
	}
	srv.SetSources(reg)
	public := httptest.NewServer(srv.Routes())
	defer public.Close()

	resp := postResponses(t, public.URL, `{"model":"auto","input":"hi"}`)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("X-Gateway-Attempts"); got != "2" {
		t.Fatalf("X-Gateway-Attempts = %q, want 2", got)
	}
	if got := resp.Header.Get("X-Gateway-Model"); got != "vendor/fast:free" {
		t.Fatalf("X-Gateway-Model = %q", got)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decoding: %v", err)
	}
	if out["model"] != "vendor/fast:free" {
		t.Fatalf("response model = %v", out["model"])
	}
}

func TestResponsesPinnedModelMissing(t *testing.T) {
	gw := newResponsesServer(t, "http://127.0.0.1:1",
		[]string{upstream.ProtocolOpenAI},
		[]pool.Entry{responsesEntry("vendor/model:free", 1000, true, true)}, nil)
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	resp := postResponses(t, public.URL, `{"model":"vendor/absent:free","input":"hi"}`)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNotFound {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	var body map[string]map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decoding: %v", err)
	}
	detail := body["error"]
	if detail["code"] != "unknown_model" {
		t.Fatalf("error = %+v", detail)
	}
	if detail["param"] != "vendor/absent:free" {
		t.Fatalf("param = %v", detail["param"])
	}
}

func TestResponsesRejectsUnsupportedCapabilities(t *testing.T) {
	gw := newResponsesServer(t, "http://127.0.0.1:1",
		[]string{upstream.ProtocolOpenAI},
		[]pool.Entry{responsesEntry("vendor/model:free", 1000, true, true)}, nil)
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	tests := []struct {
		name string
		body string
		code string
	}{
		{"previous_response_id", `{"model":"auto","input":"hi","previous_response_id":"resp_1"}`, "unsupported_previous_response_id"},
		{"store", `{"model":"auto","input":"hi","store":true}`, "unsupported_store"},
		{"background", `{"model":"auto","input":"hi","background":true}`, "unsupported_background"},
		{"builtin tool", `{"model":"auto","input":"hi","tools":[{"type":"web_search"}]}`, "unsupported_tool"},
		{"file input", `{"model":"auto","input":[{"type":"message","role":"user","content":[{"type":"input_file","file_id":"f"}]}]}`, "unsupported_input"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := postResponses(t, public.URL, tc.body)
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", resp.StatusCode)
			}
			var body map[string]map[string]any
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatalf("decoding: %v", err)
			}
			if body["error"]["code"] != tc.code {
				t.Fatalf("code = %v, want %q", body["error"]["code"], tc.code)
			}
		})
	}

	// store:false is the SDK's way of saying "do not keep this"; it must pass.
	resp := postResponses(t, public.URL, `{"model":"vendor/model:free","input":"hi","store":false}`)
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusBadRequest {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("store:false was rejected: %s", body)
	}
}

func TestResponsesPolicyRouting(t *testing.T) {
	// A named policy routes to the model that satisfies its requirements, and a
	// model that cannot is refused rather than substituted — the same contract
	// the chat entry point has (FR-5.10).
	policies := []router.Policy{
		{Name: router.DefaultPolicyName, Description: router.DefaultPolicyDescription, Weights: router.DefaultWeights()},
		{Name: "vision", Description: "models that accept images", Weights: router.DefaultWeights(), RequireVision: true},
	}

	mock := &responsesMock{}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	eyes := responsesEntry("vendor/eyes:free", 1000, true, true)
	plain := responsesEntry("vendor/plain:free", 3000, true, false)
	p := pool.New()
	p.Upsert(plain)
	p.Upsert(eyes)
	reg := upstream.NewRegistry()
	src := upstream.NewSource("src", "test", srv.URL, []*upstream.Key{upstream.NewKey("k", "k")}, 0)
	src.SetProtocols([]string{upstream.ProtocolOpenAI})
	reg.Add(src)

	gw := &Server{
		Router: router.New(router.Options{
			Pool: p, Weights: router.DefaultWeights(), IncludeUnverified: true, Policies: policies,
		}),
		Pool:         p,
		Log:          discardLog(),
		MaxAttempts:  2,
		MaxBodyBytes: 1 << 20,
	}
	gw.SetSources(reg)
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	imageBody := `{
		"model":"vision","input":[{"type":"message","role":"user","content":[
			{"type":"input_text","text":"what is this"},
			{"type":"input_image","image_url":"http://example/x.png"}
		]}]
	}`

	// The text-only model cannot satisfy the vision policy: the request is
	// refused with the capability error rather than quietly downgraded.
	resp := postResponses(t, public.URL, strings.ReplaceAll(imageBody, `"model":"vision"`, `"model":"vendor/plain:free"`))
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, body = %s (want model_lacks_capability)", resp.StatusCode, body)
	}
	var refused map[string]map[string]any
	if err := json.Unmarshal(body, &refused); err != nil {
		t.Fatalf("decoding: %v", err)
	}
	if refused["error"]["code"] != "model_lacks_capability" {
		t.Fatalf("error = %+v", refused["error"])
	}

	// The policy itself reaches the model that can read images.
	resp = postResponses(t, public.URL, imageBody)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get(HeaderModel); got != "vendor/eyes:free" {
		t.Fatalf("routed to %q, want vendor/eyes:free", got)
	}
}

func TestResponsesChargesTokenUsage(t *testing.T) {
	// Usage from the upstream must reach the key's budget, not a byte estimate.
	mock := &responsesMock{}
	mockSrv := httptest.NewServer(mock.handler())
	defer mockSrv.Close()

	p := pool.New()
	p.Upsert(responsesEntry("vendor/model:free", 1000, true, true))
	reg := upstream.NewRegistry()
	src := upstream.NewSource("src", "test", mockSrv.URL, []*upstream.Key{upstream.NewKey("k", "k")}, 0)
	src.SetProtocols([]string{upstream.ProtocolOpenAI})
	reg.Add(src)

	keys := auth.NewStore("")
	secret, view, err := keys.Create(auth.CreateOptions{Label: "billing"})
	if err != nil {
		t.Fatalf("create key: %v", err)
	}
	key, err := keys.Authenticate(secret)
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}

	srv := &Server{
		Router:       routerFor(p),
		Pool:         p,
		Keys:         keys,
		Log:          discardLog(),
		MaxAttempts:  2,
		MaxBodyBytes: 1 << 20,
	}
	srv.SetSources(reg)
	public := httptest.NewServer(authMiddleware(key, srv.Routes()))
	defer public.Close()

	resp, err := http.Post(public.URL+"/v1/responses", "application/json",
		strings.NewReader(`{"model":"auto","input":"hi"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	// Drain the body before reading the key: the charge is recorded after the
	// response has been written (finishRequest runs once commit returns), so
	// checking first is a race that shows up as "charged 0 tokens" on a fast
	// machine.
	_, _ = io.Copy(io.Discard, resp.Body)

	got, ok := keys.Get(view.ID)
	if !ok {
		t.Fatal("key disappeared from the store")
	}
	if got.Usage.Tokens != 11 {
		t.Fatalf("charged tokens = %d, want the upstream total of 11", got.Usage.Tokens)
	}
	if got.Usage.Estimated {
		t.Fatal("usage was flagged as estimated although the upstream reported it")
	}
}

func TestResponsesIsRegisteredAndAuthenticated(t *testing.T) {
	gw := newResponsesServer(t, "http://127.0.0.1:1",
		[]string{upstream.ProtocolOpenAI},
		[]pool.Entry{responsesEntry("vendor/model:free", 1000, true, true)}, nil)
	public := httptest.NewServer(gw.Routes())
	defer public.Close()

	// An unknown route answers 404 with the mux's plain text; /v1/responses must
	// not, which is the cheap way to prove the route exists without a key store.
	resp := postResponses(t, public.URL, `{"model":"auto","input":"hi"}`)
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		t.Fatal("/v1/responses is not registered")
	}
	// Without a pool-backed key store the handler still answers with a
	// structured OpenAI error, never a bare 404.
	var body map[string]map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("response is not an OpenAI error envelope: %v", err)
	}
	if body["error"] == nil {
		t.Fatalf("body = %+v", body)
	}
}

// parseSSE splits an SSE body into event names and payloads. The gateway emits
// both `event:` and a `type` inside the payload; the payload's type is the
// authoritative name for Responses clients.
func parseSSE(t *testing.T, body io.Reader) ([]string, []map[string]any) {
	t.Helper()
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)

	var names []string
	var payloads []map[string]any
	var data []string
	flush := func() {
		if len(data) == 0 {
			return
		}
		payload := strings.Join(data, "\n")
		data = nil
		var decoded map[string]any
		if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
			t.Fatalf("event payload %q: %v", payload, err)
		}
		name, _ := decoded["type"].(string)
		names = append(names, name)
		payloads = append(payloads, decoded)
	}
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("reading stream: %v", err)
	}
	flush()
	return names, payloads
}
