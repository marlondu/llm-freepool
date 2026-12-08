package main

import (
	"testing"

	"llm-freepool/internal/pool"
)

// TestPruneUnqualified pins the reconciliation contract: discovery deletes what
// the catalog no longer qualifies, but never something the operator marked.
func TestPruneUnqualified(t *testing.T) {
	p := pool.New()
	add := func(id, source, evidence string, manual pool.Manual) {
		p.Upsert(pool.Entry{
			ID: id, ModelID: id, Source: pool.Source{ID: source},
			FreeEvidence: evidence, Manual: manual,
		})
	}
	add("src::keep", "src", "R1:id_endswith_free", pool.Manual{})
	add("src::gone", "src", "R1:id_endswith_free", pool.Manual{})
	add("src::locked", "src", "R1:id_endswith_free", pool.Manual{Locked: true})
	add("src::pinned", "src", "R1:id_endswith_free", pool.Manual{Pinned: true})
	add("src::manual", "src", "manual", pool.Manual{})
	add("other::gone", "other", "R1:id_endswith_free", pool.Manual{})

	removed := pruneUnqualified(p, "src", map[string]bool{"src::keep": true})
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	for _, id := range []string{"src::keep", "src::locked", "src::pinned", "src::manual", "other::gone"} {
		if _, ok := p.Get(id); !ok {
			t.Errorf("%s was pruned but should have been kept", id)
		}
	}
	if _, ok := p.Get("src::gone"); ok {
		t.Error("src::gone should have been pruned")
	}
}
