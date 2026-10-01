package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"llm-api-gateway/internal/pool"
)

// These cover the requested-model contract (FR-5.10): naming a model asks for that
// model, and when it cannot be served the gateway says why instead of quietly
// answering with a different one.
//
// Every test here is written against a behaviour that used to return HTTP 200 with
// a substituted model. That is the point: the 200 was indistinguishable from
// success, so none of these could be caught by a status-code assertion before.

// capableEntry is entry() plus the capability flags, so a test can express "this
// model cannot do tools" without restating the whole struct.
func capableEntry(modelID string, created int64, state pool.State) pool.Entry {
	e := entry(modelID, created, true, state)
	e.Tools = true
	e.Vision = true
	e.JSON = true
	return e
}

// postModel sends one chat completion and returns the status, the parsed error
// body and the diagnostic headers.
func postModel(t *testing.T, publicURL, model string, body map[string]any) (int, errorDetail, http.Header) {
	t.Helper()
	if body == nil {
		body = map[string]any{}
	}
	body["model"] = model
	if _, ok := body["messages"]; !ok {
		body["messages"] = []map[string]string{{"role": "user", "content": "hi"}}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	resp, err := http.Post(publicURL+"/v1/chat/completions", "application/json", strings.NewReader(string(raw)))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	// The body must actually be read and parsed: the whole point of these tests is
	// the code, missing list and per-source states inside it. Swallowing the body
	// would leave detail zero-valued and every assertion below would pass for the
	// wrong reason.
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	var parsed struct {
		Error errorDetail `json:"error"`
	}
	if len(rawResp) > 0 {
		if err := json.Unmarshal(rawResp, &parsed); err != nil {
			t.Fatalf("unmarshal %q: %v", rawResp, err)
		}
	}
	return resp.StatusCode, parsed.Error, resp.Header
}

// postRaw is postModel but returns the response body verbatim, for assertions
// about the JSON shape itself rather than about parsed values.
func postRaw(t *testing.T, publicURL, model string, body map[string]any) string {
	t.Helper()
	if body == nil {
		body = map[string]any{}
	}
	body["model"] = model
	if _, ok := body["messages"]; !ok {
		body["messages"] = []map[string]string{{"role": "user", "content": "hi"}}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	resp, err := http.Post(publicURL+"/v1/chat/completions", "application/json", strings.NewReader(string(raw)))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return string(out)
}

// serveModelPublic starts a gateway over the given entries and returns its public
// URL plus a closer.
func serveModelPublic(t *testing.T, opts testServerOptions) string {
	t.Helper()
	srv, _ := newTestServer(t, opts)
	public := httptest.NewServer(srv.Routes())
	t.Cleanup(public.Close)
	return public.URL
}

// okUpstream answers every request successfully and echoes the model back.
func okUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	m := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c","model":"`+req.Model+
			`","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(m.Close)
	return m
}

func TestRequestedModelIsServedAsNamed(t *testing.T) {
	url := serveModelPublic(t, testServerOptions{
		upstreamURL: okUpstream(t).URL,
		entries: []pool.Entry{
			capableEntry("mock/wanted:free", 2000, pool.StateAvailable),
			capableEntry("mock/other:free", 1000, pool.StateAvailable),
		},
	})

	status, _, head := postModel(t, url, "mock/wanted:free", nil)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if got := head.Get(HeaderModel); got != "mock/wanted:free" {
		t.Errorf("%s = %q, want the requested model", HeaderModel, got)
	}
}

func TestUnknownModelIsAnError(t *testing.T) {
	url := serveModelPublic(t, testServerOptions{
		upstreamURL: okUpstream(t).URL,
		entries:     []pool.Entry{capableEntry("mock/one:free", 1000, pool.StateAvailable)},
	})

	// This is the case that used to answer 200 with mock/one:free: a typo is
	// indistinguishable from success unless the gateway says so.
	status, detail, _ := postModel(t, url, "vendor/typo:free", nil)
	if status != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body = %+v", status, detail)
	}
	if detail.Code != "unknown_model" {
		t.Errorf("code = %q, want unknown_model", detail.Code)
	}
	if detail.Param != "vendor/typo:free" {
		t.Errorf("param = %q, want the requested name", detail.Param)
	}
}

func TestQuarantinedModelReportsItsState(t *testing.T) {
	quarantined := capableEntry("mock/sick:free", 2000, pool.StateQuarantined)
	quarantined.StateReason = "3 consecutive failures"
	url := serveModelPublic(t, testServerOptions{
		upstreamURL: okUpstream(t).URL,
		entries: []pool.Entry{
			quarantined,
			capableEntry("mock/healthy:free", 1000, pool.StateAvailable),
		},
	})

	status, detail, _ := postModel(t, url, "mock/sick:free", nil)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body = %+v", status, detail)
	}
	if detail.Code != "model_unavailable" {
		t.Errorf("code = %q, want model_unavailable", detail.Code)
	}
	if len(detail.States) != 1 || detail.States[0].State != pool.StateQuarantined {
		t.Fatalf("states = %+v, want one quarantined entry", detail.States)
	}
	if detail.States[0].Reason != "3 consecutive failures" {
		t.Errorf("reason = %q, want the entry's StateReason carried through", detail.States[0].Reason)
	}
}

func TestDisabledModelIsAConflict(t *testing.T) {
	disabled := capableEntry("mock/off:free", 2000, pool.StateDisabled)
	disabled.StateReason = "disabled by operator"
	url := serveModelPublic(t, testServerOptions{
		upstreamURL: okUpstream(t).URL,
		entries: []pool.Entry{
			disabled,
			capableEntry("mock/healthy:free", 1000, pool.StateAvailable),
		},
	})

	// 409 rather than 503: an operator turned this off, so retrying will not help.
	// 503 would tell the client to back off and try again, which is a lie.
	status, detail, _ := postModel(t, url, "mock/off:free", nil)
	if status != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body = %+v", status, detail)
	}
	if detail.Code != "model_disabled" {
		t.Errorf("code = %q, want model_disabled", detail.Code)
	}
}

func TestModelWithoutRequiredCapabilityIsRejected(t *testing.T) {
	// The most important of these. Before the change, asking for this model *with
	// tools* returned 200 and a different model that had no tool support at all —
	// the client could not tell, and would fail later at the tool call.
	plain := capableEntry("mock/plain:free", 2000, pool.StateAvailable)
	plain.Tools = false
	url := serveModelPublic(t, testServerOptions{
		upstreamURL: okUpstream(t).URL,
		entries: []pool.Entry{
			plain,
			capableEntry("mock/tools:free", 1000, pool.StateAvailable),
		},
	})

	body := map[string]any{
		"tools": []map[string]any{{
			"type":     "function",
			"function": map[string]any{"name": "f", "parameters": map[string]any{}},
		}},
	}
	status, detail, _ := postModel(t, url, "mock/plain:free", body)
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %+v", status, detail)
	}
	if detail.Code != "model_lacks_capability" {
		t.Errorf("code = %q, want model_lacks_capability", detail.Code)
	}
	if len(detail.Missing) != 1 || detail.Missing[0] != "tools" {
		t.Errorf("missing = %v, want [tools]", detail.Missing)
	}

	// Without the tools parameter the same model is served normally, which proves
	// the rejection is about the requirement and not about the model.
	if status, _, head := postModel(t, url, "mock/plain:free", nil); status != http.StatusOK {
		t.Fatalf("plain request status = %d, want 200", status)
	} else if got := head.Get(HeaderModel); got != "mock/plain:free" {
		t.Errorf("%s = %q, want mock/plain:free", HeaderModel, got)
	}
}

// TestDisabledModelOffersNoRetryAfter guards a contradiction that shipped once:
// a 409 whose body said "retrying will not help" while carrying a
// retry_after_seconds of ~21500, because the entry had a scheduled probe even
// though probing cannot re-enable a model an operator switched off. A client that
// believes the number will sit and wait for something that never happens.
func TestDisabledModelOffersNoRetryAfter(t *testing.T) {
	off := capableEntry("mock/off:free", 2000, pool.StateAvailable)
	off.Manual.Disabled = true
	off.Health.NextProbeAt = time.Now().Add(6 * time.Hour)
	url := serveModelPublic(t, testServerOptions{
		upstreamURL: okUpstream(t).URL,
		entries: []pool.Entry{
			off,
			capableEntry("mock/other:free", 1000, pool.StateAvailable),
		},
	})

	status, detail, _ := postModel(t, url, "mock/off:free", nil)
	if status != http.StatusConflict {
		t.Fatalf("status = %d, want 409", status)
	}
	if detail.RetryAfterSeconds != 0 {
		t.Errorf("retry_after_seconds = %d, want 0: a disabled model never recovers by waiting",
			detail.RetryAfterSeconds)
	}
}

// TestQuarantinedModelStillOffersARetryHint is the other half: a quarantined
// entry does clear on its own, so withholding the hint would be the opposite
// mistake — telling the client to give up on something that is coming back.
func TestQuarantinedModelStillOffersARetryHint(t *testing.T) {
	sick := capableEntry("mock/sick:free", 2000, pool.StateQuarantined)
	sick.Health.NextProbeAt = time.Now().Add(90 * time.Second)
	url := serveModelPublic(t, testServerOptions{
		upstreamURL: okUpstream(t).URL,
		entries: []pool.Entry{
			sick,
			capableEntry("mock/other:free", 1000, pool.StateAvailable),
		},
	})

	status, detail, _ := postModel(t, url, "mock/sick:free", nil)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", status)
	}
	if detail.RetryAfterSeconds <= 0 {
		t.Errorf("retry_after_seconds = %d, want a positive hint for a self-clearing state",
			detail.RetryAfterSeconds)
	}
}

// TestStateKeysAreWireNames pins the JSON shape. router.StateInfo is serialised
// directly into the error body, so without tags Go publishes its own field names
// and a refactor silently renames the public API.
func TestStateKeysAreWireNames(t *testing.T) {
	sick := capableEntry("mock/sick:free", 2000, pool.StateQuarantined)
	sick.StateReason = "3 consecutive failures"
	url := serveModelPublic(t, testServerOptions{
		upstreamURL: okUpstream(t).URL,
		entries: []pool.Entry{
			sick,
			capableEntry("mock/other:free", 1000, pool.StateAvailable),
		},
	})

	raw := postRaw(t, url, "mock/sick:free", nil)
	for _, want := range []string{`"source":`, `"state":`, `"reason":`} {
		if !strings.Contains(raw, want) {
			t.Errorf("body %s is missing %s", raw, want)
		}
	}
	for _, unwanted := range []string{`"Source"`, `"State"`, `"Reason"`, `"Disabled"`} {
		if strings.Contains(raw, unwanted) {
			t.Errorf("body %s leaks the Go field name %s", raw, unwanted)
		}
	}
}

// TestContextRequirementIsEnforcedOnThePinnedPath closes the last capability
// gap: a model can be rejected for having too small a context window, and that has
// to be an error too — the same silent substitution it was before would be even
// worse here, because the request would fail upstream on a token limit.
func TestContextRequirementIsEnforcedOnThePinnedPath(t *testing.T) {
	small := capableEntry("mock/small:free", 2000, pool.StateAvailable)
	small.ContextLength = 8192
	url := serveModelPublic(t, testServerOptions{
		upstreamURL: okUpstream(t).URL,
		entries: []pool.Entry{
			small,
			func() pool.Entry {
				big := capableEntry("mock/big:free", 1000, pool.StateAvailable)
				big.ContextLength = 200000
				return big
			}(),
		},
	})

	status, detail, _ := postModel(t, url, "mock/small:free", map[string]any{"max_tokens": 100000})
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %+v", status, detail)
	}
	if len(detail.Missing) != 1 || detail.Missing[0] != "context" {
		t.Errorf("missing = %v, want [context]", detail.Missing)
	}
}

func TestRemovedVirtualNamesPointAtAuto(t *testing.T) {
	url := serveModelPublic(t, testServerOptions{
		upstreamURL: okUpstream(t).URL,
		entries:     []pool.Entry{capableEntry("mock/one:free", 1000, pool.StateAvailable)},
	})

	for _, name := range []string{"free", "free:newest"} {
		status, detail, _ := postModel(t, url, name, nil)
		if status != http.StatusServiceUnavailable {
			t.Errorf("name %q: status = %d, want 503; body = %+v", name, status, detail)
			continue
		}
		if detail.Code != "model_name_removed" {
			t.Errorf("name %q: code = %q, want model_name_removed", name, detail.Code)
		}
		if detail.Replacement != "auto" {
			t.Errorf("name %q: replacement = %q, want auto", name, detail.Replacement)
		}
	}
}

func TestAutoStillRoutesAcrossTheWholePool(t *testing.T) {
	url := serveModelPublic(t, testServerOptions{
		upstreamURL: okUpstream(t).URL,
		entries: []pool.Entry{
			capableEntry("mock/old:free", 1000, pool.StateAvailable),
			capableEntry("mock/new:free", 3000, pool.StateAvailable),
		},
	})

	// The regression guard for "auto is unchanged": the newest entry wins, which is
	// the FR-5.1 default policy.
	status, _, head := postModel(t, url, "auto", nil)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if got := head.Get(HeaderModel); got != "mock/new:free" {
		t.Errorf("%s = %q, want the newest entry (mock/new:free)", HeaderModel, got)
	}
}
