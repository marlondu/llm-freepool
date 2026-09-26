package main

import (
	"runtime"
	"runtime/debug"
	"strings"
)

// buildVersion renders a one-line, human-comparable build identity.
//
// Why this exists: a deployed gateway is often inspected weeks later, through
// a binary copied to a server with no git checkout next to it. "Which commit
// is this?" must be answerable from the binary alone, otherwise an incident
// review has to guess. Three pieces are combined:
//
//   - version, the release name, overridable at link time via
//     -ldflags "-X main.version=..." (see the Makefile);
//   - the VCS revision Go embeds automatically for builds inside a work tree;
//   - whether that tree was dirty, because a dirty build is not reproducible
//     and should be visible rather than silently deployed.
func buildVersion() string {
	var b strings.Builder
	b.WriteString(version)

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

// vcsRevision reads the revision Go stamps into the binary, and reports
// whether the source tree had uncommitted changes. Both are absent for builds
// outside a work tree (e.g. a release tarball), which is not an error.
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
