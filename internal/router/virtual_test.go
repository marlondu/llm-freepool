package router

import "testing"

// TestVirtualModelsMatchWhatTheRouterAccepts is the anti-drift guard for the
// vocabulary in virtual.go.
//
// Two failure modes look identical to a user — "the client is broken" — and both
// come from the same cause: the model list advertises names the router does not
// accept, or the router accepts names the list never mentions. This test walks
// the advertised list through the real decision function.
func TestVirtualModelsMatchWhatTheRouterAccepts(t *testing.T) {
	for _, v := range VirtualModels() {
		if !IsVirtual(v.ID) {
			t.Errorf("advertised %q but the router does not treat it as virtual", v.ID)
		}
		if v.Description == "" {
			t.Errorf("%q has no description; agent clients would show a bare name", v.ID)
		}
	}
}

// TestIsVirtualAcceptsOmittedModel covers the case a client list cannot express:
// a request that omits "model" gets the default policy, the same thing "auto"
// asks for.
func TestIsVirtualAcceptsOmittedModel(t *testing.T) {
	for _, name := range []string{"", "   ", VirtualAuto, " auto "} {
		if !IsVirtual(name) {
			t.Errorf("IsVirtual(%q) = false, want true", name)
		}
	}
}

// TestRemovedVirtualNamesAreNotVirtual pins the boundary between the two
// predicates. A removed name must NOT satisfy IsVirtual — it has to reach the
// router and come back as an error carrying its replacement, not be silently
// routed to something else.
func TestRemovedVirtualNamesAreNotVirtual(t *testing.T) {
	for _, name := range []string{"free", "free:newest", " free "} {
		if IsVirtual(name) {
			t.Errorf("IsVirtual(%q) = true, want false: a removed name must produce an error", name)
		}
		replacement, removed := RemovedVirtual(name)
		if !removed {
			t.Errorf("RemovedVirtual(%q) = false, want true", name)
		}
		if replacement != VirtualAuto {
			t.Errorf("RemovedVirtual(%q) replacement = %q, want %q", name, replacement, VirtualAuto)
		}
	}
}

// TestRemovedVirtualIgnoresRealNames keeps the rename table from swallowing a
// real model that happens to look like an old alias.
func TestRemovedVirtualIgnoresRealNames(t *testing.T) {
	for _, name := range []string{"openrouter/free", "qwen/qwen3.8-27b:free", "free:oldest"} {
		if _, removed := RemovedVirtual(name); removed {
			t.Errorf("RemovedVirtual(%q) = true, want false", name)
		}
	}
}

// TestIsVirtualRejectsRealModelNames keeps the check narrow: a real model id must
// never be swallowed as a policy, or the router would stop honouring an explicit
// request (FR-4.7 last clause).
func TestIsVirtualRejectsRealModelNames(t *testing.T) {
	for _, name := range []string{
		"stealth/space-bunny-alpha",
		"qwen/qwen3.8-27b:free",
		"autopilot",         // superstring of "auto"
		"free-ish",          // superstring of "free"
		"free:oldest",       // not one of ours
		"fast",              //
		" free:newest:beta", //
	} {
		if IsVirtual(name) {
			t.Errorf("IsVirtual(%q) = true, want false: a real model must keep its own routing", name)
		}
	}
}

// TestVirtualModelsIsACopy keeps the package table immutable through the
// accessor; a caller that sorted or appended in place would corrupt every later
// request's model list.
func TestVirtualModelsIsACopy(t *testing.T) {
	first := VirtualModels()
	first[0].ID = "mutated"
	first[0].Description = "mutated"

	second := VirtualModels()
	if second[0].ID == "mutated" || second[0].Description == "mutated" {
		t.Fatalf("VirtualModels() exposes the package table: %+v", second[0])
	}
}

// TestVirtualAutoIsListedFirst documents the advertised order. The default
// policy is what a user should reach without scrolling, so it leads.
func TestVirtualAutoIsListedFirst(t *testing.T) {
	list := VirtualModels()
	if len(list) == 0 {
		t.Fatal("no virtual models")
	}
	if list[0].ID != VirtualAuto {
		t.Fatalf("first advertised virtual model = %q, want %q", list[0].ID, VirtualAuto)
	}
}
