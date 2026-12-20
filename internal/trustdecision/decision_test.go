// This file tests the stdlib-only trust decision leaf package: the tri-state
// labels, unknown-value normalization, and the "never grants trust on unknown
// input" rule (spec-host-standard-interface §4.9.6).
package trustdecision

import "testing"

func TestDecisionStrings(t *testing.T) {
	cases := []struct {
		d    Decision
		want string
	}{
		{Undecided, "undecided"},
		{Trusted, "trusted"},
		{Untrusted, "untrusted"},
		{Decision(99), "undecided"},
		{Decision(-1), "undecided"},
	}
	for _, tc := range cases {
		if got := tc.d.String(); got != tc.want {
			t.Errorf("Decision(%d).String() = %q, want %q", tc.d, got, tc.want)
		}
	}
}

func TestParseNormalizesUnknownToUndecided(t *testing.T) {
	cases := []struct {
		in   string
		want Decision
	}{
		{"undecided", Undecided},
		{"trusted", Trusted},
		{"untrusted", Untrusted},
		{"", Undecided},
		{"disabled", Undecided},
		{"TRUSTED", Undecided},
		{"trusted ", Undecided},
	}
	for _, tc := range cases {
		if got := Parse(tc.in); got != tc.want {
			t.Errorf("Parse(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestStringParseRoundTrip(t *testing.T) {
	for _, d := range []Decision{Undecided, Trusted, Untrusted} {
		if got := Parse(d.String()); got != d {
			t.Errorf("Parse(%q) = %v, want %v", d.String(), got, d)
		}
	}
}
