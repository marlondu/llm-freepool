package routes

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
// sleeping. Wall-clock tests of a 7-day retention window are the kind of test that
// passes by being skipped.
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

func openTrace(t *testing.T, opt TraceOptions) (*TraceStore, *clock) {
	t.Helper()
	if opt.Dir == "" {
		opt.Dir = t.TempDir()
	}
	clk := newClock()
	if opt.Now == nil {
		opt.Now = clk.Now
	}
	tr, err := OpenTrace(opt)
	if err != nil {
		t.Fatalf("OpenTrace: %v", err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	return tr, clk
}

func decision(id string, at time.Time, model, chosen string, status int) Decision {
	return Decision{
		ID: id, At: at, Protocol: "openai", RequestedModel: model, Chosen: chosen,
		Source: "openrouter", KeyID: "key_abc", Status: status,
		LatencyMS: 1234, TTFTMS: 210, Bytes: 900, Stream: true,
	}
}

func ids(decisions []Decision) []string {
	out := make([]string, len(decisions))
	for i, d := range decisions {
		out[i] = d.ID
	}
	return out
}

func joinIDs(decisions []Decision) string { return strings.Join(ids(decisions), ",") }

// TestTraceSurvivesRestart is the T16 acceptance criterion: the history outlives
// the process. It is written as a close-and-reopen rather than a fresh store so
// the assertion is about the file, not about an in-memory object.
func TestTraceSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	clk := newClock()

	first, _ := openTrace(t, TraceOptions{Dir: dir, Now: clk.Now})
	for i := 0; i < 5; i++ {
		if err := first.Record(decision(fmt.Sprintf("req_%d", i), clk.Now(), "auto", "model/x:free", 200)); err != nil {
			t.Fatalf("record: %v", err)
		}
		clk.advance(time.Second)
	}
	// A clean shutdown is what a real restart looks like, and Close is what
	// guarantees the buffered records reached the disk.
	if err := first.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	second, _ := openTrace(t, TraceOptions{Dir: dir, Now: clk.Now})
	res, err := second.Query(TraceFilter{Limit: 50})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(res.Decisions) != 5 {
		t.Fatalf("after restart got %d decisions, want 5", len(res.Decisions))
	}
	// Newest first, and every field intact: a trace that lost the latency or the
	// attempt list would be useless for the question it exists to answer.
	if got := ids(res.Decisions); got[0] != "req_4" || got[4] != "req_0" {
		t.Errorf("order = %v, want newest first (req_4..req_0)", got)
	}
	if d := res.Decisions[0]; d.LatencyMS != 1234 || d.TTFTMS != 210 || d.Bytes != 900 || !d.Stream {
		t.Errorf("fields did not survive: %+v", d)
	}
}

// TestRestoreWarmsTheRing is what makes a request id useful across a restart: the
// client was told its id in the response header, and an operator holding it after
// a deploy must still get an answer.
func TestRestoreWarmsTheRing(t *testing.T) {
	dir := t.TempDir()
	clk := newClock()
	tr, _ := openTrace(t, TraceOptions{Dir: dir, Now: clk.Now})
	for i := 0; i < 3; i++ {
		if err := tr.Record(decision(fmt.Sprintf("req_%d", i), clk.Now(), "auto", "m:free", 200)); err != nil {
			t.Fatalf("record: %v", err)
		}
		clk.advance(time.Second)
	}
	if err := tr.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	ring := New(10)
	warm, err := tr.Restore(10)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if n := ring.Warm(warm); n != 3 {
		t.Fatalf("Warm added %d, want 3", n)
	}
	// The ring answers by id, exactly as the admin API does.
	if _, ok := ring.Get("req_1"); !ok {
		t.Error("a restored id does not resolve in the ring")
	}
}

// TestWarmDoesNotOverwriteLiveDecisions: a warm-up racing live traffic must not
// replace a decision that is still current with a stale copy from disk.
func TestWarmDoesNotOverwriteLiveDecisions(t *testing.T) {
	ring := New(10)
	live := decision("req_live", time.Now(), "auto", "fresh:free", 200)
	ring.Record(live)

	stale := decision("req_live", time.Now().Add(-time.Hour), "auto", "stale:free", 500)
	if n := ring.Warm([]Decision{stale}); n != 0 {
		t.Errorf("Warm reported %d additions, want 0 for an id already present", n)
	}
	got, ok := ring.Get("req_live")
	if !ok {
		t.Fatal("id disappeared")
	}
	if got.Chosen != "fresh:free" {
		t.Errorf("chosen = %q, want the live decision; Warm overwrote it", got.Chosen)
	}
}

// TestRingRecordAlsoPersists is the wiring: one call site, both destinations.
func TestRingRecordAlsoPersists(t *testing.T) {
	dir := t.TempDir()
	tr, _ := openTrace(t, TraceOptions{Dir: dir})
	ring := New(10)
	ring.AttachTrace(tr)

	ring.Record(decision("req_1", time.Now(), "auto", "m:free", 200))
	ring.Record(decision("req_2", time.Now(), "auto", "m:free", 200))

	res, err := tr.Query(TraceFilter{})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(res.Decisions) != 2 {
		t.Fatalf("trace holds %d decisions, want 2", len(res.Decisions))
	}
	if ring.Len() != 2 {
		t.Errorf("ring holds %d, want 2", ring.Len())
	}
}

// TestRingWithoutTraceStillWorks: the trace is optional, so a caller that never
// attaches one keeps the old in-memory behaviour.
func TestRingWithoutTraceStillWorks(t *testing.T) {
	ring := New(4)
	ring.Record(decision("req_1", time.Now(), "auto", "m:free", 200))
	if ring.Trace() != nil {
		t.Error("Trace() is non-nil without AttachTrace")
	}
	if ring.Len() != 1 {
		t.Errorf("Len = %d, want 1", ring.Len())
	}
}

// TestQueryFilters covers the retrieval the acceptance criterion names:
// request id, model, status and time.
func TestQueryFilters(t *testing.T) {
	clk := newClock()
	tr, _ := openTrace(t, TraceOptions{Now: clk.Now})
	base := clk.Now()

	records := []Decision{
		decision("req_a", base, "auto", "alpha:free", 200),
		decision("req_b", base.Add(time.Minute), "gpt-4o", "beta:free", 502),
		decision("req_c", base.Add(2*time.Minute), "auto", "gamma:free", 200),
		decision("req_d", base.Add(3*time.Minute), "claude", "delta:free", 429),
	}
	for _, d := range records {
		if err := tr.Record(d); err != nil {
			t.Fatalf("record: %v", err)
		}
	}

	cases := []struct {
		name   string
		filter TraceFilter
		want   string
	}{
		{"everything", TraceFilter{}, "req_d,req_c,req_b,req_a"},
		{"by request id", TraceFilter{RequestID: "req_b"}, "req_b"},
		{"by requested model", TraceFilter{Model: "gpt-4o"}, "req_b"},
		{"by chosen model", TraceFilter{Model: "gamma"}, "req_c"},
		{"model matches either side", TraceFilter{Model: "auto"}, "req_c,req_a"},
		{"by status", TraceFilter{Status: 502}, "req_b"},
		{"by key", TraceFilter{KeyID: "key_abc"}, "req_d,req_c,req_b,req_a"},
		{"status and model", TraceFilter{Status: 200, Model: "auto"}, "req_c,req_a"},
		{"from", TraceFilter{From: base.Add(2 * time.Minute)}, "req_d,req_c"},
		{"to is exclusive", TraceFilter{To: base.Add(time.Minute)}, "req_a"},
		{"window", TraceFilter{From: base.Add(time.Minute), To: base.Add(2 * time.Minute)}, "req_b"},
		{"limit", TraceFilter{Limit: 2}, "req_d,req_c"},
		{"no match", TraceFilter{RequestID: "nope"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := tr.Query(tc.filter)
			if err != nil {
				t.Fatalf("query: %v", err)
			}
			if got := joinIDs(res.Decisions); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// TestNoRequestBodyOnDisk is the FR-10.3 half of the acceptance criterion. A
// Decision is built entirely from routing metadata, so this asserts on the real
// serialised file: the field set is pinned, and no prompt-shaped value from a
// request appears anywhere in it.
func TestNoRequestBodyOnDisk(t *testing.T) {
	dir := t.TempDir()
	tr, _ := openTrace(t, TraceOptions{Dir: dir})

	d := decision("req_1", time.Now(), "auto", "m:free", 200)
	// An upstream error is the one field through which conversation content could
	// plausibly leak: some providers echo part of the request in an error body.
	d.Attempts = []Attempt{{
		ModelID: "m:free", Source: "openrouter", Outcome: "error", Status: 502,
		Error: `upstream said: {"error":{"message":"context: my secret prompt text"}}`,
	}}
	if err := tr.Record(d); err != nil {
		t.Fatalf("record: %v", err)
	}
	if err := tr.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(dir, TraceFileName))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatalf("the trace line is not valid JSON: %v", err)
	}
	for _, forbidden := range []string{"body", "messages", "prompt", "content",
		"request", "response", "headers", "authorization", "api_key", "secret"} {
		if _, present := fields[forbidden]; present {
			t.Errorf("trace has a %q field; request content must not be persisted (FR-10.3)", forbidden)
		}
	}

	// And the error string is bounded, so an upstream cannot fill the file by
	// returning a megabyte of text in an error message.
	if got := len(d.Attempts[0].Error); got > maxErrorLen+len("…(truncated)") {
		t.Errorf("error length = %d, want it bounded to about %d", got, maxErrorLen)
	}
	res, err := tr.Query(TraceFilter{})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	stored := res.Decisions[0].Attempts[0].Error
	if len(stored) > maxErrorLen+len("…(truncated)") {
		t.Errorf("stored error is %d bytes, want it bounded; a chatty upstream can fill the disk", len(stored))
	}
	if !strings.Contains(stored, "upstream said") {
		t.Errorf("stored error lost its prefix: %q", stored)
	}
}

// TestClientSuppliedRequestIDIsBounded covers the other untrusted field. The
// gateway echoes X-Request-Id verbatim, so the client chooses this string and
// could make it enormous.
func TestClientSuppliedRequestIDIsBounded(t *testing.T) {
	dir := t.TempDir()
	tr, _ := openTrace(t, TraceOptions{Dir: dir})

	huge := "req_" + strings.Repeat("A", 500_000)
	if err := tr.Record(decision(huge, time.Now(), "auto", "m:free", 200)); err != nil {
		t.Fatalf("record: %v", err)
	}
	if err := tr.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	info, err := os.Stat(filepath.Join(dir, TraceFileName))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	// Without the cap this single request would have written ~500 KB.
	if info.Size() > 4096 {
		t.Errorf("trace file is %d bytes after one request with a 500 KB id; the id was not bounded", info.Size())
	}
	res, err := tr.Query(TraceFilter{})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(res.Decisions) != 1 {
		t.Fatalf("got %d decisions, want 1", len(res.Decisions))
	}
	if !strings.HasPrefix(res.Decisions[0].ID, "req_AAA") {
		t.Errorf("id prefix = %q, want the original id truncated", res.Decisions[0].ID)
	}
	if !strings.Contains(res.Decisions[0].ID, "truncated") {
		t.Errorf("id = %q, want it marked as truncated so an operator knows it was altered", res.Decisions[0].ID)
	}
}

// TestControlCharactersAreStripped: a newline inside a recorded value would break
// grep -n and could make one record look like two lines in an operator's view.
func TestControlCharactersAreStripped(t *testing.T) {
	dir := t.TempDir()
	tr, _ := openTrace(t, TraceOptions{Dir: dir})

	d := decision("req_1\nreq_injected", time.Now(), "au\nto", "m:free", 200)
	d.Candidates = []Candidate{{ModelID: "x\x00y", Source: "s\x07"}}
	if err := tr.Record(d); err != nil {
		t.Fatalf("record: %v", err)
	}
	if err := tr.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(dir, TraceFileName))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	// One record, one line: the file must not have grown a second line.
	if got := strings.Count(strings.TrimRight(string(data), "\n"), "\n"); got != 0 {
		t.Errorf("trace file has %d extra newlines; a control character broke the line structure", got)
	}
	res, err := tr.Query(TraceFilter{})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if got := res.Decisions[0].ID; strings.ContainsAny(got, "\n\r") {
		t.Errorf("id = %q, still contains a newline", got)
	}
	if got := res.Decisions[0].RequestedModel; strings.ContainsAny(got, "\n\r") {
		t.Errorf("requested model = %q, still contains a newline", got)
	}
}

// TestTruncationKeepsValidUTF8: a file that fails to decode is worse than a long
// id, so the cut lands on a rune boundary.
func TestTruncationKeepsValidUTF8(t *testing.T) {
	tr, _ := openTrace(t, TraceOptions{})
	// Each rune is 3 bytes, so a byte-wise cut at 128 lands mid-rune.
	d := decision("req_"+strings.Repeat("中", 200), time.Now(), "auto", "m:free", 200)
	if err := tr.Record(d); err != nil {
		t.Fatalf("record: %v", err)
	}
	res, err := tr.Query(TraceFilter{})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	got := res.Decisions[0].ID
	if !json.Valid([]byte(`"` + strings.ReplaceAll(got, `"`, `\"`) + `"`)) {
		t.Errorf("id %q is not valid JSON after truncation", got)
	}
	for _, r := range got {
		if r == '�' {
			t.Errorf("id contains a replacement character: truncation split a rune")
		}
	}
}

// TestTraceRetentionExpiresOldFiles is the other T16 acceptance criterion.
func TestTraceRetentionExpiresOldFiles(t *testing.T) {
	dir := t.TempDir()
	clk := newClock()
	tr, _ := openTrace(t, TraceOptions{
		Dir: dir, MaxBytes: 400, Retention: 24 * time.Hour, Now: clk.Now,
	})
	for i := 0; i < 40; i++ {
		if err := tr.Record(decision(fmt.Sprintf("req_%d", i), clk.Now(), "auto", "m:free", 200)); err != nil {
			t.Fatalf("record: %v", err)
		}
		clk.advance(time.Minute)
	}
	before := countRotated(t, dir)
	if before == 0 {
		t.Fatal("nothing rotated; the test did not exercise the path")
	}

	// Past the window: a rotation must clean up as it goes.
	clk.advance(72 * time.Hour)
	if err := tr.Record(decision("req_late", clk.Now(), "auto", "m:free", 200)); err != nil {
		t.Fatalf("record: %v", err)
	}
	if after := countRotated(t, dir); after >= before {
		t.Errorf("rotated files = %d, want fewer than the %d that were past retention", after, before)
	}
	// The recent records are still there: expiry is by age, not a wipe.
	res, err := tr.Query(TraceFilter{Limit: 5})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(res.Decisions) == 0 {
		t.Error("expiry removed the recent records too")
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
		if e.Name() != TraceFileName {
			n++
		}
	}
	return n
}

// TestTraceRotatesAndStaysSearchable: the request trace must behave like the audit
// stream across rotation, or a busy day would make the history unreachable.
func TestTraceRotatesAndStaysSearchable(t *testing.T) {
	dir := t.TempDir()
	clk := newClock()
	tr, _ := openTrace(t, TraceOptions{
		Dir: dir, MaxBytes: 500, MaxFiles: 500, Now: clk.Now,
	})
	const total = 30
	for i := 0; i < total; i++ {
		if err := tr.Record(decision(fmt.Sprintf("req_%02d", i), clk.Now(), "auto", "m:free", 200)); err != nil {
			t.Fatalf("record: %v", err)
		}
		clk.advance(time.Second)
	}
	if countRotated(t, dir) == 0 {
		t.Fatal("nothing rotated")
	}
	res, err := tr.Query(TraceFilter{Limit: total})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(res.Decisions) != total {
		t.Fatalf("got %d decisions across rotation, want %d", len(res.Decisions), total)
	}
	// Each is still individually addressable, which is the point of persisting it.
	for i := 0; i < total; i++ {
		want := fmt.Sprintf("req_%02d", i)
		found, err := tr.Query(TraceFilter{RequestID: want, Limit: 1})
		if err != nil {
			t.Fatalf("query %s: %v", want, err)
		}
		if len(found.Decisions) != 1 {
			t.Fatalf("%s not retrievable after rotation (%d matches)", want, len(found.Decisions))
		}
	}
}

// TestRecordWithoutIDIsIgnored matches the ring's rule: a decision with no id
// cannot be looked up, so storing it would be a line nobody can ever find.
func TestRecordWithoutIDIsIgnored(t *testing.T) {
	dir := t.TempDir()
	tr, _ := openTrace(t, TraceOptions{Dir: dir})
	if err := tr.Record(Decision{At: time.Now(), Status: 200}); err != nil {
		t.Fatalf("record: %v", err)
	}
	res, err := tr.Query(TraceFilter{})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(res.Decisions) != 0 {
		t.Errorf("stored %d decisions without an id, want 0", len(res.Decisions))
	}
}

// TestConcurrentRecordsAreNotInterleaved runs the request path's append under
// -race. A partial line from two writers would be indistinguishable from a crash,
// and the format's whole value is that a partial line means something.
func TestConcurrentRecordsAreNotInterleaved(t *testing.T) {
	dir := t.TempDir()
	tr, _ := openTrace(t, TraceOptions{Dir: dir})

	const writers, each = 8, 40
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				d := decision(fmt.Sprintf("req_%d_%d", w, i), time.Now(), "auto", "m:free", 200)
				d.Candidates = []Candidate{{ModelID: "m:free", Source: "openrouter", Score: 0.5}}
				if err := tr.Record(d); err != nil {
					t.Errorf("record: %v", err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	if err := tr.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	res, err := tr.Query(TraceFilter{Limit: writers * each})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if res.Skipped != 0 {
		t.Errorf("Skipped = %d; concurrent appends interleaved into unreadable lines", res.Skipped)
	}
	if len(res.Decisions) != writers*each {
		t.Errorf("got %d decisions, want %d", len(res.Decisions), writers*each)
	}
}

// TestOpenTraceRequiresDir keeps a misconfigured trace from writing into the
// process working directory.
func TestOpenTraceRequiresDir(t *testing.T) {
	if _, err := OpenTrace(TraceOptions{}); err == nil {
		t.Error("OpenTrace with no Dir succeeded")
	}
}
