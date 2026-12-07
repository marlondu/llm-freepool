package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"llm-freepool/internal/pool"
	"llm-freepool/internal/routes"
)

// tracedServer wires a route log with a durable trace, which is how the gateway
// runs in production.
func tracedServer(t *testing.T) (*Server, *routes.TraceStore) {
	t.Helper()
	trace, err := routes.OpenTrace(routes.TraceOptions{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("open trace: %v", err)
	}
	t.Cleanup(func() { _ = trace.Close() })

	ring := routes.New(50)
	ring.AttachTrace(trace)
	return &Server{Pool: pool.New(), RouteLog: ring, Started: time.Now()}, trace
}

func seed(t *testing.T, ring *routes.Log, n int) {
	t.Helper()
	base := time.Now().Add(-time.Duration(n) * time.Minute)
	for i := 0; i < n; i++ {
		ring.Record(routes.Decision{
			ID: fmt.Sprintf("req_%02d", i), At: base.Add(time.Duration(i) * time.Minute),
			Protocol: "openai", RequestedModel: "auto", Chosen: "vendor/model:free",
			Source: "openrouter", KeyID: "key_1", Status: 200, LatencyMS: int64(100 + i),
		})
	}
}

func listRequests(t *testing.T, s *Server, query string) map[string]any {
	t.Helper()
	resp := do(t, s, http.MethodGet, "/admin/api/requests"+query, "", authed(nil))
	if resp.Code != http.StatusOK {
		t.Fatalf("GET requests%s = %d (body %s)", query, resp.Code, resp.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return out
}

func requestIDs(t *testing.T, body map[string]any) []string {
	t.Helper()
	raw, _ := body["requests"].([]any)
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		m, ok := r.(map[string]any)
		if !ok {
			t.Fatalf("request entry is not an object: %T", r)
		}
		id, _ := m["request_id"].(string)
		out = append(out, id)
	}
	return out
}

func joined(ids []string) string {
	out := ""
	for i, id := range ids {
		if i > 0 {
			out += ","
		}
		out += id
	}
	return out
}

// TestRequestsListDefaultsToTheRing: the console polls this, and the ring answers
// without touching the disk. It must say so, so an operator can tell a short
// history from an unsearched one.
func TestRequestsListDefaultsToTheRing(t *testing.T) {
	s, _ := tracedServer(t)
	seed(t, s.RouteLog, 5)

	body := listRequests(t, s, "")
	if got := len(requestIDs(t, body)); got != 5 {
		t.Errorf("got %d requests, want 5", got)
	}
	if body["source"] != "live" {
		t.Errorf("source = %v, want live", body["source"])
	}
	if body["retained"] == nil {
		t.Error("retained is missing; the console shows it")
	}
	// count matches /admin/api/events, so a console learns one list shape.
	if body["count"] != float64(5) {
		t.Errorf("count = %v, want 5", body["count"])
	}
}

// TestRequestsListLimit keeps the newest first.
func TestRequestsListLimit(t *testing.T) {
	s, _ := tracedServer(t)
	seed(t, s.RouteLog, 5)

	body := listRequests(t, s, "?limit=2")
	if got := joined(requestIDs(t, body)); got != "req_04,req_03" {
		t.Errorf("got %q, want the newest two", got)
	}
}

// TestRequestsListPagesThePersistedTrace pins offset/total: the console needs a
// stable page and the unpaged match count to render its pager, and the offset is
// applied during the scan rather than by trimming an already-limited page.
// TestRequestsListLivePagesTheRing pins the same offset/total contract on the
// explicit source=live path: the ring must not silently return page one again.
func TestRequestsListLivePagesTheRing(t *testing.T) {
	s, _ := tracedServer(t)
	seed(t, s.RouteLog, 5)

	body := listRequests(t, s, "?source=live&limit=2&offset=1")
	if got := joined(requestIDs(t, body)); got != "req_03,req_02" {
		t.Errorf("page = %q, want req_03,req_02", got)
	}
	if body["total"] != float64(5) || body["count"] != float64(2) {
		t.Errorf("total/count = %v/%v, want 5/2", body["total"], body["count"])
	}
	if body["source"] != "live" {
		t.Errorf("source = %v, want live", body["source"])
	}
}

func TestRequestsListPagesThePersistedTrace(t *testing.T) {
	s, _ := tracedServer(t)
	seed(t, s.RouteLog, 5)

	body := listRequests(t, s, "?source=trace&limit=2&offset=2")
	if got := joined(requestIDs(t, body)); got != "req_02,req_01" {
		t.Errorf("page = %q, want req_02,req_01", got)
	}
	if body["total"] != float64(5) {
		t.Errorf("total = %v, want 5", body["total"])
	}
	if body["count"] != float64(2) {
		t.Errorf("count = %v, want 2", body["count"])
	}

	body = listRequests(t, s, "?source=trace&limit=2&offset=10")
	if got := joined(requestIDs(t, body)); got != "" {
		t.Errorf("past-end page = %q, want empty", got)
	}
	if body["total"] != float64(5) {
		t.Errorf("past-end total = %v, want 5", body["total"])
	}
}

// TestRequestsListSearchesThePersistedTrace covers the retrieval T16 is for:
// request id, model, status and time, answered from disk rather than from the ring.
func TestRequestsListSearchesThePersistedTrace(t *testing.T) {
	s, trace := tracedServer(t)
	seed(t, s.RouteLog, 6)
	// A status and a model the seeded records do not have, so the filter has to
	// actually reach the stored records.
	if err := trace.Record(routes.Decision{
		ID: "req_old", At: time.Now().Add(-48 * time.Hour), RequestedModel: "legacy-model",
		Chosen: "old/model:free", Source: "openrouter", KeyID: "key_9", Status: 502,
	}); err != nil {
		t.Fatalf("record: %v", err)
	}
	if err := trace.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	cases := []struct {
		name  string
		query string
		want  string
	}{
		// since=72h on every case: the default window is 24h and the fixture
		// record is 48h old, so without it these would correctly return nothing.
		{"by id", "?since=72h&id=req_old", "req_old"},
		{"by requested model", "?since=72h&model=legacy-model", "req_old"},
		{"by chosen model", "?since=72h&model=old/model", "req_old"},
		{"by status", "?since=72h&status=502", "req_old"},
		{"a window that reaches back past the ring", "?since=72h&status=502", "req_old"},
		{"the default 24h window excludes a 48h-old record", "?status=502", ""},
		{"a window that excludes it", "?since=1h&status=502", ""},
		{"by key", "?since=72h&key=key_9", "req_old"},
		{"explicit source", "?source=trace&since=72h&status=502", "req_old"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := listRequests(t, s, tc.query)
			if body["source"] != "trace" {
				t.Errorf("source = %v, want trace", body["source"])
			}
			if got := joined(requestIDs(t, body)); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			wantCount := 0
			if tc.want != "" {
				wantCount = len(strings.Split(tc.want, ","))
			}
			if body["count"] != float64(wantCount) {
				t.Errorf("count = %v, want %d", body["count"], wantCount)
			}
		})
	}
}

// TestRequestsListRejectsBadParameters: a console bug must surface as an error
// rather than as an unexpectedly short history.
func TestRequestsListRejectsBadParameters(t *testing.T) {
	s, _ := tracedServer(t)
	for _, bad := range []string{"?since=not-a-time", "?until=yesterday", "?status=abc", "?status=99"} {
		resp := do(t, s, http.MethodGet, "/admin/api/requests"+bad, "", authed(nil))
		if resp.Code != http.StatusBadRequest {
			t.Errorf("GET requests%s = %d, want 400", bad, resp.Code)
		}
	}
}

// TestRequestByIDFallsBackToDisk is the point of persisting the trace: the client
// was given this id in an X-Request-Id header, and after a restart the ring no
// longer has it. Answering "unknown_request" for a request the gateway actually
// served would make the whole feature pointless.
func TestRequestByIDFallsBackToDisk(t *testing.T) {
	dir := t.TempDir()
	trace, err := routes.OpenTrace(routes.TraceOptions{Dir: dir})
	if err != nil {
		t.Fatalf("open trace: %v", err)
	}
	if err := trace.Record(routes.Decision{
		ID: "req_before_restart", At: time.Now().Add(-time.Hour),
		RequestedModel: "auto", Chosen: "vendor/model:free", Source: "openrouter", Status: 200,
		LatencyMS: 4321,
	}); err != nil {
		t.Fatalf("record: %v", err)
	}
	if err := trace.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// A brand new process: the ring is empty, the disk is not.
	reopened, err := routes.OpenTrace(routes.TraceOptions{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	ring := routes.New(50)
	ring.AttachTrace(reopened)
	s := &Server{Pool: pool.New(), RouteLog: ring, Started: time.Now()}

	resp := do(t, s, http.MethodGet, "/admin/api/requests/req_before_restart", "", authed(nil))
	if resp.Code != http.StatusOK {
		t.Fatalf("GET request by id = %d (body %s)", resp.Code, resp.Body.String())
	}
	var got routes.Decision
	if err := json.Unmarshal(resp.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.ID != "req_before_restart" || got.LatencyMS != 4321 {
		t.Errorf("decision = %+v, want the persisted one", got)
	}
}

// TestRequestByIDUnknownStill404: the fallback must not turn every typo into a
// success.
func TestRequestByIDUnknownStill404(t *testing.T) {
	s, _ := tracedServer(t)
	seed(t, s.RouteLog, 2)
	resp := do(t, s, http.MethodGet, "/admin/api/requests/req_nope", "", authed(nil))
	if resp.Code != http.StatusNotFound {
		t.Errorf("GET unknown id = %d, want 404", resp.Code)
	}
}

// TestRequestsWithoutRouteLog keeps the endpoint answering when tracing is off.
func TestRequestsWithoutRouteLog(t *testing.T) {
	s := &Server{Pool: pool.New(), Started: time.Now()}
	resp := do(t, s, http.MethodGet, "/admin/api/requests", "", authed(nil))
	if resp.Code != http.StatusOK {
		t.Fatalf("GET requests = %d, want 200", resp.Code)
	}
	if !strings.Contains(string(resp.Body.Bytes()), `"requests":[]`) {
		t.Errorf("body = %s, want an empty array", resp.Body.String())
	}
}

// TestRequestsRequireAuth: the trace shows which models were used, by which key,
// and how they failed. That is reconnaissance.
func TestRequestsRequireAuth(t *testing.T) {
	s, _ := tracedServer(t)
	seed(t, s.RouteLog, 2)
	for _, q := range []string{"", "?limit=10", "?since=168h&status=502", "?model=free"} {
		resp := do(t, s, http.MethodGet, "/admin/api/requests"+q, "", nil)
		if resp.Code != http.StatusUnauthorized {
			t.Errorf("anonymous GET requests%s = %d, want 401", q, resp.Code)
		}
	}
}

// TestReadingRequestsIsNotAudited: the console polls the request list every few
// seconds, and an audit trail that recorded its own reads would be unusable.
func TestReadingRequestsIsNotAudited(t *testing.T) {
	s, rec := auditServer(t)
	s.RouteLog = routes.New(10)
	seed(t, s.RouteLog, 2)
	before := len(rec.all())
	do(t, s, http.MethodGet, "/admin/api/requests", "", authed(nil))
	if got := len(rec.all()); got != before {
		t.Errorf("event count went from %d to %d by reading the request list", before, got)
	}
}
