package routes

import (
	"testing"
	"time"
)

func TestRecordAndGet(t *testing.T) {
	l := New(3)
	base := time.Date(2026, 9, 21, 12, 0, 0, 0, time.UTC)

	l.Record(Decision{ID: "r1", At: base, Protocol: "openai", Chosen: "a"})
	l.Record(Decision{ID: "r2", At: base.Add(time.Second), Protocol: "anthropic", Chosen: "b"})

	got, ok := l.Get("r1")
	if !ok || got.Chosen != "a" {
		t.Fatalf("Get(r1) = %+v, %v", got, ok)
	}
	if _, ok := l.Get("missing"); ok {
		t.Fatal("Get(unknown) reported a hit")
	}

	// Re-recording an id updates in place instead of duplicating it.
	l.Record(Decision{ID: "r1", At: base, Protocol: "openai", Chosen: "a", Status: 200})
	if l.Len() != 2 {
		t.Fatalf("Len = %d, want 2 after an update", l.Len())
	}
	if got, _ := l.Get("r1"); got.Status != 200 {
		t.Fatalf("updated decision = %+v", got)
	}
}

func TestRingEvictsOldest(t *testing.T) {
	l := New(2)
	base := time.Date(2026, 9, 21, 12, 0, 0, 0, time.UTC)
	l.Record(Decision{ID: "r1", At: base})
	l.Record(Decision{ID: "r2", At: base.Add(time.Second)})
	l.Record(Decision{ID: "r3", At: base.Add(2 * time.Second)})

	if l.Len() != 2 {
		t.Fatalf("Len = %d, want the ring size", l.Len())
	}
	if _, ok := l.Get("r1"); ok {
		t.Error("the oldest decision should have been evicted")
	}
	if _, ok := l.Get("r3"); !ok {
		t.Error("the newest decision is missing")
	}

	recent := l.Recent(0)
	if len(recent) != 2 || recent[0].ID != "r3" {
		t.Fatalf("Recent = %+v, want newest first", recent)
	}
	if limited := l.Recent(1); len(limited) != 1 {
		t.Fatalf("Recent(1) returned %d entries", len(limited))
	}
}

func TestEmptyIDIgnored(t *testing.T) {
	l := New(2)
	l.Record(Decision{})
	if l.Len() != 0 {
		t.Fatal("a decision without an id should be ignored")
	}
}
