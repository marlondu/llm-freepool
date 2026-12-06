// Package credential answers credential questions about a config.Source:
// is a credential stored, what is the masked form, and what is the value.
//
// The read path used to re-derive the answers at every call site (sources
// list, status, check-config, sourceKey), each with its own nil handling.
// This package is the single view over config.Source -> credential name ->
// secretstore value.
package credential

import (
	"llm-freepool/internal/config"
	"llm-freepool/internal/secretstore"
	"llm-freepool/internal/upstream"
)

// View answers credential questions for sources. The zero value is usable:
// a nil Store reports nothing present.
type View struct {
	Store *secretstore.Store
}

// New returns a View over the given store (nil is allowed).
func New(store *secretstore.Store) *View {
	return &View{Store: store}
}

// Value returns the stored credential for the source, or "" when the source
// has no credential name or none is stored.
func (v *View) Value(src config.Source) string {
	if v == nil || v.Store == nil {
		return ""
	}
	name := src.KeyName()
	if name == "" {
		return ""
	}
	return v.Store.Get(name)
}

// Present reports whether the source has a stored credential.
func (v *View) Present(src config.Source) bool {
	return v.Value(src) != ""
}

// Masked returns the masked form of the stored credential ("" when absent).
func (v *View) Masked(src config.Source) string {
	value := v.Value(src)
	if value == "" {
		return ""
	}
	return upstream.Mask(value)
}
