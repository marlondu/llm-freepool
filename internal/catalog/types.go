// Package catalog fetches and normalizes a relay's model catalog.
//
// The wire shape mirrors OpenRouter's public catalog:
//
//	GET https://openrouter.ai/api/v1/models
//
// which is the primary source for free-model discovery (FR-2).
package catalog

// Model is one entry of a relay's model catalog.
type Model struct {
	ID                  string       `json:"id"`
	CanonicalSlug       string       `json:"canonical_slug"`
	Name                string       `json:"name"`
	Description         string       `json:"description"`
	Created             int64        `json:"created"`
	ContextLength       int          `json:"context_length"`
	Pricing             Pricing      `json:"pricing"`
	Architecture        Architecture `json:"architecture"`
	SupportedParameters []string     `json:"supported_parameters"`

	// HuggingFaceID is the upstream repository id for open-weight models
	// (OpenRouter sends "hugging_face_id"). It is the most reliable place to
	// find a parameter count: "...-120B-A12B-BF16" says 120B total / 12B active.
	HuggingFaceID string `json:"hugging_face_id"`
	// IsOpenWeight marks models whose weights are published. It is only a hint
	// (a closed model can still have a size in its name), never a filter.
	IsOpenWeight bool `json:"is_open_weight"`
}

// Pricing holds per-token prices as decimal strings, exactly as OpenRouter
// sends them ("0", "0.0000025", "-1" for dynamic pricing).
type Pricing struct {
	Prompt     string `json:"prompt"`
	Completion string `json:"completion"`
	Request    string `json:"request"`
	Image      string `json:"image"`
}

// Architecture describes input/output modalities.
type Architecture struct {
	Modality         string   `json:"modality"`
	InputModalities  []string `json:"input_modalities"`
	OutputModalities []string `json:"output_modalities"`
}

// Canonical returns the base model id with any variant suffix removed.
func (m Model) Canonical() string {
	if m.CanonicalSlug != "" {
		return m.CanonicalSlug
	}
	return m.ID
}

// SupportsTools reports whether the model advertises tool calling.
func (m Model) SupportsTools() bool {
	return has(m.SupportedParameters, "tools")
}

// SupportsJSON reports whether the model advertises structured output.
//
// Relays spell this differently ("response_format", "structured_outputs",
// "json_mode"), so all of them count (FR-6.1 response_format handling).
func (m Model) SupportsJSON() bool {
	for _, name := range []string{"response_format", "structured_outputs", "json_mode"} {
		if has(m.SupportedParameters, name) {
			return true
		}
	}
	return false
}

// SupportsVision reports whether the model accepts image input.
func (m Model) SupportsVision() bool {
	return has(m.Architecture.InputModalities, "image")
}

// SupportsTextOutput reports whether the model can produce text.
//
// Relays mix non-chat entries into the catalog (music/audio/image generators).
// Those carry zero prices too, so they pass the free rules and then occupy probe
// budget forever. A model that does not advertise text output is not a chat
// model and must not enter the pool. An empty modality list is treated as
// unknown rather than as "not text", because thin catalogs (ModelScope) omit it.
func (m Model) SupportsTextOutput() bool {
	outs := m.Architecture.OutputModalities
	if len(outs) == 0 {
		return true
	}
	return has(outs, "text")
}

func has(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

// response is the envelope returned by the catalog endpoint.
type response struct {
	Data []Model `json:"data"`
}
