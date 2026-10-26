package translate

import (
	"encoding/json"
	"io"
	"strings"
	"testing"

	"llm-api-gateway/internal/anthropic"
	"llm-api-gateway/internal/sse"
)

// feedOpenAI runs an OpenAI SSE stream through the converter and returns the
// Anthropic events as (name, data) pairs.
func feedOpenAI(t *testing.T, stream string) []sse.Event {
	t.Helper()
	r := sse.NewReader(strings.NewReader(stream))
	conv := NewO2AStream("msg_test", "vendor/model")
	var events []sse.Event
	for {
		ev, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("reading stream: %v", err)
		}
		if IsDone(ev.Data) {
			break
		}
		if ev.Data == "" {
			continue
		}
		var chunk OpenAIStreamChunk
		if err := json.Unmarshal([]byte(ev.Data), &chunk); err != nil {
			t.Fatalf("decoding chunk %q: %v", ev.Data, err)
		}
		events = append(events, conv.Handle(chunk)...)
	}
	return append(events, conv.Finish()...)
}

func eventNames(events []sse.Event) []string {
	out := make([]string, len(events))
	for i, ev := range events {
		out[i] = ev.Name
	}
	return out
}

func findEvents(events []sse.Event, name string) []string {
	var out []string
	for _, ev := range events {
		if ev.Name == name {
			out = append(out, ev.Data)
		}
	}
	return out
}

// TestOpenAITextStreamBecomesAnthropicEvents is the core of FR-6.7.
func TestOpenAITextStreamBecomesAnthropicEvents(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"c1","model":"vendor/model","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"Hel"},"finish_reason":null}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":null}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`data: {"id":"c1","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":2,"total_tokens":9}}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"

	events := feedOpenAI(t, stream)

	names := eventNames(events)
	want := []string{
		"message_start",
		"content_block_start",
		"content_block_delta",
		"content_block_delta",
		"content_block_stop",
		"message_delta",
		"message_stop",
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("event sequence = %v, want %v", names, want)
	}

	// message_start must carry the envelope clients expect.
	var start map[string]any
	if err := json.Unmarshal([]byte(findEvents(events, "message_start")[0]), &start); err != nil {
		t.Fatalf("message_start: %v", err)
	}
	message := start["message"].(map[string]any)
	if message["role"] != "assistant" || message["type"] != "message" || message["model"] != "vendor/model" {
		t.Fatalf("message_start.message = %+v", message)
	}

	// The text deltas must reassemble to "Hello".
	var text strings.Builder
	for _, data := range findEvents(events, "content_block_delta") {
		var d struct {
			Index int `json:"index"`
			Delta struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"delta"`
		}
		if err := json.Unmarshal([]byte(data), &d); err != nil {
			t.Fatalf("delta: %v", err)
		}
		if d.Delta.Type != "text_delta" {
			t.Fatalf("delta type = %q", d.Delta.Type)
		}
		if d.Index != 0 {
			t.Fatalf("delta index = %d, want 0", d.Index)
		}
		text.WriteString(d.Delta.Text)
	}
	if text.String() != "Hello" {
		t.Fatalf("reassembled text = %q, want %q", text.String(), "Hello")
	}

	// Usage and stop reason arrive on message_delta.
	var delta map[string]any
	if err := json.Unmarshal([]byte(findEvents(events, "message_delta")[0]), &delta); err != nil {
		t.Fatalf("message_delta: %v", err)
	}
	d := delta["delta"].(map[string]any)
	if d["stop_reason"] != anthropic.StopEndTurn {
		t.Fatalf("stop_reason = %v, want end_turn", d["stop_reason"])
	}
	usage := delta["usage"].(map[string]any)
	if usage["input_tokens"].(float64) != 7 || usage["output_tokens"].(float64) != 2 {
		t.Fatalf("usage = %+v, want the upstream token counts", usage)
	}
}

// TestOpenAIToolStreamBecomesAnthropicEvents checks the streaming tool path,
// where arguments arrive as fragments.
func TestOpenAIToolStreamBecomesAnthropicEvents(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"c2","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"let me check"},"finish_reason":null}]}`,
		`data: {"id":"c2","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":""}}]},"finish_reason":null}]}`,
		`data: {"id":"c2","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":"}}]},"finish_reason":null}]}`,
		`data: {"id":"c2","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Paris\"}"}}]},"finish_reason":null}]}`,
		`data: {"id":"c2","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"

	events := feedOpenAI(t, stream)

	// text block (0) then tool block (1)
	var starts []struct {
		Index        int `json:"index"`
		ContentBlock struct {
			Type  string          `json:"type"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content_block"`
	}
	for _, data := range findEvents(events, "content_block_start") {
		var s struct {
			Index        int `json:"index"`
			ContentBlock struct {
				Type  string          `json:"type"`
				ID    string          `json:"id"`
				Name  string          `json:"name"`
				Input json.RawMessage `json:"input"`
			} `json:"content_block"`
		}
		if err := json.Unmarshal([]byte(data), &s); err != nil {
			t.Fatalf("content_block_start: %v", err)
		}
		starts = append(starts, s)
	}
	if len(starts) != 2 {
		t.Fatalf("block starts = %+v, want a text block and a tool block", starts)
	}
	if starts[0].ContentBlock.Type != "text" || starts[0].Index != 0 {
		t.Fatalf("first block = %+v", starts[0])
	}
	if starts[1].ContentBlock.Type != "tool_use" || starts[1].ContentBlock.Name != "get_weather" {
		t.Fatalf("tool block = %+v", starts[1])
	}
	if starts[1].ContentBlock.ID != "call_1" || starts[1].Index != 1 {
		t.Fatalf("tool block id/index = %+v", starts[1])
	}

	// The argument fragments must carry the tool block's index and reassemble.
	var fragments strings.Builder
	for _, data := range findEvents(events, "content_block_delta") {
		var d struct {
			Index int `json:"index"`
			Delta struct {
				Type        string `json:"type"`
				PartialJSON string `json:"partial_json"`
			} `json:"delta"`
		}
		if err := json.Unmarshal([]byte(data), &d); err != nil {
			t.Fatalf("delta: %v", err)
		}
		if d.Delta.Type == "input_json_delta" {
			if d.Index != 1 {
				t.Fatalf("input_json_delta index = %d, want 1", d.Index)
			}
			fragments.WriteString(d.Delta.PartialJSON)
		}
	}
	if fragments.String() != `{"city":"Paris"}` {
		t.Fatalf("reassembled arguments = %q", fragments.String())
	}

	// Both blocks must be closed before the stream ends.
	if got := len(findEvents(events, "content_block_stop")); got != 2 {
		t.Fatalf("content_block_stop count = %d, want 2", got)
	}
	var delta map[string]any
	if err := json.Unmarshal([]byte(findEvents(events, "message_delta")[0]), &delta); err != nil {
		t.Fatalf("message_delta: %v", err)
	}
	if got := delta["delta"].(map[string]any)["stop_reason"]; got != anthropic.StopToolUse {
		t.Fatalf("stop_reason = %v, want tool_use", got)
	}
}

func TestOpenAIStreamWithoutDoneStillTerminates(t *testing.T) {
	stream := `data: {"id":"c3","model":"m","choices":[{"index":0,"delta":{"content":"partial"},"finish_reason":null}]}` + "\n\n"
	events := feedOpenAI(t, stream)
	names := eventNames(events)
	last := names[len(names)-1]
	if last != "message_stop" {
		t.Fatalf("last event = %q, want message_stop (Finish must close the stream)", last)
	}
}

func TestOpenAIChunkWithNoChoicesOnlyStartsWithMessage(t *testing.T) {
	conv := NewO2AStream("msg_x", "m")
	events := conv.Handle(OpenAIStreamChunk{ID: "c", Choices: nil})
	if len(events) != 1 || events[0].Name != "message_start" {
		t.Fatalf("events = %v, want just message_start", eventNames(events))
	}
	// Finish stays idempotent.
	conv.Finish()
	if extra := conv.Finish(); len(extra) != 0 {
		t.Fatalf("second Finish emitted %d events, want 0", len(extra))
	}
}

// TestA2OStreamRoundTrip drives the reverse converter with Anthropic events.
func TestA2OStreamRoundTrip(t *testing.T) {
	events := []sse.Event{
		{Name: "message_start", Data: `{"type":"message_start","message":{"id":"msg_1","model":"claude-x","usage":{"input_tokens":9,"output_tokens":0}}}`},
		{Name: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
		{Name: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi"}}`},
		{Name: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" there"}}`},
		{Name: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
		{Name: "content_block_start", Data: `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_9","name":"f","input":{}}}`},
		{Name: "content_block_delta", Data: `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"a\":"}}`},
		{Name: "content_block_delta", Data: `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"1}"}}`},
		{Name: "content_block_stop", Data: `{"type":"content_block_stop","index":1}`},
		{Name: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":12}}`},
		{Name: "message_stop", Data: `{"type":"message_stop"}`},
	}

	conv := NewA2OStream("", "")
	var chunks []OpenAIStreamChunk
	for _, ev := range events {
		chunks = append(chunks, conv.Handle(ev)...)
	}
	if extra := conv.Finish(); len(extra) != 0 {
		t.Fatalf("Finish emitted %d extra chunks after message_stop, want 0", len(extra))
	}

	var text strings.Builder
	var argFragments strings.Builder
	sawRole, sawToolName := false, false
	for _, c := range chunks {
		if len(c.Choices) == 0 || c.Choices[0].Delta == nil {
			continue
		}
		d := c.Choices[0].Delta
		if d.Role == "assistant" {
			sawRole = true
		}
		if s, ok := d.Content.(string); ok {
			text.WriteString(s)
		}
		for _, call := range d.ToolCalls {
			if call.Function.Name == "f" {
				sawToolName = true
			}
			argFragments.WriteString(call.Function.Arguments)
		}
	}
	if !sawRole {
		t.Error("no chunk carried delta.role, which OpenAI clients expect first")
	}
	if text.String() != "Hi there" {
		t.Errorf("text = %q, want %q", text.String(), "Hi there")
	}
	if !sawToolName {
		t.Error("the tool name never reached the OpenAI stream")
	}
	if argFragments.String() != `{"a":1}` {
		t.Errorf("arguments = %q", argFragments.String())
	}

	final := chunks[len(chunks)-1]
	if final.Choices[0].FinishReason != "tool_calls" {
		t.Errorf("finish_reason = %q, want tool_calls", final.Choices[0].FinishReason)
	}
	if final.Usage == nil || final.Usage.PromptTokens != 9 || final.Usage.CompletionTokens != 12 {
		t.Fatalf("final usage = %+v, want 9/12", final.Usage)
	}
	if final.Model != "claude-x" {
		t.Errorf("model = %q, want it taken from message_start", final.Model)
	}
}

func TestA2OStreamPingIsIgnored(t *testing.T) {
	conv := NewA2OStream("x", "m")
	if chunks := conv.Handle(sse.Event{Name: "ping", Data: `{"type":"ping"}`}); len(chunks) != 0 {
		t.Fatalf("ping produced %d chunks, want 0", len(chunks))
	}
}

func TestA2OStreamErrorEventBecomesContent(t *testing.T) {
	conv := NewA2OStream("x", "m")
	chunks := conv.Handle(sse.Event{
		Name: "error",
		Data: `{"type":"error","error":{"type":"overloaded_error","message":"try later"}}`,
	})
	var text strings.Builder
	for _, c := range chunks {
		if len(c.Choices) > 0 && c.Choices[0].Delta != nil {
			if s, ok := c.Choices[0].Delta.Content.(string); ok {
				text.WriteString(s)
			}
		}
	}
	if !strings.Contains(text.String(), "try later") {
		t.Fatalf("error text = %q, want the upstream message surfaced", text.String())
	}
	// A truncated stream must still be closed for the client.
	if extra := conv.Finish(); len(extra) != 0 {
		t.Fatalf("Finish after an error emitted %d chunks, want 0", len(extra))
	}
}

func TestFinishReasonMapping(t *testing.T) {
	cases := map[string]string{
		"stop":           anthropic.StopEndTurn,
		"length":         anthropic.StopMaxTokens,
		"tool_calls":     anthropic.StopToolUse,
		"function_call":  anthropic.StopToolUse,
		"content_filter": anthropic.StopRefusal,
	}
	for in, want := range cases {
		if got := finishReasonToStopReason(in); got != want {
			t.Errorf("finishReasonToStopReason(%q) = %q, want %q", in, got, want)
		}
	}
	reverse := map[string]string{
		"end_turn":      "stop",
		"stop_sequence": "stop",
		"max_tokens":    "length",
		"tool_use":      "tool_calls",
		"refusal":       "content_filter",
	}
	for in, want := range reverse {
		if got := stopReasonToFinishReason(in); got != want {
			t.Errorf("stopReasonToFinishReason(%q) = %q, want %q", in, got, want)
		}
	}
}
