package responses

import (
	"encoding/json"
	"fmt"
)

// Problem is a request the gateway understands but cannot serve as asked.
//
// Code and Param go straight into the OpenAI error envelope, so a client can
// branch on the code and point at the offending field instead of parsing prose.
type Problem struct {
	Code    string
	Param   string
	Message string
}

func (p *Problem) Error() string { return p.Message }

func problem(code, param, message string) *Problem {
	return &Problem{Code: code, Param: param, Message: message}
}

// Parse decodes and validates a Responses request.
//
// It rejects the capabilities this gateway cannot provide (conversation state,
// background mode, built-in tools, file/audio inputs) rather than ignoring
// them: silently dropping them would make the client believe the feature
// worked (FR-6.11).
func Parse(body []byte) (Request, error) {
	var req Request
	if err := json.Unmarshal(body, &req); err != nil {
		return Request{}, fmt.Errorf("invalid JSON body: %w", err)
	}
	if err := req.parseInput(); err != nil {
		return Request{}, err
	}
	if err := req.parseInstructions(); err != nil {
		return Request{}, err
	}
	if err := req.validate(); err != nil {
		return Request{}, err
	}
	return req, nil
}

func (r *Request) parseInput() error {
	if len(r.Input) == 0 || string(r.Input) == "null" {
		return problem("missing_input", "input", "field 'input' is required")
	}
	var text string
	if err := json.Unmarshal(r.Input, &text); err == nil {
		r.inputText = &text
		return nil
	}
	var items []InputItem
	if err := json.Unmarshal(r.Input, &items); err != nil {
		return problem("invalid_input", "input", "field 'input' must be a string or an array of input items")
	}
	if len(items) == 0 {
		return problem("missing_input", "input", "field 'input' must not be empty")
	}
	r.inputItems = items
	return nil
}

func (r *Request) parseInstructions() error {
	if len(r.Instructions) == 0 || string(r.Instructions) == "null" {
		return nil
	}
	var text string
	if err := json.Unmarshal(r.Instructions, &text); err != nil {
		return problem("unsupported_instructions", "instructions",
			"field 'instructions' must be a string; arrays of input items are not supported")
	}
	r.instructionText = &text
	return nil
}

func (r *Request) validate() error {
	if r.PreviousResponseID != "" {
		return problem("unsupported_previous_response_id", "previous_response_id",
			"this gateway is stateless and cannot resolve previous_response_id; "+
				"send the full conversation in 'input' on every request")
	}
	if r.Store != nil && *r.Store {
		return problem("unsupported_store", "store",
			"this gateway does not persist responses; omit 'store' or set it to false")
	}
	if r.Background != nil && *r.Background {
		return problem("unsupported_background", "background",
			"background responses are not supported; set 'background' to false")
	}
	if len(r.Conversation) > 0 && string(r.Conversation) != "null" {
		return problem("unsupported_conversation", "conversation",
			"conversations are not stored by this gateway; send the full history in 'input'")
	}
	if len(r.Prompt) > 0 && string(r.Prompt) != "null" {
		return problem("unsupported_prompt", "prompt",
			"prompt templates are not supported; inline the prompt text in 'input'")
	}
	if r.MaxOutputTokens != nil && *r.MaxOutputTokens <= 0 {
		return problem("invalid_input", "max_output_tokens",
			"field 'max_output_tokens' must be greater than 0")
	}

	for i, tool := range r.Tools {
		kind := tool.Type
		if kind == "" {
			kind = "function"
		}
		if kind != "function" {
			return problem("unsupported_tool", fmt.Sprintf("tools[%d].type", i),
				fmt.Sprintf("tool type %q is not executable by this gateway; only function tools are supported", tool.Type))
		}
		if tool.Name == "" {
			return problem("invalid_tool", fmt.Sprintf("tools[%d].name", i),
				"function tools require a name")
		}
	}

	if err := validateToolChoice(r.ToolChoice); err != nil {
		return err
	}
	if err := validateTextFormat(r.Text); err != nil {
		return err
	}

	for i, item := range r.InputItems() {
		if err := validateInputItem(i, item); err != nil {
			return err
		}
	}
	return nil
}

func validateInputItem(index int, item InputItem) error {
	param := func(field string) string { return fmt.Sprintf("input[%d].%s", index, field) }

	switch item.Kind() {
	case "message":
		switch item.Role {
		case "user", "assistant", "system", "developer":
		default:
			return problem("invalid_input", param("role"),
				fmt.Sprintf("input[%d].role must be 'user', 'assistant', 'system', or 'developer'", index))
		}
		if len(item.Content) == 0 || string(item.Content) == "null" {
			return problem("invalid_input", param("content"),
				fmt.Sprintf("input[%d].content is required", index))
		}
		parts, err := item.Parts()
		if err != nil {
			return problem("invalid_input", param("content"),
				fmt.Sprintf("input[%d].content must be a string or an array of content parts", index))
		}
		for j, part := range parts {
			partParam := fmt.Sprintf("input[%d].content[%d]", index, j)
			switch part.Type {
			case "input_text":
				// Free-form text, including an empty string.
			case "output_text":
				// An assistant turn replayed by the client. The gateway flattens
				// it to text during translation.
			case "input_image":
				if part.FileID != "" {
					return problem("unsupported_input", partParam+".file_id",
						"file-based images are not supported; pass an image URL or a data URL")
				}
				if part.ImageURLText() == "" {
					return problem("invalid_input", partParam+".image_url",
						"input_image requires 'image_url'")
				}
			case "input_file", "input_audio":
				return problem("unsupported_input", partParam,
					fmt.Sprintf("content type %q is not supported", part.Type))
			default:
				return problem("unsupported_input", partParam,
					fmt.Sprintf("unsupported content type %q", part.Type))
			}
		}

	case "function_call":
		if item.CallID == "" {
			return problem("invalid_input", param("call_id"),
				fmt.Sprintf("input[%d].call_id is required for function_call", index))
		}
		if item.Name == "" {
			return problem("invalid_input", param("name"),
				fmt.Sprintf("input[%d].name is required for function_call", index))
		}

	case "function_call_output":
		if item.CallID == "" {
			return problem("invalid_input", param("call_id"),
				fmt.Sprintf("input[%d].call_id is required for function_call_output", index))
		}
		var text string
		if json.Unmarshal(item.Output, &text) != nil {
			var parts []ContentPart
			if err := json.Unmarshal(item.Output, &parts); err != nil {
				return problem("invalid_input", param("output"),
					fmt.Sprintf("input[%d].output must be a string or an array of input content parts", index))
			}
			for j, part := range parts {
				if part.Type != "input_text" {
					return problem("unsupported_input", fmt.Sprintf("input[%d].output[%d]", index, j),
						"function_call_output only supports text output")
				}
			}
		}

	case "reasoning":
		// Accepted and dropped during translation: a manual function-calling
		// loop replays these items, and rejecting them would break the loop.
		// See parse.go's package comment and the dropped-field log.

	case "item_reference":
		return problem("unsupported_item_reference", fmt.Sprintf("input[%d]", index),
			"item references cannot be resolved because this gateway does not store responses")

	case "":
		return problem("invalid_input", param("type"),
			fmt.Sprintf("input[%d] must have a 'type' or a 'role'", index))

	default:
		return problem("unsupported_input_type", param("type"),
			fmt.Sprintf("input item type %q is not supported", item.Kind()))
	}
	return nil
}

func validateToolChoice(raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var mode string
	if err := json.Unmarshal(raw, &mode); err == nil {
		switch mode {
		case "auto", "none", "required":
			return nil
		default:
			return problem("invalid_tool_choice", "tool_choice",
				fmt.Sprintf("tool_choice must be 'auto', 'none', or 'required', got %q", mode))
		}
	}
	var obj struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return problem("invalid_tool_choice", "tool_choice",
			"tool_choice must be a string or a function selection object")
	}
	if obj.Type != "function" || obj.Name == "" {
		return problem("unsupported_tool_choice", "tool_choice",
			"only {type:'function', name:'...'} tool choices are supported")
	}
	return nil
}

func validateTextFormat(text *TextConfig) error {
	if text == nil || text.Format == nil {
		return nil
	}
	switch text.Format.Type {
	case "", "text", "json_object":
		return nil
	case "json_schema":
		var raw any
		if err := json.Unmarshal(text.Format.Schema, &raw); err != nil {
			return problem("invalid_text_format", "text.format.schema",
				"json_schema output requires a valid JSON 'schema'")
		}
		if obj, ok := raw.(map[string]any); !ok || len(obj) == 0 {
			return problem("invalid_text_format", "text.format.schema",
				"json_schema output requires a non-empty object 'schema'")
		}
		return nil
	default:
		return problem("unsupported_text_format", "text.format.type",
			fmt.Sprintf("text format %q is not supported", text.Format.Type))
	}
}
