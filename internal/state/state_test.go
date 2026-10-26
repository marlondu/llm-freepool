package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"llm-api-gateway/internal/config"
	"llm-api-gateway/internal/pool"
	"llm-api-gateway/internal/probe"
	"llm-api-gateway/internal/store"
)

// samplePool builds a snapshot with the fields that actually make a pool entry
// fat: probe history and latency samples. A fixture without them would make the
// round-trip tests pass while proving nothing about the real file.
func samplePool() pool.StateData {
	now := time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC)
	entries := make([]pool.Entry, 0, 3)
	for i, id := range []string{"openrouter/a:free", "openrouter/b:free", "openrouter/c:free"} {
		e := pool.Entry{
			ID:            "openrouter::" + id,
			Source:        pool.Source{ID: "openrouter", Name: "OpenRouter", BaseURL: "https://x/v1"},
			ModelID:       id,
			IsFree:        true,
			FreeEvidence:  "R1:id_endswith_free",
			ContextLength: 128000,
			Created:       int64(1780000000 + i),
			State:         pool.StateAvailable,
			Health: pool.Health{
				Probes:      3,
				LastProbeAt: now,
				LastVerdict: pool.VerdictPass,
				History: []pool.ProbeRecord{
					{At: now, Level: "L1", Verdict: pool.VerdictPass, LatencyMS: int64(120 + i), HTTPStatus: 200},
					{At: now.Add(-time.Hour), Level: "L2", Verdict: pool.VerdictPass, LatencyMS: int64(240 + i),
						HTTPStatus: 200, Evidence: "R1:id_endswith_free"},
				},
			},
			Stats: pool.Stats{
				WindowStart:     now,
				Calls:           7,
				Success:         6,
				Failures:        1,
				RecentLatencyMS: []int32{180, 190, 205, 210},
				RecentTTFTMS:    []int32{90, 95},
			},
			Breaker:   pool.Breaker{State: "closed", Opens: 1, Cooldown: 2 * time.Minute},
			FirstSeen: now,
			UpdatedAt: now,
		}
		entries = append(entries, e)
	}
	return pool.StateData{SchemaVersion: 1, SavedAt: now, Entries: entries}
}

// TestFilesRoundTripsPoolThroughTheInterface is the core of T1: the file-backed
// implementation must be indistinguishable from writing the file directly, so
// callers cannot tell which layer they are using.
func TestFilesRoundTripsPoolThroughTheInterface(t *testing.T) {
	dir := t.TempDir()
	f := NewFiles(dir)

	want := samplePool()
	if err := f.SavePool(want); err != nil {
		t.Fatalf("SavePool: %v", err)
	}
	got, err := f.LoadPool()
	if err != nil {
		t.Fatalf("LoadPool: %v", err)
	}
	if got.SchemaVersion != want.SchemaVersion || len(got.Entries) != len(want.Entries) {
		t.Fatalf("loaded %d entries, want %d", len(got.Entries), len(want.Entries))
	}
	a, _ := json.Marshal(got)
	b, _ := json.Marshal(want)
	if !bytes.Equal(a, b) {
		t.Fatalf("round trip changed the data:\n got %s\nwant %s", a, b)
	}
}

// TestSaveLoadIsByteStable proves the compact encoding is deterministic: saving
// the same snapshot twice must produce identical bytes, otherwise every write
// would look like a change to anything watching the file (and the backup
// rotation would fill with no-op copies).
func TestSaveLoadIsByteStable(t *testing.T) {
	dir := t.TempDir()
	f := NewFiles(dir)
	want := samplePool()

	if err := f.SavePool(want); err != nil {
		t.Fatalf("SavePool: %v", err)
	}
	first, err := os.ReadFile(f.Path(FilePool))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	loaded, err := f.LoadPool()
	if err != nil {
		t.Fatalf("LoadPool: %v", err)
	}
	if err := f.SavePool(loaded); err != nil {
		t.Fatalf("second SavePool: %v", err)
	}
	second, err := os.ReadFile(f.Path(FilePool))
	if err != nil {
		t.Fatalf("read again: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatalf("bytes differ between saves (%d vs %d)", len(first), len(second))
	}
}

// TestStateFilesAreCompact pins T2 at the layer that decides it. Machine-written
// state must not carry indentation; the human-edited config must.
func TestStateFilesAreCompact(t *testing.T) {
	dir := t.TempDir()
	f := NewFiles(dir)

	if err := f.SavePool(samplePool()); err != nil {
		t.Fatalf("SavePool: %v", err)
	}
	raw, err := os.ReadFile(f.Path(FilePool))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if bytes.Contains(raw, []byte("\n  ")) {
		t.Error("pool.json is indented; machine-written state must be compact")
	}
	if !bytes.HasSuffix(raw, []byte("\n")) {
		t.Error("state file should end with a newline")
	}
	// One line plus the trailing newline: that is the whole point.
	if n := bytes.Count(raw, []byte("\n")); n != 1 {
		t.Errorf("pool.json has %d newlines, want 1 (compact single line)", n)
	}
}

// TestConfigFileStaysIndented protects the operator who edits it by hand.
func TestConfigFileStaysIndented(t *testing.T) {
	dir := t.TempDir()
	f := NewFiles(dir)
	cfg := config.Default()
	cfg.Sources = []config.Source{{ID: "openrouter", Type: config.TypeOpenRouter, BaseURL: "https://x/v1"}}

	if err := f.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	raw, err := os.ReadFile(f.ConfigPath())
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Contains(raw, []byte("\n  ")) {
		t.Error("config.json lost its indentation; it is edited by hand")
	}
}

// TestSaveConfigRefusesInvalidConfig keeps FR-12.6 in force through the new
// seam: the admin API writes this file at runtime, and a bad edit must not be
// able to poison the next start.
func TestSaveConfigRefusesInvalidConfig(t *testing.T) {
	dir := t.TempDir()
	f := NewFiles(dir)
	bad := config.Default()
	bad.Sources = nil // no sources is invalid

	err := f.SaveConfig(bad)
	if err == nil {
		t.Fatal("an invalid configuration was persisted")
	}
	if !strings.Contains(err.Error(), "invalid") {
		t.Errorf("error should say what is wrong, got: %v", err)
	}
	if _, statErr := os.Stat(f.ConfigPath()); statErr == nil {
		t.Error("a config file was written despite the refusal")
	}
}

// TestConfigPathHonoursTheCallersPath guards the trap this abstraction could
// introduce: the gateway is started with -config, and that path may point
// outside the state directory. A store that assumed the state directory would
// write a second, unintended configuration file.
func TestConfigPathHonoursTheCallersPath(t *testing.T) {
	stateDir := t.TempDir()
	elsewhere := filepath.Join(t.TempDir(), "somewhere.json")
	f := NewFiles(stateDir).WithConfigPath(elsewhere)

	if f.ConfigPath() != elsewhere {
		t.Fatalf("ConfigPath() = %q, want the caller's path %q", f.ConfigPath(), elsewhere)
	}
	cfg := config.Default()
	cfg.Sources = []config.Source{{ID: "openrouter", Type: config.TypeOpenRouter, BaseURL: "https://x/v1"}}
	if err := f.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	if _, err := os.Stat(elsewhere); err != nil {
		t.Fatalf("config not written to the requested path: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, FileConfig)); err == nil {
		t.Error("a second config file appeared in the state directory")
	}
}

// TestLoadPoolReportsMissingFile distinguishes "first run" from "damaged",
// because the gateway logs them differently: one is information, the other is a
// warning (FR-12.6, never silently reset the pool).
func TestLoadPoolReportsMissingFile(t *testing.T) {
	f := NewFiles(t.TempDir())
	_, err := f.LoadPool()
	if !IsNotFound(err) {
		t.Fatalf("IsNotFound(%v) = false, want true on a fresh directory", err)
	}
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("err = %v, want it to wrap store.ErrNotFound", err)
	}
}

// TestDamagedPoolIsReportedButRecoverable documents the resilience contract the
// startup path depends on: a corrupt file must surface an error, and the loader
// must still return whatever a backup could provide.
func TestDamagedPoolIsReportedButRecoverable(t *testing.T) {
	dir := t.TempDir()
	f := NewFiles(dir)
	want := samplePool()
	if err := f.SavePool(want); err != nil {
		t.Fatalf("SavePool: %v", err)
	}
	// A second save creates the backup that recovery will use.
	if err := f.SavePool(want); err != nil {
		t.Fatalf("second SavePool: %v", err)
	}
	if err := os.WriteFile(f.Path(FilePool), []byte("{ this is not json"), 0o600); err != nil {
		t.Fatalf("corrupt the file: %v", err)
	}

	data, err := f.LoadPool()
	if err == nil {
		t.Fatal("a damaged pool must be reported, not silently accepted")
	}
	if IsNotFound(err) {
		t.Error("a damaged file is not the same as a missing one")
	}
	if len(data.Entries) == 0 {
		t.Error("recovery from the backup produced nothing; the gateway would start with an empty pool")
	}
}

// TestBudgetRoundTrips covers the second artifact, which exists to cap upstream
// spend (FR-3.2) — losing it would silently raise the budget after a restart.
func TestBudgetRoundTrips(t *testing.T) {
	dir := t.TempDir()
	f := NewFiles(dir)
	want := probe.BudgetData{SchemaVersion: 1, SavedAt: time.Now().UTC()}

	if err := f.SaveBudget(want); err != nil {
		t.Fatalf("SaveBudget: %v", err)
	}
	got, err := f.LoadBudget()
	if err != nil {
		t.Fatalf("LoadBudget: %v", err)
	}
	if got.SchemaVersion != want.SchemaVersion {
		t.Fatalf("schema = %d, want %d", got.SchemaVersion, want.SchemaVersion)
	}
	if _, err := os.Stat(f.Path(FileBudget)); err != nil {
		t.Fatalf("budget file missing: %v", err)
	}
}

// TestFilesPathIsInsideTheStateDir keeps path composition in one place, so no
// caller reinvents it and writes somewhere else by accident.
func TestFilesPathIsInsideTheStateDir(t *testing.T) {
	f := NewFiles("/var/lib/llm-api-gateway")
	for _, name := range []string{FilePool, FileBudget, FileKeys} {
		want := filepath.Join("/var/lib/llm-api-gateway", name)
		if got := f.Path(name); got != want {
			t.Errorf("Path(%q) = %q, want %q", name, got, want)
		}
	}
}
