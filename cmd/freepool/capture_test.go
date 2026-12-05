package main

import (
	"bytes"
	"io"
	"os"
	"testing"
)

// captureStdout redirects os.Stdout for the duration of a call and returns a function
// that restores it and yields whatever was written.
//
// It exists for the commands whose output is the thing under test. The accounts
// command is the case that makes it necessary: its -tsv mode is a contract with
// deploy/verify.sh, so a test has to be able to read exactly what the shell would.
func captureStdout(t *testing.T) func() string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	orig := os.Stdout
	os.Stdout = w

	var buf bytes.Buffer
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(&buf, r)
		close(done)
	}()

	return func() string {
		os.Stdout = orig
		_ = w.Close()
		<-done
		_ = r.Close()
		return buf.String()
	}
}
