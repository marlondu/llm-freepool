// Package eventlog is the append-only audit stream for management writes
// (FR-13.3, FR-14.11, FR-10.7).
//
// It is deliberately not built on store.Save: that rewrites a whole value and
// keeps backups, which is the wrong shape for a log. A backup copy of an audit
// log doubles the audit data and makes "what happened last Tuesday" harder to
// answer, because the answer is spread over a file and its timestamped twins.
// Here every record is one JSON line appended to events.jsonl; the file rotates
// when it reaches a size limit, and rotated files expire by age (FR-13.9).
//
// Two properties are load-bearing and tested:
//
//   - Appends are durable before Append returns. An audit record that a crash
//     can lose is not an audit record, and the write rate is human-scale (an
//     operator clicking in a console), so an fsync per line costs nothing that
//     matters.
//   - A query tolerates a torn line. A crash between write and fsync can leave
//     the last line half-written. That line is skipped and counted, never
//     treated as a fatal error, and the count is reported so an operator can
//     see that something was truncated.
//
// What is never recorded: request or response bodies (FR-10.3), credentials, or
// any field that could carry them. Actor is a label like "token" or
// "session", never the credential itself.
package eventlog

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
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
	DefaultRetention = 30 * 24 * time.Hour
	// DefaultMaxBytes is the size at which the log rotates.
	DefaultMaxBytes = 8 << 20
	// DefaultMaxFiles bounds rotated files by count, on top of the age limit.
	// Age alone does not bound disk: one day of a runaway writer could produce
	// hundreds of files before any of them expire. With the defaults the event
	// log cannot exceed roughly 256 MiB.
	DefaultMaxFiles = 32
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
	// ("/admin/api/keys/{id}"), which keeps the record readable; Path carries
	// the concrete target so an operator can tell which key was touched.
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

func (o Options) retention() time.Duration {
	if o.Retention == 0 {
		return DefaultRetention
	}
	return o.Retention
}

func (o Options) maxBytes() int64 {
	if o.MaxBytes == 0 {
		return DefaultMaxBytes
	}
	return o.MaxBytes
}

func (o Options) maxFiles() int {
	if o.MaxFiles == 0 {
		return DefaultMaxFiles
	}
	return o.MaxFiles
}

func (o Options) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

// Log appends to and reads the event stream. It is safe for concurrent use.
type Log struct {
	mu   sync.Mutex
	opt  Options
	path string
	f    *os.File
	size int64
}

// rotatedPattern matches rotated file names. Fixed-width UTC timestamps sort
// lexicographically, so ordering rotated files needs no stat call and cannot
// disagree with itself.
var rotatedPattern = regexp.MustCompile(`^events-(\d{8}T\d{6}\.\d{9}Z)\.jsonl$`)

// Open prepares the log, creating events.jsonl if needed and expiring anything
// past its retention.
//
// A missing log is not an error: the first run has no audit history yet, which
// is a normal state, not a failure.
func Open(opt Options) (*Log, error) {
	if opt.Dir == "" {
		return nil, errors.New("eventlog: Options.Dir is required")
	}
	l := &Log{opt: opt, path: filepath.Join(opt.Dir, FileName)}
	if err := os.MkdirAll(opt.Dir, 0o750); err != nil {
		return nil, fmt.Errorf("eventlog: create state dir: %w", err)
	}
	// Expire before opening, so a restart is also a cleanup point. This is the
	// only cleanup trigger besides rotation, and it is sufficient: when no
	// rotation happens there is only the active file, and nothing to expire.
	if err := l.expire(); err != nil {
		return nil, err
	}
	if err := l.openActive(); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *Log) openActive() error {
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("eventlog: open %s: %w", l.path, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("eventlog: stat %s: %w", l.path, err)
	}
	l.f = f
	l.size = info.Size()
	return nil
}

// Append writes one event durably, rotating first if the line would push the
// file past its size limit.
func (l *Log) Append(e Event) error {
	if e.At.IsZero() {
		e.At = l.opt.now()
	}
	if e.Result == "" {
		// A safety net for direct callers that did not set it. The admin guard
		// always sets it via ResultFor.
		e.Result = ResultFor(e.Status)
	}
	line, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("eventlog: encode event: %w", err)
	}
	line = append(line, '\n')

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return errors.New("eventlog: log is closed")
	}
	// Rotate before writing, never after: a record must never be split across
	// two files by a size check that ran after the write.
	if l.size > 0 && l.size+int64(len(line)) > l.opt.maxBytes() {
		if err := l.rotateLocked(); err != nil {
			return err
		}
	}
	n, err := l.f.Write(line)
	if err != nil {
		// The size accounting only advances for bytes that landed, so a partial
		// write does not push the next append into a premature rotation.
		l.size += int64(n)
		return fmt.Errorf("eventlog: append: %w", err)
	}
	l.size += int64(n)
	if err := l.f.Sync(); err != nil {
		return fmt.Errorf("eventlog: sync: %w", err)
	}
	return nil
}

// Close releases the file. Appends after Close fail rather than reopening, so
// a shutdown race cannot interleave writes into a log nobody will flush.
func (l *Log) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}

// rotateLocked renames the active file aside and starts a fresh one. The caller
// holds the lock.
func (l *Log) rotateLocked() error {
	if err := l.f.Close(); err != nil {
		return fmt.Errorf("eventlog: close before rotation: %w", err)
	}
	l.f = nil

	stamp := l.opt.now().UTC().Format("20060102T150405.000000000Z")
	target := filepath.Join(l.opt.Dir, fmt.Sprintf("events-%s.jsonl", stamp))
	// A collision would mean two rotations inside one clock tick, which a
	// fixed-width name cannot distinguish. Rather than overwrite an existing
	// file — losing audit records — suffix and retry.
	for i := 1; ; i++ {
		if _, err := os.Stat(target); errors.Is(err, os.ErrNotExist) {
			break
		}
		if i > 1000 {
			return fmt.Errorf("eventlog: cannot find a free rotation name near %s", target)
		}
		target = filepath.Join(l.opt.Dir, fmt.Sprintf("events-%s-%d.jsonl", stamp, i))
	}
	if err := os.Rename(l.path, target); err != nil {
		// Put the log back in service before reporting: refusing to append
		// because a rename failed would turn a disk annoyance into a gateway
		// that cannot record anything at all.
		if reopenErr := l.openActive(); reopenErr != nil {
			return errors.Join(fmt.Errorf("eventlog: rotate: %w", err), reopenErr)
		}
		return fmt.Errorf("eventlog: rotate: %w", err)
	}
	if err := l.openActive(); err != nil {
		return err
	}
	// Expire after rotating: rotation is the moment new files appear, so this is
	// where the age limit does its work.
	return l.expireLocked()
}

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
	// Limit caps the returned events, newest first. Zero means DefaultQueryLimit.
	Limit int
}

// DefaultQueryLimit caps a query that did not ask for a limit, so a console
// cannot ask for the whole retention window by accident.
const DefaultQueryLimit = 200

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
//
// Files are read oldest to newest and only the newest Limit matches are kept, so
// memory stays bounded by Limit rather than by the size of the retention window.
// A file whose newest record predates From is skipped without being read, which
// is what keeps an old query cheap.
func (l *Log) Query(f Filter) (QueryResult, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = DefaultQueryLimit
	}
	l.mu.Lock()
	// Collect under the lock so a concurrent rotation cannot rename a file out
	// from between listing and opening it. Reading is not the hot path — writes
	// are — and correctness beats a lock-free read here.
	defer l.mu.Unlock()

	files, err := l.filesLocked()
	if err != nil {
		return QueryResult{}, err
	}
	out := QueryResult{Events: make([]Event, 0, min(limit, 64))}
	// A ring buffer: appending the newest Limit events in arrival order (oldest
	// first) and reversing at the end gives newest-first without holding the
	// whole window in memory.
	window := make([]Event, 0, limit)

	for _, path := range files {
		if !f.From.IsZero() && newestPossible(path, f.From) {
			continue
		}
		events, skipped, err := readFile(path, f)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				// Pruned between listing and reading, or a rotation renamed it.
				// Neither is worth failing an operator's query over.
				continue
			}
			return QueryResult{}, err
		}
		out.FilesRead++
		out.Skipped += skipped
		for _, e := range events {
			if len(window) == limit {
				copy(window, window[1:])
				window = window[:limit-1]
			}
			window = append(window, e)
		}
	}
	for i, j := 0, len(window)-1; i < j; i, j = i+1, j-1 {
		window[i], window[j] = window[j], window[i]
	}
	out.Events = window
	return out, nil
}

// filesLocked lists the log files oldest first: rotated files in timestamp
// order, then the active file. The caller holds the lock.
func (l *Log) filesLocked() ([]string, error) {
	entries, err := os.ReadDir(l.opt.Dir)
	if err != nil {
		return nil, fmt.Errorf("eventlog: read state dir: %w", err)
	}
	var rotated []string
	for _, e := range entries {
		name := e.Name()
		if name == FileName || e.IsDir() || !rotatedPattern.MatchString(name) {
			continue
		}
		rotated = append(rotated, name)
	}
	sort.Strings(rotated)
	out := make([]string, 0, len(rotated)+1)
	for _, name := range rotated {
		out = append(out, filepath.Join(l.opt.Dir, name))
	}
	if _, err := os.Stat(l.path); err == nil {
		out = append(out, l.path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("eventlog: stat %s: %w", l.path, err)
	}
	return out, nil
}

// newestPossible reports whether every record in the file predates from, which
// for a rotated file is implied by its name. The active file has no name stamp,
// so it is always read.
func newestPossible(path string, from time.Time) bool {
	m := rotatedPattern.FindStringSubmatch(filepath.Base(path))
	if m == nil {
		return false
	}
	stamp, err := time.Parse("20060102T150405.000000000Z", m[1])
	if err != nil {
		return false
	}
	return stamp.Before(from)
}

func readFile(path string, f Filter) ([]Event, int, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer file.Close()

	var (
		events  []Event
		skipped int
	)
	scanner := bufio.NewScanner(file)
	// A single line is a small JSON object; the generous cap only exists so a
	// corrupt file cannot make the scanner allocate without bound.
	scanner.Buffer(make([]byte, 0, 4096), 1<<20)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		var e Event
		if err := json.Unmarshal(line, &e); err != nil {
			// A torn line from a crash, or a byte-level corruption. Skipping is
			// the right call for a log: refusing to read the other 10,000 records
			// because one is damaged would make the audit trail useless exactly
			// when it is needed.
			skipped++
			continue
		}
		if !f.From.IsZero() && e.At.Before(f.From) {
			continue
		}
		if !f.To.IsZero() && !e.At.Before(f.To) {
			continue
		}
		if f.Actor != "" && e.Actor != f.Actor {
			continue
		}
		if f.Contains != "" && !strings.Contains(e.Route, f.Contains) {
			continue
		}
		events = append(events, e)
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, io.EOF) {
		return nil, skipped, fmt.Errorf("eventlog: read %s: %w", path, err)
	}
	return events, skipped, nil
}

// expire removes rotated files past their age or beyond the count cap.
func (l *Log) expire() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.expireLocked()
}

func (l *Log) expireLocked() error {
	entries, err := os.ReadDir(l.opt.Dir)
	if err != nil {
		return fmt.Errorf("eventlog: read state dir: %w", err)
	}
	var rotated []string
	for _, e := range entries {
		if e.IsDir() || !rotatedPattern.MatchString(e.Name()) {
			continue
		}
		rotated = append(rotated, e.Name())
	}
	if len(rotated) == 0 {
		return nil
	}
	sort.Strings(rotated)

	keep := l.opt.maxFiles()
	retention := l.opt.retention()
	now := l.opt.now()

	// Newest first, so the count cap drops the oldest and the age check skips
	// the rest without needing each file's mtime.
	for i := len(rotated) - 1; i >= 0; i-- {
		name := rotated[i]
		overCount := len(rotated)-1-i >= keep
		stamp, err := parseStamp(name)
		if err != nil {
			// An unparsable name is not ours to delete. Guessing here would risk
			// removing a file an operator put in the state directory.
			continue
		}
		expired := retention > 0 && now.Sub(stamp) > retention
		if overCount || expired {
			if err := os.Remove(filepath.Join(l.opt.Dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("eventlog: expire %s: %w", name, err)
			}
		}
	}
	return nil
}

func parseStamp(name string) (time.Time, error) {
	m := rotatedPattern.FindStringSubmatch(name)
	if m == nil {
		return time.Time{}, errors.New("eventlog: not a rotated file name")
	}
	return time.Parse("20060102T150405.000000000Z", m[1])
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
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return ResultDenied
	default:
		return ResultError
	}
}
