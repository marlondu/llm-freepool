package gateway

import (
	"encoding/json"
	"fmt"
	"strings"

	"llm-api-gateway/internal/router"
)

// chatRequest is the subset of the OpenAI request the gateway must understand.
// Everything else is forwarded untouched so provider-specific parameters keep
// working (FR-6.9).
type chatRequest struct {
	Model               string            `json:"model"`
	Stream              bool              `json:"stream"`
	Messages            []json.RawMessage `json:"messages"`
	MaxTokens           int               `json:"max_tokens"`
	MaxCompletionTokens int               `json:"max_completion_tokens"`
	Tools               []json.RawMessage `json:"tools"`
	ToolChoice          json.RawMessage   `json:"tool_choice"`
	ResponseFormat      json.RawMessage   `json:"response_format"`
}

type chatMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// knownFields is the allowlist used only for diagnostic logging. Unknown fields
// are forwarded, never rejected (FR-6.9).
var knownFields = map[string]bool{
	"model": true, "messages": true, "stream": true, "max_tokens": true,
	"max_completion_tokens": true, "temperature": true, "top_p": true,
	"n": true, "stop": true, "presence_penalty": true, "frequency_penalty": true,
	"logit_bias": true, "logprobs": true, "top_logprobs": true, "user": true,
	"tools": true, "tool_choice": true, "parallel_tool_calls": true,
	"response_format": true, "seed": true, "stream_options": true,
	"reasoning_effort": true, "service_tier": true, "metadata": true,
	"modalities": true, "prediction": true, "store": true, "safety_identifier": true,
	"thinking": true,
}

// requirements derives the routing constraints from a request (FR-5.2).
func (r chatRequest) requirements() router.Requirements {
	req := router.Requirements{NeedTools: len(r.Tools) > 0}

	var promptBytes int
	for _, raw := range r.Messages {
		size, vision := inspectContent(raw)
		promptBytes += size
		if vision {
			req.NeedVision = true
		}
	}
	if len(r.ResponseFormat) > 0 {
		var rf struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(r.ResponseFormat, &rf); err == nil {
			switch rf.Type {
			case "json_object", "json_schema":
				req.NeedJSON = true
			}
		} else {
			req.NeedJSON = true
		}
	}

	maxOut := r.MaxCompletionTokens
	if maxOut <= 0 {
		maxOut = r.MaxTokens
	}
	req.RequiredContext = estimateTokens(promptBytes) + maxOut
	return req
}

// inspectContent returns the message's byte size and whether it carries an
// image part.
func inspectContent(raw json.RawMessage) (size int, vision bool) {
	var msg chatMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		return len(raw), false
	}
	size = len(msg.Content)

	// Content is either a plain string ...
	var asString string
	if err := json.Unmarshal(msg.Content, &asString); err == nil {
		return size, false
	}
	// ... or an array of parts (text, image_url, input_audio, ...).
	var parts []struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(msg.Content, &parts); err != nil {
		return size, false
	}
	for _, p := range parts {
		switch p.Type {
		case "image_url", "input_image", "image":
			vision = true
		}
	}
	return size, vision
}

// estimateTokens approximates a prompt's token count from its byte size.
//
// This is deliberately crude (roughly four bytes per token for English text):
// it feeds a context-window filter, where being approximately right is enough,
// and it costs nothing.
func estimateTokens(bytes int) int {
	if bytes <= 0 {
		return 0
	}
	return bytes/4 + 1
}

// unknownRequestFields reports forwarded-but-unrecognised top-level fields.
func unknownRequestFields(body []byte, limit int) []string {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil
	}
	var unknown []string
	for name := range raw {
		if !knownFields[name] {
			unknown = append(unknown, name)
			if limit > 0 && len(unknown) >= limit {
				break
			}
		}
	}
	return unknown
}

// describeRoute renders the candidate list for the route log (FR-5.7).
func describeRoute(cands []router.Candidate, limit int) string {
	if limit <= 0 {
		limit = 3
	}
	parts := make([]string, 0, limit)
	for i, c := range cands {
		if i >= limit {
			break
		}
		parts = append(parts, fmt.Sprintf("%s(%.3f)", c.Entry.ModelID, c.Score))
	}
	if len(cands) > limit {
		parts = append(parts, fmt.Sprintf("+%d more", len(cands)-limit))
	}
	return strings.Join(parts, " > ")
}
