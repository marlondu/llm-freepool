package catalog

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// modelScopeFixture is the wire shape measured against
// https://api-inference.modelscope.cn/v1/models on 2026-09-22: entries carry
// only id / object / owned_by / created, and the chat list contains a few
// non-chat entries.
const modelScopeFixture = `{
  "object": "list",
  "data": [
    {"id":"deepseek-ai/DeepSeek-V4-Pro","object":"","owned_by":"system","created":1782297885},
    {"id":"Qwen/Qwen3.5-397B-A17B","object":"","owned_by":"system","created":1785000000},
    {"id":"Qwen/Qwen-Image-Edit","object":"","owned_by":"system","created":1785000000},
    {"id":"MusePublic/Qwen-Image-Edit","object":"","owned_by":"system","created":1785000000},
    {"id":"Qwen/Qwen3-Embedding-0.6B","object":"","owned_by":"system","created":1785000000}
  ]
}`

func modelScopeServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestModelScopeListDropsNonChatEntries covers the reason the adapter exists:
// the live catalog mixes image and embedding models into the chat list, and
// inserting those into the pool would burn probe budget on models that can
// never serve a chat completion (FR-2.1, FR-3.2).
func TestModelScopeListDropsNonChatEntries(t *testing.T) {
	srv := modelScopeServer(t, http.StatusOK, modelScopeFixture)
	p := ProviderFor(KindModelScope, Options{BaseURL: srv.URL, HTTP: srv.Client()})

	models, err := p.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}

	got := make([]string, 0, len(models))
	for _, m := range models {
		got = append(got, m.ID)
	}
	want := []string{"deepseek-ai/DeepSeek-V4-Pro", "Qwen/Qwen3.5-397B-A17B"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("chat models = %v, want %v", got, want)
	}
}

// TestModelScopeOperatorPatternsAddToDefaults verifies that operator-supplied
// patterns are additive: the adapter keeps its own non-chat defaults.
func TestModelScopeOperatorPatternsAddToDefaults(t *testing.T) {
	srv := modelScopeServer(t, http.StatusOK, modelScopeFixture)
	p := ProviderFor(KindModelScope, Options{
		BaseURL:           srv.URL,
		HTTP:              srv.Client(),
		ExcludeIDPatterns: []string{"DeepSeek"},
	})

	models, err := p.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if len(models) != 1 || models[0].ID != "Qwen/Qwen3.5-397B-A17B" {
		t.Fatalf("models = %v, want only the Qwen chat model", models)
	}
}

// TestModelScopeCatalogNeedsAssumeAllFree documents the core free-detection
// fact about this relay: its catalog has no prices, so R2/R3 cannot evaluate
// and the only ways to admit a model are the source-level rules R5/R6.
//
// The default (no rule) must stay "not free": a missing price must never widen
// the pool silently.
func TestModelScopeCatalogNeedsAssumeAllFree(t *testing.T) {
	srv := modelScopeServer(t, http.StatusOK, modelScopeFixture)
	p := ProviderFor(KindModelScope, Options{BaseURL: srv.URL, HTTP: srv.Client()})

	models, err := p.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}

	free, evidence := FilterFree(models, FreePolicy{})
	if len(free) != 0 {
		t.Fatalf("default policy admitted %d price-less models, want 0", len(free))
	}
	if len(evidence) != 0 {
		t.Fatalf("evidence = %v, want empty", evidence)
	}

	free, evidence = FilterFree(models, FreePolicy{AssumeAllFree: true})
	if len(free) != len(models) {
		t.Fatalf("assume_all_free admitted %d/%d models", len(free), len(models))
	}
	for _, m := range free {
		if evidence[m.ID] != RuleSourceFree {
			t.Fatalf("evidence[%s] = %q, want %q", m.ID, evidence[m.ID], RuleSourceFree)
		}
	}
}

// TestModelScopeDenylistBeatsAssumeAllFree keeps the rule precedence honest:
// an explicit denylist entry must win over a blanket source declaration.
func TestModelScopeDenylistBeatsAssumeAllFree(t *testing.T) {
	srv := modelScopeServer(t, http.StatusOK, modelScopeFixture)
	p := ProviderFor(KindModelScope, Options{BaseURL: srv.URL, HTTP: srv.Client()})
	models, err := p.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}

	policy := FreePolicy{AssumeAllFree: true, Denylist: []string{"Qwen/Qwen3.5-397B-A17B"}}
	free, evidence := FilterFree(models, policy)
	if len(free) != 1 || free[0].ID != "deepseek-ai/DeepSeek-V4-Pro" {
		t.Fatalf("free = %v, want only the non-denylisted model", free)
	}
	// FilterFree records evidence only for admitted models; the denial reason is
	// visible through Classify.
	if _, ok := evidence["Qwen/Qwen3.5-397B-A17B"]; ok {
		t.Fatal("a denylisted model must not appear in the accepted set")
	}
	denied, _ := models[1], RuleNone
	if got, rule := Classify(denied, policy); got || rule != RuleDenylist {
		t.Fatalf("Classify(denylisted) = (%v, %q), want (false, %q)", got, rule, RuleDenylist)
	}
}

// TestModelScopeSelfCheckIsHonestAboutCredential records a deliberate
// limitation: the catalog is public, so a successful check proves reachability
// but not the key, and verifying the key would cost inference quota (FR-3.2).
func TestModelScopeSelfCheckIsHonestAboutCredential(t *testing.T) {
	srv := modelScopeServer(t, http.StatusOK, modelScopeFixture)
	p := ProviderFor(KindModelScope, Options{BaseURL: srv.URL, HTTP: srv.Client()})

	sc, ok := p.(SelfChecker)
	if !ok {
		t.Fatal("modelscope provider must implement SelfChecker")
	}
	check, err := sc.SelfCheck(context.Background())
	if err != nil {
		t.Fatalf("SelfCheck: %v", err)
	}
	if !check.OK {
		t.Fatal("check.OK = false, want true")
	}
	if check.CatalogModels != 5 || check.UsableModels != 2 {
		t.Fatalf("catalog=%d usable=%d, want 5/2", check.CatalogModels, check.UsableModels)
	}
	if check.CredentialVerified {
		t.Fatal("CredentialVerified = true, but the catalog is public and no key was proven")
	}
	if check.Detail == "" {
		t.Fatal("Detail is empty; the operator needs to know the key was not verified")
	}
}

// TestModelScopeHasNoL1Probe pins the probe-ladder consequence: ModelScope does
// not publish endpoint statistics, so it must not implement Endpointer. The
// probe then skips L1 instead of recording a 404 as a failure (FR-3.1).
func TestModelScopeHasNoL1Probe(t *testing.T) {
	p := ProviderFor(KindModelScope, Options{BaseURL: "http://example.invalid", HTTP: http.DefaultClient})
	if _, ok := p.(Endpointer); ok {
		t.Fatal("modelscope must not implement Endpointer: /models/{id}/endpoints returns 404")
	}
	if _, ok := p.(KeyInspector); ok {
		t.Fatal("modelscope must not implement KeyInspector: /key returns 404")
	}
	if p.Name() != "modelscope" {
		t.Fatalf("Name() = %q", p.Name())
	}
}

func TestKindForType(t *testing.T) {
	cases := map[string]Kind{
		TypeModelScope:          KindModelScope,
		TypeOpenRouter:          KindOpenAICompatible,
		TypeOpenAICompatible:    KindOpenAICompatible,
		TypeAnthropicCompatible: KindOpenAICompatible,
		TypeManual:              KindOpenAICompatible,
		"":                      KindOpenAICompatible,
		"something-new":         KindOpenAICompatible,
	}
	for in, want := range cases {
		if got := KindForType(in); got != want {
			t.Errorf("KindForType(%q) = %v, want %v", in, got, want)
		}
	}
}

// TestOpenAIProviderKeepsOptionalCapabilities guards against the regression
// where adding an adapter silently dropped L1 probing or the quota check for
// the relay that does support them.
func TestOpenAIProviderKeepsOptionalCapabilities(t *testing.T) {
	p := ProviderFor(KindOpenAICompatible, Options{BaseURL: "http://example.invalid", HTTP: http.DefaultClient})
	if _, ok := p.(Endpointer); !ok {
		t.Fatal("openai-shaped provider must implement Endpointer (OpenRouter endpoint stats)")
	}
	if _, ok := p.(KeyInspector); !ok {
		t.Fatal("openai-shaped provider must implement KeyInspector (OpenRouter GET /key)")
	}
	if p.Name() != "openai" {
		t.Fatalf("Name() = %q", p.Name())
	}
}

// TestProviderForUnknownKindDefaultsToOpenAIList makes the fallback explicit:
// an unrecognized relay kind still discovers something instead of failing.
func TestProviderForUnknownKindDefaultsToOpenAIList(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"vendor/model","pricing":{"prompt":"0","completion":"0"}}]}`))
	}))
	t.Cleanup(srv.Close)

	p := ProviderFor(Kind(99), Options{BaseURL: srv.URL, HTTP: srv.Client()})
	models, err := p.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	free, evidence := FilterFree(models, FreePolicy{})
	if len(free) != 1 || evidence["vendor/model"] != RuleZeroPricing {
		t.Fatalf("free=%v evidence=%v, want one R2 match", free, evidence)
	}
}

// TestProviderOptionsDecodeNoPricing keeps a decode-level fact pinned: a
// price-less entry decodes into a zero-valued Pricing, which is why
// isZeroPrice must treat "" as unknown rather than free.
func TestProviderOptionsDecodeNoPricing(t *testing.T) {
	var m Model
	if err := json.Unmarshal([]byte(`{"id":"x","created":1}`), &m); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if m.Pricing.Prompt != "" {
		t.Fatalf("Prompt = %q, want empty", m.Pricing.Prompt)
	}
	if ok, _ := Classify(m, FreePolicy{}); ok {
		t.Fatal("a model with absent pricing must not be classified free")
	}
}
