package routes

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"llm-freepool/internal/journal"
)

// TraceFileName is the request trace log inside the state directory.
const TraceFileName = "requests.jsonl"

// Trace defaults. The retention is D11's 7 days, deliberately shorter than the
// audit stream's 30: a request trace answers "why was this request slow or
// wrong", which is a question asked while it is still relevant, whereas the
// audit stream answers "who changed the policy", which arrives later.
const (
	// DefaultTraceRetention is 7 days (D11).
	DefaultTraceRetention = 7 * 24 * time.Hour
	// DefaultTraceMaxBytes is the size at which the trace rotates.
	DefaultTraceMaxBytes = 8 << 20
	// DefaultTraceMaxFiles bounds rotated trace files by count, on top of the age
	// limit. With the defaults the trace cannot exceed roughly 256 MiB.
	DefaultTraceMaxFiles = 32
	// DefaultTraceQueryLimit caps a query that did not ask for a limit.
	DefaultTraceQueryLimit = 200
)

// Bounds applied before a decision reaches the disk.
//
// Both exist because a field the gateway does not control flows into an operator's
// terminal and into grep. Neither is about being tidy; both are about a trace
// file staying a diagnostic artefact instead of becoming a channel.
const (
	// maxRequestIDLen bounds the client-supplied request id.
	//
	// The gateway echoes X-Request-Id verbatim, so a client chooses this string.
	// Go caps request headers at 1 MiB by default, which means one request id
	// could be a megabyte of arbitrary bytes copied into the trace file on every
	// call. A real id is "req_1756363210123456789" or a short UUID.
	maxRequestIDLen = 128
	// maxErrorLen bounds a recorded error string. Of everything in a Decision,
	// an upstream error message is the most plausible way for conversation content
	// to reach disk: some providers echo part of the request back in an error
	// body. FR-10.3 says bodies are not persisted, and this is the field through
	// which they would try.
	maxErrorLen = 300
)

// TraceStore persists routing decisions so they survive a restart and can be
// searched by request id, model, status or time (FR-13.4).
//
// It is buffered rather than fsynced per record. A request trace lands on the
// request path, and an fsync per request would put a disk round trip in front of
// every completion, which NFR-1 exists to prevent. The trade is explicit:
//
//   - Accepted records are in the page cache immediately, so a process crash
//     loses nothing.
//   - A machine-level power loss can lose the most recent flush interval, which
//     the persist schedule bounds to seconds.
//   - A clean shutdown flushes everything (Close), so a restart loses nothing.
//
// The audit stream takes the opposite trade, and both are right for their
// purpose: a lost audit record is a lost fact about who changed what, while a
// lost request trace is a lost diagnostic.
type TraceStore struct {
	j *journal.Journal
}

// TraceOptions configures a TraceStore. Dir is required.
type TraceOptions struct {
	// Dir is the state directory holding requests.jsonl.
	Dir string
	// Retention is how long rotated files are kept. Zero means
	// DefaultTraceRetention; negative disables expiry.
	Retention time.Duration
	// MaxBytes is the rotation threshold. Zero means DefaultTraceMaxBytes.
	MaxBytes int64
	// MaxFiles caps rotated files. Zero means DefaultTraceMaxFiles.
	MaxFiles int
	// Now is the clock, injectable for tests.
	Now func() time.Time
}

// OpenTrace opens or creates the request trace log, expiring anything past its
// retention. A missing log is not an error.
func OpenTrace(opt TraceOptions) (*TraceStore, error) {
	if opt.Dir == "" {
		return nil, fmt.Errorf("routes: TraceOptions.Dir is required")
	}
	j, err := journal.Open(journal.Options{
		Dir:       opt.Dir,
		Base:      TraceFileName,
		Retention: opt.Retention,
		MaxBytes:  opt.MaxBytes,
		MaxFiles:  opt.MaxFiles,
		// Buffered: see the type comment. Flushed by the persist schedule and on
		// close, never per request.
		SyncEach: false,
		Now:      opt.Now,
	})
	if err != nil {
		return nil, err
	}
	return &TraceStore{j: j}, nil
}

// Record appends one decision, after bounding the fields a client can influence.
func (t *TraceStore) Record(d Decision) error {
	if d.ID == "" {
		return nil
	}
	d = sanitise(d)
	return t.j.Append(d)
}

// Flush writes buffered records out. Called from the persist schedule.
func (t *TraceStore) Flush() error { return t.j.Flush() }

// Close flushes and releases the log.
func (t *TraceStore) Close() error { return t.j.Close() }

// Prune expires rotated files now.
func (t *TraceStore) Prune() error { return t.j.Prune() }

// Path returns the trace log's path inside dir, for logging at startup.
func TracePath(dir string) string { return filepath.Join(dir, TraceFileName) }

// sanitise bounds the fields that are not the gateway's to choose.
func sanitise(d Decision) Decision {
	d.ID = boundString(d.ID, maxRequestIDLen)
	for i := range d.Attempts {
		if d.Attempts[i].Error != "" {
			d.Attempts[i].Error = boundString(d.Attempts[i].Error, maxErrorLen)
		}
		// Model ids come from a remote catalog, so they get the same treatment as
		// any other untrusted string that lands in an operator's terminal.
		d.Attempts[i].ModelID = boundString(d.Attempts[i].ModelID, maxRequestIDLen)
	}
	d.RequestedModel = boundString(d.RequestedModel, maxRequestIDLen)
	d.Chosen = boundString(d.Chosen, maxRequestIDLen)
	d.Source = boundString(d.Source, maxRequestIDLen)
	d.KeyID = boundString(d.KeyID, maxRequestIDLen)
	return d
}

// boundString truncates s and strips control characters.
//
// Stripping matters as much as the length cap: a newline inside a recorded value
// would break grep -n and could fake a second line in an operator's view of the
// file. Tab is kept because the CLI's own output uses it.
func boundString(s string, max int) string {
	if s == "" {
		return ""
	}
	clean := strings.Map(func(r rune) rune {
		if r == '\t' {
			return r
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	if len(clean) <= max {
		return clean
	}
	// Cut on a rune boundary so the result stays valid UTF-8; a truncated file
	// that fails to decode is worse than a long id.
	cut := max
	for cut > 0 && !utf8Start(clean[cut]) {
		cut--
	}
	return clean[:cut] + "…(truncated)"
}

// utf8Start reports whether b begins a UTF-8 rune.
func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

// TraceFilter selects decisions.
type TraceFilter struct {
	// From and To bound At, inclusive at From and exclusive at To.
	From, To time.Time
	// RequestID matches the request id exactly.
	RequestID string
	// Model matches a substring of either the requested or the chosen model, so
	// "which requests asked for X" and "which requests landed on X" are both one
	// query.
	Model string
	// Status matches the HTTP status exactly.
	Status int
	// KeyID matches the calling key exactly.
	KeyID string
	// KeyIDs matches a set of keys: the decisions made with *any* of them. It is
	// how "everything this account's keys did" is expressed, which is the question
	// the admin API has to answer for an ordinary account (FR-14.7).
	//
	// A non-nil but empty KeyIDs matches nothing, deliberately. nil means "no
	// restriction", and treating an empty slice the same way would turn "this
	// account owns no keys" into "show every request in the deployment" — the kind
	// of bug that only appears for accounts nobody creates until the day somebody
	// does. The distinction between nil and empty is load-bearing here, so callers
	// must build the slice with make([]string, 0, n) rather than var ids []string
	// followed by appends that happen not to run.
	KeyIDs []string
	// Limit caps the result, newest first. Zero means DefaultTraceQueryLimit.
	Limit int
	// Offset skips that many of the newest matches, for paged listing.
	Offset int
}

// Matches reports whether one decision satisfies the filter.
//
// The in-memory ring and the persisted trace answer the same question from the
// same code, which is the point: the console's live view and its historical view
// have to agree, and two hand-written predicates would eventually disagree about
// one record and leave an operator unable to say which answer was right.
func (f TraceFilter) Matches(d Decision) bool {
	if !f.From.IsZero() && d.At.Before(f.From) {
		return false
	}
	if !f.To.IsZero() && !d.At.Before(f.To) {
		return false
	}
	if f.RequestID != "" && d.ID != f.RequestID {
		return false
	}
	// KeyID and KeyIDs are independent restrictions and both apply, so a caller
	// that knows an account's key set can narrow to one of its keys without the two
	// filters having to be reconciled.
	if f.KeyID != "" && d.KeyID != f.KeyID {
		return false
	}
	if f.KeyIDs != nil && !containsString(f.KeyIDs, d.KeyID) {
		return false
	}
	if f.Status != 0 && d.Status != f.Status {
		return false
	}
	if f.Model != "" &&
		!strings.Contains(d.RequestedModel, f.Model) &&
		!strings.Contains(d.Chosen, f.Model) {
		return false
	}
	return true
}

// Unrestricted reports whether the filter would accept every record, so a caller
// can skip the work entirely.
func (f TraceFilter) Unrestricted() bool {
	return f.From.IsZero() && f.To.IsZero() && f.RequestID == "" && f.Model == "" &&
		f.Status == 0 && f.KeyID == "" && f.KeyIDs == nil
}

func containsString(set []string, want string) bool {
	for _, v := range set {
		if v == want {
			return true
		}
	}
	return false
}

// TraceResult is the answer to a trace query.
type TraceResult struct {
	// Decisions are newest first.
	Decisions []Decision
	// Total is how many decisions matched before Offset and Limit were applied.
	Total int
	// FilesRead is how many trace files were read.
	FilesRead int
	// Skipped counts undecodable lines, which is how a torn final line from a
	// crash becomes visible instead of silently shrinking the history.
	Skipped int
}

// Query returns matching decisions, newest first.
func (t *TraceStore) Query(f TraceFilter) (TraceResult, error) {
	raw, err := t.j.Query(journal.Filter{
		From:   f.From,
		To:     f.To,
		Limit:  f.Limit,
		Offset: f.Offset,
		Match:  traceMatch(f),
	})
	if err != nil {
		return TraceResult{}, err
	}
	out := TraceResult{Total: raw.Total, FilesRead: raw.FilesRead, Skipped: raw.Skipped}
	out.Decisions = make([]Decision, 0, len(raw.Records))
	for _, rec := range raw.Records {
		var d Decision
		if err := json.Unmarshal(rec, &d); err != nil {
			out.Skipped++
			continue
		}
		out.Decisions = append(out.Decisions, d)
	}
	return out, nil
}

// traceMatch returns the record-level predicate. The time bound is applied here
// because the journal does not know where a decision's timestamp lives.
func traceMatch(f TraceFilter) func(json.RawMessage) bool {
	if f.Unrestricted() {
		return nil
	}
	return func(rec json.RawMessage) bool {
		var d Decision
		if err := json.Unmarshal(rec, &d); err != nil {
			return false
		}
		return f.Matches(d)
	}
}

// Restore returns the newest n persisted decisions, so a restarting gateway can
// repopulate its in-memory ring.
//
// This is what makes a request id useful across a restart. The client is told its
// id in the X-Request-Id response header, and an operator holding that id after
// a deploy would otherwise get "unknown_request" for a request the gateway
// actually served — the one moment the trace is worth having.
func (t *TraceStore) Restore(n int) ([]Decision, error) {
	if n <= 0 {
		return nil, nil
	}
	res, err := t.Query(TraceFilter{Limit: n})
	if err != nil {
		return nil, err
	}
	return res.Decisions, nil
}
