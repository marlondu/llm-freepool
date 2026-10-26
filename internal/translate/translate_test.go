package translate

import (
	"encoding/json"
	"strings"
	"testing"

	"llm-api-gateway/internal/anthropic"
)

func TestRequestToOpenAIBasics(t *testing.T) {
	req := anthropic.Request{
		Model:         "auto",
		MaxTokens:     512,
		System:        json.RawMessage(`[{"type":"text","text":"be terse"}]`),
		Stream:        true,
		StopSequences: []string{"STOP"},
		Temperature:   ptr(0.2),
		TopK:          ptrInt(5),
		Messages: []anthropic.Message{
			{Role: "user", Content: json.RawMessage(`"hello"`)},
			{Role: "assistant", Content: json.RawMessage(`"hi"`)},
		},
		Metadata: json.RawMessage(`{"user_id":"u-1"}`),
		Thinking: json.RawMessage(`{"type":"enabled","budget_tokens":256}`),
	}

	out, dropped := RequestToOpenAI(req)
	if out.Model != "auto" || !out.Stream {
		t.Fatalf("out = %+v", out)
	}
	if out.MaxTokens == nil || *out.MaxTokens != 512 {
		t.Fatalf("max_tokens = %v, want 512", out.MaxTokens)
	}
	if len(out.Stop) != 1 || out.Stop[0] != "STOP" {
		t.Fatalf("stop = %v, want [STOP]", out.Stop)
	}
	if out.User != "u-1" {
		t.Errorf("user = %q, want the metadata.user_id", out.User)
	}
	if out.StreamOptions == nil || !out.StreamOptions.IncludeUsage {
		t.Error("streaming should ask for usage so message_delta can report tokens")
	}
	// system becomes a leading system message
	if len(out.Messages) != 3 || out.Messages[0].Role != "system" || out.Messages[0].Content != "be terse" {
		t.Fatalf("messages = %+v", out.Messages)
	}
	if msg := droppedMessage(dropped); !strings.Contains(msg, "top_k") {
		t.Errorf("dropped = %v, want top_k reported (FR-6.9)", dropped)
	}
	if msg := droppedMessage(dropped); !strings.Contains(msg, "thinking") {
		t.Errorf("dropped = %v, want thinking reported (FR-6.9)", dropped)
	}
}

func TestRequestToOpenAITools(t *testing.T) {
	req := anthropic.Request{
		Model:     "m",
		MaxTokens: 32,
		Messages:  []anthropic.Message{{Role: "user", Content: json.RawMessage(`"q"`)}},
		Tools: []anthropic.Tool{{
			Name:        "get_weather",
			Description: "weather",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`),
		}},
		ToolChoice: &anthropic.ToolChoice{Type: "tool", Name: "get_weather"},
	}

	out, _ := RequestToOpenAI(req)
	if len(out.Tools) != 1 {
		t.Fatalf("tools = %+v", out.Tools)
	}
	tool := out.Tools[0]
	if tool.Type != "function" || tool.Function.Name != "get_weather" {
		t.Fatalf("tool = %+v", tool)
	}
	if !json.Valid(tool.Function.Parameters) {
		t.Fatalf("parameters = %s, want valid JSON", tool.Function.Parameters)
	}
	choice, ok := out.ToolChoice.(map[string]any)
	if !ok || choice["type"] != "function" {
		t.Fatalf("tool_choice = %#v, want a forced function", out.ToolChoice)
	}
}

func TestToolChoiceMapping(t *testing.T) {
	cases := []struct {
		in   anthropic.ToolChoice
		want any
	}{
		{anthropic.ToolChoice{Type: "auto"}, "auto"},
		{anthropic.ToolChoice{Type: "any"}, "required"},
		{anthropic.ToolChoice{Type: "none"}, "none"},
		{anthropic.ToolChoice{Type: "tool", Name: "f"}, map[string]any{
			"type": "function", "function": map[string]string{"name": "f"},
		}},
	}
	for _, tc := range cases {
		got := toolChoiceToOpenAI(tc.in)
		if !jsonEqual(t, got, tc.want) {
			t.Errorf("toolChoiceToOpenAI(%+v) = %#v, want %#v", tc.in, got, tc.want)
		}
	}
}

// TestRequestToOpenAIToolResultBecomesSeparateMessages covers the structural
// difference: Anthropic nests tool results in a user turn, OpenAI wants one
// role:"tool" message per result.
func TestRequestToOpenAIToolResultBecomesSeparateMessages(t *testing.T) {
	req := anthropic.Request{
		Model:     "m",
		MaxTokens: 64,
		Messages: []anthropic.Message{
			{Role: "user", Content: json.RawMessage(`"weather in Paris?"`)},
			{Role: "assistant", Content: json.RawMessage(`[
				{"type":"text","text":"checking"},
				{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"city":"Paris"}}]`)},
			{Role: "user", Content: json.RawMessage(`[
				{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"18C"}]},
				{"type":"text","text":"thanks"}]`)},
		},
	}

	out, _ := RequestToOpenAI(req)

	// user, assistant(text+tool_calls), tool, user(thanks)
	if len(out.Messages) != 4 {
		t.Fatalf("messages = %d (%+v), want 4", len(out.Messages), out.Messages)
	}
	asst := out.Messages[1]
	if asst.Role != "assistant" || len(asst.ToolCalls) != 1 {
		t.Fatalf("assistant message = %+v", asst)
	}
	if asst.ToolCalls[0].ID != "toolu_1" || asst.ToolCalls[0].Function.Name != "get_weather" {
		t.Fatalf("tool call = %+v", asst.ToolCalls[0])
	}
	if args := asst.ToolCalls[0].Function.Arguments; args != `{"city":"Paris"}` {
		t.Fatalf("arguments = %s", args)
	}
	toolMsg := out.Messages[2]
	if toolMsg.Role != "tool" || toolMsg.ToolCallID != "toolu_1" || toolMsg.Content != "18C" {
		t.Fatalf("tool message = %+v", toolMsg)
	}
	if out.Messages[3].Role != "user" || out.Messages[3].Content != "thanks" {
		t.Fatalf("trailing user message = %+v", out.Messages[3])
	}
}

func TestRequestToOpenAIImages(t *testing.T) {
	req := anthropic.Request{
		Model:     "m",
		MaxTokens: 64,
		Messages: []anthropic.Message{{Role: "user", Content: json.RawMessage(`[
			{"type":"text","text":"what is this"},
			{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]`)}},
	}

	out, dropped := RequestToOpenAI(req)
	if len(dropped) != 0 {
		t.Fatalf("dropped = %v, want none", dropped)
	}
	content, ok := out.Messages[0].Content.([]OpenAIContentPart)
	if !ok || len(content) != 2 {
		t.Fatalf("content = %#v, want a text part and an image part", out.Messages[0].Content)
	}
	if content[1].Type != "image_url" || content[1].ImageURL.URL != "data:image/png;base64,AAAA" {
		t.Fatalf("image part = %+v", content[1])
	}
}

func TestUnsupportedImageSourceIsReported(t *testing.T) {
	req := anthropic.Request{
		Model:     "m",
		MaxTokens: 8,
		Messages: []anthropic.Message{{Role: "user", Content: json.RawMessage(`[
			{"type":"image","source":{"type":"file","file_id":"f1"}}]`)}},
	}
	_, dropped := RequestToOpenAI(req)
	if len(dropped) == 0 || !strings.Contains(droppedMessage(dropped), "image") {
		t.Fatalf("dropped = %v, want the unsupported image source reported", dropped)
	}
}

func TestResponseToAnthropic(t *testing.T) {
	resp := OpenAIResponse{
		ID:    "chatcmpl-1",
		Model: "vendor/model",
		Choices: []Choice{{
			Index: 0,
			Message: &OpenAIMessage{
				Role:    "assistant",
				Content: "the answer",
				ToolCalls: []OpenAIToolCall{{
					ID: "call_1", Type: "function",
					Function: OpenAIFunctionCall{Name: "f", Arguments: `{"a":1}`},
				}},
			},
			FinishReason: "tool_calls",
		}},
		Usage: &Usage{PromptTokens: 11, CompletionTokens: 22, TotalTokens: 33},
	}

	out := ResponseToAnthropic(resp)
	if out.Type != "message" || out.Role != "assistant" || out.ID != "chatcmpl-1" {
		t.Fatalf("envelope = %+v", out)
	}
	if len(out.Content) != 2 {
		t.Fatalf("content = %+v, want text + tool_use", out.Content)
	}
	if out.Content[0].Type != "text" || out.Content[0].Text != "the answer" {
		t.Fatalf("text block = %+v", out.Content[0])
	}
	use := out.Content[1]
	if use.Type != "tool_use" || use.ID != "call_1" || use.Name != "f" {
		t.Fatalf("tool_use block = %+v", use)
	}
	if string(use.Input) != `{"a":1}` {
		t.Fatalf("input = %s", use.Input)
	}
	if out.StopReason != anthropic.StopToolUse {
		t.Fatalf("stop_reason = %q, want %q", out.StopReason, anthropic.StopToolUse)
	}
	if out.Usage.InputTokens != 11 || out.Usage.OutputTokens != 22 {
		t.Fatalf("usage = %+v", out.Usage)
	}
}

func TestResponseToAnthropicEmptyContent(t *testing.T) {
	out := ResponseToAnthropic(OpenAIResponse{Choices: []Choice{{Message: &OpenAIMessage{Role: "assistant"}}}})
	if len(out.Content) != 1 || out.Content[0].Type != "text" {
		t.Fatalf("content = %+v, want a single empty text block so clients can parse it", out.Content)
	}
	if out.ID == "" {
		t.Error("a missing upstream id should be synthesised")
	}
}

func TestInvalidToolArgumentsAreWrapped(t *testing.T) {
	resp := OpenAIResponse{Choices: []Choice{{
		Message: &OpenAIMessage{ToolCalls: []OpenAIToolCall{{
			ID: "c", Function: OpenAIFunctionCall{Name: "f", Arguments: `{"a":`},
		}}},
		FinishReason: "tool_calls",
	}}}
	out := ResponseToAnthropic(resp)
	if len(out.Content) != 1 || out.Content[0].Type != "tool_use" {
		t.Fatalf("content = %+v", out.Content)
	}
	var wrapped map[string]string
	if err := json.Unmarshal(out.Content[0].Input, &wrapped); err != nil {
		t.Fatalf("input = %s, want parseable JSON", out.Content[0].Input)
	}
	if wrapped["_raw"] != `{"a":` {
		t.Fatalf("wrapped = %+v, want the raw fragment preserved", wrapped)
	}
}

// --- helpers ---

func ptr(f float64) *float64 { return &f }
func ptrInt(i int) *int      { return &i }

func droppedMessage(dropped []string) string { return DescribeDropped(dropped) }

func jsonEqual(t *testing.T, a, b any) bool {
	t.Helper()
	ra, err := json.Marshal(a)
	if err != nil {
		t.Fatalf("marshal a: %v", err)
	}
	rb, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("marshal b: %v", err)
	}
	return string(ra) == string(rb)
}
