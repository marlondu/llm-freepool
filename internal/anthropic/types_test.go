package anthropic

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseRejectsMissingFields(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{"not json", `{`, "invalid JSON"},
		{"no messages", `{"model":"m","max_tokens":10,"messages":[]}`, "messages"},
		{"no max_tokens", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, "max_tokens"},
		{"zero max_tokens", `{"model":"m","max_tokens":0,"messages":[{"role":"user","content":"hi"}]}`, "max_tokens"},
		{
			"bad role",
			`{"model":"m","max_tokens":10,"messages":[{"role":"system","content":"hi"}]}`,
			"role",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.body))
			if err == nil {
				t.Fatal("Parse accepted an invalid request")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestSystemText(t *testing.T) {
	tests := []struct {
		name   string
		system string
		want   string
	}{
		{"absent", ``, ""},
		{"string", `"be brief"`, "be brief"},
		{
			"blocks",
			`[{"type":"text","text":"first"},{"type":"text","text":"second"}]`,
			"first\nsecond",
		},
		{"non-text blocks are skipped", `[{"type":"text","text":"kept"},{"type":"image"}]`, "kept"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var req Request
			if tc.system != "" {
				req.System = json.RawMessage(tc.system)
			}
			if got := req.SystemText(); got != tc.want {
				t.Fatalf("SystemText() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBlocksPromotesStrings(t *testing.T) {
	m := Message{Role: "user", Content: json.RawMessage(`"hello"`)}
	blocks, err := m.Blocks()
	if err != nil {
		t.Fatalf("Blocks: %v", err)
	}
	if len(blocks) != 1 || blocks[0].Type != "text" || blocks[0].Text != "hello" {
		t.Fatalf("blocks = %+v, want one text block", blocks)
	}

	m = Message{Role: "user", Content: json.RawMessage(`[
		{"type":"text","text":"look"},
		{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAA"}}
	]`)}
	blocks, err = m.Blocks()
	if err != nil {
		t.Fatalf("Blocks: %v", err)
	}
	if len(blocks) != 2 || blocks[1].Source == nil || blocks[1].Source.MediaType != "image/png" {
		t.Fatalf("blocks = %+v", blocks)
	}

	m = Message{Role: "user", Content: json.RawMessage(`42`)}
	if _, err := m.Blocks(); err == nil {
		t.Fatal("a numeric content should be rejected")
	}
}

func TestRequestCapabilityProbes(t *testing.T) {
	req := Request{
		Model:     "m",
		MaxTokens: 100,
		System:    json.RawMessage(`"a fairly long system prompt"`),
		Messages: []Message{
			{Role: "user", Content: json.RawMessage(`[{"type":"text","text":"hi"},{"type":"image","source":{"type":"base64","data":"x"}}]`)},
		},
		Tools: []Tool{{Name: "f", InputSchema: json.RawMessage(`{"type":"object"}`)}},
	}
	if !req.HasVision() {
		t.Error("HasVision() = false, want true")
	}
	if !req.HasTools() {
		t.Error("HasTools() = false, want true")
	}
	if req.PromptBytes() == 0 {
		t.Error("PromptBytes() = 0, want the raw body size")
	}
}

func TestErrorTypeMapping(t *testing.T) {
	cases := map[int]string{
		400: "invalid_request_error",
		401: "authentication_error",
		403: "permission_error",
		404: "not_found_error",
		413: "request_too_large",
		429: "rate_limit_error",
		500: "api_error",
		529: "overloaded_error",
	}
	for status, want := range cases {
		if got := ErrorTypeFor(status); got != want {
			t.Errorf("ErrorTypeFor(%d) = %q, want %q", status, got, want)
		}
	}
}

func TestParseAcceptsRealisticBody(t *testing.T) {
	body := `{
		"model": "auto",
		"max_tokens": 1024,
		"system": [{"type":"text","text":"You are terse."}],
		"messages": [
			{"role":"user","content":"weather in Paris?"},
			{"role":"assistant","content":[
				{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"city":"Paris"}}]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"18C"}]}]}
		],
		"tools": [{"name":"get_weather","description":"weather","input_schema":{"type":"object"}}],
		"tool_choice": {"type":"auto"},
		"stream": true,
		"stop_sequences": ["STOP"],
		"temperature": 0.2
	}`
	req, err := Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if req.Model != "auto" || req.MaxTokens != 1024 || !req.Stream {
		t.Fatalf("request = %+v", req)
	}
	if got := req.SystemText(); got != "You are terse." {
		t.Fatalf("system = %q", got)
	}
	blocks, err := req.Messages[2].Blocks()
	if err != nil {
		t.Fatalf("Blocks: %v", err)
	}
	if blocks[0].Type != "tool_result" || blocks[0].ToolUseID != "toolu_1" {
		t.Fatalf("tool_result block = %+v", blocks[0])
	}
	if req.ToolChoice == nil || req.ToolChoice.Type != "auto" {
		t.Fatalf("tool_choice = %+v", req.ToolChoice)
	}
}
