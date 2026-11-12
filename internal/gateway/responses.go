package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"llm-api-gateway/internal/anthropic"
	"llm-api-gateway/internal/pool"
	"llm-api-gateway/internal/responses"
	"llm-api-gateway/internal/router"
	"llm-api-gateway/internal/sse"
	"llm-api-gateway/internal/translate"
)

// knownResponseFields is the allowlist used only for diagnostic logging. Every
// Responses field the gateway reads is listed; anything else is forwarded field
// by field only where it has an equivalent, and otherwise dropped with a log
// line (FR-6.9, relaxed for the translation path).
var knownResponseFields = map[string]bool{
	"model": true, "input": true, "instructions": true, "stream": true,
	"max_output_tokens": true, "temperature": true, "top_p": true,
	"tools": true, "tool_choice": true, "parallel_tool_calls": true,
	"text": true, "reasoning": true, "metadata": true, "store": true,
	"background": true, "previous_response_id": true, "conversation": true,
	"prompt": true, "include": true, "truncation": true, "max_tool_calls": true,
	"service_tier": true, "safety_identifier": true, "user": true,
}

// responsesRequirements derives routing constraints from a Responses request
// (FR-5.2).
func responsesRequirements(req responses.Request) router.Requirements {
	out := router.Requirements{
		NeedTools:  req.HasTools(),
		NeedVision: req.HasVision(),
		NeedJSON:   req.WantsJSON(),
	}
	maxOut := req.MaxOutputTokensValue()
	out.RequiredContext = estimateTokens(req.PromptBytes()) + maxOut
	return out
}

// handleResponses serves the Responses API entry point (FR-6.11).
//
// No configured relay speaks a conforming upstream Responses API, so every
// candidate is served through a translation: Responses -> chat completions for
// an OpenAI relay, or Responses -> chat -> Anthropic for an Anthropic-only one.
// The client always sees Responses, whatever the upstream speaks (D21).
func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.MaxBodyBytes))
	if err != nil {
		writeResponsesProblem(w, &responses.Problem{
			Code:    "invalid_body",
			Message: "failed to read request body: " + err.Error(),
		})
		return
	}

	req, err := responses.Parse(body)
	if err != nil {
		var problem *responses.Problem
		if errors.As(err, &problem) {
			writeResponsesProblem(w, problem)
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_json",
			"request body is not valid JSON: "+err.Error())
		return
	}
	if unknown := unknownResponseFields(body, 5); len(unknown) > 0 {
		s.Log.Debug("forwarding unrecognised Responses fields (dropped)", "fields", unknown)
	}

	sourceSnapshot := s.sourceRegistry()
	requirements := responsesRequirements(req)

	cands, err := s.Router.Candidates(requirements, req.Model)
	if err != nil {
		if u, ok := asUnavailable(err); ok {
			s.Log.Warn("requested model unavailable",
				"protocol", "responses", "model", u.Model, "kind", int(u.Kind), "reason", u.Error())
			s.recordRefused(r, "responses", req.Model, req.Stream, s.clock(), u)
			writeModelUnavailable(w, u)
			return
		}
		s.Log.Error("routing failed", "protocol", "responses", "error", err)
		writeError(w, http.StatusServiceUnavailable, "no_model", s.noModelMessage())
		return
	}
	cands, ok := filterByKey(cands, r)
	if len(cands) == 0 {
		if !ok && s.keyScopeExcluded(r, requirements, req.Model) {
			writeKeyScopeError(w, r)
			return
		}
		s.logNoCandidate("responses", req.Model, requirements)
		writeError(w, http.StatusServiceUnavailable, "no_model", s.noModelMessage())
		return
	}
	s.logRoute("responses", req.Model, cands)

	opts := translate.ResponseToResponsesOptions(req, req.Model)

	// The chat payload is built once and the model name replaced per candidate.
	//
	// The replacement has to happen on the marshalled body, not on a cached
	// payload: a body built once carries whichever candidate was first, and the
	// failover would then ask the second relay for the first one's model — which
	// the relay can legitimately reject.
	chatPayload, dropped := translate.ResponseRequestToOpenAI(req, req.Model)
	if msg := translate.DescribeDropped(dropped); msg != "" {
		s.Log.Debug(msg, "protocol", "responses->openai", "model", req.Model)
	}
	chatBody, err := json.Marshal(chatPayload)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error",
			"failed to encode the translated request: "+err.Error())
		return
	}

	prepare := func(cand pool.Entry) (string, []byte, error) {
		openaiProto, anthropicProto := s.sourceProtocols(cand)
		switch {
		case openaiProto:
			payload, err := rewriteModel(chatBody, cand.ModelID)
			if err != nil {
				return "", nil, err
			}
			return "/chat/completions", payload, nil
		case anthropicProto:
			// Translate from the request, not from the chat body: Anthropic
			// requires max_tokens, so the default has to be filled in here.
			chat := chatPayload
			chat.Model = cand.ModelID
			converted, dropped := translate.RequestToAnthropic(chat)
			converted.Model = cand.ModelID
			if msg := translate.DescribeDropped(dropped); msg != "" {
				s.Log.Debug(msg, "protocol", "responses->openai->anthropic", "model", cand.ModelID)
			}
			out, err := json.Marshal(converted)
			if err != nil {
				return "", nil, fmt.Errorf("translate request: %w", err)
			}
			return "/messages", out, nil
		default:
			return "", nil, fmt.Errorf("source %s speaks neither openai nor anthropic", cand.Source.ID)
		}
	}

	write := func(out io.Writer, resp *http.Response, cand pool.Entry) (int64, error) {
		// The same order as prepare: a source that speaks both protocols is
		// served through chat completions, so the reply must be read as chat
		// too. Checking Anthropic first would parse a chat body as a Messages
		// object, which decodes to an empty reply rather than an error.
		upstreamOpenAI, upstreamAnthropic := s.sourceProtocols(cand)
		if upstreamAnthropic && !upstreamOpenAI {
			// The relay answered in Messages format; normalise it to chat
			// first so there is one path into Responses.
			switch {
			case req.Stream && isEventStream(resp):
				return s.anthropicStreamToResponses(out, resp.Body, cand, opts)
			case req.Stream:
				return s.anthropicJSONToResponsesStream(out, resp.Body, cand, opts)
			case isEventStream(resp):
				return s.anthropicStreamToResponsesJSON(out, resp.Body, cand, opts)
			default:
				return s.anthropicJSONToResponses(out, resp.Body, cand, opts)
			}
		}
		switch {
		case req.Stream && isEventStream(resp):
			return s.openAIStreamToResponses(out, resp.Body, cand, opts)
		case req.Stream:
			// The relay ignored stream=true; synthesise the event sequence.
			return s.openAIJSONToResponsesStream(out, resp.Body, cand, opts)
		case isEventStream(resp):
			return s.openAIStreamToResponsesJSON(out, resp.Body, cand, opts)
		default:
			return s.openAIJSONToResponses(out, resp.Body, cand, opts)
		}
	}

	s.serveCandidates(w, r, cands, attemptSpec{
		clientProto: "responses",
		sources:     sourceSnapshot,
		requested:   req.Model,
		bodyBytes:   int64(len(body)),
		stream:      req.Stream,
		prepare:     prepare,
		contentType: func(pool.Entry) string {
			if req.Stream {
				return "text/event-stream"
			}
			return "application/json"
		},
		write:      write,
		writeError: writeError,
	})
}

// writeResponsesProblem renders a request the gateway understood but cannot
// serve as asked, in the OpenAI envelope so SDK clients can branch on code.
func writeResponsesProblem(w http.ResponseWriter, problem *responses.Problem) {
	code := problem.Code
	if code == "" {
		code = "invalid_request_error"
	}
	message := problem.Message
	if problem.Param != "" {
		message = "[" + problem.Param + "] " + message
	}
	writeError(w, http.StatusBadRequest, code, message)
}

// unknownResponseFields reports top-level Responses fields the gateway does not
// read. They are logged, never rejected (FR-6.9).
func unknownResponseFields(body []byte, limit int) []string {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil
	}
	var unknown []string
	for name := range raw {
		if !knownResponseFields[name] {
			unknown = append(unknown, name)
			if limit > 0 && len(unknown) >= limit {
				break
			}
		}
	}
	return unknown
}

// --- OpenAI upstream -> Responses client ---

// openAIJSONToResponses converts a buffered chat completion into a Responses
// object.
func (s *Server) openAIJSONToResponses(out io.Writer, body io.Reader, cand pool.Entry, opts translate.ResponseOptions) (int64, error) {
	chat, err := readChatCompletion(body)
	if err != nil {
		return 0, err
	}
	return writeResponsesJSON(out, chat, cand, opts)
}

// openAIStreamToResponses converts an OpenAI SSE stream into Responses events.
func (s *Server) openAIStreamToResponses(out io.Writer, body io.Reader, cand pool.Entry, opts translate.ResponseOptions) (int64, error) {
	counter := &countWriter{w: out}
	reader := sse.NewReader(body)
	conv := translate.NewO2RStream("", cand.ModelID, opts)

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
		if translate.IsDone(ev.Data) || ev.Data == "" {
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

// openAIStreamToResponsesJSON handles a relay that streamed although the client
// asked for a single body: the events are reassembled into one response.
func (s *Server) openAIStreamToResponsesJSON(out io.Writer, body io.Reader, cand pool.Entry, opts translate.ResponseOptions) (int64, error) {
	reader := sse.NewReader(body)
	conv := translate.NewO2RStream("", cand.ModelID, opts)
	var events []sse.Event

	for {
		ev, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, err
		}
		if translate.IsDone(ev.Data) || ev.Data == "" {
			continue
		}
		var chunk translate.OpenAIStreamChunk
		if err := json.Unmarshal([]byte(ev.Data), &chunk); err != nil {
			continue
		}
		events = append(events, conv.Handle(chunk)...)
	}
	events = append(events, conv.Finish()...)

	converted := translate.AssembleResponsesResponse(events)
	return writeResponsesObject(out, converted)
}

// openAIJSONToResponsesStream turns a single completion into the Responses event
// sequence, for relays that ignore stream=true.
func (s *Server) openAIJSONToResponsesStream(out io.Writer, body io.Reader, cand pool.Entry, opts translate.ResponseOptions) (int64, error) {
	chat, err := readChatCompletion(body)
	if err != nil {
		return 0, err
	}
	counter := &countWriter{w: out}
	for _, ev := range translate.StreamFromChatResponse(chat, withModel(opts, cand)) {
		if _, err := counter.Write(sse.Encode(ev)); err != nil {
			return counter.n, err
		}
	}
	return counter.n, nil
}

// --- Anthropic upstream -> Responses client ---

// anthropicJSONToResponses converts a buffered Messages response into a
// Responses object.
func (s *Server) anthropicJSONToResponses(out io.Writer, body io.Reader, cand pool.Entry, opts translate.ResponseOptions) (int64, error) {
	chat, err := readAnthropicCompletion(body)
	if err != nil {
		return 0, err
	}
	return writeResponsesJSON(out, chat, cand, opts)
}

// anthropicStreamToResponses converts an Anthropic event stream into Responses
// events by normalising it to OpenAI chunks first.
func (s *Server) anthropicStreamToResponses(out io.Writer, body io.Reader, cand pool.Entry, opts translate.ResponseOptions) (int64, error) {
	counter := &countWriter{w: out}
	reader := sse.NewReader(body)
	a2o := translate.NewA2OStream("", cand.ModelID)
	o2r := translate.NewO2RStream("", cand.ModelID, opts)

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

// anthropicStreamToResponsesJSON handles a streamed Messages reply for a client
// that asked for one body.
func (s *Server) anthropicStreamToResponsesJSON(out io.Writer, body io.Reader, cand pool.Entry, opts translate.ResponseOptions) (int64, error) {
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
	chat := translate.AssembleOpenAIResponse(translate.AnthropicEventsToChunks(events, cand.ModelID))
	return writeResponsesJSON(out, chat, cand, opts)
}

// anthropicJSONToResponsesStream turns a single Messages response into the
// Responses event sequence, for relays that ignore stream=true.
func (s *Server) anthropicJSONToResponsesStream(out io.Writer, body io.Reader, cand pool.Entry, opts translate.ResponseOptions) (int64, error) {
	chat, err := readAnthropicCompletion(body)
	if err != nil {
		return 0, err
	}
	counter := &countWriter{w: out}
	for _, ev := range translate.StreamFromChatResponse(chat, withModel(opts, cand)) {
		if _, err := counter.Write(sse.Encode(ev)); err != nil {
			return counter.n, err
		}
	}
	return counter.n, nil
}

// --- helpers ---

// anthropicToOpenAICompletion normalises one Messages response (or a streamed
// one) into a chat completion, so the Anthropic and OpenAI upstreams converge on
// a single Responses rendering path.
func anthropicToOpenAICompletion(body []byte) (translate.OpenAIResponse, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var msg anthropic.Response
		if err := json.Unmarshal(trimmed, &msg); err == nil {
			return translate.ResponseToOpenAI(msg), nil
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
		return translate.OpenAIResponse{}, errors.New("upstream sent neither a message object nor events")
	}
	return translate.AssembleOpenAIResponse(translate.AnthropicEventsToChunks(events, "")), nil
}

// readChatCompletion decodes a buffered chat completion.
func readChatCompletion(body io.Reader) (translate.OpenAIResponse, error) {
	raw, err := readAllBounded(body, maxTranslatedBody)
	if err != nil {
		return translate.OpenAIResponse{}, err
	}
	var chat translate.OpenAIResponse
	if err := json.Unmarshal(raw, &chat); err != nil {
		return translate.OpenAIResponse{}, err
	}
	return chat, nil
}

// readAnthropicCompletion decodes a Messages response (streamed or not) and
// normalises it to a chat completion.
func readAnthropicCompletion(body io.Reader) (translate.OpenAIResponse, error) {
	raw, err := readAllBounded(body, maxTranslatedBody)
	if err != nil {
		return translate.OpenAIResponse{}, err
	}
	return anthropicToOpenAICompletion(raw)
}

// writeResponsesJSON renders one Responses object, stamping the model the
// gateway actually used.
func writeResponsesJSON(out io.Writer, chat translate.OpenAIResponse, cand pool.Entry, opts translate.ResponseOptions) (int64, error) {
	return writeResponsesObject(out, translate.ResponseFromOpenAI(chat, withModel(opts, cand)))
}

func writeResponsesObject(out io.Writer, response responses.Response) (int64, error) {
	data, err := json.Marshal(response)
	if err != nil {
		return 0, err
	}
	n, err := out.Write(data)
	return int64(n), err
}

// withModel records the selected model so the Responses object and its stream
// events agree with the X-Gateway-Model header.
func withModel(opts translate.ResponseOptions, cand pool.Entry) translate.ResponseOptions {
	opts.Model = cand.ModelID
	return opts
}

// anthropicResponse is the Messages response the gateway reads back when a
// relay only speaks Anthropic.
type anthropicResponse = anthropic.Response
