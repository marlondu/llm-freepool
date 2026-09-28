package sched

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"llm-api-gateway/internal/journal"
)

// clock is a manually advanced clock, so rotation and expiry are tested without
// sleeping.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock {
	return &clock{t: time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)}
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func openHistory(t *testing.T, opt HistoryOptions) (*HistoryStore, *clock) {
	t.Helper()
	if opt.Dir == "" {
		opt.Dir = t.TempDir()
	}
	clk := newClock()
	if opt.Now == nil {
		opt.Now = clk.Now
	}
	h, err := OpenHistory(opt)
	if err != nil {
		t.Fatalf("OpenHistory: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h, clk
}

func run(job string, at time.Time, errMsg string) Run {
	return Run{
		Job: job, StartedAt: at, EndedAt: at.Add(12 * time.Millisecond),
		Duration: 12 * time.Millisecond, Err: errMsg,
	}
}

func jobNames(runs []Run) []string {
	out := make([]string, len(runs))
	for i, r := range runs {
		out[i] = r.Job
	}
	return out
}

func joinJobs(runs []Run) string { return strings.Join(jobNames(runs), ",") }

// TestHistorySurvivesRestart is the T17 acceptance criterion: the run history
// outlives the process. Written as close-then-reopen so the assertion is about
// the file, not about an in-memory object.
func TestHistorySurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	clk := newClock()
	h, _ := openHistory(t, HistoryOptions{Dir: dir, Now: clk.Now})
	for i := 0; i < 4; i++ {
		if err := h.Record(run("probe", clk.Now(), "")); err != nil {
			t.Fatalf("record: %v", err)
		}
		clk.advance(time.Minute)
	}
	if err := h.Record(run("discover", clk.Now(), "catalog unreachable")); err != nil {
		t.Fatalf("record: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reopened, _ := openHistory(t, HistoryOptions{Dir: dir, Now: clk.Now})
	res, err := reopened.Query(HistoryFilter{Limit: 50})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(res.Runs) != 5 {
		t.Fatalf("after restart got %d runs, want 5", len(res.Runs))
	}
	if res.Runs[0].Job != "discover" || res.Runs[0].Err != "catalog unreachable" {
		t.Errorf("newest run = %+v, want the failed discover", res.Runs[0])
	}
	// Fields must survive intact: a history that lost the duration or the error
	// text could not answer the question it exists for.
	if res.Runs[1].Duration != 12*time.Millisecond {
		t.Errorf("duration = %v, want 12ms", res.Runs[1].Duration)
	}
}

// TestPersistablePolicy is the decision that makes T17 affordable, and it is
// per-kind rather than a global cap.
//
// The key-reload job runs once a second. Persisting every run would write 86,400
// records a day, and the old 100-entry in-memory cap meant the history was ~100
// seconds of key reloads — the probe's history was gone within two minutes, so it
// could not answer "did the nightly probe fail?".
func TestPersistablePolicy(t *testing.T) {
	cases := []struct {
		name  string
		job   Job
		run   Run
		store bool
	}{
		{"quiet job succeeded: not worth a record", Job{Quiet: true}, Run{}, false},
		{"quiet job failed: the whole point", Job{Quiet: true}, Run{Err: "boom"}, true},
		{"normal job succeeded: it logged a line", Job{}, Run{}, true},
		{"normal job failed", Job{}, Run{Err: "boom"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := persistable(tc.job, tc.run); got != tc.store {
				t.Fatalf("persistable = %v, want %v", got, tc.store)
			}
		})
	}
}

// TestSchedulerPersistsOnlyWhatMatters drives the policy through the scheduler,
// which is the only place that knows a job's Quiet flag at run time.
func TestSchedulerPersistsOnlyWhatMatters(t *testing.T) {
	dir := t.TempDir()
	h, _ := openHistory(t, HistoryOptions{Dir: dir})
	s := New(nil, 100)
	s.AttachHistory(h)

	// A quiet housekeeping job, run many times as the real keys job is.
	if err := s.Add(Job{Name: "keys", Interval: time.Millisecond, Quiet: true,
		Run: func(context.Context) error { return nil }}); err != nil {
		t.Fatalf("add: %v", err)
	}
	for i := 0; i < 10; i++ {
		if _, err := s.Trigger("keys"); err != nil {
			t.Fatalf("trigger: %v", err)
		}
	}
	res, err := h.Query(HistoryFilter{Limit: 50})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(res.Runs) != 0 {
		t.Fatalf("persisted %d successful quiet runs, want 0", len(res.Runs))
	}
	// The in-memory history still has them: the live view is unchanged.
	if s.History()[0].Job != "keys" {
		t.Error("the in-memory history lost the quiet runs; the live view must not change")
	}

	// A failure is persisted even from a quiet job.
	boom := errors.New("keys file unreadable")
	if err := s.Add(Job{Name: "keys", Interval: time.Millisecond, Quiet: true,
		Run: func(context.Context) error { return boom }}); err != nil {
		t.Fatalf("replace job: %v", err)
	}
	if _, err := s.Trigger("keys"); err != nil {
		t.Fatalf("trigger: %v", err)
	}
	res, err = h.Query(HistoryFilter{Limit: 50})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(res.Runs) != 1 || !strings.Contains(res.Runs[0].Err, "unreadable") {
		t.Fatalf("quiet job failure was not persisted: %+v", res.Runs)
	}
	// And it is findable by the query an operator actually runs.
	failed, err := h.Query(HistoryFilter{FailedOnly: true, Limit: 10})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(failed.Runs) != 1 {
		t.Errorf("FailedOnly returned %d runs, want 1", len(failed.Runs))
	}
}

// TestSchedulerWithoutHistoryIsUnchanged: attaching the store is opt-in, so a
// caller that never attaches one keeps the previous in-memory behaviour exactly.
func TestSchedulerWithoutHistoryIsUnchanged(t *testing.T) {
	s := New(nil, 10)
	if s.HistoryStore() != nil {
		t.Error("HistoryStore() is non-nil without AttachHistory")
	}
	if err := s.Add(Job{Name: "probe", Interval: time.Millisecond,
		Run: func(context.Context) error { return nil }}); err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, err := s.Trigger("probe"); err != nil {
		t.Fatalf("trigger: %v", err)
	}
	if s.History()[0].Job != "probe" {
		t.Error("in-memory history changed")
	}
}

// TestWarmHistorySeedsFromDisk is what makes a restart a non-event: without it, a
// deploy erases the evidence of what the jobs were doing in the minutes before it.
func TestWarmHistorySeedsFromDisk(t *testing.T) {
	h, clk := openHistory(t, HistoryOptions{})
	for i := 0; i < 3; i++ {
		if err := h.Record(run("probe", clk.Now(), "")); err != nil {
			t.Fatalf("record: %v", err)
		}
		clk.advance(time.Minute)
	}
	restored, err := h.Restore(50)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}

	s := New(nil, 50)
	if n := s.WarmHistory(restored); n != 3 {
		t.Fatalf("WarmHistory added %d, want 3", n)
	}
	if len(s.History()) != 3 {
		t.Fatalf("history holds %d, want 3", len(s.History()))
	}
	// Newest first, which is the order History() has always returned.
	if got := s.History()[0].StartedAt; !got.Equal(restored[0].StartedAt) {
		t.Errorf("newest = %v, want %v", got, restored[0].StartedAt)
	}
}

// TestWarmHistoryKeepsLiveRuns covers a warm-up racing live jobs: a persisted run
// that is older than what the ring already holds must not be added, or the live
// record would be replaced by a stale one.
func TestWarmHistoryKeepsLiveRuns(t *testing.T) {
	s := New(nil, 50)
	live := run("probe", time.Now(), "")
	s.WarmHistory([]Run{live})

	older := run("discover", live.StartedAt.Add(-time.Hour), "")
	if n := s.WarmHistory([]Run{older}); n != 0 {
		t.Errorf("WarmHistory added %d, want 0 for a run older than the current history", n)
	}
	if len(s.History()) != 1 || s.History()[0].Job != "probe" {
		t.Errorf("history = %v, want only the live probe run", jobNames(s.History()))
	}
}

// TestWarmHistoryRespectsCap: the ring is bounded, and a warm-up must not grow it
// past its limit.
func TestWarmHistoryRespectsCap(t *testing.T) {
	s := New(nil, 5)
	base := time.Now()
	var runs []Run
	for i := 0; i < 20; i++ {
		r := run("probe", base.Add(time.Duration(i)*time.Minute), "")
		runs = append(runs, r)
	}
	if n := s.WarmHistory(runs); n != 5 {
		t.Errorf("added %d, want the cap of 5", n)
	}
	if len(s.History()) != 5 {
		t.Errorf("history holds %d, want 5", len(s.History()))
	}
}

// TestHistoryQueryFilters covers the retrieval: by job, by failure, and by time.
func TestHistoryQueryFilters(t *testing.T) {
	clk := newClock()
	h, _ := openHistory(t, HistoryOptions{Now: clk.Now})
	base := clk.Now()

	records := []Run{
		run("probe", base, ""),
		run("discover", base.Add(time.Minute), "catalog unreachable"),
		run("probe", base.Add(2*time.Minute), ""),
		run("persist", base.Add(3*time.Minute), "disk full"),
	}
	for _, r := range records {
		if err := h.Record(r); err != nil {
			t.Fatalf("record: %v", err)
		}
	}

	cases := []struct {
		name   string
		filter HistoryFilter
		want   string
	}{
		{"everything", HistoryFilter{}, "persist,probe,discover,probe"},
		{"by job", HistoryFilter{Job: "probe"}, "probe,probe"},
		{"failures only", HistoryFilter{FailedOnly: true}, "persist,discover"},
		{"job and failures", HistoryFilter{Job: "probe", FailedOnly: true}, ""},
		{"from", HistoryFilter{From: base.Add(2 * time.Minute)}, "persist,probe"},
		{"to is exclusive", HistoryFilter{To: base.Add(time.Minute)}, "probe"},
		{"window", HistoryFilter{From: base.Add(time.Minute), To: base.Add(2 * time.Minute)}, "discover"},
		{"limit", HistoryFilter{Limit: 2}, "persist,probe"},
		{"no match", HistoryFilter{Job: "nope"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := h.Query(tc.filter)
			if err != nil {
				t.Fatalf("query: %v", err)
			}
			if got := joinJobs(res.Runs); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// TestHistoryRetentionExpiresOldFiles is the FR-13.9 half.
func TestHistoryRetentionExpiresOldFiles(t *testing.T) {
	dir := t.TempDir()
	clk := newClock()
	h, _ := openHistory(t, HistoryOptions{
		Dir: dir, MaxBytes: 300, Retention: 24 * time.Hour, Now: clk.Now,
	})
	for i := 0; i < 30; i++ {
		if err := h.Record(run("probe", clk.Now(), "boom")); err != nil {
			t.Fatalf("record: %v", err)
		}
		clk.advance(time.Minute)
	}
	before := countRotated(t, dir)
	if before == 0 {
		t.Fatal("nothing rotated; the test did not exercise the path")
	}

	clk.advance(72 * time.Hour)
	if err := h.Record(run("probe", clk.Now(), "")); err != nil {
		t.Fatalf("record: %v", err)
	}
	if after := countRotated(t, dir); after >= before {
		t.Errorf("rotated files = %d, want fewer than the %d past retention", after, before)
	}
	// A failure recorded after the window is still readable, and still findable by
	// the query an operator runs.
	failed, err := h.Query(HistoryFilter{FailedOnly: true, Limit: 5})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(failed.Runs) == 0 {
		t.Error("the recent failure disappeared with the expired files")
	}
}

func countRotated(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	n := 0
	for _, e := range entries {
		if e.Name() != HistoryFileName {
			n++
		}
	}
	return n
}

// TestRecordIsDurableWithoutFlush: the history is at the audit grade, so a run
// that happened is on disk even if nothing ever calls Flush.
func TestRecordIsDurableWithoutFlush(t *testing.T) {
	dir := t.TempDir()
	h, _ := openHistory(t, HistoryOptions{Dir: dir})
	if err := h.Record(run("probe", time.Now(), "boom")); err != nil {
		t.Fatalf("record: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, HistoryFileName))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(string(data), "boom") {
		t.Errorf("record is not on disk after Record returned: %q", data)
	}
}

// TestRecordWithoutJobNameIsIgnored: a run with no job name cannot be filtered or
// attributed, so storing it would be a line nobody can use.
func TestRecordWithoutJobNameIsIgnored(t *testing.T) {
	h, _ := openHistory(t, HistoryOptions{})
	if err := h.Record(Run{StartedAt: time.Now()}); err != nil {
		t.Fatalf("record: %v", err)
	}
	res, err := h.Query(HistoryFilter{})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(res.Runs) != 0 {
		t.Errorf("stored %d runs without a job name, want 0", len(res.Runs))
	}
}

// TestOpenHistoryRequiresDir keeps a misconfigured store from writing into the
// process working directory.
func TestOpenHistoryRequiresDir(t *testing.T) {
	if _, err := OpenHistory(HistoryOptions{}); err == nil {
		t.Error("OpenHistory with no Dir succeeded")
	}
}

// TestFlushIsSafe keeps the seam uniform: a caller can flush every history store
// unconditionally, even though this one has nothing buffered.
func TestFlushIsSafe(t *testing.T) {
	h, _ := openHistory(t, HistoryOptions{})
	if err := h.Flush(); err != nil {
		t.Errorf("Flush returned %v, want nil", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := h.Flush(); err != nil {
		t.Errorf("Flush after Close returned %v, want nil", err)
	}
	if err := h.Close(); err != nil {
		t.Errorf("second Close returned %v, want nil", err)
	}
}

// TestConcurrentRecordAndQuery runs the writer and the reader together, which is
// what a console polling the history does while the jobs keep running.
func TestConcurrentRecordAndQuery(t *testing.T) {
	h, clk := openHistory(t, HistoryOptions{})
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if err := h.Record(run("probe", clk.Now(), "")); err != nil {
				t.Errorf("record: %v", err)
				return
			}
		}
	}()
	for i := 0; i < 50; i++ {
		if _, err := h.Query(HistoryFilter{Limit: 5}); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("query %d failed while recording: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()
}

// TestParseSinceWindows covers the window spellings the CLI and the API accept.
// Go's time.ParseDuration stops at hours, so "7d" and "2w" need handling or an
// operator asking for a week gets an error.
func TestParseSinceWindows(t *testing.T) {
	now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		raw  string
		want time.Duration
	}{
		{"24h", 24 * time.Hour},
		{"90m", 90 * time.Minute},
		{"30s", 30 * time.Second},
		{"7d", 7 * 24 * time.Hour},
		{"1d", 24 * time.Hour},
		{"2w", 14 * 24 * time.Hour},
		{"1.5d", 36 * time.Hour},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			got, err := journal.ParseSince(tc.raw, now)
			if err != nil {
				t.Fatalf("ParseSince(%q): %v", tc.raw, err)
			}
			if want := now.Add(-tc.want); !got.Equal(want) {
				t.Errorf("ParseSince(%q) = %v, want %v", tc.raw, got, want)
			}
		})
	}
}

// TestParseSinceRejectsNonsense: a typo must fail loudly rather than quietly
// becoming the whole retention window.
func TestParseSinceRejectsNonsense(t *testing.T) {
	now := time.Now()
	// An absolute timestamp passes through untouched.
	stamp := "2026-09-01T00:00:00Z"
	got, err := journal.ParseSince(stamp, now)
	if err != nil {
		t.Fatalf("ParseSince(%q): %v", stamp, err)
	}
	if want, _ := time.Parse(time.RFC3339, stamp); !got.Equal(want) {
		t.Errorf("absolute timestamp = %v, want %v", got, want)
	}
	for _, bad := range []string{"", "bogus", "-3d", "-1h", "1d12h", "7x"} {
		if _, err := journal.ParseSince(bad, now); err == nil {
			t.Errorf("ParseSince(%q) succeeded, want an error", bad)
		}
	}
}

// TestOnDiskShape pins the record format. These files are read by hand with grep
// and jq, so a field rename is a breaking change for whoever is doing the reading.
func TestOnDiskShape(t *testing.T) {
	r := Run{Job: "probe", StartedAt: time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC),
		EndedAt: time.Date(2026, 9, 28, 12, 0, 1, 0, time.UTC), Duration: time.Second,
		Err: "catalog unreachable", Summary: "free_models=21"}
	line, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"job":"probe","started_at":"2026-09-28T12:00:00Z","ended_at":"2026-09-28T12:00:01Z","duration":1000000000,"error":"catalog unreachable","summary":"free_models=21"}`
	if string(line) != want {
		t.Errorf("on-disk shape changed:\n got %s\nwant %s", line, want)
	}
}
