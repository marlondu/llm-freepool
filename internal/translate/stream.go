package translate

import (
	"encoding/json"
	"strings"

	"llm-api-gateway/internal/anthropic"
	"llm-api-gateway/internal/sse"
)

// O2AStream converts an OpenAI SSE stream into Anthropic Messages events
// (FR-6.7). It is stateful: the Anthropic protocol requires content blocks to
// be opened and closed explicitly, while OpenAI streams loose deltas.
type O2AStream struct {
	messageID string
	model     string

	started     bool
	openIndex   int // index of the currently open content block
	hasOpen     bool
	openIsText  bool // whether the open block is a text block
	nextIndex   int
	toolIndices map[int]int // OpenAI tool_call index -> Anthropic block index

	stopReason   string
	inputTokens  int
	outputTokens int
	closed       bool
}

// NewO2AStream returns a converter for one streamed response.
func NewO2AStream(messageID, model string) *O2AStream {
	if messageID == "" {
		messageID = newID("msg")
	}
	return &O2AStream{messageID: messageID, model: model, toolIndices: map[int]int{}}
}

// Handle consumes one parsed OpenAI chunk and returns the Anthropic events to
// emit. An empty slice means the chunk produced nothing (for example a
// keep-alive or a usage-only chunk).
func (s *O2AStream) Handle(chunk OpenAIStreamChunk) []sse.Event {
	var events []sse.Event

	if chunk.Model != "" {
		s.model = chunk.Model
	}
	if chunk.Usage != nil {
		s.inputTokens = chunk.Usage.PromptTokens
		s.outputTokens = chunk.Usage.CompletionTokens
	}

	if !s.started {
		events = append(events, s.messageStart())
		s.started = true
	}

	if len(chunk.Choices) == 0 {
		return events
	}
	choice := chunk.Choices[0]

	if delta := choice.Delta; delta != nil {
		if text := contentText(delta.Content); text != "" {
			events = append(events, s.openTextBlock()...)
			events = append(events, eventJSON("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": s.openIndex,
				"delta": map[string]any{"type": "text_delta", "text": text},
			}))
		}
		for _, call := range delta.ToolCalls {
			events = append(events, s.toolCallEvents(call)...)
		}
	}

	if choice.FinishReason != "" {
		s.stopReason = finishReasonToStopReason(choice.FinishReason)
	}
	return events
}

// Finish flushes the closing events. It is idempotent, so a stream that ends
// without [DONE] still gets a well-formed tail.
func (s *O2AStream) Finish() []sse.Event {
	if s.closed {
		return nil
	}
	var events []sse.Event
	if !s.started {
		events = append(events, s.messageStart())
		s.started = true
	}
	events = append(events, s.closeOpenBlock()...)

	stopReason := s.stopReason
	if stopReason == "" {
		stopReason = anthropic.StopEndTurn
	}
	events = append(events, eventJSON("message_delta", map[string]any{
		"type": "message_delta",
		"delta": map[string]any{
			"stop_reason":   stopReason,
			"stop_sequence": nil,
		},
		"usage": map[string]any{
			"input_tokens":  s.inputTokens,
			"output_tokens": s.outputTokens,
		},
	}))
	events = append(events, eventJSON("message_stop", map[string]any{"type": "message_stop"}))
	s.closed = true
	return events
}

func (s *O2AStream) messageStart() sse.Event {
	return eventJSON("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id":            s.messageID,
			"type":          "message",
			"role":          "assistant",
			"model":         s.model,
			"content":       []any{},
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage":         map[string]any{"input_tokens": s.inputTokens, "output_tokens": 0},
		},
	})
}

// openTextBlock opens a text block if the currently open block is not text.
func (s *O2AStream) openTextBlock() []sse.Event {
	if s.hasOpen && s.openIsText {
		return nil
	}
	events := s.closeOpenBlock()
	index := s.allocateIndex()
	events = append(events, eventJSON("content_block_start", map[string]any{
		"type":          "content_block_start",
		"index":         index,
		"content_block": map[string]any{"type": "text", "text": ""},
	}))
	s.hasOpen = true
	s.openIndex = index
	s.openIsText = true
	return events
}

// toolCallEvents opens (once per tool index) and streams a tool's arguments.
func (s *O2AStream) toolCallEvents(call OpenAIToolCall) []sse.Event {
	var events []sse.Event

	key := 0
	if call.Index != nil {
		key = *call.Index
	}
	index, known := s.toolIndices[key]
	if !known {
		// Any open block — text or another tool — must be closed before a new
		// block starts, because Anthropic requires strictly ordered indices.
		events = append(events, s.closeOpenBlock()...)
		index = s.allocateIndex()
		s.toolIndices[key] = index
		events = append(events, eventJSON("content_block_start", map[string]any{
			"type":  "content_block_start",
			"index": index,
			"content_block": map[string]any{
				"type":  "tool_use",
				"id":    call.ID,
				"name":  call.Function.Name,
				"input": map[string]any{},
			},
		}))
		s.hasOpen = true
		s.openIndex = index
		s.openIsText = false
	}

	if args := call.Function.Arguments; args != "" {
		events = append(events, eventJSON("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": index,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": args},
		}))
	}
	return events
}

// allocateIndex hands out the next content block index.
func (s *O2AStream) allocateIndex() int {
	index := s.nextIndex
	s.nextIndex++
	return index
}

func (s *O2AStream) closeOpenBlock() []sse.Event {
	if !s.hasOpen {
		return nil
	}
	s.hasOpen = false
	return []sse.Event{eventJSON("content_block_stop", map[string]any{
		"type":  "content_block_stop",
		"index": s.openIndex,
	})}
}

// A2OStream converts an Anthropic SSE stream into OpenAI chunks.
type A2OStream struct {
	id      string
	model   string
	created int64

	roleSent   bool
	toolIndex  int
	toolBlocks map[int]int // Anthropic block index -> OpenAI tool_call index

	finishReason string
	usage        Usage
	done         bool
}

// NewA2OStream returns a converter for one streamed Anthropic response.
func NewA2OStream(id, model string) *A2OStream {
	if id == "" {
		id = newID("chatcmpl")
	}
	return &A2OStream{id: id, model: model, created: nowUnix(), toolBlocks: map[int]int{}}
}

// Handle consumes one Anthropic event and returns the OpenAI chunks to emit.
func (s *A2OStream) Handle(ev sse.Event) []OpenAIStreamChunk {
	var out []OpenAIStreamChunk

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
		Error *struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if ev.Data != "" {
		if err := json.Unmarshal([]byte(ev.Data), &payload); err != nil {
			return nil
		}
	}
	kind := payload.Type
	if kind == "" {
		kind = ev.Name
	}

	switch kind {
	case "message_start":
		if payload.Message != nil {
			if payload.Message.ID != "" {
				s.id = payload.Message.ID
			}
			if payload.Message.Model != "" {
				s.model = payload.Message.Model
			}
			if u := payload.Message.Usage; u != nil {
				s.usage.PromptTokens = u.InputTokens
			}
		}
		out = append(out, s.chunk(&OpenAIMessage{Role: "assistant", Content: ""}, ""))

	case "content_block_start":
		if block := payload.ContentBlock; block != nil && block.Type == "tool_use" {
			idx := s.toolIndex
			s.toolIndex++
			s.toolBlocks[payload.Index] = idx
			out = append(out, s.chunk(&OpenAIMessage{
				ToolCalls: []OpenAIToolCall{{
					Index: intPtr(idx),
					ID:    block.ID,
					Type:  "function",
					Function: OpenAIFunctionCall{
						Name:      block.Name,
						Arguments: "",
					},
				}},
			}, ""))
		}

	case "content_block_delta":
		if delta := payload.Delta; delta != nil {
			switch delta.Type {
			case "text_delta":
				if delta.Text != "" {
					out = append(out, s.chunk(&OpenAIMessage{Content: delta.Text}, ""))
				}
			case "input_json_delta":
				idx, known := s.toolBlocks[payload.Index]
				if !known {
					// Without a start block the fragment has nowhere to go; skip
					// rather than emitting a call without a name.
					return nil
				}
				out = append(out, s.chunk(&OpenAIMessage{
					ToolCalls: []OpenAIToolCall{{
						Index:    intPtr(idx),
						Function: OpenAIFunctionCall{Arguments: delta.PartialJSON},
					}},
				}, ""))
			}
		}

	case "message_delta":
		if delta := payload.Delta; delta != nil && delta.StopReason != "" {
			s.finishReason = stopReasonToFinishReason(delta.StopReason)
		}
		if u := payload.Usage; u != nil {
			s.usage.CompletionTokens = u.OutputTokens
			if u.InputTokens > 0 {
				s.usage.PromptTokens = u.InputTokens
			}
		}

	case "message_stop":
		out = append(out, s.finish()...)

	case "error":
		// Surface upstream errors as a final chunk carrying the message, since
		// the OpenAI stream has no error event of its own.
		msg := "upstream error"
		if payload.Error != nil && payload.Error.Message != "" {
			msg = payload.Error.Message
		}
		out = append(out, s.chunk(&OpenAIMessage{Content: msg}, "stop"))
		out = append(out, s.finish()...)
	}
	return out
}

// Finish flushes an end-of-stream marker if the upstream never sent
// message_stop (for example a truncated connection).
func (s *A2OStream) Finish() []OpenAIStreamChunk {
	if s.done {
		return nil
	}
	return s.finish()
}

func (s *A2OStream) finish() []OpenAIStreamChunk {
	s.done = true
	reason := s.finishReason
	if reason == "" {
		reason = "stop"
	}
	chunk := s.chunk(&OpenAIMessage{}, reason)
	chunk.Usage = &Usage{
		PromptTokens:     s.usage.PromptTokens,
		CompletionTokens: s.usage.CompletionTokens,
		TotalTokens:      s.usage.PromptTokens + s.usage.CompletionTokens,
	}
	return []OpenAIStreamChunk{chunk}
}

// chunk builds one streamed chunk.
func (s *A2OStream) chunk(delta *OpenAIMessage, finishReason string) OpenAIStreamChunk {
	// OpenAI omits "content" when a delta only carries tool calls.
	if delta != nil && delta.Content == "" && len(delta.ToolCalls) == 0 && delta.Role == "" {
		delta = nil
	}
	return OpenAIStreamChunk{
		ID:      s.id,
		Object:  "chat.completion.chunk",
		Created: s.created,
		Model:   s.model,
		Choices: []Choice{{Index: 0, Delta: delta, FinishReason: finishReason}},
	}
}

func intPtr(v int) *int { return &v }

// eventJSON renders one Anthropic SSE event.
func eventJSON(name string, payload any) sse.Event {
	data, err := json.Marshal(payload)
	if err != nil {
		data = []byte(`{}`)
	}
	return sse.Event{Name: name, Data: string(data)}
}

// AnthropicEventsToChunks folds a whole Anthropic event stream into chat
// chunks. It is the non-streaming counterpart of A2OStream and is used when a
// relay streamed a Messages reply that the gateway has to re-emit in another
// protocol.
func AnthropicEventsToChunks(events []sse.Event, model string) []OpenAIStreamChunk {
	conv := NewA2OStream("", model)
	var chunks []OpenAIStreamChunk
	for _, ev := range events {
		chunks = append(chunks, conv.Handle(ev)...)
	}
	return append(chunks, conv.Finish()...)
}

// IsDone reports whether an OpenAI SSE data payload is the terminator.
func IsDone(data string) bool { return strings.TrimSpace(data) == "[DONE]" }
