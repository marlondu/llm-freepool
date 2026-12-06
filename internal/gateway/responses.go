package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"llm-freepool/internal/pool"
	"llm-freepool/internal/responses"
	"llm-freepool/internal/router"
	"llm-freepool/internal/translate"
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
		openaiProto, anthropicProto := s.sourceProtocols(cand)
		upstream := "openai"
		if !openaiProto && anthropicProto {
			upstream = "anthropic"
		}
		return translate.Select("responses", upstream, req.Stream, isEventStream(resp), cand.ModelID, opts)(out, resp.Body)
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
