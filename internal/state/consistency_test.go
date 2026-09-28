package state

import (
	"os"
	"strings"
	"testing"
	"time"
)

// TestSavePoolWritesColdBeforeHot pins the ordering the whole crash-safety argument
// rests on, and which docs/DEPLOY.md states as a guarantee.
//
// It uses the real Files.SavePool rather than a test double: the ordering lives in
// the sequence of two store.Save calls, and a double would only prove that this
// test's own reimplementation of that sequence is in the right order.
//
// The technique: block the *hot* path, then call SavePool. If the cold plane is
// written first, pool.json exists afterwards and the returned error is the hot
// one. If the order were reversed, SavePool would have returned before touching
// the cold plane and pool.json would not exist at all.
//
// The order is not cosmetic. A crash between the two writes leaves the cold plane
// new and the hot plane old. The reverse would let a deleted or replaced model come
// back from its own statistics, and would mean statistics could outlive the
// identities they belong to.
func TestSavePoolWritesColdBeforeHot(t *testing.T) {
	dir := t.TempDir()
	f := NewFiles(dir)

	// A directory where stats.json belongs makes only the hot write fail.
	if err := os.Mkdir(f.Path(FileStats), 0o700); err != nil {
		t.Fatalf("block the hot path: %v", err)
	}
	err := f.SavePool(samplePool())
	if err == nil {
		t.Fatal("SavePool succeeded with an unwritable hot plane")
	}
	if !strings.Contains(err.Error(), "stats") && !strings.Contains(err.Error(), FileStats) {
		t.Logf("error text: %v", err)
	}
	// The decisive assertion: the cold plane was written before the hot one failed.
	if _, statErr := os.Stat(f.Path(FilePool)); statErr != nil {
		t.Fatalf("pool.json is absent after a failed hot write (err=%v); the cold plane is not written first", statErr)
	}
}

// TestSavePoolColdWriteFailurePreventsTheHotWrite is the other half: if the cold
// plane cannot be written, the hot plane must not be written either. Otherwise a
// failure would leave the two planes describing different pools with no record that
// it happened.
func TestSavePoolColdWriteFailurePreventsTheHotWrite(t *testing.T) {
	dir := t.TempDir()
	f := NewFiles(dir)
	data := samplePool()

	// Make the cold file unwritable by putting a directory where it belongs.
	if err := os.Mkdir(f.Path(FilePool), 0o700); err != nil {
		t.Fatalf("block the cold path: %v", err)
	}
	if err := f.SavePool(data); err == nil {
		t.Fatal("SavePool succeeded with an unwritable cold plane")
	}
	// The hot plane must not exist, because the cold write failed first.
	if _, err := os.Stat(f.Path(FileStats)); !os.IsNotExist(err) {
		t.Errorf("stats.json exists after a failed cold write (err=%v); the hot plane must not be written", err)
	}
}

// TestLoadPoolPrefersColdWhenHotIsNewer is the skew the design tolerates on
// purpose: the hot plane may legitimately be *newer* than the cold one, because a
// quiet tick writes only the hot plane. The identities always come from the cold
// plane; only the statistics come from the hot one.
func TestLoadPoolPrefersColdWhenHotIsNewer(t *testing.T) {
	dir := t.TempDir()
	f := NewFiles(dir)

	data := samplePool()
	if err := f.SavePool(data); err != nil {
		t.Fatalf("SavePool: %v", err)
	}
	// Move the cold file's clock backwards, making the hot plane demonstrably newer.
	if err := os.Chtimes(f.Path(FilePool), time.Now().Add(-time.Hour), time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("age the cold plane: %v", err)
	}

	got, err := f.LoadPool()
	if err != nil {
		t.Fatalf("LoadPool: %v", err)
	}
	if len(got.Entries) != len(data.Entries) {
		t.Fatalf("entries = %d, want %d from the cold plane", len(got.Entries), len(data.Entries))
	}
	// A stat skew must not disturb identity or state, which is what routes.
	for i, e := range got.Entries {
		if e.ID != data.Entries[i].ID || e.State != data.Entries[i].State {
			t.Fatalf("entry %d = %+v, want the cold plane's identity and state", i, e)
		}
	}
}

// TestNeitherPlaneCarriesAValidationStamp records a known gap rather than a
// guarantee: both planes carry SavedAt, and nothing compares them.
//
// The check is here so the gap is visible in code, not only in the documentation.
// If a future change starts validating the stamps, this test fails and the author
// has to decide whether the documented behaviour still holds.
func TestNeitherPlaneCarriesAValidationStamp(t *testing.T) {
	dir := t.TempDir()
	f := NewFiles(dir)
	data := samplePool()
	data.SavedAt = time.Now().Add(-72 * time.Hour)
	if err := f.SavePool(data); err != nil {
		t.Fatalf("SavePool: %v", err)
	}

	coldRaw, err := os.ReadFile(f.Path(FilePool))
	if err != nil {
		t.Fatalf("read cold: %v", err)
	}
	if !strings.Contains(string(coldRaw), `"saved_at"`) {
		t.Error("the cold plane no longer records saved_at; the skew documentation needs updating")
	}
	hotRaw, err := os.ReadFile(f.Path(FileStats))
	if err != nil {
		t.Fatalf("read hot: %v", err)
	}
	if !strings.Contains(string(hotRaw), `"saved_at"`) {
		t.Error("the hot plane no longer records saved_at; the skew documentation needs updating")
	}
	// Documented gap: there is no epoch, revision or checksum shared by the two,
	// so a skew cannot be detected, only tolerated. The assertion below is what
	// "tolerated" means: a wildly stale hot plane loads without complaint.
	if err := os.Chtimes(f.Path(FileStats), time.Now().Add(-72*time.Hour), time.Now().Add(-72*time.Hour)); err != nil {
		t.Fatalf("age the hot plane: %v", err)
	}
	if _, err := f.LoadPool(); err != nil {
		t.Errorf("LoadPool complained about a stale hot plane: %v", err)
	}
}
