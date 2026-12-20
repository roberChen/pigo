// This file is the dependency guard of hostmanager, hostconvert and agenthost
// (spec-host-standard-interface §3.5): the manager must not reach into a
// transport (directly or transitively), the converters must stay leaf packages,
// and agenthost must never import the wire contract.
package hostmanager

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// goListField asks the go command for one template field of pkg, split into
// non-empty trimmed lines. The working directory is the package directory, so
// "." is hostmanager and "../hostconvert" its sibling.
func goListField(t *testing.T, pkg, field string) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "list", "-f", "{{join ."+field+" \"\\n\"}}", pkg)
	cmd.Env = os.Environ()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list .%s %s: %v\n%s", field, pkg, err, out)
	}
	var lines []string
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		t.Fatalf("go list .%s %s returned nothing:\n%s", field, pkg, out)
	}
	return lines
}

// prodImports asks the go command for the package's non-test imports.
func prodImports(t *testing.T) []string {
	t.Helper()
	return goListField(t, ".", "Imports")
}

// TestManagerDoesNotReachIntoATransport is the §3.5 guard: hostmanager never
// imports the socket or HTTP transport, and no transport package is reachable
// through it transitively either (the transports import the manager, not the
// other way round). The direct import list is checked as well, so the failure
// message names the offending package when it is a direct dependency.
func TestManagerDoesNotReachIntoATransport(t *testing.T) {
	forbidden := []string{
		"github.com/roberChen/pigo/internal/hostserver",
		"github.com/roberChen/pigo/internal/hosthttp",
		"github.com/roberChen/pigo/internal/hostremote",
		"github.com/roberChen/pigo/internal/hostclient",
		"github.com/roberChen/pigo/internal/cli/tui",
	}
	check := func(scope string, imports []string) {
		for _, imp := range imports {
			for _, bad := range forbidden {
				if imp == bad || strings.HasPrefix(imp, bad+"/") {
					t.Fatalf("hostmanager %s %s, which is forbidden by the layer map (§3.5)", scope, imp)
				}
			}
		}
	}
	check("imports", prodImports(t))
	// Deps is the transitive closure of the production imports (test-only and
	// stdlib packages included, which the forbidden prefixes never match).
	check("reaches (transitively)", goListField(t, ".", "Deps"))
}

// TestConvertersStayLeaf is the §3.5 guard for hostconvert: its direct imports
// are only agenthost, hostapi, hostwire and the standard library (what those
// packages pull in transitively is theirs, not hostconvert's).
func TestConvertersStayLeaf(t *testing.T) {
	allowed := map[string]bool{
		"github.com/roberChen/pigo/internal/agenthost": true,
		"github.com/roberChen/pigo/internal/hostapi":   true,
		"github.com/roberChen/pigo/internal/hostwire":  true,
	}
	for _, imp := range goListField(t, "../hostconvert", "Imports") {
		if !strings.Contains(strings.SplitN(imp, "/", 2)[0], ".") {
			continue // stdlib (no dot in the first path element)
		}
		if !allowed[imp] {
			t.Fatalf("hostconvert imports %s, which the §3.5 allowlist forbids", imp)
		}
	}
}

// TestAgenthostDoesNotImportTheWireContract is the §3.5 guard for agenthost:
// the in-process host kernel must not import hostapi or hostwire (directly or
// transitively) — the wire contract is the manager's and the converter's
// business, and P4 relies on agenthost staying free of it.
func TestAgenthostDoesNotImportTheWireContract(t *testing.T) {
	forbidden := []string{
		"github.com/roberChen/pigo/internal/hostapi",
		"github.com/roberChen/pigo/internal/hostwire",
		"github.com/roberChen/pigo/internal/hostconvert",
		"github.com/roberChen/pigo/internal/hostmanager",
	}
	for _, field := range []string{"Imports", "Deps"} {
		for _, imp := range goListField(t, "../agenthost", field) {
			for _, bad := range forbidden {
				if imp == bad || strings.HasPrefix(imp, bad+"/") {
					t.Fatalf("agenthost .%s contains %s, which §3.5 forbids", field, imp)
				}
			}
		}
	}
}
