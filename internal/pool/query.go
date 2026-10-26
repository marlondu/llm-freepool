package pool

import "strings"

// ByModelID returns every entry whose ModelID equals modelID, in any state.
//
// The requested-model path needs to see entries the router would otherwise filter
// out: a client that asked for a specific model must be told *why* it cannot be
// served (quarantined, manually disabled, still unprobed), and that reason lives
// on the entry. `Candidates` cannot answer that — by the time it returns, those
// entries are gone, so "no such model" and "that model is quarantined" are
// indistinguishable.
//
// Matching is exact after TrimSpace, mirroring router.promoteRequested's former
// behaviour. `Canonical` is deliberately not consulted: it is not advertised in
// GET /v1/models, so a client cannot discover it, and honouring it would make
// "the same model name" ambiguous (a canonical slug matches both the `:free` and
// the non-`:free` entry).
//
// Cost is one scan under a read lock, which is what `Candidates` already does on
// every request. A `modelID -> []EntryID` index would be faster, but it would
// also have to be maintained by Upsert, Delete, Restore and RemoveSource — four
// write paths, and an index that silently drifts from the map it mirrors is worse
// than a linear scan over a few hundred entries.
func (p *Pool) ByModelID(modelID string) []Entry {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]Entry, 0, 2)
	for _, e := range p.entries {
		if e.ModelID == modelID {
			out = append(out, *e)
		}
	}
	return out
}
