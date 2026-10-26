package state

import (
	"time"

	"llm-api-gateway/internal/pool"
)

// FileStats holds the hot plane of the pool: the per-entry request statistics
// and breaker state, split out of pool.json (FR-13.2).
//
// Why a split rather than a smaller write of the same file: the request path is
// the most frequent mutator in the whole gateway — every outcome moves Stats and,
// on failure, may open the Breaker — while identity, capabilities, health and
// state change only during discovery, probing and operator actions. Rewriting
// the whole pool because one model recorded a latency sample cost about 50 KB per
// 30-second tick on the measured deployment, of which the changed entry was
// roughly 2 KB.
//
// Breaker lives here, with Stats, and not in the cold plane. It is computed
// directly from those statistics (Breaker.tripped(Stats, policy)), so putting the
// two on different planes would separate a value from the data it is derived
// from — and it would mean a breaker opened by a request was never persisted
// until something unrelated forced a cold write.
const FileStats = "stats.json"

// hotEntry is one entry's hot plane.
type hotEntry struct {
	Stats   pool.Stats   `json:"stats"`
	Breaker pool.Breaker `json:"breaker"`
}

// hotFile is the on-disk shape of stats.json.
type hotFile struct {
	SchemaVersion int                 `json:"schema_version"`
	SavedAt       time.Time           `json:"saved_at"`
	Entries       map[string]hotEntry `json:"entries"`
}

// splitPlanes projects a snapshot into its cold and hot halves.
//
// The cold half keeps the existing pool.StateData type with the hot fields
// zeroed, rather than declaring a second struct that would have to be kept in
// step field by field. TestSplitCoversEveryFieldOfEntry is the guard for that
// decision: it asserts the two projections carry exactly the field set of a full
// entry, so a field cannot be silently dropped by a future refactor.
func splitPlanes(data pool.StateData) (cold pool.StateData, hot hotFile) {
	cold = pool.StateData{SchemaVersion: data.SchemaVersion, SavedAt: data.SavedAt}
	hot = hotFile{SchemaVersion: data.SchemaVersion, SavedAt: data.SavedAt, Entries: make(map[string]hotEntry, len(data.Entries))}
	for _, e := range data.Entries {
		hot.Entries[e.ID] = hotEntry{Stats: e.Stats, Breaker: e.Breaker}
		coldEntry := e
		coldEntry.Stats = pool.Stats{}
		coldEntry.Breaker = pool.Breaker{}
		cold.Entries = append(cold.Entries, coldEntry)
	}
	return cold, hot
}

// mergePlanes rebuilds a snapshot from the two halves.
//
// Entries in the hot file that no longer exist in the cold plane are dropped:
// they are orphans from a deleted entry, and keeping them would make stats.json
// grow without bound across deletions.
func mergePlanes(cold pool.StateData, hot hotFile) pool.StateData {
	out := pool.StateData{SchemaVersion: cold.SchemaVersion, SavedAt: cold.SavedAt}
	out.Entries = make([]pool.Entry, 0, len(cold.Entries))
	for _, e := range cold.Entries {
		if h, ok := hot.Entries[e.ID]; ok {
			e.Stats = h.Stats
			e.Breaker = h.Breaker
		}
		out.Entries = append(out.Entries, e)
	}
	return out
}
