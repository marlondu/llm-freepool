package gateway

import (
	"net/http"

	"llm-freepool/internal/anthropic"
	"llm-freepool/internal/router"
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
