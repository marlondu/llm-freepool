package translate

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"

	"llm-freepool/internal/anthropic"
	"llm-freepool/internal/responses"
	"llm-freepool/internal/sse"
)

// maxTranslatedBody bounds how much of a buffered upstream response is read
// before translation.
const maxTranslatedBody = 32 << 20

// Responder writes one upstream response body to out in the client's wire
// format, returning the number of bytes written.
type Responder func(out io.Writer, body io.Reader) (int64, error)

// countingWriter counts what a translated writer emitted.
type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.n += int64(n)
	return n, err
}

// passthrough copies the upstream body unchanged (same protocol both sides).
func passthrough(out io.Writer, body io.Reader) (int64, error) {
	return copyBody(out, body)
}

func copyBody(w io.Writer, src io.Reader) (int64, error) {
	buf := make([]byte, 16<<10)
	var total int64
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return total, werr
			}
			total += int64(n)
		}
		if err != nil {
			if err == io.EOF {
				return total, nil
			}
			return total, err
		}
	}
}

// Select returns the Responder for one request shape: the client protocol, the
// protocol the chosen upstream actually speaks, whether the client asked for a
// stream, and whether the upstream replied with one.
//
// A source that speaks the client's protocol is passed through unchanged. The
// Responses client is always translated: no configured relay speaks a native
// Responses API.
func Select(clientProto, upstreamProto string, clientStream, upstreamStream bool, modelID string, opts ResponseOptions) Responder {
	if clientProto == upstreamProto && clientProto != "responses" {
		return passthrough
	}
	var fn func(io.Writer, io.Reader, string, ResponseOptions) (int64, error)
	switch {
	case clientProto == "openai" && upstreamProto == "anthropic":
		switch {
		case clientStream && upstreamStream:
			fn = anthropicStreamToOpenAIAdapter
		case clientStream:
			fn = anthropicJSONToOpenAIStreamAdapter
		case upstreamStream:
			fn = anthropicStreamToOpenAIJSONAdapter
		default:
			fn = anthropicJSONToOpenAIAdapter
		}
	case clientProto == "anthropic" && upstreamProto == "openai":
		switch {
		case clientStream && upstreamStream:
			fn = openAIStreamToAnthropicAdapter
		case clientStream:
			fn = openAIJSONToAnthropicStreamAdapter
		case upstreamStream:
			fn = openAIStreamToAnthropicJSONAdapter
		default:
			fn = openAIJSONToAnthropicAdapter
		}
	case clientProto == "responses" && upstreamProto == "anthropic":
		switch {
		case clientStream && upstreamStream:
			fn = anthropicStreamToResponses
		case clientStream:
			fn = anthropicJSONToResponsesStream
		case upstreamStream:
			fn = anthropicStreamToResponsesJSON
		default:
			fn = anthropicJSONToResponses
		}
	case clientProto == "responses":
		switch {
		case clientStream && upstreamStream:
			fn = openAIStreamToResponses
		case clientStream:
			fn = openAIJSONToResponsesStream
		case upstreamStream:
			fn = openAIStreamToResponsesJSON
		default:
			fn = openAIJSONToResponses
		}
	}
	return bindResponder(fn, modelID, opts)
}

// bindResponder binds the per-request modelID and options into a Responder.
func bindResponder(fn func(io.Writer, io.Reader, string, ResponseOptions) (int64, error), modelID string, opts ResponseOptions) Responder {
	return func(out io.Writer, body io.Reader) (int64, error) {
		return fn(out, body, modelID, opts)
	}
}

func openAIJSONToResponses(out io.Writer, body io.Reader, modelID string, opts ResponseOptions) (int64, error) {
	chat, err := readChatCompletion(body)
	if err != nil {
		return 0, err
	}
	return writeResponsesJSON(out, chat, modelID, opts)
}

func openAIStreamToResponses(out io.Writer, body io.Reader, modelID string, opts ResponseOptions) (int64, error) {
	counter := &countingWriter{w: out}
	reader := sse.NewReader(body)
	conv := NewO2RStream("", modelID, opts)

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
		if IsDone(ev.Data) || ev.Data == "" {
			continue
		}
		var chunk OpenAIStreamChunk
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

func openAIStreamToResponsesJSON(out io.Writer, body io.Reader, modelID string, opts ResponseOptions) (int64, error) {
	reader := sse.NewReader(body)
	conv := NewO2RStream("", modelID, opts)
	var events []sse.Event

	for {
		ev, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, err
		}
		if IsDone(ev.Data) || ev.Data == "" {
			continue
		}
		var chunk OpenAIStreamChunk
		if err := json.Unmarshal([]byte(ev.Data), &chunk); err != nil {
			continue
		}
		events = append(events, conv.Handle(chunk)...)
	}
	events = append(events, conv.Finish()...)

	converted := AssembleResponsesResponse(events)
	return writeResponsesObject(out, converted)
}

func openAIJSONToResponsesStream(out io.Writer, body io.Reader, modelID string, opts ResponseOptions) (int64, error) {
	chat, err := readChatCompletion(body)
	if err != nil {
		return 0, err
	}
	counter := &countingWriter{w: out}
	for _, ev := range StreamFromChatResponse(chat, withModel(opts, modelID)) {
		if _, err := counter.Write(sse.Encode(ev)); err != nil {
			return counter.n, err
		}
	}
	return counter.n, nil
}

func anthropicJSONToResponses(out io.Writer, body io.Reader, modelID string, opts ResponseOptions) (int64, error) {
	chat, err := readAnthropicCompletion(body)
	if err != nil {
		return 0, err
	}
	return writeResponsesJSON(out, chat, modelID, opts)
}

func anthropicStreamToResponses(out io.Writer, body io.Reader, modelID string, opts ResponseOptions) (int64, error) {
	counter := &countingWriter{w: out}
	reader := sse.NewReader(body)
	a2o := NewA2OStream("", modelID)
	o2r := NewO2RStream("", modelID, opts)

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
		if ev.Data == "" && ev.Name == "" {
			continue
		}
		for _, chunk := range a2o.Handle(ev) {
			if err := emit(o2r.Handle(chunk)); err != nil {
				return counter.n, err
			}
		}
	}
	for _, chunk := range a2o.Finish() {
		if err := emit(o2r.Handle(chunk)); err != nil {
			return counter.n, err
		}
	}
	if err := emit(o2r.Finish()); err != nil {
		return counter.n, err
	}
	return counter.n, nil
}

func anthropicStreamToResponsesJSON(out io.Writer, body io.Reader, modelID string, opts ResponseOptions) (int64, error) {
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
	chat := AssembleOpenAIResponse(AnthropicEventsToChunks(events, modelID))
	return writeResponsesJSON(out, chat, modelID, opts)
}

func anthropicJSONToResponsesStream(out io.Writer, body io.Reader, modelID string, opts ResponseOptions) (int64, error) {
	chat, err := readAnthropicCompletion(body)
	if err != nil {
		return 0, err
	}
	counter := &countingWriter{w: out}
	for _, ev := range StreamFromChatResponse(chat, withModel(opts, modelID)) {
		if _, err := counter.Write(sse.Encode(ev)); err != nil {
			return counter.n, err
		}
	}
	return counter.n, nil
}

func openAIStreamToAnthropic(out io.Writer, body io.Reader) (int64, error) {
	counter := &countingWriter{w: out}
	reader := sse.NewReader(body)
	conv := NewO2AStream("", "")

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
		if IsDone(ev.Data) {
			break
		}
		if ev.Data == "" {
			continue
		}
		var chunk OpenAIStreamChunk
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

func openAIJSONToAnthropic(out io.Writer, body io.Reader) (int64, error) {
	raw, err := readAllBounded(body, maxTranslatedBody)
	if err != nil {
		return 0, err
	}
	var resp OpenAIResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return 0, err
	}
	converted := ResponseToAnthropic(resp)
	data, err := json.Marshal(converted)
	if err != nil {
		return 0, err
	}
	n, err := out.Write(data)
	return int64(n), err
}

func openAIStreamToAnthropicJSON(out io.Writer, body io.Reader) (int64, error) {
	reader := sse.NewReader(body)
	conv := NewO2AStream("", "")
	var events []sse.Event

	for {
		ev, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, err
		}
		if IsDone(ev.Data) {
			break
		}
		if ev.Data == "" {
			continue
		}
		var chunk OpenAIStreamChunk
		if err := json.Unmarshal([]byte(ev.Data), &chunk); err != nil {
			continue
		}
		events = append(events, conv.Handle(chunk)...)
	}
	events = append(events, conv.Finish()...)

	converted := AssembleAnthropicResponse(events)
	data, err := json.Marshal(converted)
	if err != nil {
		return 0, err
	}
	n, err := out.Write(data)
	return int64(n), err
}

func anthropicStreamToOpenAI(out io.Writer, body io.Reader) (int64, error) {
	counter := &countingWriter{w: out}
	reader := sse.NewReader(body)
	conv := NewA2OStream("", "")

	writeChunks := func(chunks []OpenAIStreamChunk) error {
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

func anthropicJSONToOpenAI(out io.Writer, body io.Reader) (int64, error) {
	raw, err := readAllBounded(body, maxTranslatedBody)
	if err != nil {
		return 0, err
	}
	var resp anthropic.Response
	if err := json.Unmarshal(raw, &resp); err != nil {
		return 0, err
	}
	converted := ResponseToOpenAI(resp)
	data, err := json.Marshal(converted)
	if err != nil {
		return 0, err
	}
	n, err := out.Write(data)
	return int64(n), err
}

func anthropicStreamToOpenAIJSON(out io.Writer, body io.Reader) (int64, error) {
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

	converted := ResponseToOpenAI(AssembleAnthropicResponse(events))
	data, err := json.Marshal(converted)
	if err != nil {
		return 0, err
	}
	n, err := out.Write(data)
	return int64(n), err
}

func openAIJSONToAnthropicStream(out io.Writer, body io.Reader) (int64, error) {
	raw, err := readAllBounded(body, maxTranslatedBody)
	if err != nil {
		return 0, err
	}
	var resp OpenAIResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return 0, err
	}
	message := ResponseToAnthropic(resp)

	counter := &countingWriter{w: out}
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

func anthropicJSONToOpenAIStream(out io.Writer, body io.Reader) (int64, error) {
	raw, err := readAllBounded(body, maxTranslatedBody)
	if err != nil {
		return 0, err
	}
	var resp anthropic.Response
	if err := json.Unmarshal(raw, &resp); err != nil {
		return 0, err
	}
	completion := ResponseToOpenAI(resp)

	counter := &countingWriter{w: out}
	emit := func(chunk OpenAIStreamChunk) error {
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
	delta := &OpenAIMessage{Role: "assistant"}
	if len(completion.Choices) > 0 && completion.Choices[0].Message != nil {
		msg := completion.Choices[0].Message
		delta.Content = msg.Content
		delta.ToolCalls = msg.ToolCalls
	}
	if err := emit(OpenAIStreamChunk{
		ID: completion.ID, Object: "chat.completion.chunk", Created: completion.Created,
		Model:   completion.Model,
		Choices: []Choice{{Index: 0, Delta: delta, FinishReason: ""}},
	}); err != nil {
		return counter.n, err
	}

	finishReason := "stop"
	if len(completion.Choices) > 0 && completion.Choices[0].FinishReason != "" {
		finishReason = completion.Choices[0].FinishReason
	}
	if err := emit(OpenAIStreamChunk{
		ID: completion.ID, Object: "chat.completion.chunk", Created: completion.Created,
		Model:   completion.Model,
		Choices: []Choice{{Index: 0, FinishReason: finishReason}},
		Usage:   completion.Usage,
	}); err != nil {
		return counter.n, err
	}

	if _, err := counter.Write([]byte("data: [DONE]\n\n")); err != nil {
		return counter.n, err
	}
	return counter.n, nil
}

func openAIStreamToAnthropicAdapter(out io.Writer, body io.Reader, _ string, _ ResponseOptions) (int64, error) {
	return openAIStreamToAnthropic(out, body)
}

func openAIJSONToAnthropicAdapter(out io.Writer, body io.Reader, _ string, _ ResponseOptions) (int64, error) {
	return openAIJSONToAnthropic(out, body)
}

func openAIStreamToAnthropicJSONAdapter(out io.Writer, body io.Reader, _ string, _ ResponseOptions) (int64, error) {
	return openAIStreamToAnthropicJSON(out, body)
}

func anthropicStreamToOpenAIAdapter(out io.Writer, body io.Reader, _ string, _ ResponseOptions) (int64, error) {
	return anthropicStreamToOpenAI(out, body)
}

func anthropicJSONToOpenAIAdapter(out io.Writer, body io.Reader, _ string, _ ResponseOptions) (int64, error) {
	return anthropicJSONToOpenAI(out, body)
}

func anthropicStreamToOpenAIJSONAdapter(out io.Writer, body io.Reader, _ string, _ ResponseOptions) (int64, error) {
	return anthropicStreamToOpenAIJSON(out, body)
}

func openAIJSONToAnthropicStreamAdapter(out io.Writer, body io.Reader, _ string, _ ResponseOptions) (int64, error) {
	return openAIJSONToAnthropicStream(out, body)
}

func anthropicJSONToOpenAIStreamAdapter(out io.Writer, body io.Reader, _ string, _ ResponseOptions) (int64, error) {
	return anthropicJSONToOpenAIStream(out, body)
}

func anthropicToOpenAICompletion(body []byte) (OpenAIResponse, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var msg anthropic.Response
		if err := json.Unmarshal(trimmed, &msg); err == nil {
			return ResponseToOpenAI(msg), nil
		}
	}
	// Not a single JSON object: treat the body as an SSE stream.
	var events []sse.Event
	reader := sse.NewReader(bytes.NewReader(body))
	for {
		ev, err := reader.Next()
		if err != nil {
			break
		}
		if ev.Data == "" && ev.Name == "" {
			continue
		}
		events = append(events, ev)
	}
	if len(events) == 0 {
		return OpenAIResponse{}, errors.New("upstream sent neither a message object nor events")
	}
	return AssembleOpenAIResponse(AnthropicEventsToChunks(events, "")), nil
}

func readChatCompletion(body io.Reader) (OpenAIResponse, error) {
	raw, err := readAllBounded(body, maxTranslatedBody)
	if err != nil {
		return OpenAIResponse{}, err
	}
	var chat OpenAIResponse
	if err := json.Unmarshal(raw, &chat); err != nil {
		return OpenAIResponse{}, err
	}
	return chat, nil
}

func readAnthropicCompletion(body io.Reader) (OpenAIResponse, error) {
	raw, err := readAllBounded(body, maxTranslatedBody)
	if err != nil {
		return OpenAIResponse{}, err
	}
	return anthropicToOpenAICompletion(raw)
}

func writeResponsesJSON(out io.Writer, chat OpenAIResponse, modelID string, opts ResponseOptions) (int64, error) {
	return writeResponsesObject(out, ResponseFromOpenAI(chat, withModel(opts, modelID)))
}

func writeResponsesObject(out io.Writer, response responses.Response) (int64, error) {
	data, err := json.Marshal(response)
	if err != nil {
		return 0, err
	}
	n, err := out.Write(data)
	return int64(n), err
}

func withModel(opts ResponseOptions, modelID string) ResponseOptions {
	opts.Model = modelID
	return opts
}

func eventJSONEvent(name string, payload any) sse.Event {
	data, err := json.Marshal(payload)
	if err != nil {
		data = []byte("{}")
	}
	return sse.Event{Name: name, Data: string(data)}
}

func readAllBounded(r io.Reader, limit int64) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, limit))
}
