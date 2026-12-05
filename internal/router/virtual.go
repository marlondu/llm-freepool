package router

import "strings"

// The gateway's retired virtual-model names.
//
// Earlier builds advertised `free` and `free:newest` next to `auto`. They were
// **not** different policies: the router returned the same candidate set for all
// three, and the free-only filter came from the configuration (Policy.OnlyFree),
// never from the requested name. FR-4.7 claimed `free` meant "only free and
// available" and that distinction was never implemented. Collapsing them into
// `auto` states what the code actually did.
//
// The names are kept as data rather than deleted outright because a client that
// has one configured is not broken by anything the gateway did — it needs to be
// told, and "no such model" would read as a typo rather than as a rename. See
// internal/gateway/selector.go for the error this produces.
var removedVirtualNames = map[string]string{
	"free":        DefaultPolicyName,
	"free:newest": DefaultPolicyName,
}

// RemovedVirtual reports whether name was a virtual model in an earlier build and
// returns what to use instead.
//
// This is separate from policy resolution on purpose: a removed name must produce
// an error naming its replacement, while a live policy name routes.
func RemovedVirtual(name string) (replacement string, removed bool) {
	replacement, removed = removedVirtualNames[strings.TrimSpace(name)]
	return replacement, removed
}
