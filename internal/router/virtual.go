package router

import "strings"

// Virtual models are the built-in routing names: instead of naming a real model,
// a client hands the gateway a policy and the gateway picks the entry (FR-4.7).
//
// They live in one place on purpose. The same vocabulary is used to interpret an
// incoming request and to advertise choices on GET /v1/models; two copies would
// drift, and the drift would be silent — the gateway would happily accept a name
// it does not advertise, or advertise a name it cannot route. Both failure modes
// look like "the client is broken".
const (
	// VirtualAuto applies the configured default policy, which is
	// newest-available-free-first (FR-5.1).
	VirtualAuto = "auto"
	// VirtualFree restricts candidates to free models, preferring the newest.
	VirtualFree = "free"
	// VirtualNewest is the newest-first policy spelled out.
	VirtualNewest = "free:newest"
)

// VirtualModel describes one built-in routing name.
type VirtualModel struct {
	// ID is the name a client sends and receives in the model list.
	ID string
	// Description is shown by clients that display model descriptions. Without
	// it an agent user sees a bare "auto" and has to guess what it resolves to.
	Description string
}

// VirtualModels returns the built-in virtual models in the order they should be
// advertised: the default policy first, then the two spellings that pin it down.
//
// The list is a copy, so a caller cannot mutate the package-level table.
func VirtualModels() []VirtualModel {
	return []VirtualModel{
		{
			ID:          VirtualAuto,
			Description: "gateway default: newest available free model (auto-selected per request)",
		},
		{
			ID:          VirtualNewest,
			Description: "newest available free model",
		},
		{
			ID:          VirtualFree,
			Description: "any available free model, newest preferred",
		},
	}
}

// IsVirtual reports whether name is handled as a virtual model.
//
// The empty name counts: a client that omits "model" gets the default policy,
// which is the same thing "auto" asks for explicitly. It is not advertised in
// the model list, because a client cannot select a name it does not send.
func IsVirtual(name string) bool {
	switch strings.TrimSpace(name) {
	case "", VirtualAuto, VirtualFree, VirtualNewest:
		return true
	default:
		return false
	}
}
