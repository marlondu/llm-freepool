package translate

import (
	"encoding/json"
	"strings"

	"llm-api-gateway/internal/responses"
	"llm-api-gateway/internal/sse"
)

// O2RStream converts an OpenAI chat SSE stream into Responses API events
// (FR-6.11).
//
// The Responses protocol is explicit about item lifecycles: an output item must
// be opened with response.output_item.added before its parts, a content part
// must be opened before its deltas, and every event carries a monotonically
// increasing sequence_number. OpenAI's loose deltas carry none of that, so the
// converter keeps the same state machine shape as O2AStream.
type O2RStream struct {
	responseID string
	model      string
	created    float64
	opts       ResponseOptions

	started   bool
	closed    bool
	seq       int
	nextIndex int
	textIndex int
	textID    string
	tools     map[int]*rToolItem
	order     []int // tool item indices in the order they were opened

	text strings.Builder

	finishReason string
	inputTokens  int
	outputTokens int
	// totalTokens tracks the upstream-reported total when there is one; OpenAI
	// does not guarantee it equals prompt+completion for every model.
	totalTokens int
}

// rToolItem is one function-call output item in progress.
type rToolItem struct {
	index  int
	id     string
	callID string
	name   string
	args   strings.Builder
	closed bool
}

// NewO2RStream returns a converter for one streamed response.
func NewO2RStream(responseID, model string, opts ResponseOptions) *O2RStream {
	if responseID == "" {
		responseID = "resp_" + newID("resp")[len("resp_")+1:]
	}
	if opts.Model == "" {
		opts.Model = model
	}
	return &O2RStream{
		responseID: responseID,
		model:      model,
		created:    float64(nowUnix()),
		opts:       opts,
		tools:      map[int]*rToolItem{},
	}
}

// Handle consumes one parsed OpenAI chunk and returns the Responses events to
// emit. A chunk that only updates usage or model metadata produces nothing,
// because the Responses stream carries usage once, in response.completed.
func (s *O2RStream) Handle(chunk OpenAIStreamChunk) []sse.Event {
	var events []sse.Event

	if chunk.Model != "" {
		s.model = chunk.Model
	}
	if chunk.Usage != nil {
		s.inputTokens = chunk.Usage.PromptTokens
		s.outputTokens = chunk.Usage.CompletionTokens
		s.totalTokens = chunk.Usage.TotalTokens
	}

	if !s.started {
		events = append(events, s.startEvents()...)
		s.started = true
	}

	if len(chunk.Choices) == 0 {
		return events
	}
	choice := chunk.Choices[0]

	if delta := choice.Delta; delta != nil {
		if text := contentText(delta.Content); text != "" {
			events = append(events, s.textDeltaEvents(text)...)
		}
		for _, call := range delta.ToolCalls {
			events = append(events, s.toolCallEvents(call)...)
		}
	}

	if choice.FinishReason != "" {
		s.finishReason = choice.FinishReason
	}
	return events
}

// Finish flushes the closing events. It is idempotent so a truncated stream
// still gets a well-formed tail.
func (s *O2RStream) Finish() []sse.Event {
	if s.closed {
		return nil
	}
	var events []sse.Event
	if !s.started {
		events = append(events, s.startEvents()...)
		s.started = true
	}
	events = append(events, s.closeEvents()...)
	events = append(events, s.completedEvent())
	s.closed = true
	return events
}

// startEvents opens the response and announces the in-progress state.
func (s *O2RStream) startEvents() []sse.Event {
	snapshot := s.responseObject("in_progress", nil)
	return []sse.Event{
		s.event("response.created", map[string]any{
			"type":     "response.created",
			"response": snapshot,
		}),
		s.event("response.in_progress", map[string]any{
			"type":     "response.in_progress",
			"response": snapshot,
		}),
	}
}

// textDeltaEvents opens the message item and its text part on first use, then
// emits one delta event.
//
// The text item takes the next output index when it opens. OpenAI sometimes
// sends a tool call before any text; the tool then keeps its own slot and the
// message follows it, so output_index always reflects the order items were
// actually opened.
func (s *O2RStream) textDeltaEvents(text string) []sse.Event {
	var events []sse.Event

	if s.textID == "" {
		index := s.nextIndex
		s.textIndex = index
		s.nextIndex++
		s.textID = s.nextItemID("msg")
		events = append(events, s.event("response.output_item.added", map[string]any{
			"type":         "response.output_item.added",
			"output_index": index,
			"item": map[string]any{
				"id":      s.textID,
				"type":    "message",
				"status":  "in_progress",
				"role":    "assistant",
				"content": []any{},
			},
		}))
		events = append(events, s.event("response.content_part.added", map[string]any{
			"type":          "response.content_part.added",
			"item_id":       s.textID,
			"output_index":  index,
			"content_index": 0,
			"part":          outputTextPart(""),
		}))
	}

	s.text.WriteString(text)
	events = append(events, s.event("response.output_text.delta", map[string]any{
		"type":          "response.output_text.delta",
		"item_id":       s.textID,
		"output_index":  s.textIndex,
		"content_index": 0,
		"delta":         text,
		"logprobs":      []any{},
	}))
	return events
}

// nextItemID builds an item id from the response id.
func (s *O2RStream) nextItemID(prefix string) string {
	return prefix + "_" + idSuffix(s.responseID, prefix)
}

// toolCallEvents opens (once per OpenAI tool index) and streams the arguments.
func (s *O2RStream) toolCallEvents(call OpenAIToolCall) []sse.Event {
	key := 0
	if call.Index != nil {
		key = *call.Index
	}

	item, known := s.tools[key]
	var events []sse.Event
	if !known {
		item = &rToolItem{
			index:  s.nextIndex,
			id:     "fc_" + idSuffix(call.ID, "fc"),
			callID: call.ID,
			name:   call.Function.Name,
		}
		s.nextIndex++
		s.tools[key] = item
		s.order = append(s.order, item.index)
		events = append(events, s.event("response.output_item.added", map[string]any{
			"type":         "response.output_item.added",
			"output_index": item.index,
			"item": map[string]any{
				"id":        item.id,
				"type":      "function_call",
				"status":    "in_progress",
				"call_id":   item.callID,
				"name":      item.name,
				"arguments": "",
			},
		}))
	}

	if args := call.Function.Arguments; args != "" {
		item.args.WriteString(args)
		events = append(events, s.event("response.function_call_arguments.delta", map[string]any{
			"type":         "response.function_call_arguments.delta",
			"item_id":      item.id,
			"output_index": item.index,
			"delta":        args,
		}))
	}
	return events
}

// closeEvents finishes the text item and every tool item, in the order they
// were opened so output_index stays monotonic.
func (s *O2RStream) closeEvents() []sse.Event {
	var events []sse.Event

	if s.textID != "" {
		full := s.text.String()
		events = append(events,
			s.event("response.output_text.done", map[string]any{
				"type":          "response.output_text.done",
				"item_id":       s.textID,
				"output_index":  s.textIndex,
				"content_index": 0,
				"text":          full,
				"logprobs":      []any{},
			}),
			s.event("response.content_part.done", map[string]any{
				"type":          "response.content_part.done",
				"item_id":       s.textID,
				"output_index":  s.textIndex,
				"content_index": 0,
				"part":          outputTextPart(full),
			}),
			s.event("response.output_item.done", map[string]any{
				"type":         "response.output_item.done",
				"output_index": s.textIndex,
				"item": map[string]any{
					"id":      s.textID,
					"type":    "message",
					"status":  "completed",
					"role":    "assistant",
					"content": []any{outputTextPart(full)},
				},
			}),
		)
	}

	for _, index := range s.order {
		item := s.toolItem(index)
		if item == nil || item.closed {
			continue
		}
		item.closed = true
		full := item.args.String()
		if strings.TrimSpace(full) == "" {
			full = "{}"
		}
		events = append(events,
			s.event("response.function_call_arguments.done", map[string]any{
				"type":         "response.function_call_arguments.done",
				"item_id":      item.id,
				"output_index": item.index,
				"arguments":    full,
			}),
			s.event("response.output_item.done", map[string]any{
				"type":         "response.output_item.done",
				"output_index": item.index,
				"item": map[string]any{
					"id":        item.id,
					"type":      "function_call",
					"status":    "completed",
					"call_id":   item.callID,
					"name":      item.name,
					"arguments": full,
				},
			}),
		)
	}
	return events
}

// rOutputEntry pairs an output item with its output_index, so the completed
// snapshot can list items in the order a client appended them.
type rOutputEntry struct {
	index int
	item  any
}

// outputItems returns the output array in output_index order, which is what a
// client sees when it appends items as the events arrive.
func (s *O2RStream) outputItems() []any {
	entries := make([]rOutputEntry, 0, len(s.order)+1)
	if s.textID != "" {
		entries = append(entries, rOutputEntry{
			index: s.textIndex,
			item: responses.MessageItem{
				ID: s.textID, Type: "message", Status: "completed", Role: "assistant",
				Content: []responses.OutputPart{outputTextPartToPart(s.text.String())},
			},
		})
	}
	for _, item := range s.toolItemsInOrder() {
		args := item.args.String()
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		entries = append(entries, rOutputEntry{
			index: item.index,
			item: responses.FunctionCallItem{
				ID: item.id, Type: "function_call", Status: "completed",
				CallID: item.callID, Name: item.name, Arguments: args,
			},
		})
	}
	sortEntries(entries)
	out := make([]any, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.item)
	}
	return out
}

// toolItemsInOrder returns the function-call items in the order they were
// opened, which is the order the gateway reported them in output_index.
func (s *O2RStream) toolItemsInOrder() []*rToolItem {
	out := make([]*rToolItem, 0, len(s.order))
	for _, index := range s.order {
		if item := s.toolItem(index); item != nil {
			out = append(out, item)
		}
	}
	return out
}

// toolItem looks up one tool item by its output index.
func (s *O2RStream) toolItem(index int) *rToolItem {
	for _, item := range s.tools {
		if item.index == index {
			return item
		}
	}
	return nil
}

func (s *O2RStream) completedEvent() sse.Event {
	status := "completed"
	var incomplete *responses.IncompleteDetail
	switch s.finishReason {
	case "length":
		status = "incomplete"
		incomplete = &responses.IncompleteDetail{Reason: "max_output_tokens"}
	}

	// Output is rebuilt from what was streamed, so response.completed carries
	// the same items the per-item events announced, in output_index order.
	output := s.outputItems()

	total := s.totalTokens
	if total == 0 {
		total = s.inputTokens + s.outputTokens
	}
	resp := s.responseObject(status, &responses.Usage{
		InputTokens:         s.inputTokens,
		OutputTokens:        s.outputTokens,
		TotalTokens:         total,
		InputTokensDetails:  responses.InputTokensDetails{CachedTokens: 0, CacheWriteTokens: 0},
		OutputTokensDetails: responses.OutputTokensDetails{ReasoningTokens: 0},
	})
	resp["output"] = output
	resp["incomplete_details"] = incomplete
	resp["completed_at"] = float64(nowUnix())
	return s.event("response.completed", map[string]any{
		"type":     "response.completed",
		"response": resp,
	})
}

// responseObject builds the response snapshot shared by the lifecycle events.
func (s *O2RStream) responseObject(status string, usage *responses.Usage) map[string]any {
	model := s.model
	if model == "" {
		model = s.opts.Model
	}
	obj := map[string]any{
		"id":                   s.responseID,
		"object":               "response",
		"created_at":           s.created,
		"status":               status,
		"error":                nil,
		"incomplete_details":   nil,
		"instructions":         nil,
		"max_output_tokens":    s.opts.MaxOutputTokens,
		"model":                model,
		"output":               []any{},
		"parallel_tool_calls":  s.opts.ParallelToolCalls,
		"previous_response_id": nil,
		"reasoning":            s.opts.Reasoning,
		"store":                s.opts.Store,
		"temperature":          s.opts.Temperature,
		"text":                 s.opts.Text,
		"tool_choice":          toolChoiceOrDefault(s.opts.ToolChoice),
		"tools":                s.opts.Tools,
		"top_p":                s.opts.TopP,
		"truncation":           "disabled",
		"usage":                usage,
		"user":                 userOrNull(s.opts.User),
		"metadata":             metadataOrEmpty(s.opts.Metadata),
	}
	if s.opts.HasInstructions {
		obj["instructions"] = s.opts.Instructions
	}
	return obj
}

func (s *O2RStream) event(name string, payload map[string]any) sse.Event {
	payload["sequence_number"] = s.seq
	s.seq++
	return eventJSON(name, payload)
}

// outputTextPart renders one output_text content part.
func outputTextPart(text string) map[string]any {
	return map[string]any{
		"type":        "output_text",
		"text":        text,
		"annotations": []any{},
		"logprobs":    []any{},
	}
}

func outputTextPartToPart(text string) responses.OutputPart {
	return responses.OutputPart{
		Type:        "output_text",
		Text:        text,
		Annotations: []any{},
		Logprobs:    []any{},
	}
}

// metadataOrEmpty keeps metadata an object in the snapshot.
func metadataOrEmpty(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

// --- Chat completion JSON -> a single Responses stream ---

// StreamFromChatResponse returns the Responses events for a non-streamed chat
// completion, so a client that asked to stream still sees the full protocol
// sequence (relays that ignore stream=true).
func StreamFromChatResponse(chat OpenAIResponse, opts ResponseOptions) []sse.Event {
	conv := NewO2RStream("", chat.Model, opts)
	if chat.Created > 0 {
		conv.created = float64(chat.Created)
	}
	if chat.Usage != nil {
		conv.inputTokens = chat.Usage.PromptTokens
		conv.outputTokens = chat.Usage.CompletionTokens
		conv.totalTokens = chat.Usage.TotalTokens
	}

	var events []sse.Event
	events = append(events, conv.startEvents()...)
	conv.started = true

	if len(chat.Choices) > 0 {
		choice := chat.Choices[0]
		conv.finishReason = choice.FinishReason
		if msg := choice.Message; msg != nil {
			events = append(events, conv.Handle(OpenAIStreamChunk{
				ID: chat.ID, Model: chat.Model,
				Choices: []Choice{{Index: 0, Delta: &OpenAIMessage{Content: contentText(msg.Content)}}},
			})...)
			for i, call := range msg.ToolCalls {
				events = append(events, conv.Handle(OpenAIStreamChunk{
					ID: chat.ID, Model: chat.Model,
					Choices: []Choice{{Index: 0, Delta: &OpenAIMessage{
						ToolCalls: []OpenAIToolCall{{
							Index: intPtr(i), ID: call.ID, Type: call.Type, Function: call.Function,
						}},
					}}},
				})...)
			}
		}
	}
	events = append(events, conv.Finish()...)
	return events
}

// AssembleResponsesResponse turns a stream of Responses events back into one
// response object. It is the mirror of AssembleOpenAIResponse and is used when
// the client wants a single body but the upstream streamed one.
//
// Text is taken from the deltas when present; each function-call item is
// created at response.output_item.added (so arguments deltas can accumulate)
// and finalized at response.output_item.done (whose arguments are
// authoritative when present). The terminal response.completed supplies the
// snapshot fields.
func AssembleResponsesResponse(events []sse.Event) responses.Response {
	var text strings.Builder
	toolOrder := make([]int, 0, 4)
	tools := map[int]*rToolItem{}
	var final map[string]any

	for _, ev := range events {
		var payload struct {
			Type        string         `json:"type"`
			Response    map[string]any `json:"response"`
			OutputIndex int            `json:"output_index"`
			Delta       string         `json:"delta"`
			Arguments   string         `json:"arguments"`
			Item        *struct {
				ID        string `json:"id"`
				Type      string `json:"type"`
				Status    string `json:"status"`
				CallID    string `json:"call_id"`
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"item"`
		}
		if ev.Data == "" {
			continue
		}
		if err := json.Unmarshal([]byte(ev.Data), &payload); err != nil {
			continue
		}

		switch payload.Type {
		case "response.completed":
			final = payload.Response
		case "response.output_item.added":
			if payload.Item == nil {
				continue
			}
			if payload.Item.Type == "function_call" {
				if _, seen := tools[payload.OutputIndex]; seen {
					continue
				}
				tools[payload.OutputIndex] = &rToolItem{
					index: payload.OutputIndex, id: payload.Item.ID,
					callID: payload.Item.CallID, name: payload.Item.Name,
				}
				toolOrder = append(toolOrder, payload.OutputIndex)
			}
		case "response.output_text.delta":
			text.WriteString(payload.Delta)
		case "response.function_call_arguments.delta":
			item := tools[payload.OutputIndex]
			if item == nil {
				// A delta arrived without an added event; create the accumulator
				// so the arguments are not lost.
				item = &rToolItem{index: payload.OutputIndex}
				tools[payload.OutputIndex] = item
				toolOrder = append(toolOrder, payload.OutputIndex)
			}
			item.args.WriteString(payload.Delta)
		case "response.function_call_arguments.done":
			item := tools[payload.OutputIndex]
			if item == nil {
				item = &rToolItem{index: payload.OutputIndex}
				tools[payload.OutputIndex] = item
				toolOrder = append(toolOrder, payload.OutputIndex)
			}
			item.args.Reset()
			item.args.WriteString(payload.Arguments)
		case "response.output_item.done":
			if payload.Item == nil {
				continue
			}
			switch payload.Item.Type {
			case "function_call":
				item := tools[payload.OutputIndex]
				if item == nil {
					item = &rToolItem{index: payload.OutputIndex}
					toolOrder = append(toolOrder, payload.OutputIndex)
				}
				item.id = payload.Item.ID
				item.callID = payload.Item.CallID
				item.name = payload.Item.Name
				if args := payload.Item.Arguments; args != "" {
					item.args.Reset()
					item.args.WriteString(args)
				}
				tools[payload.OutputIndex] = item
			}
		}
	}

	out := responses.Response{
		ID:                "resp_assembled",
		Object:            "response",
		CreatedAt:         float64(nowUnix()),
		Status:            "completed",
		Output:            []any{},
		ParallelToolCalls: true,
		Store:             false,
		ToolChoice:        json.RawMessage(`"auto"`),
		Tools:             []responses.Tool{},
		Truncation:        "disabled",
		Metadata:          map[string]string{},
	}
	if final != nil {
		applyResponseFields(&out, final)
	}

	if text.Len() > 0 || len(tools) == 0 {
		id := "msg_assembled"
		if final != nil {
			if v, ok := final["id"].(string); ok {
				id = "msg_" + idSuffix(v, "msg")
			}
		}
		out.Output = append(out.Output, responses.MessageItem{
			ID: id, Type: "message", Status: "completed", Role: "assistant",
			Content: []responses.OutputPart{outputTextPartToPart(text.String())},
		})
	}
	sortInts(toolOrder)
	for _, index := range toolOrder {
		item := tools[index]
		args := item.args.String()
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		outputID := item.id
		if outputID == "" {
			outputID = "fc_assembled"
		}
		out.Output = append(out.Output, responses.FunctionCallItem{
			ID: outputID, Type: "function_call", Status: "completed",
			CallID: item.callID, Name: item.name, Arguments: args,
		})
	}
	return out
}

// applyResponseFields copies the snapshot fields onto the assembled response.
//
// The assemble is used when the client asked for a single body but the relay
// streamed one, so everything the relay echoed — model, sampling parameters,
// tools, tool_choice, reasoning, text config — must survive, or the two
// rendering paths disagree about what was served.
func applyResponseFields(out *responses.Response, snapshot map[string]any) {
	if v, ok := snapshot["id"].(string); ok && v != "" {
		out.ID = v
	}
	if v, ok := snapshot["model"].(string); ok {
		out.Model = v
	}
	if v, ok := snapshot["status"].(string); ok && v != "" {
		out.Status = v
	}
	if v, ok := snapshot["created_at"].(float64); ok {
		out.CreatedAt = v
	}
	if v, ok := snapshot["completed_at"].(float64); ok {
		completed := v
		out.CompletedAt = &completed
	}
	if v, ok := snapshot["instructions"]; ok && v != nil {
		// instructions is a string in the easy form; keep null as null.
		switch t := v.(type) {
		case string:
			out.Instructions = t
		default:
			out.Instructions = nil
		}
	}
	if v, ok := snapshot["store"].(bool); ok {
		out.Store = v
	}
	if v, ok := snapshot["parallel_tool_calls"].(bool); ok {
		out.ParallelToolCalls = v
	}
	if v, ok := snapshot["max_output_tokens"].(float64); ok {
		max := int(v)
		out.MaxOutputTokens = &max
	}
	if v, ok := snapshot["temperature"].(float64); ok {
		temperature := v
		out.Temperature = &temperature
	}
	if v, ok := snapshot["top_p"].(float64); ok {
		topP := v
		out.TopP = &topP
	}
	if v, ok := snapshot["reasoning"]; ok {
		// The gateway only ever emits null or the echoed {effort, summary};
		// keep whatever shape the relay sent by re-encoding it.
		if v == nil {
			out.Reasoning = nil
		} else if data, err := json.Marshal(v); err == nil {
			var reasoning responses.Reasoning
			if json.Unmarshal(data, &reasoning) == nil {
				out.Reasoning = &reasoning
			}
		}
	}
	if v, ok := snapshot["text"]; ok {
		if v == nil {
			out.Text = nil
		} else if data, err := json.Marshal(v); err == nil {
			var text responses.TextConfig
			if json.Unmarshal(data, &text) == nil {
				out.Text = &text
			}
		}
	}
	if v, ok := snapshot["user"]; ok {
		switch t := v.(type) {
		case string:
			out.User = t
		default:
			out.User = nil
		}
	}
	if v, ok := snapshot["metadata"].(map[string]any); ok {
		out.Metadata = map[string]string{}
		for key, value := range v {
			if s, ok := value.(string); ok {
				out.Metadata[key] = s
			}
		}
	}
	if v, ok := snapshot["tool_choice"]; ok && v != nil {
		if data, err := json.Marshal(v); err == nil {
			out.ToolChoice = data
		}
	}
	if v, ok := snapshot["tools"]; ok {
		switch tools := v.(type) {
		case []any:
			parsed := make([]responses.Tool, 0, len(tools))
			for _, entry := range tools {
				data, err := json.Marshal(entry)
				if err != nil {
					continue
				}
				var tool responses.Tool
				if json.Unmarshal(data, &tool) == nil {
					parsed = append(parsed, tool)
				}
			}
			out.Tools = parsed
		case []responses.Tool:
			out.Tools = tools
		}
	}
	if v, ok := snapshot["usage"]; ok {
		if v == nil {
			out.Usage = nil
		} else if data, err := json.Marshal(v); err == nil {
			var usage responses.Usage
			if json.Unmarshal(data, &usage) == nil && usage.TotalTokens > 0 {
				out.Usage = &usage
			}
		}
	}
	if details, ok := snapshot["incomplete_details"].(map[string]any); ok {
		if reason, ok := details["reason"].(string); ok {
			out.IncompleteDetails = &responses.IncompleteDetail{Reason: reason}
		}
	}
}

func sortInts(values []int) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}

// sortEntries orders output items by their output_index (insertion sort: the
// list is tiny and almost always already in order).
func sortEntries(entries []rOutputEntry) {
	for i := 1; i < len(entries); i++ {
		for j := i; j > 0 && entries[j].index < entries[j-1].index; j-- {
			entries[j], entries[j-1] = entries[j-1], entries[j]
		}
	}
}
