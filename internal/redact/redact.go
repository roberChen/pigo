// This file implements the deterministic credential redactor for pigo's
// runtime logs, captured sub-agent stderr, structured outcomes and any other
// text pigo persists or shows to a model (tasks/spec-subagent-dispatch-
// reliability.md §3.4).
//
// The patterns are deliberately fixed, not heuristic: an exact match is masked
// with [REDACTED] and everything else is returned byte-for-byte unchanged, so
// ordinary prose, paths, durations and stack traces survive a round trip. The
// covered credential shapes are:
//
//   - Authorization headers, with or without a scheme (Bearer/Basic/Token/Digest)
//   - standalone Bearer tokens
//   - vendor token shapes: sk-…, ghp_/gho_/ghu_/ghs_/ghr_, github_pat_, AKIA…,
//     AIza…, xox[abprs]-…, and three-segment JWTs (eyJ…)
//   - x-api-key / api-key headers and assignments
//   - URL query secrets (key, token, signature, sig, secret, password)
//   - env-style assignments (NAME_KEY=, NAME_TOKEN=, NAME_SECRET=, PASSWORD=)
//   - JSON key/value pairs ("api_key": "…", "authorization": "…")
//   - PEM private key blocks, terminated or running to the end of the text
//
// A pattern that looks like a credential is masked even when it turns out to be
// benign ("Authorization: required"): leaking a real key is the failure that
// matters, and the masked placeholder keeps the surrounding shape readable.
package redact

import "regexp"

// Placeholder replaces every masked credential.
const Placeholder = "[REDACTED]"

// pemPlaceholder replaces a PEM private key block.
const pemPlaceholder = "[REDACTED PEM PRIVATE KEY]"

// pattern is one redaction rule: a regular expression and its replacement.
// Replacement templates may reference capture groups so the surrounding shape
// (header name, env name, quoting) stays readable.
type pattern struct {
	re   *regexp.Regexp
	repl string
}

// patterns are applied in order. Order only matters where one rule's input
// overlaps another's context: blocks are removed before headers, headers before
// standalone tokens, and quoted JSON pairs before loose assignments.
var patterns = []pattern{
	// PEM private keys. The unterminated alternative masks the remainder of the
	// text: a truncated error message carrying half a key is still a leak.
	{
		re:   regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|$)`),
		repl: pemPlaceholder,
	},

	// Quoted JSON pairs: {"api_key": "abc"}, {"authorization": "Bearer abc"}.
	{
		re:   regexp.MustCompile(`(?i)("(?:[a-z0-9_-]*(?:api[-_]?key|token|secret|password|passwd|credentials?|authorization))"\s*:\s*")([^"]*)(")`),
		repl: "${1}" + Placeholder + "${3}",
	},

	// Authorization header with an explicit scheme: keep the scheme readable.
	{
		re:   regexp.MustCompile(`(?i)\b(authorization\s*[:=]\s*)((?:bearer|basic|token|digest|negotiate)\s+)[^\s"',;]+`),
		repl: "${1}${2}" + Placeholder,
	},

	// Authorization header without a scheme.
	{
		re:   regexp.MustCompile(`(?i)\b(authorization\s*[:=]\s*)([A-Za-z0-9._~+/=-]{8,})`),
		repl: "${1}" + Placeholder,
	},

	// Standalone bearer credentials: "Bearer eyJ…".
	{
		re:   regexp.MustCompile(`(?i)\b(bearer\s+)[A-Za-z0-9._~+/=-]{8,}`),
		repl: "${1}" + Placeholder,
	},

	// Vendor token shapes.
	{
		re:   regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{8,}`),
		repl: Placeholder,
	},
	{
		re:   regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{16,}`),
		repl: Placeholder,
	},
	{
		re:   regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}`),
		repl: Placeholder,
	},
	{
		re:   regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
		repl: Placeholder,
	},
	{
		re:   regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{30,}\b`),
		repl: Placeholder,
	},
	{
		re:   regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9-]{10,}\b`),
		repl: Placeholder,
	},
	{
		// Three-segment JWT.
		re:   regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`),
		repl: Placeholder,
	},

	// x-api-key / api-key headers and assignments. The opening quote is kept so
	// quoted forms stay balanced.
	{
		re:   regexp.MustCompile(`(?i)\b((?:x-)?api[-_]?key\s*[:=]\s*)(["']?)[^\s"',;]+`),
		repl: "${1}${2}" + Placeholder,
	},

	// URL query secrets: ?token=…, &signature=…, ?api_key=….
	{
		re:   regexp.MustCompile(`(?i)([?&](?:api[-_]?key|key|token|access[-_]?token|refresh[-_]?token|auth|signature|sig|secret|password|passwd)=)[^&\s"'#]+`),
		repl: "${1}" + Placeholder,
	},

	// Upper-case env-style assignments: NAME_KEY=…, PIGO_HOST_TOKEN=…, SECRET=….
	// The name must be all upper case and end in a credential word, so prose
	// like "monkey = banana" is untouched.
	{
		re:   regexp.MustCompile(`\b((?:[A-Z][A-Z0-9_]*_)?(?:KEY|TOKEN|SECRET|PASSWORD|PASSWD|CREDENTIALS?))\s*=\s*(["']?)[^\s"',;]+`),
		repl: "${1}=${2}" + Placeholder,
	},

	// Lower-case or dashed credential assignments: api_key=…, access_token=…,
	// client_secret=…, token=…, password=….
	{
		re:   regexp.MustCompile(`(?i)\b((?:(?:api|access|auth|refresh|session|client|secret|private|signing)[-_]?(?:key|token|secret|password|passwd)|token|secret|password|passwd)\s*=\s*)(["']?)[^\s"',;]+`),
		repl: "${1}${2}" + Placeholder,
	},
}

// Redact returns s with every credential-shaped substring replaced by
// [REDACTED]. Text that matches no pattern is returned unchanged; the function
// is idempotent, so redacting an already-redacted string is a no-op.
func Redact(s string) string {
	if s == "" {
		return s
	}
	for _, p := range patterns {
		s = p.re.ReplaceAllString(s, p.repl)
	}
	return s
}

// Changed reports whether Redact would modify s. Callers that cache redacted
// text use it to skip the work.
func Changed(s string) bool { return Redact(s) != s }
