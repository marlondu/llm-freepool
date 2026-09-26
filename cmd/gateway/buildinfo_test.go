package main

import (
	"errors"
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

// TestKeysLoadErrorIsActionable pins the operator-facing text of a fatal
// credential-store failure.
//
// This message exists because of a real incident: an unreadable keys.json made
// the unit crash-loop seven times, and store.Load's own text ("recovered from
// ...") reads like success immediately before a non-zero exit. A message that
// does not say what to do costs an operator a debugging session.
func TestKeysLoadErrorIsActionable(t *testing.T) {
	sentinel := errors.New("store: keys.json was unreadable (permission denied); recovered from keys-old.json")
	err := keysLoadError(sentinel, t.TempDir())
	msg := err.Error()

	for _, want := range []string{
		"permission denied",   // the underlying cause is preserved
		"refusing to start",   // the decision is stated
		"rolled-back key set", // why it is fatal rather than degraded
		"chown",               // a concrete remedy
		"systemctl restart",   // and how to resume
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error message is missing %q:\n%s", want, msg)
		}
	}
	// Multi-line guidance must survive, and the first line must still lead with
	// the cause so `journalctl | grep` finds it.
	if !strings.HasPrefix(msg, "load api keys: ") {
		t.Errorf("message must start with the cause, got:\n%s", msg)
	}
	if !errors.Is(err, sentinel) {
		t.Errorf("the cause must stay inspectable with errors.Is, got %v", err)
	}
}
