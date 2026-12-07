package journal

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// clock is a manually advanced clock, so rotation and expiry are tested without
// sleeping. Wall-clock tests of a 30-day retention window are the kind of test
// that passes by being skipped.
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

type rec struct {
	N   int    `json:"n"`
	Tag string `json:"tag,omitempty"`
}

func openTest(t *testing.T, opt Options) (*Journal, *clock) {
	t.Helper()
	if opt.Dir == "" {
		opt.Dir = t.TempDir()
	}
	if opt.Base == "" {
		opt.Base = "test"
	}
	clk := newClock()
	if opt.Now == nil {
		opt.Now = clk.Now
	}
	j, err := Open(opt)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })
	return j, clk
}

func rotated(t *testing.T, dir, base string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	var out []string
	for _, e := range entries {
		if e.Name() != base+".jsonl" {
			out = append(out, e.Name())
		}
	}
	return out
}

func numbers(t *testing.T, res Result) []int {
	t.Helper()
	var out []int
	for _, raw := range res.Records {
		var r rec
		if err := json.Unmarshal(raw, &r); err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
		out = append(out, r.N)
	}
	return out
}

// TestBufferedModeDefersToFlush covers the grade of durability the request trace
// uses. The records must be accepted without an fsync, and must appear once
// Flush is called — and, critically, a rotation must not lose what was still
// buffered.
func TestBufferedModeDefersToFlush(t *testing.T) {
	dir := t.TempDir()
	j, _ := openTest(t, Options{Dir: dir, SyncEach: false})

	for i := 0; i < 5; i++ {
		if err := j.Append(rec{N: i}); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	// A buffered record is accepted, so the writer cannot block on the disk, but
	// it is not on disk yet.
	info, err := os.Stat(filepath.Join(dir, "test.jsonl"))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Size() != 0 {
		t.Errorf("file size = %d before Flush, want 0: buffered mode must not write through", info.Size())
	}

	if err := j.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	info, err = os.Stat(filepath.Join(dir, "test.jsonl"))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Size() == 0 {
		t.Error("file is still empty after Flush")
	}

	res, err := j.Query(Filter{})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(res.Records) != 5 {
		t.Fatalf("got %d records after flush, want 5", len(res.Records))
	}
}

// TestQueryOffsetPagesThroughTheNewest covers the paging contract: records stay
// newest first, Offset skips that many from the newest end, and Total reports the
// match count before both Offset and Limit.
func TestQueryOffsetPagesThroughTheNewest(t *testing.T) {
	j, _ := openTest(t, Options{})
	for i := 0; i < 6; i++ {
		if err := j.Append(rec{N: i}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	if err := j.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	res, err := j.Query(Filter{Limit: 2, Offset: 1})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if got := fmt.Sprint(numbers(t, res)); got != "[4 3]" {
		t.Errorf("page = %s, want [4 3]", got)
	}
	if res.Total != 6 {
		t.Errorf("total = %d, want 6", res.Total)
	}

	// Past the end is an empty page, not a panic or a wrapped-around one.
	res, err = j.Query(Filter{Limit: 2, Offset: 10})
	if err != nil {
		t.Fatalf("query past end: %v", err)
	}
	if len(res.Records) != 0 || res.Total != 6 {
		t.Errorf("past-end page = %d rows / total %d, want 0 / 6", len(res.Records), res.Total)
	}
}

// TestRotationFlushesPendingRecords is the bug this mode invites: if rotation
// renames the file while records are still buffered, those records move into the
// rotated file while the accounting believes they are pending — and a reader
// that skips files older than its window would quietly lose them.
func TestRotationFlushesPendingRecords(t *testing.T) {
	dir := t.TempDir()
	clk := newClock()
	j, _ := openTest(t, Options{Dir: dir, MaxBytes: 120, MaxFiles: 100, SyncEach: false, Now: clk.Now})

	const total = 20
	for i := 0; i < total; i++ {
		if err := j.Append(rec{N: i, Tag: strings.Repeat("x", 20)}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
		clk.advance(time.Second)
	}
	// Deliberately no Flush: the rotation itself has to account for pending bytes.
	if files := rotated(t, dir, "test"); len(files) == 0 {
		t.Fatal("nothing rotated")
	}

	res, err := j.Query(Filter{Limit: total})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(res.Records) != total {
		t.Fatalf("got %d records across rotation, want %d; pending records were lost",
			len(res.Records), total)
	}
}

// TestPendingBytesCountTowardsRotation is why pend exists: with a buffered
// writer the on-disk size lags, so rotating on the on-disk size alone would let
// the file grow well past the limit between flushes.
func TestPendingBytesCountTowardsRotation(t *testing.T) {
	dir := t.TempDir()
	clk := newClock()
	j, _ := openTest(t, Options{Dir: dir, MaxBytes: 300, MaxFiles: 100, SyncEach: false, Now: clk.Now})

	for i := 0; i < 30; i++ {
		if err := j.Append(rec{N: i, Tag: strings.Repeat("y", 40)}); err != nil {
			t.Fatalf("append: %v", err)
		}
		clk.advance(time.Second)
	}
	_ = j.Flush()

	// Every file, active included, must respect the limit once flushed.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			t.Fatalf("stat %s: %v", e.Name(), err)
		}
		// A single record may exceed the limit on its own; the check is that no
		// file holds many more records than the limit allows.
		if info.Size() > 300*2 {
			t.Errorf("%s is %d bytes, far past the 300 B limit; pending bytes were ignored",
				e.Name(), info.Size())
		}
	}
}

// TestSyncEachJournalIsDurablePerAppend is the audit grade: after Append returns,
// the bytes are on disk whether or not Flush is ever called.
func TestSyncEachJournalIsDurablePerAppend(t *testing.T) {
	dir := t.TempDir()
	j, _ := openTest(t, Options{Dir: dir, SyncEach: true})
	if err := j.Append(rec{N: 7}); err != nil {
		t.Fatalf("append: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "test.jsonl"))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(string(data), `"n":7`) {
		t.Errorf("record is not on disk after Append returned: %q", data)
	}
}

// TestFlushIsSafeOnSyncEachJournal lets a caller flush unconditionally.
func TestFlushIsSafeOnSyncEachJournal(t *testing.T) {
	j, _ := openTest(t, Options{SyncEach: true})
	if err := j.Flush(); err != nil {
		t.Errorf("Flush on a SyncEach journal returned %v, want nil", err)
	}
}

// TestMatchPredicate covers the typed filtering hook, and confirms the journal
// applies it without knowing anything about the record's fields.
func TestMatchPredicate(t *testing.T) {
	j, _ := openTest(t, Options{})
	for i := 0; i < 6; i++ {
		tag := "keep"
		if i%2 == 1 {
			tag = "drop"
		}
		if err := j.Append(rec{N: i, Tag: tag}); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	res, err := j.Query(Filter{Match: func(raw json.RawMessage) bool {
		var r rec
		if err := json.Unmarshal(raw, &r); err != nil {
			return false
		}
		return r.Tag == "keep"
	}})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	got := numbers(t, res)
	if strings.Trim(strings.Join(strings.Fields(fmt.Sprint(got)), ","), "[]") != "4,2,0" {
		t.Errorf("got %v, want [4 2 0] (newest first, evens kept)", got)
	}
}

// TestNegativeOptionsDisable checks the convention: zero means "use the default",
// negative means "turn it off". It is the only way to express "never expire" or
// "never rotate" without a second boolean.
func TestNegativeOptionsDisable(t *testing.T) {
	dir := t.TempDir()
	clk := newClock()
	j, _ := openTest(t, Options{
		Dir: dir, MaxBytes: 200, Retention: -1, MaxFiles: 2, Now: clk.Now,
	})
	for i := 0; i < 30; i++ {
		if err := j.Append(rec{N: i}); err != nil {
			t.Fatalf("append: %v", err)
		}
		clk.advance(time.Second)
	}
	// Count still applies, so the cap is honoured...
	if got := len(rotated(t, dir, "test")); got > 2 {
		t.Errorf("rotated = %d, want at most 2", got)
	}
	// ...and nothing expires no matter how far the clock moves.
	clk.advance(365 * 24 * time.Hour)
	if err := j.Append(rec{N: 999}); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := j.Prune(); err != nil {
		t.Fatalf("prune: %v", err)
	}
	if got := len(rotated(t, dir, "test")); got == 0 {
		t.Error("a negative retention still expired files")
	}
}

// TestOpenRequiresDirAndBase: a misconfigured log must not silently write into
// the process working directory.
func TestOpenRequiresDirAndBase(t *testing.T) {
	if _, err := Open(Options{Base: "x"}); err == nil {
		t.Error("Open with no Dir succeeded")
	}
	if _, err := Open(Options{Dir: t.TempDir()}); err == nil {
		t.Error("Open with no Base succeeded")
	}
}

// TestAppendAfterCloseFails: reopening silently would let a write land in a file
// nobody flushes.
func TestAppendAfterCloseFails(t *testing.T) {
	j, _ := openTest(t, Options{})
	if err := j.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := j.Append(rec{N: 1}); err == nil {
		t.Error("append after close succeeded")
	}
	// Close and Flush must be safe to call twice, because shutdown paths and
	// deferred cleanups both reach for them.
	if err := j.Close(); err != nil {
		t.Errorf("second Close returned %v, want nil", err)
	}
	if err := j.Flush(); err != nil {
		t.Errorf("Flush after Close returned %v, want nil", err)
	}
}

// TestQueryDuringConcurrentRotation runs the reader against a writer that keeps
// rotating. A reader that listed files and then opened them without the lock
// would intermittently fail with "no such file" — which is exactly the race a
// console hits when it polls while traffic is flowing.
func TestQueryDuringConcurrentRotation(t *testing.T) {
	dir := t.TempDir()
	clk := newClock()
	j, _ := openTest(t, Options{Dir: dir, MaxBytes: 200, MaxFiles: 500, Now: clk.Now})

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
			if err := j.Append(rec{N: i, Tag: strings.Repeat("z", 30)}); err != nil {
				t.Errorf("append: %v", err)
				return
			}
			clk.advance(time.Millisecond)
		}
	}()

	for i := 0; i < 50; i++ {
		if _, err := j.Query(Filter{Limit: 10}); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("query %d failed while rotating: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()
}

// TestTornLineIsCountedNotFatal: a crash mid-append leaves a partial line, and
// the other records must remain readable.
func TestTornLineIsCountedNotFatal(t *testing.T) {
	dir := t.TempDir()
	j, _ := openTest(t, Options{Dir: dir, SyncEach: true})
	for i := 0; i < 3; i++ {
		if err := j.Append(rec{N: i}); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	f, err := os.OpenFile(filepath.Join(dir, "test.jsonl"), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	f.WriteString(`{"n":4,"tag":"cut`)
	f.Close()

	res, err := j.Query(Filter{})
	if err != nil {
		t.Fatalf("query errored on a torn line: %v", err)
	}
	if len(res.Records) != 3 {
		t.Errorf("got %d records, want the 3 intact ones", len(res.Records))
	}
	if res.Skipped != 1 {
		t.Errorf("Skipped = %d, want 1 so the operator can see the history is damaged", res.Skipped)
	}
}

// TestFilePermissionsAreRestrictive: these files record operational detail and
// belong to the same class as the rest of the state directory.
func TestFilePermissionsAreRestrictive(t *testing.T) {
	dir := t.TempDir()
	j, _ := openTest(t, Options{Dir: dir, SyncEach: true})
	if err := j.Append(rec{N: 1}); err != nil {
		t.Fatalf("append: %v", err)
	}
	info, err := os.Stat(filepath.Join(dir, "test.jsonl"))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("mode = %o, want 600", perm)
	}
}

// TestRotationNameCollisionDoesNotOverwrite: two rotations inside one clock tick
// must not lose records by reusing a name.
func TestRotationNameCollisionDoesNotOverwrite(t *testing.T) {
	dir := t.TempDir()
	// A clock that never advances forces the collision path.
	frozen := newClock()
	j, _ := openTest(t, Options{Dir: dir, MaxBytes: 120, MaxFiles: 100, Now: frozen.Now})

	for i := 0; i < 12; i++ {
		if err := j.Append(rec{N: i, Tag: strings.Repeat("q", 30)}); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	res, err := j.Query(Filter{Limit: 100})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(res.Records) != 12 {
		t.Fatalf("got %d records, want 12; a rotation overwrote a file", len(res.Records))
	}
	if files := rotated(t, dir, "test"); len(files) < 2 {
		t.Errorf("rotated files = %d, want the collision suffix to have produced several", len(files))
	}
}
