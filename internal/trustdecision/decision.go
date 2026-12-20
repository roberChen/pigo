// Package trustdecision defines the tri-state directory-trust decision shared
// by the wire protocol and the trust store (spec-host-standard-interface §4.9.6).
//
// It is a stdlib-only leaf so that hostapi and hostwire can map the enum
// without importing internal/trust (which pulls in the runtime and agentcore).
// internal/trust re-exports the type and constants as aliases, so existing
// callers keep compiling unchanged.
package trustdecision

// Decision is the tri-state trust value for a directory.
type Decision int

const (
	// Undecided means no decision is saved for the directory (or an explicit
	// null entry). Callers treat side-effect tools as requiring confirmation.
	Undecided Decision = iota
	// Trusted means side-effect tools may run without confirmation.
	Trusted
	// Untrusted means side-effect tools require confirmation.
	Untrusted
)

// String returns the canonical lowercase label for the decision. Unknown
// values normalize to "undecided" rather than leaking an internal number.
func (d Decision) String() string {
	switch d {
	case Trusted:
		return "trusted"
	case Untrusted:
		return "untrusted"
	default:
		return "undecided"
	}
}

// Parse maps a wire/canonical label back to a Decision. Unknown or empty
// strings normalize to Undecided, matching the wire rule that an unrecognized
// decision never grants trust.
func Parse(s string) Decision {
	switch s {
	case "trusted":
		return Trusted
	case "untrusted":
		return Untrusted
	default:
		return Undecided
	}
}
