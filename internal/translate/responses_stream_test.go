package translate

import (
	"encoding/json"
	"io"
	"strings"
	"testing"

	"llm-api-gateway/internal/responses"
	"llm-api-gateway/internal/sse"
)

// feedChatStream runs a chat-completions SSE stream through the Responses
// converter and returns the events as (name, data) pairs.
func feedChatStream(t *testing.T, stream string, opts ResponseOptions) []sse.Event {
	t.Helper()
	reader := sse.NewReader(strings.NewReader(stream))
	conv := NewO2RStream("", "vendor/model", opts)
	var events []sse.Event
	for {
		ev, err := reader.Next()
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

// decodeEvents unmarshals every event into a map for field assertions.
func decodeEvents(t *testing.T, events []sse.Event) []map[string]any {
	t.Helper()
	out := make([]map[string]any, 0, len(events))
	for _, ev := range events {
		var payload map[string]any
		if err := json.Unmarshal([]byte(ev.Data), &payload); err != nil {
			t.Fatalf("decoding %q: %v", ev.Data, err)
		}
		out = append(out, payload)
	}
	return out
}

// assertSequence checks the two structural invariants the SDK relies on:
// sequence numbers increase by one, and every event name matches its type.
func assertSequence(t *testing.T, events []sse.Event, payloads []map[string]any) {
	t.Helper()
	for i, ev := range events {
		if ev.Name == "" {
			t.Fatalf("event %d has no name", i)
		}
		if got, _ := payloads[i]["type"].(string); got != ev.Name {
			t.Fatalf("event %d: name %q but type %q", i, ev.Name, got)
		}
		seq, ok := payloads[i]["sequence_number"].(float64)
		if !ok {
			t.Fatalf("event %d (%s) has no sequence_number", i, ev.Name)
		}
		if int(seq) != i {
			t.Fatalf("event %d (%s) has sequence_number %v", i, ev.Name, seq)
		}
	}
}

func TestO2RStreamTextSequence(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"c1","model":"vendor/model","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"Hel"},"finish_reason":null}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":null}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`data: {"id":"c1","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":2,"total_tokens":9}}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"

	opts := ResponseToResponsesOptions(mustResponses(t, `{"model":"auto","input":"hi"}`), "vendor/model")
	events := feedChatStream(t, stream, opts)
	payloads := decodeEvents(t, events)
	assertSequence(t, events, payloads)

	wantNames := []string{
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
	gotNames := make([]string, len(events))
	for i, ev := range events {
		gotNames[i] = ev.Name
	}
	if strings.Join(gotNames, ",") != strings.Join(wantNames, ",") {
		t.Fatalf("event sequence =\n  %v\nwant\n  %v", gotNames, wantNames)
	}

	// The first event must carry a full response snapshot.
	snapshot, ok := payloads[0]["response"].(map[string]any)
	if !ok {
		t.Fatalf("response.created payload = %+v", payloads[0])
	}
	if snapshot["status"] != "in_progress" || snapshot["model"] != "vendor/model" {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	if snapshot["object"] != "response" {
		t.Fatalf("object = %v", snapshot["object"])
	}

	// Deltas reassemble to "Hello".
	var text strings.Builder
	for _, payload := range payloads {
		if payload["type"] == "response.output_text.delta" {
			text.WriteString(payload["delta"].(string))
		}
	}
	if text.String() != "Hello" {
		t.Fatalf("reassembled text = %q", text.String())
	}

	// The done event and the completed snapshot carry the full text and usage.
	var done map[string]any
	var completed map[string]any
	for _, payload := range payloads {
		switch payload["type"] {
		case "response.output_text.done":
			done = payload
		case "response.completed":
			completed = payload
		}
	}
	if done["text"] != "Hello" {
		t.Fatalf("output_text.done text = %v", done["text"])
	}
	final, ok := completed["response"].(map[string]any)
	if !ok {
		t.Fatalf("response.completed = %+v", completed)
	}
	usage, ok := final["usage"].(map[string]any)
	if !ok {
		t.Fatalf("usage = %+v", final["usage"])
	}
	if usage["input_tokens"] != float64(7) || usage["output_tokens"] != float64(2) || usage["total_tokens"] != float64(9) {
		t.Fatalf("usage = %+v", usage)
	}
	if usage["input_tokens_details"] == nil || usage["output_tokens_details"] == nil {
		t.Fatalf("usage details missing: %+v", usage)
	}
	output, ok := final["output"].([]any)
	if !ok || len(output) != 1 {
		t.Fatalf("completed output = %+v", final["output"])
	}
	message := output[0].(map[string]any)
	if message["type"] != "message" || message["role"] != "assistant" {
		t.Fatalf("output item = %+v", message)
	}
	content := message["content"].([]any)
	if len(content) != 1 || content[0].(map[string]any)["text"] != "Hello" {
		t.Fatalf("content = %+v", message["content"])
	}
}

func TestO2RStreamToolSequence(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"f","arguments":"{\"x\":"}}]},"finish_reason":null}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":null}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"

	events := feedChatStream(t, stream, ResponseOptions{})
	payloads := decodeEvents(t, events)
	assertSequence(t, events, payloads)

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
	got := make([]string, len(events))
	for i, ev := range events {
		got[i] = ev.Name
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("event sequence =\n  %v\nwant\n  %v", got, want)
	}

	var item map[string]any
	for _, payload := range payloads {
		if payload["type"] == "response.output_item.added" {
			item = payload["item"].(map[string]any)
		}
	}
	if item["type"] != "function_call" || item["call_id"] != "call_a" || item["name"] != "f" {
		t.Fatalf("function_call item = %+v", item)
	}
	if item["arguments"] != "" {
		t.Fatalf("initial arguments = %v, want empty", item["arguments"])
	}

	var done map[string]any
	var completed map[string]any
	for _, payload := range payloads {
		switch payload["type"] {
		case "response.function_call_arguments.done":
			done = payload
		case "response.completed":
			completed = payload
		}
	}
	if done["arguments"] != `{"x":1}` {
		t.Fatalf("arguments.done = %v", done["arguments"])
	}
	final := completed["response"].(map[string]any)
	output := final["output"].([]any)
	if len(output) != 1 {
		t.Fatalf("completed output = %+v", output)
	}
	call := output[0].(map[string]any)
	if call["type"] != "function_call" || call["arguments"] != `{"x":1}` {
		t.Fatalf("completed function_call = %+v", call)
	}
}

func TestO2RStreamParallelToolsAndText(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"checking"},"finish_reason":null}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"a","arguments":"{}"}}]},"finish_reason":null}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"b","arguments":"{\"k\":2}"}}]},"finish_reason":null}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"

	events := feedChatStream(t, stream, ResponseOptions{})
	payloads := decodeEvents(t, events)
	assertSequence(t, events, payloads)

	// output_index must be handed out in open order: text=0, a=1, b=2.
	type openedItem struct {
		kind  string
		index float64
	}
	opened := make([]openedItem, 0, 3)
	var completed map[string]any
	for _, payload := range payloads {
		switch payload["type"] {
		case "response.output_item.added":
			item := payload["item"].(map[string]any)
			opened = append(opened, openedItem{kind: item["type"].(string), index: payload["output_index"].(float64)})
		case "response.completed":
			completed = payload
		}
	}
	if len(opened) != 3 {
		t.Fatalf("opened items = %+v", opened)
	}
	if opened[0].kind != "message" || opened[0].index != 0 {
		t.Fatalf("first item = %+v, want the text message at index 0", opened[0])
	}
	if opened[1].index != 1 || opened[2].index != 2 {
		t.Fatalf("tool indices = %v, %v, want 1 and 2", opened[1].index, opened[2].index)
	}

	final := completed["response"].(map[string]any)
	output := final["output"].([]any)
	if len(output) != 3 {
		t.Fatalf("output = %+v", output)
	}
	if output[0].(map[string]any)["type"] != "message" {
		t.Fatalf("output[0] = %+v, want the text message first", output[0])
	}
	if output[1].(map[string]any)["name"] != "a" || output[2].(map[string]any)["name"] != "b" {
		t.Fatalf("tool order = %+v, %+v", output[1], output[2])
	}
}

// TestO2RStreamTextAfterTool pins the ordering rule: output_index reflects the
// order items were opened, and the completed snapshot lists them the same way.
func TestO2RStreamTextAfterTool(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"a","arguments":"{}"}}]},"finish_reason":null}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"done"},"finish_reason":null}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"

	events := feedChatStream(t, stream, ResponseOptions{})
	payloads := decodeEvents(t, events)
	assertSequence(t, events, payloads)

	var textIndex, toolIndex float64
	var textID, toolID string
	for _, payload := range payloads {
		if payload["type"] != "response.output_item.added" {
			continue
		}
		item := payload["item"].(map[string]any)
		switch item["type"] {
		case "message":
			textIndex = payload["output_index"].(float64)
			textID = item["id"].(string)
		case "function_call":
			toolIndex = payload["output_index"].(float64)
			toolID = item["id"].(string)
		}
	}
	if toolIndex >= textIndex {
		t.Fatalf("tool index %v must precede text index %v", toolIndex, textIndex)
	}
	if textID == toolID {
		t.Fatal("text and tool items share an id")
	}

	// The completed output follows the same order.
	var completed map[string]any
	for _, payload := range payloads {
		if payload["type"] == "response.completed" {
			completed = payload
		}
	}
	output := completed["response"].(map[string]any)["output"].([]any)
	if len(output) != 2 {
		t.Fatalf("output = %+v", output)
	}
	if output[0].(map[string]any)["type"] != "function_call" {
		t.Fatalf("output[0] = %+v, want the function call first", output[0])
	}
	if output[1].(map[string]any)["type"] != "message" {
		t.Fatalf("output[1] = %+v, want the message second", output[1])
	}
}

func TestO2RStreamEmptyStreamStillCompletes(t *testing.T) {
	// A relay that accepts stream=true but sends nothing must not leave the
	// client hanging: the gateway synthesises a well-formed empty response.
	events := feedChatStream(t, "", ResponseOptions{})
	payloads := decodeEvents(t, events)
	assertSequence(t, events, payloads)

	var completed map[string]any
	for _, payload := range payloads {
		if payload["type"] == "response.completed" {
			completed = payload
		}
	}
	if completed == nil {
		t.Fatal("no response.completed")
	}
	final := completed["response"].(map[string]any)
	if final["status"] != "completed" {
		t.Fatalf("status = %v", final["status"])
	}
	if final["output"] == nil {
		t.Fatal("output = nil")
	}
}

func TestO2RStreamUsageOnlyChunk(t *testing.T) {
	// Usage often arrives in a final chunk with no choices; it must not open a
	// second response.
	stream := strings.Join([]string{
		`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`,
		`data: {"id":"c1","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"

	events := feedChatStream(t, stream, ResponseOptions{})
	payloads := decodeEvents(t, events)
	assertSequence(t, events, payloads)

	created := 0
	for _, payload := range payloads {
		if payload["type"] == "response.created" {
			created++
		}
	}
	if created != 1 {
		t.Fatalf("response.created count = %d", created)
	}
}

func TestO2RStreamLengthIsIncomplete(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"par"},"finish_reason":"length"}]}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"

	events := feedChatStream(t, stream, ResponseOptions{})
	var completed map[string]any
	for _, payload := range decodeEvents(t, events) {
		if payload["type"] == "response.completed" {
			completed = payload
		}
	}
	final := completed["response"].(map[string]any)
	if final["status"] != "incomplete" {
		t.Fatalf("status = %v", final["status"])
	}
	details := final["incomplete_details"].(map[string]any)
	if details["reason"] != "max_output_tokens" {
		t.Fatalf("incomplete_details = %+v", details)
	}
}

func TestStreamFromChatResponse(t *testing.T) {
	chat := OpenAIResponse{
		ID: "chatcmpl-json", Created: 1700000000, Model: "vendor/model",
		Choices: []Choice{{Index: 0, Message: &OpenAIMessage{
			Role:      "assistant",
			Content:   "hello",
			ToolCalls: []OpenAIToolCall{{ID: "call_1", Type: "function", Function: OpenAIFunctionCall{Name: "f", Arguments: "{}"}}},
		}, FinishReason: "tool_calls"}},
		Usage: &Usage{PromptTokens: 5, CompletionTokens: 3, TotalTokens: 8},
	}
	events := StreamFromChatResponse(chat, ResponseOptions{})
	payloads := decodeEvents(t, events)
	assertSequence(t, events, payloads)

	var completed map[string]any
	for _, payload := range payloads {
		if payload["type"] == "response.completed" {
			completed = payload
		}
	}
	final := completed["response"].(map[string]any)
	output := final["output"].([]any)
	if len(output) != 2 {
		t.Fatalf("output = %+v", output)
	}
	if final["created_at"] != float64(1700000000) {
		t.Fatalf("created_at = %v", final["created_at"])
	}
	usage := final["usage"].(map[string]any)
	if usage["total_tokens"] != float64(8) {
		t.Fatalf("usage = %+v", usage)
	}
}

func TestAssembleResponsesResponse(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"Hel"},"finish_reason":null}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":null}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"f","arguments":"{}"}}]},"finish_reason":null}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: {"id":"c1","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":2,"total_tokens":9}}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"

	events := feedChatStream(t, stream, ResponseOptions{})
	out := AssembleResponsesResponse(events)
	if out.ID == "" || out.Model == "" {
		t.Fatalf("assembled = %+v", out)
	}
	if len(out.Output) != 2 {
		t.Fatalf("output = %+v", out.Output)
	}
	message, ok := out.Output[0].(responses.MessageItem)
	if !ok {
		t.Fatalf("output[0] = %T", out.Output[0])
	}
	if len(message.Content) != 1 || message.Content[0].Text != "Hello" {
		t.Fatalf("content = %+v", message.Content)
	}
	call, ok := out.Output[1].(responses.FunctionCallItem)
	if !ok {
		t.Fatalf("output[1] = %T", out.Output[1])
	}
	if call.CallID != "call_a" || call.Arguments != "{}" {
		t.Fatalf("call = %+v", call)
	}
	if out.Usage == nil || out.Usage.TotalTokens != 9 {
		t.Fatalf("usage = %+v", out.Usage)
	}
}

func mustResponses(t *testing.T, body string) responses.Request {
	t.Helper()
	req, err := responses.Parse([]byte(body))
	if err != nil {
		t.Fatalf("responses.Parse: %v", err)
	}
	return req
}
