package catalog

import (
	"context"
	"net/http"
	"time"
)

// defaultHTTPTimeout bounds a catalog fetch. Catalogs are small and must never
// hang the scheduler, so this is deliberately shorter than a probe timeout.
const defaultHTTPTimeout = 30 * time.Second

// Kind selects the catalog adapter for a relay (FR-2.1).
//
// Discovery originally assumed every relay publishes the OpenRouter wire shape
// (GET {base}/models with pricing metadata). Real relays differ: some return a
// bare OpenAI list with no pricing at all, some mix chat and non-chat models
// into one list, and some have no endpoint statistics endpoint. A Kind chooses
// an adapter that encapsulates those differences, so the rest of the gateway
// keeps a single discovery path.
//
// The mapping from a configured source type to a Kind lives in the wiring layer
// (cmd/freepool), because that is the only place that knows both vocabularies.
type Kind int

const (
	// KindOpenAICompatible is the default: an OpenAI-shaped model list. It also
	// serves OpenRouter, whose list is a superset of that shape, and any relay
	// whose catalog is undocumented but OpenAI-like.
	KindOpenAICompatible Kind = iota
	// KindModelScope is ModelScope API-Inference: an OpenAI-shaped list with no
	// pricing, no context length, and a few non-chat entries mixed in.
	KindModelScope
)

// Relay type vocabulary (FR-1.2). These are the values accepted by
// sources[].type. They live here because the type decides which catalog
// adapter applies, and internal/config aliases these constants so the two
// vocabularies cannot drift apart.
const (
	TypeOpenRouter          = "openrouter"
	TypeOpenAICompatible    = "openai_compatible"
	TypeAnthropicCompatible = "anthropic_compatible"
	TypeModelScope          = "modelscope"
	TypeManual              = "manual"
)

// KindForType maps a configured source type to a catalog adapter (FR-2.1).
// This is the single mapping point shared by discovery and probing.
func KindForType(sourceType string) Kind {
	switch sourceType {
	case TypeModelScope:
		return KindModelScope
	default:
		// openrouter, openai_compatible, anthropic_compatible and manual all
		// publish (or are assumed to publish) an OpenAI-shaped model list.
		return KindOpenAICompatible
	}
}

// String names a Kind for logs and diagnostics.
func (k Kind) String() string {
	switch k {
	case KindModelScope:
		return "modelscope"
	default:
		return "openai"
	}
}

// Provider is the catalog adapter for one relay (FR-2.1).
type Provider interface {
	// ListModels returns the relay's usable chat models, already normalized.
	ListModels(ctx context.Context) ([]Model, error)
	// Name identifies the adapter in logs and diagnostics.
	Name() string
}

// Endpointer is implemented by relays that publish per-model serving-endpoint
// statistics. That report is what makes the free L1 probe possible (FR-3.1);
// relays without it skip straight to the paid L2 probe, which is a budget fact
// the operator needs to know (FR-3.2).
type Endpointer interface {
	ListEndpoints(ctx context.Context, modelID string) (Endpoints, error)
}

// KeyInspector is implemented by relays that expose quota information for the
// configured credential without spending inference quota (OpenRouter's
// GET /key). It is optional: relays without it still pass a SelfCheck.
type KeyInspector interface {
	GetKey(ctx context.Context) (KeyInfo, error)
}

// SelfChecker answers "is this source usable right now" (FR-1.4). It must not
// spend inference quota, so implementations use the catalog endpoint rather
// than a chat completion.
type SelfChecker interface {
	SelfCheck(ctx context.Context) (SourceCheck, error)
}

// SourceCheck is the result of a source self-check.
type SourceCheck struct {
	// OK means the relay answered and its catalog is usable.
	OK bool `json:"ok"`
	// CatalogModels is how many catalog entries the relay listed, before any
	// filtering.
	CatalogModels int `json:"catalog_models"`
	// UsableModels is how many entries survived adapter filtering, i.e. how
	// many are actually chat models.
	UsableModels int `json:"usable_models"`
	// CredentialVerified is false when the check only proved that the catalog
	// is reachable. A relay with a public model list cannot confirm the
	// credential without spending inference quota, and spending quota to test a
	// key is exactly what FR-3.2 forbids.
	CredentialVerified bool `json:"credential_verified"`
	// Detail is a short human-readable summary for the CLI and the console.
	Detail string `json:"detail"`
}

// Options configures an adapter.
type Options struct {
	// BaseURL is the relay root including the API version segment.
	BaseURL string
	// APIKey may be empty: some relays publish their catalog unauthenticated.
	APIKey string
	// HTTP is the client used for catalog requests.
	HTTP *http.Client
	// ExcludeIDPatterns drops catalog entries whose id contains any of these
	// substrings. This is how non-chat entries (embeddings, image editors) stay
	// out of the pool instead of being inserted and failing every probe.
	// Patterns are matched case-insensitively and are additive to the adapter's
	// own defaults.
	ExcludeIDPatterns []string
}

// ProviderFor returns the adapter for a relay kind.
func ProviderFor(kind Kind, opt Options) Provider {
	if opt.HTTP == nil {
		opt.HTTP = &http.Client{Timeout: defaultHTTPTimeout}
	}
	client := &Client{
		BaseURL: opt.BaseURL,
		APIKey:  opt.APIKey,
		HTTP:    opt.HTTP,
	}
	switch kind {
	case KindModelScope:
		return newModelScopeProvider(client, opt.ExcludeIDPatterns)
	default:
		return newListProvider(client, opt.ExcludeIDPatterns)
	}
}

// listProvider is the OpenAI-shaped adapter. It implements Endpointer, because
// the OpenRouter catalog is the one relay known to publish endpoint statistics;
// for any other relay the endpoint call simply 404s and the probe degrades to
// L2 (see probeL1).
type listProvider struct {
	client  *Client
	exclude []string
}

func newListProvider(client *Client, exclude []string) *listProvider {
	return &listProvider{client: client, exclude: exclude}
}

func (p *listProvider) Name() string { return "openai" }

func (p *listProvider) ListModels(ctx context.Context) ([]Model, error) {
	models, err := p.client.ListModels(ctx)
	if err != nil {
		return nil, err
	}
	return filterNonChat(filterModels(models, p.exclude)), nil
}

func (p *listProvider) ListEndpoints(ctx context.Context, modelID string) (Endpoints, error) {
	return p.client.ListEndpoints(ctx, modelID)
}

// GetKey forwards OpenRouter's quota endpoint, which is the cheapest possible
// credential check (FR-1.4): it proves the key and reports the remaining
// allowance without spending inference quota (FR-3.2). Relays without such an
// endpoint simply do not implement KeyInspector.
func (p *listProvider) GetKey(ctx context.Context) (KeyInfo, error) {
	return p.client.GetKey(ctx)
}

// SelfCheck reports catalog availability. For relays with a quota endpoint the
// caller should prefer KeyInspector, which proves the credential; this is the
// fallback for relays that have none.
func (p *listProvider) SelfCheck(ctx context.Context) (SourceCheck, error) {
	models, err := p.client.ListModels(ctx)
	if err != nil {
		return SourceCheck{}, err
	}
	usable := filterNonChat(filterModels(models, p.exclude))
	return SourceCheck{
		OK:                 true,
		CatalogModels:      len(models),
		UsableModels:       len(usable),
		CredentialVerified: false,
		Detail:             "catalog reachable; credential not verified by this check",
	}, nil
}

// filterNonChat drops entries that cannot produce text, such as music or image
// generators. They carry zero prices on OpenRouter and would otherwise pass the
// free rules and burn probe budget failing every chat probe. An empty modality
// list means "unknown" and is kept: thin catalogs omit it entirely.
func filterNonChat(models []Model) []Model {
	out := make([]Model, 0, len(models))
	for _, m := range models {
		if m.SupportsTextOutput() {
			out = append(out, m)
		}
	}
	return out
}
