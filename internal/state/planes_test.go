package state

import (
	"encoding/json"
	"os"
	"sort"
	"testing"

	"llm-api-gateway/internal/pool"
	"llm-api-gateway/internal/store"
)

func jsonKeys(t *testing.T, v any) map[string]bool {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	out := make(map[string]bool, len(m))
	for k := range m {
		out[k] = true
	}
	return out
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestSplitCoversEveryFieldOfEntry is the guard that makes the two-plane layout
// safe.
//
// The cold plane reuses pool.Entry with the hot fields zeroed, precisely so that
// no second struct has to be maintained. That is only safe while the union of the
// two projections carries exactly the field set of a complete entry. A field
// added to Entry and left in neither half would be dropped on every save, and the
// symptom would be an entry that quietly forgets something after a restart.
func TestSplitCoversEveryFieldOfEntry(t *testing.T) {
	full := samplePool().Entries[0]

	cold, hot := splitPlanes(pool.StateData{SchemaVersion: 1, Entries: []pool.Entry{full}})

	got := jsonKeys(t, cold.Entries[0])
	for k := range jsonKeys(t, hot.Entries[full.ID]) {
		got[k] = true
	}
	want := jsonKeys(t, full)

	if len(got) != len(want) {
		t.Fatalf("plane union has %d fields, entry has %d\nunion: %v\nentry: %v",
			len(got), len(want), sortedKeys(got), sortedKeys(want))
	}
	for k := range want {
		if !got[k] {
			t.Errorf("field %q is in neither plane", k)
		}
	}
}

// TestSplitAndMergeRoundTrip checks the projection is lossless, including the
// fields that are easy to lose: the latency samples and the breaker window.
func TestSplitAndMergeRoundTrip(t *testing.T) {
	want := samplePool()
	cold, hot := splitPlanes(want)
	got := mergePlanes(cold, hot)

	if len(got.Entries) != len(want.Entries) {
		t.Fatalf("entries = %d, want %d", len(got.Entries), len(want.Entries))
	}
	for i, w := range want.Entries {
		g := got.Entries[i]
		if g.ID != w.ID {
			t.Fatalf("entry order changed: %q at %d, want %q", g.ID, i, w.ID)
		}
		if g.Stats.Calls != w.Stats.Calls || g.Stats.Failures != w.Stats.Failures {
			t.Errorf("%s: stats = %+v, want %+v", w.ID, g.Stats, w.Stats)
		}
		if len(g.Stats.RecentLatencyMS) != len(w.Stats.RecentLatencyMS) {
			t.Errorf("%s: latency samples = %v, want %v", w.ID, g.Stats.RecentLatencyMS, w.Stats.RecentLatencyMS)
		}
		if g.Breaker != w.Breaker {
			t.Errorf("%s: breaker = %+v, want %+v", w.ID, g.Breaker, w.Breaker)
		}
		if g.State != w.State || g.FreeEvidence != w.FreeEvidence {
			t.Errorf("%s: cold fields lost (state %q/%q)", w.ID, g.State, w.State)
		}
		if len(g.Health.History) != len(w.Health.History) {
			t.Errorf("%s: probe history = %d records, want %d", w.ID, len(g.Health.History), len(w.Health.History))
		}
	}
}

// TestSavePoolStatsWritesOnlyTheHotPlane is the point of the task: a request
// must not cost a full pool rewrite.
func TestSavePoolStatsWritesOnlyTheHotPlane(t *testing.T) {
	dir := t.TempDir()
	f := NewFiles(dir)
	data := samplePool()

	if err := f.SavePool(data); err != nil {
		t.Fatalf("SavePool: %v", err)
	}
	poolBefore := size(t, f.Path(FilePool))
	statsBefore := size(t, f.Path(FileStats))
	if poolBefore <= statsBefore {
		t.Fatalf("test is meaningless: pool.json (%d B) should be the bigger file", poolBefore)
	}

	// One request lands on one entry.
	after := data
	after.Entries = append([]pool.Entry(nil), data.Entries...)
	after.Entries[0].Stats.Calls++
	after.Entries[0].Stats.RecentLatencyMS = append([]int32{200}, after.Entries[0].Stats.RecentLatencyMS...)

	if err := f.SavePoolStats(after); err != nil {
		t.Fatalf("SavePoolStats: %v", err)
	}

	if got := size(t, f.Path(FileStats)); got == 0 {
		t.Error("the hot plane was not written")
	}
	if got := size(t, f.Path(FilePool)); got != poolBefore {
		t.Errorf("pool.json changed (%d -> %d B) on a statistics-only write", poolBefore, got)
	}
	if got := size(t, f.Path(FileStats)); got == statsBefore {
		t.Error("stats.json did not change even though a statistic did")
	}

	// And the write must be readable, not just smaller.
	loaded, err := f.LoadPool()
	if err != nil {
		t.Fatalf("LoadPool: %v", err)
	}
	if loaded.Entries[0].Stats.Calls != after.Entries[0].Stats.Calls {
		t.Errorf("calls = %d, want %d", loaded.Entries[0].Stats.Calls, after.Entries[0].Stats.Calls)
	}
}

// TestLoadPoolReadsPreSplitState is the upgrade path: a state directory written
// before the split has statistics inline in pool.json and no stats.json. It must
// load with its statistics intact, with no migration step.
func TestLoadPoolReadsPreSplitState(t *testing.T) {
	dir := t.TempDir()
	f := NewFiles(dir)
	want := samplePool()

	// Write the old way: one file, statistics inline, and no stats.json.
	if err := store.SaveIndented(f.Path(FilePool), want, store.DefaultBackups); err != nil {
		t.Fatalf("seed pre-split state: %v", err)
	}
	if _, err := os.Stat(f.Path(FileStats)); err == nil {
		t.Fatal("test is meaningless: stats.json exists")
	}

	got, err := f.LoadPool()
	if err != nil {
		t.Fatalf("LoadPool: %v", err)
	}
	if len(got.Entries) != len(want.Entries) {
		t.Fatalf("entries = %d, want %d", len(got.Entries), len(want.Entries))
	}
	if got.Entries[0].Stats.Calls != want.Entries[0].Stats.Calls {
		t.Errorf("calls = %d, want %d — pre-split statistics were lost", got.Entries[0].Stats.Calls, want.Entries[0].Stats.Calls)
	}
	if got.Entries[0].Breaker.State != want.Entries[0].Breaker.State {
		t.Errorf("breaker = %q, want %q", got.Entries[0].Breaker.State, want.Entries[0].Breaker.State)
	}
	if got.Entries[0].State != want.Entries[0].State {
		t.Errorf("state = %q, want %q", got.Entries[0].State, want.Entries[0].State)
	}
}

// TestLoadPoolSurvivesAMissingHotPlane covers the crash-between-writes window of
// the very first save: the cold plane is there, the hot plane is not. The pool
// must load, because the parts that decide routing live in the cold plane.
func TestLoadPoolSurvivesAMissingHotPlane(t *testing.T) {
	dir := t.TempDir()
	f := NewFiles(dir)
	data := samplePool()

	cold, _ := splitPlanes(data)
	if err := store.Save(f.Path(FilePool), cold, store.DefaultBackups); err != nil {
		t.Fatalf("write cold plane only: %v", err)
	}

	got, err := f.LoadPool()
	if err != nil {
		t.Fatalf("LoadPool: %v", err)
	}
	if len(got.Entries) != len(data.Entries) {
		t.Fatalf("entries = %d, want %d", len(got.Entries), len(data.Entries))
	}
	if got.Entries[0].State != data.Entries[0].State {
		t.Errorf("state = %q, want %q: the cold plane must be authoritative", got.Entries[0].State, data.Entries[0].State)
	}
}

// TestLoadPoolKeepsThePoolWhenStatisticsAreDamaged is the resilience contract:
// a corrupt stats.json must cost statistics, not the pool.
func TestLoadPoolKeepsThePoolWhenStatisticsAreDamaged(t *testing.T) {
	dir := t.TempDir()
	f := NewFiles(dir)
	if err := f.SavePool(samplePool()); err != nil {
		t.Fatalf("SavePool: %v", err)
	}
	if err := os.WriteFile(f.Path(FileStats), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("corrupt: %v", err)
	}

	got, err := f.LoadPool()
	if err == nil {
		t.Error("a damaged hot plane should be reported, not silently ignored")
	}
	if len(got.Entries) == 0 {
		t.Fatal("the pool was lost because its statistics were damaged")
	}
	if got.Entries[0].State == "" {
		t.Error("the cold plane was not used")
	}
}

// TestMergeDropsOrphanedStatistics keeps stats.json from growing without bound:
// records whose entry no longer exists are discarded on the next write.
func TestMergeDropsOrphanedStatistics(t *testing.T) {
	data := samplePool()
	cold, hot := splitPlanes(data)
	hot.Entries["openrouter::deleted-model"] = hotEntry{}

	got := mergePlanes(cold, hot)
	if len(got.Entries) != len(data.Entries) {
		t.Fatalf("entries = %d, want %d", len(got.Entries), len(data.Entries))
	}
	for _, e := range got.Entries {
		if e.ID == "openrouter::deleted-model" {
			t.Fatal("an orphaned statistics record was resurrected as an entry")
		}
	}
}

// TestStatsFileIsCompact guards the encoding of the new artifact too.
func TestStatsFileIsCompact(t *testing.T) {
	dir := t.TempDir()
	f := NewFiles(dir)
	if err := f.SavePool(samplePool()); err != nil {
		t.Fatalf("SavePool: %v", err)
	}
	raw, err := os.ReadFile(f.Path(FileStats))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if n := countLines(raw); n != 1 {
		t.Errorf("stats.json has %d lines, want 1 (compact)", n)
	}
}

// TestFileNamesAreStable keeps the on-disk names in one place, since the verify
// script and operators both refer to them.
func TestFileNamesAreStable(t *testing.T) {
	want := map[string]string{
		FilePool:   "pool.json",
		FileBudget: "budget.json",
		FileKeys:   "keys.json",
		FileConfig: "config.json",
		FileStats:  "stats.json",
	}
	for got, expected := range want {
		if got != expected {
			t.Errorf("file name = %q, want %q (renaming it would orphan every state directory)", got, expected)
		}
	}
}

func size(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return info.Size()
}

func countLines(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	n := 0
	for _, c := range b {
		if c == '\n' {
			n++
		}
	}
	return n
}
