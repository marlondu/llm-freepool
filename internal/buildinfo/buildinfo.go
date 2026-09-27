// Package buildinfo carries the identity of the running binary.
//
// It exists as its own leaf package so there is exactly one version value in the
// program. The alternative — a version per package, or a version constant in the
// HTTP layer next to the link-time stamp in main — drifts, and the drift is
// invisible until someone reads it during an incident. That already happened
// once: /readyz answered "0.4.0-m4" on a build stamped 4a1a20f, because a
// hardcoded constant had been left behind when the stamp was introduced.
//
// The wiring layer (cmd/gateway) injects Version into the servers so tests can
// substitute it; everything else reads Describe().
package buildinfo

import (
	"runtime"
	"runtime/debug"
	"strings"
)

// Version is the release name. Link-time override:
//
//	go build -ldflags "-X llm-api-gateway/internal/buildinfo.Version=$(git describe --tags --always --dirty)"
//
// The default is a placeholder so an unstamped build is visibly unstamped rather
// than silently claiming a release.
var Version = "0.5.0-dev"

// Describe renders a one-line, human-comparable build identity.
//
// A deployed gateway is often inspected weeks later, through a binary copied to
// a server with no git checkout next to it. "Which commit is this?" must be
// answerable from the binary alone, otherwise an incident review has to guess.
// Three pieces are combined:
//
//   - Version, the release name;
//   - the VCS revision Go embeds automatically for builds inside a work tree;
//   - whether that tree was dirty, because a dirty build is not reproducible
//     and should be visible rather than silently deployed.
func Describe() string {
	var b strings.Builder
	b.WriteString(Version)

	rev, modified := vcsRevision()
	if rev != "" {
		if len(rev) > 12 {
			rev = rev[:12]
		}
		b.WriteString(" (" + rev)
		if modified {
			b.WriteString(", dirty")
		}
		b.WriteString(")")
	}
	b.WriteString(" " + runtime.Version())
	return b.String()
}

// vcsRevision reads the revision Go stamps into the binary, and reports whether
// the source tree had uncommitted changes. Both are absent for builds outside a
// work tree (e.g. a release tarball), which is not an error.
func vcsRevision() (rev string, modified bool) {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "", false
	}
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			modified = s.Value == "true"
		}
	}
	return rev, modified
}
