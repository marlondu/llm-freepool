// Package gateway implements the client-facing HTTP surface: OpenAI-compatible
// endpoints, model selection, and streaming pass-through (FR-5, FR-6.1, FR-6.4).
package gateway

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"llm-api-gateway/internal/pool"
)

// X-Gateway-* diagnostic headers (FR-5.5).
const (
	HeaderModel    = "X-Gateway-Model"
	HeaderSource   = "X-Gateway-Source"
	HeaderAttempts = "X-Gateway-Attempts"
	HeaderRequest  = "X-Request-Id"
)

// Selector turns a client request into an ordered candidate list.
type Selector struct {
	Pool *pool.Pool

	// OnlyFree restricts routing to free models (FR-4.7 alias "free").
	OnlyFree bool

	// IncludeUnverified is the documented M0 shortcut: without a prober the
	// pool has no verified entries yet. M1 flips this off (FR-5.1 rule 5).
	IncludeUnverified bool
}

// Candidates resolves the requested model into candidates, newest first.
//
// A concrete, routable model is tried first when the client named one that is
// in the pool; otherwise the request falls back to the newest free model — the
// behaviour that removes manual model switching (G2/FR-4.7).
func (s Selector) Candidates(ctx context.Context, requested string) []pool.Entry {
	if s.Pool == nil {
		return nil
	}
	opts := pool.SelectOptions{
		OnlyFree:          s.OnlyFree,
		IncludeUnverified: s.IncludeUnverified,
	}

	all := s.Pool.Candidates(opts)
	if len(all) == 0 && !s.IncludeUnverified {
		// Nothing verified: degrade to unverified entries instead of failing,
		// and let the request-level retry/circuit breaker deal with failures.
		opts.IncludeUnverified = true
		all = s.Pool.Candidates(opts)
	}
	if len(all) == 0 {
		return nil
	}

	requested = strings.TrimSpace(requested)
	if requested == "" || requested == "auto" || requested == "free" || requested == "free:newest" {
		if requested == "free" || requested == "free:newest" {
			filtered := make([]pool.Entry, 0, len(all))
			for _, e := range all {
				if e.IsFree {
					filtered = append(filtered, e)
				}
			}
			if len(filtered) > 0 {
				return filtered
			}
		}
		return all
	}

	// Explicit model: put exact matches first, keep the rest as fallbacks.
	matches := make([]pool.Entry, 0, len(all))
	others := make([]pool.Entry, 0, len(all))
	for _, e := range all {
		if e.ModelID == requested || e.Canonical == requested {
			matches = append(matches, e)
			continue
		}
		others = append(others, e)
	}
	return append(matches, others...)
}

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
func (s *Server) ModelsHandler(w http.ResponseWriter, r *http.Request) {
	opts := pool.SelectOptions{OnlyFree: s.Selector.OnlyFree}
	if r.URL.Query().Get("scope") == "all" {
		opts.IncludeUnverified = true
	}
	entries := s.Selector.Pool.Candidates(opts)
	if len(entries) == 0 {
		entries = s.Selector.Pool.Candidates(pool.SelectOptions{IncludeUnverified: true})
	}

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

// ErrNoCandidate is returned when the pool cannot serve a request.
var ErrNoCandidate = fmt.Errorf("no available model in pool")
