package translate

import (
	"encoding/json"
	"strings"

	"llm-api-gateway/internal/anthropic"
)

// RequestToAnthropic converts an OpenAI chat completions request into an
// Anthropic Messages request (the reverse of RequestToOpenAI).
//
// This path is used when a relay only speaks the Messages API.
func RequestToAnthropic(req OpenAIRequest) (anthropic.Request, []string) {
	var dropped []string

	out := anthropic.Request{
		Model:       req.Model,
		Stream:      req.Stream,
		Temperature: req.Temperature,
		TopP:        req.TopP,
	}
	// max_tokens is required by Anthropic; fall back to a sane default when the
	// client omitted it (FR-6.5).
	out.MaxTokens = 1024
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		out.MaxTokens = *req.MaxTokens
	} else {
		dropped = append(dropped, "max_tokens(defaulted)")
	}
	if len(req.Stop) > 0 {
		out.StopSequences = req.Stop
	}
	if req.User != "" {
		out.Metadata = json.RawMessage(`{"user_id":` + quote(req.User) + `}`)
	}

	var systemParts []string
	for _, msg := range req.Messages {
		switch msg.Role {
		case "system", "developer":
			if text := contentText(msg.Content); text != "" {
				systemParts = append(systemParts, text)
			}
		case "user":
			out.Messages = append(out.Messages, anthropic.Message{
				Role:    "user",
				Content: userContentToBlocks(msg.Content),
			})
		case "assistant":
			out.Messages = append(out.Messages, anthropic.Message{
				Role:    "assistant",
				Content: assistantContentToBlocks(msg.Content, msg.ToolCalls),
			})
		case "tool", "function":
			out.Messages = append(out.Messages, anthropic.Message{
				Role: "user",
				Content: mustJSON([]anthropic.Block{{
					Type:      "tool_result",
					ToolUseID: msg.ToolCallID,
					Content:   json.RawMessage(quote(contentText(msg.Content))),
				}}),
			})
		default:
			dropped = append(dropped, "role:"+msg.Role)
		}
	}
	if len(systemParts) > 0 {
		out.System = json.RawMessage(quote(strings.Join(systemParts, "\n\n")))
	}

	for _, tool := range req.Tools {
		if tool.Type != "" && tool.Type != "function" {
			dropped = append(dropped, "tool:"+tool.Type)
			continue
		}
		out.Tools = append(out.Tools, anthropic.Tool{
			Name:        tool.Function.Name,
			Description: tool.Function.Description,
			InputSchema: tool.Function.Parameters,
		})
	}
	if tc, ok := toolChoiceToAnthropic(req.ToolChoice); ok {
		out.ToolChoice = tc
	} else if req.ToolChoice != nil {
		dropped = append(dropped, "tool_choice")
	}
	return out, dropped
}

// userContentToBlocks maps OpenAI user content onto Anthropic blocks.
func userContentToBlocks(content any) json.RawMessage {
	switch v := content.(type) {
	case nil:
		return mustJSON([]anthropic.Block{{Type: "text", Text: ""}})
	case string:
		return mustJSON([]anthropic.Block{{Type: "text", Text: v}})
	case []any:
		blocks := make([]anthropic.Block, 0, len(v))
		for _, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			switch m["type"] {
			case "text":
				if text, ok := m["text"].(string); ok {
					blocks = append(blocks, anthropic.Block{Type: "text", Text: text})
				}
			case "image_url":
				if source := imageURLFromPart(m); source != nil {
					blocks = append(blocks, anthropic.Block{Type: "image", Source: source})
				}
			}
		}
		if len(blocks) == 0 {
			blocks = append(blocks, anthropic.Block{Type: "text", Text: contentText(content)})
		}
		return mustJSON(blocks)
	default:
		return mustJSON([]anthropic.Block{{Type: "text", Text: contentText(content)}})
	}
}

// imageURLFromPart converts an OpenAI image_url part into an Anthropic source.
func imageURLFromPart(part map[string]any) *anthropic.ImageSource {
	raw, ok := part["image_url"]
	if !ok {
		return nil
	}
	url := ""
	switch v := raw.(type) {
	case string:
		url = v
	case map[string]any:
		if s, ok := v["url"].(string); ok {
			url = s
		}
	}
	if url == "" {
		return nil
	}
	if header, payload, found := strings.Cut(strings.TrimPrefix(url, "data:"), ";base64,"); found {
		return &anthropic.ImageSource{Type: "base64", MediaType: header, Data: payload}
	}
	return &anthropic.ImageSource{Type: "url", URL: url}
}

// assistantContentToBlocks maps an assistant turn, including tool calls.
func assistantContentToBlocks(content any, calls []OpenAIToolCall) json.RawMessage {
	blocks := make([]anthropic.Block, 0, len(calls)+1)
	if text := contentText(content); text != "" {
		blocks = append(blocks, anthropic.Block{Type: "text", Text: text})
	}
	for _, call := range calls {
		blocks = append(blocks, anthropic.Block{
			Type:  "tool_use",
			ID:    call.ID,
			Name:  call.Function.Name,
			Input: argumentsToInput(call.Function.Arguments),
		})
	}
	if len(blocks) == 0 {
		blocks = append(blocks, anthropic.Block{Type: "text", Text: ""})
	}
	return mustJSON(blocks)
}

// toolChoiceToAnthropic maps OpenAI tool_choice onto Anthropic's shape.
func toolChoiceToAnthropic(choice any) (*anthropic.ToolChoice, bool) {
	switch v := choice.(type) {
	case nil:
		return nil, true
	case string:
		switch v {
		case "auto":
			return &anthropic.ToolChoice{Type: "auto"}, true
		case "required":
			return &anthropic.ToolChoice{Type: "any"}, true
		case "none":
			return &anthropic.ToolChoice{Type: "none"}, true
		default:
			return nil, false
		}
	case map[string]any:
		fn, ok := v["function"].(map[string]any)
		if !ok {
			return nil, false
		}
		name, _ := fn["name"].(string)
		if name == "" {
			return nil, false
		}
		return &anthropic.ToolChoice{Type: "tool", Name: name}, true
	default:
		return nil, false
	}
}

// ResponseToOpenAI converts an Anthropic message into an OpenAI completion.
func ResponseToOpenAI(resp anthropic.Response) OpenAIResponse {
	out := OpenAIResponse{
		ID:      resp.ID,
		Object:  "chat.completion",
		Created: nowUnix(),
		Model:   resp.Model,
	}
	if out.ID == "" {
		out.ID = newID("chatcmpl")
	}

	msg := OpenAIMessage{Role: "assistant"}
	var textParts []string
	var calls []OpenAIToolCall
	for _, block := range resp.Content {
		switch block.Type {
		case "text":
			textParts = append(textParts, block.Text)
		case "tool_use":
			args := string(block.Input)
			if args == "" {
				args = "{}"
			}
			idx := len(calls)
			calls = append(calls, OpenAIToolCall{
				Index:    &idx,
				ID:       block.ID,
				Type:     "function",
				Function: OpenAIFunctionCall{Name: block.Name, Arguments: args},
			})
		}
	}
	msg.Content = strings.Join(textParts, "\n")
	if len(calls) > 0 {
		msg.ToolCalls = calls
	}

	out.Choices = []Choice{{
		Index:        0,
		Message:      &msg,
		FinishReason: stopReasonToFinishReason(resp.StopReason),
	}}
	out.Usage = &Usage{
		PromptTokens:     resp.Usage.InputTokens,
		CompletionTokens: resp.Usage.OutputTokens,
		TotalTokens:      resp.Usage.InputTokens + resp.Usage.OutputTokens,
	}
	return out
}

// --- helpers ---

func mustJSON(v any) json.RawMessage {
	data, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`[]`)
	}
	return data
}

// quote renders a string as a JSON string literal.
func quote(s string) string {
	data, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	return string(data)
}
