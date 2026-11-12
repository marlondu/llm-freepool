package translate

import (
	"encoding/json"
	"strings"

	"llm-api-gateway/internal/responses"
)

// defaultMaxOutputTokens is used when a Responses request omits
// max_output_tokens and the upstream only speaks Anthropic, which requires the
// field (FR-6.5 already does this for the chat path).
const defaultMaxOutputTokens = 1024

// ResponseRequestToOpenAI converts a Responses request into a chat
// completions request (FR-6.11).
//
// The returned dropped list names the accepted-but-untranslatable fields, which
// the gateway logs rather than forwards (FR-6.9, relaxed for translation: an
// unknown field cannot ride along on a rewritten body).
func ResponseRequestToOpenAI(req responses.Request, model string) (OpenAIRequest, []string) {
	var dropped []string
	out := OpenAIRequest{
		Model:       model,
		Stream:      req.Stream,
		Temperature: req.Temperature,
		TopP:        req.TopP,
		Metadata:    req.Metadata,
		User:        req.User,
	}

	if req.MaxOutputTokens != nil {
		maxOut := *req.MaxOutputTokens
		out.MaxTokens = &maxOut
	}
	if req.ParallelToolCalls != nil {
		out.ParallelToolCalls = req.ParallelToolCalls
	}
	if req.Reasoning != nil && req.Reasoning.Effort != "" {
		out.ReasoningEffort = req.Reasoning.Effort
	}
	if format := responseFormat(req.Text); len(format) > 0 {
		out.ResponseFormat = format
	}

	if text, ok := req.InstructionText(); ok {
		out.Messages = append(out.Messages, OpenAIMessage{Role: "system", Content: text})
	}

	for _, item := range req.InputItems() {
		switch item.Kind() {
		case "message":
			out.Messages = append(out.Messages, inputMessageToChat(item, &dropped)...)
		case "function_call":
			out.Messages = append(out.Messages, OpenAIMessage{
				Role:    "assistant",
				Content: "",
				ToolCalls: []OpenAIToolCall{{
					ID:       item.CallID,
					Type:     "function",
					Function: OpenAIFunctionCall{Name: item.Name, Arguments: item.Arguments},
				}},
			})
		case "function_call_output":
			out.Messages = append(out.Messages, OpenAIMessage{
				Role:       "tool",
				ToolCallID: item.CallID,
				Content:    item.OutputText(),
			})
		case "reasoning":
			// Replayed thinking items have no chat-completions counterpart; the
			// manual tool-call loop works without them.
			dropped = append(dropped, "reasoning item")
		default:
			// Parse rejects unknown types before reaching here.
			dropped = append(dropped, "input item:"+item.Kind())
		}
	}

	if text, ok := req.InputText(); ok {
		out.Messages = append(out.Messages, OpenAIMessage{Role: "user", Content: text})
	}

	for _, tool := range req.Tools {
		out.Tools = append(out.Tools, OpenAITool{
			Type: "function",
			Function: OpenAIFunctionDef{
				Name:        tool.Name,
				Description: tool.Description,
				Parameters:  tool.Parameters,
			},
		})
	}
	if len(req.ToolChoice) > 0 {
		if choice, ok := responseToolChoiceToChat(req.ToolChoice); ok {
			out.ToolChoice = choice
		} else {
			dropped = append(dropped, "tool_choice")
		}
	}

	for _, field := range []struct {
		name  string
		empty bool
	}{
		{"include", len(req.Include) == 0},
		{"truncation", req.Truncation == ""},
		{"max_tool_calls", req.MaxToolCalls == nil},
		{"service_tier", req.ServiceTier == ""},
		{"safety_identifier", req.SafetyIdentifier == ""},
	} {
		if !field.empty {
			dropped = append(dropped, field.name)
		}
	}

	if req.Stream {
		// Ask for usage on the final chunk: the Responses stream has to report
		// real token counts in response.completed.
		out.StreamOptions = &StreamOptions{IncludeUsage: true}
	}
	return out, dropped
}

// inputMessageToChat maps one input message item onto chat messages. A tool
// result inside the same message is not possible (each item is one role), so
// this only ever produces a single message.
func inputMessageToChat(item responses.InputItem, dropped *[]string) []OpenAIMessage {
	role := item.Role
	switch role {
	case "developer":
		// Responses has a developer role; chat has only system.
		role = "system"
		*dropped = append(*dropped, "developer role->system")
	case "system", "user", "assistant":
	default:
		role = "user"
	}

	parts, err := item.Parts()
	if err != nil {
		return []OpenAIMessage{{Role: role, Content: string(item.Content)}}
	}

	var text strings.Builder
	var chatParts []OpenAIContentPart
	hasNonText := false
	for _, part := range parts {
		switch part.Type {
		case "input_text", "output_text":
			text.WriteString(part.Text)
			chatParts = append(chatParts, OpenAIContentPart{Type: "text", Text: part.Text})
		case "input_image":
			hasNonText = true
			url := part.ImageURLText()
			if url == "" {
				*dropped = append(*dropped, "input_image(url)")
				continue
			}
			chatParts = append(chatParts, OpenAIContentPart{
				Type:     "image_url",
				ImageURL: &OpenAIImage{URL: url},
			})
		default:
			*dropped = append(*dropped, "content part:"+part.Type)
		}
	}

	// A single text part stays a plain string, which is what most relays
	// expect; anything else needs the parts array.
	if !hasNonText {
		return []OpenAIMessage{{Role: role, Content: text.String()}}
	}
	return []OpenAIMessage{{Role: role, Content: chatParts}}
}

// responseToolChoiceToChat maps a Responses tool_choice onto the chat shape.
func responseToolChoiceToChat(raw json.RawMessage) (any, bool) {
	var mode string
	if err := json.Unmarshal(raw, &mode); err == nil {
		switch mode {
		case "auto", "none", "required":
			return mode, true
		default:
			return nil, false
		}
	}
	var sel struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &sel); err != nil {
		return nil, false
	}
	if sel.Type != "function" || sel.Name == "" {
		return nil, false
	}
	return map[string]any{
		"type":     "function",
		"function": map[string]string{"name": sel.Name},
	}, true
}

// responseFormat converts the Responses text.format onto chat's
// response_format.
func responseFormat(text *responses.TextConfig) json.RawMessage {
	if text == nil || text.Format == nil {
		return nil
	}
	switch text.Format.Type {
	case "json_object":
		return json.RawMessage(`{"type":"json_object"}`)
	case "json_schema":
		format := map[string]any{
			"type": "json_schema",
			"json_schema": map[string]any{
				"name":   text.Format.Name,
				"schema": json.RawMessage(text.Format.Schema),
			},
		}
		if text.Format.Name == "" {
			format["json_schema"].(map[string]any)["name"] = "response"
		}
		if text.Format.Strict != nil {
			format["json_schema"].(map[string]any)["strict"] = *text.Format.Strict
		}
		data, err := json.Marshal(format)
		if err != nil {
			return nil
		}
		return data
	default:
		return nil
	}
}

// --- Chat completion -> Responses ---

// ResponseOptions carries what the chat completion does not know about the
// original request: the gateway echoes it into the Responses object.
type ResponseOptions struct {
	Model             string
	CreatedAt         float64
	Instructions      string
	HasInstructions   bool
	MaxOutputTokens   *int
	Temperature       *float64
	TopP              *float64
	Tools             []responses.Tool
	ToolChoice        json.RawMessage
	ParallelToolCalls bool
	Reasoning         *responses.Reasoning
	Text              *responses.TextConfig
	Metadata          map[string]string
	User              string
	Store             bool
}

// ResponseFromOpenAI converts a chat completion into a Responses object
// (FR-6.11).
//
// The output array carries text before function calls, and each output item
// gets a fresh identifier, because OpenAI's own responses do.
func ResponseFromOpenAI(chat OpenAIResponse, opts ResponseOptions) responses.Response {
	model := chat.Model
	if model == "" {
		model = opts.Model
	}

	out := responses.Response{
		ID:                 "resp_" + idSuffix(chat.ID, "resp"),
		Object:             "response",
		CreatedAt:          float64(chat.Created),
		Status:             "completed",
		Error:              nil,
		IncompleteDetails:  nil,
		Instructions:       nil,
		MaxOutputTokens:    opts.MaxOutputTokens,
		Model:              model,
		Output:             []any{},
		ParallelToolCalls:  opts.ParallelToolCalls,
		PreviousResponseID: nil,
		Reasoning:          opts.Reasoning,
		Store:              opts.Store,
		Temperature:        opts.Temperature,
		Text:               opts.Text,
		ToolChoice:         toolChoiceOrDefault(opts.ToolChoice),
		Tools:              opts.Tools,
		TopP:               opts.TopP,
		Truncation:         "disabled",
		Usage:              usageFromChat(chat.Usage),
		User:               userOrNull(opts.User),
		Metadata:           opts.Metadata,
	}
	if out.CreatedAt == 0 {
		out.CreatedAt = float64(nowUnix())
	}
	completedAt := out.CreatedAt
	out.CompletedAt = &completedAt
	if opts.HasInstructions {
		out.Instructions = opts.Instructions
	}
	if out.Metadata == nil {
		out.Metadata = map[string]string{}
	}

	if len(chat.Choices) > 0 {
		choice := chat.Choices[0]
		if msg := choice.Message; msg != nil {
			// The assistant turn is always rendered as a message item, even when
			// it only carries tool calls: OpenAI's Responses always leads with
			// the assistant message, and a client that walks output[] by type
			// would otherwise see a tool call with no turn to attach it to.
			text := contentText(msg.Content)
			if text != "" || len(msg.ToolCalls) > 0 {
				out.Output = append(out.Output, responses.MessageItem{
					ID:     "msg_" + idSuffix(chat.ID, "msg"),
					Type:   "message",
					Status: "completed",
					Role:   "assistant",
					Content: []responses.OutputPart{{
						Type:        "output_text",
						Text:        text,
						Annotations: []any{},
						Logprobs:    []any{},
					}},
				})
			}
			for _, call := range msg.ToolCalls {
				out.Output = append(out.Output, responses.FunctionCallItem{
					ID:        "fc_" + idSuffix(call.ID, "fc"),
					Type:      "function_call",
					Status:    "completed",
					CallID:    call.ID,
					Name:      call.Function.Name,
					Arguments: call.Function.Arguments,
				})
			}
		}
		if reason := choice.FinishReason; reason == "length" {
			out.Status = "incomplete"
			out.IncompleteDetails = &responses.IncompleteDetail{Reason: "max_output_tokens"}
		}
	}
	if len(out.Output) == 0 {
		// A refusal or an empty completion still needs a message item, or the
		// SDK's output_text helper returns nothing and clients look broken.
		out.Output = append(out.Output, responses.MessageItem{
			ID:      "msg_" + idSuffix(chat.ID, "msg"),
			Type:    "message",
			Status:  "completed",
			Role:    "assistant",
			Content: []responses.OutputPart{{Type: "output_text", Text: "", Annotations: []any{}, Logprobs: []any{}}},
		})
	}
	return out
}

// usageFromChat maps chat usage onto the Responses usage shape.
func usageFromChat(u *Usage) *responses.Usage {
	if u == nil {
		return nil
	}
	return &responses.Usage{
		InputTokens:  u.PromptTokens,
		OutputTokens: u.CompletionTokens,
		TotalTokens:  u.TotalTokens,
		InputTokensDetails: responses.InputTokensDetails{
			CachedTokens:     0,
			CacheWriteTokens: 0,
		},
		OutputTokensDetails: responses.OutputTokensDetails{ReasoningTokens: 0},
	}
}

// toolChoiceOrDefault keeps the object shape the SDK expects even when the
// client sent none.
func toolChoiceOrDefault(raw json.RawMessage) json.RawMessage {
	if len(raw) > 0 {
		return raw
	}
	return json.RawMessage(`"auto"`)
}

// userOrNull keeps "user" as null or a string, matching OpenAI's payloads.
func userOrNull(user string) any {
	if user == "" {
		return nil
	}
	return user
}

// idSuffix derives a stable suffix for a Responses id from an upstream id.
//
// Upstream ids already contain a dash (chatcmpl-..., msg_..., call_...); the
// prefix is dropped so the new prefix reads cleanly, and any remaining
// non-alphanumeric character is replaced rather than embedded.
func idSuffix(upstream, prefix string) string {
	upstream = strings.TrimSpace(upstream)
	if upstream == "" {
		return newID(prefix)[len(prefix)+1:]
	}
	if i := strings.IndexAny(upstream, "-_"); i >= 0 && i+1 < len(upstream) {
		upstream = upstream[i+1:]
	}
	var b strings.Builder
	for _, r := range upstream {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	return b.String()
}

// ResponseToResponsesOptions builds the echo fields from a Responses request.
func ResponseToResponsesOptions(req responses.Request, model string) ResponseOptions {
	opts := ResponseOptions{
		Model:             model,
		MaxOutputTokens:   req.MaxOutputTokens,
		Temperature:       req.Temperature,
		TopP:              req.TopP,
		Tools:             req.Tools,
		ToolChoice:        toolChoiceOrDefault(req.ToolChoice),
		ParallelToolCalls: req.ParallelToolCalls == nil || *req.ParallelToolCalls,
		Reasoning:         req.Reasoning,
		Text:              req.Text,
		Metadata:          req.Metadata,
		User:              req.User,
		Store:             req.Store != nil && *req.Store,
	}
	if opts.Metadata == nil {
		opts.Metadata = map[string]string{}
	}
	if text, ok := req.InstructionText(); ok {
		opts.Instructions = text
		opts.HasInstructions = true
	}
	return opts
}
