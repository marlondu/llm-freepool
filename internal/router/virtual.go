package router

import "strings"

// The gateway's virtual-model vocabulary.
//
// There is exactly one name, `auto`, and it means "apply the configured default
// policy" — newest available free model first (FR-5.1). An empty name counts as
// the same thing, because a client that omits `model` is asking for the default.
//
// Earlier builds also advertised `free` and `free:newest`. They were **not**
// different policies: IsVirtual returned the same candidate set for all three, and
// the free-only filter came from the *configuration* (Policy.OnlyFree), never from
// the requested name. FR-4.7 claimed `free` meant "only free and available" and
// that distinction was never implemented. Collapsing the three names into one
// states what the code actually did, and leaves clients one unambiguous way to ask
// for routing.
const VirtualAuto = "auto"

// removedVirtualNames maps a name that used to be virtual to its replacement.
//
// They are kept as data rather than deleted outright because a client that had
// `free` or `free:newest` configured is not broken by anything the gateway did —
// it needs to be told, and "no such model" would read as a typo rather than as a
// rename. See internal/gateway/server.go for the error this produces.
var removedVirtualNames = map[string]string{
	"free":        VirtualAuto,
	"free:newest": VirtualAuto,
}

// VirtualModel describes one built-in routing name.
type VirtualModel struct {
	// ID is the name a client sends and receives in the model list.
	ID string
	// Description is shown by clients that display model descriptions. Without
	// it an agent user sees a bare "auto" and has to guess what it resolves to.
	Description string
}

// VirtualModels returns the built-in virtual models in the order they should be
// advertised.
//
// The list is a copy, so a caller cannot mutate the package-level table.
func VirtualModels() []VirtualModel {
	return []VirtualModel{
		{
			ID:          VirtualAuto,
			Description: "gateway default: newest available free model, auto-selected per request",
		},
	}
}

// IsVirtual reports whether name is handled as a virtual model.
//
// The empty name counts: a client that omits "model" gets the default policy,
// which is the same thing "auto" asks for explicitly. It is not advertised in
// the model list, because a client cannot select a name it does not send.
func IsVirtual(name string) bool {
	return strings.TrimSpace(name) == "" || strings.TrimSpace(name) == VirtualAuto
}

// RemovedVirtual reports whether name was a virtual model in an earlier build and
// returns what to use instead.
//
// This is separate from IsVirtual on purpose: a removed name must produce an error
// naming its replacement, while a virtual name routes.
func RemovedVirtual(name string) (replacement string, removed bool) {
	replacement, removed = removedVirtualNames[strings.TrimSpace(name)]
	return replacement, removed
}
