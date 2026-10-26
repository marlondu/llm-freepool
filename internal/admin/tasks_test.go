package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"llm-api-gateway/internal/sched"
)

// taskServer wires a scheduler with a persisted history, which is how the gateway
// runs in production.
func taskServer(t *testing.T) (*Server, *sched.HistoryStore) {
	t.Helper()
	store, err := sched.OpenHistory(sched.HistoryOptions{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("open history: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	s := sched.New(nil, 50)
	s.AttachHistory(store)
	return &Server{Scheduler: s, Started: time.Now()}, store
}

func seedTasks(t *testing.T, store *sched.HistoryStore) {
	t.Helper()
	base := time.Now().Add(-4 * time.Hour)
	runs := []sched.Run{
		{Job: "probe", StartedAt: base, Duration: 2 * time.Second},
		{Job: "discover", StartedAt: base.Add(time.Hour), Duration: 3 * time.Second, Err: "catalog unreachable"},
		{Job: "probe", StartedAt: base.Add(2 * time.Hour), Duration: 2 * time.Second},
		{Job: "persist", StartedAt: base.Add(3 * time.Hour), Duration: 12 * time.Millisecond, Err: "disk full"},
	}
	for _, r := range runs {
		if err := store.Record(r); err != nil {
			t.Fatalf("record: %v", err)
		}
	}
}

func getTasks(t *testing.T, s *Server, query string) map[string]any {
	t.Helper()
	resp := do(t, s, http.MethodGet, "/admin/api/tasks"+query, "", authed(nil))
	if resp.Code != http.StatusOK {
		t.Fatalf("GET tasks%s = %d (body %s)", query, resp.Code, resp.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return out
}

func runJobs(t *testing.T, body map[string]any) []string {
	t.Helper()
	raw, _ := body["history"].([]any)
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		m, ok := r.(map[string]any)
		if !ok {
			t.Fatalf("history entry is not an object: %T", r)
		}
		job, _ := m["job"].(string)
		errText, _ := m["error"].(string)
		if errText != "" {
			job += "!"
		}
		out = append(out, job)
	}
	return out
}

// TestTasksListDefaultsToMemory: the console polls the tasks page, and the
// in-memory history answers it without touching the disk.
func TestTasksListDefaultsToMemory(t *testing.T) {
	s, _ := taskServer(t)
	if err := s.Scheduler.Add(sched.Job{Name: "probe", Interval: time.Hour,
		Run: func(context.Context) error { return nil }}); err != nil {
		t.Fatalf("add job: %v", err)
	}
	if _, err := s.Scheduler.Trigger("probe"); err != nil {
		t.Fatalf("trigger: %v", err)
	}

	body := getTasks(t, s, "")
	if got := joined(runJobs(t, body)); got != "probe" {
		t.Errorf("history = %q, want the live run", got)
	}
	if body["source"] != "live" {
		t.Errorf("source = %v, want live", body["source"])
	}
	// The job list is still there: the endpoint serves both.
	jobs, _ := body["jobs"].([]any)
	if len(jobs) != 1 {
		t.Errorf("jobs = %v, want 1", jobs)
	}
}

// TestTasksFailuresFromDisk is the query this endpoint exists for: what broke
// while nobody was watching. It is answered from disk, so it survives a restart
// that cleared the in-memory history.
func TestTasksFailuresFromDisk(t *testing.T) {
	s, store := taskServer(t)
	seedTasks(t, store)

	cases := []struct {
		name  string
		query string
		want  string
	}{
		{"failures only", "?failed=true", "persist!,discover!"},
		{"failures for one job", "?failed=true&job=probe", ""},
		{"by job", "?job=probe&since=168h", "probe,probe"},
		{"everything from disk", "?since=168h", "persist!,probe,discover!,probe"},
		{"explicit source", "?source=trace&since=168h&failed=true", "persist!,discover!"},
		{"a window that excludes them", "?since=30m&failed=true", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := getTasks(t, s, tc.query)
			if body["source"] != "trace" {
				t.Errorf("source = %v, want trace", body["source"])
			}
			if got := joined(runJobs(t, body)); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// TestTasksCountMatchesHistory keeps the two list endpoints' shapes aligned.
func TestTasksCountMatchesHistory(t *testing.T) {
	s, store := taskServer(t)
	seedTasks(t, store)
	body := getTasks(t, s, "?since=168h&failed=true")
	if body["count"] != float64(2) {
		t.Errorf("count = %v, want 2", body["count"])
	}
	if body["count"] != float64(len(runJobs(t, body))) {
		t.Error("count disagrees with the number of rows returned")
	}
}

// TestTasksRejectsBadParameters: a console bug must surface as an error rather
// than as an unexpectedly empty history, which would read as "nothing failed".
func TestTasksRejectsBadParameters(t *testing.T) {
	s, _ := taskServer(t)
	for _, bad := range []string{"?since=not-a-time", "?until=yesterday", "?since=-3d"} {
		resp := do(t, s, http.MethodGet, "/admin/api/tasks"+bad, "", authed(nil))
		if resp.Code != http.StatusBadRequest {
			t.Errorf("GET tasks%s = %d, want 400", bad, resp.Code)
		}
	}
}

// TestTasksSurviveRestart is the acceptance criterion at the HTTP layer: the runs
// recorded before a restart are still queryable after it, with the in-memory
// history empty.
func TestTasksSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	store, err := sched.OpenHistory(sched.HistoryOptions{Dir: dir})
	if err != nil {
		t.Fatalf("open history: %v", err)
	}
	before := time.Now().Add(-2 * time.Hour)
	if err := store.Record(sched.Run{Job: "probe", StartedAt: before,
		Duration: 5 * time.Second, Err: "upstream 402"}); err != nil {
		t.Fatalf("record: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// A brand new process with an empty in-memory history.
	reopened, err := sched.OpenHistory(sched.HistoryOptions{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	fresh := sched.New(nil, 50)
	fresh.AttachHistory(reopened)
	if len(fresh.History()) != 0 {
		t.Fatalf("a fresh scheduler already has %d runs; the test proves nothing", len(fresh.History()))
	}
	s := &Server{Scheduler: fresh, Started: time.Now()}

	body := getTasks(t, s, "?failed=true&since=168h")
	if got := joined(runJobs(t, body)); got != "probe!" {
		t.Fatalf("after restart got %q, want the persisted failure", got)
	}
}

// TestTasksWithoutScheduler keeps the endpoint answering when scheduling is off.
func TestTasksWithoutScheduler(t *testing.T) {
	s := &Server{Started: time.Now()}
	resp := do(t, s, http.MethodGet, "/admin/api/tasks", "", authed(nil))
	if resp.Code != http.StatusOK {
		t.Fatalf("GET tasks = %d, want 200", resp.Code)
	}
	if !strings.Contains(string(resp.Body.Bytes()), `"history":[]`) {
		t.Errorf("body = %s, want an empty history array", resp.Body.String())
	}
}

// TestTasksRequireAuth: the history says which jobs run, how often, and what they
// report. That is reconnaissance for anyone looking for a way to cause damage.
func TestTasksRequireAuth(t *testing.T) {
	s, store := taskServer(t)
	seedTasks(t, store)
	for _, q := range []string{"", "?failed=true&since=168h", "?job=probe"} {
		resp := do(t, s, http.MethodGet, "/admin/api/tasks"+q, "", nil)
		if resp.Code != http.StatusUnauthorized {
			t.Errorf("anonymous GET tasks%s = %d, want 401", q, resp.Code)
		}
	}
}

// TestTriggeringATaskRecordsIt closes the loop: a manual trigger (FR-7.3) is a run
// like any other, and a failing one must land in the persisted history.
func TestTriggeringATaskRecordsIt(t *testing.T) {
	s, store := taskServer(t)
	if err := s.Scheduler.Add(sched.Job{Name: "probe", Interval: time.Hour, Quiet: true,
		Run: func(context.Context) error { return context.DeadlineExceeded }}); err != nil {
		t.Fatalf("add job: %v", err)
	}
	if _, err := s.Scheduler.Trigger("probe"); err != nil {
		t.Fatalf("trigger: %v", err)
	}
	body := getTasks(t, s, "?failed=true&since=168h")
	if got := joined(runJobs(t, body)); got != "probe!" {
		t.Errorf("history = %q, want the failed manual run", got)
	}
	// And the store really has it, independently of the endpoint.
	res, err := store.Query(sched.HistoryFilter{FailedOnly: true, Limit: 5})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(res.Runs) != 1 || !strings.Contains(res.Runs[0].Err, "deadline") {
		t.Errorf("persisted runs = %+v, want the deadline failure", res.Runs)
	}
}
