package gateway

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"llm-api-gateway/internal/anthropic"
	"llm-api-gateway/internal/router"
	"llm-api-gateway/internal/sse"
	"llm-api-gateway/internal/translate"
)

// anthropicRequirements derives routing constraints from a Messages request
// (FR-5.2). Anthropic has no structured-output flag, so NeedJSON stays false.
func anthropicRequirements(req anthropic.Request) router.Requirements {
	return router.Requirements{
		NeedTools:       req.HasTools(),
		NeedVision:      req.HasVision(),
		RequiredContext: estimateTokens(req.PromptBytes()) + req.MaxTokens,
	}
}

// --- Anthropic client writers ---

// openAIStreamToAnthropic translates an OpenAI SSE stream into Anthropic events
// (FR-6.7).
func (s *Server) openAIStreamToAnthropic(out io.Writer, body io.Reader) (int64, error) {
	counter := &countWriter{w: out}
	reader := sse.NewReader(body)
	conv := translate.NewO2AStream("", "")

	emit := func(events []sse.Event) error {
		for _, ev := range events {
			if _, err := counter.Write(sse.Encode(ev)); err != nil {
				return err
			}
		}
		return nil
	}

	for {
		ev, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return counter.n, err
		}
		if translate.IsDone(ev.Data) {
			break
		}
		if ev.Data == "" {
			continue
		}
		var chunk translate.OpenAIStreamChunk
		if err := json.Unmarshal([]byte(ev.Data), &chunk); err != nil {
			// Skip payloads the converter cannot use rather than breaking a
			// stream that is otherwise fine.
			continue
		}
		if err := emit(conv.Handle(chunk)); err != nil {
			return counter.n, err
		}
	}
	if err := emit(conv.Finish()); err != nil {
		return counter.n, err
	}
	return counter.n, nil
}

// openAIJSONToAnthropic converts a buffered OpenAI completion into a Messages
// response.
func (s *Server) openAIJSONToAnthropic(out io.Writer, body io.Reader) (int64, error) {
	raw, err := readAllBounded(body, maxTranslatedBody)
	if err != nil {
		return 0, err
	}
	var resp translate.OpenAIResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return 0, err
	}
	converted := translate.ResponseToAnthropic(resp)
	data, err := json.Marshal(converted)
	if err != nil {
		return 0, err
	}
	n, err := out.Write(data)
	return int64(n), err
}

// openAIStreamToAnthropicJSON handles a relay that streamed although the client
// asked for a single body: the events are reassembled into one message.
func (s *Server) openAIStreamToAnthropicJSON(out io.Writer, body io.Reader) (int64, error) {
	reader := sse.NewReader(body)
	conv := translate.NewO2AStream("", "")
	var events []sse.Event

	for {
		ev, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, err
		}
		if translate.IsDone(ev.Data) {
			break
		}
		if ev.Data == "" {
			continue
		}
		var chunk translate.OpenAIStreamChunk
		if err := json.Unmarshal([]byte(ev.Data), &chunk); err != nil {
			continue
		}
		events = append(events, conv.Handle(chunk)...)
	}
	events = append(events, conv.Finish()...)

	converted := translate.AssembleAnthropicResponse(events)
	data, err := json.Marshal(converted)
	if err != nil {
		return 0, err
	}
	n, err := out.Write(data)
	return int64(n), err
}

// --- OpenAI client writers ---

// anthropicStreamToOpenAI translates an Anthropic event stream into OpenAI
// chunks (FR-6.7, reverse direction).
func (s *Server) anthropicStreamToOpenAI(out io.Writer, body io.Reader) (int64, error) {
	counter := &countWriter{w: out}
	reader := sse.NewReader(body)
	conv := translate.NewA2OStream("", "")

	writeChunks := func(chunks []translate.OpenAIStreamChunk) error {
		for _, chunk := range chunks {
			data, err := json.Marshal(chunk)
			if err != nil {
				continue
			}
			if _, err := counter.Write([]byte("data: ")); err != nil {
				return err
			}
			if _, err := counter.Write(data); err != nil {
				return err
			}
			if _, err := counter.Write([]byte("\n\n")); err != nil {
				return err
			}
		}
		return nil
	}

	for {
		ev, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return counter.n, err
		}
		if err := writeChunks(conv.Handle(ev)); err != nil {
			return counter.n, err
		}
	}
	if err := writeChunks(conv.Finish()); err != nil {
		return counter.n, err
	}
	if _, err := counter.Write([]byte("data: [DONE]\n\n")); err != nil {
		return counter.n, err
	}
	return counter.n, nil
}

// anthropicJSONToOpenAI converts a buffered Messages response into an OpenAI
// completion.
func (s *Server) anthropicJSONToOpenAI(out io.Writer, body io.Reader) (int64, error) {
	raw, err := readAllBounded(body, maxTranslatedBody)
	if err != nil {
		return 0, err
	}
	var resp anthropic.Response
	if err := json.Unmarshal(raw, &resp); err != nil {
		return 0, err
	}
	converted := translate.ResponseToOpenAI(resp)
	data, err := json.Marshal(converted)
	if err != nil {
		return 0, err
	}
	n, err := out.Write(data)
	return int64(n), err
}

// anthropicStreamToOpenAIJSON handles a relay that streamed although the client
// asked for one completion.
func (s *Server) anthropicStreamToOpenAIJSON(out io.Writer, body io.Reader) (int64, error) {
	reader := sse.NewReader(body)
	var events []sse.Event
	for {
		ev, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, err
		}
		if ev.Data == "" && ev.Name == "" {
			continue
		}
		events = append(events, ev)
	}

	converted := translate.ResponseToOpenAI(translate.AssembleAnthropicResponse(events))
	data, err := json.Marshal(converted)
	if err != nil {
		return 0, err
	}
	n, err := out.Write(data)
	return int64(n), err
}

// --- error envelopes ---

// writeAnthropicError renders an Anthropic-shaped error (FR-6.8).
//
// Anthropic's envelope has no "code" field, so the code is folded into the
// message when it adds information beyond the type.
func writeAnthropicError(w http.ResponseWriter, status int, code, message string) {
	if code != "" && code != "upstream_error" {
		message = "[" + code + "] " + message
	}
	writeJSON(w, status, anthropic.NewError(status, message))
}

// openAIJSONToAnthropicStream turns a single OpenAI completion into the
// Anthropic event sequence, for relays that ignore stream=true.
func (s *Server) openAIJSONToAnthropicStream(out io.Writer, body io.Reader) (int64, error) {
	raw, err := readAllBounded(body, maxTranslatedBody)
	if err != nil {
		return 0, err
	}
	var resp translate.OpenAIResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return 0, err
	}
	message := translate.ResponseToAnthropic(resp)

	counter := &countWriter{w: out}
	write := func(events ...sse.Event) error {
		for _, ev := range events {
			if _, err := counter.Write(sse.Encode(ev)); err != nil {
				return err
			}
		}
		return nil
	}

	if err := write(eventJSONEvent("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": message.ID, "type": "message", "role": "assistant",
			"model": message.Model, "content": []any{},
			"stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": message.Usage.InputTokens, "output_tokens": 0},
		},
	})); err != nil {
		return counter.n, err
	}

	for i, block := range message.Content {
		switch block.Type {
		case "text":
			if err := write(
				eventJSONEvent("content_block_start", map[string]any{
					"type": "content_block_start", "index": i,
					"content_block": map[string]any{"type": "text", "text": ""},
				}),
				eventJSONEvent("content_block_delta", map[string]any{
					"type": "content_block_delta", "index": i,
					"delta": map[string]any{"type": "text_delta", "text": block.Text},
				}),
				eventJSONEvent("content_block_stop", map[string]any{
					"type": "content_block_stop", "index": i,
				}),
			); err != nil {
				return counter.n, err
			}
		case "tool_use":
			if err := write(
				eventJSONEvent("content_block_start", map[string]any{
					"type": "content_block_start", "index": i,
					"content_block": map[string]any{
						"type": "tool_use", "id": block.ID, "name": block.Name, "input": map[string]any{},
					},
				}),
				eventJSONEvent("content_block_delta", map[string]any{
					"type": "content_block_delta", "index": i,
					"delta": map[string]any{"type": "input_json_delta", "partial_json": string(block.Input)},
				}),
				eventJSONEvent("content_block_stop", map[string]any{
					"type": "content_block_stop", "index": i,
				}),
			); err != nil {
				return counter.n, err
			}
		}
	}

	if err := write(
		eventJSONEvent("message_delta", map[string]any{
			"type":  "message_delta",
			"delta": map[string]any{"stop_reason": message.StopReason, "stop_sequence": nil},
			"usage": map[string]any{
				"input_tokens": message.Usage.InputTokens, "output_tokens": message.Usage.OutputTokens,
			},
		}),
		eventJSONEvent("message_stop", map[string]any{"type": "message_stop"}),
	); err != nil {
		return counter.n, err
	}
	return counter.n, nil
}

// anthropicJSONToOpenAIStream turns a single Messages response into OpenAI
// chunks, for relays that ignore stream=true.
func (s *Server) anthropicJSONToOpenAIStream(out io.Writer, body io.Reader) (int64, error) {
	raw, err := readAllBounded(body, maxTranslatedBody)
	if err != nil {
		return 0, err
	}
	var resp anthropic.Response
	if err := json.Unmarshal(raw, &resp); err != nil {
		return 0, err
	}
	completion := translate.ResponseToOpenAI(resp)

	counter := &countWriter{w: out}
	emit := func(chunk translate.OpenAIStreamChunk) error {
		data, err := json.Marshal(chunk)
		if err != nil {
			return err
		}
		if _, err := counter.Write([]byte("data: ")); err != nil {
			return err
		}
		if _, err := counter.Write(data); err != nil {
			return err
		}
		_, err = counter.Write([]byte("\n\n"))
		return err
	}

	// One chunk carrying the whole delta, then the terminal chunk.
	delta := &translate.OpenAIMessage{Role: "assistant"}
	if len(completion.Choices) > 0 && completion.Choices[0].Message != nil {
		msg := completion.Choices[0].Message
		delta.Content = msg.Content
		delta.ToolCalls = msg.ToolCalls
	}
	if err := emit(translate.OpenAIStreamChunk{
		ID: completion.ID, Object: "chat.completion.chunk", Created: completion.Created,
		Model:   completion.Model,
		Choices: []translate.Choice{{Index: 0, Delta: delta, FinishReason: ""}},
	}); err != nil {
		return counter.n, err
	}

	finishReason := "stop"
	if len(completion.Choices) > 0 && completion.Choices[0].FinishReason != "" {
		finishReason = completion.Choices[0].FinishReason
	}
	if err := emit(translate.OpenAIStreamChunk{
		ID: completion.ID, Object: "chat.completion.chunk", Created: completion.Created,
		Model:   completion.Model,
		Choices: []translate.Choice{{Index: 0, FinishReason: finishReason}},
		Usage:   completion.Usage,
	}); err != nil {
		return counter.n, err
	}

	if _, err := counter.Write([]byte("data: [DONE]\n\n")); err != nil {
		return counter.n, err
	}
	return counter.n, nil
}

// eventJSONEvent renders one Anthropic SSE event.
func eventJSONEvent(name string, payload any) sse.Event {
	data, err := json.Marshal(payload)
	if err != nil {
		data = []byte("{}")
	}
	return sse.Event{Name: name, Data: string(data)}
}

// maxTranslatedBody bounds how much of a buffered upstream response is read
// when translating a non-streaming reply.
const maxTranslatedBody = 32 << 20

func readAllBounded(r io.Reader, limit int64) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, limit))
}
