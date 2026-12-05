package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The state directory is owned by whichever process is serving traffic. The
// CLI commands can also mutate it (discover, probe, keys), which is useful for
// maintenance but does not reach a running server: the server keeps its own
// in-memory pool and only writes state out. This lock file lets those commands
// detect a live owner and say so instead of silently doing nothing useful.

const lockFileName = "freepool.lock"

func lockPath(stateDir string) string { return filepath.Join(stateDir, lockFileName) }

// writeLock records the current process as the state owner.
func writeLock(stateDir string) error {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	content := fmt.Sprintf("%d\n%s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339))
	return os.WriteFile(lockPath(stateDir), []byte(content), 0o600)
}

// removeLock clears the lock if this process owns it.
func removeLock(stateDir string) {
	data, err := os.ReadFile(lockPath(stateDir))
	if err != nil {
		return
	}
	pid, _ := parseLock(data)
	if pid == os.Getpid() {
		_ = os.Remove(lockPath(stateDir))
	}
}

// readLock returns the PID recorded in the lock file.
func readLock(stateDir string) (int, bool) {
	data, err := os.ReadFile(lockPath(stateDir))
	if err != nil {
		return 0, false
	}
	return parseLock(data)
}

func parseLock(data []byte) (int, bool) {
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) == 0 {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(lines[0]))
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

// liveOwner reports the PID of another running gateway that owns this state
// directory, if there is one.
func liveOwner(stateDir string) (int, bool) {
	pid, ok := readLock(stateDir)
	if !ok || pid == os.Getpid() {
		return 0, false
	}
	if !processAlive(pid) {
		return 0, false
	}
	return pid, true
}

// warnIfStateBusy explains the CLI/server split when another gateway is live.
//
// Callers keep working: the change is written to disk, and the running server
// will pick it up on its next start. What must not happen is an operator
// believing a CLI probe changed live routing.
func warnIfStateBusy(stateDir string, log logger, action string) {
	pid, busy := liveOwner(stateDir)
	if !busy {
		return
	}
	log.Warn("another gateway is running with this state directory; this command changes only the files on disk",
		"action", action,
		"owner_pid", pid,
		"state_dir", stateDir,
		"instead", "use the admin API (POST /admin/api/models/probe, /admin/api/tasks/run) or the console, "+
			"which run inside the serving process")
}
