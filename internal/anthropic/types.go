// Package anthropic implements the Anthropic Messages API wire format.
//
// The gateway accepts Anthropic-shaped requests from clients and, when a relay
// speaks the same protocol, forwards them untouched (FR-6.4); otherwise
// internal/translate converts to and from OpenAI chat completions.
package anthropic

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// DefaultVersion is assumed when a client omits anthropic-version (FR-6.3).
const DefaultVersion = "2023-06-01"

// Request is a POST /v1/messages body.
type Request struct {
	Model         string          `json:"model"`
	MaxTokens     int             `json:"max_tokens"`
	System        json.RawMessage `json:"system,omitempty"`
	Messages      []Message       `json:"messages"`
	Temperature   *float64        `json:"temperature,omitempty"`
	TopP          *float64        `json:"top_p,omitempty"`
	TopK          *int            `json:"top_k,omitempty"`
	StopSequences []string        `json:"stop_sequences,omitempty"`
	Stream        bool            `json:"stream,omitempty"`
	Tools         []Tool          `json:"tools,omitempty"`
	ToolChoice    *ToolChoice     `json:"tool_choice,omitempty"`
	Metadata      json.RawMessage `json:"metadata,omitempty"`
	Thinking      json.RawMessage `json:"thinking,omitempty"`
}

// CountTokensRequest is a POST /v1/messages/count_tokens body. Unlike Messages,
// this endpoint does not require max_tokens (FR-6.2).
type CountTokensRequest struct {
	Model      string          `json:"model"`
	System     json.RawMessage `json:"system,omitempty"`
	Messages   []Message       `json:"messages"`
	Tools      []Tool          `json:"tools,omitempty"`
	ToolChoice *ToolChoice     `json:"tool_choice,omitempty"`
	Thinking   json.RawMessage `json:"thinking,omitempty"`
}

// ThinkingConfig is the stable subset of Anthropic's thinking configuration.
type ThinkingConfig struct {
	Type         string `json:"type"`
	BudgetTokens *int   `json:"budget_tokens,omitempty"`
	Display      string `json:"display,omitempty"`
}

// Message is one conversational turn.
type Message struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// Block is one content block. The fields used depend on Type:
//
//	text              -> Text
//	image             -> Source
//	tool_use          -> ID, Name, Input
//	tool_result       -> ToolUseID, Content, IsError
//	thinking          -> Thinking, Signature
//	redacted_thinking -> Data
type Block struct {
	Type string `json:"type"`

	Text string `json:"text,omitempty"`

	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
	Data      string `json:"data,omitempty"`

	Source *ImageSource `json:"source,omitempty"`

	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`

	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
}

// ImageSource is an inline or referenced image.
type ImageSource struct {
	Type      string `json:"type"` // "base64" or "url"
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
}

// Tool is a client-provided tool definition.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// ToolChoice constrains tool use.
type ToolChoice struct {
	Type                   string `json:"type"` // auto | any | tool | none
	Name                   string `json:"name,omitempty"`
	DisableParallelToolUse *bool  `json:"disable_parallel_tool_use,omitempty"`
}

// Response is a Messages API reply.
type Response struct {
	ID           string  `json:"id"`
	Type         string  `json:"type"`
	Role         string  `json:"role"`
	Model        string  `json:"model"`
	Content      []Block `json:"content"`
	StopReason   string  `json:"stop_reason"`
	StopSequence *string `json:"stop_sequence"`
	Usage        Usage   `json:"usage"`
}

// Usage is the token accounting shape Anthropic clients expect.
type Usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// CountTokensResponse is the exact token count returned by the upstream model.
type CountTokensResponse struct {
	InputTokens int `json:"input_tokens"`
}

// Stop reasons.
const (
	StopEndTurn   = "end_turn"
	StopMaxTokens = "max_tokens"
	StopToolUse   = "tool_use"
	StopSequence  = "stop_sequence"
	StopRefusal   = "refusal"
)

// Parse decodes and validates a request body.
func Parse(body []byte) (Request, error) {
	var req Request
	if err := json.Unmarshal(body, &req); err != nil {
		return Request{}, fmt.Errorf("invalid JSON body: %w", err)
	}
	if err := req.Validate(); err != nil {
		return Request{}, err
	}
	return req, nil
}

// ParseCountTokens decodes and validates a count_tokens request body.
func ParseCountTokens(body []byte) (CountTokensRequest, error) {
	var req CountTokensRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return CountTokensRequest{}, fmt.Errorf("invalid JSON body: %w", err)
	}
	if err := req.Validate(); err != nil {
		return CountTokensRequest{}, err
	}
	return req, nil
}

// Validate reports request-level problems that must become a 400.
func (r Request) Validate() error {
	if err := validateMessages(r.Messages); err != nil {
		return err
	}
	if r.MaxTokens <= 0 {
		// max_tokens is required by the Messages API, unlike OpenAI's optional
		// max_tokens — this is a common source of 400s when clients migrate.
		return errors.New("field 'max_tokens' is required and must be greater than 0")
	}
	return validateThinking(r.Thinking, &r.MaxTokens)
}

// Validate reports count_tokens request problems that must become a 400.
func (r CountTokensRequest) Validate() error {
	if err := validateMessages(r.Messages); err != nil {
		return err
	}
	return validateThinking(r.Thinking, nil)
}

func validateMessages(messages []Message) error {
	if len(messages) == 0 {
		return errors.New("field 'messages' is required and must not be empty")
	}
	for i, m := range messages {
		if m.Role != "user" && m.Role != "assistant" {
			return fmt.Errorf("messages[%d].role must be 'user' or 'assistant'", i)
		}
	}
	return nil
}

func thinkingConfig(raw json.RawMessage) (*ThinkingConfig, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var cfg ThinkingConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("field 'thinking' must be an object: %w", err)
	}
	if cfg.Type == "" {
		return nil, errors.New("field 'thinking.type' is required")
	}
	return &cfg, nil
}

func validateThinking(raw json.RawMessage, maxTokens *int) error {
	cfg, err := thinkingConfig(raw)
	if err != nil || cfg == nil {
		return err
	}
	switch cfg.Type {
	case "enabled":
		if cfg.BudgetTokens == nil {
			return errors.New("field 'thinking.budget_tokens' is required when thinking is enabled")
		}
		if *cfg.BudgetTokens < 1024 {
			return errors.New("field 'thinking.budget_tokens' must be at least 1024")
		}
		if maxTokens != nil && *cfg.BudgetTokens >= *maxTokens {
			return errors.New("field 'thinking.budget_tokens' must be less than 'max_tokens'")
		}
	case "disabled", "adaptive":
		if cfg.BudgetTokens != nil {
			return fmt.Errorf("field 'thinking.budget_tokens' is not valid when thinking.type is %q", cfg.Type)
		}
	default:
		return fmt.Errorf("field 'thinking.type' must be 'enabled', 'disabled', or 'adaptive', got %q", cfg.Type)
	}
	return nil
}

// RequiresNativeThinking reports whether lossless serving requires Anthropic Messages.
func (r Request) RequiresNativeThinking() bool {
	return requiresNativeThinking(r.Thinking, r.Messages)
}

func requiresNativeThinking(raw json.RawMessage, messages []Message) bool {
	cfg, err := thinkingConfig(raw)
	if err == nil && cfg != nil && cfg.Type != "disabled" {
		return true
	}
	for _, m := range messages {
		blocks, err := m.Blocks()
		if err != nil {
			continue
		}
		for _, b := range blocks {
			if b.Type == "thinking" || b.Type == "redacted_thinking" {
				return true
			}
		}
	}
	return false
}

// Blocks decodes a message's content into blocks, promoting a bare string.
func (m Message) Blocks() ([]Block, error) {
	if len(m.Content) == 0 {
		return nil, nil
	}
	var asString string
	if err := json.Unmarshal(m.Content, &asString); err == nil {
		if asString == "" {
			return nil, nil
		}
		return []Block{{Type: "text", Text: asString}}, nil
	}
	var blocks []Block
	if err := json.Unmarshal(m.Content, &blocks); err != nil {
		return nil, fmt.Errorf("content must be a string or an array of blocks: %w", err)
	}
	return blocks, nil
}

// SystemText flattens the system prompt, which may be a string or blocks.
func (r Request) SystemText() string {
	if len(r.System) == 0 {
		return ""
	}
	var asString string
	if err := json.Unmarshal(r.System, &asString); err == nil {
		return asString
	}
	var blocks []Block
	if err := json.Unmarshal(r.System, &blocks); err != nil {
		return ""
	}
	var b strings.Builder
	for i, blk := range blocks {
		if blk.Type != "text" && blk.Text == "" {
			continue
		}
		if i > 0 && b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(blk.Text)
	}
	return b.String()
}

// PromptBytes estimates the request's prompt size, used for the context filter.
func (r Request) PromptBytes() int { return promptBytes(r.System, r.Messages) }

// PromptBytes estimates the count_tokens prompt size for the context filter.
func (r CountTokensRequest) PromptBytes() int { return promptBytes(r.System, r.Messages) }

func promptBytes(system json.RawMessage, messages []Message) int {
	total := len(system)
	for _, m := range messages {
		total += len(m.Content)
	}
	return total
}

// HasVision reports whether any message carries an image block.
func (r Request) HasVision() bool { return hasVision(r.Messages) }

// HasVision reports whether a count_tokens request carries an image block.
func (r CountTokensRequest) HasVision() bool { return hasVision(r.Messages) }

func hasVision(messages []Message) bool {
	for _, m := range messages {
		blocks, err := m.Blocks()
		if err != nil {
			continue
		}
		for _, b := range blocks {
			switch b.Type {
			case "image", "document":
				return true
			}
		}
	}
	return false
}

// HasTools reports whether the request offers tools.
func (r Request) HasTools() bool { return len(r.Tools) > 0 }

// HasTools reports whether the count_tokens request offers tools.
func (r CountTokensRequest) HasTools() bool { return len(r.Tools) > 0 }

// Error is the Anthropic error envelope (FR-6.8).
type Error struct {
	Type  string      `json:"type"`
	Error ErrorDetail `json:"error"`
}

// ErrorDetail is the inner error object.
type ErrorDetail struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// ErrorTypeFor maps an HTTP status onto an Anthropic error type.
func ErrorTypeFor(status int) string {
	switch status {
	case 400:
		return "invalid_request_error"
	case 401:
		return "authentication_error"
	case 403:
		return "permission_error"
	case 404:
		return "not_found_error"
	case 413:
		return "request_too_large"
	case 429:
		return "rate_limit_error"
	case 529:
		return "overloaded_error"
	default:
		if status >= 500 {
			return "api_error"
		}
		return "invalid_request_error"
	}
}

// NewError builds the Anthropic envelope for a status and message.
func NewError(status int, message string) Error {
	return Error{Type: "error", Error: ErrorDetail{Type: ErrorTypeFor(status), Message: message}}
}
