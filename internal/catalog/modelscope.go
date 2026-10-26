package catalog

import (
	"context"
	"strings"
)

// ModelScope API-Inference (https://api-inference.modelscope.cn/v1) speaks the
// OpenAI wire format but publishes a deliberately thin catalog. Measured
// behaviour (2026-09-22, 35 entries):
//
//   - GET /models returns only id / object / owned_by / created. There is no
//     pricing, no context_length and no architecture, so the OpenRouter-derived
//     price rules (R2/R3) can never match. Free detection therefore needs the
//     source-level rule R6 (free_rules.assume_all_free) or an explicit
//     allowlist (R5).
//   - The model list is public: GET /models answers 200 without a credential.
//     The credential is only needed for inference.
//   - The list mixes non-chat entries into the chat list (two Qwen-Image-Edit
//     models at the time of measurement). Those are filtered out here rather
//     than inserted into the pool to fail every probe.
//   - /models/{id}/endpoints and /key do not exist (both 404), so the free L1
//     probe is unavailable and every probe spends quota, and the credential
//     cannot be verified without spending quota.
//
// The adapter therefore filters non-chat entries, and reports a SourceCheck
// that is honest about what it could not verify.
type modelScopeProvider struct {
	client  *Client
	exclude []string
}

// modelScopeDefaultExclude are the non-chat markers seen in the live catalog.
// Operators can add more through free_rules.exclude_id_patterns; they cannot
// remove these, because a chat model never carries one of these markers.
var modelScopeDefaultExclude = []string{
	"embedding",
	"-image",
	"image-",
	"rerank",
	"voice",
	"-tts",
	"-asr",
}

func newModelScopeProvider(client *Client, exclude []string) *modelScopeProvider {
	return &modelScopeProvider{
		client:  client,
		exclude: append(append([]string{}, modelScopeDefaultExclude...), exclude...),
	}
}

func (p *modelScopeProvider) Name() string { return "modelscope" }

// ListModels returns the chat models of the catalog.
//
// Note that ModelScope also over-reports inside the chat list: models such as
// MiniMax/MiniMax-M3 appear here but answer "no provider supported" at request
// time. That is what probing is for (FR-3), so it is not filtered here.
func (p *modelScopeProvider) ListModels(ctx context.Context) ([]Model, error) {
	models, err := p.client.ListModels(ctx)
	if err != nil {
		return nil, err
	}
	return filterModels(models, p.exclude), nil
}

// SelfCheck lists the catalog. It cannot verify the credential, because the
// catalog is public and the only credential-verifying call would be a paid
// completion (FR-3.2: never spend quota to test a key).
func (p *modelScopeProvider) SelfCheck(ctx context.Context) (SourceCheck, error) {
	models, err := p.client.ListModels(ctx)
	if err != nil {
		return SourceCheck{}, err
	}
	usable := filterModels(models, p.exclude)
	return SourceCheck{
		OK:                 true,
		CatalogModels:      len(models),
		UsableModels:       len(usable),
		CredentialVerified: false,
		Detail: "catalog is public; the credential is not verified until the first " +
			"probe or request",
	}, nil
}

// filterModels drops entries whose id contains any pattern (case-insensitive).
// A shared helper so every adapter applies the same rule.
func filterModels(models []Model, patterns []string) []Model {
	if len(patterns) == 0 {
		return models
	}
	out := make([]Model, 0, len(models))
	for _, m := range models {
		if matchesAnySubstring(m.ID, patterns) {
			continue
		}
		out = append(out, m)
	}
	return out
}

func matchesAnySubstring(s string, patterns []string) bool {
	if len(patterns) == 0 {
		return false
	}
	lower := strings.ToLower(s)
	for _, p := range patterns {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.Contains(lower, strings.ToLower(p)) {
			return true
		}
	}
	return false
}
