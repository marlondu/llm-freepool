package pool

import "testing"

func mk(id string, created int64, free bool, state State) Entry {
	return Entry{
		ID:            "src::" + id,
		Source:        Source{ID: "src"},
		ModelID:       id,
		Canonical:     id,
		IsFree:        free,
		Created:       created,
		ContextLength: 8192,
		State:         state,
	}
}

func ids(entries []Entry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.ModelID
	}
	return out
}

// TestCandidatesNewestFirst is the core of FR-5.1: newest model wins.
func TestCandidatesNewestFirst(t *testing.T) {
	p := New()
	p.Upsert(mk("old", 1000, true, StateAvailable))
	p.Upsert(mk("newest", 3000, true, StateAvailable))
	p.Upsert(mk("middle", 2000, true, StateAvailable))

	got := ids(p.Candidates(SelectOptions{}))
	want := []string{"newest", "middle", "old"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Candidates() = %v, want %v", got, want)
		}
	}
}

// TestCandidatesExcludesUnverified is FR-5.1 rule 5: a brand-new model that has
// not been probed must not be routed to.
func TestCandidatesExcludesUnverified(t *testing.T) {
	p := New()
	p.Upsert(mk("verified", 1000, true, StateAvailable))
	p.Upsert(mk("unprobed-newest", 9999, true, StateCandidate))
	p.Upsert(mk("quarantined", 9998, true, StateQuarantined))

	got := ids(p.Candidates(SelectOptions{}))
	if len(got) != 1 || got[0] != "verified" {
		t.Fatalf("Candidates() = %v, want only [verified]", got)
	}

	got = ids(p.Candidates(SelectOptions{IncludeUnverified: true}))
	if len(got) != 3 || got[0] != "unprobed-newest" {
		t.Fatalf("with IncludeUnverified Candidates() = %v, want 3 entries, newest first", got)
	}
}

func TestCandidatesFilters(t *testing.T) {
	p := New()
	paid := mk("paid", 3000, false, StateAvailable)
	free := mk("free", 2000, true, StateAvailable)
	tools := mk("tools", 1000, true, StateAvailable)
	tools.Tools = true
	vision := mk("vision", 900, true, StateAvailable)
	vision.Vision = true
	small := mk("small", 800, true, StateAvailable)
	small.ContextLength = 4096
	disabled := mk("disabled", 9999, true, StateAvailable)
	disabled.Manual.Disabled = true

	for _, e := range []Entry{paid, free, tools, vision, small, disabled} {
		p.Upsert(e)
	}

	if got := ids(p.Candidates(SelectOptions{OnlyFree: true})); len(got) != 4 {
		t.Errorf("OnlyFree = %v, want 4 free entries (disabled excluded)", got)
	}
	if got := ids(p.Candidates(SelectOptions{NeedTools: true})); len(got) != 1 || got[0] != "tools" {
		t.Errorf("NeedTools = %v, want [tools]", got)
	}
	if got := ids(p.Candidates(SelectOptions{NeedVision: true})); len(got) != 1 || got[0] != "vision" {
		t.Errorf("NeedVision = %v, want [vision]", got)
	}
	got := ids(p.Candidates(SelectOptions{MinContext: 8000}))
	for _, id := range got {
		if id == "small" {
			t.Errorf("MinContext let %q through: %v", id, got)
		}
	}
	for _, id := range got {
		if id == "disabled" {
			t.Errorf("disabled entry was routed: %v", got)
		}
	}
}

// TestUpsertPreservesState guards against a catalog refresh resetting health.
func TestUpsertPreservesState(t *testing.T) {
	p := New()
	e := mk("m", 1000, true, StateCandidate)
	if inserted := p.Upsert(e); !inserted {
		t.Fatal("first Upsert should report an insert")
	}
	p.SetState(e.ID, StateAvailable, "probe pass")

	refresh := mk("m", 1000, true, StateCandidate)
	refresh.ContextLength = 200000
	if inserted := p.Upsert(refresh); inserted {
		t.Fatal("second Upsert should report an update")
	}

	got, _ := p.Get(e.ID)
	if got.State != StateAvailable {
		t.Errorf("state after refresh = %q, want %q", got.State, StateAvailable)
	}
	if got.ContextLength != 200000 {
		t.Errorf("context length after refresh = %d, want 200000", got.ContextLength)
	}
}

// TestUpsertRefreshesSizeEvidence guards a real miss: the size fields were added
// to Entry but not to the update path, so a refreshed pool kept showing "unknown"
// for models whose catalog entry stated a size.
func TestUpsertRefreshesSizeEvidence(t *testing.T) {
	p := New()
	e := mk("m", 1000, true, StateCandidate)
	p.Upsert(e)

	refresh := mk("m", 1000, true, StateCandidate)
	refresh.EstimatedParamsB = 120
	refresh.SizeEvidence = "hugging_face_id:120B"
	p.Upsert(refresh)

	got, _ := p.Get(e.ID)
	if got.EstimatedParamsB != 120 || got.SizeEvidence != "hugging_face_id:120B" {
		t.Fatalf("size fields after refresh = %v / %q, want 120 / hugging_face_id:120B",
			got.EstimatedParamsB, got.SizeEvidence)
	}
}

func TestCountByState(t *testing.T) {
	p := New()
	p.Upsert(mk("a", 1, true, StateAvailable))
	p.Upsert(mk("b", 2, true, StateCandidate))
	p.Upsert(mk("c", 3, true, StateCandidate))
	counts := p.CountByState()
	if counts[StateAvailable] != 1 || counts[StateCandidate] != 2 {
		t.Fatalf("CountByState() = %v", counts)
	}
	if p.Len() != 3 {
		t.Fatalf("Len() = %d, want 3", p.Len())
	}
}
