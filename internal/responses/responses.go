// Package responses implements the OpenAI Responses API wire format (FR-6.11).
//
// The gateway accepts Responses-shaped requests from clients and always
// translates them to chat completions: no configured relay speaks a conforming
// upstream Responses API, and OpenRouter's variant is stateless with different
// stream event names (D21). internal/translate owns the conversion; this
// package owns the shapes and the request validation.
package responses

import (
	"encoding/json"
	"strings"
)

// Request is a POST /v1/responses body.
//
// Only the fields the gateway can honour are typed. The rest are either
// validated and rejected (see parse.go) or accepted and dropped with a log
// entry, because a translated path cannot forward unknown fields the way the
// chat-completions passthrough does (FR-6.9).
type Request struct {
	Model              string            `json:"model"`
	Input              json.RawMessage   `json:"input"`
	Instructions       json.RawMessage   `json:"instructions,omitempty"`
	MaxOutputTokens    *int              `json:"max_output_tokens,omitempty"`
	Temperature        *float64          `json:"temperature,omitempty"`
	TopP               *float64          `json:"top_p,omitempty"`
	Stream             bool              `json:"stream,omitempty"`
	Store              *bool             `json:"store,omitempty"`
	Background         *bool             `json:"background,omitempty"`
	PreviousResponseID string            `json:"previous_response_id,omitempty"`
	Conversation       json.RawMessage   `json:"conversation,omitempty"`
	Tools              []Tool            `json:"tools,omitempty"`
	ToolChoice         json.RawMessage   `json:"tool_choice,omitempty"`
	ParallelToolCalls  *bool             `json:"parallel_tool_calls,omitempty"`
	Text               *TextConfig       `json:"text,omitempty"`
	Reasoning          *Reasoning        `json:"reasoning,omitempty"`
	Metadata           map[string]string `json:"metadata,omitempty"`
	Prompt             json.RawMessage   `json:"prompt,omitempty"`
	Include            []string          `json:"include,omitempty"`
	Truncation         string            `json:"truncation,omitempty"`
	MaxToolCalls       *int              `json:"max_tool_calls,omitempty"`
	ServiceTier        string            `json:"service_tier,omitempty"`
	SafetyIdentifier   string            `json:"safety_identifier,omitempty"`
	User               string            `json:"user,omitempty"`

	// Decoded once by Parse so routing and translation do not re-parse the
	// same JSON on every attempt. Unexported, so they never reach a response.
	inputText       *string
	inputItems      []InputItem
	instructionText *string
}

// InputItem is one element of the structured input array. The fields used
// depend on Type (or, for the easy form, on Role being set).
type InputItem struct {
	Type      string          `json:"type,omitempty"`
	Role      string          `json:"role,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
	CallID    string          `json:"call_id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Arguments string          `json:"arguments,omitempty"`
	Output    json.RawMessage `json:"output,omitempty"`
	ID        string          `json:"id,omitempty"`
}

// Kind returns the item type, treating a bare role+content object as a message
// (OpenAI calls this the "easy" input form).
func (i InputItem) Kind() string {
	if i.Type != "" {
		return i.Type
	}
	if i.Role != "" {
		return "message"
	}
	return ""
}

// Parts decodes a message's content, which may be a plain string or an array of
// content parts.
func (i InputItem) Parts() ([]ContentPart, error) {
	if len(i.Content) == 0 {
		return nil, nil
	}
	var text string
	if err := json.Unmarshal(i.Content, &text); err == nil {
		return []ContentPart{{Type: "input_text", Text: text}}, nil
	}
	var parts []ContentPart
	if err := json.Unmarshal(i.Content, &parts); err != nil {
		return nil, err
	}
	return parts, nil
}

// OutputText flattens a function_call_output payload, which is a string or an
// array of input content parts.
func (i InputItem) OutputText() string {
	if len(i.Output) == 0 {
		return ""
	}
	var text string
	if err := json.Unmarshal(i.Output, &text); err == nil {
		return text
	}
	var parts []ContentPart
	if err := json.Unmarshal(i.Output, &parts); err != nil {
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		if p.Type == "input_text" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// ContentPart is one element of a message's content array.
type ContentPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	ImageURL json.RawMessage `json:"image_url,omitempty"`
	FileID   string          `json:"file_id,omitempty"`
	Detail   string          `json:"detail,omitempty"`
}

// ImageURLText returns the image URL, accepting both the Responses string form
// and the chat-completions object form.
func (p ContentPart) ImageURLText() string {
	if len(p.ImageURL) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(p.ImageURL, &s); err == nil {
		return s
	}
	var obj struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(p.ImageURL, &obj); err == nil {
		return obj.URL
	}
	return ""
}

// Tool is a tool the model may call. Only function tools are executable by the
// gateway; built-in tools are rejected in parse.go.
type Tool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name,omitempty"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}

// TextConfig is the "text" request field.
type TextConfig struct {
	Format *Format `json:"format,omitempty"`
}

// Format describes the requested output format.
type Format struct {
	Type   string          `json:"type"`
	Name   string          `json:"name,omitempty"`
	Schema json.RawMessage `json:"schema,omitempty"`
	Strict *bool           `json:"strict,omitempty"`
}

// Reasoning is the "reasoning" request field.
type Reasoning struct {
	Effort  string `json:"effort,omitempty"`
	Summary string `json:"summary,omitempty"`
}

// Response is the object returned by POST /v1/responses.
//
// All fields the official SDK's Response model requires are always present;
// optional fields marshal as null, matching OpenAI's own example payloads.
type Response struct {
	ID                 string            `json:"id"`
	Object             string            `json:"object"`
	CreatedAt          float64           `json:"created_at"`
	Status             string            `json:"status"`
	Error              any               `json:"error"`
	IncompleteDetails  *IncompleteDetail `json:"incomplete_details"`
	Instructions       any               `json:"instructions"`
	MaxOutputTokens    *int              `json:"max_output_tokens"`
	Model              string            `json:"model"`
	Output             []any             `json:"output"`
	ParallelToolCalls  bool              `json:"parallel_tool_calls"`
	PreviousResponseID any               `json:"previous_response_id"`
	Reasoning          *Reasoning        `json:"reasoning"`
	Store              bool              `json:"store"`
	Temperature        *float64          `json:"temperature"`
	Text               *TextConfig       `json:"text"`
	ToolChoice         json.RawMessage   `json:"tool_choice"`
	Tools              []Tool            `json:"tools"`
	TopP               *float64          `json:"top_p"`
	Truncation         string            `json:"truncation"`
	Usage              *Usage            `json:"usage"`
	User               any               `json:"user"`
	Metadata           map[string]string `json:"metadata"`
	CompletedAt        *float64          `json:"completed_at,omitempty"`
}

// IncompleteDetail explains why a response stopped early.
type IncompleteDetail struct {
	Reason string `json:"reason"`
}

// MessageItem is an assistant message in the output array.
type MessageItem struct {
	ID      string       `json:"id"`
	Type    string       `json:"type"`
	Status  string       `json:"status"`
	Role    string       `json:"role"`
	Content []OutputPart `json:"content"`
}

// OutputPart is one content part of an assistant message.
type OutputPart struct {
	Type        string `json:"type"`
	Text        string `json:"text"`
	Annotations []any  `json:"annotations"`
	Logprobs    []any  `json:"logprobs"`
}

// FunctionCallItem is a function call in the output array.
type FunctionCallItem struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Status    string `json:"status"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Usage is the Responses token accounting shape. The detail objects are always
// present because the SDK models them as required.
type Usage struct {
	InputTokens         int                 `json:"input_tokens"`
	InputTokensDetails  InputTokensDetails  `json:"input_tokens_details"`
	OutputTokens        int                 `json:"output_tokens"`
	OutputTokensDetails OutputTokensDetails `json:"output_tokens_details"`
	TotalTokens         int                 `json:"total_tokens"`
}

// InputTokensDetails breaks down the prompt tokens.
type InputTokensDetails struct {
	CachedTokens     int `json:"cached_tokens"`
	CacheWriteTokens int `json:"cache_write_tokens"`
}

// OutputTokensDetails breaks down the completion tokens.
type OutputTokensDetails struct {
	ReasoningTokens int `json:"reasoning_tokens"`
}

// InputText returns the string form of "input", if the client used it.
func (r Request) InputText() (string, bool) {
	if r.inputText != nil {
		return *r.inputText, true
	}
	var s string
	if err := json.Unmarshal(r.Input, &s); err == nil {
		return s, true
	}
	return "", false
}

// InputItems returns the structured form of "input".
func (r Request) InputItems() []InputItem {
	if r.inputItems != nil {
		return r.inputItems
	}
	var items []InputItem
	if err := json.Unmarshal(r.Input, &items); err == nil {
		return items
	}
	return nil
}

// InstructionText returns "instructions" when it is a string.
func (r Request) InstructionText() (string, bool) {
	if r.instructionText != nil {
		return *r.instructionText, true
	}
	if len(r.Instructions) == 0 {
		return "", false
	}
	var s string
	if err := json.Unmarshal(r.Instructions, &s); err == nil {
		return s, true
	}
	return "", false
}

// MaxOutputTokensValue returns max_output_tokens, or 0 when unset.
func (r Request) MaxOutputTokensValue() int {
	if r.MaxOutputTokens == nil {
		return 0
	}
	return *r.MaxOutputTokens
}

// PromptBytes estimates the prompt size for the context filter.
func (r Request) PromptBytes() int { return len(r.Input) + len(r.Instructions) }

// HasTools reports whether the request offers function tools.
func (r Request) HasTools() bool { return len(r.Tools) > 0 }

// HasVision reports whether any input part carries an image.
func (r Request) HasVision() bool {
	for _, item := range r.InputItems() {
		parts, err := item.Parts()
		if err != nil {
			continue
		}
		for _, p := range parts {
			if p.Type == "input_image" {
				return true
			}
		}
	}
	return false
}

// WantsJSON reports whether the request asks for structured output.
func (r Request) WantsJSON() bool {
	if r.Text == nil || r.Text.Format == nil {
		return false
	}
	switch r.Text.Format.Type {
	case "json_object", "json_schema":
		return true
	}
	return false
}
