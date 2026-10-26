package gateway

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"llm-api-gateway/internal/pool"
	"llm-api-gateway/internal/router"
)

// X-Gateway-* diagnostic headers (FR-5.5).
const (
	HeaderModel    = "X-Gateway-Model"
	HeaderSource   = "X-Gateway-Source"
	HeaderAttempts = "X-Gateway-Attempts"
	HeaderRequest  = "X-Request-Id"
)

// ErrNoCandidate is returned when the pool cannot serve a request.
var ErrNoCandidate = errors.New("no available model in pool")

// modelListEntry is the OpenAI /v1/models item shape (FR-4.6).
type modelListEntry struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
	// Description is only set for virtual models. Real catalog entries already
	// have a name that says what they are; a bare "auto" does not, and agent
	// clients that render descriptions are the ones this feature exists for.
	Description string `json:"description,omitempty"`
}

type modelList struct {
	Object string           `json:"object"`
	Data   []modelListEntry `json:"data"`
}

// virtualModelOwner marks the synthetic entries so a client can tell a routing
// policy apart from a catalog model. It is not a source id.
const virtualModelOwner = "gateway"

// ModelsHandler serves GET /v1/models from the pool.
//
// Only routable entries are listed unless ?scope=all is passed: the model list
// is what clients pick from, so advertising an unverified model would invite
// failures (FR-4.6).
//
// The built-in virtual models are listed first and unconditionally (FR-4.6,
// FR-4.7). They are not pool entries, so no scope filter applies to them, and
// they stay listed even when the pool is empty: a client picking a model from
// this list is choosing a routing policy, and that choice remains valid whether
// or not a probe has succeeded yet. Hiding them would leave an agent client with
// nothing to select on a fresh install, which is exactly the moment the default
// policy is most useful.
func (s *Server) ModelsHandler(w http.ResponseWriter, r *http.Request) {
	opts := s.Router.Options()
	sel := pool.SelectOptions{OnlyFree: opts.OnlyFree}
	if r.URL.Query().Get("scope") == "all" {
		sel.IncludeUnverified = true
	}
	entries := opts.Pool.Candidates(sel)

	virtual := router.VirtualModels()
	list := modelList{Object: "list", Data: make([]modelListEntry, 0, len(entries)+len(virtual))}
	for _, v := range virtual {
		// created stays 0: these are not catalog entries and have no release
		// date. Inventing one would misreport how old a model is, and a client
		// sorting by this field would rank a policy above every real model.
		list.Data = append(list.Data, modelListEntry{
			ID:          v.ID,
			Object:      "model",
			Created:     0,
			OwnedBy:     virtualModelOwner,
			Description: v.Description,
		})
	}
	for _, e := range entries {
		list.Data = append(list.Data, modelListEntry{
			ID:      e.ModelID,
			Object:  "model",
			Created: e.Created,
			OwnedBy: e.Source.ID,
		})
	}
	writeJSON(w, http.StatusOK, list)
}

// errorBody is the OpenAI error envelope (FR-6.8).
type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Param   string `json:"param,omitempty"`
	Code    string `json:"code,omitempty"`

	// The two fields below are set only on a requested-model error (FR-5.10), and
	// they exist so the caller can act on the answer instead of parsing prose:
	// Missing names the requirements the model does not satisfy, and States gives
	// the per-upstream breakdown for a model that exists but is not routable.
	//
	// `param` already carries the model name (OpenAI's convention for "which
	// parameter was wrong"), so it is reused rather than adding a Model field.
	Missing []string           `json:"missing,omitempty"`
	States  []router.StateInfo `json:"states,omitempty"`

	// RetryAfterSeconds is a hint, not a guarantee — see router.backoffHint. It is
	// absent when retrying cannot help, such as a manually disabled model.
	RetryAfterSeconds int `json:"retry_after_seconds,omitempty"`

	// Replacement names what to use instead, for a removed virtual model name.
	Replacement string `json:"replacement,omitempty"`
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, errorBody{Error: errorDetail{
		Message: msg,
		Type:    errorTypeFor(status),
		Code:    code,
	}})
}

func errorTypeFor(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case http.StatusServiceUnavailable:
		return "api_error"
	default:
		if status >= 500 {
			return "api_error"
		}
		return "invalid_request_error"
	}
}

func attemptsHeader(n int) string { return strconv.Itoa(n) }

func trimSpace(s string) string { return strings.TrimSpace(s) }
