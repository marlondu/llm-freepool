package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"llm-api-gateway/internal/config"
)

// policyServer wires an in-memory config store that behaves like the real one:
// the mutation runs on a clone, Validate decides, and only a valid result becomes
// live. That is the contract the handlers rely on, and using the real thing here
// is what makes the rejection tests meaningful.
type policyServer struct {
	*Server
	mu  sync.Mutex
	cfg config.Config
}

func newPolicyServer(t *testing.T) *policyServer {
	t.Helper()
	cfg := config.Default()
	cfg.Sources = []config.Source{{ID: "a", Type: config.TypeOpenRouter, BaseURL: "https://x"}}

	ps := &policyServer{cfg: cfg}
	ps.Server = &Server{
		GetConfig: func() config.Config {
			ps.mu.Lock()
			defer ps.mu.Unlock()
			return ps.cfg.Clone()
		},
		UpdateConfig: func(mutate func(*config.Config) error) error {
			ps.mu.Lock()
			defer ps.mu.Unlock()
			next := ps.cfg.Clone()
			if err := mutate(&next); err != nil {
				return err
			}
			if err := next.Validate(); err != nil {
				return err
			}
			ps.cfg = next
			return nil
		},
	}
	return ps
}

func (ps *policyServer) config() config.Config {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return ps.cfg.Clone()
}

func (ps *policyServer) call(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return do(t, ps.Server, method, path, body, authed(nil))
}

func decodePolicy(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %s: %v", rec.Body.String(), err)
	}
	return out
}

// TestPoliciesListShape covers the read the console builds its editor from: the
// default policy is first and marked builtin, values are effective, and the
// deployment-wide sections live under "global" rather than on each policy.
func TestPoliciesListShape(t *testing.T) {
	ps := newPolicyServer(t)
	rec := ps.call(t, http.MethodGet, "/admin/api/policies", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}

	body := decodePolicy(t, rec)
	if body["default"] != "auto" {
		t.Errorf("default = %v, want auto", body["default"])
	}
	policies, ok := body["policies"].([]any)
	if !ok || len(policies) != 1 {
		t.Fatalf("policies = %v, want the builtin one", body["policies"])
	}
	auto := policies[0].(map[string]any)
	if auto["name"] != "auto" || auto["builtin"] != true {
		t.Errorf("first policy = %v, want auto/builtin", auto)
	}
	if auto["description"] == "" {
		t.Error("auto has no description")
	}
	// Effective defaults, not zeroes: the console sends this back as a diff base.
	weights := auto["weights"].(map[string]any)
	if weights["target_latency_ms"] == float64(0) || weights["recent_fail_window_seconds"] == float64(0) {
		t.Errorf("weights are not effective: %v", weights)
	}
	global, ok := body["global"].(map[string]any)
	if !ok {
		t.Fatalf("global = %v, want breaker and probe", body["global"])
	}
	if global["breaker"] == nil || global["probe"] == nil {
		t.Errorf("global = %v, want both sections", global)
	}
}

// TestPolicyCRUD is the feature end to end: create from auto, edit, list, delete.
func TestPolicyCRUD(t *testing.T) {
	ps := newPolicyServer(t)

	rec := ps.call(t, http.MethodPost, "/admin/api/policies",
		`{"name":"vision","description":"models that read images"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body %s", rec.Code, rec.Body.String())
	}
	created := decodePolicy(t, rec)
	if created["name"] != "vision" || created["builtin"] != false {
		t.Errorf("created = %v", created)
	}
	// copy_from defaults to auto, so the new policy starts with auto's settings.
	if created["max_attempts"] != float64(2) || created["only_free"] != true {
		t.Errorf("created settings = %v, want auto's", created)
	}

	rec = ps.call(t, http.MethodPut, "/admin/api/policies/vision",
		`{"description":"image-capable models","require_vision":true,"min_context":32000,"max_attempts":1,"sources":["a"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update status = %d, body %s", rec.Code, rec.Body.String())
	}
	updated := decodePolicy(t, rec)
	if updated["require_vision"] != true || updated["min_context"] != float64(32000) {
		t.Errorf("updated = %v", updated)
	}
	if updated["description"] != "image-capable models" {
		t.Errorf("description = %v, want the edited one", updated["description"])
	}
	if updated["max_attempts"] != float64(1) {
		t.Errorf("max_attempts = %v, want 1", updated["max_attempts"])
	}
	if srcs, _ := updated["sources"].([]any); len(srcs) != 1 || srcs[0] != "a" {
		t.Errorf("sources = %v, want [a]", updated["sources"])
	}

	// The edit reached the live config, which is what ops.ApplyConfig reads.
	cfg := ps.config()
	if len(cfg.Policies) != 1 || cfg.Policies[0].Name != "vision" {
		t.Fatalf("live policies = %+v", cfg.Policies)
	}
	if !cfg.Policies[0].VisionRequired() || cfg.Policies[0].MaxAttempts != 1 {
		t.Errorf("live policy = %+v", cfg.Policies[0])
	}

	// The default policy is still the one in `policy`, untouched by the edit.
	if cfg.Policy.MaxAttempts != 2 || cfg.Policy.VisionRequired() {
		t.Errorf("default policy was changed by a named edit: %+v", cfg.Policy)
	}

	rec = ps.call(t, http.MethodGet, "/admin/api/policies", "")
	names := []string{}
	for _, raw := range decodePolicy(t, rec)["policies"].([]any) {
		names = append(names, raw.(map[string]any)["name"].(string))
	}
	if strings.Join(names, ",") != "auto,vision" {
		t.Fatalf("policies = %v, want [auto vision]", names)
	}

	rec = ps.call(t, http.MethodDelete, "/admin/api/policies/vision", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("delete status = %d, body %s", rec.Code, rec.Body.String())
	}
	if got := ps.config().Policies; len(got) != 0 {
		t.Errorf("policies after delete = %+v, want none", got)
	}
}

// TestPolicyCreateRejections covers the documented codes, because the console
// needs to tell "bad name" from "unknown copy source" from "validation refused".
func TestPolicyCreateRejections(t *testing.T) {
	tests := []struct {
		name string
		body string
		code string
	}{
		{"invalid name", `{"name":"Vision"}`, "invalid_policy_name"},
		{"reserved name", `{"name":"free"}`, "invalid_policy_name"},
		{"unknown copy_from", `{"name":"vision","copy_from":"nope"}`, "unknown_policy"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ps := newPolicyServer(t)
			rec := ps.call(t, http.MethodPost, "/admin/api/policies", tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body %s)", rec.Code, rec.Body.String())
			}
			if code := errorCode(t, rec); code != tc.code {
				t.Errorf("code = %q, want %q", code, tc.code)
			}
			if got := ps.config().Policies; len(got) != 0 {
				t.Errorf("a rejected create still changed the config: %+v", got)
			}
		})
	}

	ps := newPolicyServer(t)
	if rec := ps.call(t, http.MethodPost, "/admin/api/policies", `{"name":"vision"}`); rec.Code != http.StatusCreated {
		t.Fatalf("first create = %d", rec.Code)
	}
	rec := ps.call(t, http.MethodPost, "/admin/api/policies", `{"name":"vision"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("duplicate create = %d, want 400", rec.Code)
	}
	if code := errorCode(t, rec); code != "invalid_policy_name" {
		t.Errorf("duplicate code = %q", code)
	}
}

// TestPolicyUpdateRejections keeps validation in charge: the breaker is
// deployment-wide, and a source allowlist must name a real source.
func TestPolicyUpdateRejections(t *testing.T) {
	ps := newPolicyServer(t)
	if rec := ps.call(t, http.MethodPost, "/admin/api/policies", `{"name":"vision"}`); rec.Code != http.StatusCreated {
		t.Fatalf("create = %d", rec.Code)
	}

	for _, tc := range []struct {
		name string
		body string
		code string
	}{
		{"breaker on named policy", `{"breaker":{"min_samples":3}}`, "config_rejected"},
		{"unknown source", `{"sources":["nope"]}`, "config_rejected"},
		{"negative min_context", `{"min_context":-1}`, "config_rejected"},
		{"zero max_attempts", `{"max_attempts":0}`, "config_rejected"},
		{"probe on named policy", `{"probe":{"enabled":false}}`, "invalid_body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := ps.call(t, http.MethodPut, "/admin/api/policies/vision", tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body %s)", rec.Code, rec.Body.String())
			}
			if code := errorCode(t, rec); code != tc.code {
				t.Errorf("code = %q, want %q", code, tc.code)
			}
		})
	}

	// A rejected update must not have left a partial edit behind.
	pol := ps.config().Policies[0]
	if pol.MinContext != 0 || pol.Breaker != nil || len(pol.Sources) != 0 {
		t.Errorf("a rejected update changed the live policy: %+v", pol)
	}
}

// TestUpdateAutoCarriesGlobalSections: /policies/auto must be able to save
// everything /policy can, or the console would need two endpoints to edit one
// screen (the policy list puts breaker and probe under "global").
func TestUpdateAutoCarriesGlobalSections(t *testing.T) {
	ps := newPolicyServer(t)

	rec := ps.call(t, http.MethodPut, "/admin/api/policies/auto",
		`{"max_attempts":3,"breaker":{"min_samples":4},"probe":{"enabled":false,"concurrency":2}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	cfg := ps.config()
	if cfg.Policy.MaxAttempts != 3 {
		t.Errorf("max_attempts = %d, want 3", cfg.Policy.MaxAttempts)
	}
	if cfg.Policy.Breaker == nil || cfg.Policy.Breaker.MinSamples != 4 {
		t.Errorf("breaker = %+v, want it saved", cfg.Policy.Breaker)
	}
	if cfg.Probe.IsEnabled() || cfg.Probe.Concurrency != 2 {
		t.Errorf("probe = %+v, want disabled and concurrency 2", cfg.Probe)
	}

	// A named policy must not be able to take the deployment-wide sections.
	if rec := ps.call(t, http.MethodPost, "/admin/api/policies", `{"name":"vision"}`); rec.Code != http.StatusCreated {
		t.Fatalf("create = %d", rec.Code)
	}
	rec = ps.call(t, http.MethodPut, "/admin/api/policies/vision", `{"probe":{"enabled":true}}`)
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "invalid_body" {
		t.Errorf("probe on named policy = %d %q", rec.Code, errorCode(t, rec))
	}
}

// TestPolicyUnknownAndDefault covers the two 4xx answers the console special-cases.
func TestPolicyUnknownAndDefault(t *testing.T) {
	ps := newPolicyServer(t)

	rec := ps.call(t, http.MethodDelete, "/admin/api/policies/auto", "")
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "cannot_delete_default" {
		t.Errorf("delete auto = %d %q", rec.Code, errorCode(t, rec))
	}

	rec = ps.call(t, http.MethodPut, "/admin/api/policies/nope", `{}`)
	if rec.Code != http.StatusNotFound || errorCode(t, rec) != "unknown_policy" {
		t.Errorf("update unknown = %d %q", rec.Code, errorCode(t, rec))
	}

	rec = ps.call(t, http.MethodDelete, "/admin/api/policies/nope", "")
	if rec.Code != http.StatusNotFound || errorCode(t, rec) != "unknown_policy" {
		t.Errorf("delete unknown = %d %q", rec.Code, errorCode(t, rec))
	}
}

// TestLegacyPolicyRouteStillEditsAuto pins the compatibility alias: an existing
// script that PUTs /admin/api/policy must keep editing the default policy, and the
// old GET shape must stay intact.
func TestLegacyPolicyRouteStillEditsAuto(t *testing.T) {
	ps := newPolicyServer(t)

	rec := ps.call(t, http.MethodPut, "/admin/api/policy", `{"max_attempts":4}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("legacy PUT = %d, body %s", rec.Code, rec.Body.String())
	}
	if got := ps.config().Policy.MaxAttempts; got != 4 {
		t.Errorf("max_attempts = %d, want 4", got)
	}

	rec = ps.call(t, http.MethodGet, "/admin/api/policy", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("legacy GET = %d", rec.Code)
	}
	body := decodePolicy(t, rec)
	if body["max_attempts"] != float64(4) || body["probe"] == nil || body["breaker"] == nil {
		t.Errorf("legacy GET shape changed: %v", body)
	}
	if _, ok := body["policies"]; ok {
		t.Error("legacy GET gained the new shape; that would break old consoles")
	}
}

// TestCreateFromNoneStartsAtFactoryDefaults makes "none" mean something different
// from "copy auto", which is the point of offering it.
func TestCreateFromNoneStartsAtFactoryDefaults(t *testing.T) {
	ps := newPolicyServer(t)
	// Change auto first, so inheriting it would be visibly different.
	if rec := ps.call(t, http.MethodPut, "/admin/api/policy", `{"max_attempts":5,"only_free":false}`); rec.Code != http.StatusOK {
		t.Fatalf("edit auto = %d", rec.Code)
	}

	rec := ps.call(t, http.MethodPost, "/admin/api/policies", `{"name":"strict","copy_from":"none"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d, body %s", rec.Code, rec.Body.String())
	}
	body := decodePolicy(t, rec)
	if body["max_attempts"] != float64(2) || body["only_free"] != true {
		t.Errorf("copy_from none = %v, want factory defaults", body)
	}
}
