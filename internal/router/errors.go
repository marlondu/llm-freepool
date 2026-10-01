package router

import (
	"time"

	"llm-api-gateway/internal/pool"
)

// UnavailableKind says why a request for a specific model cannot be served.
//
// The kinds are ordered by how actionable they are for the caller, and the
// gateway maps each to its own HTTP status (see internal/gateway/server.go). The
// split exists because the three cases need different client behaviour and used
// to be indistinguishable: a request naming an unknown model, a quarantined one
// and one that lacks a required capability all returned HTTP 200 with some other
// model substituted.
type UnavailableKind int

const (
	// UnknownName: no entry with that ModelID exists. A client bug or a model the
	// upstream has retired.
	UnknownName UnavailableKind = iota
	// LacksCapability: the entry exists and is healthy, but does not satisfy what
	// this request needs (tools, vision, JSON mode, a minimum context length).
	LacksCapability
	// NotRoutable: the entry exists and is capable, but its state excludes it from
	// routing — quarantined, still unprobed, or manually disabled.
	NotRoutable
	// NameRemoved: the name was a virtual model in an earlier build and has been
	// folded into `auto`. Carries Replacement so the client can be told what to use.
	NameRemoved
)

// StateInfo is one source's view of a model the caller asked for by name.
//
// It exists because the answer is per-source: the same model can be quarantined
// on one upstream and fine on another, and collapsing that into one sentence is
// what made the previous behaviour hard to act on.
//
// The JSON tags are part of the wire contract. Without them Go would publish its
// own field names ("Source", "StateReason") to clients, and renaming a field here
// would silently rename it on the API.
type StateInfo struct {
	Source   string     `json:"source"`
	State    pool.State `json:"state"`
	Reason   string     `json:"reason,omitempty"`
	Disabled bool       `json:"disabled,omitempty"`
}

// UnavailableError is returned instead of a candidate list when a request names a
// specific model and that model cannot be served.
//
// It is returned rather than falling back to the scored order because the silent
// substitution is the problem being fixed: a client that asked for a tool-capable
// model and received one without tools got HTTP 200 and no signal at all.
type UnavailableError struct {
	Kind  UnavailableKind
	Model string

	// Missing lists the unsatisfied requirements, for LacksCapability. Values are
	// the wire names a client sent: "tools", "vision", "json", "context".
	Missing []string

	// States is the per-source breakdown, for NotRoutable.
	States []StateInfo

	// RetryAfter is set when the reason is expected to clear on its own (a
	// quarantined entry's backoff). Zero when retrying cannot help, such as a
	// manually disabled entry — the caller should not be told to wait.
	RetryAfter time.Duration

	// Replacement is the name to use instead, for NameRemoved.
	Replacement string
}

func (e *UnavailableError) Error() string {
	switch e.Kind {
	case NameRemoved:
		return "model name " + e.Model + " has been removed; use " + e.Replacement
	case UnknownName:
		return "no such model: " + e.Model
	case LacksCapability:
		return "model " + e.Model + " does not support: " + joinNames(e.Missing)
	default:
		return "model " + e.Model + " is not available"
	}
}

func joinNames(names []string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	}
	out := names[0]
	for _, n := range names[1 : len(names)-1] {
		out += ", " + n
	}
	return out + " and " + names[len(names)-1]
}
