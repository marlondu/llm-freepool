//go:build unix

package main

import "syscall"

// processAlive reports whether a PID exists and we may signal it.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	// Signal 0 performs error checking without sending anything.
	return syscall.Kill(pid, 0) == nil
}
