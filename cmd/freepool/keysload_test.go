package main

import (
	"errors"
	"strings"
	"testing"
)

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
