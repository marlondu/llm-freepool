// Package eventlog is the typed management audit stream (FR-13.3, FR-14.11,
// FR-10.7) on top of internal/journal.
//
// It is a thin typed layer on purpose: the file mechanics that are easy to get
// wrong (rotating before the write that crosses the limit, tolerating a torn
// final line, bounding growth by age and count) live in internal/journal and are
// written and tested once. What lives here is the part that is specific to an
// audit trail — what a management event is, and which fields must never be in it.
//
// Two properties are load-bearing and tested:
//
//   - Appends are durable before Append returns (SyncEach). An audit record that
//     a crash can lose is not a record of what happened, and the write rate is
//     human-scale, so an fsync per line costs nothing that matters.
//   - A query tolerates a torn line. A crash between write and fsync can leave
//     the last line half-written. That line is skipped and counted, never treated
//     as a fatal error.
//
// What is never recorded: request or response bodies (FR-10.3), credentials, or
// any field that could carry them. Actor is a label like "token" or "session",
// never the credential itself.
package eventlog

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"llm-api-gateway/internal/journal"
)

// FileName is the active log inside the state directory.
const FileName = "events.jsonl"

// Defaults for Options. They are deliberately generous for the write rate this
// gateway sees (management actions, not API traffic) and bounded on disk.
const (
	// DefaultRetention is how long rotated files are kept. Audit is the one
	// thing an operator reads *after* something went wrong, so the default is
	// longer than the 7 days chosen for request tracing (D11): request traces
	// answer "why was this request slow", audit answers "who changed the policy",
	// and the second question arrives later.
	DefaultRetention = journal.DefaultRetention
	// DefaultMaxBytes is the size at which the log rotates.
	DefaultMaxBytes = journal.DefaultMaxBytes
	// DefaultMaxFiles bounds rotated files by count, on top of the age limit.
	// With the defaults the event log cannot exceed roughly 256 MiB.
	DefaultMaxFiles = journal.DefaultMaxFiles
	// DefaultQueryLimit caps a query that did not ask for a limit, so a console
	// cannot ask for the whole retention window by accident.
	DefaultQueryLimit = journal.DefaultQueryLimit
)

// Result values, stored verbatim so the file can be grepped for failures
// without a query tool.
const (
	ResultOK     = "ok"
	ResultDenied = "denied"
	ResultError  = "error"
)

// Event is one record in the stream.
type Event struct {
	// At is when the operation finished, not when it started: for an audit
	// trail the moment that matters is the moment the change took effect.
	At time.Time `json:"at"`
	// Actor labels who performed it: "token" for the static admin token,
	// "session" for a console session, and later "user:<name>" (T8). It is a
	// label, never the credential.
	Actor string `json:"actor"`
	// Method and Route describe the operation. Route is the mux pattern
	// ("/admin/api/keys/{id}"), which keeps grouping queries possible; Path
	// carries the concrete target so an operator can tell which key was touched.
	Method string `json:"method"`
	Route  string `json:"route,omitempty"`
	Path   string `json:"path"`
	// Status is the HTTP status the client saw.
	Status int `json:"status"`
	// Result is ResultOK, ResultDenied or ResultError.
	Result string `json:"result"`
	// IP is the client address as the trusted proxy saw it.
	IP string `json:"ip,omitempty"`
	// DurationMS is the handler's wall time, useful when a write is slow enough
	// to be worth investigating.
	DurationMS int64 `json:"duration_ms,omitempty"`
}

// Options configures a Log. The zero value is not usable: Dir is required.
type Options struct {
	// Dir is the state directory holding events.jsonl.
	Dir string
	// Retention is how long rotated files are kept. Zero means
	// DefaultRetention; a negative value disables expiry.
	Retention time.Duration
	// MaxBytes is the rotation threshold. Zero means DefaultMaxBytes; a
	// negative value disables rotation.
	MaxBytes int64
	// MaxFiles caps rotated files. Zero means DefaultMaxFiles.
	MaxFiles int
	// Now is the clock, injectable so rotation and expiry are testable without
	// sleeping.
	Now func() time.Time
}

// Log appends to and reads the audit stream. It is safe for concurrent use.
type Log struct {
	j   *journal.Journal
	now func() time.Time
}

// Open prepares the log, creating events.jsonl if needed and expiring anything
// past its retention.
func Open(opt Options) (*Log, error) {
	j, err := journal.Open(journal.Options{
		Dir:       opt.Dir,
		Base:      FileName,
		Retention: opt.Retention,
		MaxBytes:  opt.MaxBytes,
		MaxFiles:  opt.MaxFiles,
		// Every audit record is durable before Append returns. The request trace
		// takes the other trade-off; see the journal package comment.
		SyncEach: true,
		Now:      opt.Now,
	})
	if err != nil {
		return nil, err
	}
	now := opt.Now
	if now == nil {
		now = time.Now
	}
	return &Log{j: j, now: now}, nil
}

// Append writes one event durably, rotating first if the line would push the
// file past its size limit.
func (l *Log) Append(e Event) error {
	if e.At.IsZero() {
		e.At = l.now()
	}
	if e.Result == "" {
		// A safety net for direct callers that did not set it. The admin guard
		// always sets it via ResultFor.
		e.Result = ResultFor(e.Status)
	}
	return l.j.Append(e)
}

// Close releases the file. Appends after Close fail rather than reopening.
func (l *Log) Close() error { return l.j.Close() }

// Prune expires rotated files now, without waiting for a rotation.
func (l *Log) Prune() error { return l.j.Prune() }

// Filter selects events from a query.
type Filter struct {
	// From and To bound At, inclusive at From and exclusive at To. Zero means
	// unbounded on that side.
	From, To time.Time
	// Actor matches Actor exactly.
	Actor string
	// Contains matches anywhere in the route, so "keys" finds every key
	// operation regardless of method or path shape.
	Contains string
	// Limit caps the returned events, newest first. Zero means
	// DefaultQueryLimit.
	Limit int
}

// QueryResult is the answer to a query.
type QueryResult struct {
	// Events are newest first.
	Events []Event
	// FilesRead is how many log files were opened, including the active one.
	FilesRead int
	// Skipped counts lines that could not be decoded, which is how a torn final
	// line from a crash shows up. A non-zero value is worth knowing about and
	// is never an error.
	Skipped int
}

// Query returns matching events, newest first.
func (l *Log) Query(f Filter) (QueryResult, error) {
	raw, err := l.j.Query(journal.Filter{
		From:  f.From,
		To:    f.To,
		Limit: f.Limit,
		Match: auditMatch(f),
	})
	if err != nil {
		return QueryResult{}, err
	}
	out := QueryResult{FilesRead: raw.FilesRead, Skipped: raw.Skipped}
	out.Events = make([]Event, 0, len(raw.Records))
	for _, rec := range raw.Records {
		var e Event
		if err := json.Unmarshal(rec, &e); err != nil {
			// The journal already validated the line as JSON; a shape mismatch
			// means the file was written by a different version. Counted, not
			// fatal, for the same reason a torn line is.
			out.Skipped++
			continue
		}
		out.Events = append(out.Events, e)
	}
	return out, nil
}

// auditMatch returns the record-level predicate for a filter. The time bound is
// applied here because the journal does not know where an event's timestamp
// lives.
func auditMatch(f Filter) func(json.RawMessage) bool {
	if f.From.IsZero() && f.To.IsZero() && f.Actor == "" && f.Contains == "" {
		return nil
	}
	return func(rec json.RawMessage) bool {
		var e Event
		if err := json.Unmarshal(rec, &e); err != nil {
			return false
		}
		if !f.From.IsZero() && e.At.Before(f.From) {
			return false
		}
		if !f.To.IsZero() && !e.At.Before(f.To) {
			return false
		}
		if f.Actor != "" && e.Actor != f.Actor {
			return false
		}
		if f.Contains != "" && !strings.Contains(e.Route, f.Contains) {
			return false
		}
		return true
	}
}

// ResultFor maps an HTTP status onto an audit result.
//
// It is exported so the producer of an event derives the value, not the store
// that happens to hold it. Deriving it inside a store implementation looks
// equivalent and is not: the seam allows other implementations (an in-memory
// recorder in a test, a future backend), and any of them that forgot the rule
// would file a denied write as a success — the single worst failure an audit
// trail can have.
func ResultFor(status int) string {
	switch {
	case status >= 200 && status < 300:
		return ResultOK
	case status == unauthorized || status == forbidden:
		return ResultDenied
	default:
		return ResultError
	}
}

// HTTP status values are spelled out rather than imported so the package has no
// dependency beyond the standard library and the journal.
const (
	unauthorized = 401
	forbidden    = 403
)

// Path returns the active log's path inside dir, for logging at startup.
func Path(dir string) string { return filepath.Join(dir, FileName) }
