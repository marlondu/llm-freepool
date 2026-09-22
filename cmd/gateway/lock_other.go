//go:build !unix

package main

// processAlive is a no-op on platforms without POSIX signals: the lock file is
// then advisory only, which keeps Windows builds working.
func processAlive(pid int) bool { return false }
