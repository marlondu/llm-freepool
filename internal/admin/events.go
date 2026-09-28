package admin

import (
	"net/http"
	"strconv"
	"time"

	"llm-api-gateway/internal/eventlog"
)

// handleEvents serves the management audit stream (FR-14.11).
//
// Query parameters:
//
//	since   RFC3339 or a Go duration ("24h", "90m"); default 24h
//	until   RFC3339; default now
//	actor   exact match on the actor label ("token", "session", "anonymous")
//	route   substring of the route, so "keys" finds every key operation
//	limit   cap on returned events, newest first; default 200
//
// A nil Events is answered with an empty stream rather than an error: a gateway
// built without auditing should read as "nothing recorded", not as broken.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	empty := map[string]any{"events": []any{}, "count": 0}
	if s.Events == nil {
		writeJSON(w, http.StatusOK, empty)
		return
	}

	now := s.clock()
	filter := eventlog.Filter{
		To:       now,
		Actor:    r.URL.Query().Get("actor"),
		Contains: r.URL.Query().Get("route"),
		Limit:    eventlog.DefaultQueryLimit,
	}

	if raw := r.URL.Query().Get("since"); raw != "" {
		t, err := parseEventTime(raw, now)
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad_request",
				"since must be RFC3339 or a duration like 24h")
			return
		}
		filter.From = t
	}
	if raw := r.URL.Query().Get("until"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "until must be RFC3339")
			return
		}
		filter.To = t
	}
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "bad_request", "limit must be a non-negative integer")
			return
		}
		if n > 0 {
			filter.Limit = n
		}
	}

	result, err := s.Events.Query(filter)
	if err != nil {
		// A query failure is a real problem — the operator asked for the audit
		// trail and could not get it — so it is reported as a server error
		// rather than an empty list that looks like "nothing happened".
		s.logger().Error("audit query failed", "err", err)
		writeError(w, http.StatusInternalServerError, "query_failed", "could not read the event log")
		return
	}

	events := make([]any, 0, len(result.Events))
	for _, e := range result.Events {
		view := map[string]any{
			"at":     e.At.UTC().Format(time.RFC3339),
			"actor":  e.Actor,
			"method": e.Method,
			"path":   e.Path,
			"status": e.Status,
			"result": e.Result,
		}
		if e.Route != "" {
			view["route"] = e.Route
		}
		if e.IP != "" {
			view["ip"] = e.IP
		}
		if e.DurationMS > 0 {
			view["duration_ms"] = e.DurationMS
		}
		events = append(events, view)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"events": events,
		"count":  len(events),
		// skipped surfaces lines that could not be decoded, which is how a torn
		// final line from a crash becomes visible instead of silently shrinking
		// the audit trail. files_read says how much was actually scanned.
		"files_read": result.FilesRead,
		"skipped":    result.Skipped,
	})
}

// parseEventTime accepts either an absolute RFC3339 timestamp or a duration
// relative to now ("24h", "90m", "168h").
//
// The duration form is what an operator actually types when asking "what did
// anyone change today", and it keeps the console from having to format dates.
func parseEventTime(raw string, now time.Time) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return time.Time{}, err
	}
	if d < 0 {
		return time.Time{}, errNegativeWindow
	}
	return now.Add(-d), nil
}

type windowError string

func (e windowError) Error() string { return string(e) }

const errNegativeWindow = windowError("negative duration")
