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

// Save writes v to path atomically, keeping up to backups previous versions.
//
// The sequence is: marshal -> write temp -> fsync -> rotate -> rename -> fsync
// dir. Nothing touches path until the new content is safely on disk.
func Save[T any](path string, v T, backups int) error {
	data, err := json.MarshalIndent(v, "", "  ")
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

	dir := filepath.Join(filepath.Dir(path), "backups")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("store: create backup dir: %w", err)
	}

	base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	name := fmt.Sprintf("%s-%s.json", base, time.Now().UTC().Format("20060102T150405.000000000Z"))
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		return fmt.Errorf("store: write backup: %w", err)
	}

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
