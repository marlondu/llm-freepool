package admin

import (
	"net"
	"net/http"
	"strings"
	"time"

	"llm-api-gateway/internal/auth"
	"llm-api-gateway/internal/eventlog"
)

// statusRecorder captures the status code a handler wrote, so the audit record
// reports what the client actually saw rather than assuming success.
//
// It deliberately does not implement http.Flusher or http.Hijacker: no endpoint
// under /admin streams, so there is nothing to break, and adding those methods
// unconditionally would make every wrapper look like a Flusher to code that
// feature-detects. The streaming paths live on the API surface, which this
// wrapper never touches.
type statusRecorder struct {
	http.ResponseWriter
	status  int
	written bool
}

func (w *statusRecorder) WriteHeader(code int) {
	if !w.written {
		w.status = code
		w.written = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusRecorder) Write(b []byte) (int, error) {
	if !w.written {
		// A handler that writes a body without calling WriteHeader implies 200,
		// which is what the client would have seen.
		w.status = http.StatusOK
		w.written = true
	}
	return w.ResponseWriter.Write(b)
}

// auditOutcome is what the guard knows about a completed write.
type auditOutcome struct {
	status int
	// started is when the handler began, so the record can carry how long the
	// change took.
	started time.Time
}

// audit appends one event to the management audit stream (FR-14.11, FR-10.7).
//
// Two rules shape what goes in:
//
//   - Never a body, never a credential. The event carries the method, the route
//     pattern, the concrete path and the status. Request bodies hold source
//     configuration and key labels, and FR-10.3 already forbids persisting
//     conversation content; an audit file is read by people and copied around,
//     so it is the last place a secret should end up.
//   - Never fatal. If the audit write fails, the operation still happened and
//     the operator's change must not be undone or the response withheld over a
//     logging problem. The failure is logged at warn level instead, which is
//     also the signal that the disk or the permissions need attention.
func (s *Server) audit(r *http.Request, adminAuth *auth.AdminAuth, out *auditOutcome) {
	if s.Events == nil {
		return
	}

	e := eventlog.Event{
		Actor:  s.auditActor(r, adminAuth),
		Method: r.Method,
		// r.Pattern is the full registered pattern including its method
		// ("POST /admin/api/keys"). The method is dropped here because it is
		// already a field of its own, and leaving it in would make every route
		// filter match on a string that repeats it.
		Route: strings.TrimPrefix(r.Pattern, r.Method+" "),
		Path:  r.URL.Path,
		IP:    clientIP(r),
	}
	if out != nil {
		e.Status = out.status
		if !out.started.IsZero() {
			e.DurationMS = s.clock().Sub(out.started).Milliseconds()
		}
	} else {
		// The guard rejects an unauthorized caller with 401, so this is the
		// status the client saw without needing the recorder.
		e.Status = http.StatusUnauthorized
	}
	// Derived here, at the point of creation, so the verdict does not depend on
	// which EventStore implementation happens to be wired in.
	e.Result = eventlog.ResultFor(e.Status)
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		// Defensive: the guard only calls audit for writes and denials, but a
		// read must never end up in the stream even if a future route
		// registration changes that.
		return
	}

	if err := s.Events.Append(e); err != nil {
		s.logger().Warn("audit append failed",
			"route", e.Route, "method", e.Method, "err", err)
	}
}

// auditActor labels who made a management request, resolving the account name when
// one is available.
//
// The session payload carries an opaque account id and deliberately no username, so
// without this step every audit line would read "user:usr_0fa76fc07660" — useless to
// the person reading it six months later. The name is looked up here, where the
// account store is in reach, and it is never read from the cookie.
func (s *Server) auditActor(r *http.Request, adminAuth *auth.AdminAuth) string {
	p, ok := adminAuth.SessionPrincipal(r)
	if !ok {
		return auth.Anonymous.String()
	}
	if p.UserID != "" && s.Accounts != nil {
		if user, err := s.Accounts.GetByID(p.UserID); err == nil {
			return p.Named(user.Username).String()
		}
	}
	return p.String()
}

// clientIP returns the caller's address as the trusted edge saw it.
//
// The last X-Forwarded-For entry is used, not the first. The gateway binds
// loopback and nginx is the only ingress, and nginx appends the address it
// actually saw to whatever the client sent — so a client that forges
// "X-Forwarded-For: 1.2.3.4" ends up with its own address last. Taking the
// first entry would let a caller choose the identity the audit log records,
// which defeats the point of recording it.
//
// Host is stripped because RemoteAddr carries a port, and the port is noise in
// an audit trail.
func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		if last := strings.TrimSpace(parts[len(parts)-1]); last != "" {
			return last
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}
