// Package store persists gateway state as JSON files.
//
// Writes are atomic (temp file + fsync + rename) and every overwrite first
// keeps a timestamped backup, so a crash or a bad edit can never leave a
// half-written pool behind (FR-12.2, FR-12.3, NFR-2).
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

var (
	// ErrNotFound means there is no state file yet (a normal first run).
	ErrNotFound = errors.New("store: state file not found")
	// ErrCorrupt means neither the state file nor any backup could be decoded.
	ErrCorrupt = errors.New("store: state file and backups are unreadable")
)

// DefaultBackups is how many timestamped backups to keep per file.
const DefaultBackups = 7

// backupsDirName is the directory rotated copies are written to.
const backupsDirName = "backups"

// stateRoot returns the directory whose ownership a state artifact must adopt:
// the state directory itself, or its parent when the artifact is a rotated copy
// living in backups/.
func stateRoot(path string) string {
	dir := filepath.Dir(path)
	if filepath.Base(dir) == backupsDirName {
		return filepath.Dir(dir)
	}
	return dir
}

// adoptOwner makes an already-written file or directory owned by the owner of
// the state root, so that the outcome depends on where the artifact lives
// rather than on which uid ran the command.
//
// Permission errors are deliberately ignored. The case that matters is root (or
// the owner) writing into another account's state directory, and that is exactly
// the case where chown succeeds. A non-root stranger simply keeps its own
// ownership, which is the best outcome available to it.
func adoptOwner(path, statePath string) {
	info, err := os.Stat(stateRoot(statePath))
	if err != nil {
		return
	}
	uid, gid, ok := dirOwner(info)
	if !ok {
		return
	}
	_ = os.Chown(path, uid, gid)
}

// Save writes v to path atomically, keeping up to backups previous versions.
//
// The sequence is: marshal -> write temp -> fsync -> rotate -> rename -> fsync
// dir. Nothing touches path until the new content is safely on disk.
//
// The new file (and its rotated copies) adopt the ownership of the state
// directory, so a CLI run as root cannot take the state away from the service
// account that needs to read it.
//
// The encoding is compact (no indentation). State files are rewritten in full
// whenever anything in them changes, and measurement on a live deployment showed
// roughly 40% of every write was indentation whitespace — a 68,861 B pool.json
// in which roughly half the bytes carried no data. Use SaveIndented for the
// files a human reads and edits.
func Save[T any](path string, v T, backups int) error {
	return save(path, v, backups, false)
}

// SaveIndented is Save with the pretty encoding, for files people read and edit
// directly (currently only config.json). The asymmetry is deliberate: machine
// written state is written often and read by machines, so its bytes are spent on
// data; the configuration is written rarely and read by a human with an editor,
// so its bytes are spent on legibility.
func SaveIndented[T any](path string, v T, backups int) error {
	return save(path, v, backups, true)
}

func save[T any](path string, v T, backups int, indent bool) error {
	var (
		data []byte
		err  error
	)
	if indent {
		data, err = json.MarshalIndent(v, "", "  ")
	} else {
		data, err = json.Marshal(v)
	}
	if err != nil {
		return fmt.Errorf("store: marshal: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("store: create dir: %w", err)
	}

	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("store: temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		// Best effort: if anything failed the temp file is still around.
		_ = os.Remove(tmpName)
	}()

	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("store: chmod temp: %w", err)
	}
	// Hand the file to the state directory's owner.
	//
	// Why: the gateway's state directory belongs to the service account
	// (llm-freepool), but operators also run the CLI as root — for example
	// `sudo freepool keys -action create`. Without this, the CLI's atomic write
	// produces a root-owned keys.json, the running service can no longer read
	// it, and every client key silently stops working while the service falls
	// back to a stale backup. That was observed on a real deployment: revoked
	// keys could be resurrected from the backup. Inheriting the directory's
	// ownership makes the outcome depend on where the file lives rather than on
	// who happened to run the command.
	//
	// A failure here is not fatal: a non-root writer that is not the directory's
	// owner simply keeps its own ownership, which is the best available outcome.
	adoptOwner(tmpName, path)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("store: write temp: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("store: fsync temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("store: close temp: %w", err)
	}

	if backups > 0 {
		if err := rotate(path, backups); err != nil {
			return err
		}
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("store: rename: %w", err)
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// Load reads path into v.
//
// On a missing file it returns ErrNotFound with v untouched. On a corrupt file
// it tries the newest backups, filling v and returning the underlying error so
// the caller can log that a recovery happened; if nothing decodes it returns
// ErrCorrupt.
func Load[T any](path string, v *T) error {
	primaryErr := loadFile(path, v)
	if primaryErr == nil {
		return nil
	}
	if errors.Is(primaryErr, ErrNotFound) {
		return primaryErr
	}

	for _, candidate := range backupsNewestFirst(path) {
		if err := loadFile(candidate, v); err == nil {
			return fmt.Errorf("store: %s was unreadable (%v); recovered from %s",
				filepath.Base(path), primaryErr, filepath.Base(candidate))
		}
	}
	return fmt.Errorf("%w: %v", ErrCorrupt, primaryErr)
}

func loadFile[T any](path string, v *T) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrNotFound
		}
		return fmt.Errorf("store: read %s: %w", filepath.Base(path), err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("store: decode %s: %w", filepath.Base(path), err)
	}
	return nil
}

// rotate copies the current file into backups/ and prunes old ones.
func rotate(path string, keep int) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil // nothing to back up yet
		}
		return fmt.Errorf("store: read for backup: %w", err)
	}

	dir := filepath.Join(filepath.Dir(path), backupsDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("store: create backup dir: %w", err)
	}
	// A root-run CLI must not leave a 0700 root-owned backups/ behind: the
	// service could then neither list it nor write its own rotation, which
	// would silently stop all state persistence. Adopt the state owner.
	adoptOwner(dir, path)

	base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	name := fmt.Sprintf("%s-%s.json", base, time.Now().UTC().Format("20060102T150405.000000000Z"))
	backupPath := filepath.Join(dir, name)
	if err := os.WriteFile(backupPath, data, 0o600); err != nil {
		return fmt.Errorf("store: write backup: %w", err)
	}
	adoptOwner(backupPath, path)

	backups, err := filepath.Glob(filepath.Join(dir, base+"-*.json"))
	if err != nil {
		return fmt.Errorf("store: list backups: %w", err)
	}
	if len(backups) <= keep {
		return nil
	}
	sort.Strings(backups) // names are timestamps, so lexical order is chronological
	for _, old := range backups[:len(backups)-keep] {
		if err := os.Remove(old); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("store: prune %s: %w", filepath.Base(old), err)
		}
	}
	return nil
}

func backupsNewestFirst(path string) []string {
	dir := filepath.Join(filepath.Dir(path), "backups")
	base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	backups, err := filepath.Glob(filepath.Join(dir, base+"-*.json"))
	if err != nil {
		return nil
	}
	sort.Sort(sort.Reverse(sort.StringSlice(backups)))
	return backups
}
