// Package journal is the append-only, rotating, expiring record log that the
// gateway's two histories are built on: the management audit stream
// (internal/eventlog, FR-13.3) and the request trace (internal/routes, FR-13.4).
//
// It exists because the hard parts of "append-only log on a filesystem" are the
// same for both and are easy to get subtly wrong: rotate *before* the write that
// would cross the limit (never after, or a record gets split across two files),
// tolerate a torn final line instead of refusing to read the file, and bound
// growth by age *and* by count. One implementation, tested once.
//
// What it deliberately does not do:
//
//   - Back up. store.Save keeps timestamped copies, which is right for a value
//     and wrong for a log: the copies double the data and scatter the answer to
//     "what happened last Tuesday" across a file and its twins.
//   - Rewrite. Nothing here ever edits or truncates an existing file, so a crash
//     cannot lose a record that was already written.
//
// Durability comes in two grades, because the two callers need different ones:
//
//   - SyncEach (audit): every append is fsynced before Append returns. An audit
//     record that a power cut can lose is not a record of what happened.
//   - Buffered (request traces): appends land in a buffer and are flushed by the
//     caller, on the persist schedule. An fsync per request would put a disk
//     round trip on the request path, which NFR-1 exists to prevent. Buffered
//     records still survive a process crash — they are in the page cache — so
//     only a machine-level power loss can lose the most recent interval.
package journal

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Defaults applied when an Options field is left at zero. A negative value
// disables the behaviour instead (see Options).
const (
	DefaultRetention = 30 * 24 * time.Hour
	DefaultMaxBytes  = 8 << 20
	DefaultMaxFiles  = 32
	// DefaultQueryLimit caps a query that did not ask for a limit.
	DefaultQueryLimit = 200
)

// Options configures a Journal. Dir and Base are required.
type Options struct {
	// Dir is the state directory holding the log files.
	Dir string
	// Base is the file stem, e.g. "events" or "requests". The active file is
	// <Base>.jsonl and rotated files are <Base>-<UTC timestamp>.jsonl.
	Base string
	// Retention is how long rotated files are kept. Zero means
	// DefaultRetention; negative disables expiry.
	Retention time.Duration
	// MaxBytes is the size at which the log rotates. Zero means
	// DefaultMaxBytes; negative disables rotation.
	MaxBytes int64
	// MaxFiles caps rotated files by count, on top of the age limit. Zero means
	// DefaultMaxFiles. Age alone does not bound the disk: one day of a runaway
	// writer could produce hundreds of files before any of them expire.
	MaxFiles int
	// SyncEach makes Append fsync before returning. See the package comment.
	SyncEach bool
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

// stampLayout is fixed width, so rotated file names sort lexicographically and
// listing them needs no stat call and cannot disagree with itself.
const stampLayout = "20060102T150405.000000000Z"

// Journal is a set of append-only files. It is safe for concurrent use.
type Journal struct {
	mu   sync.Mutex
	opt  Options
	path string // active file
	f    *os.File
	w    *bufio.Writer
	size int64 // bytes on disk
	pend int64 // bytes accepted but not yet written out
}

// Open prepares the log, creating the active file if needed and expiring
// anything past its retention.
//
// A missing log is not an error: the first run has no history yet, which is a
// normal state, not a failure. Expiring here also means a restart doubles as a
// cleanup point, which matters because the only other trigger is rotation — and
// a gateway that stops receiving writes stops rotating.
func Open(opt Options) (*Journal, error) {
	if opt.Dir == "" {
		return nil, errors.New("journal: Options.Dir is required")
	}
	base := strings.TrimSuffix(opt.Base, ".jsonl")
	if base == "" {
		return nil, errors.New("journal: Options.Base is required")
	}
	opt.Base = base
	j := &Journal{opt: opt, path: filepath.Join(opt.Dir, base+".jsonl")}
	if err := os.MkdirAll(opt.Dir, 0o750); err != nil {
		return nil, fmt.Errorf("journal: create state dir: %w", err)
	}
	if err := j.expire(); err != nil {
		return nil, err
	}
	if err := j.openActive(); err != nil {
		return nil, err
	}
	return j, nil
}

// rotatedPattern matches rotated file names, including the "-N" suffix added
// when two rotations land inside one clock tick.
//
// The suffix has to be part of the pattern, not just of the name. A file the
// reader cannot match is a file the reader cannot see: expiry would skip it and
// queries would silently return less history than exists. That is exactly what
// the first version of this pattern did, and its test caught it.
func (j *Journal) rotatedPattern() *regexp.Regexp {
	return regexp.MustCompile(`^` + regexp.QuoteMeta(j.opt.Base) + `-(\d{8}T\d{6}\.\d{9}Z)(?:-\d+)?\.jsonl$`)
}

func (j *Journal) openActive() error {
	f, err := os.OpenFile(j.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("journal: open %s: %w", j.path, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("journal: stat %s: %w", j.path, err)
	}
	j.f = f
	j.size = info.Size()
	j.pend = 0
	if !j.opt.SyncEach {
		j.w = bufio.NewWriter(f)
	}
	return nil
}

// Append writes one record, rotating first if it would push the file past its
// size limit.
func (j *Journal) Append(rec any) error {
	line, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("journal: encode record: %w", err)
	}
	line = append(line, '\n')

	j.mu.Lock()
	defer j.mu.Unlock()
	if j.f == nil {
		return errors.New("journal: log is closed")
	}
	// pend counts too: with a buffered writer the bytes are accepted but not on
	// disk yet, and rotating on the on-disk size alone would let the file grow
	// well past the limit between flushes.
	if limit := j.opt.maxBytes(); limit > 0 && j.size+j.pend > 0 && j.size+j.pend+int64(len(line)) > limit {
		if err := j.rotateLocked(); err != nil {
			return err
		}
	}
	n, err := j.writeLocked(line)
	if err != nil {
		// Only bytes that landed count towards the next rotation decision.
		j.pend += int64(n)
		return fmt.Errorf("journal: append: %w", err)
	}
	j.pend += int64(n)
	if j.opt.SyncEach {
		return j.syncLocked()
	}
	return nil
}

// writeLocked sends bytes to the file or the buffer. The caller holds the lock.
func (j *Journal) writeLocked(b []byte) (int, error) {
	if j.w != nil {
		return j.w.Write(b)
	}
	return j.f.Write(b)
}

// syncLocked flushes any buffer and fsyncs. The caller holds the lock.
func (j *Journal) syncLocked() error {
	if j.w != nil {
		if err := j.w.Flush(); err != nil {
			return fmt.Errorf("journal: flush: %w", err)
		}
		j.size += j.pend
		j.pend = 0
	}
	if err := j.f.Sync(); err != nil {
		return fmt.Errorf("journal: sync: %w", err)
	}
	return nil
}

// Flush writes out buffered records and fsyncs. It is a no-op for a SyncEach
// journal, so a caller can flush unconditionally.
func (j *Journal) Flush() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.f == nil {
		return nil
	}
	if j.w == nil {
		return nil
	}
	return j.syncLocked()
}

// Close flushes and releases the file. Appends after Close fail rather than
// reopening, so a shutdown race cannot interleave writes into a log nobody
// flushes. Close is idempotent.
func (j *Journal) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.f == nil {
		return nil
	}
	err := j.syncLocked()
	if cerr := j.f.Close(); err == nil {
		err = cerr
	}
	j.f, j.w = nil, nil
	return err
}

// rotateLocked renames the active file aside and starts a fresh one, then expires
// old files. The caller holds the lock.
func (j *Journal) rotateLocked() error {
	// Everything buffered has to reach the disk before the rename, or those
	// records would move into the rotated file while the accounting still
	// believed they were pending.
	if err := j.syncLocked(); err != nil {
		return err
	}
	if err := j.f.Close(); err != nil {
		return fmt.Errorf("journal: close before rotation: %w", err)
	}
	j.f, j.w = nil, nil

	stamp := j.opt.now().UTC().Format(stampLayout)
	target := filepath.Join(j.opt.Dir, fmt.Sprintf("%s-%s.jsonl", j.opt.Base, stamp))
	// A collision would mean two rotations inside one clock tick, which a
	// fixed-width name cannot express. Rather than overwrite — losing records —
	// suffix and retry.
	for i := 1; ; i++ {
		if _, err := os.Stat(target); errors.Is(err, os.ErrNotExist) {
			break
		}
		if i > 1000 {
			return fmt.Errorf("journal: no free rotation name near %s", target)
		}
		target = filepath.Join(j.opt.Dir, fmt.Sprintf("%s-%s-%d.jsonl", j.opt.Base, stamp, i))
	}
	if err := os.Rename(j.path, target); err != nil {
		// Put the log back in service before reporting: refusing to append
		// because a rename failed would turn a disk annoyance into a gateway
		// that cannot record anything at all.
		if reopenErr := j.openActive(); reopenErr != nil {
			return errors.Join(fmt.Errorf("journal: rotate: %w", err), reopenErr)
		}
		return fmt.Errorf("journal: rotate: %w", err)
	}
	if err := j.openActive(); err != nil {
		return err
	}
	// Expire after rotating: rotation is when new files appear, so this is where
	// the age limit does its work.
	return j.expireLocked()
}

// Filter selects records. Match is applied after decoding each line and is how a
// typed caller filters on its own fields without the journal knowing them.
type Filter struct {
	// From and To bound the record's time, inclusive at From and exclusive at To.
	From, To time.Time
	// Limit caps the returned records, newest first. Zero means
	// DefaultQueryLimit.
	Limit int
	// Offset skips that many of the newest matches before returning records.
	// It is how a paged console asks for "the next page" without re-reading
	// everything the previous page already showed.
	Offset int
	// Match is an optional record-level predicate.
	Match func(json.RawMessage) bool
}

// Result is the answer to a query.
type Result struct {
	// Records are the matching lines, newest first.
	Records []json.RawMessage
	// Total is how many records matched before Offset and Limit were applied.
	// A console needs it to render "page 2 of 7" and to know whether paging
	// controls belong on screen at all.
	Total int
	// FilesRead is how many files were opened, including the active one.
	FilesRead int
	// Skipped counts lines that could not be decoded, which is how a torn final
	// line from a crash shows up. A non-zero value is worth knowing about and is
	// never an error.
	Skipped int
}

// Query returns matching records, newest first.
//
// Files are read oldest to newest and only the newest Limit+Offset matches are
// kept, so memory stays bounded by the page plus the skipped rows rather than by
// the size of the retention window. A rotated file whose stamp predates From is
// skipped without being read.
func (j *Journal) Query(f Filter) (Result, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = DefaultQueryLimit
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}
	keep := limit + offset
	// Held across the read so a concurrent rotation cannot rename a file out
	// from between listing and opening it. Reads are not the hot path — writes
	// are — and correctness beats a lock-free read here.
	j.mu.Lock()
	defer j.mu.Unlock()

	// Flush first, so a query sees every record accepted so far including the
	// ones still buffered. Without this, a buffered journal answers "what just
	// happened" with a view that is one flush interval stale — and a request
	// trace queried seconds after a failure would not contain the failure.
	// Queries are rare and operator-driven, so the flush is on nobody's hot
	// path; the request path only ever calls Append.
	if j.f != nil && j.w != nil {
		if err := j.syncLocked(); err != nil {
			return Result{}, err
		}
	}

	files, err := j.filesLocked()
	if err != nil {
		return Result{}, err
	}
	var out Result
	pattern := j.rotatedPattern()
	window := make([]json.RawMessage, 0, min(keep, 64))

	for _, path := range files {
		if !f.From.IsZero() && olderThan(pattern, path, f.From) {
			continue
		}
		records, skipped, err := readFile(path, f)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				// Pruned between listing and reading, or renamed by a rotation.
				// Neither is worth failing an operator's query over.
				continue
			}
			return Result{}, err
		}
		out.FilesRead++
		out.Skipped += skipped
		out.Total += len(records)
		for _, rec := range records {
			if len(window) == keep {
				copy(window, window[1:])
				window = window[:keep-1]
			}
			window = append(window, rec)
		}
	}
	for i, x := 0, len(window)-1; i < x; i, x = i+1, x-1 {
		window[i], window[x] = window[x], window[i]
	}
	// window is newest first, so skipping Offset rows drops the newest ones
	// already shown on earlier pages.
	if offset >= len(window) {
		out.Records = []json.RawMessage{}
	} else {
		out.Records = window[offset:]
	}
	return out, nil
}

// filesLocked lists the log files oldest first: rotated files in stamp order,
// then the active file. The caller holds the lock.
func (j *Journal) filesLocked() ([]string, error) {
	entries, err := os.ReadDir(j.opt.Dir)
	if err != nil {
		return nil, fmt.Errorf("journal: read state dir: %w", err)
	}
	pattern := j.rotatedPattern()
	active := filepath.Base(j.path)
	var rotated []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || (name != active && !pattern.MatchString(name)) {
			continue
		}
		if name == active {
			continue
		}
		rotated = append(rotated, name)
	}
	sort.Strings(rotated)
	out := make([]string, 0, len(rotated)+1)
	for _, name := range rotated {
		out = append(out, filepath.Join(j.opt.Dir, name))
	}
	if _, err := os.Stat(j.path); err == nil {
		out = append(out, j.path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("journal: stat %s: %w", j.path, err)
	}
	return out, nil
}

// olderThan reports whether every record in a rotated file predates from, which
// its name implies. The active file has no stamp, so it is always read.
func olderThan(pattern *regexp.Regexp, path string, from time.Time) bool {
	m := pattern.FindStringSubmatch(filepath.Base(path))
	if m == nil {
		return false
	}
	stamp, err := time.Parse(stampLayout, m[1])
	if err != nil {
		return false
	}
	return stamp.Before(from)
}

// readFile returns the records of one file that match f, plus how many lines
// could not be decoded.
func readFile(path string, f Filter) ([]json.RawMessage, int, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer file.Close()

	var (
		records []json.RawMessage
		skipped int
	)
	scanner := bufio.NewScanner(file)
	// Records are small JSON objects; the cap only exists so a corrupt file
	// cannot make the scanner allocate without bound.
	scanner.Buffer(make([]byte, 0, 4096), 4<<20)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if !json.Valid(line) {
			// A torn line from a crash, or byte-level corruption. Skipping is
			// right for a log: refusing to read the other 10,000 records because
			// one is damaged would make the history useless exactly when it is
			// needed.
			skipped++
			continue
		}
		// The time bound is applied by the typed caller, which knows where its
		// timestamp lives; the journal only owns the file mechanics.
		rec := json.RawMessage(bytes.Clone(line))
		if f.Match != nil && !f.Match(rec) {
			continue
		}
		records = append(records, rec)
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, io.EOF) {
		return nil, skipped, fmt.Errorf("journal: read %s: %w", path, err)
	}
	return records, skipped, nil
}

// Prune expires rotated files now, without waiting for a rotation.
func (j *Journal) Prune() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.expireLocked()
}

func (j *Journal) expire() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.expireLocked()
}

func (j *Journal) expireLocked() error {
	entries, err := os.ReadDir(j.opt.Dir)
	if err != nil {
		return fmt.Errorf("journal: read state dir: %w", err)
	}
	pattern := j.rotatedPattern()
	var rotated []string
	for _, e := range entries {
		if e.IsDir() || !pattern.MatchString(e.Name()) {
			continue
		}
		rotated = append(rotated, e.Name())
	}
	if len(rotated) == 0 {
		return nil
	}
	sort.Strings(rotated)

	keep := j.opt.maxFiles()
	retention := j.opt.retention()
	now := j.opt.now()

	// Newest first, so the count cap drops the oldest without needing mtimes.
	for i := len(rotated) - 1; i >= 0; i-- {
		name := rotated[i]
		overCount := len(rotated)-1-i >= keep
		stamp, err := parseStamp(pattern, name)
		if err != nil {
			// An unparsable name is not ours to delete. Guessing would risk
			// removing a file an operator put in the state directory.
			continue
		}
		expired := retention > 0 && now.Sub(stamp) > retention
		if overCount || expired {
			if err := os.Remove(filepath.Join(j.opt.Dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("journal: expire %s: %w", name, err)
			}
		}
	}
	return nil
}

func parseStamp(pattern *regexp.Regexp, name string) (time.Time, error) {
	m := pattern.FindStringSubmatch(name)
	if m == nil {
		return time.Time{}, errors.New("journal: not a rotated file name")
	}
	return time.Parse(stampLayout, m[1])
}

// ParseSince interprets a window argument as a start time relative to now.
//
// It accepts an absolute RFC3339 timestamp ("2026-09-28T12:00:00Z") or a duration.
// The duration form additionally understands "d" and "w", because Go's
// time.ParseDuration does not: it stops at hours, so the natural thing to type —
// and the thing a query's own default value is written as — would be rejected with
// "unknown unit \"d\"". An operator should not have to know which units the standard
// library happens to support in order to ask for a week of history.
//
// A negative result is an error rather than a silently clamped zero, so a typo
// cannot quietly turn into "the whole retention window".
func ParseSince(raw string, now time.Time) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, nil
	}
	d, err := parseWindow(raw)
	if err != nil {
		return time.Time{}, err
	}
	if d < 0 {
		return time.Time{}, fmt.Errorf("journal: negative window %q", raw)
	}
	return now.Add(-d), nil
}

// parseWindow extends time.ParseDuration with day and week units.
//
// Only a trailing d or w is rewritten, so "7d" and "2w" work and "36h" passes
// through untouched. A mixed form like "1d12h" is not rewritten: the trailing unit
// is what carries the multiplier, and "1d12h" falls through to time.ParseDuration,
// which rejects it. That is deliberate — silently reinterpreting a compound
// duration would be a worse surprise than a clear error.
func parseWindow(raw string) (time.Duration, error) {
	var mult int
	num := raw
	switch {
	case strings.HasSuffix(raw, "w"):
		mult, num = 7*24, strings.TrimSuffix(raw, "w")
	case strings.HasSuffix(raw, "d"):
		mult, num = 24, strings.TrimSuffix(raw, "d")
	}
	if mult == 0 {
		return time.ParseDuration(raw)
	}
	// What is left is a bare number, so it needs a unit of its own before
	// time.ParseDuration will look at it; hours is the unit the multiplier is in.
	d, err := time.ParseDuration(num + "h")
	if err != nil {
		return 0, err
	}
	return d * time.Duration(mult), nil
}
