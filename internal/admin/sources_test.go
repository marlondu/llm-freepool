package admin

import (
	"encoding/json"
	"net/http"
	"sync"
	"testing"

	"llm-freepool/internal/config"
	"llm-freepool/internal/pool"
	"llm-freepool/internal/secretstore"
)

// sourceServer wires the source mutation seam the way the real server does: an
// in-memory config that validates on write, an encrypted credential store, and
// a pool. Tests go through the HTTP surface so the console form and model
// create exercise the same path.
type sourceServer struct {
	*Server
	mu      sync.Mutex
	cfg     config.Config
	secrets *secretstore.Store
}

func newSourceServer(t *testing.T, sources ...config.Source) *sourceServer {
	t.Helper()
	if len(sources) == 0 {
		sources = []config.Source{{ID: "seed", Type: config.TypeOpenAICompat, BaseURL: "https://seed.example/v1"}}
	}
	st, err := secretstore.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open secret store: %v", err)
	}
	ss := &sourceServer{cfg: config.Default(), secrets: st}
	ss.cfg.Sources = sources
	ss.Server = &Server{
		GetConfig: func() config.Config {
			ss.mu.Lock()
			defer ss.mu.Unlock()
			return ss.cfg.Clone()
		},
		UpdateConfig: func(mutate func(*config.Config) error) error {
			ss.mu.Lock()
			defer ss.mu.Unlock()
			next := ss.cfg.Clone()
			if err := mutate(&next); err != nil {
				return err
			}
			if err := next.Validate(); err != nil {
				return err
			}
			ss.cfg = next
			return nil
		},
		Secrets: st,
		Pool:    pool.New(),
	}
	return ss
}

func (ss *sourceServer) config() config.Config {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	return ss.cfg.Clone()
}

func (ss *sourceServer) source(id string) (config.Source, bool) {
	for _, src := range ss.config().Sources {
		if src.ID == id {
			return src, true
		}
	}
	return config.Source{}, false
}

func (ss *sourceServer) post(t *testing.T, path, body string) map[string]any {
	t.Helper()
	rec := do(t, ss.Server, http.MethodPost, path, body, authed(nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST %s = %d, body %s", path, rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %s: %v (body %s)", path, err, rec.Body.String())
	}
	return out
}

// TestSourceUpsertPathsAgree covers the parity the merge exists for: the console
// source form and model create both land in the same config shape, and a
// credential supplied without an api_key name is stored under the source id.
func TestSourceUpsertPathsAgree(t *testing.T) {
	console := newSourceServer(t)
	console.post(t, "/admin/api/sources", `{
		"id":"s1","name":"One","type":"openrouter","base_url":"https://one.example/v1",
		"api_key":"k1","api_key_value":"secret-1","protocols":["openai","anthropic"],"rpm_limit":5
	}`)
	got, ok := console.source("s1")
	if !ok {
		t.Fatal("console upsert did not create s1")
	}
	if got.APIKey != "k1" || got.RPM != 5 || len(got.Protocols) != 2 {
		t.Fatalf("console source = %+v", got)
	}
	if console.secrets.Get("k1") != "secret-1" {
		t.Fatalf("credential k1 = %q", console.secrets.Get("k1"))
	}

	modelCreate := newSourceServer(t)
	modelCreate.post(t, "/admin/api/models", `{
		"model_id":"m1","source_id":"s2","source_name":"Two","base_url":"https://two.example/v1",
		"api_key_value":"secret-2","protocols":["openai"]
	}`)
	got, ok = modelCreate.source("s2")
	if !ok {
		t.Fatal("model create did not create s2")
	}
	if got.Type != config.TypeManual || got.Name != "Two" {
		t.Fatalf("model-create source = %+v", got)
	}
	// No api_key name was supplied: the credential name defaults to the id.
	if got.APIKey != "s2" || modelCreate.secrets.Get("s2") != "secret-2" {
		t.Fatalf("default credential name: api_key=%q stored=%q", got.APIKey, modelCreate.secrets.Get("s2"))
	}
}

// TestSourceUpsertKeepsOmittedFields is the update half of the contract: a
// request that omits free_rules / enabled / count_tokens / protocols /
// extra_headers / api_key must not clear what is already configured.
func TestSourceUpsertKeepsOmittedFields(t *testing.T) {
	enabled := false
	ss := newSourceServer(t, config.Source{
		ID: "s1", Name: "One", Type: config.TypeOpenRouter, BaseURL: "https://one.example/v1",
		APIKey: "k1", Enabled: &enabled, RPM: 7,
		Protocols:    []string{"openai", "anthropic"},
		ExtraHeaders: map[string]string{"X-Test": "1"},
		CountTokens:  true,
		FreeRules:    config.FreeRules{AssumeAllFree: true, Denylist: []string{"bad"}},
	})
	if err := ss.secrets.Set("k1", "secret-1"); err != nil {
		t.Fatalf("seed credential: %v", err)
	}

	ss.post(t, "/admin/api/sources", `{"id":"s1","base_url":"https://one.example/v1/"}`)

	got, ok := ss.source("s1")
	if !ok {
		t.Fatal("s1 disappeared")
	}
	if !got.FreeRules.AssumeAllFree || len(got.FreeRules.Denylist) != 1 {
		t.Fatalf("free_rules not preserved: %+v", got.FreeRules)
	}
	if got.Enabled == nil || *got.Enabled {
		t.Fatalf("enabled not preserved: %v", got.Enabled)
	}
	if !got.CountTokens {
		t.Fatal("count_tokens not preserved")
	}
	if len(got.Protocols) != 2 || got.ExtraHeaders["X-Test"] != "1" {
		t.Fatalf("protocols/extra_headers not preserved: %+v %+v", got.Protocols, got.ExtraHeaders)
	}
	if got.APIKey != "k1" || ss.secrets.Get("k1") != "secret-1" {
		t.Fatalf("credential name/value not preserved: %q %q", got.APIKey, ss.secrets.Get("k1"))
	}
	if got.BaseURL != "https://one.example/v1" {
		t.Fatalf("base_url = %q", got.BaseURL)
	}
}

// TestDeleteSourceRemovesCredential is the deletion-test fix: removing a source
// must also remove its stored credential, and must leave other sources alone.
func TestDeleteSourceRemovesCredential(t *testing.T) {
	ss := newSourceServer(t,
		config.Source{ID: "keep", Type: config.TypeOpenAICompat, BaseURL: "https://keep.example/v1", APIKey: "keep-key"},
		config.Source{ID: "gone", Type: config.TypeOpenAICompat, BaseURL: "https://gone.example/v1", APIKey: "gone-key"},
	)
	if err := ss.secrets.Set("keep-key", "keep-secret"); err != nil {
		t.Fatalf("seed keep: %v", err)
	}
	if err := ss.secrets.Set("gone-key", "gone-secret"); err != nil {
		t.Fatalf("seed gone: %v", err)
	}

	ss.post(t, "/admin/api/sources/delete", `{"id":"gone"}`)

	if _, ok := ss.source("gone"); ok {
		t.Fatal("gone still in config")
	}
	if got := ss.secrets.Get("gone-key"); got != "" {
		t.Fatalf("credential gone-key = %q, want deleted", got)
	}
	if got := ss.secrets.Get("keep-key"); got != "keep-secret" {
		t.Fatalf("credential keep-key = %q", got)
	}
}

// TestDeleteUnknownSourceIs404 keeps the not-found contract distinct from a
// failed credential delete (which is a 500).
func TestDeleteUnknownSourceIs404(t *testing.T) {
	ss := newSourceServer(t)
	rec := do(t, ss.Server, http.MethodPost, "/admin/api/sources/delete", `{"id":"nope"}`, authed(nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
}
