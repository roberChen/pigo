package tui

// This file is the import-surface gate: the TUI is a front-end, so its
// production files may only import the packages the tui/host split left it
// with (spec-tui-host-split §8 P6). Everything the TUI used to reach for
// directly — the session aggregate, the runtime, the run loop, hooks, memory,
// plugins, the MCP client, the skill loader, the REPL command packages — now
// lives behind the host, and reaching for one of them again would quietly
// re-couple the front-end to the machinery the split separated it from.
//
// The gate reads the package's *production* imports from `go list .Imports`
// (not TestImports: test files are allowed to import more, e.g. internal/mcp
// for the tool-name prefix check) and sorts each one into exactly one of three
// buckets, because a single prefix rule cannot express the boundary:
//
//	a. standard library   — first path segment has no dot; exempt. This is what
//	                        keeps the stdlib `runtime` package (clipimage.go uses
//	                        runtime.GOOS) apart from the forbidden internal/runtime.
//	b. external package   — has a dot and is not this module; must match the
//	                        explicit allow-set exactly.
//	c. internal package   — github.com/roberChen/pigo/internal/<short>; the short
//	                        name must match the allow-set *exactly*, never by
//	                        prefix, or "cli" would swallow "cli/run".

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"testing"
	"time"
)

// modulePrefix is this module's import prefix; anything under it that is not
// under internal/ is still a repo package and is not allowed either.
const modulePrefix = "github.com/roberChen/pigo/"

// internalPrefix is the part of an internal import path the allow/deny table
// names. The table entries are the suffixes after this prefix.
const internalPrefix = modulePrefix + "internal/"

// allowedInternal is the complete allow-set for internal packages: 10 entries
// (spec §8 P6, migration's final state). Membership is an exact string match on
// the short name.
var allowedInternal = map[string]bool{
	"agenthost":  true,
	"agentcore":  true,
	"provider":   true,
	"agenttool":  true,
	"compaction": true,
	"diag":       true,
	"perf":       true,
	"cli":        true,
	"cli/ui":     true,
	"selfupdate": true,
}

// forbiddenInternal is the deny-set: the 14 packages that must not appear in
// the TUI's production imports at all. It is listed separately from
// allowedInternal so a failure says which side of the line a package crossed,
// and so the self-check below can prove the two sets never overlap.
var forbiddenInternal = map[string]bool{
	"runtime":       true,
	"session":       true,
	"cli/run":       true,
	"hooks":         true,
	"trust":         true,
	"memory":        true,
	"plugin":        true,
	"mcp":           true,
	"builtinskills": true,
	"cli/prompts":   true,
	"cli/headless":  true,
	"cli/memstatus": true,
	"cli/status":    true,
	"cli/perfcmd":   true,
}

// allowedExternal is the complete allow-set for third-party packages: the six
// the TUI renders with. Listed one by one on purpose — "charm.land/bubbles"
// as a prefix would let any bubbles package in unnoticed.
var allowedExternal = map[string]bool{
	"charm.land/bubbles/v2/key":        true,
	"charm.land/bubbles/v2/textarea":   true,
	"charm.land/bubbletea/v2":          true,
	"charm.land/lipgloss/v2":           true,
	"github.com/charmbracelet/glamour": true,
	"github.com/charmbracelet/x/ansi":  true,
}

// checkImport reports why one production import path is not allowed; the empty
// string means it is allowed. It is a pure function of the path, which is what
// lets TestLayersSelfCheck feed it fake imports and prove the rules actually
// reject something.
func checkImport(path string) string {
	switch {
	case strings.HasPrefix(path, internalPrefix):
		short := strings.TrimPrefix(path, internalPrefix)
		if forbiddenInternal[short] {
			return fmt.Sprintf("%s is on the deny list: the host owns it since the split", path)
		}
		if !allowedInternal[short] {
			return fmt.Sprintf("%s is not in the internal allow-set (%s)", path, strings.Join(sortedNameKeys(allowedInternal), ", "))
		}
		return ""
	case strings.HasPrefix(path, modulePrefix):
		return fmt.Sprintf("%s is a repo package outside internal/, and no such import is allowed", path)
	case strings.Contains(firstSegment(path), "."):
		if !allowedExternal[path] {
			return fmt.Sprintf("%s is not in the external allow-set (%s)", path, strings.Join(sortedNameKeys(allowedExternal), ", "))
		}
		return ""
	default:
		// No dot in the first segment: a standard library package. "runtime"
		// lands here and must not be confused with internal/runtime.
		return ""
	}
}

// firstSegment returns the part of an import path before its first slash, which
// is where a standard library path and a module path differ (a module's first
// segment always carries a dot).
func firstSegment(path string) string {
	if i := strings.Index(path, "/"); i >= 0 {
		return path[:i]
	}
	return path
}

// sortedNameKeys returns a map's keys in a stable order, for error messages.
func sortedNameKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// productionImports asks the go command for the package's non-test imports.
// The test binary's working directory is the package directory, so the pattern
// is "." — writing ./internal/cli/tui here would resolve relative to this
// directory and fail. .Imports excludes TestImports, which is the whole point:
// the gate constrains shipped code, not test helpers.
func productionImports(t *testing.T) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(ctx, "go", "list", "-f", "{{join .Imports \"\\n\"}}", ".")
	cmd.Env = os.Environ()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list .Imports: %v\n%s", err, out)
	}

	var imports []string
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			imports = append(imports, line)
		}
	}
	if len(imports) == 0 {
		t.Fatalf("go list .Imports returned nothing:\n%s", out)
	}
	sort.Strings(imports)
	return imports
}

// TestLayers asserts the TUI's production import set against the final
// allow/deny table of the tui/host split.
func TestLayers(t *testing.T) {
	imports := productionImports(t)

	var internal []string
	var external []string
	var violations []string
	for _, path := range imports {
		if msg := checkImport(path); msg != "" {
			violations = append(violations, msg)
		}
		switch {
		case strings.HasPrefix(path, internalPrefix):
			internal = append(internal, strings.TrimPrefix(path, internalPrefix))
		case strings.HasPrefix(path, modulePrefix):
			internal = append(internal, path) // repo package outside internal/: already a violation
		case strings.Contains(firstSegment(path), "."):
			external = append(external, path)
		}
	}
	sort.Strings(internal)
	sort.Strings(external)

	for _, msg := range violations {
		t.Errorf("production import not allowed: %s", msg)
	}

	// The observed sets are reported either way so a failure names the actual
	// surface rather than leaving it to be re-derived by hand.
	t.Logf("internal imports (%d): %s", len(internal), strings.Join(internal, " "))
	t.Logf("external imports (%d): %s", len(external), strings.Join(external, " "))

	// Every one of the ten allowed internal packages is expected to be in use:
	// the table is the final set, so an import that quietly disappears (or
	// reappears elsewhere) should force the table to be revisited.
	for _, want := range sortedNameKeys(allowedInternal) {
		if !contains(internal, want) {
			t.Errorf("allowed internal package %q is no longer imported by the TUI; "+
				"update spec §8 P6's table if that is intended", want)
		}
	}
	// Same for the external allow-set.
	for _, want := range sortedNameKeys(allowedExternal) {
		if !contains(external, want) {
			t.Errorf("allowed external package %q is no longer imported by the TUI; "+
				"update spec §8 P6's table if that is intended", want)
		}
	}
	// Nothing outside the allow-sets may be imported.
	for _, got := range internal {
		if !allowedInternal[got] && !forbiddenInternal[got] {
			t.Errorf("internal import %q is in neither the allow-set nor the deny list", got)
		}
	}
	for _, got := range external {
		if !allowedExternal[got] {
			t.Errorf("external import %q is not in the allow-set", got)
		}
	}
}

// TestLayersSelfCheck exercises the rule function directly on fake import
// paths. Without it a mistake in checkImport (a prefix match, a missing deny
// entry, stdlib runtime misclassified) would let TestLayers pass on every
// input, which is the failure mode the gate exists to prevent.
func TestLayersSelfCheck(t *testing.T) {
	// The tables themselves: 10 allowed, 14 forbidden, disjoint.
	if got := len(allowedInternal); got != 10 {
		t.Errorf("allowed internal packages = %d, want 10", got)
	}
	if got := len(forbiddenInternal); got != 14 {
		t.Errorf("forbidden internal packages = %d, want 14", got)
	}
	if got := len(allowedExternal); got != 6 {
		t.Errorf("allowed external packages = %d, want 6", got)
	}
	for name := range allowedInternal {
		if forbiddenInternal[name] {
			t.Errorf("%q is in both the allow-set and the deny list", name)
		}
	}

	cases := []struct {
		path    string
		allowed bool
		why     string
	}{
		// Positive: an allowed internal package passes.
		{"github.com/roberChen/pigo/internal/agenthost", true, "allowed internal"},
		{"github.com/roberChen/pigo/internal/cli/ui", true, "allowed internal nested path"},
		// Negative: a denied internal package fails.
		{"github.com/roberChen/pigo/internal/runtime", false, "denied internal"},
		{"github.com/roberChen/pigo/internal/cli/run", false, "denied nested internal"},
		{"github.com/roberChen/pigo/internal/mcp", false, "denied internal (P6)"},
		// The prefix-match trap: "cli" is allowed, its children are not.
		{"github.com/roberChen/pigo/internal/cli/status", false, "cli/status must not ride on cli"},
		{"github.com/roberChen/pigo/internal/cli/headless", false, "cli/headless must not ride on cli"},
		{"github.com/roberChen/pigo/internal/cli/run/helper", false, "an unknown child of cli/run is still denied"},
		// An internal package nobody listed is rejected, not waved through.
		{"github.com/roberChen/pigo/internal/sessionlist", false, "unlisted internal package"},
		// A repo package outside internal/ is not allowed either.
		{"github.com/roberChen/pigo/cmd/pigo", false, "repo package outside internal"},
		// Standard library is exempt, including runtime, which shares a name
		// with a denied internal package.
		{"runtime", true, "stdlib runtime (clipimage.go) is not internal/runtime"},
		{"fmt", true, "stdlib"},
		{"math/rand", true, "stdlib nested path"},
		// External packages: exact match only.
		{"charm.land/lipgloss/v2", true, "allowed external"},
		{"github.com/charmbracelet/glamour", true, "allowed external"},
		{"charm.land/bubbles/v2/list", false, "unlisted bubbles package must not ride on a prefix"},
		{"charm.land/bubbles/v2/key/extra", false, "an unknown child of an allowed external package is still denied"},
		{"github.com/charmbracelet/glamour/v2", false, "an allowed external package must match exactly, not by prefix"},
		{"github.com/some/other", false, "unlisted external"},
	}
	for _, tc := range cases {
		msg := checkImport(tc.path)
		if tc.allowed && msg != "" {
			t.Errorf("checkImport(%q) = %q, want allowed (%s)", tc.path, msg, tc.why)
		}
		if !tc.allowed && msg == "" {
			t.Errorf("checkImport(%q) allowed it, want a violation (%s)", tc.path, tc.why)
		}
	}

	// The rule must actually distinguish the two runtimes by path, not by name.
	if checkImport("runtime") != "" {
		t.Error("stdlib runtime was rejected")
	}
	if checkImport(internalPrefix+"runtime") == "" {
		t.Error("internal/runtime was allowed")
	}
}

// contains reports whether needle is in haystack.
func contains(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}
