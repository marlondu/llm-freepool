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

func TestParseCountTokens(t *testing.T) {
	valid := `{"model":"m","thinking":{"type":"enabled","budget_tokens":2048},"messages":[{"role":"user","content":"hi"}]}`
	req, err := ParseCountTokens([]byte(valid))
	if err != nil {
		t.Fatalf("ParseCountTokens without max_tokens: %v", err)
	}
	if req.Model != "m" || len(req.Messages) != 1 || req.PromptBytes() == 0 {
		t.Fatalf("request = %+v", req)
	}

	tests := []struct {
		name string
		body string
		want string
	}{
		{"not json", `{`, "invalid JSON"},
		{"no messages", `{"model":"m","messages":[]}`, "messages"},
		{"bad role", `{"model":"m","messages":[{"role":"system","content":"hi"}]}`, "role"},
		{
			"budget below minimum",
			`{"model":"m","thinking":{"type":"enabled","budget_tokens":1023},"messages":[{"role":"user","content":"hi"}]}`,
			"at least 1024",
		},
		{
			"unknown thinking type",
			`{"model":"m","thinking":{"type":"bogus"},"messages":[{"role":"user","content":"hi"}]}`,
			"thinking.type",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseCountTokens([]byte(tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestThinkingValidation(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			"enabled",
			`{"model":"m","max_tokens":2048,"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"hi"}]}`,
			"",
		},
		{
			"adaptive",
			`{"model":"m","max_tokens":2048,"thinking":{"type":"adaptive","display":"omitted"},"messages":[{"role":"user","content":"hi"}]}`,
			"",
		},
		{
			"disabled",
			`{"model":"m","max_tokens":2048,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}]}`,
			"",
		},
		{
			"missing type",
			`{"model":"m","max_tokens":2048,"thinking":{"budget_tokens":1024},"messages":[{"role":"user","content":"hi"}]}`,
			"thinking.type",
		},
		{
			"missing budget",
			`{"model":"m","max_tokens":2048,"thinking":{"type":"enabled"},"messages":[{"role":"user","content":"hi"}]}`,
			"budget_tokens",
		},
		{
			"budget below minimum",
			`{"model":"m","max_tokens":2048,"thinking":{"type":"enabled","budget_tokens":1023},"messages":[{"role":"user","content":"hi"}]}`,
			"at least 1024",
		},
		{
			"budget equals max tokens",
			`{"model":"m","max_tokens":1024,"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"hi"}]}`,
			"less than 'max_tokens'",
		},
		{
			"disabled with budget",
			`{"model":"m","max_tokens":2048,"thinking":{"type":"disabled","budget_tokens":1024},"messages":[{"role":"user","content":"hi"}]}`,
			"not valid",
		},
		{
			"adaptive with budget",
			`{"model":"m","max_tokens":2048,"thinking":{"type":"adaptive","budget_tokens":1024},"messages":[{"role":"user","content":"hi"}]}`,
			"not valid",
		},
		{
			"malformed config",
			`{"model":"m","max_tokens":2048,"thinking":true,"messages":[{"role":"user","content":"hi"}]}`,
			"must be an object",
		},
		{
			"unknown type",
			`{"model":"m","max_tokens":2048,"thinking":{"type":"bogus"},"messages":[{"role":"user","content":"hi"}]}`,
			"thinking.type",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.body))
			if tc.want == "" {
				if err != nil {
					t.Fatalf("Parse: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestRequiresNativeThinking(t *testing.T) {
	tests := []struct {
		name string
		body string
		want bool
	}{
		{"ordinary", `{"model":"m","max_tokens":2048,"messages":[{"role":"user","content":"hi"}]}`, false},
		{"disabled", `{"model":"m","max_tokens":2048,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}]}`, false},
		{"enabled", `{"model":"m","max_tokens":2048,"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"hi"}]}`, true},
		{"adaptive", `{"model":"m","max_tokens":2048,"thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"hi"}]}`, true},
		{
			"history thinking",
			`{"model":"m","max_tokens":2048,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"reasoning","signature":"sig"}]}]}`,
			true,
		},
		{
			"history redacted thinking with disabled config",
			`{"model":"m","max_tokens":2048,"thinking":{"type":"disabled"},"messages":[{"role":"assistant","content":[{"type":"redacted_thinking","data":"opaque"}]}]}`,
			true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req, err := Parse([]byte(tc.body))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if got := req.RequiresNativeThinking(); got != tc.want {
				t.Fatalf("RequiresNativeThinking() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestThinkingBlockFields(t *testing.T) {
	m := Message{Role: "assistant", Content: json.RawMessage(`[
		{"type":"thinking","thinking":"reasoning","signature":"opaque-signature"},
		{"type":"redacted_thinking","data":"opaque-encrypted-data"}
	]`)}
	blocks, err := m.Blocks()
	if err != nil {
		t.Fatalf("Blocks: %v", err)
	}
	if blocks[0].Thinking != "reasoning" || blocks[0].Signature != "opaque-signature" {
		t.Fatalf("thinking block = %+v", blocks[0])
	}
	if blocks[1].Data != "opaque-encrypted-data" {
		t.Fatalf("redacted thinking block = %+v", blocks[1])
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
