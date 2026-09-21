package gateway

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"llm-api-gateway/internal/pool"
)

// Version is reported by /readyz and the startup log.
const Version = "0.4.0-m4"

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
}

type modelList struct {
	Object string           `json:"object"`
	Data   []modelListEntry `json:"data"`
}

// ModelsHandler serves GET /v1/models from the pool.
//
// Only routable entries are listed unless ?scope=all is passed: the model list
// is what clients pick from, so advertising an unverified model would invite
// failures (FR-4.6).
func (s *Server) ModelsHandler(w http.ResponseWriter, r *http.Request) {
	opts := s.Router.Options()
	sel := pool.SelectOptions{OnlyFree: opts.OnlyFree}
	if r.URL.Query().Get("scope") == "all" {
		sel.IncludeUnverified = true
	}
	entries := opts.Pool.Candidates(sel)

	list := modelList{Object: "list", Data: make([]modelListEntry, 0, len(entries))}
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
