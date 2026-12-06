package credential

import (
	"testing"

	"llm-freepool/internal/config"
	"llm-freepool/internal/secretstore"
	"llm-freepool/internal/upstream"
)

func newStore(t *testing.T) *secretstore.Store {
	t.Helper()
	st, err := secretstore.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	return st
}

func TestValuePresentMasked(t *testing.T) {
	st := newStore(t)
	src := config.Source{ID: "s1", APIKey: "k1", BaseURL: "https://x"}
	if err := st.Set("k1", "sk-or-v1-abcdefgh1234"); err != nil {
		t.Fatalf("set: %v", err)
	}

	v := New(st)
	if got := v.Value(src); got != "sk-or-v1-abcdefgh1234" {
		t.Fatalf("Value = %q", got)
	}
	if !v.Present(src) {
		t.Fatal("Present = false, want true")
	}
	if got, want := v.Masked(src), upstream.Mask("sk-or-v1-abcdefgh1234"); got != want {
		t.Fatalf("Masked = %q, want %q", got, want)
	}
}

func TestMissingCredential(t *testing.T) {
	st := newStore(t)
	v := New(st)

	// No credential name: public source.
	if v.Present(config.Source{ID: "pub"}) || v.Value(config.Source{ID: "pub"}) != "" || v.Masked(config.Source{ID: "pub"}) != "" {
		t.Fatal("public source should report nothing present")
	}
	// Named but not stored.
	src := config.Source{ID: "s1", APIKey: "k1"}
	if v.Present(src) || v.Value(src) != "" || v.Masked(src) != "" {
		t.Fatal("missing credential should report nothing present")
	}
}

func TestNilStore(t *testing.T) {
	v := New(nil)
	src := config.Source{ID: "s1", APIKey: "k1"}
	if v.Present(src) || v.Value(src) != "" || v.Masked(src) != "" {
		t.Fatal("nil store should report nothing present")
	}
	// Zero value is usable too.
	var zero View
	if zero.Present(src) || zero.Value(src) != "" {
		t.Fatal("zero view should report nothing present")
	}
}
