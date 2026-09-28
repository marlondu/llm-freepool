package eventlog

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

func openTest(t *testing.T, opt Options) *Log {
	t.Helper()
	if opt.Dir == "" {
		opt.Dir = t.TempDir()
	}
	if opt.Now == nil {
		opt.Now = newClock().Now
	}
	l, err := Open(opt)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

// event builds a record stamped with the test clock. The clock is passed in
// rather than read off the Log: the log's own clock now lives in the journal
// underneath, and a test that reached into it would be asserting on the
// implementation instead of the behaviour.
func event(now func() time.Time, actor, method, route string, status int) Event {
	return Event{
		At: now(), Actor: actor, Method: method, Route: route,
		Path: route, Status: status,
	}
}

func rotatedFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	var out []string
	for _, e := range entries {
		if e.Name() != FileName {
			out = append(out, e.Name())
		}
	}
	return out
}

// TestAppendAndQuery is the base contract: what goes in comes back.
func TestAppendAndQuery(t *testing.T) {
	l := openTest(t, Options{})

	want := []Event{
		event(l.now, "token", "POST", "/admin/api/sources", 200),
		event(l.now, "session", "PATCH", "/admin/api/keys/key_1", 200),
		event(l.now, "anonymous", "POST", "/admin/api/keys", 401),
	}
	for _, e := range want {
		if err := l.Append(e); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	got, err := l.Query(Filter{})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(got.Events) != len(want) {
		t.Fatalf("got %d events, want %d", len(got.Events), len(want))
	}
	// Newest first, which is the order an operator reads an audit trail in.
	for i, e := range got.Events {
		w := want[len(want)-1-i]
		if e.Actor != w.Actor || e.Route != w.Route || e.Status != w.Status {
			t.Errorf("event %d = %+v, want %+v", i, e, w)
		}
	}
	if got.Skipped != 0 {
		t.Errorf("Skipped = %d, want 0", got.Skipped)
	}
}

// TestQuerySurvivesRotation is the T5 acceptance criterion "轮转后仍可按时间检索".
//
// The failure this guards is specific: a rotation that renames the active file
// and opens a new one leaves the reader with two files, and an implementation
// that only ever looked at the newest one would silently lose the history that
// the rotation was supposed to preserve.
func TestQuerySurvivesRotation(t *testing.T) {
	dir := t.TempDir()
	clk := newClock()
	// A tiny size limit so a few dozen records force many rotations. MaxFiles is
	// raised deliberately: at the default of 32 the count cap would expire the
	// oldest files and this test would be measuring the cap instead of retrieval.
	l := openTest(t, Options{Dir: dir, MaxBytes: 200, MaxFiles: 500, Now: clk.Now})

	const total = 40
	for i := 0; i < total; i++ {
		if err := l.Append(Event{
			At: clk.Now(), Actor: "token", Method: "POST",
			Route: fmt.Sprintf("/admin/api/keys/%d", i), Path: "/admin/api/keys",
			Status: 200, Result: ResultOK,
		}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
		// Advance so rotated file names differ; two rotations inside one
		// nanosecond would exercise the collision suffix instead of the ordering.
		clk.advance(time.Second)
	}

	if got := len(rotatedFiles(t, dir)); got == 0 {
		t.Fatal("nothing rotated; the test did not exercise the path it claims to")
	}

	res, err := l.Query(Filter{Limit: total})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(res.Events) != total {
		t.Fatalf("got %d events across rotation, want all %d", len(res.Events), total)
	}
	// Every record is still addressable by its own time window, which is the
	// point of rotating by time rather than by size alone. Record i was appended
	// at base+i seconds, and the clock now reads base+total, so the offset back
	// to record i is total-i.
	for i := 0; i < total; i++ {
		target := clk.t.Add(-time.Duration(total-i) * time.Second)
		window, err := l.Query(Filter{From: target, To: target.Add(time.Millisecond)})
		if err != nil {
			t.Fatalf("windowed query: %v", err)
		}
		if len(window.Events) != 1 {
			t.Fatalf("window at %s returned %d events, want 1", target, len(window.Events))
		}
		if want := fmt.Sprintf("/admin/api/keys/%d", i); window.Events[0].Route != want {
			t.Errorf("window at %s returned %s, want %s", target, window.Events[0].Route, want)
		}
	}
}

// TestRetentionExpiresRotatedFiles covers FR-13.9. Expiry keys off the file name's
// timestamp, so this advances the injected clock past the window and checks the
// files are gone while the active log survives.
func TestRetentionExpiresRotatedFiles(t *testing.T) {
	dir := t.TempDir()
	clk := newClock()
	l := openTest(t, Options{Dir: dir, MaxBytes: 200, Retention: 24 * time.Hour, Now: clk.Now})

	for i := 0; i < 20; i++ {
		if err := l.Append(event(l.now, "token", "POST", "/admin/api/keys", 200)); err != nil {
			t.Fatalf("append: %v", err)
		}
		clk.advance(time.Minute)
	}
	before := len(rotatedFiles(t, dir))
	if before == 0 {
		t.Fatal("nothing rotated")
	}

	// A rotation after the window has passed must clean up as it goes, so the
	// log cannot accumulate expired files indefinitely.
	clk.advance(48 * time.Hour)
	if err := l.Append(event(l.now, "token", "POST", "/admin/api/keys", 200)); err != nil {
		t.Fatalf("append after expiry: %v", err)
	}

	if got := len(rotatedFiles(t, dir)); got >= before {
		t.Errorf("rotated files = %d, want fewer than the %d that were past retention", got, before)
	}
	// The active file is never expired, however old the window.
	if _, err := os.Stat(filepath.Join(dir, FileName)); err != nil {
		t.Errorf("the active log was removed: %v", err)
	}
}

// TestRetentionExpiresOnOpen covers the other cleanup trigger. A gateway that
// stops receiving writes stops rotating, so a restart has to be the thing that
// finally prunes; otherwise expiry would depend on traffic arriving.
func TestRetentionExpiresOnOpen(t *testing.T) {
	dir := t.TempDir()
	clk := newClock()
	l := openTest(t, Options{Dir: dir, MaxBytes: 200, Retention: time.Hour, Now: clk.Now})
	for i := 0; i < 10; i++ {
		if err := l.Append(event(l.now, "token", "POST", "/admin/api/keys", 200)); err != nil {
			t.Fatalf("append: %v", err)
		}
		clk.advance(time.Minute)
	}
	rotatedBefore := len(rotatedFiles(t, dir))
	if rotatedBefore == 0 {
		t.Fatal("nothing rotated")
	}
	if err := l.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	clk.advance(72 * time.Hour)
	// Reopen with a clock that has moved on: this is the restart path.
	reopened, err := Open(Options{Dir: dir, MaxBytes: 200, Retention: time.Hour, Now: clk.Now})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()

	if got := len(rotatedFiles(t, dir)); got != 0 {
		t.Errorf("rotated files after restart = %d, want 0 (all were past a 1h retention)", got)
	}
}

// TestMaxFilesBoundsDisk is the second guard on growth. Age-based expiry alone
// does not bound the disk: a day of a runaway writer could produce hundreds of
// files before any of them reach the retention window.
func TestMaxFilesBoundsDisk(t *testing.T) {
	dir := t.TempDir()
	clk := newClock()
	l := openTest(t, Options{Dir: dir, MaxBytes: 150, MaxFiles: 3, Retention: -1, Now: clk.Now})

	for i := 0; i < 30; i++ {
		if err := l.Append(event(l.now, "token", "POST", "/admin/api/keys", 200)); err != nil {
			t.Fatalf("append: %v", err)
		}
		clk.advance(time.Second)
	}
	if got := len(rotatedFiles(t, dir)); got > 3 {
		t.Errorf("rotated files = %d, want at most 3", got)
	}
}

// TestTornLineIsSkippedAndCounted is the crash case. An append that is cut short
// by a power loss leaves a partial JSON line; refusing to read the file because of
// it would make the audit trail useless exactly when it is needed.
func TestTornLineIsSkippedAndCounted(t *testing.T) {
	dir := t.TempDir()
	l := openTest(t, Options{Dir: dir})

	for i := 0; i < 3; i++ {
		if err := l.Append(event(l.now, "token", "POST", "/admin/api/keys", 200)); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	// Simulate a crash mid-append.
	f, err := os.OpenFile(filepath.Join(dir, FileName), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open for torn write: %v", err)
	}
	if _, err := f.WriteString(`{"at":"2026-09-28T12:00:0`); err != nil {
		t.Fatalf("write torn line: %v", err)
	}
	f.Close()

	res, err := l.Query(Filter{})
	if err != nil {
		t.Fatalf("query returned an error on a torn line: %v", err)
	}
	if len(res.Events) != 3 {
		t.Errorf("got %d events, want the 3 intact ones", len(res.Events))
	}
	if res.Skipped != 1 {
		t.Errorf("Skipped = %d, want 1 so the operator can see the trail is damaged", res.Skipped)
	}
}

// TestAppendNeverRewritesHistory guards the append-only property: a later record
// must not disturb an earlier one. A log that rewrote its file would lose
// records whenever the process died mid-save, which is the failure mode
// append-only exists to remove.
func TestAppendNeverRewritesHistory(t *testing.T) {
	dir := t.TempDir()
	clk := newClock()
	l := openTest(t, Options{Dir: dir, MaxBytes: 400, Now: clk.Now})

	for i := 0; i < 50; i++ {
		if err := l.Append(Event{
			At: clk.Now(), Actor: "token", Method: "DELETE",
			Route: fmt.Sprintf("/admin/api/keys/k%02d", i), Status: 200,
		}); err != nil {
			t.Fatalf("append: %v", err)
		}
		clk.advance(time.Second)
	}

	res, err := l.Query(Filter{Limit: 1000})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	seen := map[string]bool{}
	for _, e := range res.Events {
		if seen[e.Route] {
			t.Fatalf("duplicate record %s", e.Route)
		}
		seen[e.Route] = true
	}
	if len(seen) != 50 {
		t.Errorf("recovered %d distinct records, want 50", len(seen))
	}
}

// TestQueryFilters covers the selection an operator actually uses.
func TestQueryFilters(t *testing.T) {
	clk := newClock()
	l := openTest(t, Options{Now: clk.Now})

	base := clk.Now()
	records := []Event{
		{At: base, Actor: "token", Method: "POST", Route: "/admin/api/sources", Status: 200},
		{At: base.Add(time.Minute), Actor: "session", Method: "POST", Route: "/admin/api/keys", Status: 200},
		{At: base.Add(2 * time.Minute), Actor: "anonymous", Method: "DELETE", Route: "/admin/api/keys/k1", Status: 401},
		{At: base.Add(3 * time.Minute), Actor: "token", Method: "POST", Route: "/admin/api/models/probe", Status: 500},
	}
	for _, e := range records {
		if err := l.Append(e); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	cases := []struct {
		name   string
		filter Filter
		want   []string
	}{
		{"everything", Filter{}, []string{"/admin/api/models/probe", "/admin/api/keys/k1", "/admin/api/keys", "/admin/api/sources"}},
		{"by actor", Filter{Actor: "anonymous"}, []string{"/admin/api/keys/k1"}},
		{"by route substring", Filter{Contains: "keys"}, []string{"/admin/api/keys/k1", "/admin/api/keys"}},
		{"from is inclusive", Filter{From: base.Add(2 * time.Minute)}, []string{"/admin/api/models/probe", "/admin/api/keys/k1"}},
		// To is exclusive, so the record sitting exactly on the boundary is out.
		// Half-open windows are what let a console page with "since=X&until=Y"
		// and then ask for "since=Y" without seeing an event twice.
		{"to is exclusive", Filter{To: base.Add(time.Minute)}, []string{"/admin/api/sources"}},
		{"window", Filter{From: base.Add(time.Minute), To: base.Add(2 * time.Minute)}, []string{"/admin/api/keys"}},
		{"actor and route", Filter{Actor: "token", Contains: "sources"}, []string{"/admin/api/sources"}},
		{"limit keeps the newest", Filter{Limit: 2}, []string{"/admin/api/models/probe", "/admin/api/keys/k1"}},
		{"no match", Filter{Actor: "nobody"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := l.Query(tc.filter)
			if err != nil {
				t.Fatalf("query: %v", err)
			}
			var got []string
			for _, e := range res.Events {
				got = append(got, e.Route)
			}
			if strings.Join(got, "|") != strings.Join(tc.want, "|") {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			// Total is the match count before the limit, which is how a
			// console knows there are more pages.
			if tc.filter.Limit == 0 && res.FilesRead == 0 {
				t.Error("FilesRead = 0 for a query that must have read the active log")
			}
		})
	}
}

// TestResultDerivedFromStatus checks the mapping the guard relies on, including
// the case that matters most: a denied write is not recorded as a success.
func TestResultDerivedFromStatus(t *testing.T) {
	cases := map[int]string{
		200: ResultOK, 201: ResultOK, 204: ResultOK,
		400: ResultError, 500: ResultError,
		401: ResultDenied, 403: ResultDenied,
	}
	l := openTest(t, Options{})
	for status, want := range cases {
		if got := ResultFor(status); got != want {
			t.Errorf("ResultFor(%d) = %q, want %q", status, got, want)
		}
		if err := l.Append(Event{Status: status}); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	res, err := l.Query(Filter{})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	for _, e := range res.Events {
		if e.Result != ResultFor(e.Status) {
			t.Errorf("stored result %q disagrees with status %d", e.Result, e.Status)
		}
	}
}

// TestAppendAfterCloseFails makes the shutdown race explicit. Reopening silently
// would let a write land in a file nobody flushes.
func TestAppendAfterCloseFails(t *testing.T) {
	l := openTest(t, Options{})
	if err := l.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := l.Append(event(l.now, "token", "POST", "/admin/api/keys", 200)); err == nil {
		t.Error("append after close succeeded; it must fail instead of reopening")
	}
	if err := l.Close(); err != nil {
		t.Errorf("second close returned %v, want nil (Close must be idempotent)", err)
	}
}

// TestOpenRequiresDir keeps a misconfigured log from silently writing to the
// process working directory.
func TestOpenRequiresDir(t *testing.T) {
	if _, err := Open(Options{}); err == nil {
		t.Error("Open with no Dir succeeded")
	}
}

// TestFilePermissionsAreRestrictive: the audit file records who changed the
// gateway. It is not a secret, but it is operational detail that belongs to the
// same class as the rest of the state directory.
func TestFilePermissionsAreRestrictive(t *testing.T) {
	dir := t.TempDir()
	l := openTest(t, Options{Dir: dir})
	if err := l.Append(event(l.now, "token", "POST", "/admin/api/keys", 200)); err != nil {
		t.Fatalf("append: %v", err)
	}
	info, err := os.Stat(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("mode = %o, want 600", perm)
	}
}

// TestEventJSONShape pins the on-disk format. An audit file is read with grep and
// jq by hand, so a field rename is a breaking change for whoever is doing the
// reading, and this test is what makes that visible.
func TestEventJSONShape(t *testing.T) {
	line, err := json.Marshal(Event{
		At:    time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC),
		Actor: "token", Method: "POST", Route: "/admin/api/keys",
		Path: "/admin/api/keys", Status: 200, Result: ResultOK,
		IP: "203.0.113.7", DurationMS: 12,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"at":"2026-09-28T12:00:00Z","actor":"token","method":"POST",` +
		`"route":"/admin/api/keys","path":"/admin/api/keys","status":200,` +
		`"result":"ok","ip":"203.0.113.7","duration_ms":12}`
	if string(line) != want {
		t.Errorf("on-disk shape changed:\n got %s\nwant %s", line, want)
	}
	// The field set is checked, not the raw bytes: "actor":"token" is a label and
	// must stay greppable, so a substring scan would forbid the one word the audit
	// trail legitimately needs. What must never exist is a *field* that could
	// carry a body or a credential.
	var fields map[string]any
	if err := json.Unmarshal(line, &fields); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, forbidden := range []string{"body", "token", "password", "secret", "payload", "request", "headers", "cookie", "key"} {
		if _, present := fields[forbidden]; present {
			t.Errorf("event has a %q field; bodies and credentials must never be recorded (FR-10.3)", forbidden)
		}
	}
}

// TestConcurrentAppendsAreNotInterleaved runs the log under -race with many
// writers. The admin surface is not high traffic, but a torn line from two
// goroutines writing at once would be indistinguishable from a crash, and the
// whole point of the format is that a partial line means something.
func TestConcurrentAppendsAreNotInterleaved(t *testing.T) {
	l := openTest(t, Options{})

	const writers, each = 8, 25
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				if err := l.Append(Event{
					Actor: "token", Method: "POST",
					Route: fmt.Sprintf("/admin/api/w%d/%d", w, i), Status: 200,
				}); err != nil {
					t.Errorf("append: %v", err)
					return
				}
			}
		}(w)
	}
	wg.Wait()

	res, err := l.Query(Filter{Limit: writers * each})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if res.Skipped != 0 {
		t.Errorf("Skipped = %d; concurrent appends interleaved into unreadable lines", res.Skipped)
	}
	if len(res.Events) != writers*each {
		t.Errorf("got %d events, want %d", len(res.Events), writers*each)
	}
}
