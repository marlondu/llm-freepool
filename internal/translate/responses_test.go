package translate

import (
	"encoding/json"
	"strings"
	"testing"

	"llm-api-gateway/internal/responses"
)

func parseResponses(t *testing.T, body string) responses.Request {
	t.Helper()
	req, err := responses.Parse([]byte(body))
	if err != nil {
		t.Fatalf("responses.Parse: %v", err)
	}
	return req
}

// TestResponseRequestToOpenAI covers the request mapping table.
func TestResponseRequestToOpenAI(t *testing.T) {
	t.Run("instructions and text", func(t *testing.T) {
		req := parseResponses(t, `{
			"model":"auto",
			"instructions":"be terse",
			"input":"hello",
			"max_output_tokens":256,
			"temperature":0.2,
			"top_p":0.9,
			"metadata":{"k":"v"}
		}`)
		chat, dropped := ResponseRequestToOpenAI(req, "vendor/model")
		if chat.Model != "vendor/model" {
			t.Fatalf("model = %q", chat.Model)
		}
		if chat.MaxTokens == nil || *chat.MaxTokens != 256 {
			t.Fatalf("max_tokens = %v", chat.MaxTokens)
		}
		if len(chat.Messages) != 2 {
			t.Fatalf("messages = %+v", chat.Messages)
		}
		if chat.Messages[0].Role != "system" || contentText(chat.Messages[0].Content) != "be terse" {
			t.Fatalf("system message = %+v", chat.Messages[0])
		}
		if chat.Messages[1].Role != "user" || chat.Messages[1].Content != "hello" {
			t.Fatalf("user message = %+v", chat.Messages[1])
		}
		if chat.Metadata["k"] != "v" {
			t.Fatalf("metadata = %+v", chat.Metadata)
		}
		if len(dropped) != 0 {
			t.Fatalf("dropped = %v", dropped)
		}
	})

	t.Run("image parts", func(t *testing.T) {
		req := parseResponses(t, `{
			"model":"auto",
			"input":[{"type":"message","role":"user","content":[
				{"type":"input_text","text":"what is this"},
				{"type":"input_image","image_url":"data:image/png;base64,AAA"}
			]}]
		}`)
		chat, _ := ResponseRequestToOpenAI(req, "vendor/model")
		if len(chat.Messages) != 1 {
			t.Fatalf("messages = %d", len(chat.Messages))
		}
		parts, ok := chat.Messages[0].Content.([]OpenAIContentPart)
		if !ok {
			t.Fatalf("content type = %T, want []OpenAIContentPart", chat.Messages[0].Content)
		}
		if len(parts) != 2 || parts[1].Type != "image_url" || parts[1].ImageURL.URL != "data:image/png;base64,AAA" {
			t.Fatalf("parts = %+v", parts)
		}
	})

	t.Run("assistant text parts collapse to a string", func(t *testing.T) {
		req := parseResponses(t, `{
			"model":"auto",
			"input":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}]
		}`)
		chat, _ := ResponseRequestToOpenAI(req, "vendor/model")
		if got := chat.Messages[0].Content; got != "hi" {
			t.Fatalf("content = %#v, want the plain string", got)
		}
	})

	t.Run("developer becomes system and is recorded", func(t *testing.T) {
		req := parseResponses(t, `{
			"model":"auto",
			"input":[{"type":"message","role":"developer","content":"rules"}]
		}`)
		chat, dropped := ResponseRequestToOpenAI(req, "vendor/model")
		if chat.Messages[0].Role != "system" {
			t.Fatalf("role = %q", chat.Messages[0].Role)
		}
		if len(dropped) != 1 || !strings.Contains(dropped[0], "developer") {
			t.Fatalf("dropped = %v", dropped)
		}
	})

	t.Run("manual tool loop", func(t *testing.T) {
		req := parseResponses(t, `{
			"model":"auto",
			"input":[
				{"type":"message","role":"user","content":"weather?"},
				{"type":"function_call","call_id":"call_1","name":"get_weather","arguments":"{\"city\":\"SF\"}"},
				{"type":"function_call_output","call_id":"call_1","output":"18C"},
				{"type":"reasoning","id":"rs_1","summary":[]},
				{"type":"message","role":"user","content":"and tomorrow?"}
			]
		}`)
		chat, dropped := ResponseRequestToOpenAI(req, "vendor/model")
		if len(chat.Messages) != 4 {
			t.Fatalf("messages = %d, want 4 (reasoning is dropped)", len(chat.Messages))
		}
		call := chat.Messages[1]
		if call.Role != "assistant" || len(call.ToolCalls) != 1 || call.ToolCalls[0].ID != "call_1" {
			t.Fatalf("assistant turn = %+v", call)
		}
		if call.ToolCalls[0].Function.Name != "get_weather" || call.ToolCalls[0].Function.Arguments != `{"city":"SF"}` {
			t.Fatalf("tool call = %+v", call.ToolCalls[0])
		}
		result := chat.Messages[2]
		if result.Role != "tool" || result.ToolCallID != "call_1" || contentText(result.Content) != "18C" {
			t.Fatalf("tool result = %+v", result)
		}
		if len(dropped) == 0 {
			t.Fatal("reasoning item should be reported as dropped")
		}
	})

	t.Run("tools and tool choice", func(t *testing.T) {
		req := parseResponses(t, `{
			"model":"auto",
			"input":"hi",
			"tools":[{"type":"function","name":"f","description":"does f","parameters":{"type":"object"},"strict":true}],
			"tool_choice":{"type":"function","name":"f"},
			"parallel_tool_calls":false
		}`)
		chat, _ := ResponseRequestToOpenAI(req, "vendor/model")
		if len(chat.Tools) != 1 || chat.Tools[0].Function.Name != "f" {
			t.Fatalf("tools = %+v", chat.Tools)
		}
		if chat.Tools[0].Function.Parameters == nil {
			t.Fatal("parameters missing")
		}
		sel, ok := chat.ToolChoice.(map[string]any)
		if !ok {
			t.Fatalf("tool_choice = %#v", chat.ToolChoice)
		}
		fn := sel["function"].(map[string]string)
		if fn["name"] != "f" {
			t.Fatalf("tool_choice = %+v", sel)
		}
		if chat.ParallelToolCalls == nil || *chat.ParallelToolCalls {
			t.Fatalf("parallel_tool_calls = %v", chat.ParallelToolCalls)
		}
	})

	t.Run("structured output", func(t *testing.T) {
		req := parseResponses(t, `{
			"model":"auto",
			"input":"hi",
			"text":{"format":{"type":"json_schema","name":"weather","schema":{"type":"object"},"strict":true}}
		}`)
		chat, _ := ResponseRequestToOpenAI(req, "vendor/model")
		var format struct {
			Type       string `json:"type"`
			JSONSchema struct {
				Name   string          `json:"name"`
				Strict bool            `json:"strict"`
				Schema json.RawMessage `json:"schema"`
			} `json:"json_schema"`
		}
		if err := json.Unmarshal(chat.ResponseFormat, &format); err != nil {
			t.Fatalf("response_format = %s: %v", chat.ResponseFormat, err)
		}
		if format.Type != "json_schema" || format.JSONSchema.Name != "weather" || !format.JSONSchema.Strict {
			t.Fatalf("response_format = %s", chat.ResponseFormat)
		}
	})

	t.Run("json object without a name", func(t *testing.T) {
		req := parseResponses(t, `{"model":"auto","input":"hi","text":{"format":{"type":"json_object"}}}`)
		chat, _ := ResponseRequestToOpenAI(req, "vendor/model")
		if string(chat.ResponseFormat) != `{"type":"json_object"}` {
			t.Fatalf("response_format = %s", chat.ResponseFormat)
		}
	})

	t.Run("stream requests usage", func(t *testing.T) {
		req := parseResponses(t, `{"model":"auto","input":"hi","stream":true}`)
		chat, _ := ResponseRequestToOpenAI(req, "vendor/model")
		if !chat.Stream || chat.StreamOptions == nil || !chat.StreamOptions.IncludeUsage {
			t.Fatalf("stream = %v, options = %+v", chat.Stream, chat.StreamOptions)
		}
	})

	t.Run("reasoning effort", func(t *testing.T) {
		req := parseResponses(t, `{"model":"auto","input":"hi","reasoning":{"effort":"high"}}`)
		chat, _ := ResponseRequestToOpenAI(req, "vendor/model")
		if chat.ReasoningEffort != "high" {
			t.Fatalf("reasoning_effort = %q", chat.ReasoningEffort)
		}
	})

	t.Run("accepted but dropped fields are reported", func(t *testing.T) {
		req := parseResponses(t, `{
			"model":"auto","input":"hi","include":["a"],"truncation":"auto",
			"service_tier":"flex","safety_identifier":"u1"
		}`)
		_, dropped := ResponseRequestToOpenAI(req, "vendor/model")
		joined := strings.Join(dropped, ",")
		for _, field := range []string{"include", "truncation", "service_tier", "safety_identifier"} {
			if !strings.Contains(joined, field) {
				t.Fatalf("dropped = %v, missing %q", dropped, field)
			}
		}
	})
}

func TestResponseFromOpenAI(t *testing.T) {
	t.Run("text completion", func(t *testing.T) {
		chat := OpenAIResponse{
			ID:      "chatcmpl-abc",
			Object:  "chat.completion",
			Created: 1700000000,
			Model:   "vendor/model",
			Choices: []Choice{{Index: 0, Message: &OpenAIMessage{Role: "assistant", Content: "hello"}, FinishReason: "stop"}},
			Usage:   &Usage{PromptTokens: 7, CompletionTokens: 2, TotalTokens: 9},
		}
		req := parseResponses(t, `{
			"model":"auto","input":"hi","instructions":"be terse",
			"max_output_tokens":256,"temperature":0.3,
			"tools":[{"type":"function","name":"f","parameters":{"type":"object"}}],
			"metadata":{"k":"v"}
		}`)
		opts := ResponseToResponsesOptions(req, "vendor/model")
		out := ResponseFromOpenAI(chat, opts)

		if out.ID != "resp_abc" {
			t.Fatalf("id = %q", out.ID)
		}
		if out.Object != "response" || out.Status != "completed" {
			t.Fatalf("object/status = %q/%q", out.Object, out.Status)
		}
		if out.Model != "vendor/model" {
			t.Fatalf("model = %q", out.Model)
		}
		if out.CreatedAt != 1700000000 {
			t.Fatalf("created_at = %v", out.CreatedAt)
		}
		if out.Instructions != "be terse" {
			t.Fatalf("instructions = %#v", out.Instructions)
		}
		if out.Usage == nil || out.Usage.TotalTokens != 9 {
			t.Fatalf("usage = %+v", out.Usage)
		}
		if len(out.Tools) != 1 {
			t.Fatalf("tools = %+v", out.Tools)
		}
		if len(out.Output) != 1 {
			t.Fatalf("output = %+v", out.Output)
		}
		message, ok := out.Output[0].(responses.MessageItem)
		if !ok {
			t.Fatalf("output[0] = %T", out.Output[0])
		}
		if message.Type != "message" || message.Role != "assistant" || message.Status != "completed" {
			t.Fatalf("message = %+v", message)
		}
		if len(message.Content) != 1 || message.Content[0].Text != "hello" {
			t.Fatalf("content = %+v", message.Content)
		}
		if message.Content[0].Type != "output_text" || message.Content[0].Annotations == nil {
			t.Fatalf("content part = %+v", message.Content[0])
		}
		if out.CompletedAt == nil || *out.CompletedAt != out.CreatedAt {
			t.Fatalf("completed_at = %v", out.CompletedAt)
		}

		// The whole object must round-trip through JSON, which is what the SDK
		// parses.
		if _, err := json.Marshal(out); err != nil {
			t.Fatalf("marshal: %v", err)
		}
	})

	t.Run("tool call", func(t *testing.T) {
		chat := OpenAIResponse{
			ID: "chatcmpl-tool", Created: 1, Model: "vendor/model",
			Choices: []Choice{{Index: 0, Message: &OpenAIMessage{
				Role:      "assistant",
				ToolCalls: []OpenAIToolCall{{ID: "call_9", Type: "function", Function: OpenAIFunctionCall{Name: "f", Arguments: "{}"}}},
			}, FinishReason: "tool_calls"}},
		}
		out := ResponseFromOpenAI(chat, ResponseToResponsesOptions(parseResponses(t, `{"model":"auto","input":"hi"}`), "vendor/model"))
		if len(out.Output) != 2 {
			t.Fatalf("output = %+v", out.Output)
		}
		// The assistant turn leads, even when it carries no text, so a client
		// walking output[] by type can attach the call to its turn.
		turn, ok := out.Output[0].(responses.MessageItem)
		if !ok {
			t.Fatalf("output[0] = %T", out.Output[0])
		}
		if turn.Type != "message" || turn.Role != "assistant" {
			t.Fatalf("turn = %+v", turn)
		}
		call, ok := out.Output[1].(responses.FunctionCallItem)
		if !ok {
			t.Fatalf("output[1] = %T", out.Output[1])
		}
		if call.Type != "function_call" || call.CallID != "call_9" || call.Name != "f" || call.Arguments != "{}" {
			t.Fatalf("call = %+v", call)
		}
		if call.ID != "fc_9" {
			t.Fatalf("call id = %q", call.ID)
		}
		if out.Status != "completed" {
			t.Fatalf("status = %q", out.Status)
		}
	})

	t.Run("text then tool call", func(t *testing.T) {
		chat := OpenAIResponse{
			ID: "chatcmpl-mix", Created: 1, Model: "vendor/model",
			Choices: []Choice{{Index: 0, Message: &OpenAIMessage{
				Role:      "assistant",
				Content:   "let me check",
				ToolCalls: []OpenAIToolCall{{ID: "call_1", Type: "function", Function: OpenAIFunctionCall{Name: "f", Arguments: "{}"}}},
			}, FinishReason: "tool_calls"}},
		}
		out := ResponseFromOpenAI(chat, ResponseToResponsesOptions(parseResponses(t, `{"model":"auto","input":"hi"}`), "vendor/model"))
		if len(out.Output) != 2 {
			t.Fatalf("output = %+v", out.Output)
		}
		if _, ok := out.Output[0].(responses.MessageItem); !ok {
			t.Fatalf("output[0] = %T, want a message first", out.Output[0])
		}
		if _, ok := out.Output[1].(responses.FunctionCallItem); !ok {
			t.Fatalf("output[1] = %T", out.Output[1])
		}
	})

	t.Run("length maps to incomplete", func(t *testing.T) {
		chat := OpenAIResponse{
			ID: "chatcmpl-len", Created: 1, Model: "m",
			Choices: []Choice{{Index: 0, Message: &OpenAIMessage{Content: "partial"}, FinishReason: "length"}},
		}
		out := ResponseFromOpenAI(chat, ResponseToResponsesOptions(parseResponses(t, `{"model":"auto","input":"hi"}`), "m"))
		if out.Status != "incomplete" || out.IncompleteDetails == nil || out.IncompleteDetails.Reason != "max_output_tokens" {
			t.Fatalf("status = %q, details = %+v", out.Status, out.IncompleteDetails)
		}
	})

	t.Run("empty completion still has a message", func(t *testing.T) {
		chat := OpenAIResponse{ID: "chatcmpl-empty", Created: 1, Model: "m"}
		out := ResponseFromOpenAI(chat, ResponseToResponsesOptions(parseResponses(t, `{"model":"auto","input":"hi"}`), "m"))
		if len(out.Output) != 1 {
			t.Fatalf("output = %+v", out.Output)
		}
	})

	t.Run("echo defaults", func(t *testing.T) {
		out := ResponseFromOpenAI(OpenAIResponse{ID: "x", Created: 1, Model: "m"}, ResponseOptions{})
		if out.Store {
			t.Fatal("store = true, want false")
		}
		if out.Truncation != "disabled" {
			t.Fatalf("truncation = %q", out.Truncation)
		}
		if string(out.ToolChoice) != `"auto"` {
			t.Fatalf("tool_choice = %s", out.ToolChoice)
		}
		if out.Metadata == nil {
			t.Fatal("metadata = nil, want an empty object")
		}
		if out.User != nil {
			t.Fatalf("user = %#v, want nil", out.User)
		}
	})
}
