package translate

import (
	"encoding/json"
	"strings"

	"llm-api-gateway/internal/anthropic"
	"llm-api-gateway/internal/sse"
)

// AssembleAnthropicResponse folds Anthropic SSE events back into one message.
//
// It is used when a relay ignores stream=false, and as a reference for tests:
// whatever a streaming client sees, a non-streaming one must see the same
// content.
func AssembleAnthropicResponse(events []sse.Event) anthropic.Response {
	out := anthropic.Response{
		Type:    "message",
		Role:    "assistant",
		Content: []anthropic.Block{},
	}
	var text strings.Builder
	blocks := map[int]*anthropic.Block{}
	toolJSON := map[int]*strings.Builder{}
	var order []int

	for _, ev := range events {
		var payload struct {
			Type    string `json:"type"`
			Index   int    `json:"index"`
			Message *struct {
				ID    string `json:"id"`
				Model string `json:"model"`
				Usage *struct {
					InputTokens  int `json:"input_tokens"`
					OutputTokens int `json:"output_tokens"`
				} `json:"usage"`
			} `json:"message"`
			ContentBlock *struct {
				Type  string          `json:"type"`
				ID    string          `json:"id"`
				Name  string          `json:"name"`
				Text  string          `json:"text"`
				Input json.RawMessage `json:"input"`
			} `json:"content_block"`
			Delta *struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				PartialJSON string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
			} `json:"delta"`
			Usage *struct {
				InputTokens  int `json:"input_tokens"`
				OutputTokens int `json:"output_tokens"`
			} `json:"usage"`
		}
		if ev.Data != "" {
			if err := json.Unmarshal([]byte(ev.Data), &payload); err != nil {
				continue
			}
		}
		kind := payload.Type
		if kind == "" {
			kind = ev.Name
		}

		switch kind {
		case "message_start":
			if payload.Message != nil {
				out.ID = payload.Message.ID
				out.Model = payload.Message.Model
				if u := payload.Message.Usage; u != nil {
					out.Usage.InputTokens = u.InputTokens
				}
			}
		case "content_block_start":
			if block := payload.ContentBlock; block != nil {
				b := anthropic.Block{Type: block.Type, ID: block.ID, Name: block.Name}
				if block.Type == "text" {
					b.Text = block.Text
				}
				blocks[payload.Index] = &b
				order = append(order, payload.Index)
			}
		case "content_block_delta":
			if delta := payload.Delta; delta != nil {
				switch delta.Type {
				case "text_delta":
					text.WriteString(delta.Text)
				case "input_json_delta":
					if _, ok := blocks[payload.Index]; ok {
						if toolJSON[payload.Index] == nil {
							toolJSON[payload.Index] = &strings.Builder{}
						}
						toolJSON[payload.Index].WriteString(delta.PartialJSON)
					}
				}
			}
		case "message_delta":
			if delta := payload.Delta; delta != nil && delta.StopReason != "" {
				out.StopReason = delta.StopReason
			}
			if u := payload.Usage; u != nil {
				out.Usage.OutputTokens = u.OutputTokens
				if u.InputTokens > 0 {
					out.Usage.InputTokens = u.InputTokens
				}
			}
		}
	}

	// Content order must follow the block indices, not the map iteration order.
	for _, index := range order {
		b := blocks[index]
		if b == nil {
			continue
		}
		if b.Type == "tool_use" {
			raw := "{}"
			if buf := toolJSON[index]; buf != nil {
				raw = buf.String()
			}
			b.Input = argumentsToInput(raw)
		} else if b.Type == "text" && b.Text == "" {
			b.Text = text.String()
			text.Reset()
		}
		out.Content = append(out.Content, *b)
	}
	if text.Len() > 0 {
		out.Content = append(out.Content, anthropic.Block{Type: "text", Text: text.String()})
	}
	if len(out.Content) == 0 {
		out.Content = append(out.Content, anthropic.Block{Type: "text", Text: ""})
	}
	if out.ID == "" {
		out.ID = newID("msg")
	}
	if out.StopReason == "" {
		out.StopReason = anthropic.StopEndTurn
	}
	return out
}

// AssembleOpenAIResponse folds streamed OpenAI chunks into one completion.
func AssembleOpenAIResponse(chunks []OpenAIStreamChunk) OpenAIResponse {
	out := OpenAIResponse{Object: "chat.completion"}
	msg := OpenAIMessage{Role: "assistant"}
	var text strings.Builder
	toolArgs := map[int]*strings.Builder{}
	toolNames := map[int]string{}
	toolIDs := map[int]string{}
	var toolOrder []int

	for _, chunk := range chunks {
		if chunk.ID != "" {
			out.ID = chunk.ID
		}
		if chunk.Model != "" {
			out.Model = chunk.Model
		}
		if chunk.Created != 0 {
			out.Created = chunk.Created
		}
		if chunk.Usage != nil {
			u := *chunk.Usage
			out.Usage = &u
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		choice := chunk.Choices[0]
		if choice.FinishReason != "" {
			out.Choices = []Choice{{Index: 0, FinishReason: choice.FinishReason}}
		}
		delta := choice.Delta
		if delta == nil {
			continue
		}
		if s := contentText(delta.Content); s != "" {
			text.WriteString(s)
		}
		for _, call := range delta.ToolCalls {
			idx := 0
			if call.Index != nil {
				idx = *call.Index
			}
			if _, seen := toolArgs[idx]; !seen {
				toolArgs[idx] = &strings.Builder{}
				toolOrder = append(toolOrder, idx)
			}
			if call.ID != "" {
				toolIDs[idx] = call.ID
			}
			if call.Function.Name != "" {
				toolNames[idx] = call.Function.Name
			}
			toolArgs[idx].WriteString(call.Function.Arguments)
		}
	}

	msg.Content = text.String()
	for _, idx := range toolOrder {
		args := toolArgs[idx].String()
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		msg.ToolCalls = append(msg.ToolCalls, OpenAIToolCall{
			Index:    intPtr(idx),
			ID:       toolIDs[idx],
			Type:     "function",
			Function: OpenAIFunctionCall{Name: toolNames[idx], Arguments: args},
		})
	}

	if len(out.Choices) == 0 {
		out.Choices = []Choice{{Index: 0, FinishReason: "stop"}}
	}
	out.Choices[0].Message = &msg
	if out.ID == "" {
		out.ID = newID("chatcmpl")
	}
	if out.Created == 0 {
		out.Created = nowUnix()
	}
	if out.Usage == nil {
		out.Usage = &Usage{}
	}
	return out
}

// assembleOpenAIResponseFromSSE reads an OpenAI SSE stream into one response.
func assembleOpenAIResponseFromSSE(events []sse.Event) OpenAIResponse {
	chunks := make([]OpenAIStreamChunk, 0, len(events))
	for _, ev := range events {
		if ev.Data == "" || IsDone(ev.Data) {
			continue
		}
		var chunk OpenAIStreamChunk
		if err := json.Unmarshal([]byte(ev.Data), &chunk); err != nil {
			continue
		}
		chunks = append(chunks, chunk)
	}
	return AssembleOpenAIResponse(chunks)
}
