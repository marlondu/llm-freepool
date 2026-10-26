package gateway

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"llm-api-gateway/internal/auth"
	"llm-api-gateway/internal/router"
	"llm-api-gateway/internal/routes"
)

// writeModelUnavailable turns a router.UnavailableError into the response a
// client can act on (FR-5.10).
//
// The four kinds get four different statuses because they need four different
// client behaviours, and giving them one status is what made the previous
// behaviour impossible to diagnose: a model that does not exist, one that is
// quarantined and one that cannot do what was asked all returned HTTP 200 with a
// different model substituted.
//
//	404 unknown_model           the name is not in the pool — a typo, or retired upstream
//	400 model_lacks_capability  the model exists but cannot do what was asked
//	409 model_disabled           an operator turned it off; retrying will not help
//	503 model_unavailable        quarantined or not yet probed; it may come back
//
// The status split follows the same shape as internal/admin's writeAccountError
// (not-found -> 404, conflict -> 409, rejected -> 400), so the codebase now has one
// convention for "the server understood, and here is why it is saying no".
func writeModelUnavailable(w http.ResponseWriter, err *router.UnavailableError) {
	status := unavailableStatus(err)
	detail := errorDetail{
		Message:     unavailableMessage(err),
		Type:        errorTypeFor(status),
		Param:       err.Model,
		Code:        unavailableCode(err),
		Missing:     err.Missing,
		States:      err.States,
		Replacement: err.Replacement,
	}
	if secs := int(err.RetryAfter / time.Second); secs > 0 {
		detail.RetryAfterSeconds = secs
	}
	writeJSON(w, status, errorBody{Error: detail})
}

// unavailableStatus resolves the status, including the 409/503 split inside
// NotRoutable: an operator-disabled model is a decision and will not change by
// retrying, while a quarantined one is a condition and should be retried.
func unavailableStatus(err *router.UnavailableError) int {
	switch err.Kind {
	case router.UnknownName:
		return http.StatusNotFound
	case router.LacksCapability:
		return http.StatusBadRequest
	case router.NameRemoved:
		// 503 rather than 404: the model existed, and a client that retries after
		// reconfiguring will succeed. 404 would read as "this gateway never had it".
		return http.StatusServiceUnavailable
	default:
		for _, s := range err.States {
			if s.Disabled {
				return http.StatusConflict
			}
		}
		return http.StatusServiceUnavailable
	}
}

func unavailableCode(err *router.UnavailableError) string {
	if err.Kind == router.NotRoutable && unavailableStatus(err) == http.StatusConflict {
		return "model_disabled"
	}
	switch err.Kind {
	case router.UnknownName:
		return "unknown_model"
	case router.LacksCapability:
		return "model_lacks_capability"
	case router.NotRoutable:
		return "model_unavailable"
	default:
		return "model_name_removed"
	}
}

func unavailableMessage(err *router.UnavailableError) string {
	switch err.Kind {
	case router.NameRemoved:
		return fmt.Sprintf("the virtual model %q has been removed; %q does the same thing. "+
			"GET /v1/models lists the names this gateway accepts.", err.Model, err.Replacement)
	case router.UnknownName:
		return fmt.Sprintf("no model named %q is in the pool. "+
			"GET /v1/models lists what can be served right now.", err.Model)
	case router.LacksCapability:
		return fmt.Sprintf("model %q exists but does not satisfy this request: missing %s. "+
			"No other model is substituted, because a substitute would not necessarily "+
			"have the capabilities this request asked for.",
			err.Model, strings.Join(err.Missing, ", "))
	default:
		return notRoutableMessage(err)
	}
}

func notRoutableMessage(err *router.UnavailableError) string {
	perSource := make([]string, 0, len(err.States))
	disabled := false
	for _, s := range err.States {
		why := s.Reason
		if why == "" {
			why = string(s.State)
		}
		perSource = append(perSource, fmt.Sprintf("%s: %s (%s)", s.Source, why, s.State))
		if s.Disabled {
			disabled = true
		}
	}
	msg := fmt.Sprintf("model %q is not available for routing: %s",
		err.Model, strings.Join(perSource, "; "))
	switch {
	case disabled:
		msg += ". It has been turned off; retrying will not help until an operator re-enables it."
	case err.RetryAfter > 0:
		msg += fmt.Sprintf(". It is scheduled to be re-checked in about %d seconds.",
			int(err.RetryAfter.Seconds()))
	}
	return msg
}

// asUnavailable extracts a *router.UnavailableError from err, if that is what it is.
func asUnavailable(err error) (*router.UnavailableError, bool) {
	var u *router.UnavailableError
	if errors.As(err, &u) {
		return u, true
	}
	return nil, false
}

// writeAnthropicModelUnavailable is the Anthropic-shaped twin of
// writeModelUnavailable.
//
// It carries only the message because Anthropic's error object has no detail
// field to hang `missing` / `states` on — the per-source breakdown is folded into
// the prose instead. The status and code are the same as the OpenAI path, so a
// client sees one contract regardless of which endpoint it called.
func writeAnthropicModelUnavailable(w http.ResponseWriter, err *router.UnavailableError) {
	writeAnthropicError(w, unavailableStatus(err), unavailableCode(err), unavailableMessage(err))
}

// unavailableKindName is the wire spelling of a router.UnavailableKind, used as the
// trace's `unavailable` field.
//
// It is a switch rather than a cast because UnavailableKind is an int enum: casting
// would put "2" in the trace, which tells an operator reading the console nothing.
// The names are also the error `code`s the client already sees, so a trace row and
// a client-side error can be matched by eye.
func unavailableKindName(kind router.UnavailableKind) string {
	switch kind {
	case router.UnknownName:
		return "unknown_model"
	case router.LacksCapability:
		return "model_lacks_capability"
	case router.NotRoutable:
		return "model_unavailable"
	case router.NameRemoved:
		return "model_name_removed"
	default:
		return "model_unavailable"
	}
}

// recordRefused writes a refused request to the trace and the request metrics
// without billing the key.
//
// Without this the console could not see these requests at all, which is a
// particular loss for the 503/409 kinds: a client stuck on a quarantined or
// disabled model would produce no trace row, no attempt count and no status, and
// the only evidence it ever existed was the client's own error log. The decision to
// refuse is a routing outcome, so it belongs in the routing trace next to every
// other one.
func (s *Server) recordRefused(r *http.Request, protocol, requested string, stream bool, started time.Time, err *router.UnavailableError) {
	decision := routes.Decision{
		ID:             requestIDFrom(r.Context()),
		At:             started,
		Protocol:       protocol,
		RequestedModel: requested,
		Stream:         stream,
		// No Chosen and no Candidates: nothing was tried. Leaving them empty is the
		// honest record — a synthetic candidate list would suggest the gateway had
		// options and gave up.
		Status:      unavailableStatus(err),
		LatencyMS:   s.clock().Sub(started).Milliseconds(),
		Unavailable: unavailableKindName(err.Kind),
	}
	if key, ok := auth.KeyFrom(r.Context()); ok {
		decision.KeyID = key.ID
	}
	s.recordDecision(decision)
}
