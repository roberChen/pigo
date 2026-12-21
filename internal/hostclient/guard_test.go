// This file is the dependency guard of hostclient
// (spec-host-standard-interface §3.5): the thin client may only import the
// standard library, internal/hostapi and internal/hostpath. Reaching into the
// session kernel, the run assembly or a transport would drag providers, tools,
// MCP and memory into every UI binary — the whole reason the host split exists.
package hostclient

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// prodImports asks the go command for the package's non-test imports.
func prodImports(t *testing.T) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "list", "-f", "{{join .Imports \"\\n\"}}", ".")
	cmd.Env = os.Environ()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list .Imports: %v\n%s", err, out)
	}
	var lines []string
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		t.Fatalf("go list .Imports returned nothing:\n%s", out)
	}
	return lines
}

// TestHostclientStaysThin is the §3.5 guard for the client: its production
// imports are the standard library plus hostapi and hostpath, nothing else.
func TestHostclientStaysThin(t *testing.T) {
	allowed := map[string]bool{
		"github.com/roberChen/pigo/internal/hostapi":  true,
		"github.com/roberChen/pigo/internal/hostpath": true,
	}
	for _, imp := range prodImports(t) {
		// A first path element without a dot is the standard library.
		if !strings.Contains(strings.SplitN(imp, "/", 2)[0], ".") {
			continue
		}
		if !allowed[imp] {
			t.Fatalf("hostclient imports %s, which is forbidden by the §3.5 allowlist (hostapi + hostpath + stdlib)", imp)
		}
	}
}

// TestHostclientDoesNotLinkTheRunAssembly is the named-import form of the same
// rule: the forbidden packages are the ones a UI binary must never link.
func TestHostclientDoesNotLinkTheRunAssembly(t *testing.T) {
	forbidden := []string{
		"github.com/roberChen/pigo/internal/agenthost",
		"github.com/roberChen/pigo/internal/provider",
		"github.com/roberChen/pigo/internal/runtime",
		"github.com/roberChen/pigo/internal/agenttool",
		"github.com/roberChen/pigo/internal/cli",
		"github.com/roberChen/pigo/internal/hostmanager",
		"github.com/roberChen/pigo/internal/hostserver",
	}
	for _, imp := range prodImports(t) {
		for _, bad := range forbidden {
			if imp == bad || strings.HasPrefix(imp, bad+"/") {
				t.Fatalf("hostclient imports %s, which §3.5 forbids", imp)
			}
		}
	}
}
