package store

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

type payload struct {
	N int `json:"n"`
}

func fileOwner(t *testing.T, path string) (uid, gid int) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	uid, gid, ok := dirOwner(info)
	if !ok {
		t.Skip("platform does not expose file ownership")
	}
	return uid, gid
}

// TestSaveAdoptsStateDirectoryOwner reproduces the failure seen on a real
// deployment and pins the fix.
//
// Setup: the state directory belongs to the service account (llm-freepool), and
// an operator runs the CLI as root — `sudo freepool keys -action create`. Before
// the fix, the CLI's atomic write produced a root-owned keys.json, so the
// running service could no longer read its own key file, silently fell back to
// a stale backup, and every client got 401. The state directory's owner must
// win over the writer's uid.
//
// The test needs root to create a directory owned by a different uid.
func TestSaveAdoptsStateDirectoryOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to chown the state directory to another user")
	}
	// Pick an unprivileged uid that is not root and not us.
	const serviceUID, serviceGID = 4321, 4321

	state := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Chown(state, serviceUID, serviceGID); err != nil {
		t.Fatalf("chown state dir: %v", err)
	}

	// A root-run CLI writing the state, exactly as `sudo freepool keys create`.
	path := filepath.Join(state, "keys.json")
	if err := Save(path, payload{N: 1}, DefaultBackups); err != nil {
		t.Fatalf("Save: %v", err)
	}
	uid, gid := fileOwner(t, path)
	if uid != serviceUID || gid != serviceGID {
		t.Fatalf("keys.json owner = %d:%d, want the state directory owner %d:%d",
			uid, gid, serviceUID, serviceGID)
	}
	// A second save must also rotate, and the rotation must stay readable by
	// the service account: a root-owned 0600 backup is useless to it.
	if err := Save(path, payload{N: 2}, DefaultBackups); err != nil {
		t.Fatalf("second Save: %v", err)
	}
	backups, err := filepath.Glob(filepath.Join(state, backupsDirName, "keys-*.json"))
	if err != nil {
		t.Fatalf("glob backups: %v", err)
	}
	if len(backups) == 0 {
		t.Fatal("no backup was written")
	}
	binfo, err := os.Stat(backups[0])
	if err != nil {
		t.Fatalf("stat backup: %v", err)
	}
	buid, bgid, _ := dirOwner(binfo)
	if buid != serviceUID || bgid != serviceGID {
		t.Fatalf("backup owner = %d:%d, want %d:%d", buid, bgid, serviceUID, serviceGID)
	}
	// The backups directory itself must be traversable by the service account,
	// otherwise it can neither rotate nor fall back.
	dinfo, err := os.Stat(filepath.Join(state, backupsDirName))
	if err != nil {
		t.Fatalf("stat backups dir: %v", err)
	}
	duid, dgid, _ := dirOwner(dinfo)
	if duid != serviceUID || dgid != serviceGID {
		t.Fatalf("backups/ owner = %d:%d, want %d:%d", duid, dgid, serviceUID, serviceGID)
	}
	// And the service account must actually be able to read the state back.
	if _, err := os.ReadFile(path); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if st, ok := binfo.Sys().(*syscall.Stat_t); ok {
		if st.Mode&0o777 != 0o600 {
			t.Fatalf("backup mode = %o, want 600", st.Mode&0o777)
		}
	}
}

// TestSaveKeepsModeAndWorksUnprivileged guards the ordinary case: a normal user
// writing their own state directory is unaffected by the ownership adoption.
func TestSaveKeepsModeAndWorksUnprivileged(t *testing.T) {
	state := t.TempDir()
	path := filepath.Join(state, "pool.json")
	if err := Save(path, payload{N: 7}, DefaultBackups); err != nil {
		t.Fatalf("Save: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 600", info.Mode().Perm())
	}
	uid, gid := fileOwner(t, path)
	self := os.Getuid()
	selfGID := os.Getgid()
	if uid != self || gid != selfGID {
		t.Fatalf("owner = %d:%d, want the writer %d:%d", uid, gid, self, selfGID)
	}
	var got payload
	if err := Load(path, &got); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.N != 7 {
		t.Fatalf("round trip n = %d, want 7", got.N)
	}
}

// TestStateRootFindsTheOwningDirectory documents the rule: backups/ contents are
// owned by the state root, not by backups/ itself (which may have been created
// by whoever wrote first).
func TestStateRootFindsTheOwningDirectory(t *testing.T) {
	cases := []struct{ in, want string }{
		{"/var/lib/gw/pool.json", "/var/lib/gw"},
		{"/var/lib/gw/backups/pool-1.json", "/var/lib/gw"},
		{"/var/lib/gw/keys.json", "/var/lib/gw"},
		{"pool.json", "."},
	}
	for _, tc := range cases {
		if got := stateRoot(tc.in); got != tc.want {
			t.Errorf("stateRoot(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
