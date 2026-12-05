package main

import (
	"strings"
	"testing"
)

// TestRedactLabelCoversRealRelayBehaviour pins what a relay actually returned
// during deployment verification: OpenRouter's /key endpoint reports the
// credential in its "label" field, already truncated. That must pass through
// untouched (it is readable and safe), while a relay that echoes the key
// verbatim must not.
func TestRedactLabelCoversRealRelayBehaviour(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "openrouter style already-elided label",
			in:   "sk-or-v1-32d...a4d",
			want: "sk-or-v1-32d...a4d",
		},
		{
			name: "relay echoes the key verbatim",
			in:   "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",
			want: "sk-or-v1…1a2b",
		},
		{
			name: "modelscope style prefixed key",
			in:   "ms-c604cf7f0d46-44dd-aab8-e079e37316e3000000000000000000000000000",
			want: "ms-c604c…0000",
		},
		{
			name: "human label with spaces is kept",
			in:   "prod laptop key",
			want: "prod laptop key",
		},
		{
			name: "human label with dashes is kept",
			in:   "ci-runner-2026",
			want: "ci-runner-2026",
		},
		{
			name: "long opaque token is masked",
			in:   "A1B2C3D4E5F6G7H8I9J0K1L2",
			want: "A1B2C3D4…K1L2",
		},
		{
			name: "empty stays empty",
			in:   "",
			want: "",
		},
		{
			name: "whitespace is trimmed",
			in:   "  team key  ",
			want: "team key",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := redactLabel(tc.in)
			if got != tc.want {
				t.Fatalf("redactLabel(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestRedactLabelNeverReturnsTheFullSecret is the property that matters, stated
// directly so a future relaxation of the heuristics cannot quietly reintroduce
// a leak: for any input that looks like a credential, the output must not
// contain a long run of the input.
func TestRedactLabelNeverReturnsTheFullSecret(t *testing.T) {
	secret := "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"
	got := redactLabel(secret)
	if got == secret {
		t.Fatal("redactLabel returned the credential unchanged")
	}
	if len(got) >= len(secret)/2 {
		t.Fatalf("redactLabel leaked most of the credential: %q", got)
	}
	if strings.Contains(got, secret[8:20]) {
		t.Fatalf("redactLabel leaked a verbatim run of the credential: %q", got)
	}
}

// TestRedactLabelDoesNotOverRedactEveryShortToken keeps the report useful: a
// short, separator-bearing token is a name, not a secret.
func TestRedactLabelDoesNotOverRedactEveryShortToken(t *testing.T) {
	if got := redactLabel("team-a"); got != "team-a" {
		t.Fatalf("redactLabel(%q) = %q, want it unchanged", "team-a", got)
	}
}
