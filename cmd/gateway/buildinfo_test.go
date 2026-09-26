package main

import (
	"runtime"
	"strings"
	"testing"
)

// TestBuildVersionCarriesReleaseAndGoVersion keeps the deployed build
// identifiable: a binary copied to a server with no git checkout beside it must
// still say which release it is and which Go built it.
func TestBuildVersionCarriesReleaseAndGoVersion(t *testing.T) {
	old := version
	version = "9.9.9-test"
	t.Cleanup(func() { version = old })

	got := buildVersion()
	if !strings.HasPrefix(got, "9.9.9-test") {
		t.Fatalf("buildVersion() = %q, want it to start with the release name", got)
	}
	if !strings.Contains(got, runtime.Version()) {
		t.Fatalf("buildVersion() = %q, want it to contain %s", got, runtime.Version())
	}
}

// TestVCSRevisionIsWellFormed accepts both build shapes without failing either:
// inside a work tree a revision is expected, outside one (a release tarball) its
// absence is normal and must not be reported as an error.
func TestVCSRevisionIsWellFormed(t *testing.T) {
	rev, modified := vcsRevision()
	if rev == "" {
		t.Skip("built outside a VCS work tree; nothing to assert")
	}
	if len(rev) < 7 {
		t.Fatalf("vcs.revision = %q, too short to be a commit id", rev)
	}
	if strings.ContainsAny(rev, " \t\n") {
		t.Fatalf("vcs.revision = %q contains whitespace", rev)
	}
	_ = modified
}

// TestBuildVersionIsSingleLine matters because the value is recorded into
// /opt/llm-api-gateway/VERSION and parsed by humans and scripts alike.
func TestBuildVersionIsSingleLine(t *testing.T) {
	if strings.ContainsAny(buildVersion(), "\n\r") {
		t.Fatalf("buildVersion() must be one line, got %q", buildVersion())
	}
}
