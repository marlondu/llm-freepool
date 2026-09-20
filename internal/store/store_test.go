package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

type sample struct {
	SchemaVersion int      `json:"schema_version"`
	Names         []string `json:"names"`
}

func TestSaveLoadRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "pool.json")
	want := sample{SchemaVersion: 1, Names: []string{"a", "b"}}

	if err := Save(path, want, 3); err != nil {
		t.Fatalf("Save: %v", err)
	}
	var got sample
	if err := Load(path, &got); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.SchemaVersion != want.SchemaVersion || len(got.Names) != 2 {
		t.Fatalf("round trip = %+v, want %+v", got, want)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("state file mode = %o, want 600 (state may hold secrets)", perm)
	}
}

// TestLoadNotFound covers a first run with no state on disk.
func TestLoadNotFound(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pool.json")
	var got sample
	if err := Load(path, &got); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Load on empty dir = %v, want ErrNotFound", err)
	}
}

// TestAtomicOverwriteNeverTruncates checks the previous file survives a failed
// marshal, and that a normal save replaces it wholesale.
func TestAtomicOverwriteNeverTruncates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pool.json")
	if err := Save(path, sample{SchemaVersion: 1, Names: []string{"first"}}, 3); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// A value that cannot be marshalled must leave the old file intact.
	if err := Save(path, func() {}, 3); err == nil {
		t.Fatal("Save with unmarshalable value should fail")
	}
	var got sample
	if err := Load(path, &got); err != nil {
		t.Fatalf("Load after failed save: %v", err)
	}
	if len(got.Names) != 1 || got.Names[0] != "first" {
		t.Fatalf("state = %+v, want the pre-failure contents", got)
	}

	if err := Save(path, sample{SchemaVersion: 2, Names: []string{"second"}}, 3); err != nil {
		t.Fatalf("second Save: %v", err)
	}
	if err := Load(path, &got); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.SchemaVersion != 2 || got.Names[0] != "second" {
		t.Fatalf("state = %+v, want the new contents", got)
	}
}

// TestBackupRotationPrunes checks the keep limit is honoured.
func TestBackupRotationPrunes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pool.json")
	for i := 0; i < 6; i++ {
		if err := Save(path, sample{SchemaVersion: i}, 2); err != nil {
			t.Fatalf("Save %d: %v", i, err)
		}
	}
	backups, err := filepath.Glob(filepath.Join(dir, "backups", "pool-*.json"))
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	if len(backups) > 2 {
		t.Fatalf("kept %d backups, want <= 2", len(backups))
	}
	if len(backups) == 0 {
		t.Fatal("no backups were written")
	}
}

// TestCorruptPrimaryFallsBackToBackup is NFR-2: a damaged state file must not
// lose the pool.
func TestCorruptPrimaryFallsBackToBackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pool.json")
	if err := Save(path, sample{SchemaVersion: 1, Names: []string{"good"}}, 3); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// Second save creates a backup of the good contents.
	if err := Save(path, sample{SchemaVersion: 2, Names: []string{"newer"}}, 3); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// Corrupt the primary.
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("corrupt: %v", err)
	}

	var got sample
	err := Load(path, &got)
	if err == nil {
		t.Fatal("Load should report the recovered-from-backup condition")
	}
	if len(got.Names) != 1 || got.Names[0] != "good" {
		t.Fatalf("recovered state = %+v, want the backup contents", got)
	}
}

// TestCorruptEverythingReportsCorrupt makes sure silent data loss is impossible.
func TestCorruptEverythingReportsCorrupt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pool.json")
	if err := os.WriteFile(path, []byte("nonsense"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	var got sample
	if err := Load(path, &got); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Load = %v, want ErrCorrupt", err)
	}
}
