package translate

import (
	"encoding/json"
	"strings"

	"llm-api-gateway/internal/anthropic"
)

// RequestToOpenAI converts an Anthropic Messages request into an OpenAI chat
// completions request (FR-6.5).
//
// Notable mappings:
//
//	system (string or blocks)  -> a leading system message
//	max_tokens (required)      -> max_tokens
//	stop_sequences             -> stop
//	tools[{name,input_schema}] -> tools[{type:function,function:{...}}]
//	tool_choice any            -> "required"
//	tool_result blocks         -> separate role:"tool" messages
//	image blocks               -> image_url content parts (data: URLs)
//	top_k                      -> dropped (no OpenAI equivalent)
func RequestToOpenAI(req anthropic.Request) (OpenAIRequest, []string) {
	var dropped []string
	out := OpenAIRequest{
		Model:       req.Model,
		Stream:      req.Stream,
		Temperature: req.Temperature,
		TopP:        req.TopP,
		Stop:        req.StopSequences,
	}
	maxTokens := req.MaxTokens
	out.MaxTokens = &maxTokens

	if req.TopK != nil {
		dropped = append(dropped, "top_k")
	}
	if len(req.Thinking) > 0 {
		var cfg struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(req.Thinking, &cfg); err != nil || cfg.Type != "disabled" {
			dropped = append(dropped, "thinking")
		}
	}

	if system := req.SystemText(); system != "" {
		out.Messages = append(out.Messages, OpenAIMessage{Role: "system", Content: system})
	}
	if len(req.Metadata) > 0 {
		// Anthropic's metadata.user_id is the only field OpenAI understands.
		var meta struct {
			UserID string `json:"user_id"`
		}
		if err := json.Unmarshal(req.Metadata, &meta); err == nil && meta.UserID != "" {
			out.User = meta.UserID
		}
	}

	for _, msg := range req.Messages {
		blocks, err := msg.Blocks()
		if err != nil {
			// A malformed content field is passed through as text so the
			// upstream produces the error rather than the gateway guessing.
			out.Messages = append(out.Messages, OpenAIMessage{Role: msg.Role, Content: string(msg.Content)})
			continue
		}
		out.Messages = append(out.Messages, blocksToMessages(msg.Role, blocks, &dropped)...)
	}

	for _, tool := range req.Tools {
		out.Tools = append(out.Tools, OpenAITool{
			Type: "function",
			Function: OpenAIFunctionDef{
				Name:        tool.Name,
				Description: tool.Description,
				Parameters:  tool.InputSchema,
			},
		})
	}
	if req.ToolChoice != nil {
		out.ToolChoice = toolChoiceToOpenAI(*req.ToolChoice)
	}
	if req.Stream {
		// Ask for usage on the final chunk so the Anthropic message_delta can
		// report real token counts.
		out.StreamOptions = &StreamOptions{IncludeUsage: true}
	}
	return out, dropped
}

// blocksToMessages flattens one Anthropic message into OpenAI messages.
//
// Anthropic packs tool results into a user message; OpenAI wants each result in
// its own role:"tool" message, so a single Anthropic message can become several.
func blocksToMessages(role string, blocks []anthropic.Block, dropped *[]string) []OpenAIMessage {
	var text strings.Builder
	var parts []OpenAIContentPart
	var toolCalls []OpenAIToolCall
	var results []OpenAIMessage
	hasParts := false

	for _, b := range blocks {
		switch b.Type {
		case "text":
			if hasParts {
				parts = append(parts, OpenAIContentPart{Type: "text", Text: b.Text})
			} else {
				text.WriteString(b.Text)
			}

		case "image":
			if !hasParts {
				hasParts = true
				if text.Len() > 0 {
					parts = append(parts, OpenAIContentPart{Type: "text", Text: text.String()})
				}
			}
			url := imageURL(b.Source)
			if url == "" {
				*dropped = append(*dropped, "image(source)")
				continue
			}
			parts = append(parts, OpenAIContentPart{
				Type:     "image_url",
				ImageURL: &OpenAIImage{URL: url},
			})

		case "tool_use":
			args := string(b.Input)
			if args == "" {
				args = "{}"
			}
			toolCalls = append(toolCalls, OpenAIToolCall{
				ID:       b.ID,
				Type:     "function",
				Function: OpenAIFunctionCall{Name: b.Name, Arguments: args},
			})

		case "tool_result":
			results = append(results, OpenAIMessage{
				Role:       "tool",
				ToolCallID: b.ToolUseID,
				Content:    toolResultText(b.Content),
			})

		case "thinking", "redacted_thinking":
			*dropped = append(*dropped, b.Type)

		default:
			*dropped = append(*dropped, "block:"+b.Type)
		}
	}

	msg := OpenAIMessage{Role: role}
	switch {
	case hasParts:
		msg.Content = parts
	case text.Len() > 0:
		msg.Content = text.String()
	}
	if len(toolCalls) > 0 {
		msg.ToolCalls = toolCalls
	}
	hasContent := msg.Content != nil || len(msg.ToolCalls) > 0

	// Tool results must directly follow the assistant message that requested
	// them (OpenAI enforces that adjacency), so they are emitted before any
	// text that shares the same Anthropic turn.
	switch {
	case len(results) > 0 && hasContent:
		return append(results, msg)
	case len(results) > 0:
		return results
	default:
		if !hasContent {
			// Keep the turn rather than sending null content.
			msg.Content = ""
		}
		return []OpenAIMessage{msg}
	}
}

// imageURL renders an Anthropic image source as an OpenAI image URL.
func imageURL(src *anthropic.ImageSource) string {
	if src == nil {
		return ""
	}
	switch src.Type {
	case "base64":
		if src.Data == "" || src.MediaType == "" {
			return ""
		}
		return "data:" + src.MediaType + ";base64," + src.Data
	case "url":
		return src.URL
	default:
		return ""
	}
}

// toolResultText flattens a tool_result content field (string or blocks).
func toolResultText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		return asString
	}
	var blocks []anthropic.Block
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return string(raw)
	}
	parts := make([]string, 0, len(blocks))
	for _, b := range blocks {
		if b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// toolChoiceToOpenAI maps Anthropic tool_choice onto OpenAI's shape.
func toolChoiceToOpenAI(tc anthropic.ToolChoice) any {
	switch tc.Type {
	case "auto":
		return "auto"
	case "any":
		return "required"
	case "none":
		return "none"
	case "tool":
		if tc.Name == "" {
			return "required"
		}
		return map[string]any{
			"type":     "function",
			"function": map[string]string{"name": tc.Name},
		}
	default:
		return "auto"
	}
}

// ResponseToAnthropic converts an OpenAI completion into an Anthropic message.
func ResponseToAnthropic(resp OpenAIResponse) anthropic.Response {
	out := anthropic.Response{
		ID:           resp.ID,
		Type:         "message",
		Role:         "assistant",
		Model:        resp.Model,
		Content:      []anthropic.Block{},
		StopReason:   anthropic.StopEndTurn,
		StopSequence: nil,
	}
	if out.ID == "" {
		out.ID = newID("msg")
	}

	if len(resp.Choices) > 0 {
		choice := resp.Choices[0]
		if msg := choice.Message; msg != nil {
			if text := contentText(msg.Content); text != "" {
				out.Content = append(out.Content, anthropic.Block{Type: "text", Text: text})
			}
			for _, call := range msg.ToolCalls {
				out.Content = append(out.Content, anthropic.Block{
					Type:  "tool_use",
					ID:    call.ID,
					Name:  call.Function.Name,
					Input: argumentsToInput(call.Function.Arguments),
				})
			}
		}
		if reason := finishReasonToStopReason(choice.FinishReason); reason != "" {
			out.StopReason = reason
		}
	}

	if resp.Usage != nil {
		out.Usage = anthropic.Usage{
			InputTokens:  resp.Usage.PromptTokens,
			OutputTokens: resp.Usage.CompletionTokens,
		}
	}
	if len(out.Content) == 0 {
		out.Content = append(out.Content, anthropic.Block{Type: "text", Text: ""})
	}
	return out
}

// contentText flattens an OpenAI message content field.
func contentText(content any) string {
	switch v := content.(type) {
	case nil:
		return ""
	case string:
		return v
	case []any:
		var parts []string
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if text, ok := m["text"].(string); ok {
					parts = append(parts, text)
				}
			}
		}
		return strings.Join(parts, "")
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			return ""
		}
		return string(raw)
	}
}

// argumentsToInput turns a JSON argument string into an Anthropic input object.
func argumentsToInput(args string) json.RawMessage {
	args = strings.TrimSpace(args)
	if args == "" {
		return json.RawMessage(`{}`)
	}
	if !json.Valid([]byte(args)) {
		// Some models emit partial or invalid JSON; wrap it so the client still
		// receives something parseable instead of a broken object.
		wrapped, err := json.Marshal(map[string]string{"_raw": args})
		if err != nil {
			return json.RawMessage(`{}`)
		}
		return wrapped
	}
	return json.RawMessage(args)
}

// UsageFromOpenAI converts usage for direct assignment.
func UsageFromOpenAI(u *Usage) anthropic.Usage {
	if u == nil {
		return anthropic.Usage{}
	}
	return anthropic.Usage{InputTokens: u.PromptTokens, OutputTokens: u.CompletionTokens}
}

// String renders a dropped-field list for the request log (FR-6.9).
func DescribeDropped(dropped []string) string {
	if len(dropped) == 0 {
		return ""
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(dropped))
	for _, d := range dropped {
		if seen[d] {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}
	return "dropped fields without an OpenAI equivalent: " + strings.Join(out, ", ")
}
