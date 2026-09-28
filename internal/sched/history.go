package sched

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"time"

	"llm-api-gateway/internal/journal"
)

// HistoryFileName is the job run history log inside the state directory.
const HistoryFileName = "tasks.jsonl"

// History defaults. Seven days matches the request trace (D11): the question the
// job history answers is "did anything fail while I was away", and a week is
// enough to cover a weekend plus a holiday Monday, while a month of hourly probe
// records would be kept for no reader.
const (
	// DefaultHistoryRetention is how long run history is kept.
	DefaultHistoryRetention = 7 * 24 * time.Hour
	// DefaultHistoryMaxBytes is the size at which the history rotates.
	DefaultHistoryMaxBytes = 8 << 20
	// DefaultHistoryMaxFiles bounds rotated history files by count.
	DefaultHistoryMaxFiles = 32
	// DefaultHistoryQueryLimit caps a query that did not ask for a limit.
	DefaultHistoryQueryLimit = 200
)

// HistoryStore persists job runs so they survive a restart (FR-7.6, FR-13.5).
//
// It is the third user of internal/journal, alongside the audit stream and the
// request trace, and the file mechanics are the ones already proven by those two.
//
// Durability is at the audit grade — every record fsynced before Record returns —
// because job runs are low frequency (the frequency rule is in persistable) and
// because the record that matters is a failure: "the nightly probe failed at 03:00
// while nobody was watching" is exactly the fact that must not be lost.
type HistoryStore struct {
	j *journal.Journal
}

// HistoryOptions configures a HistoryStore. Dir is required.
type HistoryOptions struct {
	// Dir is the state directory holding tasks.jsonl.
	Dir string
	// Retention is how long rotated files are kept. Zero means
	// DefaultHistoryRetention; negative disables expiry.
	Retention time.Duration
	// MaxBytes is the rotation threshold. Zero means DefaultHistoryMaxBytes.
	MaxBytes int64
	// MaxFiles caps rotated files. Zero means DefaultHistoryMaxFiles.
	MaxFiles int
	// Now is the clock, injectable for tests.
	Now func() time.Time
}

// OpenHistory opens or creates the run history, expiring anything past its
// retention. A missing log is not an error.
func OpenHistory(opt HistoryOptions) (*HistoryStore, error) {
	if opt.Dir == "" {
		return nil, fmt.Errorf("sched: HistoryOptions.Dir is required")
	}
	j, err := journal.Open(journal.Options{
		Dir:       opt.Dir,
		Base:      HistoryFileName,
		Retention: opt.Retention,
		MaxBytes:  opt.MaxBytes,
		MaxFiles:  opt.MaxFiles,
		// Every run record is durable before Record returns. Unlike the request
		// trace, nothing here is on the hot path, so there is no reason to trade
		// durability away.
		SyncEach: true,
		Now:      opt.Now,
	})
	if err != nil {
		return nil, err
	}
	return &HistoryStore{j: j}, nil
}

// Record appends one run.
func (h *HistoryStore) Record(r Run) error {
	if r.Job == "" {
		return nil
	}
	if r.EndedAt.IsZero() {
		r.EndedAt = time.Now()
	}
	return h.j.Append(r)
}

// Flush exists so callers can flush every history store unconditionally.
//
// It does nothing here: this store fsyncs each record as it is written, so there
// is never anything buffered to push out. The method is kept for that symmetry,
// not because there is work behind it.
func (h *HistoryStore) Flush() error { return h.j.Flush() }

// Close flushes and releases the log.
func (h *HistoryStore) Close() error { return h.j.Close() }

// Prune expires rotated files now.
func (h *HistoryStore) Prune() error { return h.j.Prune() }

// HistoryPath returns the run history's path inside dir.
func HistoryPath(dir string) string { return filepath.Join(dir, HistoryFileName) }

// HistoryFilter selects runs.
type HistoryFilter struct {
	// From and To bound StartedAt, inclusive at From and exclusive at To.
	From, To time.Time
	// Job matches a job name exactly.
	Job string
	// FailedOnly keeps only runs that reported an error. This is the query an
	// operator actually runs after a holiday.
	FailedOnly bool
	// Limit caps the result, newest first. Zero means DefaultHistoryQueryLimit.
	Limit int
}

// HistoryResult is the answer to a history query.
type HistoryResult struct {
	// Runs are newest first.
	Runs []Run
	// FilesRead is how many history files were read.
	FilesRead int
	// Skipped counts undecodable lines, so a torn record from a crash becomes
	// visible instead of silently shortening the history.
	Skipped int
}

// Query returns matching runs, newest first.
func (h *HistoryStore) Query(f HistoryFilter) (HistoryResult, error) {
	raw, err := h.j.Query(journal.Filter{
		From:  f.From,
		To:    f.To,
		Limit: f.Limit,
		Match: historyMatch(f),
	})
	if err != nil {
		return HistoryResult{}, err
	}
	out := HistoryResult{FilesRead: raw.FilesRead, Skipped: raw.Skipped}
	out.Runs = make([]Run, 0, len(raw.Records))
	for _, rec := range raw.Records {
		var r Run
		if err := json.Unmarshal(rec, &r); err != nil {
			out.Skipped++
			continue
		}
		out.Runs = append(out.Runs, r)
	}
	return out, nil
}

// historyMatch returns the record-level predicate. The time bound is applied here
// because the journal does not know where a run's timestamp lives.
func historyMatch(f HistoryFilter) func(json.RawMessage) bool {
	if f.From.IsZero() && f.To.IsZero() && f.Job == "" && !f.FailedOnly {
		return nil
	}
	return func(rec json.RawMessage) bool {
		var r Run
		if err := json.Unmarshal(rec, &r); err != nil {
			return false
		}
		if !f.From.IsZero() && r.StartedAt.Before(f.From) {
			return false
		}
		if !f.To.IsZero() && !r.StartedAt.Before(f.To) {
			return false
		}
		if f.Job != "" && r.Job != f.Job {
			return false
		}
		if f.FailedOnly && r.Err == "" {
			return false
		}
		return true
	}
}

// Restore returns the newest n persisted runs, so a restarting gateway can
// repopulate its in-memory history.
//
// Without this, a deploy erases the evidence of whatever the jobs did in the
// minutes before it — which is the window an operator is most likely to be
// looking at.
func (h *HistoryStore) Restore(n int) ([]Run, error) {
	if n <= 0 {
		return nil, nil
	}
	res, err := h.Query(HistoryFilter{Limit: n})
	if err != nil {
		return nil, err
	}
	return res.Runs, nil
}

// persistable decides whether a run is worth writing to disk.
//
// This is the decision that makes T17 affordable, and it is per-kind rather than
// a global cap. The key-reload job runs **once a second**: persisting every run
// would write 86,400 records a day, and the old 100-entry in-memory cap meant the
// history was ~100 seconds of key reloads — the probe's own history was evicted
// within two minutes, so the history could not answer the one question it exists
// for ("did the nightly probe fail?").
//
// So:
//
//   - A failure is always persisted, whatever the job. Failures are rare, and they
//     are the entire point of keeping a history across restarts.
//   - A successful Quiet job is not persisted. Quiet means the job already decided
//     its success is not worth a log line; writing it to a file an operator reads
//     would make that decision a lie.
//   - A successful non-Quiet job is persisted. Something logs it, so an operator
//     has a reason to want the record, and these are hourly-ish, not per-second.
func persistable(j Job, r Run) bool {
	return r.Err != "" || !j.Quiet
}
