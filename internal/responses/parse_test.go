package responses

import (
	"encoding/json"
	"strings"
	"testing"
)

// mustParse is a test helper that fails on a body that should be valid.
func mustParse(t *testing.T, body string) Request {
	t.Helper()
	req, err := Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse(%s): %v", body, err)
	}
	return req
}

func TestParseRejectsUnsupportedCapabilities(t *testing.T) {
	tests := []struct {
		name  string
		body  string
		code  string
		param string
	}{
		{
			"previous response id",
			`{"model":"auto","input":"hi","previous_response_id":"resp_1"}`,
			"unsupported_previous_response_id", "previous_response_id",
		},
		{
			"store true",
			`{"model":"auto","input":"hi","store":true}`,
			"unsupported_store", "store",
		},
		{
			"background",
			`{"model":"auto","input":"hi","background":true}`,
			"unsupported_background", "background",
		},
		{
			"conversation",
			`{"model":"auto","input":"hi","conversation":"conv_1"}`,
			"unsupported_conversation", "conversation",
		},
		{
			"prompt template",
			`{"model":"auto","input":"hi","prompt":{"id":"pmpt_1"}}`,
			"unsupported_prompt", "prompt",
		},
		{
			"instructions array",
			`{"model":"auto","input":"hi","instructions":[{}]}`,
			"unsupported_instructions", "instructions",
		},
		{
			"built-in tool",
			`{"model":"auto","input":"hi","tools":[{"type":"web_search"}]}`,
			"unsupported_tool", "tools[0].type",
		},
		{
			"function tool without name",
			`{"model":"auto","input":"hi","tools":[{"type":"function","parameters":{}}]}`,
			"invalid_tool", "tools[0].name",
		},
		{
			"file input",
			`{"model":"auto","input":[{"type":"message","role":"user","content":[{"type":"input_file","file_id":"f_1"}]}]}`,
			"unsupported_input", "input[0].content[0]",
		},
		{
			"audio input",
			`{"model":"auto","input":[{"type":"message","role":"user","content":[{"type":"input_audio","data":"x"}]}]}`,
			"unsupported_input", "input[0].content[0]",
		},
		{
			"unknown content type",
			`{"model":"auto","input":[{"type":"message","role":"user","content":[{"type":"mystery"}]}]}`,
			"unsupported_input", "input[0].content[0]",
		},
		{
			"file-backed image",
			`{"model":"auto","input":[{"type":"message","role":"user","content":[{"type":"input_image","file_id":"f_1"}]}]}`,
			"unsupported_input", "input[0].content[0].file_id",
		},
		{
			"image without url",
			`{"model":"auto","input":[{"type":"message","role":"user","content":[{"type":"input_image"}]}]}`,
			"invalid_input", "input[0].content[0].image_url",
		},
		{
			"item reference",
			`{"model":"auto","input":[{"type":"item_reference","id":"msg_1"}]}`,
			"unsupported_item_reference", "input[0]",
		},
		{
			"unknown input item type",
			`{"model":"auto","input":[{"type":"mystery","text":"x"}]}`,
			"unsupported_input_type", "input[0].type",
		},
		{
			"bad role",
			`{"model":"auto","input":[{"type":"message","role":"admin","content":"hi"}]}`,
			"invalid_input", "input[0].role",
		},
		{
			"missing input",
			`{"model":"auto"}`,
			"missing_input", "input",
		},
		{
			"empty input array",
			`{"model":"auto","input":[]}`,
			"missing_input", "input",
		},
		{
			"input not a string or array",
			`{"model":"auto","input":{"role":"user"}}`,
			"invalid_input", "input",
		},
		{
			"bad tool choice mode",
			`{"model":"auto","input":"hi","tool_choice":"sometimes"}`,
			"invalid_tool_choice", "tool_choice",
		},
		{
			"unmodelled tool choice",
			`{"model":"auto","input":"hi","tool_choice":{"type":"mcp"}}`,
			"unsupported_tool_choice", "tool_choice",
		},
		{
			"unknown text format",
			`{"model":"auto","input":"hi","text":{"format":{"type":"refusal"}}}`,
			"unsupported_text_format", "text.format.type",
		},
		{
			"json schema without schema",
			`{"model":"auto","input":"hi","text":{"format":{"type":"json_schema"}}}`,
			"invalid_text_format", "text.format.schema",
		},
		{
			"json schema not json",
			`{"model":"auto","input":"hi","text":{"format":{"type":"json_schema","schema":[]}}}`,
			"invalid_text_format", "text.format.schema",
		},
		{
			"zero max output",
			`{"model":"auto","input":"hi","max_output_tokens":0}`,
			"invalid_input", "max_output_tokens",
		},
		{
			"function call without call id",
			`{"model":"auto","input":[{"type":"function_call","name":"f","arguments":"{}"}]}`,
			"invalid_input", "input[0].call_id",
		},
		{
			"function call output without output",
			`{"model":"auto","input":[{"type":"function_call_output","call_id":"c_1"}]}`,
			"invalid_input", "input[0].output",
		},
		{
			"function call output with image",
			`{"model":"auto","input":[{"type":"function_call_output","call_id":"c_1","output":[{"type":"input_image","image_url":"http://x"}]}]}`,
			"unsupported_input", "input[0].output[0]",
		},
		{
			"not json",
			`{`,
			"invalid JSON",
			"",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.body))
			if err == nil {
				t.Fatal("Parse accepted a request the gateway cannot serve")
			}
			var problem *Problem
			if !asProblem(err, &problem) {
				// A JSON decode failure is reported as a plain error.
				if !strings.Contains(err.Error(), "invalid JSON") {
					t.Fatalf("error = %v, want a *Problem", err)
				}
				return
			}
			if problem.Code != tc.code {
				t.Fatalf("code = %q, want %q", problem.Code, tc.code)
			}
			if tc.param != "" && problem.Param != tc.param {
				t.Fatalf("param = %q, want %q", problem.Param, tc.param)
			}
			if problem.Message == "" {
				t.Fatal("problem has no message")
			}
		})
	}
}

// asProblem is errors.As without pulling errors into the test imports.
func asProblem(err error, target **Problem) bool {
	p, ok := err.(*Problem)
	if ok {
		*target = p
	}
	return ok
}

func TestParseAcceptsStoreOmittedOrFalse(t *testing.T) {
	// The SDKs send store implicitly in some code paths; only an explicit true
	// promises a guarantee the gateway cannot keep.
	for _, body := range []string{
		`{"model":"auto","input":"hi"}`,
		`{"model":"auto","input":"hi","store":false}`,
	} {
		req := mustParse(t, body)
		if req.Store != nil && *req.Store {
			t.Fatalf("store parsed as true for %s", body)
		}
	}
}

func TestParseInputForms(t *testing.T) {
	t.Run("string input", func(t *testing.T) {
		req := mustParse(t, `{"model":"auto","input":"hello"}`)
		text, ok := req.InputText()
		if !ok || text != "hello" {
			t.Fatalf("InputText = %q, %v", text, ok)
		}
		if len(req.InputItems()) != 0 {
			t.Fatal("string input must not decode into items")
		}
	})

	t.Run("easy input messages", func(t *testing.T) {
		req := mustParse(t, `{
			"model":"auto",
			"instructions":"be terse",
			"input":[
				{"role":"user","content":"hello"},
				{"role":"assistant","content":[{"type":"output_text","text":"hi"}],"id":"msg_1"},
				{"type":"function_call","call_id":"call_1","name":"f","arguments":"{}"},
				{"type":"function_call_output","call_id":"call_1","output":"42"}
			]
		}`)
		items := req.InputItems()
		if len(items) != 4 {
			t.Fatalf("items = %d, want 4", len(items))
		}
		if items[0].Kind() != "message" || items[0].Role != "user" {
			t.Fatalf("item 0 = %+v", items[0])
		}
		if items[1].Kind() != "message" || items[1].Role != "assistant" {
			t.Fatalf("item 1 = %+v", items[1])
		}
		if items[2].CallID != "call_1" || items[2].Name != "f" {
			t.Fatalf("item 2 = %+v", items[2])
		}
		if got := items[3].OutputText(); got != "42" {
			t.Fatalf("OutputText = %q", got)
		}
		if text, ok := req.InstructionText(); !ok || text != "be terse" {
			t.Fatalf("InstructionText = %q, %v", text, ok)
		}
	})

	t.Run("content parts", func(t *testing.T) {
		req := mustParse(t, `{
			"model":"auto",
			"input":[{"type":"message","role":"user","content":[
				{"type":"input_text","text":"what is this"},
				{"type":"input_image","image_url":"data:image/png;base64,AAA"},
				{"type":"input_image","image_url":{"url":"http://example/x.png"}}
			]}]
		}`)
		if !req.HasVision() {
			t.Fatal("HasVision = false, want true")
		}
		parts, err := req.InputItems()[0].Parts()
		if err != nil {
			t.Fatalf("Parts: %v", err)
		}
		if len(parts) != 3 {
			t.Fatalf("parts = %d, want 3", len(parts))
		}
		if parts[1].ImageURLText() != "data:image/png;base64,AAA" {
			t.Fatalf("image url = %q", parts[1].ImageURLText())
		}
		if parts[2].ImageURLText() != "http://example/x.png" {
			t.Fatalf("object image url = %q", parts[2].ImageURLText())
		}
	})

	t.Run("string content stays one part", func(t *testing.T) {
		req := mustParse(t, `{"model":"auto","input":[{"role":"user","content":"hi"}]}`)
		parts, err := req.InputItems()[0].Parts()
		if err != nil || len(parts) != 1 || parts[0].Type != "input_text" || parts[0].Text != "hi" {
			t.Fatalf("parts = %+v, err = %v", parts, err)
		}
		if req.HasVision() {
			t.Fatal("HasVision = true for a text-only request")
		}
	})

	t.Run("reasoning items are accepted", func(t *testing.T) {
		req := mustParse(t, `{"model":"auto","input":[
			{"type":"reasoning","id":"rs_1","summary":[]},
			{"type":"message","role":"user","content":"hi"}
		]}`)
		if len(req.InputItems()) != 2 {
			t.Fatalf("items = %d, want 2", len(req.InputItems()))
		}
	})
}

func TestRequirementsHelpers(t *testing.T) {
	t.Run("structured output", func(t *testing.T) {
		for _, tc := range []struct {
			body string
			want bool
		}{
			{`{"model":"auto","input":"hi","text":{"format":{"type":"json_object"}}}`, true},
			{`{"model":"auto","input":"hi","text":{"format":{"type":"json_schema","schema":{"type":"object"}}}}`, true},
			{`{"model":"auto","input":"hi","text":{"format":{"type":"text"}}}`, false},
			{`{"model":"auto","input":"hi","text":{}}`, false},
			{`{"model":"auto","input":"hi"}`, false},
		} {
			req := mustParse(t, tc.body)
			if got := req.WantsJSON(); got != tc.want {
				t.Fatalf("WantsJSON = %v for %s, want %v", got, tc.body, tc.want)
			}
		}
	})

	t.Run("tools and limits", func(t *testing.T) {
		req := mustParse(t, `{
			"model":"auto","input":"hi","max_output_tokens":256,
			"tools":[{"type":"function","name":"f","parameters":{"type":"object"}}],
			"tool_choice":{"type":"function","name":"f"},
			"parallel_tool_calls":false
		}`)
		if !req.HasTools() {
			t.Fatal("HasTools = false")
		}
		if req.MaxOutputTokensValue() != 256 {
			t.Fatalf("MaxOutputTokensValue = %d", req.MaxOutputTokensValue())
		}
		if req.PromptBytes() == 0 {
			t.Fatal("PromptBytes = 0")
		}
	})
}

func TestResponseMarshalIsSDKShape(t *testing.T) {
	// The official SDK models Response with required fields; a missing one is
	// a client-side validation error rather than a null. Marshal a bare response
	// and check every required key is present.
	data, err := json.Marshal(Response{ID: "resp_1", Object: "response", CreatedAt: 1, Model: "m"})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	for _, key := range []string{
		"id", "object", "created_at", "status", "error", "incomplete_details",
		"instructions", "max_output_tokens", "model", "output", "parallel_tool_calls",
		"previous_response_id", "reasoning", "store", "temperature", "text",
		"tool_choice", "tools", "top_p", "truncation", "usage", "user", "metadata",
	} {
		if _, ok := decoded[key]; !ok {
			t.Fatalf("response object is missing required field %q", key)
		}
	}
	if string(decoded["output"]) != "null" {
		// A bare response has no output yet; the handlers always set [].
		t.Logf("output = %s", decoded["output"])
	}
}
